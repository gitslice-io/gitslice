package workspace

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// runWorkspaceSyncWithDriver executes a full workspace sync using driver
// (used for eager checkouts and for lazy workspaces with active stacks or
// mismatched base commits).
func runWorkspaceSyncWithDriver(
	app clibase.App,
	deps Deps,
	ctx, callCtx context.Context,
	opts clibase.Options,
	conn *grpc.ClientConn,
	cfg wsmeta.UserConfig,
	repo corev1.RepositoryServiceClient,
	ws wsmeta.Config,
	state wsmeta.State,
	base wsmeta.BaseSnapshot,
	oldBaseCommitID, newBaseCommitID, mergeStrategy string,
	noRegenerate bool,
	root string,
	driver SyncDriver,
) error {
	current, err := driver.WorkingFiles(ctx, conn, cfg, ws, base)
	if err != nil {
		return err
	}

	host := deps.worktreeHost(app)
	localDirtyPaths := worktree.ChangedPathsFromSnapshot(base, current)
	advisoryDirtyPaths := append([]string(nil), localDirtyPaths...)
	// No-op fast path: when oldBaseCommitID already equals newBaseCommitID and
	// there is no active stack, nothing changed upstream — skip
	// RemoteWorkspaceFiles and avoid rewriting .gs/base_snapshot.bin.
	if oldBaseCommitID != "" && oldBaseCommitID == newBaseCommitID && state.ActiveStackID == "" {
		_, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if hasConflicts || state.BaseCommitID != newBaseCommitID || ws.BaseCommitID != newBaseCommitID {
			state.BaseCommitID = newBaseCommitID
			ws.BaseCommitID = newBaseCommitID
			var conflictClear *wsmeta.ConflictState
			if hasConflicts {
				conflictClear = &wsmeta.ConflictState{}
			}
			if err := deps.commitWorkspaceMetadataOnly(app, ws, state, conflictClear); err != nil {
				return err
			}
		}
		output := SyncOutput{
			Workspace:            ws.Account + ":" + ws.Slice,
			PreviousBaseCommitID: oldBaseCommitID,
			NewBaseCommitID:      newBaseCommitID,
			Status:               "up_to_date",
			LocalPaths:           localDirtyPaths,
			LocalPathCount:       len(localDirtyPaths),
			MergeStrategy:        mergeStrategy,
		}
		if len(advisoryDirtyPaths) > 0 {
			sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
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
	planBase := base
	landedStack := false
	var activeStack *corev1.ChangesetStack
	var landedChangesetID, landedStackID string
	if state.ActiveStackID != "" {
		activeStack, err = corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		landed, err := StackLanded(callCtx, corev1.NewChangesetServiceClient(conn), activeStack, state.CurrentChangesetID)
		if err != nil {
			return err
		}
		activeSnapshot, err := SyncStackPreSnapshot(app, deps, ctx, conn, cfg, ws, base, activeStack, state.CurrentChangesetID, landed)
		if err != nil {
			return err
		}
		activeEdits, _, err := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, activeSnapshot, false)
		if err != nil {
			return err
		}
		if changed := ChangedPathsFromEdits(activeEdits); len(changed) > 0 {
			return clibase.UserError(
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
			landedCurrent := worktree.WorkingFilesFromSnapshot(activeSnapshot)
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
			current = worktree.WorkingFilesFromSnapshot(base)
			localDirtyPaths = nil
		}
	}
	changesetClient := corev1.NewChangesetServiceClient(conn)
	var activeChangeset *corev1.Changeset
	if activeStack == nil {
		activeChangeset, err = activeWorkspaceChangeset(callCtx, changesetClient, state)
		if err != nil {
			return err
		}
	}
	// Uncommitted edits with no changeset to hold them are merged with the
	// new head in place, as long as every file merges cleanly: conflicts are
	// recorded on a changeset, so those need gs create first.
	uncommitted := len(localDirtyPaths) > 0 && activeChangeset == nil
	cache, err := deps.objectCache(app)
	if err != nil {
		return err
	}
	remoteFiles, err := driver.RemoteFiles(ctx, callCtx, conn, cfg, repo, ws, newBaseCommitID)
	if err != nil {
		return err
	}
	plan := BuildSyncPlan(oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles)
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := PrefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, planBase, remoteFiles, plan, driver.IsLazy()); err != nil {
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

	remoteSnapshot := wsmeta.BaseSnapshot{CommitID: newBaseCommitID, Files: worktree.RemoteBaseSnapshotFiles(remoteFiles)}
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
			backupDir, err := driver.BackupUncommitted(localDirtyPaths)
			if err != nil {
				return err
			}
			output.BackupDir = backupDir
		}
		if err := driver.ApplySyncPlan(ctx, callCtx, repo, cache, ws, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, false, landedStack); err != nil {
			return err
		}
		regenerated, err := worktree.RunSyncRegenerators(ctx, ws, root, plan.RegenerateTargets, &plan)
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
	var conflictUpdate *wsmeta.ConflictState
	if activeChangeset != nil && (oldBaseCommitID != newBaseCommitID || len(plan.Conflicts) > 0) {
		conflictRoot := ""
		if !driver.IsLazy() {
			conflictRoot = root
		}
		edits, err := BuildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, remoteSnapshot, plan)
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

	nextOpenStackID, stackNeedsAdvance := NextOpenStackChangesetForSync(activeStack, state.CurrentChangesetID)
	if activeStack != nil && (oldBaseCommitID != newBaseCommitID || stackNeedsAdvance) && len(plan.Conflicts) == 0 {
		stackClient := corev1.NewChangesetStackServiceClient(conn)
		if err := PromoteOpenChildrenOfSubmittedParents(callCtx, stackClient, activeStack); err != nil {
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
			if patchset := worktree.CurrentPatchset(cs); patchset != nil {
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
					output.Conflicts = append(output.Conflicts, worktree.ConflictsFromProto(patchset.GetConflicts())...)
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
			conflictUpdate = &wsmeta.ConflictState{
				OldBaseCommitID: oldBaseCommitID,
				NewBaseCommitID: newBaseCommitID,
				ChangesetID:     firstConflict.Id,
				PatchsetID:      firstConflictPatchset.Id,
				Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
			}
		}
		activeStack, err = stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if err != nil {
			return err
		}
		if err := driver.ApplyStackSnapshot(ctx, conn, cfg, ws, activeStack, &state, newBaseCommitID, remoteSnapshot); err != nil {
			return err
		}
		if conflictUpdate != nil && len(conflictUpdate.Conflicts) > 0 {
			if err := worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, conflictUpdate.Conflicts); err != nil {
				return err
			}
		}
	} else if !needsRegen {
		if uncommitted {
			backupDir, err := driver.BackupUncommitted(localDirtyPaths)
			if err != nil {
				return err
			}
			output.BackupDir = backupDir
		}
		if err := driver.ApplySyncPlan(ctx, callCtx, repo, cache, ws, oldBaseCommitID, newBaseCommitID, planBase, current, remoteFiles, plan, activeStack != nil, landedStack); err != nil {
			return err
		}
	}

	// Commit .gs/{slice.json,base_snapshot.json,state.json,conflicts.json}
	// atomically right after disk/mountd advances to newBaseCommitID.
	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	if lazyDriver, ok := driver.(*lazySyncDriver); ok && lazyDriver.lazy != nil && mountd.IsLazyManifest(lazyDriver.newManifest) {
		if err := deps.commitWorkspaceMetadataOnly(app, ws, state, conflictUpdate); err != nil {
			return err
		}
	} else if err := deps.commitWorkspaceBase(app, ws, state, remoteSnapshot, conflictUpdate); err != nil {
		return err
	}
	output.AncestorAgentGuides = worktree.HydrateAncestorAgentGuides(callCtx, repo, root, newBaseCommitID, ws.IncludedPaths)

	if len(advisoryDirtyPaths) > 0 {
		output.OverlapWarnings = deps.collectPathOverlapWarnings(
			ctx,
			conn,
			cfg,
			sliceRef,
			advisoryDirtyPaths,
			ExcludeChangesetIDsFromStack(state.CurrentChangesetID, activeStack),
		)
	}
	return WriteSyncOutput(app, opts, oldBaseCommitID, newBaseCommitID, output)
}
