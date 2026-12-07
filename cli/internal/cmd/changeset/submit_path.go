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

// SubmitActivePath submits the active changeset and the changesets it is
// based on, base first, and says what became of each. When an ancestor along
// the path lands (or already landed), open descendants along the path are
// automatically promoted and restacked onto the landed commit so multi-entry
// stacks submit end-to-end without stopping mid-stack on stale bases.
func SubmitActivePath(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, state workspace.State, watch bool, watchTimeout time.Duration) (*corev1.SubmitStackResponse, error) {
	callCtx := deps.authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return nil, err
	}
	entry := StackEntryByChangesetSelector(stack, state.CurrentChangesetID)
	if entry == nil {
		return nil, clibase.UserError("stack_entry_not_found", "active changeset not found", "Run gs deps to inspect available changesets.")
	}
	entriesByID := map[string]*corev1.ChangesetStackEntry{}
	for _, item := range stack.Entries {
		if item != nil {
			entriesByID[item.ChangesetId] = item
		}
	}
	pathEntries := []*corev1.ChangesetStackEntry{}
	for entry != nil {
		pathEntries = append(pathEntries, entry)
		if entry.ParentChangesetId == "" {
			break
		}
		entry = entriesByID[entry.ParentChangesetId]
	}
	for i, j := 0, len(pathEntries)-1; i < j; i, j = i+1, j-1 {
		pathEntries[i], pathEntries[j] = pathEntries[j], pathEntries[i]
	}
	if conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app); err != nil {
		if !clibase.IsUserErrorCode(err, "not_in_workspace") {
			return nil, err
		}
	} else if hasConflicts {
		for _, item := range pathEntries {
			if conflictState.ChangesetID == "" || conflictState.ChangesetID == item.ChangesetId {
				expectedPS := ""
				if item.Changeset != nil {
					expectedPS = item.Changeset.CurrentPatchsetId
				}
				if item.ChangesetId == state.CurrentChangesetID && state.CurrentPatchsetID != "" {
					expectedPS = state.CurrentPatchsetID
				}
				if conflictState.PatchsetID == "" || expectedPS == "" || conflictState.PatchsetID == expectedPS {
					return nil, clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflicts and run gs modify before submitting.")
				}
			}
		}
	}

	refreshStack := func() {
		refreshed, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if getErr != nil {
			return
		}
		stack = refreshed
		entriesByID = make(map[string]*corev1.ChangesetStackEntry, len(refreshed.Entries))
		for _, item := range refreshed.Entries {
			if item != nil {
				entriesByID[item.ChangesetId] = item
			}
		}
	}

	res := &corev1.SubmitStackResponse{StackId: state.ActiveStackID, Status: "submitted"}
	blocked := false
	ancestorAdvanced := false
	latestLandedCommitID := ""

	for idx, initialItem := range pathEntries {
		if idx > 0 && ancestorAdvanced {
			refreshStack()
		}
		item := entriesByID[initialItem.ChangesetId]
		if item == nil {
			item = initialItem
		}
		cs := item.Changeset
		if cs == nil || (idx > 0 && ancestorAdvanced) {
			fetched, getErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: item.ChangesetId})
			if getErr != nil {
				if cs == nil {
					return nil, getErr
				}
			} else {
				cs = fetched
			}
		}
		if cs.Status == "submitted" {
			ancestorAdvanced = true
			if cs.CommitId != "" {
				latestLandedCommitID = cs.CommitId
			}
			res.Results = append(res.Results, &corev1.SubmitStackEntryResult{ChangesetId: cs.Id, Status: "submitted", CommitId: cs.CommitId})
			continue
		}

		parentSubmitted := false
		if item.ParentChangesetId != "" {
			if parentEntry := entriesByID[item.ParentChangesetId]; parentEntry != nil && parentEntry.Changeset != nil && parentEntry.Changeset.Status == "submitted" {
				parentSubmitted = true
			}
		}
		promotedFromSubmittedParent := item.State == "needs_restack" && item.ParentChangesetId == "" && CurrentPatchset(cs).GetBaseKind() == "patchset"
		if !blocked && cs.Status == "draft" && (ancestorAdvanced || parentSubmitted || promotedFromSubmittedParent) {
			if err := PromoteOpenChildrenOfSubmittedParents(callCtx, stackClient, stack); err != nil {
				return nil, err
			}
			targetBase := clibase.FirstNonEmpty(latestLandedCommitID, stack.GetBaseCommitId())
			restacked, restackErr := stackClient.Restack(callCtx, &corev1.RestackRequest{
				StackId:            state.ActiveStackID,
				StartChangesetId:   item.ChangesetId,
				TargetBaseCommitId: targetBase,
			})
			if restackErr != nil && grpcstatus.Code(restackErr) != codes.Unimplemented {
				return nil, restackErr
			}
			if restackErr == nil {
				if firstConflict, conflictPS := FirstRestackConflict(restacked.GetEntries()); firstConflict != nil {
					blocked = true
					conflictPaths := make([]string, 0, len(conflictPS.GetConflicts()))
					for _, c := range conflictPS.GetConflicts() {
						if c.GetPath() != "" {
							conflictPaths = append(conflictPaths, c.GetPath())
						}
					}
					reason := "merge conflict while restacking onto landed base"
					if len(conflictPaths) > 0 {
						reason = fmt.Sprintf("merge conflict while restacking onto landed base (%s)", strings.Join(conflictPaths, ", "))
					}
					res.Results = append(res.Results, &corev1.SubmitStackEntryResult{
						ChangesetId:   cs.Id,
						Status:        "blocked",
						BlockedReason: reason,
					})
					continue
				}
				refreshStack()
				if updatedItem := entriesByID[item.ChangesetId]; updatedItem != nil {
					item = updatedItem
				}
				if refreshedCS, getErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: item.ChangesetId}); getErr == nil {
					cs = refreshedCS
				}
				if cs.Id == state.CurrentChangesetID && cs.CurrentPatchsetId != "" && state.CurrentPatchsetID != cs.CurrentPatchsetId {
					state.CurrentPatchsetID = cs.CurrentPatchsetId
					_ = deps.writeWorkspaceState(app, state)
				}
			}
		}

		if item.State == "needs_restack" {
			blocked = true
			res.Results = append(res.Results, &corev1.SubmitStackEntryResult{
				ChangesetId:   item.ChangesetId,
				Status:        "blocked",
				BlockedReason: "NeedsBaseUpdate",
			})
			continue
		}

		priorPatchsetID := cs.CurrentPatchsetId
		submitted, err := changesetClient.SubmitChangeset(callCtx, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
			OverrideChecks:            deps.OverrideChecks,
			OverrideReason:            deps.OverrideReason,
		})
		if err != nil {
			blocked = true
			res.Results = append(res.Results, &corev1.SubmitStackEntryResult{ChangesetId: cs.Id, Status: "blocked", BlockedReason: CLISubmitBlockReason(err)})
			continue
		}
		result := &corev1.SubmitStackEntryResult{
			ChangesetId:      cs.Id,
			Status:           submitted.Status,
			CommitId:         submitted.CommitId,
			PendingPublishId: submitted.PendingPublishId,
		}
		if watch && (submitted.Status == "pending_publish" || submitted.Status == "submitted") {
			// Once it has landed, say so rather than what the submit first said.
			if commitID, refCommitID, waitErr := WaitForChangesetPublished(app, deps, ctx, conn, cfg, cs.Id, cs.Id, watchTimeout, false); waitErr == nil && commitID != "" {
				result.Status = "submitted"
				result.CommitId = commitID
				result.PendingPublishId = ""
				ancestorAdvanced = true
				latestLandedCommitID = clibase.FirstNonEmpty(refCommitID, commitID)
			}
		} else if submitted.Status == "submitted" {
			ancestorAdvanced = true
			latestLandedCommitID = clibase.FirstNonEmpty(submitted.NewRefCommitId, submitted.CommitId, latestLandedCommitID)
		}
		if !ancestorAdvanced {
			if landedCS, getErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id}); getErr == nil && LandedByServerMerge(landedCS, priorPatchsetID) {
				ancestorAdvanced = true
			}
		}
		res.Results = append(res.Results, result)
	}
	if blocked {
		res.Status = "partial"
	}
	return res, nil
}

// StackEntryByChangesetSelector finds the entry in stack matching selector (full id, short handle, or prefix).
func StackEntryByChangesetSelector(stack *corev1.ChangesetStack, selector string) *corev1.ChangesetStackEntry {
	selector = strings.TrimSpace(selector)
	if selector == "" || stack == nil {
		return nil
	}
	for _, entry := range stack.Entries {
		if entry == nil {
			continue
		}
		if SameChangesetSelector(selector, entry.ChangesetId) {
			return entry
		}
		if entry.Changeset != nil && SameChangesetSelector(selector, DisplayChangesetID(entry.Changeset)) {
			return entry
		}
	}
	return nil
}

// SameChangesetSelector reports whether two changeset selectors refer to the
// same changeset (exact match or matching prefix body).
func SameChangesetSelector(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	aBody, aOK := changesetSelectorBody(a)
	bBody, bOK := changesetSelectorBody(b)
	if !aOK || !bOK {
		return false
	}
	return strings.HasPrefix(aBody, bBody) || strings.HasPrefix(bBody, aBody)
}

func changesetSelectorBody(selector string) (string, bool) {
	prefix, ok := model.ChangesetIDLookupPrefix(selector)
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(prefix, "cs_"), true
}

// FirstRestackConflict returns the first changeset in entries whose current patchset carries conflicts.
func FirstRestackConflict(entries []*corev1.Changeset) (*corev1.Changeset, *corev1.Patchset) {
	for _, cs := range entries {
		if cs == nil {
			continue
		}
		if patchset := CurrentPatchset(cs); patchset != nil && len(patchset.Conflicts) > 0 {
			return cs, patchset
		}
	}
	return nil, nil
}

// PromoteOpenChildrenOfSubmittedParents ensures open children whose parent in
// stack has already landed are promoted to root before Restack runs, even when
// talking to a server where the parent landed prior to auto-advance.
func PromoteOpenChildrenOfSubmittedParents(callCtx context.Context, stackClient corev1.ChangesetStackServiceClient, stack *corev1.ChangesetStack) error {
	if stack == nil {
		return nil
	}
	submitted := map[string]bool{}
	for _, entry := range stack.Entries {
		if entry != nil && entry.Changeset != nil && entry.Changeset.Status == "submitted" {
			submitted[entry.ChangesetId] = true
		}
	}
	if len(submitted) == 0 {
		return nil
	}
	for _, entry := range stack.Entries {
		if entry == nil || entry.ParentChangesetId == "" || !submitted[entry.ParentChangesetId] {
			continue
		}
		if entry.Changeset != nil && (entry.Changeset.Status == "submitted" || entry.Changeset.Status == "abandoned") {
			continue
		}
		if _, err := stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              stack.Id,
			ChangesetId:          entry.ChangesetId,
			NewParentChangesetId: "",
		}); err != nil && grpcstatus.Code(err) != codes.Unimplemented {
			return err
		}
	}
	return nil
}
