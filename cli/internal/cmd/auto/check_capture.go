package auto

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/checks"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func isContainerizedCheckSpec(spec checks.CheckSpec) bool {
	return strings.TrimSpace(spec.Image) != "" || spec.Build != nil || len(spec.Setup) > 0
}

// WorkspaceCheckResult records the outcome of running a single check locally in a workspace.
type WorkspaceCheckResult struct {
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
	OutOfSlice     bool   `json:"out_of_slice,omitempty"`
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
		if _, err := checks.ParseCPUs(raw); err != nil {
			return clibase.UserError("invalid_args", fmt.Sprintf("invalid --cpus %q: %v", raw, err), "Pass a positive CPU count such as --cpus 4 or --cpus 8.")
		}
	}
	if raw := strings.TrimSpace(o.Memory); raw != "" {
		if _, err := checks.ParseMemoryBytes(raw); err != nil {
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
	return checks.FormatCPUs(float64(n))
}

func applyLocalCheckResources(spec *checks.CheckSpec, cfg workspace.UserConfig, ciOpts CIOptions) {
	if spec == nil || !isContainerizedCheckSpec(*spec) {
		return
	}
	if raw := strings.TrimSpace(ciOpts.CPUs); raw != "" {
		if parsed, err := checks.ParseCPUs(raw); err == nil {
			spec.CPUs = checks.FormatCPUs(parsed)
		}
	} else if raw := strings.TrimSpace(cfg.LocalCICPUs); raw != "" {
		if parsed, err := checks.ParseCPUs(raw); err == nil {
			spec.CPUs = checks.FormatCPUs(parsed)
		}
	} else if strings.TrimSpace(spec.CPUs) == "" {
		spec.CPUs = localDefaultContainerCPUs()
	}

	if raw := strings.TrimSpace(ciOpts.Memory); raw != "" {
		if parsed, err := checks.ParseMemoryBytes(raw); err == nil {
			spec.Memory = checks.FormatMemoryBytes(parsed)
		}
	} else if raw := strings.TrimSpace(cfg.LocalCIMemory); raw != "" {
		if parsed, err := checks.ParseMemoryBytes(raw); err == nil {
			spec.Memory = checks.FormatMemoryBytes(parsed)
		}
	}
}

func rebaseCheckSpecForWorkspace(ws workspace.Config, spec checks.CheckSpec) checks.CheckSpec {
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
			Workspace:        ws.Account + ":" + ws.Slice,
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

// CaptureBundledCheckRuns executes runnable local workspace checks and returns
// bundled results for attachment to a captured changeset patchset.
func CaptureBundledCheckRuns(app clibase.App, ctx context.Context, opts clibase.Options, ws workspace.Config, changedPaths []string) ([]*corev1.BundledCheckRun, error) {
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

	bundled, leftToCI := BundleWorkspaceResults(results)
	for _, run := range bundled {
		printCaptureCheckSummary(app, opts, run)
	}
	for _, result := range leftToCI {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stdout(), "check %s: left to the CI daemon (%s)\n", result.Name, oneLineSummary(result.Summary))
		}
	}
	return bundled, nil
}

func printCICheckSummary(app clibase.App, result WorkspaceCheckResult) {
	status := result.Status
	if result.OutOfSlice {
		fmt.Fprintf(app.Stdout(), "%s: skipped-locally (requires files outside workspace slice; runs on the slice's CI daemon)\n", result.Name)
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
	// A result reaching here past the "skipped" early return has actually
	// executed, so always report the run duration. Gating on RunMs > 0 dropped
	// the timing for sub-millisecond checks (RunMs rounds to 0), which made the
	// summary nondeterministic on fast machines.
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
	spec checks.CheckSpec,
	warnedDepDirs map[string]bool,
	stream bool,
) (checkexec.Result, string, error) {
	runRoot := root
	if isContainerizedCheckSpec(spec) && strings.TrimSpace(os.Getenv("GITSLICE_LOCAL_CI_IN_PLACE")) != "1" {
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
	if !streamLive && isContainerizedCheckSpec(spec) && app != nil {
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
	runnable, skippedList := ResolveLocalBashAutomations(ctx, diskReader, changedPaths)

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
	for _, spec := range runnable {
		if spec.OutOfSlice {
			results = append(results, WorkspaceCheckResult{
				Name:       spec.Name,
				Status:     "skipped",
				Summary:    "requires files outside workspace slice",
				OutOfSlice: true,
			})
			continue
		}
		if checkexec.RequireContainerChecks() && !isContainerizedCheckSpec(spec) {
			msg := fmt.Sprintf("check %q must declare an image or setup: host-mode execution is disabled when GITSLICE_CHECKS_REQUIRE_CONTAINER is set", spec.Name)
			results = append(results, WorkspaceCheckResult{
				Name:     spec.Name,
				Status:   "errored",
				ExitCode: -1,
				Summary:  oneLineSummary(msg),
				Log:      msg,
			})
			continue
		}
		spec = rebaseCheckSpecForWorkspace(ws, spec)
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
		workspaceResult := WorkspaceCheckResult{Name: spec.Name, ViaRunner: viaRunner}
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

// BundleWorkspaceResults picks the results a capture sends with its
// patchset. Checks this machine cannot run are left to the slice's CI daemon;
// every bundled result carries its runtime ("container" or "host") and
// Dockerfile hash so the server can enforce container-only local CI rules.
func BundleWorkspaceResults(results []WorkspaceCheckResult) (bundled []*corev1.BundledCheckRun, leftToCI []WorkspaceCheckResult) {
	bundled = make([]*corev1.BundledCheckRun, 0, len(results))
	for _, result := range results {
		if result.Unrunnable {
			leftToCI = append(leftToCI, result)
			continue
		}
		bundled = append(bundled, bundledCheckRunFromWorkspaceResult(result))
	}
	return bundled, leftToCI
}

func bundledCheckRunFromWorkspaceResult(result WorkspaceCheckResult) *corev1.BundledCheckRun {
	return &corev1.BundledCheckRun{
		Name:           result.Name,
		Status:         result.Status,
		ExitCode:       result.ExitCode,
		Summary:        oneLineSummary(result.Summary),
		Log:            result.Log,
		Runtime:        result.Runtime,
		DockerfileHash: result.DockerfileHash,
	}
}

func printCaptureCheckSummary(app clibase.App, opts clibase.Options, run *corev1.BundledCheckRun) {
	if opts.Quiet || opts.JSONOutput() || run == nil {
		return
	}
	summary := strings.TrimSpace(run.Summary)
	if summary == "" {
		fmt.Fprintf(app.Stdout(), "check %s: %s\n", run.Name, run.Status)
		return
	}
	fmt.Fprintf(app.Stdout(), "check %s: %s (%s)\n", run.Name, run.Status, summary)
}

func oneLineSummary(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " "))
	if len(value) <= 200 {
		return value
	}
	return value[:197] + "..."
}

// WorkspaceDiskTreeReader reads files strictly inside a workspace checkout for
// local automation resolution (refusing symlink escapes outside Root).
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
		return nil, automationspec.ErrNotFound
	}
	return nil, automationspec.ErrNotFound
}

// ListDir implements automationspec.DirLister so ResolveChangesetBash also
// discovers split automation files under .gitslice/automations/*.yaml.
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
	return nil, automationspec.ErrNotFound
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

// ResolveLocalBashAutomations resolves changeset-triggered action.bash
// automations and checks from .gitslice/config.yaml (with legacy
// .gitslice/automations.yaml fallback) plus .gitslice/automations/*.yaml split
// files in the local workspace for `gs ci` and changeset check waiting.
func ResolveLocalBashAutomations(
	ctx context.Context,
	disk WorkspaceDiskTreeReader,
	changedPaths []string,
) ([]checks.CheckSpec, []checks.SkippedCheck) {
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
	seen := make(map[string]struct{})
	matches, err := automationspec.ResolveChangesetBash(ctx, disk, "", account, automationspec.DefaultRef, changedPaths)
	if err != nil {
		return nil, nil
	}
	var specs []checks.CheckSpec
	var skipped []checks.SkippedCheck
	for _, m := range matches {
		if m.Automation.Action.Kind != automationspec.ActionBash || m.Automation.Action.Bash == nil {
			continue
		}
		if _, exists := seen[m.ID]; exists {
			continue
		}
		if len(m.Automation.Secrets) > 0 {
			skipped = append(skipped, checks.SkippedCheck{
				Name:   m.ID,
				Reason: "requires folder secrets; runs on remote CI runner",
			})
			continue
		}
		bash := m.Automation.Action.Bash
		runCmd := bash.Run
		if bash.Script != "" {
			rawScript, serr := disk.ReadFile(ctx, "", path.Join(m.Folder, ".gitslice", bash.Script))
			if serr != nil {
				skipped = append(skipped, checks.SkippedCheck{
					Name:   m.ID,
					Reason: "unable to read script " + bash.Script,
				})
				continue
			}
			runCmd = string(rawScript)
		}
		spec := automationspec.BashToCheckSpec(account, m.Folder, m.ID, runCmd, m.Automation.Timeout, bash, nil, true)
		spec.Required = m.Automation.Required
		specs = append(specs, spec)
		seen[m.ID] = struct{}{}
	}
	return specs, skipped
}
