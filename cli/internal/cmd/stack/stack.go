package stack

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// RunShow implements `gs deps [dependency-tree]`.
func RunShow(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedStackID string) error {
	cfg, _, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := strings.TrimSpace(requestedStackID)
	if stackID == "" {
		stackID = state.ActiveStackID
	}
	if stackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first or pass a dependency tree id.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	st, err := corev1.NewChangesetStackServiceClient(conn).GetStack(deps.authContext(ctx, cfg), &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		return err
	}
	workspaceActiveID := ""
	if state.ActiveStackID == st.Id && state.CurrentChangesetID != "" && StackEntryByChangesetSelector(st, state.CurrentChangesetID) != nil {
		workspaceActiveID = state.CurrentChangesetID
	}
	out := StackOutputFromProto(st)
	if workspaceActiveID != "" {
		out.ActiveChangesetID = workspaceActiveID
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	PrintStackWithActive(app.Stdout(), st, workspaceActiveID)
	return nil
}

// RunRestack implements `gs update-dependents` / `gs restack`.
func RunRestack(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry string, children, all bool) error {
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
	start := strings.TrimSpace(entry)
	if start == "" && children {
		start = state.CurrentChangesetID
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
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
	firstConflict, firstConflictPatchset := FirstRestackConflict(res.Entries)
	var conflictState *workspace.ConflictState
	if firstConflict != nil && firstConflictPatchset != nil {
		state.CurrentChangesetID = firstConflict.Id
		state.CurrentPatchsetID = firstConflictPatchset.Id
		conflictState = &workspace.ConflictState{
			OldBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			NewBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
			ChangesetID:     firstConflict.Id,
			PatchsetID:      firstConflictPatchset.Id,
			Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
		}
		st, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		host := deps.worktreeHost(app)
		targetSnapshot, err := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, st, firstConflict.Id)
		if err != nil {
			return err
		}
		if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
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
		return app.WriteJSONOutput(opts, StackOutput{StackID: res.StackId, Status: res.Status, RestackedChangesets: ids})
	}
	if opts.Quiet {
		return nil
	}
	if len(ids) == 0 {
		fmt.Fprintln(app.Stdout(), "nothing to update")
		return nil
	}
	fmt.Fprintf(app.Stdout(), "updated: %s\n", strings.Join(ids, ", "))
	if firstConflict != nil {
		PrintRestackConflictGuidance(app.Stdout(), firstConflict, firstConflictPatchset)
	}
	return nil
}

// RunSwitch implements `gs switch <changeset>`.
func RunSwitch(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry string) error {
	cfg, ws, state, conn, st, err := ActiveStack(app, deps, ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, entry)
}

// RunSwitchWithStack switches the workspace's active changeset within an
// already-loaded stack.
func RunSwitchWithStack(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cfg workspace.UserConfig, ws workspace.Config, state workspace.State, conn *grpc.ClientConn, st *corev1.ChangesetStack, entry string) error {
	stackEntry := StackEntryByChangesetSelector(st, entry)
	if stackEntry == nil || stackEntry.Changeset == nil {
		return clibase.UserError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	host := deps.worktreeHost(app)
	lazy, err := deps.currentLazyWorkspace()
	if err != nil {
		return err
	}
	if lazy != nil {
		baseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, ws.BaseCommitID, lazy.BaseCommit)
		currentAncestors, err := worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, baseCommitID, st, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		editsSnap, err := deps.fetchEditsSnapshotAllowOffline(lazy)
		if err != nil {
			return err
		}
		found, err := deps.reportedEditsAgainstAncestors(ctx, lazy, ws, editsSnap, currentAncestors)
		if err != nil {
			return err
		}
		if changed := changedPathsFromEdits(found.Edits); len(changed) > 0 {
			if state.CurrentChangesetID == "" {
				return clibase.UserError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before switching entries.")
			}
			return clibase.UserError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before switching entries.")
		}
		if !editsSnap.LiveMount {
			if editsSnap, err = deps.fetchEditsSnapshot(lazy); err != nil {
				return err
			}
		}
		targetAncestors := currentAncestors
		if stackEntry.ChangesetId != state.CurrentChangesetID {
			targetAncestors, err = worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, baseCommitID, st, stackEntry.ChangesetId)
			if err != nil {
				return err
			}
		}
		diff, err := deps.lazyFileEditsDiff(ctx, conn, cfg, ws, lazy, nil, targetAncestors)
		if err != nil {
			return err
		}
		if err := deps.switchLazyWorkspaceWithDiff(ctx, lazy, ws, nil, diff, LazySwitchOptions{EditsSnap: editsSnap}); err != nil {
			return err
		}
	} else {
		base, err := deps.readStackBaseSnapshot(app)
		if err != nil {
			return err
		}
		currentSnapshot, err := worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, base, st, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		edits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, currentSnapshot, false)
		if err != nil {
			return err
		}
		if changed := changedPathsFromEdits(edits); len(changed) > 0 {
			if state.CurrentChangesetID == "" {
				return clibase.UserError("workspace_dirty", "workspace has uncommitted local changes", "Create a changeset or discard local edits before switching entries.")
			}
			return clibase.UserError("workspace_dirty", "workspace has local changes not captured in the active entry", "Run gs modify before switching entries.")
		}
		targetSnapshot := currentSnapshot
		if stackEntry.ChangesetId != state.CurrentChangesetID {
			targetSnapshot, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, base, st, stackEntry.ChangesetId)
			if err != nil {
				return err
			}
		}
		if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
	}
	state.CurrentChangesetID = stackEntry.ChangesetId
	state.CurrentPatchsetID = stackEntry.Changeset.CurrentPatchsetId
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if err := deps.clearWorkspaceConflictState(app); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, SwitchOutput{
			ChangesetID:    state.CurrentChangesetID,
			PatchsetID:     state.CurrentPatchsetID,
			PatchsetNumber: stackEntry.Changeset.CurrentPatchsetNumber,
			StackID:        state.ActiveStackID,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "active: %s\n", clibase.FirstNonEmpty(displayChangesetID(stackEntry.Changeset), stackEntry.ChangesetId))
	return nil
}

// RunUp implements `gs up [changeset]`.
func RunUp(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, entry string) error {
	cfg, ws, state, conn, st, err := ActiveStack(app, deps, ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if strings.TrimSpace(entry) != "" {
		return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, entry)
	}
	children := StackChildren(st, state.CurrentChangesetID)
	if len(children) == 0 {
		return clibase.UserError("stack_entry_not_found", "active changeset has no dependents", "Run gs deps to inspect available changesets.")
	}
	if len(children) > 1 {
		return clibase.UserError("ambiguous_stack_navigation", "active changeset has multiple dependents", "Run gs up <changeset> with the dependent changeset to activate.")
	}
	return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, children[0].ChangesetId)
}

// RunDown implements `gs down [steps]`.
func RunDown(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, steps int) error {
	cfg, ws, state, conn, st, err := ActiveStack(app, deps, ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	entry := StackEntryByChangesetSelector(st, state.CurrentChangesetID)
	if entry == nil {
		return clibase.UserError("stack_entry_not_found", "active changeset not found", "Run gs deps to inspect available changesets.")
	}
	for i := 0; i < steps && entry.ParentChangesetId != ""; i++ {
		parent := StackEntryByChangesetSelector(st, entry.ParentChangesetId)
		if parent == nil {
			break
		}
		entry = parent
	}
	return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, entry.ChangesetId)
}

// RunTop implements `gs top`.
func RunTop(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	cfg, ws, state, conn, st, err := ActiveStack(app, deps, ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	entry := StackEntryByChangesetSelector(st, state.CurrentChangesetID)
	if entry == nil {
		entry = StackEntryByChangesetSelector(st, st.RootEntryId)
	}
	if entry == nil {
		return clibase.UserError("stack_entry_not_found", "dependency tree has no root changeset", "Run gs deps to inspect available changesets.")
	}
	for {
		children := StackChildren(st, entry.ChangesetId)
		if len(children) == 0 {
			return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, entry.ChangesetId)
		}
		if len(children) > 1 {
			return clibase.UserError("ambiguous_stack_navigation", "dependency path has multiple dependents", "Run gs up <changeset> with the dependent changeset to activate.")
		}
		entry = children[0]
	}
}

// RunBottom implements `gs bottom`.
func RunBottom(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	cfg, ws, state, conn, st, err := ActiveStack(app, deps, ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if st.RootEntryId == "" {
		return clibase.UserError("stack_entry_not_found", "dependency tree has no root changeset", "Run gs deps to inspect available changesets.")
	}
	return RunSwitchWithStack(app, deps, ctx, opts, cfg, ws, state, conn, st, st.RootEntryId)
}

// ActiveStack loads local workspace state, dials the server, and fetches the
// workspace's active ChangesetStack. Caller is responsible for closing conn.
func ActiveStack(app clibase.App, deps Deps, ctx context.Context) (workspace.UserConfig, workspace.Config, workspace.State, *grpc.ClientConn, *corev1.ChangesetStack, error) {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, nil, nil, err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, nil, nil, err
	}
	if state.ActiveStackID == "" {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, nil, nil, clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, nil, nil, err
	}
	st, err := corev1.NewChangesetStackServiceClient(conn).GetStack(deps.authContext(ctx, cfg), &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		_ = conn.Close()
		return workspace.UserConfig{}, workspace.Config{}, workspace.State{}, nil, nil, err
	}
	return cfg, ws, state, conn, st, nil
}

// MaterializeWorkspaceSnapshot updates the workspace working tree (or lazy
// workspace overlay) to match snapshot.
func MaterializeWorkspaceSnapshot(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, snapshot workspace.BaseSnapshot) error {
	// A lazy workspace shows the snapshot's files as references: switching
	// writes and fetches nothing.
	if lazy, err := deps.currentLazyWorkspace(); err != nil {
		return err
	} else if lazy != nil {
		return deps.switchLazyWorkspace(ctx, conn, cfg, ws, lazy, nil, snapshot)
	}
	root, err := deps.workspaceRoot(app)
	if err != nil {
		return err
	}
	current, err := worktree.ScanFiles(deps.worktreeHost(app), ws, snapshot.Files)
	if err != nil {
		return err
	}
	for p := range current {
		if _, ok := snapshot.Files[p]; !ok {
			if err := worktree.RemoveWorkspaceFile(root, ws, current, p); err != nil {
				return err
			}
		}
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	repo := corev1.NewRepositoryServiceClient(conn)
	blob := corev1.NewBlobServiceClient(conn)
	paths := make([]string, 0, len(snapshot.Files))
	toWrite := make([]workspace.BaseSnapshotFile, 0, len(snapshot.Files))
	for p := range snapshot.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		toWrite = append(toWrite, snapshot.Files[p])
	}
	prefetchSnapshotFiles(deps, ctx, repo, blob, cache, cfg, ws, snapshot.CommitID, toWrite)
	for _, file := range toWrite {
		if err := WriteSnapshotFile(deps, ctx, blob, cache, cfg, ws, root, file); err != nil {
			return err
		}
	}
	return nil
}

// MaterializeSnapshotDeltaAt applies only the file additions, updates, and
// deletions needed to move root from fromSnapshot to toSnapshot (restricted to
// onlyPaths when non-nil). It does not modify .gs/base_snapshot.json.
func MaterializeSnapshotDeltaAt(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	root string,
	fromSnapshot, toSnapshot workspace.BaseSnapshot,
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
	var toWrite []workspace.BaseSnapshotFile
	for p := range pathSet {
		fromFile, fromOK := fromSnapshot.Files[p]
		toFile, toOK := toSnapshot.Files[p]
		if worktree.SameSnapshotFile(fromFile, fromOK, toFile, toOK) {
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
			rel, err = worktree.RelPath(ws, p)
			if err != nil {
				return err
			}
		}
		if err := worktree.EnsureNotReservedGsPath(rel); err != nil {
			return err
		}
		if err := worktree.RemoveConfinedFile(root, rel); err != nil {
			return err
		}
	}
	if len(toWrite) == 0 {
		return nil
	}
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	repo := corev1.NewRepositoryServiceClient(conn)
	blob := corev1.NewBlobServiceClient(conn)
	sort.Slice(toWrite, func(i, j int) bool { return toWrite[i].Path < toWrite[j].Path })
	prefetchSnapshotFiles(deps, ctx, repo, blob, cache, cfg, ws, toSnapshot.CommitID, toWrite)
	for _, file := range toWrite {
		if err := WriteSnapshotFile(deps, ctx, blob, cache, cfg, ws, root, file); err != nil {
			return err
		}
	}
	return nil
}

func prefetchSnapshotFiles(
	deps Deps,
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	blob corev1.BlobServiceClient,
	cache *clientcache.ObjectCache,
	cfg workspace.UserConfig,
	ws workspace.Config,
	commitID string,
	files []workspace.BaseSnapshotFile,
) {
	if cache == nil || len(files) == 0 {
		return
	}
	targets := make([]transfer.RemoteReadTarget, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if f.ContentHash == "" {
			continue
		}
		if _, dup := seen[f.ContentHash]; dup {
			continue
		}
		seen[f.ContentHash] = struct{}{}
		if cache.Exists(f.ContentHash) {
			continue
		}
		targets = append(targets, transfer.RemoteReadTarget{
			Path:        f.Path,
			ContentHash: f.ContentHash,
			Size:        f.Size,
		})
	}
	if len(targets) == 0 {
		return
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	tm := transfer.NewManager(repo, blob, sliceRef, cache)
	if edge, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: cfg.ServerAddr,
		Token:      cfg.Token,
		SliceRef:   sliceRef,
		CommitID:   commitID,
	}); err == nil && edge != nil {
		tm.Edge = edge
	}
	// Best-effort batched prefetch: any file still missing falls back to WriteSnapshotFile.
	_, _ = tm.FetchFilesToCache(deps.authContext(ctx, cfg), transfer.FetchRequest{
		CommitID:          commitID,
		Targets:           targets,
		SkipExistingCheck: true,
	})
}

// WriteSnapshotFile materializes a single snapshot file under root from cache
// or the blob service.
func WriteSnapshotFile(deps Deps, ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, cfg workspace.UserConfig, ws workspace.Config, root string, file workspace.BaseSnapshotFile) error {
	if file.ContentHash == "" {
		return nil
	}
	rel := file.RelPath
	if rel == "" {
		var err error
		rel, err = worktree.RelPath(ws, file.Path)
		if err != nil {
			return err
		}
	}
	if err := worktree.EnsureNotReservedGsPath(rel); err != nil {
		return err
	}
	if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
		_, _, _, err := worktree.CloneConfinedFile(root, rel, file.Mode, srcPath)
		return err
	}
	data, err := transfer.ReadBlobStreamBytes(deps.authContext(ctx, cfg), blob, &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}, file.ContentHash, 0, 0)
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
		_, _, _, err := worktree.CloneConfinedFile(root, rel, file.Mode, srcPath)
		return err
	}
	_, _, err = worktree.WriteConfinedFile(root, rel, file.Mode, bytes.NewReader(data))
	return err
}
