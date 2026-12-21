package changeset

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// LandOptions configures top-level `gs land`.
type LandOptions struct {
	NoPush           bool
	Message          string
	Wait             bool
	NoWatch          bool
	WatchTimeout     time.Duration
	Status           bool
	List             bool
	IncludeTerminal  bool
	Slice            string
	Cancel           bool
	AutoMerge        bool
	WaitForChecks    bool
	RetryFailed      bool
	AllowSecrets     bool
	PushedBeforeLand bool
	SuppressOutput   bool
}

// LandQueueEntryOutput is the structured JSON output for `gs land`,
// `gs land --status`, and `gs land --cancel`.
type LandQueueEntryOutput struct {
	ID               string                   `json:"id,omitempty"`
	ChangesetID      string                   `json:"changeset_id"`
	Changeset        string                   `json:"changeset"`
	State            string                   `json:"state"`
	Position         int32                    `json:"position,omitempty"`
	CommitID         string                   `json:"commit_id,omitempty"`
	TargetRef        string                   `json:"target_ref,omitempty"`
	FailureReason    string                   `json:"failure_reason,omitempty"`
	LastError        string                   `json:"last_error,omitempty"`
	AutoMerge        bool                     `json:"auto_merge"`
	WaitForChecks    bool                     `json:"wait_for_checks"`
	EnqueuedAt       string                   `json:"enqueued_at,omitempty"`
	UpdatedAt        string                   `json:"updated_at,omitempty"`
	CompletedAt      string                   `json:"completed_at,omitempty"`
	WebURL           string                   `json:"web_url,omitempty"`
	PushedBeforeLand bool                     `json:"pushed,omitempty"`
	RerunChecks      []RerunCheckSummary      `json:"rerun_checks,omitempty"`
	RerunAutomations []RerunAutomationSummary `json:"rerun_automations,omitempty"`
	SkippedReruns    []SkippedRerunSummary    `json:"skipped_reruns,omitempty"`
	SecretsAllowed   bool                     `json:"secrets_allowed,omitempty"`
}

// LandQueueListOutput is the structured JSON output for `gs land --list`.
type LandQueueListOutput struct {
	Slice     string                 `json:"slice"`
	TargetRef string                 `json:"target_ref,omitempty"`
	Entries   []LandQueueEntryOutput `json:"entries"`
}

func isTerminalLandState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "landed", "submitted", "evicted", "errored", "canceled":
		return true
	default:
		return false
	}
}

func landQueueEntryOutputFromProto(entry *corev1.LandQueueEntry, pushed bool) LandQueueEntryOutput {
	if entry == nil {
		return LandQueueEntryOutput{PushedBeforeLand: pushed}
	}
	handle := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
	return LandQueueEntryOutput{
		ID:               entry.GetId(),
		ChangesetID:      entry.GetChangesetId(),
		Changeset:        handle,
		State:            entry.GetState(),
		Position:         entry.GetPosition(),
		CommitID:         entry.GetCommitId(),
		TargetRef:        entry.GetTargetRef(),
		FailureReason:    entry.GetFailureReason(),
		LastError:        entry.GetLastError(),
		AutoMerge:        entry.GetAutoMerge(),
		WaitForChecks:    entry.GetWaitForChecks(),
		EnqueuedAt:       entry.GetEnqueuedAt(),
		UpdatedAt:        entry.GetUpdatedAt(),
		CompletedAt:      entry.GetCompletedAt(),
		WebURL:           clibase.WebResourceURL("/cs/" + handle),
		PushedBeforeLand: pushed,
	}
}

// RunLand implements queue-first `gs land [changeset]`:
//   - `--list`: lists land queue entries for the slice (`ListLandQueue`).
//   - `--status`: queries land queue status for the changeset (`GetLandStatus`).
//   - `--cancel`: cancels the queued land request (`CancelLand`).
//   - default: pushes any dirty local workspace edits first (unless `--no-push`),
//     optionally retries failed checks (`--retry-failed`), then calls
//     `EnqueueLand` to auto-merge once required checks and approvals turn green
//     (blocking with live check progress when `--wait` or `--watch-timeout` is
//     set), with graceful fallback to `SubmitChangeset` if the server returns
//     `Unimplemented`.
func RunLand(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, landOpts LandOptions) error {
	modeCount := 0
	if landOpts.Status {
		modeCount++
	}
	if landOpts.List {
		modeCount++
	}
	if landOpts.Cancel {
		modeCount++
	}
	if modeCount > 1 {
		return clibase.UserError("invalid_args", "use at most one of --status, --list, or --cancel", "")
	}
	if landOpts.RetryFailed && modeCount > 0 {
		return clibase.UserError("invalid_args", "--retry-failed cannot be used with --status, --list, or --cancel", "Usage: gs land [changeset] --retry-failed [--wait] [--watch-timeout 15m]")
	}
	if (landOpts.AllowSecrets || deps.AllowSecrets) && modeCount > 0 {
		return clibase.UserError("invalid_args", "--allow cannot be used with --status, --list, or --cancel", "Usage: gs land [changeset] --allow [--wait] [--watch-timeout 15m]")
	}
	if landOpts.Wait && landOpts.NoWatch {
		return clibase.UserError("invalid_args", "cannot use --wait and --no-watch together", "Pass --wait (or --watch-timeout) to block until landed, or --no-watch to enqueue and return immediately.")
	}
	if landOpts.WatchTimeout <= 0 {
		landOpts.WatchTimeout = 15 * time.Minute
	}
	if landOpts.List {
		if strings.TrimSpace(requestedID) != "" {
			return clibase.UserError("invalid_args", "--list does not take a changeset argument", "Usage: gs land --list [--slice account/slice] [--include-terminal]")
		}
		return RunLandList(app, deps, ctx, opts, landOpts.Slice, landOpts.IncludeTerminal)
	}
	if landOpts.Status {
		return RunLandStatus(app, deps, ctx, opts, requestedID, landOpts.Wait, landOpts.WatchTimeout)
	}
	if landOpts.Cancel {
		return RunLandCancel(app, deps, ctx, opts, requestedID)
	}

	_, err := RunLandEntry(app, deps, ctx, opts, requestedID, landOpts)
	return err
}

// RunLandEntry executes the enqueue/watch path of `gs land` and returns the
// structured LandQueueEntryOutput. Callers such as `gs auto rerun --reland`
// can set LandOptions.SuppressOutput in JSON mode to combine the land result
// into a single JSON response.
func RunLandEntry(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, landOpts LandOptions) (LandQueueEntryOutput, error) {
	if landOpts.Wait && landOpts.NoWatch {
		return LandQueueEntryOutput{}, clibase.UserError("invalid_args", "cannot use --wait and --no-watch together", "Pass --wait (or --watch-timeout) to block until landed, or --no-watch to enqueue and return immediately.")
	}
	if landOpts.WatchTimeout <= 0 {
		landOpts.WatchTimeout = 15 * time.Minute
	}

	pushed := landOpts.PushedBeforeLand
	if !landOpts.NoPush {
		pushDeps := deps
		pushDeps.AllowSecrets = false
		didPush, err := autoPushDirtyWorkspaceBeforeLand(app, pushDeps, ctx, opts, requestedID, landOpts.Message)
		if err != nil {
			return LandQueueEntryOutput{}, err
		}
		if didPush {
			pushed = true
		}
	}

	target, err := deps.resolveChangesetTarget(app, requestedID)
	if err != nil {
		return LandQueueEntryOutput{}, err
	}
	cfg, ws, state := target.Config, target.Workspace, target.State
	changesetID := target.ChangesetID
	usingWorkspaceCurrent := target.UsingWorkspaceCurrent
	hasWorkspace := target.HasWorkspace

	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return LandQueueEntryOutput{}, err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: changesetID})
	if err != nil {
		return LandQueueEntryOutput{}, err
	}
	expectedPatchsetID := cs.CurrentPatchsetId
	if usingWorkspaceCurrent && state.CurrentPatchsetID != "" {
		expectedPatchsetID = state.CurrentPatchsetID
	}
	if usingWorkspaceCurrent && hasWorkspace {
		conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return LandQueueEntryOutput{}, err
		}
		if hasConflicts && conflictState.ChangesetID == cs.Id && (conflictState.PatchsetID == "" || conflictState.PatchsetID == expectedPatchsetID) {
			return LandQueueEntryOutput{}, clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs push before landing.")
		}
	}

	secretsAllowed := false
	if landOpts.AllowSecrets || deps.AllowSecrets {
		allowOpts := opts
		if landOpts.SuppressOutput {
			allowOpts.Quiet = true
		}
		if _, err := allowPatchsetSecrets(app, deps, ctx, allowOpts, conn, cfg, cs.Id, expectedPatchsetID); err != nil {
			return LandQueueEntryOutput{}, err
		}
		secretsAllowed = true
	}

	var retryRes RetryFailedResult
	if landOpts.RetryFailed {
		retryRes, err = retryFailedBeforeLand(app, deps, ctx, opts, conn, cfg, cs)
		if err != nil {
			return LandQueueEntryOutput{}, err
		}
	}

	entry, err := changesetClient.EnqueueLand(callCtx, &corev1.EnqueueLandRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: expectedPatchsetID,
		AutoMerge:                 landOpts.AutoMerge,
		WaitForChecks:             landOpts.WaitForChecks,
		OverrideChecks:            deps.OverrideChecks,
		OverrideReason:            deps.OverrideReason,
	})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented {
			if !opts.Quiet && !opts.JSONOutput() && !landOpts.SuppressOutput {
				fmt.Fprintln(app.Stderr(), "server does not support land queue yet; falling back to direct submit")
			}
			fallbackWatch := !landOpts.NoWatch
			submitOpts := opts
			if landOpts.SuppressOutput {
				submitOpts.Quiet = true
				submitOpts.Format = "text"
			}
			if subErr := RunStackSubmit(app, deps, ctx, submitOpts, requestedID, false, "", fallbackWatch, landOpts.WatchTimeout); subErr != nil {
				return LandQueueEntryOutput{}, subErr
			}
			handle := clibase.FirstNonEmpty(model.ShortChangesetID(cs.Id), cs.Id)
			out := LandQueueEntryOutput{
				ChangesetID:      cs.Id,
				Changeset:        handle,
				State:            "landed",
				TargetRef:        cs.GetTargetRef(),
				AutoMerge:        landOpts.AutoMerge,
				WaitForChecks:    landOpts.WaitForChecks,
				WebURL:           clibase.WebResourceURL("/cs/" + handle),
				PushedBeforeLand: pushed,
				RerunChecks:      retryRes.Checks,
				RerunAutomations: retryRes.Automations,
				SkippedReruns:    retryRes.Skipped,
				SecretsAllowed:   secretsAllowed,
			}
			return out, nil
		}
		return LandQueueEntryOutput{}, err
	}

	if landOpts.Wait && !isTerminalLandState(entry.GetState()) {
		entry, err = waitForLandEntry(app, deps, ctx, opts, conn, cfg, cs.Id, entry, landOpts.WatchTimeout)
		if err != nil {
			return landQueueEntryOutputFromProto(entry, pushed), err
		}
	}

	if isLandedState(entry.GetState()) && usingWorkspaceCurrent && hasWorkspace {
		advanceWorkspaceAfterLand(app, deps, ctx, opts, conn, cfg, ws, state, changesetClient, cs, expectedPatchsetID, entry.GetCommitId())
	}

	out := landQueueEntryOutputFromProto(entry, pushed)
	out.RerunChecks = retryRes.Checks
	out.RerunAutomations = retryRes.Automations
	out.SkippedReruns = retryRes.Skipped
	out.SecretsAllowed = secretsAllowed

	if !landOpts.SuppressOutput {
		if err := writeLandEntryOutput(app, opts, out, false); err != nil {
			return out, err
		}
		if isLandedState(entry.GetState()) && !opts.Quiet && !opts.JSONOutput() {
			postAutomations := FetchPostSubmitAutomations(deps, ctx, conn, cfg, cs.Id)
			WritePostSubmitAutomationsHint(app, out.Changeset, postAutomations)
		}
	}
	if landOpts.Wait {
		if err := terminalLandFailureError(entry); err != nil {
			return out, err
		}
	}
	return out, nil
}

// RunLandStatus queries `ChangesetService.GetLandStatus` for requestedID (or
// the active workspace changeset), optionally watching with live check progress
// until terminal when wait is true.
func RunLandStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, wait bool, watchTimeout time.Duration) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		changesetClient := corev1.NewChangesetServiceClient(s.Conn())
		entry, err := changesetClient.GetLandStatus(s.Ctx(), &corev1.GetLandStatusRequest{ChangesetId: target.ChangesetID})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return clibase.UserError("land_queue_unavailable", "server does not support the land queue yet", "Use gs cs status instead.")
			}
			return err
		}
		if wait && !isTerminalLandState(entry.GetState()) {
			entry, err = waitForLandEntry(app, deps, ctx, opts, s.Conn(), s.Config(), target.ChangesetID, entry, watchTimeout)
			if err != nil {
				return err
			}
		}
		out := landQueueEntryOutputFromProto(entry, false)
		if err := writeLandEntryOutput(app, opts, out, true); err != nil {
			return err
		}
		if wait {
			return terminalLandFailureError(entry)
		}
		return nil
	})
}

// RunLandList queries `ChangesetService.ListLandQueue` for sliceRef (defaulting
// to the current workspace slice).
func RunLandList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef string, includeTerminal bool) error {
	return deps.withSliceSessionOpts(app, ctx, sliceRef, SliceResolveOptions{
		FallbackToWorkspace: true,
		MissingCode:         "missing_slice",
		MissingMessage:      "land --list needs a slice outside a workspace",
		MissingHint:         "Run gs land --list --slice <account/slice>.",
	}, func(s clibase.Session, ref *corev1.SliceRef) error {
		res, err := corev1.NewChangesetServiceClient(s.Conn()).ListLandQueue(s.Ctx(), &corev1.ListLandQueueRequest{
			Slice:           ref,
			TargetRef:       model.DefaultTargetRef,
			IncludeTerminal: includeTerminal,
		})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return clibase.UserError("land_queue_unavailable", "server does not support the land queue yet", "")
			}
			return err
		}
		sliceLabel := clibase.SliceRefLabel(ref)
		entries := make([]LandQueueEntryOutput, 0, len(res.GetEntries()))
		for _, item := range res.GetEntries() {
			if item == nil {
				continue
			}
			entries = append(entries, landQueueEntryOutputFromProto(item, false))
		}
		out := LandQueueListOutput{
			Slice:     sliceLabel,
			TargetRef: clibase.FirstNonEmpty(res.GetTargetRef(), model.DefaultTargetRef),
			Entries:   entries,
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "land queue for %s (%s):\n", out.Slice, out.TargetRef)
		if len(out.Entries) == 0 {
			fmt.Fprintln(app.Stdout(), "  empty")
			return nil
		}
		for _, item := range out.Entries {
			line := fmt.Sprintf("  %s  %s", item.Changeset, item.State)
			if item.Position > 0 {
				line += fmt.Sprintf("  pos=%d", item.Position)
			}
			if item.CommitID != "" {
				line += "  commit=" + clibase.ShortID(item.CommitID)
			}
			if item.FailureReason != "" {
				line += "  (" + item.FailureReason + ")"
			}
			fmt.Fprintln(app.Stdout(), line)
		}
		return nil
	})
}

// RunLandCancel cancels an active land queue request via `CancelLand`.
func RunLandCancel(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		entry, err := corev1.NewChangesetServiceClient(s.Conn()).CancelLand(s.Ctx(), &corev1.CancelLandRequest{ChangesetId: target.ChangesetID})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return clibase.UserError("land_queue_unavailable", "server does not support the land queue yet", "")
			}
			return err
		}
		out := landQueueEntryOutputFromProto(entry, false)
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "canceled land request for %s (state: %s)\n", out.Changeset, out.State)
		return nil
	})
}

func terminalLandFailureError(entry *corev1.LandQueueEntry) error {
	if entry == nil {
		return nil
	}
	state := strings.ToLower(strings.TrimSpace(entry.GetState()))
	if state == "" || isLandedState(state) || !isTerminalLandState(state) {
		return nil
	}
	reason := clibase.FirstNonEmpty(entry.GetFailureReason(), entry.GetLastError(), state)
	handle := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
	hint := "Fix the issue, push a new revision with gs push, and run gs land again."
	if isCheckFailureLandReason(reason) {
		hint = fmt.Sprintf("Run gs auto rerun --changeset %s --failed --reland --wait (or gs land %s --retry-failed --wait) to retry failed checks and land once green, or push a fix with gs push.", handle, handle)
	}
	return clibase.UserError(
		"land_"+state,
		fmt.Sprintf("changeset %s did not land (%s): %s", handle, state, reason),
		hint,
	)
}

func writeLandEntryOutput(app clibase.App, opts clibase.Options, out LandQueueEntryOutput, statusOnly bool) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(out.State)) {
	case "landed", "submitted":
		if out.TargetRef != "" {
			fmt.Fprintf(app.Stdout(), "landed %s to %s\n", out.Changeset, out.TargetRef)
		} else {
			fmt.Fprintf(app.Stdout(), "landed %s\n", out.Changeset)
		}
		if out.WebURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
		}
		if out.CommitID != "" {
			fmt.Fprintf(app.Stdout(), "landed as commit %s\n", out.CommitID)
		}
	case "evicted", "errored", "canceled":
		reason := clibase.FirstNonEmpty(out.FailureReason, out.LastError)
		if reason != "" {
			fmt.Fprintf(app.Stdout(), "land %s: %s (%s)\n", out.Changeset, out.State, reason)
		} else {
			fmt.Fprintf(app.Stdout(), "land %s: %s\n", out.Changeset, out.State)
		}
		if out.WebURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
		}
	default:
		posSuffix := ""
		if out.Position > 0 {
			posSuffix = fmt.Sprintf(", position %d", out.Position)
		}
		if statusOnly {
			fmt.Fprintf(app.Stdout(), "land %s: %s%s\n", out.Changeset, out.State, posSuffix)
		} else {
			fmt.Fprintf(app.Stdout(), "queued %s to land (%s%s)\n", out.Changeset, out.State, posSuffix)
		}
		if out.WebURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
		}
		if !statusOnly {
			fmt.Fprintf(app.Stdout(), "hint: Run gs land --status %s --wait to watch progress, or gs land --cancel %s to cancel.\n", out.Changeset, out.Changeset)
		}
	}
	return nil
}

func advanceWorkspaceAfterLand(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	state workspace.State,
	changesetClient corev1.ChangesetServiceClient,
	cs *corev1.Changeset,
	expectedPatchsetID string,
	refCommitID string,
) {
	landedCS := cs
	mergedOnSubmit := false
	if fetched, err := changesetClient.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: cs.Id}); err == nil && fetched != nil {
		landedCS = fetched
		mergedOnSubmit = LandedByServerMerge(fetched, expectedPatchsetID)
		if refCommitID == "" {
			refCommitID = fetched.GetCommitId()
		}
	}
	if mergedOnSubmit {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintln(app.Stderr(), "the base had moved, so the server merged this changeset onto the latest base before landing it; run gs sync to bring the merge into this workspace")
		}
		return
	}
	if refCommitID == "" {
		return
	}
	lazy, lazyErr := deps.currentLazyWorkspace()
	if lazyErr == nil && lazy != nil {
		if err := LandLazyWorkspace(app, deps, ctx, conn, cfg, ws, lazy, LandedPatchset(landedCS, expectedPatchsetID), refCommitID, state); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: the changeset landed, but the lazy workspace keeps its old base (%v); run gs sync\n", err)
		}
		return
	}
	if nextBase, err := PostSubmitBaseSnapshot(app, deps, ws, LandedPatchset(landedCS, expectedPatchsetID), refCommitID); err == nil {
		_ = deps.commitWorkspaceBase(app, ws, state, nextBase)
	}
}

// autoPushDirtyWorkspaceBeforeLand pushes any dirty local edits in the current
// workspace before EnqueueLand runs. If requestedID targets a different
// changeset (or we are outside a workspace), it is a no-op.
func autoPushDirtyWorkspaceBeforeLand(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	requestedID string,
	message string,
) (bool, error) {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		// Outside a workspace with an explicit changeset ID: skip auto-push.
		if strings.TrimSpace(requestedID) != "" && clibase.IsUserErrorCode(err, "not_in_workspace") {
			return false, nil
		}
		return false, err
	}
	requestedID = strings.TrimSpace(requestedID)
	if requestedID != "" && !SameChangesetSelector(requestedID, state.CurrentChangesetID) {
		// User named a different changeset; do not push unrelated local edits.
		return false, nil
	}

	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return false, err
	}
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	var activeCS *corev1.Changeset
	if state.CurrentChangesetID != "" {
		cs, getErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
		switch {
		case getErr == nil && cs.GetStatus() != "submitted" && cs.GetStatus() != "abandoned":
			activeCS = cs
		case getErr == nil || grpcstatus.Code(getErr) == codes.NotFound:
			activeCS = nil
		default:
			_ = conn.Close()
			return false, getErr
		}
	}

	dirty, err := workspaceHasDirtyEdits(app, deps, ctx, conn, cfg, ws, state, activeCS)
	_ = conn.Close()
	if err != nil {
		return false, err
	}

	if activeCS == nil && !dirty {
		if requestedID != "" {
			return false, nil
		}
		return false, clibase.UserError(
			"no_current_changeset",
			"no active changeset or local edits to land",
			"Edit files and run gs land -m <title>, or run gs push first.",
		)
	}
	if !dirty {
		return false, nil
	}

	pushRunOpts := opts
	if opts.JSONOutput() {
		pushRunOpts.Format = "text"
		pushRunOpts.Quiet = true
	}
	if activeCS == nil {
		if err := RunStackCreateWithVerify(
			app, deps, ctx, pushRunOpts,
			message, "", "", false, false, false,
			CreateSubmitOptions{}, EmptyChangesetOptions{}, ReviewOptions{}, false,
		); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := RunStackModifyWithVerify(app, deps, ctx, pushRunOpts, message, false, false, false); err != nil {
		return false, err
	}
	return true, nil
}

// workspaceHasDirtyEdits reports whether the working tree contains uncommitted
// local edits relative to activeCS's current patchset (or the workspace base
// snapshot when activeCS is nil).
func workspaceHasDirtyEdits(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	state workspace.State,
	activeCS *corev1.Changeset,
) (bool, error) {
	host := deps.worktreeHost(app)
	var stack *corev1.ChangesetStack
	if activeCS != nil && activeCS.GetStackId() != "" {
		st, err := corev1.NewChangesetStackServiceClient(conn).GetStack(
			deps.authContext(ctx, cfg),
			&corev1.GetStackRequest{StackId: activeCS.GetStackId()},
		)
		if err == nil {
			stack = st
		}
	}

	if view, source, isLazy, err := worktree.LazyLayerEditSourceFor(host, ws, nil); err != nil {
		return false, err
	} else if isLazy {
		if activeCS != nil {
			baseCommit := clibase.FirstNonEmpty(state.BaseCommitID, layerViewBaseCommit(view), ws.BaseCommitID)
			var ancestorEdits []*corev1.FileEdit
			if stack != nil {
				ancestorEdits, err = worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, baseCommit, stack, activeCS.GetId())
				if err != nil {
					return false, err
				}
			} else if cur := CurrentPatchset(activeCS); cur != nil {
				ancestorEdits = cur.GetFileEdits()
			}
			source.AncestorEdits = ancestorEdits
		}
		found, err := source.Edits(ctx, workspace.BaseSnapshot{}, transfer.DefaultCaptureHashConcurrency())
		if err != nil {
			return false, err
		}
		return len(found.Edits) > 0, nil
	}

	localBase, err := deps.readBaseSnapshot(app)
	if err != nil {
		return false, err
	}
	effectiveBase := localBase
	if activeCS != nil {
		if stack != nil {
			effectiveBase, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, localBase, stack, activeCS.GetId())
			if err != nil {
				return false, err
			}
		} else if cur := CurrentPatchset(activeCS); cur != nil && len(cur.GetFileEdits()) > 0 {
			cloned := make(map[string]workspace.BaseSnapshotFile, len(localBase.Files))
			for k, v := range localBase.Files {
				cloned[k] = v
			}
			effectiveBase = workspace.BaseSnapshot{CommitID: localBase.CommitID, Files: cloned}
			if err := worktree.ApplyFileEditsToSnapshot(ws, &effectiveBase, cur.GetFileEdits()); err != nil {
				return false, err
			}
		}
	}
	edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, effectiveBase, false)
	if err != nil {
		return false, err
	}
	return len(edits) > 0, nil
}
