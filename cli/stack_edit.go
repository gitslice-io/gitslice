package cli

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (r Runner) runStackMove(ctx context.Context, opts commandOptions, entry, onto string, order int64) error {
	return r.runStackMoveWithOptions(ctx, opts, entry, stackMoveOptions{
		Onto:    onto,
		OntoSet: strings.TrimSpace(onto) != "",
		Order:   order,
	})
}

func (r Runner) runStackMoveWithOptions(ctx context.Context, opts commandOptions, entry string, moveOpts stackMoveOptions) error {
	hasExplicitEntry := strings.TrimSpace(entry) != ""
	if err := moveOpts.validate(hasExplicitEntry); err != nil {
		return err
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
	if !hasExplicitEntry {
		entry = strings.TrimSpace(state.CurrentChangesetID)
		if entry == "" {
			return userError("stack_entry_not_found", "no active changeset in workspace", "Pass a changeset id or run gs switch <changeset> first.")
		}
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
	moved := stackEntryByChangesetSelector(stack, entry)
	if moved == nil {
		return userError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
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
			return userError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before moving entries.")
		}
		return userError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before moving entries.")
	}

	restackStartID := moved.ChangesetId
	targetStackID := state.ActiveStackID
	switch {
	case moveOpts.Down:
		if strings.TrimSpace(moved.ParentChangesetId) == "" {
			return userError("already_at_root", "changeset is already at the base of the dependency tree", "")
		}
		parentEntry := stackEntryByChangesetSelector(stack, moved.ParentChangesetId)
		if parentEntry == nil {
			return userError("stack_entry_not_found", "base changeset not found", "Run gs stack to inspect available changesets.")
		}
		if parentEntry.Changeset != nil && parentEntry.Changeset.Status != "" && parentEntry.Changeset.Status != "draft" {
			return userError("invalid_move", fmt.Sprintf("base changeset is %s and cannot be swapped", parentEntry.Changeset.Status), "Run gs sync to advance past closed changesets.")
		}
		restackStartID, err = swapAdjacentStackEntries(callCtx, stackClient, changesetClient, stack, parentEntry, moved)
		if err != nil {
			return err
		}
	case moveOpts.Up:
		children := openStackChildren(stack, moved.ChangesetId)
		if len(children) == 0 {
			return userError("already_at_top", "changeset has no dependent changesets above it", "")
		}
		if len(children) > 1 {
			return userError("ambiguous_move", "changeset has multiple dependent changesets", "Run gs move <dependent> --down or gs move --onto to choose a branch.")
		}
		restackStartID, err = swapAdjacentStackEntries(callCtx, stackClient, changesetClient, stack, moved, children[0])
		if err != nil {
			return err
		}
	case strings.TrimSpace(moveOpts.Before) != "":
		target := stackEntryByChangesetSelector(stack, moveOpts.Before)
		if target == nil {
			return userError("stack_entry_not_found", "target changeset for --before not found", "Run gs stack to inspect available changesets.")
		}
		if target.Changeset != nil && target.Changeset.Status != "" && target.Changeset.Status != "draft" {
			return userError("invalid_move", fmt.Sprintf("target changeset is %s", target.Changeset.Status), "Choose an open draft changeset.")
		}
		restackStartID, err = moveStackEntryBefore(callCtx, stackClient, changesetClient, stack, moved, target)
		if err != nil {
			return err
		}
	default:
		parentID := ""
		parentPatchsetID := ""
		if strings.TrimSpace(moveOpts.Onto) != "" && strings.TrimSpace(moveOpts.Onto) != "root" {
			parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: moveOpts.Onto})
			if err != nil {
				return err
			}
			if parent.AuthoringSlice != nil && (parent.AuthoringSlice.Account != ws.Account || parent.AuthoringSlice.Slice != ws.Slice) {
				return userError(
					"slice_mismatch",
					fmt.Sprintf("target changeset %s belongs to %s:%s, not %s:%s", firstNonEmpty(displayChangesetID(parent), parent.Id), parent.AuthoringSlice.Account, parent.AuthoringSlice.Slice, ws.Account, ws.Slice),
					"Cannot move a changeset onto a changeset in a different slice.",
				)
			}
			if parent.Status == "abandoned" || parent.Status == "submitted" {
				return userError("invalid_move", fmt.Sprintf("target changeset is %s", parent.Status), "Choose an open draft changeset.")
			}
			if strings.TrimSpace(parent.StackId) == "" && stackEntryByChangesetSelector(stack, parent.Id) == nil {
				return userError("invalid_move", "target changeset is not in a dependency tree", "Choose a changeset in an open dependency tree, or run gs move --onto root.")
			}
			parentID = parent.Id
			parentPatchsetID = parent.CurrentPatchsetId
		}
		reparented, err := stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          moved.ChangesetId,
			NewParentChangesetId: parentID,
			NewParentPatchsetId:  parentPatchsetID,
			SiblingOrder:         moveOpts.Order,
		})
		if err != nil {
			return err
		}
		if reparented != nil && strings.TrimSpace(reparented.Id) != "" {
			targetStackID = reparented.Id
		}
	}

	restacked, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
		StackId:          targetStackID,
		StartChangesetId: restackStartID,
	})
	if err != nil {
		return err
	}
	state.ActiveStackID = targetStackID
	updated, restackedIDs, firstConflict, err := r.finishStackTopologyEdit(ctx, conn, cfg, ws, &state, stackClient, moved.ChangesetId, restacked)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		out := stackOutputFromProto(updated)
		out.RestackedChangesets = restackedIDs
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printStack(r.Stdout, updated)
	if len(restackedIDs) > 0 {
		fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(restackedIDs, ", "))
	}
	if firstConflict != nil {
		fmt.Fprintf(r.Stdout, "conflicts: %s\n", firstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
		fmt.Fprintln(r.Stdout, "Resolve conflicts, then run gs restack --continue.")
	}
	return nil
}

func (r Runner) runStackDetach(ctx context.Context, opts commandOptions, entry, title string) error {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return userError("invalid_args", "detach requires a changeset", "Run gs detach <changeset>.")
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
	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	detachedEntry := stackEntryByChangesetSelector(stack, entry)
	if detachedEntry == nil {
		return userError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	if detachedEntry.ParentChangesetId == "" {
		return userError("cannot_detach_root", "cannot detach the root changeset", "Choose a dependent changeset, or keep using the existing dependency tree.")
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
			return userError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before detaching entries.")
		}
		return userError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before detaching entries.")
	}
	res, err := stackClient.DetachStackEntry(callCtx, &corev1.DetachStackEntryRequest{
		StackId:     state.ActiveStackID,
		ChangesetId: detachedEntry.ChangesetId,
		Title:       strings.TrimSpace(title),
	})
	if err != nil {
		return err
	}
	if res.DetachedStack == nil || res.DetachedStack.Id == "" {
		return userError("detach_failed", "detach did not return a detached dependency tree", "Retry the operation or inspect dependencies with gs deps.")
	}
	restacked, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
		StackId:            res.DetachedStack.Id,
		StartChangesetId:   detachedEntry.ChangesetId,
		TargetBaseCommitId: res.DetachedStack.BaseCommitId,
	})
	if err != nil {
		return err
	}
	restackedIDs := make([]string, 0, len(restacked.Entries))
	for _, cs := range restacked.Entries {
		if cs != nil {
			restackedIDs = append(restackedIDs, cs.Id)
		}
	}
	firstConflict, firstConflictPatchset := firstRestackConflict(restacked.Entries)
	detachedStack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: res.DetachedStack.Id})
	if err != nil {
		return err
	}
	state.ActiveStackID = detachedStack.Id
	targetChangesetID := detachedEntry.ChangesetId
	state.CurrentChangesetID = detachedEntry.ChangesetId
	if finalEntry := stackEntryByChangesetSelector(detachedStack, detachedEntry.ChangesetId); finalEntry != nil && finalEntry.Changeset != nil {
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
	targetSnapshot, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, detachedStack, targetChangesetID)
	if err != nil {
		return err
	}
	if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
		return err
	}
	if conflictState != nil {
		if err := r.materializeStackRestackConflicts(ctx, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return err
		}
	}
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if conflictState != nil {
		if err := r.writeWorkspaceConflictState(*conflictState); err != nil {
			return err
		}
	} else {
		if err := r.clearWorkspaceConflictState(); err != nil {
			return err
		}
	}
	if opts.JSONOutput() {
		out := stackOutputFromProto(detachedStack)
		out.RestackedChangesets = restackedIDs
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "detached dependencies: %s\n", detachedStack.Id)
	printStack(r.Stdout, detachedStack)
	if len(restackedIDs) > 0 {
		fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(restackedIDs, ", "))
	}
	if firstConflict != nil {
		fmt.Fprintf(r.Stdout, "conflicts: %s\n", firstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
	}
	return nil
}

func (r Runner) runStackInsert(ctx context.Context, opts commandOptions, parentSelector, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return userError("invalid_args", "insert requires --message", "Run gs insert --base <changeset> --message <title>.")
	}
	parentSelector = strings.TrimSpace(parentSelector)
	if parentSelector == "" {
		return userError("invalid_args", "insert requires --base", "Run gs insert --base <changeset> --message <title>.")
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
	parentEntry := stackEntryByChangesetSelector(stack, parentSelector)
	if parentEntry == nil {
		return userError("stack_entry_not_found", "base changeset not found", "Run gs deps to inspect available changesets.")
	}
	parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentEntry.ChangesetId})
	if err != nil {
		return err
	}
	if parent.CurrentPatchsetId == "" {
		return userError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the base changeset before inserting a dependent.")
	}
	base, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, stack, parent.Id)
	if err != nil {
		return err
	}
	edits, _, err := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, base, true)
	if err != nil {
		return err
	}
	inserted, err := stackClient.AddStackEntry(callCtx, &corev1.AddStackEntryRequest{
		StackId:           state.ActiveStackID,
		Title:             title,
		ParentChangesetId: parent.Id,
		ParentPatchsetId:  parent.CurrentPatchsetId,
	})
	if err != nil {
		return err
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:              inserted.Id,
		BaseCommitId:             state.BaseCommitID,
		BaseKind:                 "patchset",
		BasePatchsetId:           parent.CurrentPatchsetId,
		ExpectedParentPatchsetId: parent.CurrentPatchsetId,
		FileEdits:                edits,
	})
	if err != nil {
		return err
	}
	var firstConflict *corev1.Changeset
	var firstConflictPatchset *corev1.Patchset
	if activeEntry := stackEntryByChangesetSelector(stack, state.CurrentChangesetID); activeEntry != nil && activeEntry.ParentChangesetId == parent.Id {
		if _, err := stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              state.ActiveStackID,
			ChangesetId:          activeEntry.ChangesetId,
			NewParentChangesetId: inserted.Id,
			NewParentPatchsetId:  patchset.Id,
			SiblingOrder:         1,
		}); err != nil {
			return err
		}
		restacked, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
			StackId:          state.ActiveStackID,
			StartChangesetId: inserted.Id,
		})
		if err != nil {
			return err
		}
		firstConflict, firstConflictPatchset = firstRestackConflict(restacked.Entries)
	}
	var conflictState *WorkspaceConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		conflictState = &WorkspaceConflictState{
			OldBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
		}
		updatedStack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		targetSnapshot, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, updatedStack, firstConflict.Id)
		if err != nil {
			return err
		}
		if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
		if err := r.materializeStackRestackConflicts(ctx, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return err
		}
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
	} else {
		state.CurrentChangesetID = inserted.Id
		state.CurrentPatchsetID = patchset.Id
	}
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if conflictState != nil {
		if err := r.writeWorkspaceConflictState(*conflictState); err != nil {
			return err
		}
	} else {
		if err := r.clearWorkspaceConflictState(); err != nil {
			return err
		}
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:    inserted.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        state.ActiveStackID,
			WebURL:         webResourceURL("/cs/" + firstNonEmpty(displayChangesetID(inserted), inserted.Id)),
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "inserted %s patchset %d\n", firstNonEmpty(displayChangesetID(inserted), inserted.Id), patchset.Number)
	if firstConflict != nil {
		fmt.Fprintf(r.Stdout, "conflicts: %s\n", firstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
	}
	return nil
}
