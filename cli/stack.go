package cli

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func (r Runner) runStackShow(ctx context.Context, opts commandOptions, requestedStackID string) error {
	cfg, _, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := strings.TrimSpace(requestedStackID)
	if stackID == "" {
		stackID = state.ActiveStackID
	}
	if stackID == "" {
		return userError("no_active_stack", "no active dependency tree in workspace", "Run gs create first or pass a dependency tree id.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stack, err := corev1.NewChangesetStackServiceClient(conn).GetStack(authContext(ctx, cfg), &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		return err
	}
	workspaceActiveID := ""
	if state.ActiveStackID == stack.Id && state.CurrentChangesetID != "" && stackEntryByChangesetSelector(stack, state.CurrentChangesetID) != nil {
		workspaceActiveID = state.CurrentChangesetID
	}
	out := stackOutputFromProto(stack)
	if workspaceActiveID != "" {
		out.ActiveChangesetID = workspaceActiveID
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printStackWithActive(r.Stdout, stack, workspaceActiveID)
	return nil
}

func firstRestackConflict(entries []*corev1.Changeset) (*corev1.Changeset, *corev1.Patchset) {
	for _, cs := range entries {
		if cs == nil {
			continue
		}
		if patchset := currentPatchset(cs); patchset != nil && len(patchset.Conflicts) > 0 {
			return cs, patchset
		}
	}
	return nil, nil
}

func (r Runner) runStackRestack(ctx context.Context, opts commandOptions, entry string, children, all bool) error {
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
	start := strings.TrimSpace(entry)
	if start == "" && children {
		start = state.CurrentChangesetID
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	stackClient := corev1.NewChangesetStackServiceClient(conn)
	res, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
		StackId:          state.ActiveStackID,
		StartChangesetId: start,
		IncludeSiblings:  all,
	})
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(res.Entries))
	for _, cs := range res.Entries {
		if cs == nil {
			continue
		}
		ids = append(ids, cs.Id)
		if cs.Id == state.CurrentChangesetID {
			state.CurrentPatchsetID = cs.CurrentPatchsetId
		}
	}
	firstConflict, firstConflictPatchset := firstRestackConflict(res.Entries)
	var conflictState *WorkspaceConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
		conflictState = &WorkspaceConflictState{
			OldBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
		}
		stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		targetSnapshot, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, stack, firstConflict.Id)
		if err != nil {
			return err
		}
		if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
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
		return r.writeJSONOutput(opts, stackOutput{StackID: res.StackId, Status: res.Status, RestackedChangesets: ids})
	}
	if opts.Quiet {
		return nil
	}
	if len(ids) == 0 {
		fmt.Fprintln(r.Stdout, "nothing to update")
		return nil
	}
	fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(ids, ", "))
	if firstConflict != nil {
		printRestackConflictGuidance(r.Stdout, firstConflict, firstConflictPatchset)
	}
	return nil
}

var readStackBaseSnapshot = func(r Runner) (BaseSnapshot, error) {
	return r.readBaseSnapshot()
}

func (r Runner) runStackSwitch(ctx context.Context, opts commandOptions, entry string) error {
	cfg, ws, state, conn, stack, err := r.activeStack(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, entry)
}

func (r Runner) runStackSwitchWithStack(ctx context.Context, opts commandOptions, cfg UserConfig, ws WorkspaceConfig, state WorkspaceState, conn *grpc.ClientConn, stack *corev1.ChangesetStack, entry string) error {
	stackEntry := stackEntryByChangesetSelector(stack, entry)
	if stackEntry == nil || stackEntry.Changeset == nil {
		return userError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	lazy, err := r.currentLazyWorkspace()
	if err != nil {
		return err
	}
	if lazy != nil {
		baseCommitID := firstNonEmpty(state.BaseCommitID, ws.BaseCommitID, lazy.BaseCommit())
		currentAncestors, err := r.resolveStackAncestorEdits(ctx, conn, cfg, baseCommitID, stack, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		editsSnap, err := lazy.FetchEditsSnapshotAllowOffline()
		if err != nil {
			return err
		}
		found, err := reportedEditsAgainstAncestorsFromSnapshot(ctx, lazy, ws, editsSnap, currentAncestors)
		if err != nil {
			return err
		}
		if changed := changedPathsFromEdits(found.Edits); len(changed) > 0 {
			if state.CurrentChangesetID == "" {
				return userError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before switching entries.")
			}
			return userError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before switching entries.")
		}
		if !editsSnap.LiveMount {
			if editsSnap, err = lazy.FetchEditsSnapshot(); err != nil {
				return err
			}
		}
		targetAncestors := currentAncestors
		if stackEntry.ChangesetId != state.CurrentChangesetID {
			targetAncestors, err = r.resolveStackAncestorEdits(ctx, conn, cfg, baseCommitID, stack, stackEntry.ChangesetId)
			if err != nil {
				return err
			}
		}
		diff, err := r.lazyFileEditsDiff(ctx, conn, cfg, ws, lazy, nil, targetAncestors)
		if err != nil {
			return err
		}
		if err := r.switchLazyWorkspaceWithDiff(ctx, lazy, ws, nil, diff, lazySwitchOptions{EditsSnap: editsSnap}); err != nil {
			return err
		}
	} else {
		base, err := readStackBaseSnapshot(r)
		if err != nil {
			return err
		}
		currentSnapshot, err := r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, base, stack, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		edits, _, err := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, currentSnapshot, false)
		if err != nil {
			return err
		}
		if changed := changedPathsFromEdits(edits); len(changed) > 0 {
			if state.CurrentChangesetID == "" {
				return userError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before switching entries.")
			}
			return userError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before switching entries.")
		}
		targetSnapshot := currentSnapshot
		if stackEntry.ChangesetId != state.CurrentChangesetID {
			targetSnapshot, err = r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, base, stack, stackEntry.ChangesetId)
			if err != nil {
				return err
			}
		}
		if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
	}
	state.CurrentChangesetID = stackEntry.ChangesetId
	state.CurrentPatchsetID = stackEntry.Changeset.CurrentPatchsetId
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if err := r.clearWorkspaceConflictState(); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:    state.CurrentChangesetID,
			PatchsetID:     state.CurrentPatchsetID,
			PatchsetNumber: stackEntry.Changeset.CurrentPatchsetNumber,
			StackID:        state.ActiveStackID,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "active: %s\n", firstNonEmpty(displayChangesetID(stackEntry.Changeset), stackEntry.ChangesetId))
	return nil
}

func (r Runner) runStackUp(ctx context.Context, opts commandOptions, entry string) error {
	cfg, ws, state, conn, stack, err := r.activeStack(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if strings.TrimSpace(entry) != "" {
		return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, entry)
	}
	children := stackChildren(stack, state.CurrentChangesetID)
	if len(children) == 0 {
		return userError("stack_entry_not_found", "active changeset has no dependents", "Run gs deps to inspect available changesets.")
	}
	if len(children) > 1 {
		return userError("ambiguous_stack_navigation", "active changeset has multiple dependents", "Run gs up <changeset> with the dependent changeset to activate.")
	}
	return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, children[0].ChangesetId)
}

func (r Runner) runStackDown(ctx context.Context, opts commandOptions, steps int) error {
	cfg, ws, state, conn, stack, err := r.activeStack(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	entry := stackEntryByChangesetSelector(stack, state.CurrentChangesetID)
	if entry == nil {
		return userError("stack_entry_not_found", "active changeset not found", "Run gs deps to inspect available changesets.")
	}
	for i := 0; i < steps && entry.ParentChangesetId != ""; i++ {
		parent := stackEntryByChangesetSelector(stack, entry.ParentChangesetId)
		if parent == nil {
			break
		}
		entry = parent
	}
	return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, entry.ChangesetId)
}

func (r Runner) runStackTop(ctx context.Context, opts commandOptions) error {
	cfg, ws, state, conn, stack, err := r.activeStack(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	entry := stackEntryByChangesetSelector(stack, state.CurrentChangesetID)
	if entry == nil {
		entry = stackEntryByChangesetSelector(stack, stack.RootEntryId)
	}
	if entry == nil {
		return userError("stack_entry_not_found", "dependency tree has no root changeset", "Run gs deps to inspect available changesets.")
	}
	for {
		children := stackChildren(stack, entry.ChangesetId)
		if len(children) == 0 {
			return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, entry.ChangesetId)
		}
		if len(children) > 1 {
			return userError("ambiguous_stack_navigation", "dependency path has multiple dependents", "Run gs up <changeset> with the dependent changeset to activate.")
		}
		entry = children[0]
	}
}

func (r Runner) runStackBottom(ctx context.Context, opts commandOptions) error {
	cfg, ws, state, conn, stack, err := r.activeStack(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if stack.RootEntryId == "" {
		return userError("stack_entry_not_found", "dependency tree has no root changeset", "Run gs deps to inspect available changesets.")
	}
	return r.runStackSwitchWithStack(ctx, opts, cfg, ws, state, conn, stack, stack.RootEntryId)
}

func (r Runner) activeStack(ctx context.Context) (UserConfig, WorkspaceConfig, WorkspaceState, *grpc.ClientConn, *corev1.ChangesetStack, error) {
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return UserConfig{}, WorkspaceConfig{}, WorkspaceState{}, nil, nil, err
	}
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return UserConfig{}, WorkspaceConfig{}, WorkspaceState{}, nil, nil, err
	}
	if state.ActiveStackID == "" {
		return UserConfig{}, WorkspaceConfig{}, WorkspaceState{}, nil, nil, userError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return UserConfig{}, WorkspaceConfig{}, WorkspaceState{}, nil, nil, err
	}
	stack, err := corev1.NewChangesetStackServiceClient(conn).GetStack(authContext(ctx, cfg), &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		_ = conn.Close()
		return UserConfig{}, WorkspaceConfig{}, WorkspaceState{}, nil, nil, err
	}
	return cfg, ws, state, conn, stack, nil
}

func (r Runner) materializeWorkspaceSnapshot(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, snapshot BaseSnapshot) error {
	// A lazy workspace shows the snapshot's files as references: switching
	// writes and fetches nothing.
	if lazy, err := r.currentLazyWorkspace(); err != nil {
		return err
	} else if lazy != nil {
		return r.switchLazyWorkspace(ctx, conn, cfg, ws, lazy, nil, snapshot)
	}
	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	current, err := r.scanWorkspaceFiles(ws, snapshot.Files)
	if err != nil {
		return err
	}
	for p := range current {
		if _, ok := snapshot.Files[p]; !ok {
			if err := removeWorkspaceFile(root, ws, current, p); err != nil {
				return err
			}
		}
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	blob := corev1.NewBlobServiceClient(conn)
	paths := make([]string, 0, len(snapshot.Files))
	for p := range snapshot.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		file := snapshot.Files[p]
		if err := r.writeSnapshotFile(ctx, blob, cache, cfg, ws, root, file); err != nil {
			return err
		}
	}
	return nil
}

// materializeSnapshotDeltaAt applies only the file additions, updates, and
// deletions needed to move root from fromSnapshot to toSnapshot (restricted to
// onlyPaths when non-nil). It does not modify .gs/base_snapshot.json.
func (r Runner) materializeSnapshotDeltaAt(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	root string,
	fromSnapshot, toSnapshot BaseSnapshot,
	onlyPaths map[string]bool,
) error {
	pathSet := map[string]struct{}{}
	if onlyPaths != nil {
		for p := range onlyPaths {
			pathSet[p] = struct{}{}
		}
	} else {
		for p := range fromSnapshot.Files {
			pathSet[p] = struct{}{}
		}
		for p := range toSnapshot.Files {
			pathSet[p] = struct{}{}
		}
	}
	var toDelete []string
	var toWrite []BaseSnapshotFile
	for p := range pathSet {
		fromFile, fromOK := fromSnapshot.Files[p]
		toFile, toOK := toSnapshot.Files[p]
		if sameSnapshotFile(fromFile, fromOK, toFile, toOK) {
			continue
		}
		if !toOK {
			toDelete = append(toDelete, p)
		} else {
			toWrite = append(toWrite, toFile)
		}
	}
	if len(toDelete) == 0 && len(toWrite) == 0 {
		return nil
	}
	sort.Strings(toDelete)
	for _, p := range toDelete {
		rel := fromSnapshot.Files[p].RelPath
		if rel == "" {
			var err error
			rel, err = workspaceRelPath(ws, p)
			if err != nil {
				return err
			}
		}
		if err := ensureNotReservedGsPath(rel); err != nil {
			return err
		}
		if err := removeConfinedWorkspaceFile(root, rel); err != nil {
			return err
		}
	}
	if len(toWrite) == 0 {
		return nil
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	blob := corev1.NewBlobServiceClient(conn)
	sort.Slice(toWrite, func(i, j int) bool { return toWrite[i].Path < toWrite[j].Path })
	for _, file := range toWrite {
		if err := r.writeSnapshotFile(ctx, blob, cache, cfg, ws, root, file); err != nil {
			return err
		}
	}
	return nil
}

func (r Runner) writeSnapshotFile(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, cfg UserConfig, ws WorkspaceConfig, root string, file BaseSnapshotFile) error {
	if file.ContentHash == "" {
		return nil
	}
	rel := file.RelPath
	if rel == "" {
		var err error
		rel, err = workspaceRelPath(ws, file.Path)
		if err != nil {
			return err
		}
	}
	if err := ensureNotReservedGsPath(rel); err != nil {
		return err
	}
	if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
		_, _, _, err := cloneConfinedWorkspaceFile(root, rel, file.Mode, srcPath)
		return err
	}
	data, err := readBlobStreamBytes(authContext(ctx, cfg), blob, &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, file.ContentHash, 0, 0)
	if err != nil {
		return err
	}
	cached, err := cache.PutBytes(data)
	if err != nil {
		return err
	}
	if cached.ContentHash != file.ContentHash {
		return fmt.Errorf("snapshot content hash mismatch for %s: got %s, want %s", file.Path, cached.ContentHash, file.ContentHash)
	}
	if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
		_, _, _, err := cloneConfinedWorkspaceFile(root, rel, file.Mode, srcPath)
		return err
	}
	_, _, err = writeConfinedWorkspaceFile(root, rel, file.Mode, bytes.NewReader(data))
	return err
}
