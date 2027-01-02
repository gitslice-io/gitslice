package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/build/graph"
)

// ArtifactTraceRecord is the human- and machine-readable trace.json schema
// written into each action's intermediate artifact bundle.
type ArtifactTraceRecord struct {
	Target                  string             `json:"target"`
	ActionKey               string             `json:"action_key"`
	InputCompleteness       string             `json:"input_completeness"`
	TracePolicyVersion      int                `json:"trace_policy_version,omitempty"`
	TraceIncomplete         bool               `json:"trace_incomplete"`
	TraceReason             string             `json:"trace_reason,omitempty"`
	ObservedReads           []graph.FileDigest `json:"observed_reads,omitempty"`
	ObservedReaddirs        []graph.DirDigest  `json:"observed_readdirs,omitempty"`
	ObservedNegativeLookups []string           `json:"observed_negative_lookups,omitempty"`
}

// ArtifactActionMetadata is the concise action.json schema written alongside
// output.log so humans and agents can inspect structured action metadata
// without duplicating multi-megabyte raw logs inside JSON.
type ArtifactActionMetadata struct {
	SchemaVersion     int                        `json:"schema_version"`
	ActionHandle      string                     `json:"action_handle"`
	ActionKey         string                     `json:"action_key"`
	Target            string                     `json:"target"`
	Kind              graph.TargetKind           `json:"kind"`
	Scope             string                     `json:"scope"`
	ExitCode          int                        `json:"exit_code"`
	DurationMs        int64                      `json:"duration_ms"`
	Coverage          graph.VerificationCoverage `json:"coverage,omitempty"`
	Evidence          graph.VerificationEvidence `json:"evidence,omitempty"`
	InputCompleteness graph.InputCompleteness    `json:"input_completeness,omitempty"`
	TraceIncomplete   bool                       `json:"trace_incomplete,omitempty"`
	ReuseCode         string                     `json:"reuse_code,omitempty"`
	ReuseReason       string                     `json:"reuse_reason,omitempty"`
	Provenance        string                     `json:"provenance,omitempty"`
	BaselineActionKey string                     `json:"baseline_action_key,omitempty"`
	CreatedAt         string                     `json:"created_at,omitempty"`
	OutputDigests     []graph.FileDigest         `json:"output_digests,omitempty"`
	BundleFiles       []string                   `json:"bundle_files"`
}

// sanitizeTargetSlug maps a canonical target address ("//acct/pkg/sub:test")
// into a readable, filesystem-safe directory slug ("acct_pkg_sub__test_<short>").
func sanitizeTargetSlug(target string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(target), "//")
	var b strings.Builder
	b.Grow(len(trimmed) + 12)
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.':
			b.WriteByte(c)
		case c == ':':
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	slug := strings.Trim(b.String(), "_.")
	if slug == "" {
		slug = "target"
	}
	if len(slug) > 64 {
		slug = slug[:64]
	}
	sum := sha256.Sum256([]byte(target))
	return slug + "_" + hex.EncodeToString(sum[:4])
}

func (s *DiskStore) artifactBundleDir(scope, target, actionKey string) string {
	return filepath.Join(
		s.dataRoot,
		"artifacts",
		sanitizeScope(scope),
		sanitizeTargetSlug(target),
		ActionHandle(actionKey),
	)
}

func (s *DiskStore) artifactIndexHandlePath(scope, handleHex string) string {
	return filepath.Join(s.dataRoot, "artifacts", "_index", sanitizeScope(scope), "handles", handleHex[:2], handleHex+".txt")
}

func (s *DiskStore) artifactIndexTargetPath(scope, target string) string {
	sum := sha256.Sum256([]byte(target))
	hexKey := hex.EncodeToString(sum[:])
	return filepath.Join(s.dataRoot, "artifacts", "_index", sanitizeScope(scope), "targets", hexKey+".txt")
}

// WriteArtifactBundle materializes a human-readable intermediate result bundle
// under <root>/.gs-action-cache-v1/artifacts/<scope>/<target_slug>/<handle>/:
//   - SUMMARY.md       (scannable Markdown summary for humans and agents)
//   - output.log       (raw native toolchain stdout/stderr)
//   - action.json      (structured action metadata)
//   - inputs.json      (exact hashed ActionKeyInputs, when available)
//   - trace.json       (live OS dependency trace, when traced or incomplete)
//   - diagnostics.json (structured diagnostics, when non-empty)
//   - tests.json       (structured test results, when non-empty)
//
// Bundles are written for passing, failing, partial, and uncached runs alike
// without polluting trusted cache lookup tables.
func (s *DiskStore) WriteArtifactBundle(scope string, res *graph.ActionResult) (string, error) {
	if s == nil || res == nil || strings.TrimSpace(res.ActionKey) == "" {
		return "", nil
	}
	if err := s.ensureOwnedDataRoot(); err != nil {
		return "", err
	}
	rawScope := canonicalScope(scope)
	bundleDir := s.artifactBundleDir(rawScope, res.Target, res.ActionKey)
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir artifact bundle: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(bundleDir, artifactBundleMarkerFile), []byte(artifactBundleMarkerBody)); err != nil {
		return "", err
	}

	bundleFiles := []string{"SUMMARY.md", "output.log", "action.json"}

	// 1. output.log
	if err := writeFileAtomic(filepath.Join(bundleDir, "output.log"), []byte(res.RawLog)); err != nil {
		return "", err
	}

	// 2. inputs.json
	if res.KeyInputs != nil {
		if data, err := json.MarshalIndent(res.KeyInputs, "", "  "); err == nil {
			if err := writeFileAtomic(filepath.Join(bundleDir, "inputs.json"), append(data, '\n')); err == nil {
				bundleFiles = append(bundleFiles, "inputs.json")
			}
		}
	}

	// 3. trace.json
	if res.TraceIncomplete || len(res.ObservedReads) > 0 || len(res.ObservedReaddirs) > 0 || len(res.ObservedNegativeLookups) > 0 {
		tr := ArtifactTraceRecord{
			Target:                  res.Target,
			ActionKey:               res.ActionKey,
			InputCompleteness:       string(res.InputCompleteness),
			TracePolicyVersion:      res.TracePolicyVersion,
			TraceIncomplete:         res.TraceIncomplete,
			TraceReason:             res.TraceReason,
			ObservedReads:           res.ObservedReads,
			ObservedReaddirs:        res.ObservedReaddirs,
			ObservedNegativeLookups: res.ObservedNegativeLookups,
		}
		if data, err := json.MarshalIndent(tr, "", "  "); err == nil {
			if err := writeFileAtomic(filepath.Join(bundleDir, "trace.json"), append(data, '\n')); err == nil {
				bundleFiles = append(bundleFiles, "trace.json")
			}
		}
	}

	// 4. diagnostics.json
	if len(bytes.TrimSpace(res.DiagnosticsJSON)) > 0 && string(bytes.TrimSpace(res.DiagnosticsJSON)) != "null" && string(bytes.TrimSpace(res.DiagnosticsJSON)) != "[]" {
		pretty := prettyJSONBytes(res.DiagnosticsJSON)
		if err := writeFileAtomic(filepath.Join(bundleDir, "diagnostics.json"), pretty); err == nil {
			bundleFiles = append(bundleFiles, "diagnostics.json")
		}
	}

	// 5. tests.json
	if len(bytes.TrimSpace(res.TestResultsJSON)) > 0 && string(bytes.TrimSpace(res.TestResultsJSON)) != "null" && string(bytes.TrimSpace(res.TestResultsJSON)) != "[]" {
		pretty := prettyJSONBytes(res.TestResultsJSON)
		if err := writeFileAtomic(filepath.Join(bundleDir, "tests.json"), pretty); err == nil {
			bundleFiles = append(bundleFiles, "tests.json")
		}
	}

	sort.Strings(bundleFiles)

	// 6. action.json
	meta := ArtifactActionMetadata{
		SchemaVersion:     res.SchemaVersion,
		ActionHandle:      ActionHandle(res.ActionKey),
		ActionKey:         res.ActionKey,
		Target:            res.Target,
		Kind:              res.Kind,
		Scope:             rawScope,
		ExitCode:          res.ExitCode,
		DurationMs:        res.DurationMs,
		Coverage:          res.Coverage,
		Evidence:          res.Evidence,
		InputCompleteness: res.InputCompleteness,
		TraceIncomplete:   res.TraceIncomplete,
		ReuseCode:         res.ReuseCode,
		ReuseReason:       res.ReuseReason,
		Provenance:        res.Provenance,
		BaselineActionKey: res.BaselineActionKey,
		CreatedAt:         res.CreatedAt,
		OutputDigests:     res.OutputDigests,
		BundleFiles:       bundleFiles,
	}
	if data, err := json.MarshalIndent(meta, "", "  "); err == nil {
		if err := writeFileAtomic(filepath.Join(bundleDir, "action.json"), append(data, '\n')); err != nil {
			return "", err
		}
	}

	// 7. SUMMARY.md
	summary := renderArtifactSummaryMarkdown(rawScope, res, bundleFiles)
	if err := writeFileAtomic(filepath.Join(bundleDir, "SUMMARY.md"), []byte(summary)); err != nil {
		return "", err
	}

	// Index by handle and by target so `gs build artifacts <handle|target>` resolves
	// passing, failing, partial, and uncached runs alike.
	if h, ok := parseHandleHex(ActionHandle(res.ActionKey)); ok {
		_ = writeFileAtomic(s.artifactIndexHandlePath(rawScope, h), []byte(bundleDir))
	}
	if strings.TrimSpace(res.Target) != "" {
		_ = writeFileAtomic(s.artifactIndexTargetPath(rawScope, res.Target), []byte(bundleDir))
	}

	return bundleDir, nil
}

// ArtifactDir resolves a handle ("act_..."), full ActionKey ("sha256:..."), or
// target address to its local human-readable artifact bundle directory.
func (s *DiskStore) ArtifactDir(scope, ref string) (string, bool) {
	if s == nil || strings.TrimSpace(ref) == "" {
		return "", false
	}
	trimmed := strings.TrimSpace(ref)
	checkIndex := func(indexPath string) (string, bool) {
		data, err := os.ReadFile(indexPath)
		if err != nil {
			return "", false
		}
		dir := strings.TrimSpace(string(data))
		if dir == "" {
			return "", false
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir, true
		}
		return "", false
	}

	scopesToTry := []string{scope}
	if sanitizeScope(scope) != "main" {
		scopesToTry = append(scopesToTry, "main")
	}

	if strings.HasPrefix(trimmed, "sha256:") {
		if h, ok := parseHandleHex(ActionHandle(trimmed)); ok {
			for _, sc := range scopesToTry {
				if dir, ok := checkIndex(s.artifactIndexHandlePath(sc, h)); ok {
					return dir, true
				}
			}
		}
		return "", false
	}
	if strings.HasPrefix(trimmed, "act_") {
		if h, ok := parseHandleHex(trimmed); ok {
			for _, sc := range scopesToTry {
				if dir, ok := checkIndex(s.artifactIndexHandlePath(sc, h)); ok {
					return dir, true
				}
			}
		}
		return "", false
	}
	for _, sc := range scopesToTry {
		if dir, ok := checkIndex(s.artifactIndexTargetPath(sc, trimmed)); ok {
			return dir, true
		}
	}
	return "", false
}

func prettyJSONBytes(raw []byte) []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, bytes.TrimSpace(raw), "", "  "); err != nil {
		return append(bytes.TrimSpace(raw), '\n')
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

func renderArtifactSummaryMarkdown(scope string, res *graph.ActionResult, bundleFiles []string) string {
	var b strings.Builder
	handle := ActionHandle(res.ActionKey)
	status := "PASS"
	if res.ExitCode != 0 {
		status = "FAIL"
	}

	fmt.Fprintf(&b, "# %s (`%s`)\n\n", res.Target, handle)
	b.WriteString("| Field | Value |\n")
	b.WriteString("| --- | --- |\n")
	fmt.Fprintf(&b, "| Status | **%s** (exit %d) |\n", status, res.ExitCode)
	fmt.Fprintf(&b, "| Kind | `%s` |\n", res.Kind)
	fmt.Fprintf(&b, "| Scope | `%s` |\n", scope)
	fmt.Fprintf(&b, "| Duration | `%dms` |\n", res.DurationMs)
	fmt.Fprintf(&b, "| Action Key | `%s` |\n", res.ActionKey)
	if res.Coverage != "" {
		fmt.Fprintf(&b, "| Coverage | `%s` |\n", res.Coverage)
	}
	if res.Evidence != "" {
		fmt.Fprintf(&b, "| Evidence | `%s` |\n", res.Evidence)
	}
	if res.InputCompleteness != "" {
		fmt.Fprintf(&b, "| Input Completeness | `%s` |\n", res.InputCompleteness)
	}
	if res.ReuseCode != "" || res.ReuseReason != "" {
		fmt.Fprintf(&b, "| Reuse Policy | `%s` — %s |\n", res.ReuseCode, res.ReuseReason)
	}
	if res.Provenance != "" {
		fmt.Fprintf(&b, "| Provenance | `%s` |\n", res.Provenance)
	}
	if res.CreatedAt != "" {
		fmt.Fprintf(&b, "| Recorded At | `%s` |\n", res.CreatedAt)
	}
	b.WriteString("\n")

	if res.KeyInputs != nil {
		b.WriteString("## Execution & Inputs\n\n")
		if res.KeyInputs.ToolchainDigest != "" || res.KeyInputs.Platform != "" {
			fmt.Fprintf(&b, "- **Toolchain / Platform:** `%s` (`%s`)\n", res.KeyInputs.ToolchainDigest, res.KeyInputs.Platform)
		}
		if len(res.KeyInputs.Command) > 0 {
			fmt.Fprintf(&b, "- **Command:** `%s`\n", strings.Join(res.KeyInputs.Command, " "))
		}
		fmt.Fprintf(&b, "- **Tracked Inputs:** %d files, %d dependency digests (see `inputs.json`)\n", len(res.KeyInputs.InputFiles), len(res.KeyInputs.DepDigests))
		if res.KeyInputs.WorkspaceSnapshotDigest != "" {
			fmt.Fprintf(&b, "- **Workspace Snapshot Digest:** `%s`\n", res.KeyInputs.WorkspaceSnapshotDigest)
		}
		if len(res.KeyInputs.Env) > 0 {
			keys := make([]string, 0, len(res.KeyInputs.Env))
			for k := range res.KeyInputs.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%s", k, res.KeyInputs.Env[k]))
			}
			fmt.Fprintf(&b, "- **Effective Env:** `%s`\n", strings.Join(parts, " "))
		}
		b.WriteString("\n")
	}

	// Diagnostics preview.
	if len(bytes.TrimSpace(res.DiagnosticsJSON)) > 0 {
		var diags []struct {
			Severity  string `json:"severity"`
			File      string `json:"file"`
			StartLine int    `json:"start_line"`
			StartCol  int    `json:"start_col"`
			Message   string `json:"message"`
		}
		if json.Unmarshal(res.DiagnosticsJSON, &diags) == nil && len(diags) > 0 {
			fmt.Fprintf(&b, "## Diagnostics (%d)\n\n", len(diags))
			limit := len(diags)
			if limit > 25 {
				limit = 25
			}
			for _, d := range diags[:limit] {
				loc := d.File
				if d.StartLine > 0 {
					loc = fmt.Sprintf("%s:%d", loc, d.StartLine)
					if d.StartCol > 0 {
						loc = fmt.Sprintf("%s:%d", loc, d.StartCol)
					}
				}
				if loc != "" {
					fmt.Fprintf(&b, "- **[%s]** `%s`: %s\n", d.Severity, loc, strings.TrimSpace(d.Message))
				} else {
					fmt.Fprintf(&b, "- **[%s]** %s\n", d.Severity, strings.TrimSpace(d.Message))
				}
			}
			if len(diags) > limit {
				fmt.Fprintf(&b, "- ...and %d more (see `diagnostics.json`)\n", len(diags)-limit)
			}
			b.WriteString("\n")
		}
	}

	// Test results preview.
	if len(bytes.TrimSpace(res.TestResultsJSON)) > 0 {
		var tests []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS int64  `json:"duration_ms"`
		}
		if json.Unmarshal(res.TestResultsJSON, &tests) == nil && len(tests) > 0 {
			passed, failed, skipped := 0, 0, 0
			var failedNames []string
			for _, tr := range tests {
				switch tr.Status {
				case "pass":
					passed++
				case "fail":
					failed++
					failedNames = append(failedNames, tr.Name)
				case "skip":
					skipped++
				}
			}
			fmt.Fprintf(&b, "## Tests (%d total: %d passed, %d failed, %d skipped)\n\n", len(tests), passed, failed, skipped)
			if len(failedNames) > 0 {
				sort.Strings(failedNames)
				b.WriteString("Failing tests:\n")
				for _, name := range failedNames {
					fmt.Fprintf(&b, "- `%s`\n", name)
				}
				b.WriteString("\n")
			}
		}
	}

	// Live dependency trace summary.
	if res.TraceIncomplete || len(res.ObservedReads) > 0 || len(res.ObservedReaddirs) > 0 || len(res.ObservedNegativeLookups) > 0 {
		b.WriteString("## Live Dependency Trace\n\n")
		fmt.Fprintf(&b, "- **Trace Incomplete:** `%v`\n", res.TraceIncomplete)
		fmt.Fprintf(&b, "- **Observed File Reads:** %d\n", len(res.ObservedReads))
		fmt.Fprintf(&b, "- **Observed Directory Listings:** %d\n", len(res.ObservedReaddirs))
		fmt.Fprintf(&b, "- **Observed Negative Lookups (`ENOENT`):** %d\n", len(res.ObservedNegativeLookups))
		if len(res.ObservedReads) > 0 {
			b.WriteString("\nSample observed reads (see `trace.json` for full list):\n")
			limit := len(res.ObservedReads)
			if limit > 15 {
				limit = 15
			}
			for _, r := range res.ObservedReads[:limit] {
				fmt.Fprintf(&b, "- `%s` (`%s`)\n", r.Path, r.SHA256)
			}
		}
		if len(res.ObservedNegativeLookups) > 0 {
			b.WriteString("\nObserved negative lookups:\n")
			limit := len(res.ObservedNegativeLookups)
			if limit > 15 {
				limit = 15
			}
			for _, neg := range res.ObservedNegativeLookups[:limit] {
				fmt.Fprintf(&b, "- `%s`\n", neg)
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## Bundle Files\n\n")
	for _, f := range bundleFiles {
		fmt.Fprintf(&b, "- `%s`\n", f)
	}
	return b.String()
}
