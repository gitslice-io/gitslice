package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

var pendingCheckPattern = regexp.MustCompile(`required check "([^"]+)" (?:has no result|has not completed yet|status is (?:pending|queued|running))`)

type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexString(s)
		return nil
	}
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexString(strconv.FormatInt(n, 10))
		return nil
	}
	return fmt.Errorf("expected string or integer, got %s", trimmed)
}

func (b *Backend) createChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Title           string     `json:"title"`
		Description     string     `json:"description"`
		Slice           string     `json:"slice"`
		ParentChangeset string     `json:"parent_changeset"`
		Submit          bool       `json:"submit"`
		Edits           []EditSpec `json:"edits"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	if strings.TrimSpace(args.Title) == "" {
		return nil, newUserError("title_required", "a changeset needs a title", "Pass title, like a commit subject.")
	}
	if len(args.Edits) == 0 || len(args.Edits) > mcpMaxEditsPerCall {
		return nil, newUserError("invalid_edits", fmt.Sprintf("pass 1 to %d edits", mcpMaxEditsPerCall), "")
	}
	s, err := b.slice(ctx, args.Slice)
	if err != nil {
		return nil, err
	}
	client := b.changesets()
	var (
		commit             string
		stackID            string
		parentChangesetID  string
		parentPatchsetID   string
		parentResultTreeID string
		parentEdits        []*corev1.FileEdit
	)
	if parentArg := strings.TrimSpace(args.ParentChangeset); parentArg != "" {
		parentCS, err := client.GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: parentArg})
		if err != nil {
			return nil, err
		}
		parentCur := currentPatchset(parentCS)
		if parentCur == nil {
			return nil, newUserError("parent_has_no_patchset", fmt.Sprintf("parent changeset %s has no patchset yet", parentArg), "")
		}
		parentChangesetID = parentCS.GetId()
		parentPatchsetID = parentCur.GetId()
		parentResultTreeID = parentCur.GetResultTreeId()
		parentEdits = parentCur.GetFileEdits()
		stackID = parentCS.GetStackId()
		commit = firstNonEmpty(parentCur.GetBaseCommitId(), parentCS.GetBaseCommitId())
	}
	if commit == "" {
		commit, err = b.head(ctx, s.Ref)
		if err != nil {
			return nil, err
		}
	}
	built, err := b.buildFileEdits(ctx, s, editBuildOptions{
		commitID:   commit,
		rootTreeID: parentResultTreeID,
		priorEdits: parentEdits,
		upload:     true,
	}, args.Edits)
	if err != nil {
		return nil, err
	}
	createReq := &corev1.CreateChangesetRequest{
		AuthoringSlice:    s.Ref,
		BaseCommitId:      commit,
		Title:             strings.TrimSpace(args.Title),
		Description:       args.Description,
		StackId:           stackID,
		ParentChangesetId: parentChangesetID,
	}
	cs, err := client.CreateChangeset(b.ctx(ctx), createReq)
	if err != nil {
		return nil, err
	}
	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: commit,
		FileEdits:    built.fileEdits,
	}
	if parentPatchsetID != "" {
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parentPatchsetID
		updateReq.ExpectedParentPatchsetId = parentPatchsetID
	}
	patchset, err := client.UpdateChangeset(b.ctx(ctx), updateReq)
	if err != nil {
		_, _ = client.AbandonChangeset(b.ctx(ctx), &corev1.AbandonChangesetRequest{ChangesetId: cs.GetId()})
		return nil, err
	}
	out := b.changesetHeader(cs)
	out["patchset"] = patchset.GetNumber()
	if patchset.GetId() != "" {
		out["patchset_id"] = patchset.GetId()
	}
	out["changed_paths"] = patchset.GetChangedPaths()
	out["status"] = "draft"
	if args.Submit {
		for key, value := range b.submit(ctx, cs.GetId(), patchset.GetId()) {
			out[key] = value
		}
	}
	return out, nil
}

func (b *Backend) updateChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Changeset        string     `json:"changeset"`
		Mode             string     `json:"mode"`
		ExpectedPatchset flexString `json:"expected_patchset"`
		Submit           bool       `json:"submit"`
		Edits            []EditSpec `json:"edits"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	csArg := strings.TrimSpace(args.Changeset)
	if csArg == "" {
		return nil, newUserError("changeset_required", "update_changeset requires changeset", "Pass a changeset id or handle, such as 8b4ee46085.")
	}
	if len(args.Edits) == 0 || len(args.Edits) > mcpMaxEditsPerCall {
		return nil, newUserError("invalid_edits", fmt.Sprintf("pass 1 to %d edits", mcpMaxEditsPerCall), "")
	}
	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	if mode == "" {
		mode = "overlay"
	}
	if mode != "overlay" && mode != "replace" {
		return nil, newUserError("invalid_mode", fmt.Sprintf("unsupported update mode %q", args.Mode), `Use "overlay" (default) or "replace".`)
	}

	client := b.changesets()
	cs, err := client.GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: csArg})
	if err != nil {
		return nil, err
	}
	if st := cs.GetStatus(); st != "" && st != "draft" && st != "open" {
		return nil, newUserError("changeset_not_open", fmt.Sprintf("changeset %s has status %q and cannot be updated", csArg, st), "Only open draft changesets can receive new patchsets.")
	}
	current := currentPatchset(cs)
	if expected := strings.TrimSpace(string(args.ExpectedPatchset)); expected != "" {
		if current == nil || !patchsetMatchesExpected(current, expected) {
			currentDesc := "none"
			if current != nil {
				currentDesc = fmt.Sprintf("#%d (%s)", current.GetNumber(), current.GetId())
			}
			return nil, newUserError("patchset_mismatch", fmt.Sprintf("expected patchset %s, but current patchset is %s", expected, currentDesc), "Call get_changeset to inspect the latest patchset before retrying.")
		}
	}

	s, err := b.sliceFromRef(ctx, cs.GetAuthoringSlice())
	if err != nil {
		return nil, err
	}

	var (
		baseCommitID       string
		baseKind           string
		basePatchsetID     string
		parentResultTreeID string
		parentEdits        []*corev1.FileEdit
	)
	if parentID := strings.TrimSpace(cs.GetParentChangesetId()); parentID != "" {
		parentCS, err := client.GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: parentID})
		if err != nil {
			return nil, err
		}
		if parentCS.GetStatus() == "abandoned" {
			return nil, newUserError("parent_abandoned", fmt.Sprintf("parent changeset %s is abandoned", parentID), "Detach or reparent this changeset before updating it.")
		}
		parentCur := currentPatchset(parentCS)
		if parentCur == nil {
			return nil, newUserError("parent_has_no_patchset", fmt.Sprintf("parent changeset %s has no patchset yet", parentID), "")
		}
		if mode == "overlay" && current != nil && current.GetBasePatchsetId() != "" && current.GetBasePatchsetId() != parentCur.GetId() {
			parentHandle := firstNonEmpty(model.ShortChangesetID(parentCS.GetId()), parentCS.GetId())
			return nil, newUserError("parent_patchset_stale",
				fmt.Sprintf("parent changeset %s moved to patchset #%d; restack before overlaying edits", parentHandle, parentCur.GetNumber()),
				`Run restack on this stack first, or pass mode: "replace" with a complete edit set against the current parent.`)
		}
		baseKind = "patchset"
		basePatchsetID = parentCur.GetId()
		parentResultTreeID = parentCur.GetResultTreeId()
		parentEdits = parentCur.GetFileEdits()
		baseCommitID = firstNonEmpty(parentCur.GetBaseCommitId(), parentCS.GetBaseCommitId(), cs.GetBaseCommitId())
	} else {
		if current != nil {
			baseCommitID = current.GetBaseCommitId()
		}
		baseCommitID = firstNonEmpty(baseCommitID, cs.GetBaseCommitId())
	}
	if baseCommitID == "" {
		baseCommitID, err = b.head(ctx, s.Ref)
		if err != nil {
			return nil, err
		}
	}

	buildOpts := editBuildOptions{
		commitID: baseCommitID,
		upload:   true,
	}
	if mode == "overlay" && current != nil {
		buildOpts.rootTreeID = firstNonEmpty(current.GetResultTreeId(), parentResultTreeID)
		buildOpts.priorEdits = current.GetFileEdits()
	} else {
		buildOpts.rootTreeID = parentResultTreeID
		buildOpts.priorEdits = parentEdits
	}

	built, err := b.buildFileEdits(ctx, s, buildOpts, args.Edits)
	if err != nil {
		return nil, err
	}

	finalEdits := built.fileEdits
	if mode == "overlay" && current != nil && len(current.GetFileEdits()) > 0 {
		finalEdits = mergeOverlayEdits(current.GetFileEdits(), current.GetPathBases(), built.fileEdits)
		if len(finalEdits) == 0 {
			return nil, newUserError("no_effective_changes", "overlay edits cancelled all changes in the changeset", "Include at least one net edit or abandon the changeset.")
		}
	}

	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommitID,
		FileEdits:    finalEdits,
	}
	if current != nil && current.GetId() != "" {
		updateReq.ExpectedCurrentPatchsetId = current.GetId()
	}
	if basePatchsetID != "" {
		updateReq.BaseKind = baseKind
		updateReq.BasePatchsetId = basePatchsetID
		updateReq.ExpectedParentPatchsetId = basePatchsetID
	}

	patchset, err := client.UpdateChangeset(b.ctx(ctx), updateReq)
	if err != nil {
		return nil, err
	}

	out := b.changesetHeader(cs)
	out["patchset"] = patchset.GetNumber()
	if patchset.GetId() != "" {
		out["patchset_id"] = patchset.GetId()
	}
	out["mode"] = mode
	out["changed_paths"] = patchset.GetChangedPaths()
	out["status"] = "draft"
	if args.Submit {
		for key, value := range b.submit(ctx, cs.GetId(), patchset.GetId()) {
			out[key] = value
		}
	}
	return out, nil
}

func patchsetMatchesExpected(ps *corev1.Patchset, expected string) bool {
	if ps == nil {
		return false
	}
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return true
	}
	if ps.GetId() == expected || (ps.GetHandle() != "" && ps.GetHandle() == expected) {
		return true
	}
	if ps.GetNumber() > 0 && strconv.FormatInt(ps.GetNumber(), 10) == expected {
		return true
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (b *Backend) getChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Changeset string `json:"changeset"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	cs, err := b.changesets().GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: strings.TrimSpace(args.Changeset)})
	if err != nil {
		return nil, err
	}
	out := b.changesetHeader(cs)
	out["status"] = cs.GetStatus()
	if reason := cs.GetSubmitBlockedReason(); reason != "" && cs.GetStatus() != "submitted" {
		out["blocked_reason"] = reason
	}
	if cs.GetCommitId() != "" {
		out["commit_id"] = cs.GetCommitId()
	}
	if current := currentPatchset(cs); current != nil {
		out["patchset"] = current.GetNumber()
		if current.GetId() != "" {
			out["patchset_id"] = current.GetId()
		}
		if current.GetKind() != "" {
			out["patchset_kind"] = current.GetKind()
		}
		out["changed_paths"] = current.GetChangedPaths()
		var conflicts []string
		var conflictDetails []map[string]any
		for _, conflict := range current.GetConflicts() {
			if conflict == nil {
				continue
			}
			conflicts = append(conflicts, conflict.GetPath())
			detail := map[string]any{
				"path": conflict.GetPath(),
			}
			if conflict.GetConflictClass() != "" {
				detail["conflict_class"] = conflict.GetConflictClass()
			}
			if len(conflict.GetHunks()) > 0 {
				hunks := make([]map[string]any, 0, len(conflict.GetHunks()))
				for _, h := range conflict.GetHunks() {
					if h == nil {
						continue
					}
					item := map[string]any{
						"start_line": h.GetStartLine(),
						"end_line":   h.GetEndLine(),
						"base":       h.GetBase(),
						"ours":       h.GetOurs(),
						"theirs":     h.GetTheirs(),
					}
					if h.GetSymbol() != "" {
						item["symbol"] = h.GetSymbol()
					}
					hunks = append(hunks, item)
				}
				if len(hunks) > 0 {
					detail["hunks"] = hunks
				}
			}
			conflictDetails = append(conflictDetails, detail)
		}
		if len(conflicts) > 0 {
			out["conflicts"] = conflicts
			out["conflict_details"] = conflictDetails
		}
		if cc := b.checks(); cc != nil {
			resp, err := cc.ListChecks(b.ctx(ctx), &corev1.ListChecksRequest{ChangesetId: cs.GetId(), PatchsetId: current.GetId()})
			if err == nil && resp != nil {
				verdicts := formatCheckVerdicts(resp.GetChecks())
				out["check_verdicts"] = verdicts
				out["checks"] = verdicts
			}
		}
	}
	return out, nil
}

func formatCheckVerdicts(verdicts []*corev1.CheckVerdict) []map[string]any {
	sorted := make([]*corev1.CheckVerdict, 0, len(verdicts))
	for _, v := range verdicts {
		if v != nil {
			sorted = append(sorted, v)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GetCheckKey() < sorted[j].GetCheckKey() })
	out := make([]map[string]any, 0, len(sorted))
	for _, v := range sorted {
		item := map[string]any{
			"check_key": v.GetCheckKey(),
			"name":      v.GetCheckKey(),
			"status":    v.GetStatus(),
			"required":  v.GetRequired(),
		}
		if v.GetApplicability() != "" {
			item["applicability"] = v.GetApplicability()
		}
		if v.GetProducerWorkflowId() != "" {
			item["producer_workflow_id"] = v.GetProducerWorkflowId()
		}
		if ev := v.GetActiveEvidence(); ev != nil {
			if ev.GetSummary() != "" {
				item["summary"] = ev.GetSummary()
			}
			if ev.GetEvidenceKind() != "" {
				item["evidence_kind"] = ev.GetEvidenceKind()
			}
			if ev.GetRunId() != "" {
				item["run_id"] = ev.GetRunId()
			}
		}
		if ov := v.GetOverrideEvidence(); ov != nil {
			item["overridden"] = true
			if ov.GetOverrideReason() != "" {
				item["override_reason"] = ov.GetOverrideReason()
			}
		}
		out = append(out, item)
	}
	return out
}

func currentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset.Id == cs.CurrentPatchsetId {
			return patchset
		}
	}
	return cs.Patchsets[len(cs.Patchsets)-1]
}

func (b *Backend) landChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Changeset     string `json:"changeset"`
		AutoMerge     *bool  `json:"auto_merge"`
		WaitForChecks *bool  `json:"wait_for_checks"`
		Status        bool   `json:"status"`
		Cancel        bool   `json:"cancel"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	csArg := strings.TrimSpace(args.Changeset)
	if csArg == "" {
		return nil, newUserError("changeset_required", "land_changeset requires changeset", "Pass a changeset id or handle.")
	}
	if args.Status && args.Cancel {
		return nil, newUserError("invalid_arguments", "pass at most one of status or cancel", "")
	}
	cs, err := b.changesets().GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: csArg})
	if err != nil {
		return nil, err
	}
	out := b.changesetHeader(cs)
	lq := b.landQueue()
	if args.Status {
		if lq == nil {
			return nil, newUserError("land_queue_unavailable", "land queue is not available on this server", "Use get_changeset instead.")
		}
		entry, err := lq.GetLandStatus(b.ctx(ctx), &corev1.GetLandStatusRequest{ChangesetId: cs.GetId()})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return nil, newUserError("land_queue_unavailable", "server does not support the land queue yet", "Use get_changeset instead.")
			}
			return nil, err
		}
		mergeLandQueueEntryOutput(out, entry)
		return out, nil
	}
	if args.Cancel {
		if lq == nil {
			return nil, newUserError("land_queue_unavailable", "land queue is not available on this server", "")
		}
		entry, err := lq.CancelLand(b.ctx(ctx), &corev1.CancelLandRequest{ChangesetId: cs.GetId()})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				return nil, newUserError("land_queue_unavailable", "server does not support the land queue yet", "")
			}
			return nil, err
		}
		mergeLandQueueEntryOutput(out, entry)
		return out, nil
	}
	autoMerge := true
	if args.AutoMerge != nil {
		autoMerge = *args.AutoMerge
	}
	waitForChecks := true
	if args.WaitForChecks != nil {
		waitForChecks = *args.WaitForChecks
	}
	if lq != nil {
		entry, err := lq.EnqueueLand(b.ctx(ctx), &corev1.EnqueueLandRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: cs.GetCurrentPatchsetId(),
			AutoMerge:                 autoMerge,
			WaitForChecks:             waitForChecks,
		})
		if err == nil {
			mergeLandQueueEntryOutput(out, entry)
			return out, nil
		}
		if grpcstatus.Code(err) != codes.Unimplemented {
			return nil, err
		}
	}
	// Graceful fallback to direct SubmitChangeset when land queue is not exposed.
	for key, value := range b.submit(ctx, cs.GetId(), cs.GetCurrentPatchsetId()) {
		out[key] = value
	}
	return out, nil
}

func mergeLandQueueEntryOutput(out map[string]any, entry *corev1.LandQueueEntry) {
	if entry == nil {
		return
	}
	if entry.GetId() != "" {
		out["land_entry_id"] = entry.GetId()
	}
	if entry.GetState() != "" {
		out["status"] = entry.GetState()
		out["state"] = entry.GetState()
	}
	if entry.GetPosition() > 0 {
		out["position"] = entry.GetPosition()
	}
	if entry.GetCommitId() != "" {
		out["commit_id"] = entry.GetCommitId()
	}
	if entry.GetFailureReason() != "" {
		out["failure_reason"] = entry.GetFailureReason()
	}
	if entry.GetLastError() != "" {
		out["last_error"] = entry.GetLastError()
	}
	out["auto_merge"] = entry.GetAutoMerge()
	out["wait_for_checks"] = entry.GetWaitForChecks()
	if entry.GetEnqueuedAt() != "" {
		out["enqueued_at"] = entry.GetEnqueuedAt()
	}
	if entry.GetUpdatedAt() != "" {
		out["updated_at"] = entry.GetUpdatedAt()
	}
	if entry.GetCompletedAt() != "" {
		out["completed_at"] = entry.GetCompletedAt()
	}
}

func (b *Backend) submitChangeset(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Changeset string `json:"changeset"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, badArgs(err)
	}
	cs, err := b.changesets().GetChangeset(b.ctx(ctx), &corev1.GetChangesetRequest{ChangesetId: strings.TrimSpace(args.Changeset)})
	if err != nil {
		return nil, err
	}
	out := b.changesetHeader(cs)
	for key, value := range b.submit(ctx, cs.GetId(), cs.GetCurrentPatchsetId()) {
		out[key] = value
	}
	if out["status"] == "submitted" {
		revisions := len(cs.GetPatchsets())
		for _, ps := range cs.GetPatchsets() {
			if n := int(ps.GetNumber()); n > revisions {
				revisions = n
			}
		}
		if revisions >= 2 {
			out["reflection_suggested"] = true
			out["reflection_hint"] = fmt.Sprintf(
				"changeset landed after %d revisions; reflect on what changed during review/CI and offer to propose any reusable guardrail in AGENTS.md or .gitslice/config.yaml as a separate draft changeset.",
				revisions,
			)
		}
	}
	return out, nil
}

func (b *Backend) submit(ctx context.Context, changesetID, patchsetID string) map[string]any {
	res, err := b.changesets().SubmitChangeset(b.ctx(ctx), &corev1.SubmitChangesetRequest{ChangesetId: changesetID, ExpectedCurrentPatchsetId: patchsetID})
	if err != nil {
		out := map[string]any{"status": "blocked", "blocked_reason": grpcstatus.Convert(err).Message()}
		if check := pendingCheckPattern.FindStringSubmatch(grpcstatus.Convert(err).Message()); check != nil {
			out["waiting_for_check"] = check[1]
		}
		return out
	}
	status := res.GetStatus()
	if status == "" {
		status = "submitted"
	}
	out := map[string]any{"status": status}
	if res.GetCommitId() != "" {
		out["commit_id"] = res.GetCommitId()
	}
	return out
}

func (b *Backend) changesetHeader(cs *corev1.Changeset) map[string]any {
	handle := model.ShortChangesetID(cs.GetId())
	if handle == "" {
		handle = cs.GetId()
	}
	out := map[string]any{"changeset": handle, "changeset_id": cs.GetId(), "title": cs.GetTitle()}
	if cs.GetDescription() != "" {
		out["description"] = cs.GetDescription()
	}
	if cs.GetStackId() != "" {
		out["stack_id"] = cs.GetStackId()
	}
	if cs.GetParentChangesetId() != "" {
		parentHandle := model.ShortChangesetID(cs.GetParentChangesetId())
		if parentHandle == "" {
			parentHandle = cs.GetParentChangesetId()
		}
		out["parent_changeset"] = parentHandle
		out["parent_changeset_id"] = cs.GetParentChangesetId()
	}
	if b.deps.WebResourceURL != nil {
		if url := b.deps.WebResourceURL("/cs/" + handle); url != "" {
			out["url"] = url
		}
	}
	return out
}
