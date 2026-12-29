package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/workflowspec"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// LocalCheckSpec bundles a resolved workflowspec.ExecSpec with its v2 check
// keys and deterministic container spec digest for local attestation upload.
type LocalCheckSpec struct {
	Exec                workflowspec.ExecSpec
	CheckKeys           []string
	ContainerSpecDigest string
}

func isContainerizedExecSpec(spec workflowspec.ExecSpec) bool {
	return strings.TrimSpace(spec.Image) != "" || spec.Build != nil || len(spec.Setup) > 0
}

// WorkspaceCheckResult records the outcome of running a single v2 check locally
// in a workspace.
type WorkspaceCheckResult struct {
	Name                string   `json:"name"`
	CheckKeys           []string `json:"check_keys,omitempty"`
	Status              string   `json:"status"`
	ExitCode            int32    `json:"exit_code"`
	Summary             string   `json:"summary,omitempty"`
	Log                 string   `json:"log,omitempty"`
	SetupMs             int64    `json:"setup_ms,omitempty"`
	RunMs               int64    `json:"run_ms,omitempty"`
	Cached              bool     `json:"cached,omitempty"`
	Runtime             string   `json:"runtime,omitempty"`
	DockerfileHash      string   `json:"dockerfile_hash,omitempty"`
	ContainerSpecDigest string   `json:"container_spec_digest,omitempty"`
	ViaRunner           string   `json:"via_runner,omitempty"`
	OutOfSlice          bool     `json:"out_of_slice,omitempty"`
	// Unrunnable: this machine cannot run the check (no container runtime).
	Unrunnable bool `json:"unrunnable,omitempty"`
}

// CIOutput is the structured JSON output of `gs ci`.
type CIOutput struct {
	Workspace        string                 `json:"workspace"`
	ChangedPathCount int                    `json:"changed_path_count"`
	ChangedPaths     []string               `json:"changed_paths"`
	Results          []WorkspaceCheckResult `json:"results"`
}

const maxLocalDefaultContainerCPUs = 8

var hostNumCPU = runtime.NumCPU

// CIOptions configures local `gs ci` execution.
type CIOptions struct {
	Stream bool
	CPUs   string
	Memory string
}

// Validate checks explicit CLI resource overrides on `gs ci`.
func (o CIOptions) Validate() error {
	if raw := strings.TrimSpace(o.CPUs); raw != "" {
		if _, err := workflowspec.ParseCPUs(raw); err != nil {
			return clibase.UserError("invalid_args", fmt.Sprintf("invalid --cpus %q: %v", raw, err), "Pass a positive CPU count such as --cpus 4 or --cpus 8.")
		}
	}
	if raw := strings.TrimSpace(o.Memory); raw != "" {
		if _, err := workflowspec.ParseMemoryBytes(raw); err != nil {
			return clibase.UserError("invalid_args", fmt.Sprintf("invalid --memory %q: %v", raw, err), "Pass a memory size such as --memory 4g or --memory 8g.")
		}
	}
	return nil
}

func localDefaultContainerCPUs() string {
	n := hostNumCPU()
	if n < 1 {
		n = 1
	}
	if n > maxLocalDefaultContainerCPUs {
		n = maxLocalDefaultContainerCPUs
	}
	return workflowspec.FormatCPUs(float64(n))
}

func applyLocalCheckResources(spec *workflowspec.ExecSpec, cfg workspace.UserConfig, ciOpts CIOptions) {
	if spec == nil || !isContainerizedExecSpec(*spec) {
		return
	}
	if raw := strings.TrimSpace(ciOpts.CPUs); raw != "" {
		if parsed, err := workflowspec.ParseCPUs(raw); err == nil {
			spec.CPUs = workflowspec.FormatCPUs(parsed)
		}
	} else if raw := strings.TrimSpace(cfg.LocalCICPUs); raw != "" {
		if parsed, err := workflowspec.ParseCPUs(raw); err == nil {
			spec.CPUs = workflowspec.FormatCPUs(parsed)
		}
	} else if strings.TrimSpace(spec.CPUs) == "" {
		spec.CPUs = localDefaultContainerCPUs()
	}

	if raw := strings.TrimSpace(ciOpts.Memory); raw != "" {
		if parsed, err := workflowspec.ParseMemoryBytes(raw); err == nil {
			spec.Memory = workflowspec.FormatMemoryBytes(parsed)
		}
	} else if raw := strings.TrimSpace(cfg.LocalCIMemory); raw != "" {
		if parsed, err := workflowspec.ParseMemoryBytes(raw); err == nil {
			spec.Memory = workflowspec.FormatMemoryBytes(parsed)
		}
	}
}

func rebaseExecSpecForWorkspace(ws workspace.Config, spec workflowspec.ExecSpec) workflowspec.ExecSpec {
	if !workspace.IsFlat(ws) {
		return spec
	}
	rebasePath := func(logical string) string {
		trimmed := strings.TrimSpace(logical)
		if trimmed == "" || trimmed == "." {
			return trimmed
		}
		rel, err := workspace.RelPath(ws, cleanDiskLogicalPath(trimmed))
		if err != nil {
			return trimmed
		}
		if rel == "" || rel == "." {
			return "/"
		}
		return "/" + strings.TrimPrefix(rel, "/")
	}
	spec.WorkingDir = rebasePath(spec.WorkingDir)
	if spec.Build != nil {
		buildCopy := *spec.Build
		buildCopy.ContextDir = rebasePath(buildCopy.ContextDir)
		spec.Build = &buildCopy
	}
	return spec
}

// RunCI executes local workspace checks for uncommitted workspace edits (`gs ci`).
func RunCI(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	return RunCIWithOptions(app, deps, ctx, opts, CIOptions{})
}

// RunCIWithOptions executes local workspace checks with explicit CIOptions.
func RunCIWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, ciOpts CIOptions) error {
	if err := ciOpts.Validate(); err != nil {
		return err
	}
	if deps.WorkspaceSnapshotEdits == nil {
		return clibase.UserError("internal_error", "workspace edit scanner is not configured", "")
	}
	root, err := workspaceRoot(app)
	if err != nil {
		return err
	}
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	edits, err := deps.WorkspaceSnapshotEdits(ctx, ws)
	if err != nil {
		return err
	}
	changedPaths := changedPathsFromEdits(edits)
	results, err := runWorkspaceChecks(ctx, app, opts, root, ws, ws.IncludedPaths, changedPaths, ciOpts)
	if err != nil {
		return err
	}
	baseCommit := readWorkspaceBaseCommit(root, ws.BaseCommitID)
	_ = SaveLocalCICache(root, WorkspaceEditsFingerprint(baseCommit, edits), results)

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, CIOutput{
			Workspace:        ws.Account + "/" + ws.Slice,
			ChangedPathCount: len(changedPaths),
			ChangedPaths:     changedPaths,
			Results:          results,
		})
	}
	if !opts.Quiet {
		if len(changedPaths) == 0 {
			fmt.Fprintln(app.Stdout(), "no changes to check")
		}
		for _, result := range results {
			printCICheckSummary(app, result)
			if !ciOpts.Stream {
				printCIFailureLog(app, opts, result)
			}
		}
	}
	if workspaceChecksFailed(results) {
		return clibase.UserError("ci_failed", "one or more checks failed", "Inspect full output with gs ci logs, fix failing checks, and rerun gs ci.")
	}
	return nil
}

// CaptureLocalAttestations executes runnable local workspace checks and returns
// LocalCheckAttestation records for attachment to UpdateChangesetRequest.LocalAttestations
// (never creating a WorkflowRun — invariant C8).
func CaptureLocalAttestations(app clibase.App, ctx context.Context, opts clibase.Options, ws workspace.Config, changedPaths []string) ([]*corev1.LocalCheckAttestation, error) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	root, err := workspaceRoot(app)
	if err != nil {
		return nil, err
	}
	includedPaths := append([]string{}, ws.IncludedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	results, err := runWorkspaceChecks(ctx, app, opts, root, ws, includedPaths, changedPaths, CIOptions{})
	if err != nil {
		return nil, err
	}

	attestations, leftToCI := BuildLocalAttestations(results)
	for _, att := range attestations {
		printCaptureAttestationSummary(app, opts, att)
	}
	for _, result := range leftToCI {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stdout(), "check %s: left to the CI runner (%s)\n", result.Name, oneLineSummary(result.Summary))
		}
	}
	return attestations, nil
}

func printCICheckSummary(app clibase.App, result WorkspaceCheckResult) {
	status := result.Status
	if result.OutOfSlice {
		fmt.Fprintf(app.Stdout(), "%s: skipped-locally (requires files outside workspace slice; runs on remote CI)\n", result.Name)
		return
	}
	details := ciCheckDetails(result)
	if details == "" {
		fmt.Fprintf(app.Stdout(), "%s: %s\n", result.Name, status)
		return
	}
	fmt.Fprintf(app.Stdout(), "%s: %s (%s)\n", result.Name, status, details)
}

func ciCheckDetails(result WorkspaceCheckResult) string {
	if result.Status == "skipped" {
		return result.Summary
	}
	parts := []string{}
	if result.ViaRunner != "" {
		parts = append(parts, "via runner")
	}
	if result.Cached {
		parts = append(parts, "setup cached")
	} else if result.SetupMs > 0 {
		parts = append(parts, "setup "+formatCheckDuration(result.SetupMs))
	}
	parts = append(parts, "run "+formatCheckDuration(result.RunMs))
	if summary := strings.TrimSpace(result.Summary); summary != "" && summary != "exit 0" {
		parts = append(parts, summary)
	}
	return strings.Join(parts, ", ")
}

func formatCheckDuration(ms int64) string {
	if ms <= 0 {
		return "0ms"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

func workspaceChecksFailed(results []WorkspaceCheckResult) bool {
	for _, result := range results {
		switch result.Status {
		case "failed", "errored":
			return true
		}
	}
	return false
}

func executeLocalWorkspaceCheck(
	ctx context.Context,
	app clibase.App,
	opts clibase.Options,
	root string,
	ws workspace.Config,
	spec workflowspec.ExecSpec,
	warnedDepDirs map[string]bool,
	stream bool,
) (checkexec.Result, string, error) {
	runRoot := root
	if isContainerizedExecSpec(spec) && strings.TrimSpace(os.Getenv("GITSLICE_LOCAL_CI_IN_PLACE")) != "1" {
		snapDir, untrackedDepDirs, cleanup, err := materializeCleanLocalCISnapshot(root, ws)
		if err != nil {
			return checkexec.Result{}, "", err
		}
		defer cleanup()
		if app != nil && !opts.Quiet && !opts.JSONOutput() {
			for _, dir := range untrackedDepDirs {
				if warnedDepDirs != nil && warnedDepDirs[dir] {
					continue
				}
				if warnedDepDirs != nil {
					warnedDepDirs[dir] = true
				}
				fmt.Fprintf(app.Stderr(), "warning: untracked host directory %s was copied into the local CI snapshot because it is not matched by .gitignore; add it to .gitignore so host dependencies do not slow snapshots or shadow container dependencies\n", dir)
			}
		}
		runRoot = snapDir
	}

	streamLive := stream && app != nil && !opts.Quiet && !opts.JSONOutput()
	if !streamLive && isContainerizedExecSpec(spec) && app != nil {
		sockPath := runnerd.ResolveEventsSocketPath("", app.HomeDir(), app.Getenv)
		if sockPath != "" {
			if cfg, err := app.ReadPartialUserConfig(); err == nil && strings.TrimSpace(cfg.Token) != "" && strings.TrimSpace(cfg.ServerAddr) != "" {
				res, daemonID, sockErr := runnerd.RunLocalCheckViaSocket(ctx, sockPath, cfg.ServerAddr, cfg.Token, runRoot, spec)
				if sockErr == nil {
					return res, daemonID, nil
				}
				if !errors.Is(sockErr, runnerd.ErrLocalRunnerUnavailable) {
					return checkexec.Result{}, daemonID, sockErr
				}
			}
		}
	}
	runCtx := ctx
	if streamLive {
		runCtx = checkexec.WithLiveOutput(ctx, app.Stdout())
	}
	res, err := checkexec.Run(runCtx, runRoot, spec)
	return res, "", err
}

func runWorkspaceChecks(ctx context.Context, app clibase.App, opts clibase.Options, root string, ws workspace.Config, includedPaths, changedPaths []string, ciOpts CIOptions) ([]WorkspaceCheckResult, error) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	includedPaths = append([]string{}, includedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	diskReader := WorkspaceDiskTreeReader{Root: root, IncludedPaths: includedPaths}
	runnable, skippedList := ResolveLocalBashChecks(ctx, diskReader, changedPaths)

	var userCfg workspace.UserConfig
	if app != nil {
		if cfg, err := app.ReadPartialUserConfig(); err == nil {
			userCfg = cfg
		}
	}

	var results []WorkspaceCheckResult
	for _, skipped := range skippedList {
		results = append(results, WorkspaceCheckResult{
			Name:    skipped.Name,
			Status:  "skipped",
			Summary: oneLineSummary(skipped.Reason),
		})
	}
	warnedDepDirs := map[string]bool{}
	for _, item := range runnable {
		spec := item.Exec
		if spec.OutOfSlice {
			results = append(results, WorkspaceCheckResult{
				Name:                spec.Name,
				CheckKeys:           append([]string(nil), item.CheckKeys...),
				ContainerSpecDigest: item.ContainerSpecDigest,
				Status:              "skipped",
				Summary:             "requires files outside workspace slice",
				OutOfSlice:          true,
			})
			continue
		}
		if checkexec.RequireContainerChecks() && !isContainerizedExecSpec(spec) {
			msg := fmt.Sprintf("check %q must declare container.image or container.build: host-mode execution is disabled when GITSLICE_CHECKS_REQUIRE_CONTAINER is set", spec.Name)
			results = append(results, WorkspaceCheckResult{
				Name:                spec.Name,
				CheckKeys:           append([]string(nil), item.CheckKeys...),
				ContainerSpecDigest: item.ContainerSpecDigest,
				Status:              "errored",
				ExitCode:            -1,
				Summary:             oneLineSummary(msg),
				Log:                 msg,
			})
			continue
		}
		spec = rebaseExecSpecForWorkspace(ws, spec)
		applyLocalCheckResources(&spec, userCfg, ciOpts)
		if app != nil && !opts.Quiet && !opts.JSONOutput() {
			if ciOpts.Stream {
				fmt.Fprintf(app.Stderr(), "==> running %s...\n", spec.Name)
			} else {
				fmt.Fprintf(app.Stderr(), "running %s...\n", spec.Name)
			}
		}
		start := time.Now()
		result, viaRunner, err := executeLocalWorkspaceCheck(ctx, app, opts, root, ws, spec, warnedDepDirs, ciOpts.Stream)
		elapsedMs := time.Since(start).Milliseconds()
		workspaceResult := WorkspaceCheckResult{
			Name:                spec.Name,
			CheckKeys:           append([]string(nil), item.CheckKeys...),
			ContainerSpecDigest: item.ContainerSpecDigest,
			ViaRunner:           viaRunner,
		}
		if err != nil {
			workspaceResult.Status = "errored"
			workspaceResult.ExitCode = -1
			workspaceResult.Summary = oneLineSummary(err.Error())
			workspaceResult.Log = err.Error()
			workspaceResult.RunMs = elapsedMs
		} else {
			workspaceResult.Status = result.Status
			workspaceResult.ExitCode = result.ExitCode
			workspaceResult.Summary = oneLineSummary(result.Summary)
			workspaceResult.Log = result.Log
			workspaceResult.SetupMs = result.SetupMs
			workspaceResult.Cached = result.Cached
			workspaceResult.Runtime = result.Runtime
			workspaceResult.DockerfileHash = result.DockerfileHash
			workspaceResult.Unrunnable = result.Unrunnable
			workspaceResult.RunMs = result.RunMs
			if workspaceResult.RunMs == 0 && elapsedMs > workspaceResult.SetupMs {
				workspaceResult.RunMs = elapsedMs - workspaceResult.SetupMs
			}
		}
		results = append(results, workspaceResult)
	}
	return results, nil
}

// BuildLocalAttestations converts local workspace check results into v2
// LocalCheckAttestation messages for UpdateChangesetRequest.LocalAttestations.
// Unrunnable or skipped checks are left to remote CI.
func BuildLocalAttestations(results []WorkspaceCheckResult) (attestations []*corev1.LocalCheckAttestation, leftToCI []WorkspaceCheckResult) {
	attestations = make([]*corev1.LocalCheckAttestation, 0, len(results))
	for _, result := range results {
		if result.Unrunnable || result.OutOfSlice || result.Status == "skipped" {
			leftToCI = append(leftToCI, result)
			continue
		}
		attestations = append(attestations, localAttestationsFromWorkspaceResult(result)...)
	}
	return attestations, leftToCI
}

func localAttestationsFromWorkspaceResult(result WorkspaceCheckResult) []*corev1.LocalCheckAttestation {
	keys := result.CheckKeys
	if len(keys) == 0 && strings.TrimSpace(result.Name) != "" {
		keys = []string{strings.TrimSpace(result.Name)}
	}
	status := "failed"
	if strings.EqualFold(strings.TrimSpace(result.Status), "passed") {
		status = "passed"
	}
	durationMs := result.SetupMs + result.RunMs
	out := make([]*corev1.LocalCheckAttestation, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out = append(out, &corev1.LocalCheckAttestation{
			CheckKey:            key,
			Status:              status,
			ExitCode:            result.ExitCode,
			Summary:             oneLineSummary(result.Summary),
			Log:                 result.Log,
			Runtime:             strings.TrimSpace(result.Runtime),
			DockerfileHash:      strings.TrimSpace(result.DockerfileHash),
			ContainerSpecDigest: strings.TrimSpace(result.ContainerSpecDigest),
			DurationMs:          durationMs,
		})
	}
	return out
}

func printCaptureAttestationSummary(app clibase.App, opts clibase.Options, att *corev1.LocalCheckAttestation) {
	if opts.Quiet || opts.JSONOutput() || att == nil {
		return
	}
	summary := strings.TrimSpace(att.GetSummary())
	if summary == "" {
		fmt.Fprintf(app.Stdout(), "check %s: %s\n", att.GetCheckKey(), att.GetStatus())
		return
	}
	fmt.Fprintf(app.Stdout(), "check %s: %s (%s)\n", att.GetCheckKey(), att.GetStatus(), summary)
}

func oneLineSummary(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " "))
	if len(value) <= 200 {
		return value
	}
	return value[:197] + "..."
}

// WorkspaceDiskTreeReader reads files strictly inside a workspace checkout for
// local v2 workflow resolution (refusing symlink escapes outside Root).
type WorkspaceDiskTreeReader struct {
	Root          string
	IncludedPaths []string
}

func (r WorkspaceDiskTreeReader) ReadFile(ctx context.Context, _ string, logicalPath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var lastErr error
	for _, rel := range r.candidateRelPaths(logicalPath) {
		if rel == "" || rel == "." {
			continue
		}
		if _, err := workspaceDiskPath(r.Root, rel); err != nil {
			return nil, err
		}
		data, err := readConfinedWorkspaceFile(r.Root, rel)
		if err == nil {
			return data, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			lastErr = err
			continue
		}
		return nil, err
	}
	if lastErr != nil {
		return nil, workflowspec.ErrNotFound
	}
	return nil, workflowspec.ErrNotFound
}

// ListDir implements workflowspec.DirLister so workflowspec.LoadFolder also
// discovers .gitslice/workflows/*.yaml files in the workspace checkout.
func (r WorkspaceDiskTreeReader) ListDir(ctx context.Context, _ string, dirPath string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleaned := cleanDiskLogicalPath(dirPath)
	for _, rel := range r.candidateRelPaths(cleaned) {
		if rel == "" {
			continue
		}
		target, err := workspaceDiskPath(r.Root, rel)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			out = append(out, path.Join(cleaned, e.Name()))
		}
		sort.Strings(out)
		return out, nil
	}
	return nil, workflowspec.ErrNotFound
}

func (r WorkspaceDiskTreeReader) candidateRelPaths(logicalPath string) []string {
	cleaned := cleanDiskLogicalPath(logicalPath)
	var candidates []string
	if len(r.IncludedPaths) == 0 || gspaths.InAnyPrefix(r.IncludedPaths, cleaned) {
		candidates = append(candidates, strings.TrimPrefix(cleaned, "/"))
	}
	for i, included := range r.IncludedPaths {
		included = cleanDiskLogicalPath(included)
		if !gspaths.Contains(included, cleaned) {
			continue
		}
		if i > 0 {
			continue
		}
		rel := strings.TrimPrefix(cleaned, strings.TrimRight(included, "/"))
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			rel = "."
		}
		candidates = append(candidates, rel)
	}
	return uniqueStrings(candidates)
}

func workspaceDiskPath(root, logicalPath string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	rel := strings.TrimPrefix(cleanDiskLogicalPath(logicalPath), "/")
	if rel == "." {
		rel = ""
	}
	target := filepath.Join(absRoot, filepath.FromSlash(rel))
	relToRoot, err := filepath.Rel(absRoot, target)
	if err != nil {
		return "", fmt.Errorf("resolve checks path: %w", err)
	}
	if relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", fmt.Errorf("checks path escapes workspace: %s", logicalPath)
	}
	return target, nil
}

func cleanDiskLogicalPath(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	return path.Clean("/" + strings.TrimPrefix(value, "/"))
}

func uniqueStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func changedPathsFromEdits(edits []*corev1.FileEdit) []string {
	seen := map[string]struct{}{}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "rename":
			if edit.OldPath != "" {
				seen[edit.OldPath] = struct{}{}
			}
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		default:
			if edit.Path != "" {
				seen[edit.Path] = struct{}{}
			}
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// ResolveLocalBashChecks resolves pre-submit bash workflows/checks from v2
// .gitslice/config.yaml and .gitslice/workflows/*.yaml in the local workspace
// for `gs ci` and local check attestation capture.
func ResolveLocalBashChecks(
	ctx context.Context,
	disk WorkspaceDiskTreeReader,
	changedPaths []string,
) ([]LocalCheckSpec, []workflowspec.SkippedCheck) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	account := ""
	for _, p := range changedPaths {
		cleaned := cleanDiskLogicalPath(p)
		if seg := strings.Split(strings.TrimPrefix(cleaned, "/"), "/"); len(seg) > 0 && seg[0] != "" {
			account = seg[0]
			break
		}
	}
	if account == "" {
		return nil, nil
	}

	dirSet := map[string]struct{}{}
	for _, p := range changedPaths {
		for _, d := range gitslicecfg.FolderSpine(account, cleanDiskLogicalPath(p)) {
			dirSet[d] = struct{}{}
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	seen := map[string]struct{}{}
	var specs []LocalCheckSpec
	var skipped []workflowspec.SkippedCheck

	for _, dir := range dirs {
		cf, err := workflowspec.LoadFolder(ctx, disk, "", account, dir, workflowspec.ErrNotFound)
		if err != nil || cf == nil {
			continue
		}
		names := make([]string, 0, len(cf.Workflows))
		for k := range cf.Workflows {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			wf := cf.Workflows[name]
			if !wf.Enabled {
				continue
			}
			if _, exists := seen[wf.ID]; exists {
				continue
			}
			if !workflowMatchesPreSubmitChangesetPaths(wf, changedPaths) {
				continue
			}
			if wf.ExecutorKind != workflowspec.ExecutorBash || wf.Bash == nil {
				continue
			}
			seen[wf.ID] = struct{}{}

			if len(wf.Secrets) > 0 {
				skipped = append(skipped, workflowspec.SkippedCheck{
					Name:   wf.ID,
					Reason: "requires folder secrets; runs on remote CI runner",
				})
				continue
			}
			if wf.RunsOn != nil && wf.RunsOn.TrustClass == workflowspec.TrustClassHosted {
				skipped = append(skipped, workflowspec.SkippedCheck{
					Name:   wf.ID,
					Reason: "hosted runtime workflow; runs on Gitslice hosted CI",
				})
				continue
			}
			runCmd := wf.Bash.Run
			if wf.Bash.Script != "" {
				rawScript, serr := disk.ReadFile(ctx, "", path.Join(wf.Folder, ".gitslice", wf.Bash.Script))
				if serr != nil {
					skipped = append(skipped, workflowspec.SkippedCheck{
						Name:   wf.ID,
						Reason: "unable to read script " + wf.Bash.Script,
					})
					continue
				}
				runCmd = string(rawScript)
			}
			specs = append(specs, compiledWorkflowToLocalCheckSpec(account, wf, runCmd, disk.IncludedPaths))
		}
	}
	return specs, skipped
}

// WorkspaceRequiredChecks returns the set of required check keys declared in
// v2 workspace configs covering changedPaths (fallback used when waiting on
// changesets without a server-snapshotted requirement set).
func WorkspaceRequiredChecks(ctx context.Context, disk WorkspaceDiskTreeReader, changedPaths []string) map[string]bool {
	specs, _ := ResolveLocalBashChecks(ctx, disk, changedPaths)
	out := map[string]bool{}
	for _, s := range specs {
		if !s.Exec.Required {
			continue
		}
		for _, k := range s.CheckKeys {
			if strings.TrimSpace(k) != "" {
				out[strings.TrimSpace(k)] = true
			}
		}
	}
	return out
}

func workflowMatchesPreSubmitChangesetPaths(wf workflowspec.CompiledWorkflow, changedPaths []string) bool {
	hasPreSubmit := false
	var patterns []string
	hasUnfiltered := false
	for _, tr := range wf.Triggers {
		switch tr.Event {
		case "changeset", "changeset.created", "changeset.updated":
			hasPreSubmit = true
			if len(tr.Paths) == 0 {
				hasUnfiltered = true
			} else {
				patterns = append(patterns, tr.Paths...)
			}
		}
	}
	if !hasPreSubmit {
		return false
	}
	if len(changedPaths) == 0 {
		return true
	}
	if hasUnfiltered || len(patterns) == 0 {
		for _, p := range changedPaths {
			if pathWithinFolder(p, wf.Folder) {
				return true
			}
		}
		return false
	}
	folderPrefix := strings.TrimRight(wf.Folder, "/") + "/"
	for _, p := range changedPaths {
		canon := cleanDiskLogicalPath(p)
		if !pathWithinFolder(canon, wf.Folder) {
			continue
		}
		rel := strings.TrimPrefix(canon, folderPrefix)
		for _, pat := range patterns {
			cleanPat := strings.TrimPrefix(strings.TrimSpace(pat), "/")
			if ok, _ := doublestar.Match(cleanPat, rel); ok {
				return true
			}
			if ok, _ := doublestar.Match(cleanPat, canon); ok {
				return true
			}
		}
	}
	return false
}

func pathWithinFolder(p, folder string) bool {
	canonP := cleanDiskLogicalPath(p)
	canonF := cleanDiskLogicalPath(folder)
	if canonP == canonF {
		return true
	}
	return strings.HasPrefix(canonP, strings.TrimRight(canonF, "/")+"/")
}

func resolveFolderRelativeLogicalPath(folder, rel string) string {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || trimmed == "." {
		return cleanDiskLogicalPath(folder)
	}
	if strings.HasPrefix(trimmed, "/") {
		return cleanDiskLogicalPath(trimmed)
	}
	return path.Clean(path.Join(cleanDiskLogicalPath(folder), trimmed))
}

func computeContainerSpecDigest(c *workflowspec.ContainerSpec) string {
	if c == nil {
		return ""
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func compiledWorkflowToLocalCheckSpec(account string, wf workflowspec.CompiledWorkflow, runCmd string, includedPaths []string) LocalCheckSpec {
	bash := wf.Bash
	workDir := resolveFolderRelativeLogicalPath(wf.Folder, bash.WorkingDir)

	var caches []string
	caches = append(caches, bash.WarmCaches...)
	for _, c := range bash.Caches {
		caches = append(caches, c.Paths...)
	}
	caches = uniqueStrings(caches)

	var env map[string]string
	if len(bash.Env) > 0 {
		env = make(map[string]string, len(bash.Env))
		for k, v := range bash.Env {
			env[k] = v
		}
	}

	var timeout time.Duration
	if wf.TimeoutMS > 0 {
		timeout = time.Duration(wf.TimeoutMS) * time.Millisecond
	}

	required := false
	checkKeys := make([]string, 0, len(wf.Checks))
	for _, chk := range wf.Checks {
		checkKeys = append(checkKeys, chk.Key)
		if chk.Required {
			required = true
		}
	}
	sort.Strings(checkKeys)
	if len(checkKeys) == 0 {
		checkKeys = []string{wf.ID}
	}

	spec := workflowspec.ExecSpec{
		Name:       wf.ID,
		Run:        runCmd,
		Cache:      caches,
		WorkingDir: workDir,
		Env:        env,
		Network:    wf.Egress != "" && wf.Egress != workflowspec.EgressOffline,
		Timeout:    timeout,
		Required:   required,
		Scope:      account,
	}

	var containerDigest string
	if bash.Container != nil {
		c := bash.Container
		spec.Image = c.Image
		spec.Setup = append([]string(nil), c.Setup...)
		spec.Memory = c.Memory
		spec.CPUs = c.CPUs
		containerDigest = computeContainerSpecDigest(c)
		if c.Build != nil && strings.TrimSpace(c.Build.Dockerfile) != "" {
			spec.Build = &workflowspec.ImageBuild{
				ContextDir: resolveFolderRelativeLogicalPath(wf.Folder, c.Build.Context),
				Dockerfile: c.Build.Dockerfile,
				Inputs:     append([]string(nil), c.Build.Inputs...),
				Timeout:    time.Duration(c.Build.TimeoutMS) * time.Millisecond,
			}
		}
		if len(c.ResolvedServices) > 0 {
			svcNames := make([]string, 0, len(c.ResolvedServices))
			for name := range c.ResolvedServices {
				svcNames = append(svcNames, name)
			}
			sort.Strings(svcNames)
			for _, name := range svcNames {
				svc := c.ResolvedServices[name]
				var svcEnv map[string]string
				if len(svc.Env) > 0 {
					svcEnv = make(map[string]string, len(svc.Env))
					for k, v := range svc.Env {
						svcEnv[k] = v
					}
				}
				spec.Services = append(spec.Services, workflowspec.ExecServiceSpec{
					Name:         svc.Name,
					Image:        svc.Image,
					Env:          svcEnv,
					Ready:        svc.Ready,
					ReadyTimeout: time.Duration(svc.ReadyTimeoutMS) * time.Millisecond,
					Memory:       svc.Memory,
				})
			}
		}
	}

	// Determine whether the workflow requires paths outside the workspace slice.
	if len(includedPaths) > 0 && !sliceCoversAll(includedPaths) {
		if strings.EqualFold(bash.Checkout, "account") {
			spec.OutOfSlice = true
		}
		if !spec.OutOfSlice && workDir != "" && !gspaths.InAnyPrefix(includedPaths, workDir) {
			spec.OutOfSlice = true
		}
		if !spec.OutOfSlice && spec.Build != nil && spec.Build.ContextDir != "" && !gspaths.InAnyPrefix(includedPaths, spec.Build.ContextDir) {
			spec.OutOfSlice = true
		}
		if !spec.OutOfSlice {
			for _, inc := range bash.Include {
				target := resolveFolderRelativeLogicalPath(wf.Folder, inc)
				if !gspaths.InAnyPrefix(includedPaths, target) {
					spec.OutOfSlice = true
					break
				}
			}
		}
	}

	return LocalCheckSpec{
		Exec:                spec,
		CheckKeys:           checkKeys,
		ContainerSpecDigest: containerDigest,
	}
}

func sliceCoversAll(included []string) bool {
	for _, p := range included {
		if cleanDiskLogicalPath(p) == "/" {
			return true
		}
	}
	return false
}
