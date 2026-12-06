package cli

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stackMoveOptions struct {
	Onto    string
	OntoSet bool
	Before  string
	Up      bool
	Down    bool
	Order   int64
}

func (m stackMoveOptions) validate(hasExplicitEntry bool) error {
	modes := 0
	if m.OntoSet {
		modes++
	}
	if strings.TrimSpace(m.Before) != "" {
		modes++
	}
	if m.Up {
		modes++
	}
	if m.Down {
		modes++
	}
	if modes > 1 {
		return userError("invalid_args", "pass only one of --onto, --before, --up, or --down", "")
	}
	if modes == 0 && !hasExplicitEntry {
		return userError("invalid_args", "specify a changeset or one of --up, --down, --before, or --onto", "Usage: gs move [changeset] [--onto <base|root> | --before <changeset> | --up | --down]")
	}
	return nil
}

func openStackChildren(stack *corev1.ChangesetStack, parentID string) []*corev1.ChangesetStackEntry {
	raw := stackChildren(stack, parentID)
	out := make([]*corev1.ChangesetStackEntry, 0, len(raw))
	for _, child := range raw {
		if child == nil {
			continue
		}
		if child.Changeset != nil && (child.Changeset.Status == "submitted" || child.Changeset.Status == "abandoned") {
			continue
		}
		out = append(out, child)
	}
	return out
}

func resolveParentPatchsetID(callCtx context.Context, changesetClient corev1.ChangesetServiceClient, stack *corev1.ChangesetStack, parentID string) (string, error) {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return "", nil
	}
	if entry := stackEntryByChangesetSelector(stack, parentID); entry != nil && entry.Changeset != nil && entry.Changeset.CurrentPatchsetId != "" {
		return entry.Changeset.CurrentPatchsetId, nil
	}
	parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID})
	if err != nil {
		return "", err
	}
	return parent.CurrentPatchsetId, nil
}

// swapAdjacentStackEntries swaps lower and upper (where upper is currently a
// direct child of lower) using cycle-free ReparentStackEntry updates and
// returns the StartChangesetId for a single Restack call.
func swapAdjacentStackEntries(
	callCtx context.Context,
	stackClient corev1.ChangesetStackServiceClient,
	changesetClient corev1.ChangesetServiceClient,
	stack *corev1.ChangesetStack,
	lower, upper *corev1.ChangesetStackEntry,
) (string, error) {
	anchorParentID := strings.TrimSpace(lower.ParentChangesetId)
	anchorPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, anchorParentID)
	if err != nil {
		return "", err
	}
	upperChildren := openStackChildren(stack, upper.ChangesetId)

	// 1. Move upper onto lower's current parent.
	stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              stack.Id,
		ChangesetId:          upper.ChangesetId,
		NewParentChangesetId: anchorParentID,
		NewParentPatchsetId:  anchorPatchsetID,
		SiblingOrder:         lower.SiblingOrder,
	})
	if err != nil {
		return "", err
	}
	upperPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, upper.ChangesetId)
	if err != nil {
		return "", err
	}

	// 2. Move lower onto upper.
	stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              stack.Id,
		ChangesetId:          lower.ChangesetId,
		NewParentChangesetId: upper.ChangesetId,
		NewParentPatchsetId:  upperPatchsetID,
		SiblingOrder:         1,
	})
	if err != nil {
		return "", err
	}
	lowerPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, lower.ChangesetId)
	if err != nil {
		return "", err
	}

	// 3. Re-attach upper's former children onto lower.
	for i, child := range upperChildren {
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              stack.Id,
			ChangesetId:          child.ChangesetId,
			NewParentChangesetId: lower.ChangesetId,
			NewParentPatchsetId:  lowerPatchsetID,
			SiblingOrder:         int64(i + 1),
		})
		if err != nil {
			return "", err
		}
	}
	return upper.ChangesetId, nil
}

// moveStackEntryBefore splices moved immediately before target (so moved takes
// target's parent and target becomes a child of moved), bridging moved's former
// children onto moved's former parent first so no cycle can occur even when
// moving an ancestor below a descendant or vice versa.
func moveStackEntryBefore(
	callCtx context.Context,
	stackClient corev1.ChangesetStackServiceClient,
	changesetClient corev1.ChangesetServiceClient,
	stack *corev1.ChangesetStack,
	moved, target *corev1.ChangesetStackEntry,
) (string, error) {
	if moved.ChangesetId == target.ChangesetId {
		return "", userError("invalid_args", "cannot move a changeset before itself", "")
	}
	if target.ParentChangesetId == moved.ChangesetId {
		return moved.ChangesetId, nil
	}

	touched := map[string]bool{
		moved.ChangesetId:  true,
		target.ChangesetId: true,
	}

	// 1. Bridge moved's direct open children onto moved's former parent so
	// detaching moved never orphans or drags target along if target was below moved.
	movedFormerParent := strings.TrimSpace(moved.ParentChangesetId)
	movedFormerPatchset, err := resolveParentPatchsetID(callCtx, changesetClient, stack, movedFormerParent)
	if err != nil {
		return "", err
	}
	movedChildren := openStackChildren(stack, moved.ChangesetId)
	for i, child := range movedChildren {
		touched[child.ChangesetId] = true
		order := int64(0)
		if i == 0 {
			order = moved.SiblingOrder
		}
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              stack.Id,
			ChangesetId:          child.ChangesetId,
			NewParentChangesetId: movedFormerParent,
			NewParentPatchsetId:  movedFormerPatchset,
			SiblingOrder:         order,
		})
		if err != nil {
			return "", err
		}
	}

	// Refresh target entry after bridging moved's children (target itself may have
	// been one of moved's descendants whose parent changed).
	refreshedTarget := stackEntryByChangesetSelector(stack, target.ChangesetId)
	if refreshedTarget == nil {
		return "", userError("stack_entry_not_found", "target changeset not found", "Run gs stack to inspect available changesets.")
	}
	targetParentID := strings.TrimSpace(refreshedTarget.ParentChangesetId)
	targetParentPatchset, err := resolveParentPatchsetID(callCtx, changesetClient, stack, targetParentID)
	if err != nil {
		return "", err
	}

	// 2. Move moved onto target's current parent.
	stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              stack.Id,
		ChangesetId:          moved.ChangesetId,
		NewParentChangesetId: targetParentID,
		NewParentPatchsetId:  targetParentPatchset,
		SiblingOrder:         refreshedTarget.SiblingOrder,
	})
	if err != nil {
		return "", err
	}
	movedPatchset, err := resolveParentPatchsetID(callCtx, changesetClient, stack, moved.ChangesetId)
	if err != nil {
		return "", err
	}

	// 3. Move target onto moved.
	stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              stack.Id,
		ChangesetId:          target.ChangesetId,
		NewParentChangesetId: moved.ChangesetId,
		NewParentPatchsetId:  movedPatchset,
		SiblingOrder:         1,
	})
	if err != nil {
		return "", err
	}

	// Pick the shallowest touched entry in the new topology as StartChangesetId.
	startID := moved.ChangesetId
	bestDepth := int64(1 << 60)
	for _, item := range stack.Entries {
		if item != nil && touched[item.ChangesetId] && item.Depth < bestDepth {
			bestDepth = item.Depth
			startID = item.ChangesetId
		}
	}
	return startID, nil
}

func (r Runner) runStackReorder(ctx context.Context, opts commandOptions, selectors []string) error {
	if len(selectors) < 2 {
		return userError("invalid_args", "reorder requires at least two changesets", "Usage: gs reorder <changeset> <changeset> [changeset...]")
	}
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" {
		return userError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}

	currentSnapshot, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, stack, state.CurrentChangesetID)
	if err != nil {
		return err
	}
	edits, _, err := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, currentSnapshot, false)
	if err != nil {
		return err
	}
	if changed := changedPathsFromEdits(edits); len(changed) > 0 {
		if state.CurrentChangesetID == "" {
			return userError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before reordering.")
		}
		return userError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before reordering.")
	}

	desired := make([]*corev1.ChangesetStackEntry, 0, len(selectors))
	inSet := map[string]bool{}
	for _, sel := range selectors {
		entry := stackEntryByChangesetSelector(stack, sel)
		if entry == nil {
			return userError("stack_entry_not_found", fmt.Sprintf("changeset %q not found in active dependency tree", sel), "Run gs stack to inspect available changesets.")
		}
		if entry.Changeset != nil && entry.Changeset.Status != "" && entry.Changeset.Status != "draft" {
			return userError("invalid_reorder", fmt.Sprintf("changeset %q is %s and cannot be reordered", sel, entry.Changeset.Status), "Only open draft changesets can be reordered.")
		}
		if inSet[entry.ChangesetId] {
			return userError("invalid_args", fmt.Sprintf("duplicate changeset %q in reorder list", sel), "")
		}
		inSet[entry.ChangesetId] = true
		desired = append(desired, entry)
	}

	// Determine the shared external anchor parent above the reordered set.
	anchorSet := map[string]bool{}
	anchorParentID := ""
	anchorOrder := int64(1)
	for _, entry := range desired {
		p := strings.TrimSpace(entry.ParentChangesetId)
		if !inSet[p] {
			anchorSet[p] = true
			anchorParentID = p
			anchorOrder = entry.SiblingOrder
		}
	}
	if len(anchorSet) != 1 {
		return userError("invalid_reorder", "changesets to reorder must form a connected subchain with a single base", "List all changesets along the subchain from bottom to top.")
	}
	anchorPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, anchorParentID)
	if err != nil {
		return err
	}

	// Collect any open entries outside the set whose current parent is inside the set
	// so they attach cleanly onto the new top entry of the reordered chain.
	var externalChildren []*corev1.ChangesetStackEntry
	for _, item := range stack.Entries {
		if item == nil || inSet[item.ChangesetId] {
			continue
		}
		if item.Changeset != nil && (item.Changeset.Status == "submitted" || item.Changeset.Status == "abandoned") {
			continue
		}
		if inSet[strings.TrimSpace(item.ParentChangesetId)] {
			externalChildren = append(externalChildren, item)
		}
	}

	// Pass 1: Detach any external children temporarily onto anchorParentID and
	// flatten all entries in desired onto anchorParentID so no cycles can occur.
	for _, ext := range externalChildren {
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          ext.ChangesetId,
			NewParentChangesetId: anchorParentID,
			NewParentPatchsetId:  anchorPatchsetID,
		})
		if err != nil {
			return err
		}
	}
	for i, entry := range desired {
		order := int64(0)
		if i == 0 {
			order = anchorOrder
		}
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          entry.ChangesetId,
			NewParentChangesetId: anchorParentID,
			NewParentPatchsetId:  anchorPatchsetID,
			SiblingOrder:         order,
		})
		if err != nil {
			return err
		}
	}

	// Pass 2: Chain desired[0] -> desired[1] -> ... -> desired[n-1].
	for i := 1; i < len(desired); i++ {
		prevID := desired[i-1].ChangesetId
		prevPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, prevID)
		if err != nil {
			return err
		}
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          desired[i].ChangesetId,
			NewParentChangesetId: prevID,
			NewParentPatchsetId:  prevPatchsetID,
			SiblingOrder:         1,
		})
		if err != nil {
			return err
		}
	}

	// Pass 3: Re-attach external children onto the new top of the chain.
	topID := desired[len(desired)-1].ChangesetId
	topPatchsetID, err := resolveParentPatchsetID(callCtx, changesetClient, stack, topID)
	if err != nil {
		return err
	}
	for i, ext := range externalChildren {
		stack, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          ext.ChangesetId,
			NewParentChangesetId: topID,
			NewParentPatchsetId:  topPatchsetID,
			SiblingOrder:         int64(i + 1),
		})
		if err != nil {
			return err
		}
	}

	// Pass 4: Single Restack from the new bottom entry upward.
	restacked, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
		StackId:          state.ActiveStackID,
		StartChangesetId: desired[0].ChangesetId,
	})
	if err != nil {
		return err
	}

	focusID := state.CurrentChangesetID
	if focusID == "" {
		focusID = topID
	}
	updated, restackedIDs, firstConflict, err := r.finishStackTopologyEdit(ctx, conn, cfg, ws, &state, stackClient, focusID, restacked)
	if err != nil {
		return err
	}
	out := stackOutputFromProto(updated)
	if state.CurrentChangesetID != "" {
		out.ActiveChangesetID = state.CurrentChangesetID
	}
	out.RestackedChangesets = restackedIDs
	return writeSchemaOutput[stackOutput](r, opts, out, func() error {
		printStackWithActive(r.Stdout, updated, state.CurrentChangesetID)
		if len(restackedIDs) > 0 {
			fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(restackedIDs, ", "))
		}
		if firstConflict != nil {
			fmt.Fprintf(r.Stdout, "conflicts: %s\n", firstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
			fmt.Fprintln(r.Stdout, "Resolve conflicts, then run gs restack --continue.")
		}
		return nil
	})
}

func (r Runner) finishStackTopologyEdit(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	state *WorkspaceState,
	stackClient corev1.ChangesetStackServiceClient,
	focusChangesetID string,
	restacked *corev1.RestackResponse,
) (*corev1.ChangesetStack, []string, *corev1.Changeset, error) {
	callCtx := authContext(ctx, cfg)
	restackedIDs := make([]string, 0, len(restacked.GetEntries()))
	for _, cs := range restacked.GetEntries() {
		if cs == nil {
			continue
		}
		restackedIDs = append(restackedIDs, cs.Id)
		if cs.Id == focusChangesetID {
			state.CurrentPatchsetID = cs.CurrentPatchsetId
		}
	}
	firstConflict, firstConflictPatchset := firstRestackConflict(restacked.GetEntries())
	updated, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return nil, nil, nil, err
	}
	targetChangesetID := focusChangesetID
	state.CurrentChangesetID = focusChangesetID
	if finalEntry := stackEntryByChangesetSelector(updated, focusChangesetID); finalEntry != nil && finalEntry.Changeset != nil {
		state.CurrentPatchsetID = finalEntry.Changeset.CurrentPatchsetId
	}
	var conflictState *WorkspaceConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		targetChangesetID = firstConflict.Id
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
		conflictState = &WorkspaceConflictState{
			OldBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
		}
	}
	var (
		targetSnapshot BaseSnapshot
		newBase        *BaseSnapshot
	)
	if updated.BaseCommitId != "" && state.BaseCommitID != "" && updated.BaseCommitId != state.BaseCommitID {
		if lazy, lazyErr := r.currentLazyWorkspace(); lazyErr != nil {
			return nil, nil, nil, lazyErr
		} else if lazy != nil {
			cache, err := r.objectCache()
			if err != nil {
				return nil, nil, nil, err
			}
			checkout, err := receiveCheckoutListingAt(callCtx, conn, &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, updated.BaseCommitId, cache)
			if err != nil {
				return nil, nil, nil, err
			}
			newManifest, err := lazyfs.NewManifest(updated.BaseCommitId, manifestEntries(checkout.entries))
			if err != nil {
				return nil, nil, nil, err
			}
			snap := manifestSnapshot(newManifest)
			newBase = &snap
			targetSnapshot, err = r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, snap, updated, targetChangesetID)
			if err != nil {
				return nil, nil, nil, err
			}
			if err := r.switchLazyWorkspace(ctx, conn, cfg, ws, lazy, newManifest, targetSnapshot); err != nil {
				return nil, nil, nil, err
			}
		} else {
			remoteFiles, err := r.remoteWorkspaceFiles(callCtx, corev1.NewRepositoryServiceClient(conn), ws, updated.BaseCommitId)
			if err != nil {
				return nil, nil, nil, err
			}
			snap := BaseSnapshot{CommitID: updated.BaseCommitId, Files: remoteBaseSnapshotFiles(remoteFiles)}
			newBase = &snap
			targetSnapshot, err = r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, snap, updated, targetChangesetID)
			if err != nil {
				return nil, nil, nil, err
			}
			if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
				return nil, nil, nil, err
			}
		}
		state.BaseCommitID = updated.BaseCommitId
		ws.BaseCommitID = updated.BaseCommitId
	} else {
		targetSnapshot, err = r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, updated, targetChangesetID)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return nil, nil, nil, err
		}
	}
	if conflictState != nil {
		if err := r.materializeStackRestackConflicts(ctx, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return nil, nil, nil, err
		}
	}
	if newBase != nil {
		conflictUpdate := conflictState
		if conflictUpdate == nil {
			conflictUpdate = &WorkspaceConflictState{}
		}
		metaStore := &WorkspaceMetadataStore{r: r}
		if err := metaStore.CommitBase(ws, *state, *newBase, conflictUpdate); err != nil {
			return nil, nil, nil, err
		}
	} else {
		if err := r.writeWorkspaceState(*state); err != nil {
			return nil, nil, nil, err
		}
		if conflictState != nil {
			if err := r.writeWorkspaceConflictState(*conflictState); err != nil {
				return nil, nil, nil, err
			}
		} else {
			if err := r.clearWorkspaceConflictState(); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	return updated, restackedIDs, firstConflict, nil
}
