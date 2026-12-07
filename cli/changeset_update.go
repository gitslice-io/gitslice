package cli

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (r Runner) runChangesetUpdate(ctx context.Context, opts commandOptions) error {
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if state.CurrentChangesetID == "" {
		return userError("no_current_changeset", "no current changeset in workspace", "Run gs cs create first.")
	}
	conflictState, hasConflicts, err := r.readWorkspaceConflictState()
	if err != nil {
		return err
	}
	clearConflicts := false
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		unresolved, err := r.unresolvedWorkspaceConflictPaths(ws, conflictState)
		if err != nil {
			return err
		}
		if len(unresolved) > 0 {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs cs update again.")
		}
		clearConflicts = true
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	edits, _, err := r.snapshotEdits(ctx, conn, cfg, ws, true)
	if err != nil {
		return err
	}
	previousPatchsetID := state.CurrentPatchsetID
	patchset, err := corev1.NewChangesetServiceClient(conn).UpdateChangeset(authContext(ctx, cfg), &corev1.UpdateChangesetRequest{
		ChangesetId:               state.CurrentChangesetID,
		ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
		BaseCommitId:              state.BaseCommitID,
		FileEdits:                 edits,
		ConversationId:            ws.ConversationID,
	})
	if err != nil {
		return err
	}
	label := firstNonEmpty(model.ShortChangesetID(state.CurrentChangesetID), state.CurrentChangesetID)
	webURL := webResourceURL("/cs/" + label)
	if previousPatchsetID != "" && patchset.Id == previousPatchsetID {
		if clearConflicts {
			if err := r.clearWorkspaceConflictState(); err != nil {
				return err
			}
		}
		if opts.JSONOutput() {
			return r.writeJSONOutput(opts, changesetOutput{
				ChangesetID:    state.CurrentChangesetID,
				PatchsetID:     patchset.Id,
				PatchsetNumber: patchset.Number,
				WebURL:         webURL,
			})
		}
		if !opts.Quiet {
			fmt.Fprintln(r.Stdout, "no changes since last patchset")
		}
		return nil
	}
	state.CurrentPatchsetID = patchset.Id
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if clearConflicts {
		if err := r.clearWorkspaceConflictState(); err != nil {
			return err
		}
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:    state.CurrentChangesetID,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			WebURL:         webURL,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "updated changeset %s patchset %d\n", label, patchset.Number)
	if webURL != "" {
		fmt.Fprintf(r.Stdout, "view: %s\n", webURL)
	}
	return nil
}

func (r Runner) runStackModify(ctx context.Context, opts commandOptions, message string, noRestack, all bool) error {
	return r.runStackModifyWithVerify(ctx, opts, message, noRestack, all, false)
}

func (r Runner) runStackModifyWithVerify(ctx context.Context, opts commandOptions, message string, noRestack, all, noVerify bool) error {
	_ = all
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := rejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	if state.CurrentChangesetID == "" {
		return userError("no_current_changeset", "no current changeset in workspace", "Run gs create first.")
	}
	conflictState, hasConflicts, err := r.readWorkspaceConflictState()
	if err != nil {
		return err
	}
	clearConflicts := false
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		unresolved, err := r.unresolvedWorkspaceConflictPaths(ws, conflictState)
		if err != nil {
			return err
		}
		if len(unresolved) > 0 {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs modify again.")
		}
		clearConflicts = true
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		return err
	}
	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
		BaseCommitId:              state.BaseCommitID,
	}
	var stack *corev1.ChangesetStack
	if cs.StackId != "" {
		stack, err = corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId})
		if err != nil {
			return err
		}
	}
	if cs.ParentChangesetId != "" {
		parent, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: cs.ParentChangesetId})
		if err != nil {
			return err
		}
		if parent.CurrentPatchsetId == "" {
			return userError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs update-dependents after the parent has a patchset.")
		}
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parent.CurrentPatchsetId
		updateReq.ExpectedParentPatchsetId = parent.CurrentPatchsetId
	}
	var (
		edits       []*corev1.FileEdit
		rescanEdits func() ([]*corev1.FileEdit, error)
	)
	if view, source, isLazy, err := r.lazyLayerEditSourceFor(ws, nil); err != nil {
		return err
	} else if isLazy {
		ancestorBaseCommit := firstNonEmpty(state.BaseCommitID, view.Record().BaseCommit, ws.BaseCommitID)
		ancestorEdits, err := r.resolveStackAncestorEdits(ctx, conn, cfg, ancestorBaseCommit, stack, cs.ParentChangesetId)
		if err != nil {
			return err
		}
		source.ancestorEdits = ancestorEdits
		scan := func() ([]*corev1.FileEdit, error) {
			found, _, scanErr := r.snapshotEditsFromSourceWithStats(
				ctx, conn, cfg, ws, source, BaseSnapshot{}, true,
				defaultCaptureHashConcurrency(), defaultUploadConcurrency(),
				nil,
			)
			if scanErr != nil {
				return nil, scanErr
			}
			return found.edits, nil
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	} else {
		base, err := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, stack, cs.ParentChangesetId)
		if err != nil {
			return err
		}
		scan := func() ([]*corev1.FileEdit, error) {
			e, _, scanErr := r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, base, true)
			return e, scanErr
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	}
	if !noVerify {
		if wsRoot, rootErr := r.workspaceRoot(); rootErr == nil {
			hookBase, hbErr := r.loadWorkspaceBaseSnapshotForHooks(ws)
			if hbErr == nil {
				hookEvents := []hooks.Event{hooks.EventPreModify}
				hookMsg := strings.TrimSpace(message)
				if hookMsg != "" {
					hookEvents = append(hookEvents, hooks.EventCommitMsg)
				} else {
					hookMsg = cs.GetTitle()
				}
				_, autofixRan, hookErr := r.runWorkspaceHooks(ctx, opts, conn, cfg, ws, wsRoot, hookBase, hookEvents, editSlicePaths(edits), hookMsg, false)
				if hookErr != nil {
					return hookErr
				}
				if autofixRan && rescanEdits != nil {
					edits, err = rescanEdits()
					if err != nil {
						return err
					}
				}
			}
		}
	}
	updateReq.FileEdits = edits
	patchset, err := changesetClient.UpdateChangeset(callCtx, updateReq)
	if err != nil {
		return err
	}
	state.CurrentPatchsetID = patchset.Id
	if cs.StackId != "" {
		state.ActiveStackID = cs.StackId
	}
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if clearConflicts {
		if err := r.clearWorkspaceConflictState(); err != nil {
			return err
		}
	}
	if title := strings.TrimSpace(message); title != "" {
		// --message retitles the changeset, as gs cs edit --title does, once
		// the new patchset is in.
		if _, err := changesetClient.UpdateChangesetInfo(callCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title}); err != nil {
			return err
		}
	}
	restacked := []string{}
	var firstConflict *corev1.Changeset
	var firstConflictPatchset *corev1.Patchset
	if cs.StackId != "" && !noRestack {
		stackClient := corev1.NewChangesetStackServiceClient(conn)
		res, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
			StackId:          cs.StackId,
			StartChangesetId: cs.Id,
		})
		if err != nil {
			return err
		}
		for _, entry := range res.Entries {
			restacked = append(restacked, entry.Id)
		}
		firstConflict, firstConflictPatchset = firstRestackConflict(res.Entries)
		if firstConflict != nil && firstConflictPatchset != nil {
			state.CurrentChangesetID = firstConflict.Id
			state.CurrentPatchsetID = firstConflictPatchset.Id
			nextConflict := WorkspaceConflictState{
				OldBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
				NewBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
				ChangesetID:     firstConflict.Id,
				PatchsetID:      firstConflictPatchset.Id,
				Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
			}
			if refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId}); getErr == nil {
				if targetSnapshot, snapErr := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, refreshedStack, firstConflict.Id); snapErr == nil {
					_ = r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot)
					_ = r.materializeStackRestackConflicts(ctx, conn, cfg, ws, nextConflict.Conflicts)
				}
			}
			_ = r.writeWorkspaceState(state)
			_ = r.writeWorkspaceConflictState(nextConflict)
		}
	}
	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:    cs.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        cs.StackId,
			WebURL:         webResourceURL("/cs/" + firstNonEmpty(displayChangesetID(cs), cs.Id)),
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "updated %s patchset %d\n", firstNonEmpty(displayChangesetID(cs), cs.Id), patchset.Number)
	if link := webResourceURL("/cs/" + firstNonEmpty(displayChangesetID(cs), cs.Id)); link != "" {
		fmt.Fprintf(r.Stdout, "view: %s\n", link)
	}
	if len(restacked) > 0 {
		fmt.Fprintf(r.Stdout, "updated dependents: %s\n", strings.Join(restacked, ", "))
	}
	if firstConflict != nil {
		printRestackConflictGuidance(r.Stdout, firstConflict, firstConflictPatchset)
	}
	return nil
}

// runStackModifyWithSync merges remote base changes into the current working
// tree and uploads a single patchset on the new base commit, avoiding a
// throwaway CI run when both local edits and remote commits exist.
func (r Runner) runStackModifyWithSync(ctx context.Context, opts commandOptions, message string, noRestack, all bool) error {
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := rejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	if state.CurrentChangesetID == "" {
		return userError("no_current_changeset", "no current changeset in workspace", "Run gs create first.")
	}
	conflictState, hasConflicts, err := r.readWorkspaceConflictState()
	if err != nil {
		return err
	}
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		unresolved, err := r.unresolvedWorkspaceConflictPaths(ws, conflictState)
		if err != nil {
			return err
		}
		if len(unresolved) > 0 {
			return userError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs modify again.")
		}
	}
	oldBaseCommitID := firstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
	if oldBaseCommitID == "" {
		if snap, snapErr := r.readBaseSnapshot(); snapErr == nil {
			oldBaseCommitID = snap.CommitID
		}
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
	if oldBaseCommitID == newBaseCommitID {
		return r.runStackModify(ctx, opts, message, noRestack, all)
	}

	changesetClient := corev1.NewChangesetServiceClient(conn)
	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		return err
	}
	if cs.ParentChangesetId != "" {
		// Child changesets depend on their parent's patchset rather than main
		// directly; capture edits first and then restack the stack onto main.
		quietOpts := commandOptions{Format: "text", Quiet: true}
		if err := r.runStackModify(ctx, quietOpts, message, true, all); err != nil {
			return err
		}
		return r.runWorkspaceSync(ctx, opts, defaultWorkspaceSyncMergeStrategy)
	}

	root, err := r.workspaceRoot()
	if err != nil {
		return err
	}
	lazy, err := r.currentLazyWorkspace()
	if err != nil {
		return err
	}
	var (
		metaStore *WorkspaceMetadataStore
		base      BaseSnapshot
		driver    workspaceSyncDriver
	)
	if lazy != nil {
		if oldBaseCommitID == lazy.BaseCommit() {
			oldManifest, err := lazy.BaseManifest()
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
		metaStore = &WorkspaceMetadataStore{r: r, Config: ws, State: state, Snapshot: base}
		driver = &lazyWorkspaceSyncDriver{r: r, lazy: lazy}
	} else {
		metaStore, err = r.openWorkspaceMetadataStore()
		if err != nil {
			return err
		}
		ws, state, base = metaStore.Config, metaStore.State, metaStore.Snapshot
		driver = &eagerWorkspaceSyncDriver{r: r, root: root}
	}

	current, err := driver.workingFiles(ctx, conn, cfg, ws, base)
	if err != nil {
		return err
	}
	cache, err := r.objectCache()
	if err != nil {
		return err
	}
	remoteFiles, err := driver.remoteFiles(ctx, callCtx, conn, cfg, repo, ws, newBaseCommitID)
	if err != nil {
		return err
	}
	plan := buildWorkspaceSyncPlan(oldBaseCommitID, newBaseCommitID, base, current, remoteFiles)
	blobClient := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	if err := prefetchSyncPlanBlobs(callCtx, repo, blobClient, sliceRef, cache, oldBaseCommitID, newBaseCommitID, base, remoteFiles, plan, driver.isLazy()); err != nil {
		return err
	}
	if err := r.applyWorkspaceSyncMergeStrategy(callCtx, repo, cache, oldBaseCommitID, newBaseCommitID, defaultWorkspaceSyncMergeStrategy, base, current, remoteFiles, &plan); err != nil {
		return err
	}
	remoteSnapshot := BaseSnapshot{CommitID: newBaseCommitID, Files: remoteBaseSnapshotFiles(remoteFiles)}
	conflictRoot := ""
	if !driver.isLazy() {
		conflictRoot = root
	}
	edits, err := r.buildSyncChangesetEdits(callCtx, repo, blobClient, sliceRef, cache, conflictRoot, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, remoteSnapshot, plan)
	if err != nil {
		return err
	}
	if len(r.excludePatterns) > 0 {
		edits = filterExcludedWorkspaceEdits(ws, workspaceEdits{edits: edits}, r.excludePatterns).edits
	}

	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
		BaseCommitId:              newBaseCommitID,
		FileEdits:                 edits,
		Conflicts:                 workspaceConflictsToProto(plan.Conflicts),
		ConversationId:            ws.ConversationID,
	})
	if err != nil {
		return err
	}
	if err := driver.applySyncPlan(ctx, callCtx, repo, cache, ws, oldBaseCommitID, newBaseCommitID, base, current, remoteFiles, plan, false, false); err != nil {
		return err
	}

	var conflictUpdate *WorkspaceConflictState
	if len(plan.Conflicts) > 0 {
		conflictUpdate = &WorkspaceConflictState{
			OldBaseCommitID: oldBaseCommitID,
			NewBaseCommitID: newBaseCommitID,
			ChangesetID:     cs.Id,
			PatchsetID:      patchset.Id,
			Conflicts:       plan.Conflicts,
		}
	} else {
		conflictUpdate = &WorkspaceConflictState{}
	}
	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	state.CurrentPatchsetID = patchset.Id
	if cs.StackId != "" {
		state.ActiveStackID = cs.StackId
	}
	if err := metaStore.CommitBase(ws, state, remoteSnapshot, conflictUpdate); err != nil {
		return err
	}
	if title := strings.TrimSpace(message); title != "" {
		if _, err := changesetClient.UpdateChangesetInfo(callCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title}); err != nil {
			return err
		}
	}

	restacked := []string{}
	var firstConflict *corev1.Changeset
	var firstConflictPatchset *corev1.Patchset
	if cs.StackId != "" && len(plan.Conflicts) == 0 {
		stackClient := corev1.NewChangesetStackServiceClient(conn)
		shouldRestack := !noRestack
		if !shouldRestack {
			if st, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId}); getErr == nil && len(st.GetEntries()) <= 1 {
				shouldRestack = true
			}
		}
		if shouldRestack {
			res, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
				StackId:            cs.StackId,
				StartChangesetId:   cs.Id,
				TargetBaseCommitId: newBaseCommitID,
			})
			if err != nil {
				return err
			}
			for _, entry := range res.Entries {
				restacked = append(restacked, entry.Id)
			}
			firstConflict, firstConflictPatchset = firstRestackConflict(res.Entries)
			if firstConflict != nil && firstConflictPatchset != nil {
				state.CurrentChangesetID = firstConflict.Id
				state.CurrentPatchsetID = firstConflictPatchset.Id
				nextConflict := WorkspaceConflictState{
					OldBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
					NewBaseCommitID: firstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
					ChangesetID:     firstConflict.Id,
					PatchsetID:      firstConflictPatchset.Id,
					Conflicts:       workspaceConflictsFromProto(firstConflictPatchset.Conflicts),
				}
				if refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId}); getErr == nil {
					if targetSnapshot, snapErr := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, refreshedStack, firstConflict.Id); snapErr == nil {
						_ = r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot)
						_ = r.materializeStackRestackConflicts(ctx, conn, cfg, ws, nextConflict.Conflicts)
					}
				}
				_ = r.writeWorkspaceState(state)
				_ = r.writeWorkspaceConflictState(nextConflict)
			}
		}
	}

	label := firstNonEmpty(displayChangesetID(cs), cs.Id)
	if opts.JSONOutput() {
		if err := r.writeJSONOutput(opts, changesetOutput{
			ChangesetID:    cs.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        cs.StackId,
			WebURL:         webResourceURL("/cs/" + label),
		}); err != nil {
			return err
		}
	} else if !opts.Quiet {
		fmt.Fprintf(r.Stdout, "synced %s:%s from %s to %s\n", ws.Account, ws.Slice, shortCommitLabel(oldBaseCommitID), shortCommitLabel(newBaseCommitID))
		fmt.Fprintf(r.Stdout, "updated %s patchset %d\n", label, patchset.Number)
		if link := webResourceURL("/cs/" + label); link != "" {
			fmt.Fprintf(r.Stdout, "view: %s\n", link)
		}
		if len(plan.Conflicts) > 0 {
			fmt.Fprintf(r.Stdout, "conflicts: %s\n", strings.Join(workspaceConflictPaths(plan.Conflicts), ", "))
		}
		if len(restacked) > 0 {
			fmt.Fprintf(r.Stdout, "updated dependents: %s\n", strings.Join(restacked, ", "))
		}
		if firstConflict != nil {
			printRestackConflictGuidance(r.Stdout, firstConflict, firstConflictPatchset)
		}
	}
	if len(plan.Conflicts) > 0 {
		return userError("sync_conflicts", "sync produced merge conflicts", "Resolve conflict markers in the listed files, then run gs modify.")
	}
	return nil
}
