package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	gspaths "gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/internal/automationspec"
	"gitslice.io/gitslice/internal/checkexec"
	"gitslice.io/gitslice/internal/checks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func requireContainerChecks() bool {
	return checkexec.RequireContainerChecks()
}

func isContainerizedCheckSpec(spec checks.CheckSpec) bool {
	return strings.TrimSpace(spec.Image) != "" || spec.Build != nil || len(spec.Setup) > 0
}

type WorkspaceCheckResult struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	ExitCode   int32  `json:"exit_code"`
	Summary    string `json:"summary,omitempty"`
	Log        string `json:"log,omitempty"`
	SetupMs    int64  `json:"setup_ms,omitempty"`
	RunMs      int64  `json:"run_ms,omitempty"`
	Cached     bool   `json:"cached,omitempty"`
	OutOfSlice bool   `json:"out_of_slice,omitempty"`
	// Unrunnable: this machine cannot run the check (no container runtime).
	Unrunnable bool `json:"unrunnable,omitempty"`
}

type ciOutput struct {
	Workspace        string                 `json:"workspace"`
	ChangedPathCount int                    `json:"changed_path_count"`
	ChangedPaths     []string               `json:"changed_paths"`
	Results          []WorkspaceCheckResult `json:"results"`
}

func (r Runner) runCI(ctx context.Context, opts commandOptions) error {
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return err
	}
	edits, _, err := r.snapshotEdits(ctx, nil, UserConfig{}, ws, false)
	if err != nil {
		return err
	}
	changedPaths := changedPathsFromEdits(edits)
	results, err := runWorkspaceChecks(ctx, root, ws.IncludedPaths, changedPaths)
	if err != nil {
		return err
	}

	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, ciOutput{
			Workspace:        ws.Account + ":" + ws.Slice,
			ChangedPathCount: len(changedPaths),
			ChangedPaths:     changedPaths,
			Results:          results,
		})
	}
	if !opts.Quiet {
		if len(changedPaths) == 0 {
			fmt.Fprintln(r.Stdout, "no changes to check")
		}
		for _, result := range results {
			r.printCICheckSummary(result)
		}
	}
	if workspaceChecksFailed(results) {
		return userError("ci_failed", "one or more checks failed", "Fix failing checks and rerun gs ci.")
	}
	return nil
}

func (r Runner) captureBundledCheckRuns(ctx context.Context, opts commandOptions, ws WorkspaceConfig, changedPaths []string) ([]*corev1.BundledCheckRun, error) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return nil, err
	}
	includedPaths := append([]string{}, ws.IncludedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	results, err := runWorkspaceChecks(ctx, root, includedPaths, changedPaths)
	if err != nil {
		return nil, err
	}

	bundled, leftToCI := bundleWorkspaceResults(results)
	for _, run := range bundled {
		r.printCaptureCheckSummary(opts, run)
	}
	for _, result := range leftToCI {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(r.Stdout, "check %s: left to the CI daemon (%s)\n", result.Name, oneLineSummary(result.Summary))
		}
	}
	return bundled, nil
}

func (r Runner) printCICheckSummary(result WorkspaceCheckResult) {
	status := result.Status
	if result.OutOfSlice {
		fmt.Fprintf(r.Stdout, "%s: skipped-locally (requires files outside workspace slice; runs on the slice's CI daemon)\n", result.Name)
		return
	}
	details := ciCheckDetails(result)
	if details == "" {
		fmt.Fprintf(r.Stdout, "%s: %s\n", result.Name, status)
		return
	}
	fmt.Fprintf(r.Stdout, "%s: %s (%s)\n", result.Name, status, details)
}

func ciCheckDetails(result WorkspaceCheckResult) string {
	if result.Status == "skipped" {
		return result.Summary
	}
	parts := []string{}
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

func runWorkspaceChecks(ctx context.Context, root string, includedPaths, changedPaths []string) ([]WorkspaceCheckResult, error) {
	if len(changedPaths) == 0 {
		return nil, nil
	}
	includedPaths = append([]string{}, includedPaths...)
	if len(includedPaths) == 0 {
		includedPaths = []string{"/"}
	}
	diskReader := workspaceDiskTreeReader{root: root, includedPaths: includedPaths}
	plan, err := checks.ResolvePlan(ctx, diskReader, "", changedPaths, includedPaths, nil)
	if err != nil {
		return nil, err
	}
	autoSpecs, autoSkipped := resolveLocalBashAutomations(ctx, diskReader, changedPaths, plan.Runnable)
	plan.Runnable = append(plan.Runnable, autoSpecs...)
	plan.Skipped = append(plan.Skipped, autoSkipped...)

	var results []WorkspaceCheckResult
	for _, skipped := range plan.Skipped {
		results = append(results, WorkspaceCheckResult{
			Name:    skipped.Name,
			Status:  "skipped",
			Summary: oneLineSummary(skipped.Reason),
		})
	}
	for _, errored := range plan.Errored {
		results = append(results, WorkspaceCheckResult{
			Name:     errored.Name,
			Status:   "errored",
			ExitCode: -1,
			Summary:  oneLineSummary(errored.Reason),
			Log:      errored.Reason,
		})
	}
	for _, spec := range plan.Runnable {
		if spec.OutOfSlice {
			results = append(results, WorkspaceCheckResult{
				Name:       spec.Name,
				Status:     "skipped",
				Summary:    "requires files outside workspace slice",
				OutOfSlice: true,
			})
			continue
		}
		if requireContainerChecks() && !isContainerizedCheckSpec(spec) {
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
		start := time.Now()
		result, err := checkexec.Run(ctx, root, spec)
		elapsedMs := time.Since(start).Milliseconds()
		workspaceResult := WorkspaceCheckResult{Name: spec.Name}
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

// bundleWorkspaceResults picks the results a capture sends with its
// patchset. A check this machine cannot run is left to the slice's CI
// daemon: bundling its error would keep the daemon from running it.
func bundleWorkspaceResults(results []WorkspaceCheckResult) (bundled []*corev1.BundledCheckRun, leftToCI []WorkspaceCheckResult) {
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
		Name:     result.Name,
		Status:   result.Status,
		ExitCode: result.ExitCode,
		Summary:  oneLineSummary(result.Summary),
		Log:      result.Log,
	}
}

func (r Runner) printCaptureCheckSummary(opts commandOptions, run *corev1.BundledCheckRun) {
	if opts.Quiet || opts.JSONOutput() || run == nil {
		return
	}
	summary := strings.TrimSpace(run.Summary)
	if summary == "" {
		fmt.Fprintf(r.Stdout, "check %s: %s\n", run.Name, run.Status)
		return
	}
	fmt.Fprintf(r.Stdout, "check %s: %s (%s)\n", run.Name, run.Status, summary)
}

func oneLineSummary(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " "))
	if len(value) <= 200 {
		return value
	}
	return value[:197] + "..."
}

type workspaceDiskTreeReader struct {
	root          string
	includedPaths []string
}

func (r workspaceDiskTreeReader) ReadFile(ctx context.Context, _ string, logicalPath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var lastErr error
	for _, rel := range r.candidateRelPaths(logicalPath) {
		if rel == "" || rel == "." {
			continue
		}
		if _, err := workspaceDiskPath(r.root, rel); err != nil {
			return nil, err
		}
		data, err := readConfinedWorkspaceFile(r.root, rel)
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
		return nil, checks.ErrNotFound
	}
	return nil, checks.ErrNotFound
}

func (r workspaceDiskTreeReader) candidateRelPaths(logicalPath string) []string {
	cleaned := cleanDiskLogicalPath(logicalPath)
	var candidates []string
	if len(r.includedPaths) == 0 || gspaths.InAnyPrefix(r.includedPaths, cleaned) {
		candidates = append(candidates, strings.TrimPrefix(cleaned, "/"))
	}
	for i, included := range r.includedPaths {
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

type workspaceAutomationTreeReader struct {
	disk workspaceDiskTreeReader
}

func (r workspaceAutomationTreeReader) ReadFile(ctx context.Context, rootTreeID, logicalPath string) ([]byte, error) {
	data, err := r.disk.ReadFile(ctx, rootTreeID, logicalPath)
	if errors.Is(err, checks.ErrNotFound) {
		return nil, automationspec.ErrNotFound
	}
	return data, err
}

// resolveLocalBashAutomations resolves changeset-triggered action.bash
// automations from .gitslice/automations.yaml in the local workspace so `gs ci`
// runs unified automation-based CI checks alongside legacy checks.yaml checks.
func resolveLocalBashAutomations(
	ctx context.Context,
	disk workspaceDiskTreeReader,
	changedPaths []string,
	existing []checks.CheckSpec,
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
	seen := make(map[string]struct{}, len(existing))
	for _, spec := range existing {
		seen[spec.Name] = struct{}{}
	}
	tree := workspaceAutomationTreeReader{disk: disk}
	matches, err := automationspec.ResolveChangesetBash(ctx, tree, "", account, automationspec.DefaultRef, changedPaths)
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
			rawScript, serr := tree.ReadFile(ctx, "", path.Join(m.Folder, ".gitslice", bash.Script))
			if serr != nil {
				skipped = append(skipped, checks.SkippedCheck{
					Name:   m.ID,
					Reason: "unable to read script " + bash.Script,
				})
				continue
			}
			runCmd = string(rawScript)
		}
		folderRel := strings.TrimPrefix(m.Folder, "/")
		workDir := folderRel
		if wd := strings.TrimSpace(bash.WorkingDir); wd != "" && wd != "." {
			if workDir != "" {
				workDir = path.Join(workDir, wd)
			} else {
				workDir = wd
			}
		}
		if workDir == "" {
			workDir = "."
		}
		var buildSpec *checks.ImageBuild
		if bash.Build != nil {
			ctxDir := "/" + folderRel
			if bash.Build.Context != "" && bash.Build.Context != "." {
				if strings.HasPrefix(bash.Build.Context, "/") {
					ctxDir = "/" + path.Join(account, strings.TrimPrefix(bash.Build.Context, "/"))
				} else {
					ctxDir = "/" + path.Join(folderRel, bash.Build.Context)
				}
			}
			buildSpec = &checks.ImageBuild{
				ContextDir: path.Clean(ctxDir),
				Dockerfile: bash.Build.Dockerfile,
				Inputs:     append([]string(nil), bash.Build.Inputs...),
				Timeout:    bash.Build.Timeout,
			}
		}
		var serviceSpecs []checks.ServiceSpec
		if len(bash.ServiceSpecs) > 0 {
			for svcName, svc := range bash.ServiceSpecs {
				serviceSpecs = append(serviceSpecs, checks.ServiceSpec{
					Name:         svcName,
					Image:        svc.Image,
					Env:          svc.Env,
					Ready:        svc.Ready,
					ReadyTimeout: svc.ReadyTimeout,
					Memory:       svc.Memory,
				})
			}
		}
		specs = append(specs, checks.CheckSpec{
			Name:       m.ID,
			Run:        runCmd,
			Image:      bash.Image,
			Build:      buildSpec,
			Setup:      append([]string(nil), bash.Setup...),
			Services:   serviceSpecs,
			WorkingDir: "/" + strings.TrimPrefix(workDir, "/"),
			Env:        bash.Env,
			Network:    bash.ContainerNetwork,
			Memory:     bash.Memory,
			CPUs:       bash.CPUs,
			Timeout:    m.Automation.Timeout,
			Scope:      account,
		})
		seen[m.ID] = struct{}{}
	}
	return specs, skipped
}
