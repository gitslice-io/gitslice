package stack

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// StackMoveOptions configures `gs move`.
type StackMoveOptions struct {
	Onto    string
	OntoSet bool
	Before  string
	Up      bool
	Down    bool
	Order   int64
}

// Validate checks mutual exclusion and required-argument constraints for `gs move`.
func (m StackMoveOptions) Validate(hasExplicitEntry bool) error {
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
		return clibase.UserError("invalid_args", "pass only one of --onto, --before, --up, or --down", "")
	}
	if modes == 0 && !hasExplicitEntry {
		return clibase.UserError("invalid_args", "specify a changeset or one of --up, --down, --before, or --onto", "Usage: gs move [changeset] [--onto <base|root> | --before <changeset> | --up | --down]")
	}
	return nil
}

// OpenStackChildren returns direct non-submitted, non-abandoned children of parentID.
func OpenStackChildren(st *corev1.ChangesetStack, parentID string) []*corev1.ChangesetStackEntry {
	raw := StackChildren(st, parentID)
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

// ResolveParentPatchsetID resolves the current patchset ID for parentID from st
// or via changesetClient if not embedded in st.
func ResolveParentPatchsetID(callCtx context.Context, changesetClient corev1.ChangesetServiceClient, st *corev1.ChangesetStack, parentID string) (string, error) {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return "", nil
	}
	if entry := StackEntryByChangesetSelector(st, parentID); entry != nil && entry.Changeset != nil && entry.Changeset.CurrentPatchsetId != "" {
		return entry.Changeset.CurrentPatchsetId, nil
	}
	parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: parentID})
	if err != nil {
		return "", err
	}
	return parent.CurrentPatchsetId, nil
}

// SwapAdjacentStackEntries swaps lower and upper (where upper is currently a
// direct child of lower) using cycle-free ReparentStackEntry updates and
// returns the StartChangesetId for a single Restack call.
func SwapAdjacentStackEntries(
	callCtx context.Context,
	stackClient corev1.ChangesetStackServiceClient,
	changesetClient corev1.ChangesetServiceClient,
	st *corev1.ChangesetStack,
	lower, upper *corev1.ChangesetStackEntry,
) (string, error) {
	anchorParentID := strings.TrimSpace(lower.ParentChangesetId)
	anchorPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, anchorParentID)
	if err != nil {
		return "", err
	}
	upperChildren := OpenStackChildren(st, upper.ChangesetId)

	// 1. Move upper onto lower's current parent.
	st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              st.Id,
		ChangesetId:          upper.ChangesetId,
		NewParentChangesetId: anchorParentID,
		NewParentPatchsetId:  anchorPatchsetID,
		SiblingOrder:         lower.SiblingOrder,
	})
	if err != nil {
		return "", err
	}
	upperPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, upper.ChangesetId)
	if err != nil {
		return "", err
	}

	// 2. Move lower onto upper.
	st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              st.Id,
		ChangesetId:          lower.ChangesetId,
		NewParentChangesetId: upper.ChangesetId,
		NewParentPatchsetId:  upperPatchsetID,
		SiblingOrder:         1,
	})
	if err != nil {
		return "", err
	}
	lowerPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, lower.ChangesetId)
	if err != nil {
		return "", err
	}

	// 3. Re-attach upper's former children onto lower.
	for i, child := range upperChildren {
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              st.Id,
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

// MoveStackEntryBefore splices moved immediately before target (so moved takes
// target's parent and target becomes a child of moved), bridging moved's former
// children onto moved's former parent first so no cycle can occur even when
// moving an ancestor below a descendant or vice versa.
func MoveStackEntryBefore(
	callCtx context.Context,
	stackClient corev1.ChangesetStackServiceClient,
	changesetClient corev1.ChangesetServiceClient,
	st *corev1.ChangesetStack,
	moved, target *corev1.ChangesetStackEntry,
) (string, error) {
	if moved.ChangesetId == target.ChangesetId {
		return "", clibase.UserError("invalid_args", "cannot move a changeset before itself", "")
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
	movedFormerPatchset, err := ResolveParentPatchsetID(callCtx, changesetClient, st, movedFormerParent)
	if err != nil {
		return "", err
	}
	movedChildren := OpenStackChildren(st, moved.ChangesetId)
	for i, child := range movedChildren {
		touched[child.ChangesetId] = true
		order := int64(0)
		if i == 0 {
			order = moved.SiblingOrder
		}
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              st.Id,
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
	refreshedTarget := StackEntryByChangesetSelector(st, target.ChangesetId)
	if refreshedTarget == nil {
		return "", clibase.UserError("stack_entry_not_found", "target changeset not found", "Run gs stack to inspect available changesets.")
	}
	targetParentID := strings.TrimSpace(refreshedTarget.ParentChangesetId)
	targetParentPatchset, err := ResolveParentPatchsetID(callCtx, changesetClient, st, targetParentID)
	if err != nil {
		return "", err
	}

	// 2. Move moved onto target's current parent.
	st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              st.Id,
		ChangesetId:          moved.ChangesetId,
		NewParentChangesetId: targetParentID,
		NewParentPatchsetId:  targetParentPatchset,
		SiblingOrder:         refreshedTarget.SiblingOrder,
	})
	if err != nil {
		return "", err
	}
	movedPatchset, err := ResolveParentPatchsetID(callCtx, changesetClient, st, moved.ChangesetId)
	if err != nil {
		return "", err
	}

	// 3. Move target onto moved.
	st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
		StackId:              st.Id,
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
	for _, item := range st.Entries {
		if item != nil && touched[item.ChangesetId] && item.Depth < bestDepth {
			bestDepth = item.Depth
			startID = item.ChangesetId
		}
	}
	return startID, nil
}

// RunReorder implements `gs reorder <changeset> <changeset> [changeset...]`.
func RunReorder(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, selectors []string) error {
	if len(selectors) < 2 {
		return clibase.UserError("invalid_args", "reorder requires at least two changesets", "Usage: gs reorder <changeset> <changeset> [changeset...]")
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
			return clibase.UserError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before reordering.")
		}
		return clibase.UserError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before reordering.")
	}

	desired := make([]*corev1.ChangesetStackEntry, 0, len(selectors))
	inSet := map[string]bool{}
	for _, sel := range selectors {
		entry := StackEntryByChangesetSelector(st, sel)
		if entry == nil {
			return clibase.UserError("stack_entry_not_found", fmt.Sprintf("changeset %q not found in active dependency tree", sel), "Run gs stack to inspect available changesets.")
		}
		if entry.Changeset != nil && entry.Changeset.Status != "" && entry.Changeset.Status != "draft" {
			return clibase.UserError("invalid_reorder", fmt.Sprintf("changeset %q is %s and cannot be reordered", sel, entry.Changeset.Status), "Only open draft changesets can be reordered.")
		}
		if inSet[entry.ChangesetId] {
			return clibase.UserError("invalid_args", fmt.Sprintf("duplicate changeset %q in reorder list", sel), "")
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
		return clibase.UserError("invalid_reorder", "changesets to reorder must form a connected subchain with a single base", "List all changesets along the subchain from bottom to top.")
	}
	anchorPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, anchorParentID)
	if err != nil {
		return err
	}

	// Collect any open entries outside the set whose current parent is inside the set
	// so they attach cleanly onto the new top entry of the reordered chain.
	var externalChildren []*corev1.ChangesetStackEntry
	for _, item := range st.Entries {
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
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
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
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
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
		prevPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, prevID)
		if err != nil {
			return err
		}
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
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
	topPatchsetID, err := ResolveParentPatchsetID(callCtx, changesetClient, st, topID)
	if err != nil {
		return err
	}
	for i, ext := range externalChildren {
		st, err = stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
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
	updated, restackedIDs, firstConflict, err := FinishStackTopologyEdit(app, deps, ctx, conn, cfg, ws, &state, stackClient, focusID, restacked)
	if err != nil {
		return err
	}
	out := StackOutputFromProto(updated)
	if state.CurrentChangesetID != "" {
		out.ActiveChangesetID = state.CurrentChangesetID
	}
	out.RestackedChangesets = restackedIDs
	return clibase.WriteSchemaOutput[StackOutput](app.Stdout(), opts, out, func() error {
		PrintStackWithActive(app.Stdout(), updated, state.CurrentChangesetID)
		if len(restackedIDs) > 0 {
			fmt.Fprintf(app.Stdout(), "updated: %s\n", strings.Join(restackedIDs, ", "))
		}
		if firstConflict != nil {
			fmt.Fprintf(app.Stdout(), "conflicts: %s\n", clibase.FirstNonEmpty(model.ShortChangesetID(firstConflict.Id), firstConflict.Id))
			fmt.Fprintln(app.Stdout(), "Resolve conflicts, then run gs restack --continue.")
		}
		return nil
	})
}

// FinishStackTopologyEdit refreshes stack state after a move/reorder restack,
// materializes the focused (or first-conflicted) changeset snapshot and any
// conflict markers, and persists workspace metadata.
func FinishStackTopologyEdit(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	state *workspace.State,
	stackClient corev1.ChangesetStackServiceClient,
	focusChangesetID string,
	restacked *corev1.RestackResponse,
) (*corev1.ChangesetStack, []string, *corev1.Changeset, error) {
	callCtx := deps.authContext(ctx, cfg)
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
	firstConflict, firstConflictPatchset := FirstRestackConflict(restacked.GetEntries())
	updated, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return nil, nil, nil, err
	}
	targetChangesetID := focusChangesetID
	state.CurrentChangesetID = focusChangesetID
	if finalEntry := StackEntryByChangesetSelector(updated, focusChangesetID); finalEntry != nil && finalEntry.Changeset != nil {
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
	host := deps.worktreeHost(app)
	var (
		targetSnapshot workspace.BaseSnapshot
		newBase        *workspace.BaseSnapshot
	)
	if updated.BaseCommitId != "" && state.BaseCommitID != "" && updated.BaseCommitId != state.BaseCommitID {
		if lazy, lazyErr := deps.currentLazyWorkspace(); lazyErr != nil {
			return nil, nil, nil, lazyErr
		} else if lazy != nil {
			cache, err := deps.objectCache(app)
			if err != nil {
				return nil, nil, nil, err
			}
			checkout, err := worktree.ReceiveCheckoutListingAt(callCtx, conn, &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, updated.BaseCommitId, cache)
			if err != nil {
				return nil, nil, nil, err
			}
			newManifest, err := lazyfs.NewManifest(updated.BaseCommitId, mountd.ManifestEntries(checkout.Entries))
			if err != nil {
				return nil, nil, nil, err
			}
			snap := manifestSnapshot(newManifest)
			newBase = &snap
			targetSnapshot, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, snap, updated, targetChangesetID)
			if err != nil {
				return nil, nil, nil, err
			}
			if err := deps.switchLazyWorkspace(ctx, conn, cfg, ws, lazy, newManifest, targetSnapshot); err != nil {
				return nil, nil, nil, err
			}
		} else {
			remoteFiles, err := worktree.RemoteWorkspaceFiles(callCtx, corev1.NewRepositoryServiceClient(conn), ws, updated.BaseCommitId)
			if err != nil {
				return nil, nil, nil, err
			}
			snap := workspace.BaseSnapshot{CommitID: updated.BaseCommitId, Files: worktree.RemoteBaseSnapshotFiles(remoteFiles)}
			newBase = &snap
			targetSnapshot, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, snap, updated, targetChangesetID)
			if err != nil {
				return nil, nil, nil, err
			}
			if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
				return nil, nil, nil, err
			}
		}
		state.BaseCommitID = updated.BaseCommitId
		ws.BaseCommitID = updated.BaseCommitId
	} else {
		targetSnapshot, err = worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, updated, targetChangesetID)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return nil, nil, nil, err
		}
	}
	if conflictState != nil {
		if err := worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, conflictState.Conflicts); err != nil {
			return nil, nil, nil, err
		}
	}
	if newBase != nil {
		conflictUpdate := conflictState
		if conflictUpdate == nil {
			conflictUpdate = &workspace.ConflictState{}
		}
		if err := deps.commitWorkspaceBase(app, ws, *state, *newBase, conflictUpdate); err != nil {
			return nil, nil, nil, err
		}
	} else {
		if err := deps.writeWorkspaceState(app, *state); err != nil {
			return nil, nil, nil, err
		}
		if conflictState != nil {
			if err := deps.writeWorkspaceConflictState(app, *conflictState); err != nil {
				return nil, nil, nil, err
			}
		} else {
			if err := deps.clearWorkspaceConflictState(app); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	return updated, restackedIDs, firstConflict, nil
}

func manifestSnapshot(manifest *lazyfs.Manifest) workspace.BaseSnapshot {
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
