package changeset

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// SubmitDependenciesOutput is the JSON output for stacked/dependency submits.
type SubmitDependenciesOutput struct {
	DependencyID string                         `json:"dependency_id"`
	Status       string                         `json:"status"`
	Results      []SubmitDependencyResultOutput `json:"results"`
}

// SubmitDependencyResultOutput is one per-changeset entry inside SubmitDependenciesOutput.
type SubmitDependencyResultOutput struct {
	ChangesetID      string `json:"changeset_id"`
	Status           string `json:"status"`
	CommitID         string `json:"commit_id,omitempty"`
	PendingPublishID string `json:"pending_publish_id,omitempty"`
	BlockedReason    string `json:"blocked_reason,omitempty"`
}

// PostSubmitAutomationOutput describes an automation run triggered on a changeset.
type PostSubmitAutomationOutput struct {
	RunID      string `json:"run_id"`
	Automation string `json:"automation"`
	Event      string `json:"event"`
	Status     string `json:"status"`
}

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

// FetchChangesetAutomations fetches recent automation runs for changesetID matching eventKinds.
func FetchChangesetAutomations(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string, eventKinds ...string) []PostSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	want := make(map[string]bool, len(eventKinds))
	for _, k := range eventKinds {
		want[k] = true
	}
	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := corev1.NewAutomationServiceClient(conn).ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	var out []PostSubmitAutomationOutput
	for _, run := range resp.GetRuns() {
		if run == nil {
			continue
		}
		ev := strings.TrimSpace(run.GetEventKind())
		if len(want) > 0 && !want[ev] {
			continue
		}
		out = append(out, PostSubmitAutomationOutput{
			RunID:      run.GetId(),
			Automation: run.GetAutomationId(),
			Event:      ev,
			Status:     run.GetStatus(),
		})
	}
	return out
}

// FetchPostSubmitAutomations fetches post-submit ("push" / "changeset.submitted")
// automation runs for changesetID, pausing briefly once if async outbox runs
// have not appeared yet.
func FetchPostSubmitAutomations(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID string) []PostSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	client := corev1.NewAutomationServiceClient(conn)
	filterPost := func(runs []*corev1.AutomationRun) []PostSubmitAutomationOutput {
		var out []PostSubmitAutomationOutput
		for _, run := range runs {
			if run == nil {
				continue
			}
			ev := strings.TrimSpace(run.GetEventKind())
			if ev != "push" && ev != "changeset.submitted" {
				continue
			}
			out = append(out, PostSubmitAutomationOutput{
				RunID:      run.GetId(),
				Automation: run.GetAutomationId(),
				Event:      ev,
				Status:     run.GetStatus(),
			})
		}
		return out
	}

	callCtx, cancel := context.WithTimeout(deps.authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := client.ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	post := filterPost(resp.GetRuns())
	// Push automations are enqueued asynchronously via the outbox right after
	// publish. If this repo already ran automations on the changeset (e.g. CI),
	// pause briefly once so freshly queued push deploys show up in the summary.
	if len(post) == 0 && len(resp.GetRuns()) > 0 {
		if SleepWithContext(callCtx, 300*time.Millisecond) == nil {
			if retryResp, rerr := client.ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
				ChangesetId: changesetID,
				Limit:       20,
			}); rerr == nil {
				post = filterPost(retryResp.GetRuns())
			}
		}
	}
	return post
}

// WritePostSubmitAutomationsHint writes post-submit automation run summaries and hints.
func WritePostSubmitAutomationsHint(app clibase.App, handle string, runs []PostSubmitAutomationOutput) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	if len(runs) == 0 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto runs --changeset %s to check post-submit automations.\n", handle)
		return
	}
	fmt.Fprintln(app.Stdout(), "triggered automations:")
	for _, run := range runs {
		fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
	}
	if len(runs) == 1 {
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
}

// WriteCreateAutomationsHint writes triggered CI/automation hints after changeset creation.
func WriteCreateAutomationsHint(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, handle string) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	runs := FetchChangesetAutomations(deps, ctx, conn, cfg, changesetID, "changeset.created", "changeset.updated", "changeset.mirrored")
	if len(runs) > 0 {
		fmt.Fprintln(app.Stdout(), "triggered automations:")
		for _, run := range runs {
			fmt.Fprintf(app.Stdout(), "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
		}
		if len(runs) == 1 {
			fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
			return
		}
		fmt.Fprintf(app.Stdout(), "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
		return
	}
	fmt.Fprintf(app.Stdout(), "hint: Run gs auto runs --changeset %s to watch automations and checks.\n", handle)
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

// WriteSubmitDependencies normalizes blocked reasons and renders res as JSON or text.
func WriteSubmitDependencies(app clibase.App, opts clibase.Options, res *corev1.SubmitStackResponse) error {
	DisplaySubmitStackResponse(res)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, SubmitDependenciesOutputFromProto(res))
	}
	if opts.Quiet {
		return nil
	}
	WriteSubmitResultsText(app, res)
	return nil
}

// WriteSubmitResultsText writes per-changeset submit statuses to app.Stdout().
func WriteSubmitResultsText(app clibase.App, res *corev1.SubmitStackResponse) {
	for _, result := range res.Results {
		if result.BlockedReason != "" {
			fmt.Fprintf(app.Stdout(), "blocked %s: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId), result.BlockedReason)
			continue
		}
		fmt.Fprintf(app.Stdout(), "%s %s\n", result.Status, clibase.FirstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId))
	}
	if res.Status == "partial" {
		fmt.Fprintln(app.Stdout(), "dependencies partially submitted")
	}
}

// CLISubmitBlockReason extracts a user-facing submit block reason from err.
func CLISubmitBlockReason(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := grpcstatus.FromError(err); ok {
		if st.Message() != "" {
			return st.Message()
		}
		return st.Code().String()
	}
	return err.Error()
}

// DisplaySubmitStackResponse normalizes blocked reasons on res in place.
func DisplaySubmitStackResponse(res *corev1.SubmitStackResponse) {
	if res == nil {
		return
	}
	for _, result := range res.Results {
		if result != nil {
			result.BlockedReason = DisplaySubmitBlockedReason(result.BlockedReason)
		}
	}
}

// SubmitDependenciesOutputFromProto converts a SubmitStackResponse to SubmitDependenciesOutput.
func SubmitDependenciesOutputFromProto(res *corev1.SubmitStackResponse) SubmitDependenciesOutput {
	out := SubmitDependenciesOutput{}
	if res == nil {
		return out
	}
	out.DependencyID = res.StackId
	out.Status = res.Status
	out.Results = make([]SubmitDependencyResultOutput, 0, len(res.Results))
	for _, result := range res.Results {
		if result == nil {
			continue
		}
		out.Results = append(out.Results, SubmitDependencyResultOutput{
			ChangesetID:      result.ChangesetId,
			Status:           result.Status,
			CommitID:         result.CommitId,
			PendingPublishID: result.PendingPublishId,
			BlockedReason:    DisplaySubmitBlockedReason(result.BlockedReason),
		})
	}
	return out
}

// DisplaySubmitBlockedReason maps internal server blocked-reason enums to human phrases.
func DisplaySubmitBlockedReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "NeedsRestack", "NeedsBaseUpdate":
		return "needs base update"
	case "BlockedOnStackParent", "BlockedOnBaseChangeset":
		return "base changeset has not landed"
	default:
		return reason
	}
}

// LandedByServerMerge reports whether the changeset landed as a patchset the
// server made by merging submitted onto a newer base, rather than as
// submitted itself.
func LandedByServerMerge(cs *corev1.Changeset, submitted string) bool {
	current := CurrentPatchset(cs)
	if current == nil || submitted == "" || current.GetId() == submitted {
		return false
	}
	return current.GetKind() == model.SubmitMergeKind || current.GetKind() == model.SubmitRegenerateKind
}

// LandedPatchset returns the patchset a submit landed: the one it expected,
// else the changeset's current one.
func LandedPatchset(cs *corev1.Changeset, patchsetID string) *corev1.Patchset {
	for _, patchset := range cs.GetPatchsets() {
		if patchset.GetId() == patchsetID {
			return patchset
		}
	}
	return CurrentPatchset(cs)
}

// PostSubmitBaseSnapshot computes the new eager workspace BaseSnapshot after a
// clean submit by applying the submitted patchset's FileEdits to the prior base
// snapshot rather than scanning the potentially dirty working tree.
func PostSubmitBaseSnapshot(app clibase.App, deps Deps, ws workspace.Config, landed *corev1.Patchset, refCommitID string) (workspace.BaseSnapshot, error) {
	prior, err := deps.readBaseSnapshot(app)
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	cloned := make(map[string]workspace.BaseSnapshotFile, len(prior.Files))
	for p, f := range prior.Files {
		cloned[p] = f
	}
	next := workspace.BaseSnapshot{CommitID: refCommitID, Files: cloned}
	if landed != nil {
		if err := worktree.ApplyFileEditsToSnapshot(ws, &next, landed.GetFileEdits()); err != nil {
			return workspace.BaseSnapshot{}, err
		}
	}
	return next, nil
}

// ManifestSnapshot converts manifest into a workspace.BaseSnapshot.
func ManifestSnapshot(manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	snapshot := workspace.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]workspace.BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		snapshot.Files[entry.Path] = workspace.BaseSnapshotFile{
			Path:        entry.Path,
			RelPath:     strings.TrimPrefix(entry.Path, "/"),
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}

// LandLazyWorkspace moves a lazy workspace onto the commit its changeset
// landed in. Local changes the changeset carried leave the local layer: the
// new base has them, merged with whatever landed meanwhile. Changes made
// since the last gs create or gs modify stay local.
func LandLazyWorkspace(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lazy LazyWorkspace, landed *corev1.Patchset, commitID string, state workspace.State) error {
	manifest, ok := PatchLazyManifestForCleanSubmit(deps, ctx, conn, cfg, ws, lazy, landed, commitID)
	if !ok {
		var err error
		manifest, err = lazy.ListingAt(ctx, conn, cfg, commitID)
		if err != nil {
			return err
		}
	}
	carried := map[string]string{}
	for _, edit := range landed.GetFileEdits() {
		switch edit.GetOp() {
		case "delete":
			carried[edit.GetPath()] = "delete"
		case "mkdir":
		default:
			if edit.GetOp() == "rename" {
				carried[edit.GetOldPath()] = "delete"
			}
			if edit.GetContentHash() != "" {
				carried[edit.GetPath()] = mountd.EditFingerprint(lazyfs.Edit{Op: "upsert", ContentHash: edit.GetContentHash(), Mode: edit.GetMode()})
			}
		}
	}
	if _, err := lazy.Rebase(manifest, func(edit lazyfs.Edit) mountd.Resolution {
		if carried[edit.Path] == mountd.EditFingerprint(edit) {
			return mountd.Resolution{Theirs: true}
		}
		return mountd.Resolution{Keep: true}
	}); err != nil {
		return err
	}
	return deps.commitWorkspaceBase(app, ws, state, ManifestSnapshot(manifest))
}

// PatchLazyManifestForCleanSubmit builds and persists manifest-<commitID>
// locally by patching the workspace's current manifest with landed's FileEdits
// when the landed commit is a clean, non-merge fast-forward directly on top of
// lazy.BaseCommit(). Returns (nil, false) to fall back to Checkout whenever
// concurrent commits landed, the server merged/rewrote files, or local size or
// symlink metadata is unavailable.
func PatchLazyManifestForCleanSubmit(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	lazy LazyWorkspace,
	landed *corev1.Patchset,
	commitID string,
) (*lazyfs.Manifest, bool) {
	oldCommitID := lazy.BaseCommit()
	if commitID == "" || oldCommitID == "" || commitID == oldCommitID || landed == nil || conn == nil {
		return nil, false
	}
	if landed.GetKind() == model.SubmitMergeKind || landed.GetKind() == model.SubmitRegenerateKind {
		return nil, false
	}
	if baseCommit := landed.GetBaseCommitId(); baseCommit != "" && baseCommit != oldCommitID {
		return nil, false
	}
	commit, err := corev1.NewRepositoryServiceClient(conn).GetCommit(deps.authContext(ctx, cfg), &corev1.GetCommitRequest{CommitId: commitID})
	if err != nil || commit == nil {
		return nil, false
	}
	parents := commit.GetParentIds()
	if len(parents) != 1 || parents[0] != oldCommitID {
		return nil, false
	}
	oldManifest, err := lazy.BaseManifest()
	if err != nil {
		return nil, false
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, false
	}

	entriesByPath := map[string]lazyfs.BaseEntry{}
	sizeByHash := map[string]int64{}
	var walkManifest func(dir string)
	walkManifest = func(dir string) {
		children := oldManifest.Children(dir)
		if dir != "/" && len(children) == 0 {
			if dirEntry, ok := oldManifest.Lookup(dir); ok && dirEntry.Kind == lazyfs.KindDir {
				entriesByPath[dir] = dirEntry
			}
			return
		}
		for _, name := range children {
			child := "/" + name
			if dir != "/" {
				child = dir + "/" + name
			}
			entry, ok := oldManifest.Lookup(child)
			if !ok {
				continue
			}
			if entry.Kind == lazyfs.KindDir {
				walkManifest(child)
				continue
			}
			entriesByPath[entry.Path] = entry
			if entry.Kind == lazyfs.KindFile {
				sizeByHash[entry.ContentHash] = entry.Size
			}
		}
	}
	walkManifest("/")

	for _, edit := range landed.GetFileEdits() {
		if edit == nil {
			continue
		}
		p := edit.GetPath()
		if err := worktree.EnsureNotReservedGsPath(p); err != nil {
			return nil, false
		}
		if len(ws.IncludedPaths) > 0 && !paths.InAnyPrefix(ws.IncludedPaths, p) {
			return nil, false
		}
		if oldPath := edit.GetOldPath(); oldPath != "" {
			if err := worktree.EnsureNotReservedGsPath(oldPath); err != nil {
				return nil, false
			}
			if len(ws.IncludedPaths) > 0 && !paths.InAnyPrefix(ws.IncludedPaths, oldPath) {
				return nil, false
			}
		}
		switch edit.GetOp() {
		case "delete":
			delete(entriesByPath, p)
			prefix := strings.TrimRight(p, "/") + "/"
			for existing := range entriesByPath {
				if strings.HasPrefix(existing, prefix) {
					delete(entriesByPath, existing)
				}
			}
		case "mkdir":
			return nil, false
		case "rename":
			oldPath := edit.GetOldPath()
			oldTrim := strings.TrimRight(oldPath, "/")
			oldPrefix := oldTrim + "/"
			newTrim := strings.TrimRight(p, "/")
			moved := map[string]lazyfs.BaseEntry{}
			for existing, entry := range entriesByPath {
				var nextPath string
				switch {
				case existing == oldPath:
					nextPath = p
				case strings.HasPrefix(existing, oldPrefix):
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				default:
					continue
				}
				delete(entriesByPath, existing)
				entry.Path = nextPath
				moved[nextPath] = entry
			}
			for np, entry := range moved {
				entriesByPath[np] = entry
			}
			if edit.GetContentHash() != "" {
				entry, ok := BuildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
				if !ok {
					return nil, false
				}
				entriesByPath[p] = entry
			}
		case "copy":
			oldPath := edit.GetOldPath()
			oldTrim := strings.TrimRight(oldPath, "/")
			oldPrefix := oldTrim + "/"
			newTrim := strings.TrimRight(p, "/")
			copied := map[string]lazyfs.BaseEntry{}
			for existing, entry := range entriesByPath {
				var nextPath string
				switch {
				case existing == oldPath:
					nextPath = p
				case strings.HasPrefix(existing, oldPrefix):
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				default:
					continue
				}
				entry.Path = nextPath
				copied[nextPath] = entry
			}
			for np, entry := range copied {
				entriesByPath[np] = entry
			}
		default:
			entry, ok := BuildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
			if !ok {
				return nil, false
			}
			entriesByPath[p] = entry
		}
	}

	newEntries := make([]lazyfs.BaseEntry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		newEntries = append(newEntries, entry)
	}
	sort.Slice(newEntries, func(i, j int) bool { return newEntries[i].Path < newEntries[j].Path })
	manifest, err := lazyfs.NewManifest(commitID, newEntries)
	if err != nil {
		return nil, false
	}
	if err := mountd.WriteManifest(lazy.ManifestPath(commitID), newEntries); err != nil {
		return nil, false
	}
	return manifest, true
}

// BuildPatchedBaseEntry builds a lazyfs.BaseEntry for p using cached object
// size/symlink metadata.
func BuildPatchedBaseEntry(p, contentHash string, mode uint32, sizeByHash map[string]int64, cache interface {
	Exists(string) bool
	Path(string) (string, error)
	Read(string) ([]byte, error)
}) (lazyfs.BaseEntry, bool) {
	if contentHash == "" {
		return lazyfs.BaseEntry{}, false
	}
	if workspace.IsSymlinkMode(mode) {
		if !cache.Exists(contentHash) {
			return lazyfs.BaseEntry{}, false
		}
		data, err := cache.Read(contentHash)
		if err != nil {
			return lazyfs.BaseEntry{}, false
		}
		return lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindSymlink,
			Mode:        lazyfs.ModeSymlink,
			Size:        int64(len(data)),
			ContentHash: contentHash,
			Target:      string(data),
		}, true
	}
	size, ok := sizeByHash[contentHash]
	if !ok {
		cachePath, err := cache.Path(contentHash)
		if err != nil || !cache.Exists(contentHash) {
			return lazyfs.BaseEntry{}, false
		}
		info, err := os.Stat(cachePath)
		if err != nil {
			return lazyfs.BaseEntry{}, false
		}
		size = info.Size()
		sizeByHash[contentHash] = size
	}
	return lazyfs.BaseEntry{
		Path:        p,
		Kind:        lazyfs.KindFile,
		Mode:        worktree.NormalizedSnapshotMode(mode),
		Size:        size,
		ContentHash: contentHash,
	}, true
}
