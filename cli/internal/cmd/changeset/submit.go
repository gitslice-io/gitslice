package changeset

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// SubmitWhenChecksReport submits a changeset gs create just made. Its required
// checks start when it is created, so a submit right away is often blocked
// only because they have not reported; it waits for them (up to timeout) and
// tries again. Anything else that blocks the submit is returned as it is.
func SubmitWhenChecksReport(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, conn *grpc.ClientConn, cfg workspace.UserConfig, state workspace.State, timeout time.Duration) (*corev1.SubmitStackResponse, error) {
	var res *corev1.SubmitStackResponse
	err := RetrySubmitWhileChecksPending(app, deps, ctx, opts, conn, cfg, timeout, func(remaining time.Duration) (string, string, error) {
		var err error
		res, err = SubmitActivePath(app, deps, ctx, conn, cfg, state, true, remaining)
		if err != nil {
			return "", "", err
		}
		for _, result := range res.Results {
			if check := PendingRequiredCheckName(result.BlockedReason); check != "" {
				return check, result.ChangesetId, nil
			}
		}
		return "", "", nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// RunChangesetSubmit submits a single changeset (watching for required checks
// and publish when watch is true) and advances workspace base metadata when clean.
func RunChangesetSubmit(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, watch bool, watchTimeout time.Duration) error {
	target, err := deps.resolveChangesetTarget(app, requestedID)
	if err != nil {
		return err
	}
	cfg, ws, state, hasWorkspace, changesetID, usingWorkspaceCurrent := target.Config, target.Workspace, target.State, target.HasWorkspace, target.ChangesetID, target.UsingWorkspaceCurrent
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	changesetClient := corev1.NewChangesetServiceClient(conn)
	cs, err := changesetClient.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID})
	if err != nil {
		return err
	}
	if canonical := strings.TrimSpace(cs.GetId()); canonical != "" {
		changesetID = canonical
	}
	changesetLabel := clibase.FirstNonEmpty(DisplayChangesetID(cs), changesetID)
	expectedPatchsetID := cs.CurrentPatchsetId
	if usingWorkspaceCurrent && state.CurrentPatchsetID != "" {
		expectedPatchsetID = state.CurrentPatchsetID
	}
	if usingWorkspaceCurrent && hasWorkspace {
		conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if hasConflicts && conflictState.ChangesetID == changesetID && (conflictState.PatchsetID == "" || conflictState.PatchsetID == expectedPatchsetID) {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs cs update before submitting.")
		}
	}
	submitReq := &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: expectedPatchsetID,
		OverrideChecks:            deps.OverrideChecks,
		OverrideReason:            deps.OverrideReason,
	}
	var res *corev1.SubmitChangesetResponse
	if watch {
		// Required checks that have not reported yet are waited for (up to the
		// watch timeout), as gs create --submit does.
		var submitErr error
		if err := RetrySubmitWhileChecksPending(app, deps, ctx, opts, conn, cfg, watchTimeout, func(_ time.Duration) (string, string, error) {
			res, submitErr = changesetClient.SubmitChangeset(deps.authContext(ctx, cfg), submitReq)
			if submitErr != nil {
				if check := PendingRequiredCheckName(grpcstatus.Convert(submitErr).Message()); check != "" {
					return check, changesetID, nil
				}
				return "", "", submitErr
			}
			return "", "", nil
		}); err != nil {
			if !clibase.IsUserErrorCode(err, "required_check_failed") && deps.ReportSingleFailingCheck != nil {
				deps.ReportSingleFailingCheck(ctx, conn, cfg, opts, changesetID, grpcstatus.Convert(err).Message())
			}
			return err
		}
		err = submitErr
	} else {
		res, err = changesetClient.SubmitChangeset(deps.authContext(ctx, cfg), submitReq)
	}
	if err != nil {
		if deps.ReportSingleFailingCheck != nil {
			deps.ReportSingleFailingCheck(ctx, conn, cfg, opts, changesetID, grpcstatus.Convert(err).Message())
		}
		return err
	}
	commitID := res.CommitId
	refCommitID := res.NewRefCommitId
	status := res.Status
	if watch && (refCommitID == "" || res.Status == "pending_publish") {
		var err error
		commitID, refCommitID, err = WaitForChangesetPublished(app, deps, ctx, conn, cfg, changesetID, changesetLabel, watchTimeout, !opts.Quiet && !opts.JSONOutput())
		if err != nil {
			return err
		}
		status = "submitted"
	}
	if status == "" {
		status = "submitted"
	}
	// A lazy workspace moves its layers onto what landed instead of being
	// rescanned, which would fetch every file of the slice.
	var lazy LazyWorkspace
	if hasWorkspace {
		if lazy, err = deps.currentLazyWorkspace(); err != nil {
			return err
		}
	}
	// A server that merged the changeset onto a newer base (merge on submit)
	// landed more than this workspace holds: its files are not the new base,
	// so gs sync brings the merge in rather than this taking them as landed.
	mergedOnSubmit := false
	landedCS := cs
	if status == "submitted" && usingWorkspaceCurrent && hasWorkspace {
		if landed, err := changesetClient.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID}); err == nil {
			landedCS = landed
			mergedOnSubmit = LandedByServerMerge(landed, expectedPatchsetID)
		}
	}
	if mergedOnSubmit {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintln(app.Stderr(), "the base had moved, so the server merged this changeset onto the latest base before landing it; run gs sync to bring the merge into this workspace")
		}
	} else if status == "submitted" && usingWorkspaceCurrent && lazy != nil {
		if err := LandLazyWorkspace(app, deps, ctx, conn, cfg, ws, lazy, LandedPatchset(landedCS, expectedPatchsetID), refCommitID, state); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: the changeset landed, but the lazy workspace keeps its old base (%v); run gs sync\n", err)
		}
	} else if status == "submitted" && usingWorkspaceCurrent && hasWorkspace {
		nextBase, err := PostSubmitBaseSnapshot(app, deps, ws, LandedPatchset(landedCS, expectedPatchsetID), refCommitID)
		if err != nil {
			return err
		}
		if err := deps.commitWorkspaceBase(app, ws, state, nextBase); err != nil {
			return err
		}
	}
	handle := clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
	webURL := clibase.WebResourceURL("/cs/" + handle)
	reflectSuggested, reflectHint := false, ""
	var postAutomations []PostSubmitAutomationOutput
	if status == "submitted" {
		reflectSuggested, reflectHint = ReflectionHintForChangeset(landedCS)
		postAutomations = FetchPostSubmitAutomations(deps, ctx, conn, cfg, clibase.FirstNonEmpty(landedCS.GetId(), cs.GetId(), changesetID))
	}
	if opts.JSONOutput() {
		// changeset and changeset_url name the changeset; commit_id is the
		// native commit it landed as, which is not a changeset id and has no
		// /cs/ page. Share changeset_url.
		payload := map[string]any{
			"changeset_id":      cs.Id,
			"changeset":         handle,
			"changeset_url":     webURL,
			"commit_id":         commitID,
			"target_ref":        res.TargetRef,
			"new_ref_commit_id": refCommitID,
			"status":            status,
			"web_url":           webURL,
		}
		if len(postAutomations) > 0 {
			payload["triggered_automations"] = postAutomations
		}
		if reflectSuggested {
			payload["reflection_suggested"] = true
			payload["reflection_hint"] = reflectHint
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	if status != "submitted" {
		label := clibase.FirstNonEmpty(changesetLabel, changesetID)
		fmt.Fprintf(app.Stdout(), "submit accepted for %s; status: %s\n", label, status)
		fmt.Fprintf(app.Stdout(), "Run gs cs status --watch %s to wait for publish.\n", label)
		if webURL != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", webURL)
		}
		return nil
	}
	// The changeset and its link come first: agents copy the first id they
	// see, and the commit id is not a changeset id (its /cs/ link is a 404).
	fmt.Fprintf(app.Stdout(), "submitted changeset %s to %s\n", handle, res.TargetRef)
	if webURL != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", webURL)
	}
	if commitID != "" {
		fmt.Fprintf(app.Stdout(), "landed as commit %s (a commit id, not a changeset id; share the view link)\n", commitID)
	}
	WritePostSubmitAutomationsHint(app, handle, postAutomations)
	if reflectSuggested {
		fmt.Fprintf(app.Stdout(), "hint: %s\n", reflectHint)
	}
	return nil
}

// RunStackSubmit handles top-level `gs submit` for single changesets, active
// dependency paths, whole stacks (--stack/--with-dependencies), and subtrees.
func RunStackSubmit(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, stackFlag bool, subtree string, watch bool, watchTimeout time.Duration) error {
	if !stackFlag && strings.TrimSpace(subtree) == "" {
		if strings.TrimSpace(requestedID) == "" {
			cfg, _, state, err := deps.loadLocalState(app)
			if err != nil {
				return err
			}
			if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
				if err := RejectPreStackWorkspaceState(state); err != nil {
					return err
				}
			}
			if state.ActiveStackID != "" && state.CurrentChangesetID != "" {
				return RunStackSubmitActivePath(app, deps, ctx, opts, cfg, state, watch, watchTimeout)
			}
		}
		return RunChangesetSubmit(app, deps, ctx, opts, requestedID, watch, watchTimeout)
	}
	target, err := deps.resolveChangesetTarget(app, requestedID)
	if err != nil {
		return err
	}
	cfg, state := target.Config, target.State
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := state.ActiveStackID
	if stackID == "" {
		if requestedID != "" {
			cs, err := GetChangeset(app, deps, ctx, cfg, requestedID)
			if err != nil {
				return err
			}
			stackID = cs.StackId
		}
	}
	if stackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first or pass a dependent changeset id.")
	}
	subtreeRoot := strings.TrimSpace(subtree)
	var conflictState workspace.ConflictState
	var hasConflicts bool
	if target.HasWorkspace && stackID == state.ActiveStackID {
		conflictState, hasConflicts, err = deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if hasConflicts && (subtreeRoot == "" || conflictState.ChangesetID == "" || SameChangesetSelector(subtreeRoot, conflictState.ChangesetID)) {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
		}
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	if hasConflicts && subtreeRoot != "" {
		if conflictInSubtree, err := conflictInStackSubtree(deps.authContext(ctx, cfg), stackClient, stackID, subtreeRoot, conflictState, state.CurrentChangesetID); err != nil {
			return err
		} else if conflictInSubtree {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
		}
	}
	var res *corev1.SubmitStackResponse
	if watch {
		err = RetrySubmitWhileChecksPending(app, deps, ctx, opts, conn, cfg, watchTimeout, func(_ time.Duration) (string, string, error) {
			var submitErr error
			res, submitErr = stackClient.SubmitStack(deps.authContext(ctx, cfg), &corev1.SubmitStackRequest{
				StackId:                stackID,
				SubtreeRootChangesetId: subtreeRoot,
				OverrideChecks:         deps.OverrideChecks,
				OverrideReason:         deps.OverrideReason,
			})
			if submitErr != nil {
				return "", "", submitErr
			}
			for _, result := range res.Results {
				if check := PendingRequiredCheckName(result.BlockedReason); check != "" {
					return check, result.ChangesetId, nil
				}
			}
			return "", "", nil
		})
	} else {
		res, err = stackClient.SubmitStack(deps.authContext(ctx, cfg), &corev1.SubmitStackRequest{
			StackId:                stackID,
			SubtreeRootChangesetId: subtreeRoot,
			OverrideChecks:         deps.OverrideChecks,
			OverrideReason:         deps.OverrideReason,
		})
	}
	if err != nil {
		return err
	}
	if watch {
		changesetClient := corev1.NewChangesetServiceClient(conn)
		for _, result := range res.Results {
			if result.Status == "pending_publish" || result.Status == "submitted" {
				commitID, _, waitErr := WaitForChangesetPublished(app, deps, ctx, conn, cfg, result.ChangesetId, result.ChangesetId, watchTimeout, false)
				if waitErr == nil && commitID != "" {
					result.Status = "submitted"
					result.CommitId = commitID
				}
				if cs, getErr := changesetClient.GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: result.ChangesetId}); getErr == nil && cs != nil {
					if cs.Status == "submitted" {
						result.Status = "submitted"
						if cs.CommitId != "" {
							result.CommitId = cs.CommitId
						}
					}
				}
			}
		}
	}
	if err := WriteSubmitDependencies(app, opts, res); err != nil {
		return err
	}
	if deps.ReportFailingChecks != nil {
		deps.ReportFailingChecks(ctx, conn, cfg, opts, res)
	}
	return nil
}

func conflictInStackSubtree(callCtx context.Context, stackClient corev1.ChangesetStackServiceClient, stackID, subtreeRoot string, conflictState workspace.ConflictState, currentChangesetID string) (bool, error) {
	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented {
			return conflictState.ChangesetID == currentChangesetID, nil
		}
		return false, err
	}
	rootEntry := StackEntryByChangesetSelector(stack, subtreeRoot)
	if rootEntry == nil {
		return false, nil
	}
	entriesByID := map[string]*corev1.ChangesetStackEntry{}
	for _, item := range stack.Entries {
		if item != nil {
			entriesByID[item.ChangesetId] = item
		}
	}
	cur := entriesByID[conflictState.ChangesetID]
	for cur != nil {
		if cur.ChangesetId == rootEntry.ChangesetId {
			return true, nil
		}
		if cur.ParentChangesetId == "" {
			break
		}
		cur = entriesByID[cur.ParentChangesetId]
	}
	return false, nil
}

// RunStackSubmitActivePath submits the active changeset and its ancestors base-first.
func RunStackSubmitActivePath(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cfg workspace.UserConfig, state workspace.State, watch bool, watchTimeout time.Duration) error {
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return err
	}
	if hasConflicts && (conflictState.ChangesetID == "" || conflictState.ChangesetID == state.CurrentChangesetID) && (conflictState.PatchsetID == "" || state.CurrentPatchsetID == "" || conflictState.PatchsetID == state.CurrentPatchsetID) {
		return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	var res *corev1.SubmitStackResponse
	if watch {
		// Required checks that have not reported yet are waited for.
		res, err = SubmitWhenChecksReport(app, deps, ctx, opts, conn, cfg, state, watchTimeout)
	} else {
		res, err = SubmitActivePath(app, deps, ctx, conn, cfg, state, false, watchTimeout)
	}
	if err != nil {
		return err
	}
	if err := WriteSubmitDependencies(app, opts, res); err != nil {
		return err
	}
	if deps.ReportFailingChecks != nil {
		deps.ReportFailingChecks(ctx, conn, cfg, opts, res)
	}
	// Something the server would not submit is a failed submit, as with
	// gs create --submit: a script must not read it as landed.
	if res.Status == "partial" {
		return clibase.UserError("submit_blocked", "could not submit every changeset", "Fix what blocks it (above), then run gs submit again.")
	}
	if !opts.Quiet && !opts.JSONOutput() {
		for i := len(res.Results) - 1; i >= 0; i-- {
			item := res.Results[i]
			if item != nil && item.Status == "submitted" && strings.TrimSpace(item.ChangesetId) != "" {
				handle := clibase.FirstNonEmpty(model.ShortChangesetID(item.ChangesetId), item.ChangesetId)
				postAutomations := FetchPostSubmitAutomations(deps, ctx, conn, cfg, item.ChangesetId)
				WritePostSubmitAutomationsHint(app, handle, postAutomations)
				break
			}
		}
		if suggested, hint := StackReflectionHint(deps, ctx, conn, cfg, res); suggested {
			fmt.Fprintf(app.Stdout(), "hint: %s\n", hint)
		}
	}
	return nil
}
