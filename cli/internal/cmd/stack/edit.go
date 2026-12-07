package stack

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// RunMove implements `gs move <changeset> --onto <onto> [--order <order>]`.
func RunMove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry, onto string, order int64) error {
	return RunMoveWithOptions(app, deps, ctx, opts, entry, StackMoveOptions{
		Onto:    onto,
		OntoSet: strings.TrimSpace(onto) != "",
		Order:   order,
	})
}

// RunMoveWithOptions implements `gs move [changeset] [--onto|--before|--up|--down]`.
func RunMoveWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry string, moveOpts StackMoveOptions) error {
	hasExplicitEntry := strings.TrimSpace(entry) != ""
	if err := moveOpts.Validate(hasExplicitEntry); err != nil {
		return err
	}
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	if !hasExplicitEntry {
		entry = strings.TrimSpace(state.CurrentChangesetID)
		if entry == "" {
			return clibase.UserError("stack_entry_not_found", "no active changeset in workspace", "Pass a changeset id or run gs switch <changeset> first.")
		}
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	st, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	moved := StackEntryByChangesetSelector(st, entry)
	if moved == nil {
		return clibase.UserError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	host := deps.worktreeHost(app)
	currentSnapshot, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, st, state.CurrentChangesetID)
	if err != nil {
		return err
	}
	edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, currentSnapshot, false)
	if err != nil {
		return err
	}
	if changed := changedPathsFromEdits(edits); len(changed) > 0 {
		if state.CurrentChangesetID == "" {
			return clibase.UserError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before moving entries.")
		}
		return clibase.UserError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before moving entries.")
	}

	restackStartID := moved.ChangesetId
	targetStackID := state.ActiveStackID
	switch {
	case moveOpts.Down:
		if strings.TrimSpace(moved.ParentChangesetId) == "" {
			return clibase.UserError("already_at_root", "changeset is already at the base of the dependency tree", "")
		}
		parentEntry := StackEntryByChangesetSelector(st, moved.ParentChangesetId)
		if parentEntry == nil {
			return clibase.UserError("stack_entry_not_found", "base changeset not found", "Run gs stack to inspect available changesets.")
		}
		if parentEntry.Changeset != nil && parentEntry.Changeset.Status != "" && parentEntry.Changeset.Status != "draft" {
			return clibase.UserError("invalid_move", fmt.Sprintf("base changeset is %s and cannot be swapped", parentEntry.Changeset.Status), "Run gs sync to advance past closed changesets.")
		}
		restackStartID, err = SwapAdjacentStackEntries(callCtx, stackClient, changesetClient, st, parentEntry, moved)
		if err != nil {
			return err
		}
	case moveOpts.Up:
		children := OpenStackChildren(st, moved.ChangesetId)
		if len(children) == 0 {
			return clibase.UserError("already_at_top", "changeset has no dependent changesets above it", "")
		}
		if len(children) > 1 {
			return clibase.UserError("ambiguous_move", "changeset has multiple dependent changesets", "Run gs move <dependent> --down or gs move --onto to choose a branch.")
		}
		restackStartID, err = SwapAdjacentStackEntries(callCtx, stackClient, changesetClient, st, moved, children[0])
		if err != nil {
			return err
		}
	case strings.TrimSpace(moveOpts.Before) != "":
		target := StackEntryByChangesetSelector(st, moveOpts.Before)
		if target == nil {
			return clibase.UserError("stack_entry_not_found", "target changeset for --before not found", "Run gs stack to inspect available changesets.")
		}
		if target.Changeset != nil && target.Changeset.Status != "" && target.Changeset.Status != "draft" {
			return clibase.UserError("invalid_move", fmt.Sprintf("target changeset is %s", target.Changeset.Status), "Choose an open draft changeset.")
		}
		restackStartID, err = MoveStackEntryBefore(callCtx, stackClient, changesetClient, st, moved, target)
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
				return clibase.UserError(
					"slice_mismatch",
					fmt.Sprintf("target changeset %s belongs to %s:%s, not %s:%s", clibase.FirstNonEmpty(displayChangesetID(parent), parent.Id), parent.AuthoringSlice.Account, parent.AuthoringSlice.Slice, ws.Account, ws.Slice),
					"Cannot move a changeset onto a changeset in a different slice.",
				)
			}
			if parent.Status == "abandoned" || parent.Status == "submitted" {
				return clibase.UserError("invalid_move", fmt.Sprintf("target changeset is %s", parent.Status), "Choose an open draft changeset.")
			}
			if strings.TrimSpace(parent.StackId) == "" && StackEntryByChangesetSelector(st, parent.Id) == nil {
				return clibase.UserError("invalid_move", "target changeset is not in a dependency tree", "Choose a changeset in an open dependency tree, or run gs move --onto root.")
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
	updated, restackedIDs, firstConflict, err := FinishStackTopologyEdit(app, deps, ctx, conn, cfg, ws, &state, stackClient, moved.ChangesetId, restacked)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		out := StackOutputFromProto(updated)
		out.RestackedChangesets = restackedIDs
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	PrintStack(app.Stdout(), updated)
	if len(restackedIDs) > 0 {
		fmt.Fprintf(app.Stdout(), "updated: %s\n", strings.Join(restackedIDs, ", "))
	}
	if firstConflict != nil {
		fmt.Fprintf(app.Stdout(), "conflicts: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
		fmt.Fprintln(app.Stdout(), "Resolve conflicts, then run gs restack --continue.")
	}
	return nil
}

// RunDetach implements `gs detach <changeset>`.
func RunDetach(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry, title string) error {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return clibase.UserError("invalid_args", "detach requires a changeset", "Run gs detach <changeset>.")
	}
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	st, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	detachedEntry := StackEntryByChangesetSelector(st, entry)
	if detachedEntry == nil {
		return clibase.UserError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	if detachedEntry.ParentChangesetId == "" {
		return clibase.UserError("cannot_detach_root", "cannot detach the root changeset", "Choose a dependent changeset, or keep using the existing dependency tree.")
	}
	host := deps.worktreeHost(app)
	currentSnapshot, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, st, state.CurrentChangesetID)
	if err != nil {
		return err
	}
	edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, currentSnapshot, false)
	if err != nil {
		return err
	}
	if changed := changedPathsFromEdits(edits); len(changed) > 0 {
		if state.CurrentChangesetID == "" {
			return clibase.UserError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before detaching entries.")
		}
		return clibase.UserError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before detaching entries.")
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
		return clibase.UserError("detach_failed", "detach did not return a detached dependency tree", "Retry the operation or inspect dependencies with gs deps.")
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
	firstConflict, firstConflictPatchset := FirstRestackConflict(restacked.Entries)
	detachedStack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: res.DetachedStack.Id})
	if err != nil {
		return err
	}
	state.ActiveStackID = detachedStack.Id
	targetChangesetID := detachedEntry.ChangesetId
	state.CurrentChangesetID = detachedEntry.ChangesetId
	if finalEntry := StackEntryByChangesetSelector(detachedStack, detachedEntry.ChangesetId); finalEntry != nil && finalEntry.Changeset != nil {
		state.CurrentPatchsetID = finalEntry.Changeset.CurrentPatchsetId
	}
	var conflictState *workspace.ConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		targetChangesetID = firstConflict.Id
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
		conflictState = &workspace.ConflictState{
			OldBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
		}
	}
	targetSnapshot, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, detachedStack, targetChangesetID)
	if err != nil {
		return err
	}
	if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
		return err
	}
	if conflictState != nil {
		if err := worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return err
		}
	}
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if conflictState != nil {
		if err := deps.writeWorkspaceConflictState(app, *conflictState); err != nil {
			return err
		}
	} else {
		if err := deps.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	if opts.JSONOutput() {
		out := StackOutputFromProto(detachedStack)
		out.RestackedChangesets = restackedIDs
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "detached dependencies: %s\n", detachedStack.Id)
	PrintStack(app.Stdout(), detachedStack)
	if len(restackedIDs) > 0 {
		fmt.Fprintf(app.Stdout(), "updated: %s\n", strings.Join(restackedIDs, ", "))
	}
	if firstConflict != nil {
		fmt.Fprintf(app.Stdout(), "conflicts: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
	}
	return nil
}

// RunInsert implements `gs insert --base <changeset> --message <title>`.
func RunInsert(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, parentSelector, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return clibase.UserError("invalid_args", "insert requires --message", "Run gs insert --base <changeset> --message <title>.")
	}
	parentSelector = strings.TrimSpace(parentSelector)
	if parentSelector == "" {
		return clibase.UserError("invalid_args", "insert requires --base", "Run gs insert --base <changeset> --message <title>.")
	}
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	st, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	parentEntry := StackEntryByChangesetSelector(st, parentSelector)
	if parentEntry == nil {
		return clibase.UserError("stack_entry_not_found", "base changeset not found", "Run gs deps to inspect available changesets.")
	}
	parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentEntry.ChangesetId})
	if err != nil {
		return err
	}
	if parent.CurrentPatchsetId == "" {
		return clibase.UserError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs modify on the base changeset before inserting a dependent.")
	}
	host := deps.worktreeHost(app)
	base, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, st, parent.Id)
	if err != nil {
		return err
	}
	edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, base, true)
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
	if activeEntry := StackEntryByChangesetSelector(st, state.CurrentChangesetID); activeEntry != nil && activeEntry.ParentChangesetId == parent.Id {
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
		firstConflict, firstConflictPatchset = FirstRestackConflict(restacked.Entries)
	}
	var conflictState *workspace.ConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		conflictState = &workspace.ConflictState{
			OldBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
		}
		updatedStack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		targetSnapshot, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, updatedStack, firstConflict.Id)
		if err != nil {
			return err
		}
		if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
		if err := worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return err
		}
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
	} else {
		state.CurrentChangesetID = inserted.Id
		state.CurrentPatchsetID = patchset.Id
	}
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if conflictState != nil {
		if err := deps.writeWorkspaceConflictState(app, *conflictState); err != nil {
			return err
		}
	} else {
		if err := deps.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, SwitchOutput{
			ChangesetID:    inserted.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        state.ActiveStackID,
			WebURL:         clibase.WebResourceURL("/cs/" + clibase.FirstNonEmpty(displayChangesetID(inserted), inserted.Id)),
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "inserted %s patchset %d\n", clibase.FirstNonEmpty(displayChangesetID(inserted), inserted.Id), patchset.Number)
	if firstConflict != nil {
		fmt.Fprintf(app.Stdout(), "conflicts: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
	}
	return nil
}
