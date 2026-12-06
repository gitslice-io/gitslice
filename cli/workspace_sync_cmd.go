package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type workspaceSyncOutput struct {
	Workspace            string              `json:"workspace"`
	PreviousBaseCommitID string              `json:"previous_base_commit_id"`
	NewBaseCommitID      string              `json:"new_base_commit_id"`
	Status               string              `json:"status"`
	UpdatedPathCount     int                 `json:"updated_path_count"`
	UpdatedPaths         []string            `json:"updated_paths"`
	LocalPathCount       int                 `json:"local_path_count"`
	LocalPaths           []string            `json:"local_paths"`
	MergedPathCount      int                 `json:"merged_path_count"`
	MergedPaths          []string            `json:"merged_paths"`
	ConflictCount        int                 `json:"conflict_count"`
	ConflictPaths        []string            `json:"conflict_paths"`
	Conflicts            []WorkspaceConflict `json:"conflicts,omitempty"`
	MergeStrategy        string              `json:"merge_strategy"`
	ChangesetID          string              `json:"changeset_id,omitempty"`
	PatchsetID           string              `json:"patchset_id,omitempty"`
	PatchsetNumber       int64               `json:"patchset_number,omitempty"`
	RestackedChangesets  []string            `json:"updated_changesets,omitempty"`
	LandedChangesetID    string              `json:"landed_changeset_id,omitempty"`
	LandedStackID        string              `json:"landed_stack_id,omitempty"`
	// BackupDir holds copies of the uncommitted edits a sync merged into,
	// taken before it changed them (a checkout with no changeset).
	BackupDir           string                 `json:"backup_dir,omitempty"`
	RegeneratedPaths    []string               `json:"regenerated_paths,omitempty"`
	RecheckPaths        []string               `json:"recheck_paths,omitempty"`
	RecheckChecks       []string               `json:"recheck_checks,omitempty"`
	OverlapWarnings     []overlapWarningOutput `json:"overlap_warnings,omitempty"`
	AncestorAgentGuides []AncestorAgentGuide   `json:"ancestor_agent_guides,omitempty"`
}

type workspaceSyncOptions struct {
	MergeStrategy string
	NoRegenerate  bool
}

const (
	defaultWorkspaceSyncMergeStrategy = "line"
	workspaceSyncMergeLine            = "line"
	workspaceSyncMergeManual          = "manual"
	workspaceSyncMergeOurs            = "ours"
	workspaceSyncMergeTheirs          = "theirs"

	blobStreamThresholdBytes = int64(4 << 20)
	blobStreamChunkBytes     = 1 << 20
)

func (r Runner) runWorkspaceSync(ctx context.Context, opts commandOptions, rawMergeStrategy string) error {
	return r.runWorkspaceSyncWithOptions(ctx, opts, workspaceSyncOptions{MergeStrategy: rawMergeStrategy})
}

func (r Runner) runWorkspaceSyncWithOptions(ctx context.Context, opts commandOptions, syncOpts workspaceSyncOptions) error {
	mergeStrategy, err := normalizeWorkspaceSyncMergeStrategy(syncOpts.MergeStrategy)
	if err != nil {
		return err
	}
	cfg, err := r.readUserConfig()
	if err != nil {
		return err
	}
	lazy, err := r.currentLazyWorkspace()
	if err != nil {
		return err
	}
	if lazy != nil {
		return r.runLazyWorkspaceSync(ctx, opts, cfg, mergeStrategy, syncOpts.NoRegenerate, lazy)
	}
	metaStore, err := r.openWorkspaceMetadataStore()
	if err != nil {
		return err
	}
	ws, state, base := metaStore.Config, metaStore.State, metaStore.Snapshot
	oldBaseCommitID := firstNonEmpty(state.BaseCommitID, base.CommitID, ws.BaseCommitID)
	if oldBaseCommitID == "" {
		return userError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account:slice> again.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{RefName: model.DefaultTargetRef})
	if err != nil {
		return err
	}
	newBaseCommitID := ref.CommitId

	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	driver, err := r.newWorkspaceSyncDriver(root)
	if err != nil {
		return err
	}
	return r.runWorkspaceSyncWithDriver(ctx, callCtx, opts, conn, cfg, repo, metaStore, ws, state, base, oldBaseCommitID, newBaseCommitID, mergeStrategy, syncOpts.NoRegenerate, root, driver)
}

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

func (r Runner) runLazyWorkspaceSync(ctx context.Context, opts commandOptions, cfg UserConfig, mergeStrategy string, noRegenerate bool, lazy *lazyWorkspace) error {
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		return err
	}
	state, err := r.readWorkspaceState()
	if err != nil {
		return err
	}
	oldBaseCommitID := firstNonEmpty(state.BaseCommitID, ws.BaseCommitID, lazy.baseCommit())
	var loadedBase *BaseSnapshot
	if oldBaseCommitID == "" {
		snap, err := r.readBaseSnapshot()
		if err != nil {
			return err
		}
		loadedBase = &snap
		oldBaseCommitID = snap.CommitID
	}
	if oldBaseCommitID == "" {
		return userError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account:slice> again.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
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
		lazy.baseCommit() == newBaseCommitID &&
		ws.DefinitionHash == lazy.rec.DefinitionHash &&
		sameStringSlice(ws.IncludedPaths, lazy.rec.IncludedPaths) {
		_, hasConflicts, err := r.readWorkspaceConflictState()
		if err != nil {
			return err
		}
		if !hasConflicts {
			editsSnap, err := lazy.fetchEditsSnapshot()
			if err != nil {
				return err
			}
			reported, err := editsSnap.reportedEdits(ctx, lazy, ws)
			if err != nil {
				return err
			}
			localDirtyPaths := changedPathsFromEdits(reported.edits)
			output := workspaceSyncOutput{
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
				output.OverlapWarnings = r.collectPathOverlapWarnings(
					ctx,
					conn,
					cfg,
					sliceRef,
					localDirtyPaths,
					excludeChangesetIDsFromStack(state.CurrentChangesetID, nil),
				)
			}
			return r.writeWorkspaceSyncOutput(opts, oldBaseCommitID, newBaseCommitID, output)
		}
	}

	// Moving (or conflict-clearing) non-stack lazy sync fast path: uses a single
	// "edits" IPC, avoids reading .gs/base_snapshot.json, and diffs manifests
	// directly without N-entry workingFiles/remoteFiles clones or O(N log N)
	// full-tree path sorts.
	if state.ActiveStackID == "" && oldBaseCommitID == lazy.baseCommit() {
		return r.runLazyMovingSync(ctx, callCtx, opts, conn, cfg, repo, ws, state, lazy, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate)
	}

	// Stack or mismatched-base fallback: reuse already-dialed connection,
	// ref commit, and (when aligned) manifest instead of reading base_snapshot.json.
	var base BaseSnapshot
	if loadedBase != nil {
		base = *loadedBase
	} else if oldBaseCommitID == lazy.baseCommit() {
		var oldManifest *lazyfs.Manifest
		if lazy.isLazyTree() {
			oldManifest, err = r.lazyListingAt(ctx, conn, cfg, lazy, oldBaseCommitID)
		} else {
			oldManifest, err = lazy.baseManifest()
		}
		if err != nil {
			return err
		}
		base = manifestSnapshot(oldManifest)
	} else {
		base, err = r.readBaseSnapshot()
		if err != nil {
			return err
		}
	}
	metaStore := &WorkspaceMetadataStore{r: r, Config: ws, State: state, Snapshot: base}
	driver := &lazyWorkspaceSyncDriver{r: r, lazy: lazy}
	return r.runWorkspaceSyncWithDriver(ctx, callCtx, opts, conn, cfg, repo, metaStore, ws, state, base, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate, lazy.root, driver)
}

func (r Runner) runLazyMovingSync(
	ctx, callCtx context.Context,
	opts commandOptions,
	conn *grpc.ClientConn,
	cfg UserConfig,
	repo corev1.RepositoryServiceClient,
	ws WorkspaceConfig,
	state WorkspaceState,
	lazy *lazyWorkspace,
	oldBaseCommitID, newBaseCommitID, mergeStrategy string,
	noRegenerate bool,
) error {
	editsSnap, err := lazy.fetchEditsSnapshot()
	if err != nil {
		return err
	}
	reported, err := editsSnap.reportedEdits(ctx, lazy, ws)
	if err != nil {
		return err
	}
	// Cache the single "edits" IPC result on lazy so rebaseLazyWorkspace reuses
	// it for both autoCheckpoint and NeedsMerge checks without extra IPCs.
	lazy.editsCache = editsSnap
	defer func() { lazy.editsCache = nil }()

	var oldManifest *lazyfs.Manifest
	if lazy.isLazyTree() {
		oldManifest, err = r.lazyListingAt(ctx, conn, cfg, lazy, oldBaseCommitID)
	} else {
		oldManifest, err = lazy.baseManifest()
	}
	if err != nil {
		return err
	}
	localDirtyPaths := changedPathsFromEdits(reported.edits)
	advisoryDirtyPaths := append([]string(nil), localDirtyPaths...)

	changesetClient := corev1.NewChangesetServiceClient(conn)
	activeChangeset, err := r.activeWorkspaceChangeset(callCtx, changesetClient, state)
	if err != nil {
		return err
	}
	uncommitted := len(localDirtyPaths) > 0 && activeChangeset == nil
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	newManifest, err := r.lazyListingAt(ctx, conn, cfg, lazy, newBaseCommitID)
	if err != nil {
		return err
	}
	if lazy.isLazyTree() {
		if err := preloadLazyManifestEditDirs(callCtx, oldManifest, newManifest, editsSnap.raw, reported.edits); err != nil {
			return err
		}
	}
	plan, planBase, current, remoteFiles, err := buildLazyWorkspaceSyncPlan(ws, oldBaseCommitID, newBaseCommitID, oldManifest, newManifest, *reported)
	if err != nil {
		return err
	}
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := prefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, true); err != nil {
		return err
	}
	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate, planBase, current, remoteFiles, &plan); err != nil {
		return err
	}
	if uncommitted && len(plan.Conflicts) > 0 {
		paths := workspaceConflictPaths(plan.Conflicts)
		return userError(
			"sync_needs_changeset",
			fmt.Sprintf("the latest commit conflicts with %d of your uncommitted edits (%s); nothing was changed", len(paths), strings.Join(paths, ", ")),
			"Run gs create --message <title> first, then run gs sync again: the conflicts are then recorded on the changeset.",
		)
	}

	output := workspaceSyncOutput{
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
		ConflictPaths:        workspaceConflictPaths(plan.Conflicts),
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
		if err := r.syncLazyWorkspace(callCtx, repo, cache, lazy, newManifest, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false); err != nil {
			return err
		}
		regenerated, err := r.runSyncRegenerators(ctx, ws, lazy.root, plan.RegenerateTargets, &plan)
		if err != nil {
			return err
		}
		output.RegeneratedPaths = regenerated
		output.MergedPaths = plan.MergedPaths
		output.MergedPathCount = len(plan.MergedPaths)
		output.LocalPaths = plan.LocalPaths
		output.LocalPathCount = len(plan.LocalPaths)
	}

	var conflictUpdate *WorkspaceConflictState
	if activeChangeset != nil && (oldBaseCommitID != newBaseCommitID || len(plan.Conflicts) > 0) {
		edits, err := r.buildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, "", oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
		if err != nil {
			return err
		}
		patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
			ChangesetId:               state.CurrentChangesetID,
			ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
			BaseCommitId:              newBaseCommitID,
			FileEdits:                 edits,
			Conflicts:                 workspaceConflictsToProto(plan.Conflicts),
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
			conflictUpdate = &WorkspaceConflictState{
				OldBaseCommitID: oldBaseCommitID,
				NewBaseCommitID: newBaseCommitID,
				ChangesetID:     state.CurrentChangesetID,
				PatchsetID:      patchset.Id,
				Conflicts:       plan.Conflicts,
			}
		} else {
			conflictUpdate = &WorkspaceConflictState{}
		}
	} else if len(plan.Conflicts) == 0 {
		conflictUpdate = &WorkspaceConflictState{}
	}

	if !needsRegen {
		if err := r.syncLazyWorkspace(callCtx, repo, cache, lazy, newManifest, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false); err != nil {
			return err
		}
	}

	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	metaStore := &WorkspaceMetadataStore{r: r}
	if err := metaStore.CommitBase(ws, state, remoteSnapshot, conflictUpdate); err != nil {
		return err
	}
	output.AncestorAgentGuides = r.hydrateAncestorAgentGuides(callCtx, repo, lazy.root, newBaseCommitID, ws.IncludedPaths)
	if len(advisoryDirtyPaths) > 0 {
		output.OverlapWarnings = r.collectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			sliceRef,
			advisoryDirtyPaths,
			excludeChangesetIDsFromStack(state.CurrentChangesetID, nil),
		)
	}
	return r.writeWorkspaceSyncOutput(opts, oldBaseCommitID, newBaseCommitID, output)
}

// buildLazyWorkspaceSyncPlan computes the exact workspaceSyncPlan for a lazy
// workspace by comparing oldManifest, newManifest, and the k local edits
// directly, allocating and sorting only the changed paths (Delta + k) rather
// than all N paths in the slice.
func buildLazyWorkspaceSyncPlan(
	ws WorkspaceConfig,
	oldBaseCommitID, newBaseCommitID string,
	oldManifest, newManifest *lazyfs.Manifest,
	reported workspaceEdits,
) (workspaceSyncPlan, BaseSnapshot, map[string]workingFile, map[string]remoteWorkspaceFile, error) {
	localEditByPath := make(map[string]*corev1.FileEdit, len(reported.edits))
	for _, edit := range reported.edits {
		localEditByPath[edit.Path] = edit
	}
	affectedSet := map[string]struct{}{}
	oldManifest.Files(func(oldEntry lazyfs.BaseEntry) {
		newEntry, newOK := newManifest.Lookup(oldEntry.Path)
		if newOK && newEntry.Kind == lazyfs.KindDir {
			newOK = false
		}
		remoteChanged := !newOK || oldEntry.ContentHash != newEntry.ContentHash || normalizedSnapshotMode(oldEntry.Mode) != normalizedSnapshotMode(newEntry.Mode)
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

	sparseBase := BaseSnapshot{
		CommitID: oldBaseCommitID,
		Files:    make(map[string]BaseSnapshotFile, len(affectedPaths)),
	}
	sparseCurrent := make(map[string]workingFile, len(affectedPaths))
	sparseRemote := make(map[string]remoteWorkspaceFile, len(affectedPaths))
	var plan workspaceSyncPlan

	for _, p := range affectedPaths {
		var (
			baseFile   BaseSnapshotFile
			baseOK     bool
			localFile  workingFile
			localOK    bool
			remoteFile remoteWorkspaceFile
			remoteOK   bool
		)
		if oldEntry, ok := oldManifest.Lookup(p); ok && oldEntry.Kind != lazyfs.KindDir {
			baseOK = true
			baseFile = BaseSnapshotFile{
				Path:        oldEntry.Path,
				RelPath:     strings.TrimPrefix(oldEntry.Path, "/"),
				ContentHash: oldEntry.ContentHash,
				Mode:        oldEntry.Mode,
				Size:        oldEntry.Size,
			}
			sparseBase.Files[p] = baseFile
		}
		if newEntry, ok := newManifest.Lookup(p); ok && newEntry.Kind != lazyfs.KindDir {
			rel, err := workspaceRelPath(ws, newEntry.Path)
			if err != nil {
				return workspaceSyncPlan{}, BaseSnapshot{}, nil, nil, err
			}
			remoteOK = true
			remoteFile = remoteWorkspaceFile{
				BaseSnapshotFile: BaseSnapshotFile{
					Path:        newEntry.Path,
					RelPath:     rel,
					ContentHash: newEntry.ContentHash,
					Mode:        normalizedSnapshotMode(newEntry.Mode),
					Size:        newEntry.Size,
				},
			}
			sparseRemote[p] = remoteFile
		}
		if edit, edited := localEditByPath[p]; edited {
			if edit.Op != "delete" {
				localOK = true
				localFile = reported.files[p]
				sparseCurrent[p] = localFile
			}
		} else if baseOK {
			localOK = true
			localFile = workingFile{BaseSnapshotFile: baseFile}
			sparseCurrent[p] = localFile
		}

		localSnapshot := localFile.BaseSnapshotFile
		remoteSnapshot := remoteFile.BaseSnapshotFile
		localChanged := !sameSnapshotFile(baseFile, baseOK, localSnapshot, localOK)
		remoteChanged := !sameSnapshotFile(baseFile, baseOK, remoteSnapshot, remoteOK)
		switch {
		case !localChanged && remoteChanged:
			plan.UpdatedPaths = append(plan.UpdatedPaths, p)
			if remoteOK {
				plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
			} else {
				plan.RemoteDeletes = append(plan.RemoteDeletes, p)
			}
		case localChanged && remoteChanged:
			if sameSnapshotFile(localSnapshot, localOK, remoteSnapshot, remoteOK) {
				plan.UpdatedPaths = append(plan.UpdatedPaths, p)
				continue
			}
			plan.LocalPaths = append(plan.LocalPaths, p)
			plan.Conflicts = append(plan.Conflicts, workspaceConflict(oldBaseCommitID, newBaseCommitID, p, baseFile, baseOK, localSnapshot, localOK, remoteSnapshot, remoteOK))
		case localChanged:
			plan.LocalPaths = append(plan.LocalPaths, p)
		}
	}

	// Populate any .gitslice/merge.yaml files from newManifest that could govern
	// conflicted paths so applySyncMergeRule finds them in sparseRemote.
	for _, c := range plan.Conflicts {
		for _, cfgPath := range mergerules.ConfigPaths(c.Path) {
			if _, ok := sparseRemote[cfgPath]; ok {
				continue
			}
			if entry, ok := newManifest.Lookup(cfgPath); ok && entry.Kind == lazyfs.KindFile {
				if rel, err := workspaceRelPath(ws, entry.Path); err == nil {
					sparseRemote[cfgPath] = remoteWorkspaceFile{
						BaseSnapshotFile: BaseSnapshotFile{
							Path:        entry.Path,
							RelPath:     rel,
							ContentHash: entry.ContentHash,
							Mode:        normalizedSnapshotMode(entry.Mode),
							Size:        entry.Size,
						},
					}
				}
			}
		}
	}
	return plan, sparseBase, sparseCurrent, sparseRemote, nil
}

func (r Runner) runWorkspaceSyncWithDriver(
	ctx, callCtx context.Context,
	opts commandOptions,
	conn *grpc.ClientConn,
	cfg UserConfig,
	repo corev1.RepositoryServiceClient,
	metaStore *WorkspaceMetadataStore,
	ws WorkspaceConfig,
	state WorkspaceState,
	base BaseSnapshot,
	oldBaseCommitID, newBaseCommitID, mergeStrategy string,
	noRegenerate bool,
	root string,
	driver workspaceSyncDriver,
) error {
	current, err := driver.workingFiles(ctx, conn, cfg, ws, base)
	if err != nil {
		return err
	}

	localDirtyPaths := changedPathsFromSnapshot(base, current)
	advisoryDirtyPaths := append([]string(nil), localDirtyPaths...)
	planBase := base
	landedStack := false
	var activeStack *corev1.ChangesetStack
	var landedChangesetID, landedStackID string
	if state.ActiveStackID != "" {
		activeStack, err = corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		landed, err := stackLanded(callCtx, corev1.NewChangesetServiceClient(conn), activeStack, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		activeSnapshot, err := r.syncStackPreSnapshot(ctx, conn, cfg, ws, base, activeStack, state.CurrentChangesetID, landed)
		if err != nil {
			return err
		}
		activeEdits, _, err := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, activeSnapshot, false)
		if err != nil {
			return err
		}
		if changed := changedPathsFromEdits(activeEdits); len(changed) > 0 {
			return userError(
				"sync_needs_modify",
				"workspace has local changes not captured in the active changeset",
				"Run gs modify --sync to capture local changes and sync in one patchset (or gs modify then gs sync).",
			)
		}
		if landed {
			// The workspace's changesets are part of the head's history now:
			// reconcile what is actually materialized in the workspace
			// (activeSnapshot) against the new head and forget the closed tree.
			// Comparing against activeSnapshot ensures files added, modified,
			// or deleted by the landed changeset are cleanly removed or
			// restored if main subsequently reverted or modified them.
			activeSnapshot.CommitID = oldBaseCommitID
			planBase = activeSnapshot
			landedCurrent := workingFilesFromSnapshot(activeSnapshot)
			for p, wf := range landedCurrent {
				if realWF, ok := current[p]; ok {
					wf.AbsPath = realWF.AbsPath
					if realWF.RelPath != "" {
						wf.RelPath = realWF.RelPath
					}
					landedCurrent[p] = wf
				}
			}
			current = landedCurrent
			localDirtyPaths = nil
			landedStack = true
			landedChangesetID, landedStackID = state.CurrentChangesetID, state.ActiveStackID
			activeStack = nil
			state.ActiveStackID, state.CurrentChangesetID, state.CurrentPatchsetID = "", "", ""
		} else {
			current = workingFilesFromSnapshot(base)
			localDirtyPaths = nil
		}
	}
	changesetClient := corev1.NewChangesetServiceClient(conn)
	var activeChangeset *corev1.Changeset
	if activeStack == nil {
		activeChangeset, err = r.activeWorkspaceChangeset(callCtx, changesetClient, state)
		if err != nil {
			return err
		}
	}
	// Uncommitted edits with no changeset to hold them are merged with the
	// new head in place, as long as every file merges cleanly: conflicts are
	// recorded on a changeset, so those need gs create first.
	uncommitted := len(localDirtyPaths) > 0 && activeChangeset == nil
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	remoteFiles, err := driver.remoteFiles(ctx, callCtx, conn, cfg, repo, ws, newBaseCommitID)
	if err != nil {
		return err
	}
	plan := buildWorkspaceSyncPlan(oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles)
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := prefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, driver.isLazy()); err != nil {
		return err
	}
	if err := r.applyWorkspaceSyncMergeStrategyWithOptions(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, mergeStrategy, noRegenerate, planBase, current, remoteFiles, &plan); err != nil {
		return err
	}
	if uncommitted && len(plan.Conflicts) > 0 {
		paths := workspaceConflictPaths(plan.Conflicts)
		return userError(
			"sync_needs_changeset",
			fmt.Sprintf("the latest commit conflicts with %d of your uncommitted edits (%s); nothing was changed", len(paths), strings.Join(paths, ", ")),
			"Run gs create --message <title> first, then run gs sync again: the conflicts are then recorded on the changeset.",
		)
	}

	remoteSnapshot := BaseSnapshot{CommitID: newBaseCommitID, Files: remoteBaseSnapshotFiles(remoteFiles)}
	output := workspaceSyncOutput{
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
		ConflictPaths:        workspaceConflictPaths(plan.Conflicts),
		ConflictCount:        len(plan.Conflicts),
		Conflicts:            plan.Conflicts,
		MergeStrategy:        mergeStrategy,
		LandedChangesetID:    landedChangesetID,
		LandedStackID:        landedStackID,
		RecheckPaths:         plan.RecheckPaths,
		RecheckChecks:        plan.RecheckChecks,
	}
	if oldBaseCommitID == newBaseCommitID && len(plan.UpdatedPaths) == 0 && len(plan.Conflicts) == 0 {
		output.Status = "up_to_date"
	}
	if len(plan.Conflicts) > 0 {
		output.Status = "conflicts"
	}

	needsRegen := len(plan.RegenerateTargets) > 0 && len(plan.Conflicts) == 0 && activeStack == nil
	if needsRegen {
		if uncommitted {
			backupDir, err := driver.backupUncommitted(localDirtyPaths)
			if err != nil {
				return err
			}
			output.BackupDir = backupDir
		}
		if err := driver.applySyncPlan(ctx, callCtx, repo, cache, ws, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false, landedStack); err != nil {
			return err
		}
		regenerated, err := r.runSyncRegenerators(ctx, ws, root, plan.RegenerateTargets, &plan)
		if err != nil {
			return err
		}
		output.RegeneratedPaths = regenerated
		output.MergedPaths = plan.MergedPaths
		output.MergedPathCount = len(plan.MergedPaths)
		output.LocalPaths = plan.LocalPaths
		output.LocalPathCount = len(plan.LocalPaths)
	}

	// Execute server-side changeset/stack sync RPCs before mutating the working
	// tree or mountd base so an RPC failure leaves disk, mountd, and .gs/
	// metadata consistently at oldBaseCommitID.
	var conflictUpdate *WorkspaceConflictState
	if activeChangeset != nil && (oldBaseCommitID != newBaseCommitID || len(plan.Conflicts) > 0) {
		conflictRoot := ""
		if !driver.isLazy() {
			conflictRoot = root
		}
		edits, err := r.buildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
		if err != nil {
			return err
		}
		patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
			ChangesetId:               state.CurrentChangesetID,
			ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
			BaseCommitId:              newBaseCommitID,
			FileEdits:                 edits,
			Conflicts:                 workspaceConflictsToProto(plan.Conflicts),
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
			conflictUpdate = &WorkspaceConflictState{
				OldBaseCommitID: oldBaseCommitID,
				NewBaseCommitID: newBaseCommitID,
				ChangesetID:     state.CurrentChangesetID,
				PatchsetID:      patchset.Id,
				Conflicts:       plan.Conflicts,
			}
		} else {
			conflictUpdate = &WorkspaceConflictState{}
		}
	} else if len(plan.Conflicts) == 0 {
		conflictUpdate = &WorkspaceConflictState{}
	}

	nextOpenStackID, stackNeedsAdvance := nextOpenStackChangesetForSync(activeStack, state.CurrentChangesetID)
	if activeStack != nil && (oldBaseCommitID != newBaseCommitID || stackNeedsAdvance) && len(plan.Conflicts) == 0 {
		stackClient := corev1.NewChangesetStackServiceClient(conn)
		if err := promoteOpenChildrenOfSubmittedParents(callCtx, stackClient, activeStack); err != nil {
			return err
		}
		if nextOpenStackID != "" && nextOpenStackID != state.CurrentChangesetID {
			state.CurrentChangesetID = nextOpenStackID
		}
		restacked, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
			StackId:            state.ActiveStackID,
			TargetBaseCommitId: newBaseCommitID,
		})
		if err != nil {
			return err
		}
		var firstConflict *corev1.Changeset
		var firstConflictPatchset *corev1.Patchset
		for _, cs := range restacked.Entries {
			if cs == nil {
				continue
			}
			output.RestackedChangesets = append(output.RestackedChangesets, cs.Id)
			if patchset := currentPatchset(cs); patchset != nil {
				if firstConflict == nil && len(patchset.GetConflicts()) > 0 {
					firstConflict = cs
					firstConflictPatchset = patchset
				}
				for _, conflict := range patchset.GetConflicts() {
					output.ConflictPaths = append(output.ConflictPaths, conflict.GetPath())
					output.ConflictCount++
					output.Status = "conflicts"
				}
				if len(patchset.GetConflicts()) > 0 {
					output.Conflicts = append(output.Conflicts, workspaceConflictsFromProto(patchset.GetConflicts())...)
				}
			}
			if cs.Id == state.CurrentChangesetID {
				state.CurrentPatchsetID = cs.CurrentPatchsetId
			}
		}
		if output.Status == "up_to_date" && (len(output.RestackedChangesets) > 0 || stackNeedsAdvance) {
			output.Status = "synced"
		}
		if firstConflict != nil && firstConflictPatchset != nil {
			state.CurrentChangesetID = firstConflict.Id
			state.CurrentPatchsetID = firstConflictPatchset.Id
			conflictUpdate = &WorkspaceConflictState{
				OldBaseCommitID: oldBaseCommitID,
				NewBaseCommitID: newBaseCommitID,
				ChangesetID:     firstConflict.Id,
				PatchsetID:      firstConflictPatchset.Id,
				Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
			}
		}
		activeStack, err = stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		if err := driver.applyStackSnapshot(ctx, conn, cfg, ws, activeStack, &state, newBaseCommitID, remoteSnapshot); err != nil {
			return err
		}
		if conflictUpdate != nil && len(conflictUpdate.Conflicts) > 0 {
			if err := r.materializeStackRestackConflicts(ctx, conn, cfg, ws, conflictUpdate.Conflicts); err != nil {
				return err
			}
		}
	} else if !needsRegen {
		if uncommitted {
			backupDir, err := driver.backupUncommitted(localDirtyPaths)
			if err != nil {
				return err
			}
			output.BackupDir = backupDir
		}
		if err := driver.applySyncPlan(ctx, callCtx, repo, cache, ws, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, activeStack != nil, landedStack); err != nil {
			return err
		}
	}

	// Commit .gs/{slice.json,base_snapshot.json,state.json,conflicts.json}
	// atomically right after disk/mountd advances to newBaseCommitID.
	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	if err := metaStore.CommitBase(ws, state, remoteSnapshot, conflictUpdate); err != nil {
		return err
	}
	output.AncestorAgentGuides = r.hydrateAncestorAgentGuides(callCtx, repo, root, newBaseCommitID, ws.IncludedPaths)

	if len(advisoryDirtyPaths) > 0 {
		output.OverlapWarnings = r.collectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			sliceRef,
			advisoryDirtyPaths,
			excludeChangesetIDsFromStack(state.CurrentChangesetID, activeStack),
		)
	}
	return r.writeWorkspaceSyncOutput(opts, oldBaseCommitID, newBaseCommitID, output)
}

// buildSyncChangesetEdits computes the post-sync changeset FileEdits against
// remoteSnapshot from the sync plan in memory (caching merged/conflict outputs
// and uploading required blobs) so UpdateChangeset can run before mutating the
// working tree or mountd base.
func (r Runner) buildSyncChangesetEdits(
	callCtx context.Context,
	repo corev1.RepositoryServiceClient,
	blobClient corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	cache *clientcache.ObjectCache,
	conflictRoot string,
	oldBaseCommitID, newBaseCommitID string,
	base BaseSnapshot,
	current map[string]workingFile,
	remoteFiles map[string]remoteWorkspaceFile,
	remoteSnapshot BaseSnapshot,
	plan workspaceSyncPlan,
) ([]*corev1.FileEdit, error) {
	mergedByPath := make(map[string]mergedWorkspaceFile, len(plan.MergedFiles))
	for _, f := range plan.MergedFiles {
		mergedByPath[f.Path] = f
	}
	conflictByPath := make(map[string]WorkspaceConflict, len(plan.Conflicts))
	for _, c := range plan.Conflicts {
		conflictByPath[c.Path] = c
	}
	pathSet := make(map[string]struct{}, len(plan.LocalPaths)+len(plan.MergedFiles)+len(plan.Conflicts))
	for _, p := range plan.LocalPaths {
		pathSet[p] = struct{}{}
	}
	for p := range mergedByPath {
		pathSet[p] = struct{}{}
	}
	for p := range conflictByPath {
		pathSet[p] = struct{}{}
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var edits []*corev1.FileEdit
	uploadFiles := map[string]workingFile{}
	for _, p := range paths {
		var (
			wf     workingFile
			exists bool
		)
		if merged, ok := mergedByPath[p]; ok {
			obj, err := cache.PutBytes(merged.Data)
			if err != nil {
				return nil, err
			}
			mode := normalizedSnapshotMode(merged.Mode)
			if workspace.IsSymlinkMode(mode) {
				mode = 0o100644
			}
			wf = workingFile{
				BaseSnapshotFile: BaseSnapshotFile{
					Path:        p,
					ContentHash: obj.ContentHash,
					Mode:        mode,
					Size:        obj.Size,
				},
			}
			exists = true
		} else if conflict, ok := conflictByPath[p]; ok {
			data, mode, okText, err := r.workspaceConflictContentInRoot(callCtx, repo, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, conflict)
			if err != nil {
				return nil, err
			}
			if okText {
				if workspace.IsSymlinkMode(mode) {
					mode = 0o100644
				}
				obj, err := cache.PutBytes(data)
				if err != nil {
					return nil, err
				}
				wf = workingFile{
					BaseSnapshotFile: BaseSnapshotFile{
						Path:        p,
						ContentHash: obj.ContentHash,
						Mode:        normalizedSnapshotMode(mode),
						Size:        obj.Size,
					},
				}
				exists = true
			} else {
				wf, exists = current[p]
			}
		} else {
			wf, exists = current[p]
		}

		remoteFile, remoteOK := remoteSnapshot.Files[p]
		if sameSnapshotFile(remoteFile, remoteOK, wf.BaseSnapshotFile, exists) {
			continue
		}
		if !exists {
			edits = append(edits, &corev1.FileEdit{Op: "delete", Path: p})
			continue
		}
		mode := normalizedSnapshotMode(wf.Mode)
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			ContentHash: wf.ContentHash,
			Mode:        mode,
		})
		uploadFiles[p] = wf
	}
	sortFileEdits(edits)
	if len(edits) > 0 {
		if _, err := attachBlobIDsFromFilesWithStats(callCtx, blobClient, sliceRef, cache, edits, uploadFiles, defaultUploadConcurrency()); err != nil {
			return nil, err
		}
	}
	return edits, nil
}

func (r Runner) writeWorkspaceSyncOutput(opts commandOptions, oldBaseCommitID, newBaseCommitID string, output workspaceSyncOutput) error {
	if opts.JSONOutput() {
		if output.UpdatedPaths == nil {
			output.UpdatedPaths = []string{}
		}
		if output.LocalPaths == nil {
			output.LocalPaths = []string{}
		}
		if output.MergedPaths == nil {
			output.MergedPaths = []string{}
		}
		if output.ConflictPaths == nil {
			output.ConflictPaths = []string{}
		}
		if err := r.writeJSONOutput(opts, output); err != nil {
			return err
		}
		return syncConflictsError(output.ConflictCount)
	}
	if opts.Quiet {
		if output.Status == "up_to_date" {
			return nil
		}
		return userError("workspace_synced", "workspace sync changed local state", "Run gs status to inspect the workspace.")
	}
	fmt.Fprintf(r.Stdout, "synced %s from %s to %s\n", output.Workspace, shortID(oldBaseCommitID), shortID(newBaseCommitID))
	if output.LandedStackID != "" {
		landed := "dependency tree " + output.LandedStackID
		if output.LandedChangesetID != "" {
			landed = firstNonEmpty(model.ShortChangesetID(output.LandedChangesetID), output.LandedChangesetID)
		}
		fmt.Fprintf(r.Stdout, "%s landed; workspace is now on the latest commit\n", landed)
	}
	if output.UpdatedPathCount > 0 {
		fmt.Fprintf(r.Stdout, "updated %d remote path(s)\n", output.UpdatedPathCount)
	}
	if output.LocalPathCount > 0 {
		fmt.Fprintf(r.Stdout, "preserved %d local path(s)\n", output.LocalPathCount)
	}
	if output.MergedPathCount > 0 {
		fmt.Fprintf(r.Stdout, "merged %d path(s) with %s strategy\n", output.MergedPathCount, output.MergeStrategy)
	}
	if len(output.RegeneratedPaths) > 0 {
		fmt.Fprintf(r.Stdout, "regenerated %d path(s): %s\n", len(output.RegeneratedPaths), strings.Join(output.RegeneratedPaths, ", "))
	}
	if len(output.RecheckPaths) > 0 {
		fmt.Fprintf(r.Stdout, "recheck required for %d merged hot path(s): %s\n", len(output.RecheckPaths), strings.Join(output.RecheckPaths, ", "))
		if len(output.RecheckChecks) > 0 {
			fmt.Fprintf(r.Stdout, "recheck checks: %s\n", strings.Join(output.RecheckChecks, ", "))
		}
	}
	if output.BackupDir != "" {
		fmt.Fprintf(r.Stdout, "your uncommitted edits were copied to %s first\n", output.BackupDir)
	}
	if output.PatchsetID != "" {
		fmt.Fprintf(r.Stdout, "created sync patchset %d for %s\n", output.PatchsetNumber, firstNonEmpty(model.ShortChangesetID(output.ChangesetID), output.ChangesetID))
	}
	if len(output.RestackedChangesets) > 0 {
		fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(output.RestackedChangesets, ", "))
	}
	if output.ConflictCount > 0 {
		classByPath := make(map[string]string, len(output.Conflicts))
		for _, c := range output.Conflicts {
			if c.Path != "" && c.ConflictClass != "" {
				classByPath[c.Path] = c.ConflictClass
			}
		}
		fmt.Fprintf(r.Stdout, "conflicts: %d path(s)\n", output.ConflictCount)
		for _, p := range output.ConflictPaths {
			switch classByPath[p] {
			case "sync_manual", "restack_manual":
				fmt.Fprintf(r.Stdout, "  %s (merge: fail — manual resolution required)\n", p)
			case "sync_regenerate", "restack_regenerate":
				fmt.Fprintf(r.Stdout, "  %s (merge: regenerate — regeneration required)\n", p)
			default:
				fmt.Fprintf(r.Stdout, "  %s\n", p)
			}
		}
	}
	for _, guide := range output.AncestorAgentGuides {
		fmt.Fprintf(r.Stdout, "inherited ancestor agent guide: %s (from %s)\n", guide.LocalPath, guide.SourcePath)
	}
	printOverlapWarnings(r.Stdout, output.OverlapWarnings)
	return syncConflictsError(output.ConflictCount)
}

// syncConflictsError makes a sync that left conflicts fail (exit code 3),
// after its result is printed, so a script or agent that checks the exit
// code does not carry on as if the workspace were ready to submit.
func syncConflictsError(count int) error {
	if count == 0 {
		return nil
	}
	return userError("sync_conflicts", fmt.Sprintf("sync left %d path(s) with conflict markers", count), "Resolve the conflicts, then run gs modify (or gs restack --continue).")
}

func (r Runner) activeWorkspaceChangeset(ctx context.Context, client corev1.ChangesetServiceClient, state WorkspaceState) (*corev1.Changeset, error) {
	if state.CurrentChangesetID == "" {
		return nil, nil
	}
	cs, err := client.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		if grpcstatus.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	if cs.Status == "" || cs.Status == "draft" {
		return cs, nil
	}
	return nil, nil
}

func stackLanded(ctx context.Context, client corev1.ChangesetServiceClient, stack *corev1.ChangesetStack, currentChangesetID string) (bool, error) {
	if stack == nil || len(stack.Entries) == 0 || stack.Status != "closed" {
		return false, nil
	}
	currentChangesetID = strings.TrimSpace(currentChangesetID)
	if currentChangesetID == "" {
		return true, nil
	}
	var current *corev1.Changeset
	for _, entry := range stack.Entries {
		if entry != nil && entry.ChangesetId == currentChangesetID {
			current = entry.Changeset
		}
	}
	if current == nil || current.Status == "" {
		var err error
		current, err = client.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: currentChangesetID})
		switch grpcstatus.Code(err) {
		case codes.OK:
		case codes.NotFound, codes.PermissionDenied:
			return false, nil
		default:
			return false, err
		}
	}
	return current.Status == "submitted", nil
}
