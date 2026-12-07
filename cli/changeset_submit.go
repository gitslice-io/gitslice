package cli

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/cmd/auto"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/workspace"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type submitDependenciesOutput struct {
	DependencyID string                         `json:"dependency_id"`
	Status       string                         `json:"status"`
	Results      []submitDependencyResultOutput `json:"results"`
}

type submitDependencyResultOutput struct {
	ChangesetID      string `json:"changeset_id"`
	Status           string `json:"status"`
	CommitID         string `json:"commit_id,omitempty"`
	PendingPublishID string `json:"pending_publish_id,omitempty"`
	BlockedReason    string `json:"blocked_reason,omitempty"`
}

// submitWhenChecksReport submits a changeset gs create just made. Its required
// checks start when it is created, so a submit right away is often blocked
// only because they have not reported; it waits for them (up to timeout) and
// tries again. Anything else that blocks the submit is returned as it is.
func (r Runner) submitWhenChecksReport(ctx context.Context, opts commandOptions, conn *grpc.ClientConn, cfg UserConfig, state WorkspaceState, timeout time.Duration) (*corev1.SubmitStackResponse, error) {
	var res *corev1.SubmitStackResponse
	err := r.retrySubmitWhileChecksPending(ctx, opts, conn, cfg, timeout, func(remaining time.Duration) (string, string, error) {
		var err error
		res, err = r.submitActivePath(ctx, conn, cfg, state, true, remaining)
		if err != nil {
			return "", "", err
		}
		for _, result := range res.Results {
			if check := pendingRequiredCheckName(result.BlockedReason); check != "" {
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

func (r Runner) runChangesetSubmit(ctx context.Context, opts commandOptions, requestedID string, watch bool, watchTimeout time.Duration) error {
	target, err := r.resolveChangesetTarget(requestedID)
	if err != nil {
		return err
	}
	cfg, ws, state, hasWorkspace, changesetID, usingWorkspaceCurrent := target.Config, target.Workspace, target.State, target.HasWorkspace, target.ChangesetID, target.UsingWorkspaceCurrent
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	changesetClient := corev1.NewChangesetServiceClient(conn)
	cs, err := changesetClient.GetChangeset(authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID})
	if err != nil {
		return err
	}
	changesetLabel := firstNonEmpty(displayChangesetID(cs), changesetID)
	expectedPatchsetID := cs.CurrentPatchsetId
	if usingWorkspaceCurrent && state.CurrentPatchsetID != "" {
		expectedPatchsetID = state.CurrentPatchsetID
	}
	if usingWorkspaceCurrent && hasWorkspace {
		conflictState, hasConflicts, err := r.readWorkspaceConflictState()
		if err != nil {
			return err
		}
		if hasConflicts && conflictState.ChangesetID == changesetID && (conflictState.PatchsetID == "" || conflictState.PatchsetID == expectedPatchsetID) {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs cs update before submitting.")
		}
	}
	submitReq := &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: expectedPatchsetID,
	}
	var res *corev1.SubmitChangesetResponse
	if watch {
		// Required checks that have not reported yet are waited for (up to the
		// watch timeout), as gs create --submit does.
		var submitErr error
		if err := r.retrySubmitWhileChecksPending(ctx, opts, conn, cfg, watchTimeout, func(_ time.Duration) (string, string, error) {
			res, submitErr = changesetClient.SubmitChangeset(authContext(ctx, cfg), submitReq)
			if submitErr != nil {
				if check := pendingRequiredCheckName(grpcstatus.Convert(submitErr).Message()); check != "" {
					return check, changesetID, nil
				}
				return "", "", submitErr
			}
			return "", "", nil
		}); err != nil {
			if !isUserErrorCode(err, "required_check_failed") {
				auto.ReportSingleFailingCheck(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, changesetID, grpcstatus.Convert(err).Message())
			}
			return err
		}
		err = submitErr
	} else {
		res, err = changesetClient.SubmitChangeset(authContext(ctx, cfg), submitReq)
	}
	if err != nil {
		auto.ReportSingleFailingCheck(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, changesetID, grpcstatus.Convert(err).Message())
		return err
	}
	commitID := res.CommitId
	refCommitID := res.NewRefCommitId
	status := res.Status
	if watch && (refCommitID == "" || res.Status == "pending_publish") {
		var err error
		commitID, refCommitID, err = r.waitForChangesetPublished(ctx, conn, cfg, changesetID, changesetLabel, watchTimeout, !opts.Quiet && !opts.JSONOutput())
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
	var lazy *lazyWorkspace
	if hasWorkspace {
		if lazy, err = r.currentLazyWorkspace(); err != nil {
			return err
		}
	}
	// A server that merged the changeset onto a newer base (merge on submit)
	// landed more than this workspace holds: its files are not the new base,
	// so gs sync brings the merge in rather than this taking them as landed.
	mergedOnSubmit := false
	landedCS := cs
	if status == "submitted" && usingWorkspaceCurrent && hasWorkspace {
		if landed, err := changesetClient.GetChangeset(authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID}); err == nil {
			landedCS = landed
			mergedOnSubmit = landedByServerMerge(landed, expectedPatchsetID)
		}
	}
	if mergedOnSubmit {
		if !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintln(r.stderr(), "the base had moved, so the server merged this changeset onto the latest base before landing it; run gs sync to bring the merge into this workspace")
		}
	} else if status == "submitted" && usingWorkspaceCurrent && lazy != nil {
		if err := r.landLazyWorkspace(ctx, conn, cfg, ws, lazy, landedPatchset(landedCS, expectedPatchsetID), refCommitID, state); err != nil {
			fmt.Fprintf(r.stderr(), "warning: the changeset landed, but the lazy workspace keeps its old base (%v); run gs sync\n", err)
		}
	} else if status == "submitted" && usingWorkspaceCurrent && hasWorkspace {
		nextBase, err := r.postSubmitBaseSnapshot(ws, landedPatchset(landedCS, expectedPatchsetID), refCommitID)
		if err != nil {
			return err
		}
		if err := r.commitWorkspaceBase(ws, state, nextBase); err != nil {
			return err
		}
	}
	handle := firstNonEmpty(model.ShortChangesetID(changesetID), changesetID)
	webURL := webResourceURL("/cs/" + handle)
	reflectSuggested, reflectHint := false, ""
	var postAutomations []postSubmitAutomationOutput
	if status == "submitted" {
		reflectSuggested, reflectHint = reflectionHintForChangeset(landedCS)
		postAutomations = r.fetchPostSubmitAutomations(ctx, conn, cfg, firstNonEmpty(landedCS.GetId(), cs.GetId(), changesetID))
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
		return r.writeJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	if status != "submitted" {
		label := firstNonEmpty(changesetLabel, changesetID)
		fmt.Fprintf(r.Stdout, "submit accepted for %s; status: %s\n", label, status)
		fmt.Fprintf(r.Stdout, "Run gs cs status --watch %s to wait for publish.\n", label)
		if webURL != "" {
			fmt.Fprintf(r.Stdout, "view: %s\n", webURL)
		}
		return nil
	}
	// The changeset and its link come first: agents copy the first id they
	// see, and the commit id is not a changeset id (its /cs/ link is a 404).
	fmt.Fprintf(r.Stdout, "submitted changeset %s to %s\n", handle, res.TargetRef)
	if webURL != "" {
		fmt.Fprintf(r.Stdout, "view: %s\n", webURL)
	}
	if commitID != "" {
		fmt.Fprintf(r.Stdout, "landed as commit %s (a commit id, not a changeset id; share the view link)\n", commitID)
	}
	r.writePostSubmitAutomationsHint(handle, postAutomations)
	if reflectSuggested {
		fmt.Fprintf(r.Stdout, "hint: %s\n", reflectHint)
	}
	return nil
}

type postSubmitAutomationOutput struct {
	RunID      string `json:"run_id"`
	Automation string `json:"automation"`
	Event      string `json:"event"`
	Status     string `json:"status"`
}

func (r Runner) fetchChangesetAutomations(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID string, eventKinds ...string) []postSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	want := make(map[string]bool, len(eventKinds))
	for _, k := range eventKinds {
		want[k] = true
	}
	callCtx, cancel := context.WithTimeout(authContext(ctx, cfg), 2*time.Second)
	defer cancel()
	resp, err := corev1.NewAutomationServiceClient(conn).ListAutomationRuns(callCtx, &corev1.ListAutomationRunsRequest{
		ChangesetId: changesetID,
		Limit:       20,
	})
	if err != nil {
		return nil
	}
	var out []postSubmitAutomationOutput
	for _, run := range resp.GetRuns() {
		if run == nil {
			continue
		}
		ev := strings.TrimSpace(run.GetEventKind())
		if len(want) > 0 && !want[ev] {
			continue
		}
		out = append(out, postSubmitAutomationOutput{
			RunID:      run.GetId(),
			Automation: run.GetAutomationId(),
			Event:      ev,
			Status:     run.GetStatus(),
		})
	}
	return out
}

func (r Runner) fetchPostSubmitAutomations(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID string) []postSubmitAutomationOutput {
	if conn == nil || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	client := corev1.NewAutomationServiceClient(conn)
	filterPost := func(runs []*corev1.AutomationRun) []postSubmitAutomationOutput {
		var out []postSubmitAutomationOutput
		for _, run := range runs {
			if run == nil {
				continue
			}
			ev := strings.TrimSpace(run.GetEventKind())
			if ev != "push" && ev != "changeset.submitted" {
				continue
			}
			out = append(out, postSubmitAutomationOutput{
				RunID:      run.GetId(),
				Automation: run.GetAutomationId(),
				Event:      ev,
				Status:     run.GetStatus(),
			})
		}
		return out
	}

	callCtx, cancel := context.WithTimeout(authContext(ctx, cfg), 2*time.Second)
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
		if sleepWithContext(callCtx, 300*time.Millisecond) == nil {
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

func (r Runner) writePostSubmitAutomationsHint(handle string, runs []postSubmitAutomationOutput) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	if len(runs) == 0 {
		fmt.Fprintf(r.Stdout, "hint: Run gs auto runs --changeset %s to check post-submit automations.\n", handle)
		return
	}
	fmt.Fprintln(r.Stdout, "triggered automations:")
	for _, run := range runs {
		fmt.Fprintf(r.Stdout, "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
	}
	if len(runs) == 1 {
		fmt.Fprintf(r.Stdout, "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
		return
	}
	fmt.Fprintf(r.Stdout, "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
}

func (r Runner) writeCreateAutomationsHint(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, changesetID, handle string) {
	if strings.TrimSpace(handle) == "" {
		return
	}
	runs := r.fetchChangesetAutomations(ctx, conn, cfg, changesetID, "changeset.created", "changeset.updated", "changeset.mirrored")
	if len(runs) > 0 {
		fmt.Fprintln(r.Stdout, "triggered automations:")
		for _, run := range runs {
			fmt.Fprintf(r.Stdout, "  %-24s %s (%s)\n", run.Automation, run.RunID, run.Status)
		}
		if len(runs) == 1 {
			fmt.Fprintf(r.Stdout, "hint: Run gs auto logs --changeset %s %s --follow (or gs auto runs --changeset %s) to watch.\n", handle, runs[0].Automation, handle)
			return
		}
		fmt.Fprintf(r.Stdout, "hint: Run gs auto logs --changeset %s <automation> --follow (or gs auto runs --changeset %s) to watch.\n", handle, handle)
		return
	}
	fmt.Fprintf(r.Stdout, "hint: Run gs auto runs --changeset %s to watch automations and checks.\n", handle)
}

func (r Runner) runStackSubmit(ctx context.Context, opts commandOptions, requestedID string, stackFlag bool, subtree string, watch bool, watchTimeout time.Duration) error {
	if !stackFlag && strings.TrimSpace(subtree) == "" {
		if strings.TrimSpace(requestedID) == "" {
			cfg, _, state, err := r.loadLocalState()
			if err != nil {
				return err
			}
			if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
				if err := rejectPreStackWorkspaceState(state); err != nil {
					return err
				}
			}
			if state.ActiveStackID != "" && state.CurrentChangesetID != "" {
				return r.runStackSubmitActivePath(ctx, opts, cfg, state, watch, watchTimeout)
			}
		}
		return r.runChangesetSubmit(ctx, opts, requestedID, watch, watchTimeout)
	}
	target, err := r.resolveChangesetTarget(requestedID)
	if err != nil {
		return err
	}
	cfg, state := target.Config, target.State
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := state.ActiveStackID
	if stackID == "" {
		if requestedID != "" {
			cs, err := r.getChangeset(ctx, cfg, requestedID)
			if err != nil {
				return err
			}
			stackID = cs.StackId
		}
	}
	if stackID == "" {
		return userError("no_active_stack", "no active dependency tree in workspace", "Run gs create first or pass a dependent changeset id.")
	}
	subtreeRoot := strings.TrimSpace(subtree)
	var conflictState WorkspaceConflictState
	var hasConflicts bool
	if target.HasWorkspace && stackID == state.ActiveStackID {
		conflictState, hasConflicts, err = r.readWorkspaceConflictState()
		if err != nil {
			return err
		}
		if hasConflicts && (subtreeRoot == "" || conflictState.ChangesetID == "" || sameChangesetSelector(subtreeRoot, conflictState.ChangesetID)) {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
		}
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	if hasConflicts && subtreeRoot != "" {
		if conflictInSubtree, err := r.conflictInStackSubtree(authContext(ctx, cfg), stackClient, stackID, subtreeRoot, conflictState, state.CurrentChangesetID); err != nil {
			return err
		} else if conflictInSubtree {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
		}
	}
	var res *corev1.SubmitStackResponse
	if watch {
		err = r.retrySubmitWhileChecksPending(ctx, opts, conn, cfg, watchTimeout, func(_ time.Duration) (string, string, error) {
			var submitErr error
			res, submitErr = stackClient.SubmitStack(authContext(ctx, cfg), &corev1.SubmitStackRequest{
				StackId:                stackID,
				SubtreeRootChangesetId: subtreeRoot,
			})
			if submitErr != nil {
				return "", "", submitErr
			}
			for _, result := range res.Results {
				if check := pendingRequiredCheckName(result.BlockedReason); check != "" {
					return check, result.ChangesetId, nil
				}
			}
			return "", "", nil
		})
	} else {
		res, err = stackClient.SubmitStack(authContext(ctx, cfg), &corev1.SubmitStackRequest{
			StackId:                stackID,
			SubtreeRootChangesetId: subtreeRoot,
		})
	}
	if err != nil {
		return err
	}
	if watch {
		changesetClient := corev1.NewChangesetServiceClient(conn)
		for _, result := range res.Results {
			if result.Status == "pending_publish" || result.Status == "submitted" {
				commitID, _, waitErr := r.waitForChangesetPublished(ctx, conn, cfg, result.ChangesetId, result.ChangesetId, watchTimeout, false)
				if waitErr == nil && commitID != "" {
					result.Status = "submitted"
					result.CommitId = commitID
				}
				if cs, getErr := changesetClient.GetChangeset(authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: result.ChangesetId}); getErr == nil && cs != nil {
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
	if err := r.writeSubmitDependencies(opts, res); err != nil {
		return err
	}
	auto.ReportFailingChecks(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, res)
	return nil
}

func (r Runner) conflictInStackSubtree(callCtx context.Context, stackClient corev1.ChangesetStackServiceClient, stackID, subtreeRoot string, conflictState WorkspaceConflictState, currentChangesetID string) (bool, error) {
	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		if grpcstatus.Code(err) == codes.Unimplemented {
			return conflictState.ChangesetID == currentChangesetID, nil
		}
		return false, err
	}
	rootEntry := stackEntryByChangesetSelector(stack, subtreeRoot)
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

func (r Runner) runStackSubmitActivePath(ctx context.Context, opts commandOptions, cfg UserConfig, state WorkspaceState, watch bool, watchTimeout time.Duration) error {
	conflictState, hasConflicts, err := r.readWorkspaceConflictState()
	if err != nil {
		return err
	}
	if hasConflicts && (conflictState.ChangesetID == "" || conflictState.ChangesetID == state.CurrentChangesetID) && (conflictState.PatchsetID == "" || state.CurrentPatchsetID == "" || conflictState.PatchsetID == state.CurrentPatchsetID) {
		return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	var res *corev1.SubmitStackResponse
	if watch {
		// Required checks that have not reported yet are waited for.
		res, err = r.submitWhenChecksReport(ctx, opts, conn, cfg, state, watchTimeout)
	} else {
		res, err = r.submitActivePath(ctx, conn, cfg, state, false, watchTimeout)
	}
	if err != nil {
		return err
	}
	if err := r.writeSubmitDependencies(opts, res); err != nil {
		return err
	}
	auto.ReportFailingChecks(r.asApp(), r.autoDeps(), ctx, conn, cfg, opts, res)
	// Something the server would not submit is a failed submit, as with
	// gs create --submit: a script must not read it as landed.
	if res.Status == "partial" {
		return userError("submit_blocked", "could not submit every changeset", "Fix what blocks it (above), then run gs submit again.")
	}
	if !opts.Quiet && !opts.JSONOutput() {
		for i := len(res.Results) - 1; i >= 0; i-- {
			item := res.Results[i]
			if item != nil && item.Status == "submitted" && strings.TrimSpace(item.ChangesetId) != "" {
				handle := firstNonEmpty(model.ShortChangesetID(item.ChangesetId), item.ChangesetId)
				postAutomations := r.fetchPostSubmitAutomations(ctx, conn, cfg, item.ChangesetId)
				r.writePostSubmitAutomationsHint(handle, postAutomations)
				break
			}
		}
		if suggested, hint := r.stackReflectionHint(ctx, conn, cfg, res); suggested {
			fmt.Fprintf(r.Stdout, "hint: %s\n", hint)
		}
	}
	return nil
}

func (r Runner) writeSubmitDependencies(opts commandOptions, res *corev1.SubmitStackResponse) error {
	displaySubmitStackResponse(res)
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, submitDependenciesOutputFromProto(res))
	}
	if opts.Quiet {
		return nil
	}
	r.writeSubmitResultsText(res)
	return nil
}

func (r Runner) writeSubmitResultsText(res *corev1.SubmitStackResponse) {
	for _, result := range res.Results {
		if result.BlockedReason != "" {
			fmt.Fprintf(r.Stdout, "blocked %s: %s\n", firstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId), result.BlockedReason)
			continue
		}
		fmt.Fprintf(r.Stdout, "%s %s\n", result.Status, firstNonEmpty(model.ShortChangesetID(result.ChangesetId), result.ChangesetId))
	}
	if res.Status == "partial" {
		fmt.Fprintln(r.Stdout, "dependencies partially submitted")
	}
}

func cliSubmitBlockReason(err error) string {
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

func displaySubmitStackResponse(res *corev1.SubmitStackResponse) {
	if res == nil {
		return
	}
	for _, result := range res.Results {
		if result != nil {
			result.BlockedReason = displaySubmitBlockedReason(result.BlockedReason)
		}
	}
}

func submitDependenciesOutputFromProto(res *corev1.SubmitStackResponse) submitDependenciesOutput {
	out := submitDependenciesOutput{}
	if res == nil {
		return out
	}
	out.DependencyID = res.StackId
	out.Status = res.Status
	out.Results = make([]submitDependencyResultOutput, 0, len(res.Results))
	for _, result := range res.Results {
		if result == nil {
			continue
		}
		out.Results = append(out.Results, submitDependencyResultOutput{
			ChangesetID:      result.ChangesetId,
			Status:           result.Status,
			CommitID:         result.CommitId,
			PendingPublishID: result.PendingPublishId,
			BlockedReason:    displaySubmitBlockedReason(result.BlockedReason),
		})
	}
	return out
}

func displaySubmitBlockedReason(reason string) string {
	switch strings.TrimSpace(reason) {
	case "NeedsRestack", "NeedsBaseUpdate":
		return "needs base update"
	case "BlockedOnStackParent", "BlockedOnBaseChangeset":
		return "base changeset has not landed"
	default:
		return reason
	}
}

// landedPatchset is the patchset a submit landed: the one it expected, else
// the changeset's current one.
// landedByServerMerge reports whether the changeset landed as a patchset the
// server made by merging submitted onto a newer base, rather than as
// submitted itself.
func landedByServerMerge(cs *corev1.Changeset, submitted string) bool {
	current := currentPatchset(cs)
	if current == nil || submitted == "" || current.GetId() == submitted {
		return false
	}
	return current.GetKind() == model.SubmitMergeKind || current.GetKind() == model.SubmitRegenerateKind
}

func landedPatchset(cs *corev1.Changeset, patchsetID string) *corev1.Patchset {
	for _, patchset := range cs.GetPatchsets() {
		if patchset.GetId() == patchsetID {
			return patchset
		}
	}
	return currentPatchset(cs)
}

// postSubmitBaseSnapshot computes the new eager workspace BaseSnapshot after a
// clean submit by applying the submitted patchset's FileEdits to the prior base
// snapshot rather than scanning the potentially dirty working tree.
func (r Runner) postSubmitBaseSnapshot(ws WorkspaceConfig, landed *corev1.Patchset, refCommitID string) (BaseSnapshot, error) {
	prior, err := r.readBaseSnapshot()
	if err != nil {
		return BaseSnapshot{}, err
	}
	cloned := make(map[string]BaseSnapshotFile, len(prior.Files))
	for p, f := range prior.Files {
		cloned[p] = f
	}
	next := BaseSnapshot{CommitID: refCommitID, Files: cloned}
	if landed != nil {
		if err := applyFileEditsToSnapshot(ws, &next, landed.GetFileEdits()); err != nil {
			return BaseSnapshot{}, err
		}
	}
	return next, nil
}

// landLazyWorkspace moves a lazy workspace onto the commit its changeset
// landed in. Local changes the changeset carried leave the local layer: the
// new base has them, merged with whatever landed meanwhile. Changes made
// since the last gs create or gs modify stay local.
func (r Runner) landLazyWorkspace(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lazy *lazyWorkspace, landed *corev1.Patchset, commitID string, state WorkspaceState) error {
	manifest, ok := r.patchLazyManifestForCleanSubmit(ctx, conn, cfg, ws, lazy, landed, commitID)
	if !ok {
		var err error
		manifest, err = r.lazyListingAt(ctx, conn, cfg, lazy, commitID)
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
				carried[edit.GetPath()] = editFingerprint(lazyfs.Edit{Op: "upsert", ContentHash: edit.GetContentHash(), Mode: edit.GetMode()})
			}
		}
	}
	if _, err := r.rebaseLazyWorkspace(lazy, manifest, func(edit lazyfs.Edit) mountResolution {
		if carried[edit.Path] == editFingerprint(edit) {
			return mountResolution{Theirs: true}
		}
		return mountResolution{Keep: true}
	}); err != nil {
		return err
	}
	return r.commitWorkspaceBase(ws, state, manifestSnapshot(manifest))
}

// patchLazyManifestForCleanSubmit builds and persists manifest-<commitID>
// locally by patching the workspace's current manifest with landed's FileEdits
// when the landed commit is a clean, non-merge fast-forward directly on top of
// lazy.BaseCommit(). Returns (nil, false) to fall back to Checkout whenever
// concurrent commits landed, the server merged/rewrote files, or local size or
// symlink metadata is unavailable.
func (r Runner) patchLazyManifestForCleanSubmit(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	lazy *lazyWorkspace,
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
	commit, err := corev1.NewRepositoryServiceClient(conn).GetCommit(authContext(ctx, cfg), &corev1.GetCommitRequest{CommitId: commitID})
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
	cache, err := r.objectCache()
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
		if err := ensureNotReservedGsPath(p); err != nil {
			return nil, false
		}
		if len(ws.IncludedPaths) > 0 && !paths.InAnyPrefix(ws.IncludedPaths, p) {
			return nil, false
		}
		if oldPath := edit.GetOldPath(); oldPath != "" {
			if err := ensureNotReservedGsPath(oldPath); err != nil {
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
				entry, ok := buildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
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
			entry, ok := buildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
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
	if err := writeManifest(r.mountManifestPath(lazy.ID, commitID), newEntries); err != nil {
		return nil, false
	}
	return manifest, true
}

func buildPatchedBaseEntry(p, contentHash string, mode uint32, sizeByHash map[string]int64, cache interface {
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
		Mode:        normalizedSnapshotMode(mode),
		Size:        size,
		ContentHash: contentHash,
	}, true
}
