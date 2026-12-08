package auto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const localCICacheRelPath = ".gs/local-ci-cache.json"

func readWorkspaceBaseCommit(root, fallback string) string {
	raw, err := os.ReadFile(filepath.Join(root, ".gs", "state.json"))
	if err == nil {
		var st workspace.State
		if json.Unmarshal(raw, &st) == nil && strings.TrimSpace(st.BaseCommitID) != "" {
			return strings.TrimSpace(st.BaseCommitID)
		}
	}
	return strings.TrimSpace(fallback)
}

type localCICacheFile struct {
	Version     int                   `json:"version"`
	Fingerprint string                `json:"fingerprint"`
	CreatedAt   string                `json:"created_at"`
	Runs        []localCICachedResult `json:"runs"`
}

type localCICachedResult struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	ExitCode       int32  `json:"exit_code"`
	Summary        string `json:"summary,omitempty"`
	Log            string `json:"log,omitempty"`
	Runtime        string `json:"runtime"`
	DockerfileHash string `json:"dockerfile_hash,omitempty"`
}

// WorkspaceEditsFingerprint computes a deterministic SHA-256 fingerprint for a
// workspace's base commit and current FileEdits so `gs create` / `gs modify`
// can reuse exact containerized results from a preceding `gs ci` run without
// re-executing containers.
func WorkspaceEditsFingerprint(baseCommitID string, edits []*corev1.FileEdit) string {
	h := sha256.New()
	fmt.Fprintf(h, "gitslice-local-ci-v1\nbase:%s\n", strings.TrimSpace(baseCommitID))
	type normEdit struct {
		op, path, oldPath, hash string
		mode                    uint32
	}
	norm := make([]normEdit, 0, len(edits))
	for _, e := range edits {
		if e == nil {
			continue
		}
		norm = append(norm, normEdit{
			op:      strings.TrimSpace(e.GetOp()),
			path:    strings.TrimSpace(e.GetPath()),
			oldPath: strings.TrimSpace(e.GetOldPath()),
			hash:    strings.TrimSpace(e.GetContentHash()),
			mode:    e.GetMode(),
		})
	}
	sort.Slice(norm, func(i, j int) bool {
		if norm[i].path != norm[j].path {
			return norm[i].path < norm[j].path
		}
		if norm[i].op != norm[j].op {
			return norm[i].op < norm[j].op
		}
		return norm[i].oldPath < norm[j].oldPath
	})
	for _, e := range norm {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%o\n", e.op, e.path, e.oldPath, e.hash, e.mode)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// SaveLocalCICache persists verified containerized `gs ci` results under
// <workspaceRoot>/.gs/local-ci-cache.json keyed by fingerprint. Host-mode and
// unrunnable results are never cached for upload.
func SaveLocalCICache(workspaceRoot, fingerprint string, results []WorkspaceCheckResult) error {
	if strings.TrimSpace(workspaceRoot) == "" || strings.TrimSpace(fingerprint) == "" {
		return nil
	}
	var cached []localCICachedResult
	for _, r := range results {
		if r.Unrunnable || !strings.EqualFold(strings.TrimSpace(r.Runtime), "container") {
			continue
		}
		cached = append(cached, localCICachedResult{
			Name:           r.Name,
			Status:         r.Status,
			ExitCode:       r.ExitCode,
			Summary:        oneLineSummary(r.Summary),
			Log:            r.Log,
			Runtime:        "container",
			DockerfileHash: r.DockerfileHash,
		})
	}
	cachePath := filepath.Join(workspaceRoot, filepath.FromSlash(localCICacheRelPath))
	if len(cached) == 0 {
		_ = os.Remove(cachePath)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	payload, err := json.Marshal(localCICacheFile{
		Version:     1,
		Fingerprint: fingerprint,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Runs:        cached,
	})
	if err != nil {
		return err
	}
	tmp := cachePath + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cachePath)
}

// LoadLocalCICache returns cached containerized BundledCheckRuns if
// <workspaceRoot>/.gs/local-ci-cache.json matches fingerprint.
func LoadLocalCICache(workspaceRoot, fingerprint string) []*corev1.BundledCheckRun {
	if strings.TrimSpace(workspaceRoot) == "" || strings.TrimSpace(fingerprint) == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(workspaceRoot, filepath.FromSlash(localCICacheRelPath)))
	if err != nil {
		return nil
	}
	var file localCICacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil
	}
	if file.Version != 1 || file.Fingerprint != fingerprint || len(file.Runs) == 0 {
		return nil
	}
	out := make([]*corev1.BundledCheckRun, 0, len(file.Runs))
	for _, r := range file.Runs {
		if !strings.EqualFold(strings.TrimSpace(r.Runtime), "container") {
			continue
		}
		out = append(out, &corev1.BundledCheckRun{
			Name:           r.Name,
			Status:         r.Status,
			ExitCode:       r.ExitCode,
			Summary:        r.Summary,
			Log:            r.Log,
			Runtime:        "container",
			DockerfileHash: r.DockerfileHash,
		})
	}
	return out
}

// ResolveBundledCheckRuns returns containerized BundledCheckRuns to upload with
// a patchset:
//   - If noLocalCI is true, returns nil.
//   - If matching containerized results exist in .gs/local-ci-cache.json (from a
//     prior `gs ci` on the exact same workspace edits), reuses them at zero cost.
//   - Otherwise, when runLocalCI is true, runs workspace checks locally in their
//     containers, caches the results, and returns the containerized runs.
func ResolveBundledCheckRuns(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	ws workspace.Config,
	baseCommitID string,
	edits []*corev1.FileEdit,
	runLocalCI bool,
	noLocalCI bool,
) ([]*corev1.BundledCheckRun, error) {
	if noLocalCI || len(edits) == 0 {
		return nil, nil
	}
	root, err := workspaceRoot(app)
	if err != nil {
		return nil, err
	}
	fp := WorkspaceEditsFingerprint(baseCommitID, edits)
	if cached := LoadLocalCICache(root, fp); len(cached) > 0 {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "attached %d local container check result(s) from gs ci cache\n", len(cached))
		}
		return cached, nil
	}
	if !runLocalCI {
		return nil, nil
	}
	changedPaths := changedPathsFromEdits(edits)
	includedPaths := append([]string{}, ws.IncludedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	results, err := runWorkspaceChecks(ctx, app, root, ws, includedPaths, changedPaths)
	if err != nil {
		return nil, err
	}
	_ = SaveLocalCICache(root, fp, results)

	var bundled []*corev1.BundledCheckRun
	var leftToCI []WorkspaceCheckResult
	for _, r := range results {
		if r.Unrunnable || !strings.EqualFold(strings.TrimSpace(r.Runtime), "container") {
			leftToCI = append(leftToCI, r)
			continue
		}
		run := bundledCheckRunFromWorkspaceResult(r)
		bundled = append(bundled, run)
		printCaptureCheckSummary(app, opts, run)
	}
	for _, result := range leftToCI {
		if !opts.Quiet && !opts.JSONOutput() {
			reason := oneLineSummary(result.Summary)
			if reason == "" && strings.EqualFold(strings.TrimSpace(result.Runtime), "host") {
				reason = "host-mode check; only containerized runs are uploaded"
			}
			fmt.Fprintf(app.Stdout(), "check %s: left to the CI daemon (%s)\n", result.Name, reason)
		}
	}
	return bundled, nil
}
