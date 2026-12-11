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
	SetupMs        int64  `json:"setup_ms,omitempty"`
	RunMs          int64  `json:"run_ms,omitempty"`
	Cached         bool   `json:"cached,omitempty"`
	Runtime        string `json:"runtime,omitempty"`
	DockerfileHash string `json:"dockerfile_hash,omitempty"`
	ViaRunner      string `json:"via_runner,omitempty"`
	Unrunnable     bool   `json:"unrunnable,omitempty"`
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

// SaveLocalCICache persists local `gs ci` results under
// <workspaceRoot>/.gs/local-ci-cache.json keyed by fingerprint so `gs ci logs`
// can display full logs and `gs create` / `gs modify` can reuse verified
// containerized runs. LoadLocalCICache strictly filters to containerized runs
// so host-mode and unrunnable results are never uploaded.
func SaveLocalCICache(workspaceRoot, fingerprint string, results []WorkspaceCheckResult) error {
	if strings.TrimSpace(workspaceRoot) == "" || strings.TrimSpace(fingerprint) == "" {
		return nil
	}
	var cached []localCICachedResult
	for _, r := range results {
		if r.Status == "skipped" || r.OutOfSlice {
			continue
		}
		cached = append(cached, localCICachedResult{
			Name:           r.Name,
			Status:         r.Status,
			ExitCode:       r.ExitCode,
			Summary:        oneLineSummary(r.Summary),
			Log:            r.Log,
			SetupMs:        r.SetupMs,
			RunMs:          r.RunMs,
			Cached:         r.Cached,
			Runtime:        strings.TrimSpace(r.Runtime),
			DockerfileHash: r.DockerfileHash,
			ViaRunner:      r.ViaRunner,
			Unrunnable:     r.Unrunnable,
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

func readLocalCICacheFile(workspaceRoot string) (localCICacheFile, bool, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return localCICacheFile{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(workspaceRoot, filepath.FromSlash(localCICacheRelPath)))
	if err != nil {
		if os.IsNotExist(err) {
			return localCICacheFile{}, false, nil
		}
		return localCICacheFile{}, false, err
	}
	var file localCICacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return localCICacheFile{}, true, err
	}
	if file.Version != 1 {
		return localCICacheFile{}, true, fmt.Errorf("unsupported local CI cache version %d", file.Version)
	}
	return file, true, nil
}

// LoadLocalCICache returns cached containerized BundledCheckRuns if
// <workspaceRoot>/.gs/local-ci-cache.json matches fingerprint.
func LoadLocalCICache(workspaceRoot, fingerprint string) []*corev1.BundledCheckRun {
	runs, _ := LoadLocalCICacheWithStatus(workspaceRoot, fingerprint)
	return runs
}

// LoadLocalCICacheWithStatus returns cached containerized BundledCheckRuns when
// the cache matches fingerprint, or a human-readable missReason when a cache
// file exists on disk but could not be reused.
func LoadLocalCICacheWithStatus(workspaceRoot, fingerprint string) ([]*corev1.BundledCheckRun, string) {
	if strings.TrimSpace(workspaceRoot) == "" || strings.TrimSpace(fingerprint) == "" {
		return nil, ""
	}
	file, exists, err := readLocalCICacheFile(workspaceRoot)
	if !exists {
		return nil, ""
	}
	if err != nil {
		return nil, "cache file could not be read"
	}
	if len(file.Runs) == 0 {
		return nil, ""
	}
	if file.Fingerprint != fingerprint {
		return nil, "workspace edits changed since last gs ci"
	}
	out := make([]*corev1.BundledCheckRun, 0, len(file.Runs))
	for _, r := range file.Runs {
		if r.Unrunnable || !strings.EqualFold(strings.TrimSpace(r.Runtime), "container") {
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
	if len(out) == 0 {
		return nil, "last gs ci had no containerized check results"
	}
	return out, ""
}

// ResolveBundledCheckRuns returns containerized BundledCheckRuns to upload with
// a patchset:
//   - If noLocalCI is true, returns nil.
//   - If matching containerized results exist in .gs/local-ci-cache.json (from a
//     prior `gs ci` on the exact same cumulative workspace edits), reuses them
//     at zero cost.
//   - Otherwise, when runLocalCI is true, runs workspace checks locally in their
//     containers, caches the results, and returns the containerized runs.
//
// cacheBaseCommitID and cacheEdits describe the effective cumulative workspace
// edits relative to the workspace base snapshot (matching `gs ci`), while
// patchsetEdits are the edits belonging to the patchset itself. When cacheEdits
// is nil, patchsetEdits is used for both.
func ResolveBundledCheckRuns(
	app clibase.App,
	ctx context.Context,
	opts clibase.Options,
	ws workspace.Config,
	cacheBaseCommitID string,
	cacheEdits []*corev1.FileEdit,
	patchsetEdits []*corev1.FileEdit,
	runLocalCI bool,
	noLocalCI bool,
) ([]*corev1.BundledCheckRun, error) {
	if len(patchsetEdits) == 0 {
		patchsetEdits = cacheEdits
	}
	if len(cacheEdits) == 0 {
		cacheEdits = patchsetEdits
	}
	if noLocalCI || len(patchsetEdits) == 0 {
		return nil, nil
	}
	root, err := workspaceRoot(app)
	if err != nil {
		return nil, err
	}
	fp := WorkspaceEditsFingerprint(cacheBaseCommitID, cacheEdits)
	cached, missReason := LoadLocalCICacheWithStatus(root, fp)
	if len(cached) > 0 {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "attached %d local container check result(s) from gs ci cache\n", len(cached))
		}
		return cached, nil
	}
	if !runLocalCI {
		if missReason != "" && !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "local CI cache skipped: %s (rerun gs ci or pass --local-ci)\n", missReason)
		}
		return nil, nil
	}
	changedPaths := changedPathsFromEdits(patchsetEdits)
	includedPaths := append([]string{}, ws.IncludedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	results, err := runWorkspaceChecks(ctx, app, opts, root, ws, includedPaths, changedPaths, CIOptions{})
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
