package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *ChangesetStackService) Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	stack, err := s.getStackWithSlice(ctx, req.StackId, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	entries := selectedRestackEntries(stack, req.StartChangesetId, req.IncludeSiblings)
	if len(entries) == 0 {
		if err := s.authorizeStackOwner(ctx, subjectID, stack, authz.ActionPropose); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, "stack entry not found")
	}
	if err := s.authorizeStackEntries(ctx, subjectID, entries, authz.ActionPropose, true); err != nil {
		return nil, err
	}
	response := &corev1.RestackResponse{StackId: stack.Id, Status: "clean"}
	selectedRoot := false
	conflictedAncestors := map[string]bool{}
	updatedByID := map[string]*corev1.Changeset{}
	for _, entry := range entries {
		if entry.ParentChangesetId != "" && conflictedAncestors[entry.ParentChangesetId] {
			conflictedAncestors[entry.ChangesetId] = true
			continue
		}
		if entry.ParentChangesetId == "" {
			selectedRoot = true
		}
		cs, err := s.Changesets.Get(ctx, entry.ChangesetId)
		if err != nil {
			return nil, grpcError(err)
		}
		var parentCS *corev1.Changeset
		if entry.ParentChangesetId != "" {
			parentCS = updatedByID[entry.ParentChangesetId]
		}
		refreshed, updated, conflicted, becameRoot, err := s.restackSingleEntry(
			ctx,
			stack,
			entry.State,
			entry.ParentChangesetId,
			cs,
			parentCS,
			req.TargetBaseCommitId,
		)
		if err != nil {
			return nil, err
		}
		if becameRoot {
			selectedRoot = true
		}
		if conflicted {
			response.Status = "conflicts"
			conflictedAncestors[entry.ChangesetId] = true
		}
		if refreshed != nil {
			updatedByID[entry.ChangesetId] = refreshed
		}
		if updated && refreshed != nil {
			response.Entries = append(response.Entries, refreshed)
		}
	}
	if err := s.resolveChangesetAuthors(ctx, response.Entries...); err != nil {
		return nil, grpcError(err)
	}
	// The tree now starts at the target commit: its roots moved there, or were
	// submitted and are part of its history. Workspaces compare their base
	// against it before the next sync, status or modify.
	if target := strings.TrimSpace(req.TargetBaseCommitId); selectedRoot && target != "" && target != stack.BaseCommitId {
		if err := s.Changesets.SetStackBaseCommit(ctx, stack.Id, target); err != nil {
			return nil, grpcError(err)
		}
	}
	if stack.Status == "partial" {
		if err := s.Changesets.SetStackStatus(ctx, stack.Id, "open"); err != nil {
			return nil, grpcError(err)
		}
	}
	return response, nil
}

// restackSingleEntry rebases a single stack entry onto its current parent
// patchset (or onto targetBaseCommitID / the landed parent commit when its
// parent has been submitted or it is a root). Keeping restack scoped to one
// entry lets SubmitStack advance a D-deep stack in O(D) instead of O(D^2).
func (s *ChangesetStackService) restackSingleEntry(
	ctx context.Context,
	stack *corev1.ChangesetStack,
	entryState string,
	entryParentID string,
	cs *corev1.Changeset,
	parentCS *corev1.Changeset,
	targetBaseCommitID string,
) (refreshed *corev1.Changeset, updated bool, conflicted bool, becameRoot bool, err error) {
	parentID := strings.TrimSpace(entryParentID)
	if parentID == "" {
		becameRoot = true
	}
	if cs == nil || cs.Status == "submitted" || cs.Status == "abandoned" || cs.Status == "pending_publish" {
		return cs, false, false, becameRoot, nil
	}
	current := currentPatchset(cs)
	if current == nil {
		return cs, false, false, becameRoot, nil
	}
	changesetService := s.changesetService()
	promotedCommitID := ""
	if parentID != "" {
		parent := parentCS
		if parent == nil {
			parent, err = s.Changesets.Get(ctx, parentID)
			if err != nil {
				return nil, false, false, becameRoot, grpcError(err)
			}
		}
		if parent.Status == "submitted" {
			if strings.TrimSpace(cs.ParentChangesetId) != "" {
				if _, err := s.Changesets.ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
					StackId:              stack.Id,
					ChangesetId:          cs.Id,
					NewParentChangesetId: "",
				}); err != nil {
					return nil, false, false, becameRoot, grpcError(err)
				}
				cs, err = s.Changesets.Get(ctx, cs.Id)
				if err != nil {
					return nil, false, false, becameRoot, grpcError(err)
				}
				current = currentPatchset(cs)
				if current == nil {
					return cs, false, false, true, nil
				}
			}
			parentID = ""
			becameRoot = true
			promotedCommitID = strings.TrimSpace(parent.CommitId)
		} else {
			parentPatchset := currentPatchset(parent)
			if parentPatchset == nil || parentPatchset.ResultTreeId == "" {
				return nil, false, false, becameRoot, status.Error(codes.FailedPrecondition, "parent changeset has no preview patchset")
			}
			if len(parentPatchset.Conflicts) > 0 {
				return cs, false, true, becameRoot, nil
			}
			childBaseCommitID := firstNonEmptyRestackString(targetBaseCommitID, parent.BaseCommitId, cs.BaseCommitId)
			if current.BasePatchsetId == parentPatchset.Id && entryState != "needs_restack" && (strings.TrimSpace(targetBaseCommitID) == "" || current.BaseCommitId == childBaseCommitID) {
				return cs, false, false, becameRoot, nil
			}
			update, err := s.rebasedUpdate(ctx, cs, current, childBaseCommitID, parentPatchset.ResultTreeId, &corev1.UpdateChangesetRequest{
				ChangesetId:               cs.Id,
				ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
				BaseCommitId:              childBaseCommitID,
				BaseKind:                  "patchset",
				BasePatchsetId:            parentPatchset.Id,
				ExpectedParentPatchsetId:  parentPatchset.Id,
			})
			if err != nil {
				return nil, false, false, becameRoot, err
			}
			refreshed, isConflict, err := s.restackUpdateOrConflict(ctx, changesetService, cs, update)
			if err != nil {
				return nil, false, false, becameRoot, err
			}
			return refreshed, true, isConflict || len(update.Conflicts) > 0, becameRoot, nil
		}
	}

	targetCommitID := firstNonEmptyRestackString(targetBaseCommitID, promotedCommitID)
	if targetCommitID == "" {
		if entryState != "needs_restack" && current.BaseKind != "patchset" {
			return cs, false, false, becameRoot, nil
		}
		targetCommitID = firstNonEmptyRestackString(stack.BaseCommitId, cs.BaseCommitId)
		if targetCommitID == "" {
			return cs, false, false, becameRoot, nil
		}
	}
	if current.BaseKind != "patchset" && current.BaseCommitId == targetCommitID && entryState != "needs_restack" {
		if len(current.Conflicts) > 0 {
			return cs, false, true, becameRoot, nil
		}
		return cs, false, false, becameRoot, nil
	}
	update, err := s.rebasedUpdate(ctx, cs, current, targetCommitID, "", &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
		BaseCommitId:              targetCommitID,
		BaseKind:                  "commit",
	})
	if err != nil {
		return nil, false, false, becameRoot, err
	}
	refreshed, isConflict, err := s.restackUpdateOrConflict(ctx, changesetService, cs, update)
	if err != nil {
		return nil, false, false, becameRoot, err
	}
	return refreshed, true, isConflict || len(update.Conflicts) > 0, becameRoot, nil
}

// rebasedUpdate fills an update that moves a changeset's patchset onto a new
// base with its edits taken there (rebaseEdits). Conflicts found, and those
// the patchset still has unresolved, make it a conflict patchset, which
// cannot be submitted until a new patchset resolves them.
func (s *ChangesetStackService) rebasedUpdate(ctx context.Context, cs *corev1.Changeset, current *corev1.Patchset, newBaseCommitID, newBaseTreeID string, update *corev1.UpdateChangesetRequest) (*corev1.UpdateChangesetRequest, error) {
	edits, conflicts, err := s.rebaseEdits(ctx, cs, current, newBaseCommitID, newBaseTreeID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, conflict := range conflicts {
		seen[conflict.GetPath()] = true
	}
	for _, unresolved := range current.GetConflicts() {
		if unresolved != nil && !seen[unresolved.GetPath()] {
			conflicts = append(conflicts, unresolved)
		}
	}
	update.FileEdits = edits
	update.PatchsetKind = storage.RestackKind
	if len(conflicts) > 0 {
		update.Conflicts = conflicts
		update.PatchsetKind = "conflict"
	}
	return update, nil
}

func (s *ChangesetStackService) restackUpdateOrConflict(ctx context.Context, changesetService ChangesetService, cs *corev1.Changeset, req *corev1.UpdateChangesetRequest) (*corev1.Changeset, bool, error) {
	attemptedEdits := cloneFileEdits(req.FileEdits)
	if _, err := changesetService.updateChangeset(ctx, req, true); err != nil {
		if !restackReplayMayBecomeConflict(err) {
			return nil, false, err
		}
		conflictReq := proto.Clone(req).(*corev1.UpdateChangesetRequest)
		conflictReq.FileEdits = nil
		conflictReq.Conflicts = restackConflictsFromEdits(cs, attemptedEdits, req.BaseCommitId)
		conflictReq.PatchsetKind = "conflict"
		if len(conflictReq.Conflicts) == 0 {
			conflictReq.Conflicts = []*corev1.PatchsetConflict{{
				Path:            "/",
				ConflictClass:   "restack",
				OldBaseCommitId: cs.BaseCommitId,
				NewBaseCommitId: req.BaseCommitId,
			}}
		}
		if _, conflictErr := changesetService.UpdateChangeset(ctx, conflictReq); conflictErr != nil {
			return nil, false, err
		}
		refreshed, getErr := s.Changesets.Get(ctx, cs.Id)
		if getErr != nil {
			return nil, false, grpcError(getErr)
		}
		return refreshed, true, nil
	}
	refreshed, err := s.Changesets.Get(ctx, cs.Id)
	if err != nil {
		return nil, false, grpcError(err)
	}
	return refreshed, false, nil
}

func restackReplayMayBecomeConflict(err error) bool {
	switch status.Code(err) {
	case codes.Aborted, codes.FailedPrecondition, codes.NotFound:
		return true
	default:
		return false
	}
}

func restackConflictsFromEdits(cs *corev1.Changeset, edits []*corev1.FileEdit, newBaseCommitID string) []*corev1.PatchsetConflict {
	seen := map[string]*corev1.PatchsetConflict{}
	out := []*corev1.PatchsetConflict{}
	add := func(p string, edit *corev1.FileEdit) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if existing, ok := seen[p]; ok {
			if existing.LocalContentHash == "" && edit != nil && edit.Path == p && edit.ContentHash != "" && edit.Op != "delete" {
				existing.LocalContentHash = edit.ContentHash
			}
			return
		}
		conflict := &corev1.PatchsetConflict{
			Path:            p,
			ConflictClass:   "restack",
			OldBaseCommitId: cs.BaseCommitId,
			NewBaseCommitId: newBaseCommitID,
		}
		if edit != nil && edit.Path == p && edit.ContentHash != "" && edit.Op != "delete" {
			conflict.LocalContentHash = edit.ContentHash
		}
		seen[p] = conflict
		out = append(out, conflict)
	}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		add(edit.Path, edit)
		add(edit.OldPath, edit)
	}
	return out
}

func (s *ChangesetStackService) SubmitStack(ctx context.Context, req *corev1.SubmitStackRequest) (*corev1.SubmitStackResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	stack, err := s.getStackWithSlice(ctx, req.StackId, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	entries := selectedStackEntries(stack, req.SubtreeRootChangesetId)
	if len(entries) == 0 {
		if err := s.authorizeStackOwner(ctx, subjectID, stack, authz.ActionSubmit); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, "stack entry not found")
	}
	if err := s.authorizeStackEntries(ctx, subjectID, entries, authz.ActionSubmit, true); err != nil {
		return nil, err
	}
	overrideChecks, err := authorizeAndNormalizeOverrideChecks(ctx, s.Auth, subjectID, stack.GetAuthoringSlice().GetAccount(), req.GetOverrideChecks())
	if err != nil {
		return nil, err
	}
	if len(overrideChecks) > 0 {
		slog.WarnContext(ctx, "admin overrode required checks on stack submit",
			"stack_id", stack.GetId(),
			"checks", overrideChecks,
			"actor", subjectID,
			"reason", strings.TrimSpace(req.GetOverrideReason()),
		)
	}
	ctx, _ = withCapturedAttribution(ctx, s.Auth, subjectID)
	response := &corev1.SubmitStackResponse{StackId: stack.Id, Status: "submitted"}
	blocked := false
	advancedAncestors := map[string]bool{}
	blockedAncestors := map[string]bool{}

	// Track per-entry state and latest changeset locally so SubmitStack
	// advances in O(D) without reloading all D changesets via GetStack or
	// cascading Restack across the remaining subtree on every iteration.
	entryStateByID := make(map[string]string, len(stack.Entries))
	latestCSByID := make(map[string]*corev1.Changeset, len(stack.Entries))
	for _, item := range stack.Entries {
		if item == nil {
			continue
		}
		entryStateByID[item.ChangesetId] = item.State
		if item.Changeset != nil {
			latestCSByID[item.ChangesetId] = item.Changeset
		}
	}

	changesets := s.changesetService()
	for _, initialEntry := range entries {
		entryID := initialEntry.ChangesetId
		entryState := entryStateByID[entryID]
		cs, err := s.Changesets.Get(ctx, entryID)
		if err != nil {
			return nil, grpcError(err)
		}
		latestCSByID[entryID] = cs
		if err := enforceAPIKeyWritePathsForPatchsetAt(ctx, s.Repository, subjectID, cs, currentPatchset(cs)); err != nil {
			return nil, err
		}
		if cs.Status == "submitted" {
			advancedAncestors[entryID] = true
			if commitID := strings.TrimSpace(cs.CommitId); commitID != "" {
				stack.BaseCommitId = commitID
			}
			response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
				ChangesetId: entryID,
				Status:      "submitted",
				CommitId:    cs.CommitId,
			})
			continue
		}
		if cs.Status == "abandoned" {
			response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
				ChangesetId: entryID,
				Status:      "abandoned",
			})
			continue
		}
		if err := s.requireNotFollowerProtected(ctx, cs); err != nil {
			return nil, err
		}
		emitSubmitted := cs.Status != "pending_publish" && cs.Status != "submitted"

		parentBlocked := (initialEntry.ParentChangesetId != "" && blockedAncestors[initialEntry.ParentChangesetId]) ||
			(cs.ParentChangesetId != "" && blockedAncestors[cs.ParentChangesetId])
		if parentBlocked {
			blocked = true
			blockedAncestors[entryID] = true
			response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
				ChangesetId:   entryID,
				Status:        "blocked",
				BlockedReason: "BlockedOnBaseChangeset",
			})
			continue
		}

		parentSubmitted := false
		parentPatchsetMismatch := false
		parentID := firstNonEmptyRestackString(cs.ParentChangesetId, initialEntry.ParentChangesetId)
		var parentCS *corev1.Changeset
		if parentID != "" {
			cachedParent := latestCSByID[parentID]
			// Re-fetch parent when we don't have it cached, when it was
			// pending_publish (it may have published asynchronously), or when
			// this child's parent pointer was cleared by publish promotion.
			if cachedParent == nil || cachedParent.Status == "pending_publish" || cs.ParentChangesetId == "" {
				if liveParent, parentErr := s.Changesets.Get(ctx, parentID); parentErr == nil && liveParent != nil {
					parentCS = liveParent
					latestCSByID[parentID] = liveParent
				}
			} else {
				parentCS = cachedParent
			}
			if parentCS != nil {
				if parentCS.Status == "submitted" {
					parentSubmitted = true
					if commitID := strings.TrimSpace(parentCS.CommitId); commitID != "" {
						stack.BaseCommitId = commitID
					}
				} else if cur := currentPatchset(cs); cur != nil && cur.GetBaseKind() == "patchset" && cur.GetBasePatchsetId() != parentCS.GetCurrentPatchsetId() {
					parentPatchsetMismatch = true
				}
			}
		}
		if cs.ParentChangesetId == "" && initialEntry.ParentChangesetId != "" && parentSubmitted {
			entryState = "needs_restack"
			entryStateByID[entryID] = entryState
		}
		shouldAutoRestack := entryState == "needs_restack" ||
			parentPatchsetMismatch ||
			advancedAncestors[initialEntry.ParentChangesetId] ||
			advancedAncestors[cs.ParentChangesetId] ||
			parentSubmitted
		if shouldAutoRestack && cs.Status == "draft" {
			refreshed, updated, conflicted, _, restackErr := s.restackSingleEntry(
				ctx,
				stack,
				entryState,
				parentID,
				cs,
				parentCS,
				"",
			)
			if restackErr != nil {
				return nil, restackErr
			}
			if refreshed != nil {
				cs = refreshed
				latestCSByID[entryID] = cs
			}
			if updated {
				entryState = "draft"
				entryStateByID[entryID] = entryState
				advancedAncestors[entryID] = true
			}
			if cur := currentPatchset(cs); conflicted || len(cur.GetConflicts()) > 0 {
				blocked = true
				blockedAncestors[entryID] = true
				response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
					ChangesetId:   entryID,
					Status:        "blocked",
					BlockedReason: "merge conflict at " + conflictPathList(cur.GetConflicts()),
				})
				continue
			}
		}

		if entryState == "needs_restack" {
			blocked = true
			blockedAncestors[entryID] = true
			response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
				ChangesetId:   entryID,
				Status:        "blocked",
				BlockedReason: "NeedsBaseUpdate",
			})
			continue
		}
		if cs.Status == "draft" {
			if cur := currentPatchset(cs); cur != nil && len(cur.Conflicts) == 0 && len(cur.FileEdits) == 0 && len(cur.ChangedPaths) == 0 {
				blocked = true
				blockedAncestors[entryID] = true
				response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
					ChangesetId:   entryID,
					Status:        "blocked",
					BlockedReason: "changeset has no changes to submit",
				})
				continue
			}
		}
		var entryOverrides []string
		if len(overrideChecks) > 0 {
			entryOverrides, err = authorizeAndNormalizeOverrideChecks(ctx, s.Auth, subjectID, cs.GetAuthoringSlice().GetAccount(), overrideChecks)
			if err != nil {
				return nil, err
			}
		}
		var res *corev1.SubmitChangesetResponse
		extra, err := changesets.submitExtras(ctx, cs, entryOverrides...)
		if err == nil {
			applyAdminCheckOverrides(&extra, entryOverrides)
			res, err = changesets.submitPatchset(ctx, entryID, cs.CurrentPatchsetId, extra)
		}
		merged := false
		var mergedMessage string
		if err != nil && parentID != "" && (isStaleBase(err) || strings.Contains(err.Error(), "NeedsBaseUpdate") || errors.Is(err, storage.ErrConflict) || status.Code(err) == codes.FailedPrecondition) {
			// The parent changeset may have transitioned from pending_publish
			// to submitted right between our loop's pre-check and submitPatchset:
			// publish-time promotion clears child.parent_changeset_id, sets
			// entry.state = 'needs_restack', and advances the target ref.
			// Restack only this entry onto the newly landed parent and retry
			// once instead of returning a transient partial stack status.
			liveParent, parentErr := s.Changesets.Get(ctx, parentID)
			if parentErr == nil && liveParent != nil && liveParent.GetStatus() == "submitted" {
				latestCSByID[parentID] = liveParent
				if commitID := strings.TrimSpace(liveParent.CommitId); commitID != "" {
					stack.BaseCommitId = commitID
				}
				if liveCS, getErr := s.Changesets.Get(ctx, entryID); getErr == nil && liveCS != nil {
					cs = liveCS
					latestCSByID[entryID] = cs
				}
				refreshed, updated, conflicted, _, restackErr := s.restackSingleEntry(
					ctx,
					stack,
					"needs_restack",
					parentID,
					cs,
					liveParent,
					"",
				)
				if restackErr == nil && refreshed != nil {
					cs = refreshed
					latestCSByID[entryID] = cs
					if updated {
						entryState = "draft"
						entryStateByID[entryID] = entryState
					}
					if cur := currentPatchset(cs); !conflicted && len(cur.GetConflicts()) == 0 {
						if updated {
							advancedAncestors[entryID] = true
						}
						if retryExtra, extraErr := changesets.submitExtras(ctx, cs, entryOverrides...); extraErr == nil {
							applyAdminCheckOverrides(&retryExtra, entryOverrides)
							res, err = changesets.submitPatchset(ctx, entryID, cs.CurrentPatchsetId, retryExtra)
						} else {
							err = extraErr
						}
					}
				}
			}
		}
		if isStaleBase(err) && cs.GetParentChangesetId() == "" {
			// A root of the tree goes onto the latest base like a changeset
			// submitted alone (merge on submit); its dependents follow it by
			// restack, as they do when it moves any other way.
			if mergedRes, mergedErr, applied := changesets.mergeAndSubmit(ctx, cs, cs.CurrentPatchsetId, entryOverrides); applied {
				merged = true
				advancedAncestors[entryID] = true
				if refreshedCS, getErr := s.Changesets.Get(ctx, entryID); getErr == nil && refreshedCS != nil {
					cs = refreshedCS
					latestCSByID[entryID] = cs
				}
				res, err = mergedRes, mergedErr
				if mergedErr != nil {
					mergedMessage = status.Convert(mergedErr).Message()
				}
			}
		}
		if err != nil {
			blocked = true
			blockedAncestors[entryID] = true
			reason := submitBlockReason(err)
			if refreshed, getErr := s.Changesets.Get(ctx, entryID); !merged && getErr == nil && refreshed.SubmitBlockedReason != "" {
				reason = refreshed.SubmitBlockedReason
			}
			if merged {
				reason = mergedMessage
			}
			response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
				ChangesetId:   entryID,
				Status:        "blocked",
				BlockedReason: reason,
			})
			continue
		}
		if emitSubmitted {
			s.emitChangesetSubmitted(ctx, cs, subjectID)
		}
		if res.Status == "submitted" {
			advancedAncestors[entryID] = true
			if commitID := strings.TrimSpace(res.CommitId); commitID != "" {
				stack.BaseCommitId = commitID
			}
		}
		// Keep local cache reflecting the submitted/pending_publish state so
		// immediate children know whether parent may publish asynchronously.
		if cached := latestCSByID[entryID]; cached != nil {
			cloned := proto.Clone(cached).(*corev1.Changeset)
			cloned.Status = res.Status
			if res.CommitId != "" {
				cloned.CommitId = res.CommitId
			}
			latestCSByID[entryID] = cloned
		}
		response.Results = append(response.Results, &corev1.SubmitStackEntryResult{
			ChangesetId:      entryID,
			Status:           res.Status,
			CommitId:         res.CommitId,
			PendingPublishId: res.PendingPublishId,
		})
	}
	if blocked {
		response.Status = "partial"
		if err := s.Changesets.SetStackStatus(ctx, stack.Id, "partial"); err != nil {
			return nil, grpcError(err)
		}
		return response, nil
	}
	if stack.Status == "partial" {
		if err := s.Changesets.SetStackStatus(ctx, stack.Id, "open"); err != nil {
			return nil, grpcError(err)
		}
	}
	return response, nil
}

func firstNonEmptyRestackString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cloneFileEdits(in []*corev1.FileEdit) []*corev1.FileEdit {
	out := make([]*corev1.FileEdit, 0, len(in))
	for _, edit := range in {
		if edit == nil {
			continue
		}
		out = append(out, proto.Clone(edit).(*corev1.FileEdit))
	}
	return out
}

func submitBlockReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, storage.ErrConflict) {
		return strings.TrimSpace(strings.TrimPrefix(err.Error(), storage.ErrConflict.Error()+":"))
	}
	return err.Error()
}
