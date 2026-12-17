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
	WatchTimeout     time.Duration
	Status           bool
	List             bool
	IncludeTerminal  bool
	Slice            string
	Cancel           bool
	AutoMerge        bool
	WaitForChecks    bool
	PushedBeforeLand bool
}

// LandQueueEntryOutput is the structured JSON output for `gs land`,
// `gs land --status`, and `gs land --cancel`.
type LandQueueEntryOutput struct {
	ID               string `json:"id,omitempty"`
	ChangesetID      string `json:"changeset_id"`
	Changeset        string `json:"changeset"`
	State            string `json:"state"`
	Position         int32  `json:"position,omitempty"`
	CommitID         string `json:"commit_id,omitempty"`
	TargetRef        string `json:"target_ref,omitempty"`
	FailureReason    string `json:"failure_reason,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	AutoMerge        bool   `json:"auto_merge"`
	WaitForChecks    bool   `json:"wait_for_checks"`
	EnqueuedAt       string `json:"enqueued_at,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
	CompletedAt      string `json:"completed_at,omitempty"`
	WebURL           string `json:"web_url,omitempty"`
	PushedBeforeLand bool   `json:"pushed,omitempty"`
}

// LandQueueListOutput is the structured JSON output for `gs land --list`.
type LandQueueListOutput struct {
	Slice     string                 `json:"slice"`
	TargetRef string                 `json:"target_ref,omitempty"`
	Entries   []LandQueueEntryOutput `json:"entries"`
}

func isTerminalLandState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "landed", "evicted", "errored", "canceled":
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
//     then calls `EnqueueLand` to auto-merge once required checks and approvals
//     turn green, with graceful fallback to `SubmitChangeset` if the server
//     returns `Unimplemented`.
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

	pushed := landOpts.PushedBeforeLand
	if !landOpts.NoPush {
		didPush, err := autoPushDirtyWorkspaceBeforeLand(app, deps, ctx, opts, requestedID, landOpts.Message)
		if err != nil {
			return err
		}
		if didPush {
			pushed = true
		}
	}

	target, err := deps.resolveChangesetTarget(app, requestedID)
	if err != nil {
		return err
	}
	cfg, ws, state := target.Config, target.Workspace, target.State
	changesetID := target.ChangesetID
	usingWorkspaceCurrent := target.UsingWorkspaceCurrent
	hasWorkspace := target.HasWorkspace

	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: changesetID})
	if err != nil {
		return err
	}
	expectedPatchsetID := cs.CurrentPatchsetId
	if usingWorkspaceCurrent && state.CurrentPatchsetID != "" {
		expectedPatchsetID = state.CurrentPatchsetID
	}
	if usingWorkspaceCurrent && hasWorkspace {
		conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if hasConflicts && conflictState.ChangesetID == cs.Id && (conflictState.PatchsetID == "" || conflictState.PatchsetID == expectedPatchsetID) {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs push before landing.")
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
			if !opts.Quiet && !opts.JSONOutput() {
				fmt.Fprintln(app.Stderr(), "server does not support land queue yet; falling back to direct submit")
			}
			return RunStackSubmit(app, deps, ctx, opts, requestedID, false, "", true, landOpts.WatchTimeout)
		}
		return err
	}

	if landOpts.Wait && !isTerminalLandState(entry.GetState()) {
		entry, err = waitForLandEntry(app, deps, ctx, opts, changesetClient, cfg, cs.Id, entry, landOpts.WatchTimeout)
		if err != nil {
			return err
		}
	}

	if entry.GetState() == "landed" && usingWorkspaceCurrent && hasWorkspace {
		advanceWorkspaceAfterLand(app, deps, ctx, opts, conn, cfg, ws, state, changesetClient, cs, expectedPatchsetID, entry.GetCommitId())
	}

	out := landQueueEntryOutputFromProto(entry, pushed)
	if err := writeLandEntryOutput(app, opts, out, false); err != nil {
		return err
	}
	if entry.GetState() == "landed" && !opts.Quiet && !opts.JSONOutput() {
		postAutomations := FetchPostSubmitAutomations(deps, ctx, conn, cfg, cs.Id)
		WritePostSubmitAutomationsHint(app, out.Changeset, postAutomations)
	}
	if landOpts.Wait {
		if err := terminalLandFailureError(entry); err != nil {
			return err
		}
	}
	return nil
}

// RunLandStatus queries `ChangesetService.GetLandStatus` for requestedID (or
// the active workspace changeset), optionally polling until terminal when wait
// is true.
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
			entry, err = waitForLandEntry(app, deps, ctx, opts, changesetClient, s.Config(), target.ChangesetID, entry, watchTimeout)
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

func waitForLandEntry(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	client corev1.ChangesetServiceClient,
	cfg workspace.UserConfig,
	changesetID string,
	initial *corev1.LandQueueEntry,
	timeout time.Duration,
) (*corev1.LandQueueEntry, error) {
	waitCfg := resolveWaitConfig(deps.ChangesetWait)
	deadline := time.Now().Add(timeout)
	entry := initial
	lastState := entry.GetState()
	step := 0
	for !isTerminalLandState(entry.GetState()) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return entry, clibase.UserError(
				"land_wait_timeout",
				fmt.Sprintf("timed out waiting for %s to land (last state: %s)", clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID), entry.GetState()),
				"Run gs land --status to check progress.",
			)
		}
		delay := waitCfg.PublishPollDelay(step, "pending_publish")
		step++
		if delay > remaining {
			delay = remaining
		}
		if err := waitCfg.Sleep(ctx, delay); err != nil {
			return entry, err
		}
		next, err := client.GetLandStatus(deps.authContext(ctx, cfg), &corev1.GetLandStatusRequest{
			ChangesetId: changesetID,
			EntryId:     entry.GetId(),
		})
		if err != nil {
			return entry, err
		}
		entry = next
		if entry.GetState() != lastState && !opts.Quiet && !opts.JSONOutput() {
			label := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(changesetID), changesetID)
			fmt.Fprintf(app.Stderr(), "land %s: %s\n", label, entry.GetState())
			lastState = entry.GetState()
		}
	}
	return entry, nil
}

func terminalLandFailureError(entry *corev1.LandQueueEntry) error {
	if entry == nil {
		return nil
	}
	state := strings.ToLower(strings.TrimSpace(entry.GetState()))
	if state == "" || state == "landed" || !isTerminalLandState(state) {
		return nil
	}
	reason := clibase.FirstNonEmpty(entry.GetFailureReason(), entry.GetLastError(), state)
	handle := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
	return clibase.UserError(
		"land_"+state,
		fmt.Sprintf("changeset %s did not land (%s): %s", handle, state, reason),
		"Fix the issue, push a new revision with gs push, and run gs land again.",
	)
}

func writeLandEntryOutput(app clibase.App, opts clibase.Options, out LandQueueEntryOutput, statusOnly bool) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	switch out.State {
	case "landed":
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
			fmt.Fprintf(app.Stdout(), "hint: Run gs land --status %s to check progress, or gs land --cancel %s to cancel.\n", out.Changeset, out.Changeset)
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
