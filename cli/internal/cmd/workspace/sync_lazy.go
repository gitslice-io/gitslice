package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func runLazyWorkspaceSync(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, cfg wsmeta.UserConfig, mergeStrategy string, noRegenerate bool, lazy *LazyHandle) error {
	ws, err := app.ReadWorkspaceConfig()
	if err != nil {
		return err
	}
	state, err := readWorkspaceState(app)
	if err != nil {
		return err
	}
	oldBaseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, ws.BaseCommitID, lazy.EffectiveBaseCommit())
	var loadedBase *wsmeta.BaseSnapshot
	if oldBaseCommitID == "" {
		snap, err := readBaseSnapshot(app)
		if err != nil {
			return err
		}
		loadedBase = &snap
		oldBaseCommitID = snap.CommitID
	}
	if oldBaseCommitID == "" {
		return clibase.UserError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account:slice> again.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
	if err != nil {
		return err
	}
	newBaseCommitID := ref.CommitId

	// No-op fast path: workspace is already at the latest commit with no active
	// stack, matching slice definition/paths, and no pending sync conflicts.
	// Skips base_snapshot.json, manifest reload, Checkout, autoCheckpoint, and
	// daemon rebase while keeping output and overlap warnings identical.
	if oldBaseCommitID == newBaseCommitID &&
		state.ActiveStackID == "" &&
		state.BaseCommitID == newBaseCommitID &&
		ws.BaseCommitID == newBaseCommitID &&
		lazy.EffectiveBaseCommit() == newBaseCommitID &&
		ws.DefinitionHash == lazy.Rec.DefinitionHash &&
		sameStringSlice(ws.IncludedPaths, lazy.Rec.IncludedPaths) {
		_, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if !hasConflicts && deps.FetchEditsSnapshot != nil && deps.ReportedEditsFromSnapshot != nil {
			editsSnap, err := deps.FetchEditsSnapshot(lazy)
			if err != nil {
				return err
			}
			reported, err := deps.ReportedEditsFromSnapshot(ctx, lazy, ws, editsSnap)
			if err != nil {
				return err
			}
			localDirtyPaths := ChangedPathsFromEdits(reported.Edits)
			output := SyncOutput{
				Workspace:            ws.Account + ":" + ws.Slice,
				PreviousBaseCommitID: oldBaseCommitID,
				NewBaseCommitID:      newBaseCommitID,
				Status:               "up_to_date",
				LocalPaths:           localDirtyPaths,
				LocalPathCount:       len(localDirtyPaths),
				MergeStrategy:        mergeStrategy,
			}
			if len(localDirtyPaths) > 0 {
				sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
				output.OverlapWarnings = deps.collectPathOverlapWarnings(
					ctx,
					conn,
					cfg,
					sliceRef,
					localDirtyPaths,
					ExcludeChangesetIDsFromStack(state.CurrentChangesetID, nil),
				)
			}
			return WriteSyncOutput(app, opts, oldBaseCommitID, newBaseCommitID, output)
		}
	}

	// Moving (or conflict-clearing) non-stack lazy sync fast path: uses a single
	// "edits" IPC, avoids reading .gs/base_snapshot.json, and diffs manifests
	// directly without N-entry workingFiles/remoteFiles clones or O(N log N)
	// full-tree path sorts.
	if state.ActiveStackID == "" && oldBaseCommitID == lazy.EffectiveBaseCommit() {
		return runLazyMovingSync(app, deps, ctx, callCtx, opts, conn, cfg, repo, ws, state, lazy, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate)
	}

	// Stack or mismatched-base fallback: reuse already-dialed connection,
	// ref commit, and (when aligned) manifest instead of reading base_snapshot.json.
	var base wsmeta.BaseSnapshot
	if loadedBase != nil {
		base = *loadedBase
	} else if oldBaseCommitID == lazy.EffectiveBaseCommit() {
		var oldManifest *lazyfs.Manifest
		if lazy.LazyTree {
			if deps.LazyListingAt == nil {
				return fmt.Errorf("lazy listing callback is not configured")
			}
			oldManifest, err = deps.LazyListingAt(ctx, conn, cfg, lazy, oldBaseCommitID)
		} else {
			if deps.LazyBaseManifest == nil {
				return fmt.Errorf("lazy base manifest callback is not configured")
			}
			oldManifest, err = deps.LazyBaseManifest(lazy)
		}
		if err != nil {
			return err
		}
		base = manifestSnapshot(oldManifest)
	} else {
		base, err = readBaseSnapshot(app)
		if err != nil {
			return err
		}
	}
	driver := NewLazySyncDriver(app, deps, lazy)
	return runWorkspaceSyncWithDriver(app, deps, ctx, callCtx, opts, conn, cfg, repo, ws, state, base, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate, lazy.Root, driver)
}

func runLazyMovingSync(
	app clibase.App,
	deps Deps,
	ctx, callCtx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg wsmeta.UserConfig,
	repo corev1.RepositoryServiceClient,
	ws wsmeta.Config,
	state wsmeta.State,
	lazy *LazyHandle,
	oldBaseCommitID, newBaseCommitID, mergeStrategy string,
	noRegenerate bool,
) error {
	if deps.FetchEditsSnapshot == nil || deps.ReportedEditsFromSnapshot == nil || deps.LazyListingAt == nil {
		return fmt.Errorf("lazy workspace sync callbacks are not configured")
	}
	editsSnap, err := deps.FetchEditsSnapshot(lazy)
	if err != nil {
		return err
	}
	reported, err := deps.ReportedEditsFromSnapshot(ctx, lazy, ws, editsSnap)
	if err != nil {
		return err
	}
	// Cache the single "edits" IPC result on lazy so RebaseLazyWorkspace reuses
	// it for both autoCheckpoint and NeedsMerge checks without extra IPCs.
	if deps.SetLazyEditsCache != nil {
		deps.SetLazyEditsCache(lazy, editsSnap)
		defer deps.SetLazyEditsCache(lazy, nil)
	}

	var oldManifest *lazyfs.Manifest
	if lazy.LazyTree {
		oldManifest, err = deps.LazyListingAt(ctx, conn, cfg, lazy, oldBaseCommitID)
	} else {
		if deps.LazyBaseManifest == nil {
			return fmt.Errorf("lazy base manifest callback is not configured")
		}
		oldManifest, err = deps.LazyBaseManifest(lazy)
	}
	if err != nil {
		return err
	}
	localDirtyPaths := ChangedPathsFromEdits(reported.Edits)
	advisoryDirtyPaths := append([]string(nil), localDirtyPaths...)

	changesetClient := corev1.NewChangesetServiceClient(conn)
	activeChangeset, err := activeWorkspaceChangeset(callCtx, changesetClient, state)
	if err != nil {
		return err
	}
	uncommitted := len(localDirtyPaths) > 0 && activeChangeset == nil
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	newManifest, err := deps.LazyListingAt(ctx, conn, cfg, lazy, newBaseCommitID)
	if err != nil {
		return err
	}
	if lazy.LazyTree {
		if err := preloadLazyManifestEditDirs(callCtx, oldManifest, newManifest, editsSnap.Raw, reported.Edits); err != nil {
			return err
		}
	}
	plan, planBase, current, remoteFiles, err := BuildLazySyncPlan(ws, oldBaseCommitID, newBaseCommitID, oldManifest, newManifest, *reported)
	if err != nil {
		return err
	}
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := PrefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, true); err != nil {
		return err
	}
	if err := ApplySyncMergeStrategyWithOptions(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate, planBase, current, remoteFiles, &plan); err != nil {
		return err
	}
	if uncommitted && len(plan.Conflicts) > 0 {
		paths := worktree.ConflictPaths(plan.Conflicts)
		return clibase.UserError(
			"sync_needs_changeset",
			fmt.Sprintf("the latest commit conflicts with %d of your uncommitted edits (%s); nothing was changed", len(paths), strings.Join(paths, ", ")),
			"Run gs create --message <title> first, then run gs sync again: the conflicts are then recorded on the changeset.",
		)
	}

	output := SyncOutput{
		Workspace:            ws.Account + ":" + ws.Slice,
		PreviousBaseCommitID: oldBaseCommitID,
		NewBaseCommitID:      newBaseCommitID,
		Status:               "synced",
		UpdatedPaths:         plan.UpdatedPaths,
		UpdatedPathCount:     len(plan.UpdatedPaths),
		LocalPaths:           plan.LocalPaths,
		LocalPathCount:       len(plan.LocalPaths),
		MergedPaths:          plan.MergedPaths,
		MergedPathCount:      len(plan.MergedPaths),
		ConflictPaths:        worktree.ConflictPaths(plan.Conflicts),
		ConflictCount:        len(plan.Conflicts),
		Conflicts:            plan.Conflicts,
		MergeStrategy:        mergeStrategy,
		RecheckPaths:         plan.RecheckPaths,
		RecheckChecks:        plan.RecheckChecks,
	}
	if oldBaseCommitID == newBaseCommitID && len(plan.UpdatedPaths) == 0 && len(plan.Conflicts) == 0 {
		output.Status = "up_to_date"
	}
	if len(plan.Conflicts) > 0 {
		output.Status = "conflicts"
	}

	remoteSnapshot := manifestSnapshot(newManifest)
	needsRegen := len(plan.RegenerateTargets) > 0 && len(plan.Conflicts) == 0
	if needsRegen {
		if err := SyncLazyWorkspace(deps, callCtx, repo, cache, lazy, newManifest, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false); err != nil {
			return err
		}
		regenerated, err := worktree.RunSyncRegenerators(ctx, ws, lazy.Root, plan.RegenerateTargets, &plan)
		if err != nil {
			return err
		}
		output.RegeneratedPaths = regenerated
		output.MergedPaths = plan.MergedPaths
		output.MergedPathCount = len(plan.MergedPaths)
		output.LocalPaths = plan.LocalPaths
		output.LocalPathCount = len(plan.LocalPaths)
	}

	var conflictUpdate *wsmeta.ConflictState
	if activeChangeset != nil && (oldBaseCommitID != newBaseCommitID || len(plan.Conflicts) > 0) {
		edits, err := BuildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, "", oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
		if err != nil {
			return err
		}
		patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
			ChangesetId:               state.CurrentChangesetID,
			ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
			BaseCommitId:              newBaseCommitID,
			FileEdits:                 edits,
			Conflicts:                 worktree.ConflictsToProto(plan.Conflicts),
			PatchsetKind:              "sync",
		})
		if err != nil {
			return err
		}
		state.CurrentPatchsetID = patchset.Id
		output.ChangesetID = state.CurrentChangesetID
		output.PatchsetID = patchset.Id
		output.PatchsetNumber = patchset.Number
		if len(plan.Conflicts) > 0 {
			conflictUpdate = &wsmeta.ConflictState{
				OldBaseCommitID: oldBaseCommitID,
				NewBaseCommitID: newBaseCommitID,
				ChangesetID:     state.CurrentChangesetID,
				PatchsetID:      patchset.Id,
				Conflicts:       plan.Conflicts,
			}
		} else {
			conflictUpdate = &wsmeta.ConflictState{}
		}
	} else if len(plan.Conflicts) == 0 {
		conflictUpdate = &wsmeta.ConflictState{}
	}

	if !needsRegen {
		if err := SyncLazyWorkspace(deps, callCtx, repo, cache, lazy, newManifest, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false); err != nil {
			return err
		}
	}

	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	if err := deps.commitWorkspaceBase(app, ws, state, remoteSnapshot, conflictUpdate); err != nil {
		return err
	}
	output.AncestorAgentGuides = worktree.HydrateAncestorAgentGuides(callCtx, repo, lazy.Root, newBaseCommitID, ws.IncludedPaths)
	if len(advisoryDirtyPaths) > 0 {
		output.OverlapWarnings = deps.collectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			sliceRef,
			advisoryDirtyPaths,
			ExcludeChangesetIDsFromStack(state.CurrentChangesetID, nil),
		)
	}
	return WriteSyncOutput(app, opts, oldBaseCommitID, newBaseCommitID, output)
}

// BuildLazySyncPlan computes the exact worktree.SyncPlan for a lazy workspace
// by comparing oldManifest, newManifest, and the k local edits directly,
// allocating and sorting only the changed paths (Delta + k) rather than all N
// paths in the slice.
func BuildLazySyncPlan(
	ws wsmeta.Config,
	oldBaseCommitID, newBaseCommitID string,
	oldManifest, newManifest *lazyfs.Manifest,
	reported worktree.Edits,
) (worktree.SyncPlan, wsmeta.BaseSnapshot, map[string]worktree.WorkingFile, map[string]worktree.RemoteFile, error) {
	localEditByPath := make(map[string]*corev1.FileEdit, len(reported.Edits))
	for _, edit := range reported.Edits {
		localEditByPath[edit.Path] = edit
	}
	affectedSet := map[string]struct{}{}
	oldManifest.Files(func(oldEntry lazyfs.BaseEntry) {
		newEntry, newOK := newManifest.Lookup(oldEntry.Path)
		if newOK && newEntry.Kind == lazyfs.KindDir {
			newOK = false
		}
		remoteChanged := !newOK || oldEntry.ContentHash != newEntry.ContentHash || worktree.NormalizedSnapshotMode(oldEntry.Mode) != worktree.NormalizedSnapshotMode(newEntry.Mode)
		_, localChanged := localEditByPath[oldEntry.Path]
		if remoteChanged || localChanged {
			affectedSet[oldEntry.Path] = struct{}{}
		}
	})
	newManifest.Files(func(newEntry lazyfs.BaseEntry) {
		if oldEntry, oldOK := oldManifest.Lookup(newEntry.Path); !oldOK || oldEntry.Kind == lazyfs.KindDir {
			affectedSet[newEntry.Path] = struct{}{}
		}
	})
	for p := range localEditByPath {
		affectedSet[p] = struct{}{}
	}
	affectedPaths := make([]string, 0, len(affectedSet))
	for p := range affectedSet {
		affectedPaths = append(affectedPaths, p)
	}
	sort.Strings(affectedPaths)

	sparseBase := wsmeta.BaseSnapshot{
		CommitID: oldBaseCommitID,
		Files:    make(map[string]wsmeta.BaseSnapshotFile, len(affectedPaths)),
	}
	sparseCurrent := make(map[string]worktree.WorkingFile, len(affectedPaths))
	sparseRemote := make(map[string]worktree.RemoteFile, len(affectedPaths))
	var plan worktree.SyncPlan

	for _, p := range affectedPaths {
		var (
			baseFile   wsmeta.BaseSnapshotFile
			baseOK     bool
			localFile  worktree.WorkingFile
			localOK    bool
			remoteFile worktree.RemoteFile
			remoteOK   bool
		)
		if oldEntry, ok := oldManifest.Lookup(p); ok && oldEntry.Kind != lazyfs.KindDir {
			baseOK = true
			baseFile = wsmeta.BaseSnapshotFile{
				Path:        oldEntry.Path,
				RelPath:     strings.TrimPrefix(oldEntry.Path, "/"),
				ContentHash: oldEntry.ContentHash,
				Mode:        oldEntry.Mode,
				Size:        oldEntry.Size,
			}
			sparseBase.Files[p] = baseFile
		}
		if newEntry, ok := newManifest.Lookup(p); ok && newEntry.Kind != lazyfs.KindDir {
			rel, err := worktree.RelPath(ws, newEntry.Path)
			if err != nil {
				return worktree.SyncPlan{}, wsmeta.BaseSnapshot{}, nil, nil, err
			}
			remoteOK = true
			remoteFile = worktree.RemoteFile{
				BaseSnapshotFile: wsmeta.BaseSnapshotFile{
					Path:        newEntry.Path,
					RelPath:     rel,
					ContentHash: newEntry.ContentHash,
					Mode:        worktree.NormalizedSnapshotMode(newEntry.Mode),
					Size:        newEntry.Size,
				},
			}
			sparseRemote[p] = remoteFile
		}
		if edit, edited := localEditByPath[p]; edited {
			if edit.Op != "delete" {
				localOK = true
				localFile = reported.Files[p]
				sparseCurrent[p] = localFile
			}
		} else if baseOK {
			localOK = true
			localFile = worktree.WorkingFile{BaseSnapshotFile: baseFile}
			sparseCurrent[p] = localFile
		}

		localSnapshot := localFile.BaseSnapshotFile
		remoteSnapshot := remoteFile.BaseSnapshotFile
		localChanged := !worktree.SameSnapshotFile(baseFile, baseOK, localSnapshot, localOK)
		remoteChanged := !worktree.SameSnapshotFile(baseFile, baseOK, remoteSnapshot, remoteOK)
		switch {
		case !localChanged && remoteChanged:
			plan.UpdatedPaths = append(plan.UpdatedPaths, p)
			if remoteOK {
				plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
			} else {
				plan.RemoteDeletes = append(plan.RemoteDeletes, p)
			}
		case localChanged && remoteChanged:
			if worktree.SameSnapshotFile(localSnapshot, localOK, remoteSnapshot, remoteOK) {
				plan.UpdatedPaths = append(plan.UpdatedPaths, p)
				continue
			}
			plan.LocalPaths = append(plan.LocalPaths, p)
			plan.Conflicts = append(plan.Conflicts, worktree.NewConflict(oldBaseCommitID, newBaseCommitID, p, baseFile, baseOK, localSnapshot, localOK, remoteSnapshot, remoteOK))
		case localChanged:
			plan.LocalPaths = append(plan.LocalPaths, p)
		}
	}

	// Populate any .gitslice/merge.yaml files from newManifest that could govern
	// conflicted paths so ApplyMatchedSyncMergeRule finds them in sparseRemote.
	for _, c := range plan.Conflicts {
		for _, cfgPath := range mergerules.ConfigPaths(c.Path) {
			if _, ok := sparseRemote[cfgPath]; ok {
				continue
			}
			if entry, ok := newManifest.Lookup(cfgPath); ok && entry.Kind == lazyfs.KindFile {
				if rel, err := worktree.RelPath(ws, entry.Path); err == nil {
					sparseRemote[cfgPath] = worktree.RemoteFile{
						BaseSnapshotFile: wsmeta.BaseSnapshotFile{
							Path:        entry.Path,
							RelPath:     rel,
							ContentHash: entry.ContentHash,
							Mode:        worktree.NormalizedSnapshotMode(entry.Mode),
							Size:        entry.Size,
						},
					}
				}
			}
		}
	}
	return plan, sparseBase, sparseCurrent, sparseRemote, nil
}

func preloadLazyManifestEditDirs(
	ctx context.Context,
	oldManifest, newManifest *lazyfs.Manifest,
	rawEdits []lazyfs.Edit,
	reportedEdits []*corev1.FileEdit,
) error {
	dirs := map[string]struct{}{}
	addDir := func(p string) {
		if p == "" || p == "/" {
			return
		}
		d := path.Dir(p)
		if d != "" && d != "." {
			dirs[d] = struct{}{}
		}
	}
	for _, edit := range rawEdits {
		addDir(edit.Path)
	}
	for _, edit := range reportedEdits {
		if edit == nil {
			continue
		}
		addDir(edit.GetPath())
		addDir(edit.GetOldPath())
	}
	if len(dirs) == 0 {
		return nil
	}
	sortedDirs := make([]string, 0, len(dirs))
	for d := range dirs {
		sortedDirs = append(sortedDirs, d)
	}
	sort.Strings(sortedDirs)
	for _, m := range []*lazyfs.Manifest{oldManifest, newManifest} {
		if m == nil {
			continue
		}
		for _, d := range sortedDirs {
			if err := m.LoadDir(ctx, d); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, lazyfs.ErrNotDir) {
				return err
			}
		}
	}
	return nil
}
