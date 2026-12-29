package changeset

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const defaultWorkspaceSyncMergeStrategy = "line"

// RunChangesetUpdate snapshots workspace edits and uploads a new patchset for
// the current changeset (`gs cs update`).
func RunChangesetUpdate(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	return RunChangesetUpdateTarget(app, deps, ctx, opts, "")
}

// RunChangesetUpdateTarget snapshots workspace edits and uploads a new patchset
// for requestedID (or the workspace's active changeset when requestedID is
// empty). Workspace state and conflict state are only updated when targeting
// the workspace's active changeset.
func RunChangesetUpdateTarget(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	requestedID = strings.TrimSpace(requestedID)
	if requestedID == "" && state.CurrentChangesetID == "" {
		return clibase.UserError("no_current_changeset", "no current changeset in workspace", "Run gs cs create first or pass a changeset id.")
	}
	usingWorkspaceCurrent := requestedID == "" ||
		(state.CurrentChangesetID != "" && (requestedID == state.CurrentChangesetID || SameChangesetSelector(requestedID, state.CurrentChangesetID)))

	host := deps.worktreeHost(app)
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)

	var targetCS *corev1.Changeset
	targetID := state.CurrentChangesetID
	previousPatchsetID := state.CurrentPatchsetID
	if !usingWorkspaceCurrent {
		cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: requestedID})
		if err != nil {
			return err
		}
		targetCS = cs
		targetID = cs.Id
		if state.CurrentChangesetID != "" && cs.Id == state.CurrentChangesetID {
			usingWorkspaceCurrent = true
			previousPatchsetID = clibase.FirstNonEmpty(state.CurrentPatchsetID, cs.CurrentPatchsetId)
		} else {
			previousPatchsetID = cs.CurrentPatchsetId
		}
	}

	clearConflicts := false
	if usingWorkspaceCurrent {
		conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
		if err != nil {
			return err
		}
		if hasConflicts && conflictState.ChangesetID == targetID {
			unresolved, err := worktree.UnresolvedConflictPaths(host, ws, conflictState)
			if err != nil {
				return err
			}
			if len(unresolved) > 0 {
				return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs cs update again.")
			}
			clearConflicts = true
		}
	}

	edits, _, err := worktree.SnapshotEdits(ctx, host, conn, cfg, ws, true)
	if err != nil {
		return err
	}
	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               targetID,
		ExpectedCurrentPatchsetId: previousPatchsetID,
		BaseCommitId:              state.BaseCommitID,
		FileEdits:                 edits,
		ConversationId:            ws.ConversationID,
	})
	if err != nil {
		return err
	}
	label := clibase.FirstNonEmpty(DisplayChangesetID(targetCS), model.ShortChangesetID(targetID), targetID)
	webURL := clibase.WebResourceURL("/cs/" + label)
	if previousPatchsetID != "" && patchset.Id == previousPatchsetID {
		if clearConflicts {
			if err := deps.clearWorkspaceConflictState(app); err != nil {
				return err
			}
		}
		secretsAllowed := false
		if deps.AllowSecrets {
			if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, targetID, patchset.Id); err != nil {
				return err
			}
			secretsAllowed = true
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, ChangesetOutput{
				ChangesetID:    targetID,
				PatchsetID:     patchset.Id,
				PatchsetNumber: patchset.Number,
				WebURL:         webURL,
				SecretsAllowed: secretsAllowed,
			})
		}
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), "no changes since last revision")
		}
		return nil
	}
	if usingWorkspaceCurrent {
		state.CurrentPatchsetID = patchset.Id
		if err := deps.writeWorkspaceState(app, state); err != nil {
			return err
		}
		if clearConflicts {
			if err := deps.clearWorkspaceConflictState(app); err != nil {
				return err
			}
		}
	}
	secretsAllowed := false
	if deps.AllowSecrets {
		if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, targetID, patchset.Id); err != nil {
			return err
		}
		secretsAllowed = true
	}
	convOut, err := maybeAttachOrAdvanceConversation(app, deps, ctx, opts, conn, cfg, targetID, patchset)
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, ChangesetOutput{
			ChangesetID:    targetID,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			WebURL:         webURL,
			Conversation:   convOut,
			SecretsAllowed: secretsAllowed,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "updated changeset %s v%d\n", label, patchset.Number)
	if webURL != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", webURL)
	}
	if convOut != nil {
		fmt.Fprintf(app.Stdout(), "conversation: %s\n", formatConversationBrief(*convOut))
	}
	return nil
}

// RunStackModify updates the active changeset (`gs modify`) with hooks enabled.
func RunStackModify(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, message string, noRestack, all bool) error {
	return RunStackModifyWithVerify(app, deps, ctx, opts, message, noRestack, all, false)
}

// RunStackModifyWithVerify updates the active changeset (`gs modify`),
// optionally skipping local hooks when noVerify is true.
func RunStackModifyWithVerify(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, message string, noRestack, all, noVerify bool) error {
	_ = all
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := RejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	if state.CurrentChangesetID == "" {
		return clibase.UserError("no_current_changeset", "no current changeset in workspace", "Run gs create first.")
	}
	host := deps.worktreeHost(app)
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return err
	}
	clearConflicts := false
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		unresolved, err := worktree.UnresolvedConflictPaths(host, ws, conflictState)
		if err != nil {
			return err
		}
		if len(unresolved) > 0 {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs modify again.")
		}
		clearConflicts = true
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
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
			return clibase.UserError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs update-dependents after the parent has a patchset.")
		}
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parent.CurrentPatchsetId
		updateReq.ExpectedParentPatchsetId = parent.CurrentPatchsetId
	} else if stack != nil {
		if _, hasLandedParent, landErr := worktree.ResolveLandedParentEdits(ctx, host, conn, cfg, state.BaseCommitID, stack, cs); landErr != nil {
			return landErr
		} else if hasLandedParent {
			return clibase.UserError(
				"parent_landed_needs_sync",
				"parent changeset has already landed and this changeset must be rebased onto the new base",
				"Run gs modify --sync to capture local changes and rebase onto the latest base in one patchset.",
			)
		}
	}
	var (
		edits               []*corev1.FileEdit
		rescanEdits         func() ([]*corev1.FileEdit, error)
		localBase           workspace.BaseSnapshot
		parentEffectiveBase workspace.BaseSnapshot
		lazyAncestorEdits   []*corev1.FileEdit
		lazyBaseCommit      string
		lazyLayerView       worktree.LayerView
		isLazyWorkspace     bool
	)
	if view, source, isLazy, err := worktree.LazyLayerEditSourceFor(host, ws, nil); err != nil {
		return err
	} else if isLazy {
		isLazyWorkspace = true
		lazyLayerView = view
		ancestorBaseCommit := clibase.FirstNonEmpty(state.BaseCommitID, layerViewBaseCommit(view), ws.BaseCommitID)
		lazyBaseCommit = ancestorBaseCommit
		ancestorEdits, err := worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, ancestorBaseCommit, stack, cs.ParentChangesetId)
		if err != nil {
			return err
		}
		lazyAncestorEdits = ancestorEdits
		source.AncestorEdits = ancestorEdits
		scan := func() ([]*corev1.FileEdit, error) {
			found, _, scanErr := worktree.SnapshotEditsFromSourceWithStats(
				ctx, host, conn, cfg, ws, source, workspace.BaseSnapshot{}, true,
				transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(),
				nil,
			)
			if scanErr != nil {
				return nil, scanErr
			}
			return found.Edits, nil
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	} else {
		localBase, err = deps.readBaseSnapshot(app)
		if err != nil {
			return err
		}
		parentEffectiveBase, err = worktree.StackSnapshotThroughChangesetFromBase(ctx, host, conn, cfg, ws, localBase, stack, cs.ParentChangesetId)
		if err != nil {
			return err
		}
		base := parentEffectiveBase
		scan := func() ([]*corev1.FileEdit, error) {
			e, _, scanErr := worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, base, true)
			return e, scanErr
		}
		edits, err = scan()
		if err != nil {
			return err
		}
		rescanEdits = scan
	}
	if !noVerify && deps.RunWorkspaceHooks != nil {
		if wsRoot, rootErr := deps.workspaceRoot(app); rootErr == nil {
			var (
				hookBase workspace.BaseSnapshot
				hbErr    error
			)
			if deps.LoadBaseSnapshotForHooks != nil {
				hookBase, hbErr = deps.LoadBaseSnapshotForHooks(ws)
			} else {
				hookBase, hbErr = deps.readBaseSnapshot(app)
			}
			if hbErr == nil {
				hookEvents := []hooks.Event{hooks.EventPreModify}
				hookMsg := strings.TrimSpace(message)
				if hookMsg != "" {
					hookEvents = append(hookEvents, hooks.EventCommitMsg)
				} else {
					hookMsg = cs.GetTitle()
				}
				_, autofixRan, hookErr := deps.RunWorkspaceHooks(ctx, opts, conn, cfg, ws, wsRoot, hookBase, hookEvents, editSlicePaths(edits), hookMsg, false)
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
	if deps.ResolveLocalAttestations != nil {
		cacheBaseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, updateReq.BaseCommitId, ws.BaseCommitID)
		cacheEdits := edits
		if isLazyWorkspace {
			if lazyBaseCommit != "" {
				cacheBaseCommitID = lazyBaseCommit
			}
			if len(lazyAncestorEdits) > 0 && lazyLayerView != nil {
				if composed, cerr := worktree.ComposeLazyEffectiveEdits(ws, lazyLayerView.Base(), lazyAncestorEdits, edits); cerr == nil {
					cacheEdits = composed
				}
			}
		} else if cs.ParentChangesetId != "" {
			if composed, cerr := worktree.EffectiveWorkspaceEdits(ws, localBase, parentEffectiveBase, edits); cerr == nil {
				cacheEdits = composed
			}
		}
		localAttestations, berr := deps.resolveLocalAttestations(app, ctx, opts, cfg, ws, cacheBaseCommitID, cacheEdits, edits, false)
		if berr != nil {
			return berr
		}
		updateReq.LocalAttestations = localAttestations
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
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if clearConflicts {
		if err := deps.clearWorkspaceConflictState(app); err != nil {
			return err
		}
	}
	secretsAllowed := false
	if deps.AllowSecrets {
		if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, cs.Id, patchset.Id); err != nil {
			return err
		}
		secretsAllowed = true
	}
	convOut, err := maybeAttachOrAdvanceConversation(app, deps, ctx, opts, conn, cfg, cs.Id, patchset)
	if err != nil {
		return err
	}
	previousTitle := strings.TrimSpace(cs.GetTitle())
	retitledTo := ""
	if title := strings.TrimSpace(message); title != "" {
		// --message retitles the changeset, as gs cs edit --title does, once
		// the new patchset is in.
		if _, err := changesetClient.UpdateChangesetInfo(callCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title}); err != nil {
			return err
		}
		if previousTitle != "" && previousTitle != title {
			retitledTo = title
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
		firstConflict, firstConflictPatchset = FirstRestackConflict(res.Entries)
		if firstConflict != nil && firstConflictPatchset != nil {
			state.CurrentChangesetID = firstConflict.Id
			state.CurrentPatchsetID = firstConflictPatchset.Id
			nextConflict := workspace.ConflictState{
				OldBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
				NewBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
				ChangesetID:     firstConflict.Id,
				PatchsetID:      firstConflictPatchset.Id,
				Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
			}
			if refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId}); getErr == nil {
				if targetSnapshot, snapErr := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, refreshedStack, firstConflict.Id); snapErr == nil {
					if deps.MaterializeWorkspaceSnapshot != nil {
						_ = deps.MaterializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot)
					}
					_ = worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, nextConflict.Conflicts)
				}
			}
			_ = deps.writeWorkspaceState(app, state)
			_ = deps.writeWorkspaceConflictState(app, nextConflict)
		}
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, ChangesetOutput{
			ChangesetID:    cs.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        cs.StackId,
			WebURL:         clibase.WebResourceURL("/cs/" + clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)),
			Conversation:   convOut,
			SecretsAllowed: secretsAllowed,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "updated %s v%d\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id), patchset.Number)
	if retitledTo != "" {
		fmt.Fprintf(app.Stdout(), "retitled: %s -> %s\n", previousTitle, retitledTo)
	}
	if link := clibase.WebResourceURL("/cs/" + clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)); link != "" {
		fmt.Fprintf(app.Stdout(), "view: %s\n", link)
	}
	if convOut != nil {
		fmt.Fprintf(app.Stdout(), "conversation: %s\n", formatConversationBrief(*convOut))
	}
	if len(restacked) > 0 {
		fmt.Fprintf(app.Stdout(), "updated dependents: %s\n", strings.Join(restacked, ", "))
	}
	if firstConflict != nil {
		PrintRestackConflictGuidance(app.Stdout(), firstConflict, firstConflictPatchset)
	}
	return nil
}

// RunStackModifyWithSync merges remote base changes into the current working
// tree and uploads a single patchset on the new base commit, avoiding a
// throwaway CI run when both local edits and remote commits exist.
func RunStackModifyWithSync(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, message string, noRestack, all bool) error {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if state.ActiveStackID == "" && state.CurrentChangesetID == "" && state.CurrentPatchsetID != "" {
		if err := RejectPreStackWorkspaceState(state); err != nil {
			return err
		}
	}
	if state.CurrentChangesetID == "" {
		return clibase.UserError("no_current_changeset", "no current changeset in workspace", "Run gs create first.")
	}
	host := deps.worktreeHost(app)
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return err
	}
	if hasConflicts && conflictState.ChangesetID == state.CurrentChangesetID {
		unresolved, err := worktree.UnresolvedConflictPaths(host, ws, conflictState)
		if err != nil {
			return err
		}
		if len(unresolved) > 0 {
			return clibase.UserError("unresolved_conflicts", "workspace has unresolved sync conflicts", "Resolve conflict markers, then run gs modify again.")
		}
	}
	oldBaseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, ws.BaseCommitID)
	if oldBaseCommitID == "" {
		if snap, snapErr := deps.readBaseSnapshot(app); snapErr == nil {
			oldBaseCommitID = snap.CommitID
		}
	}
	if oldBaseCommitID == "" {
		return clibase.UserError("invalid_workspace_state", "workspace has no base commit", "Run gs init <slice|account/slice> again.")
	}

	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	ref, err := repo.GetRef(callCtx, &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
	})
	if err != nil {
		return err
	}
	newBaseCommitID := ref.CommitId
	if oldBaseCommitID == newBaseCommitID {
		return RunStackModify(app, deps, ctx, opts, message, noRestack, all)
	}

	changesetClient := corev1.NewChangesetServiceClient(conn)
	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		return err
	}
	if cs.ParentChangesetId != "" {
		// Child changesets depend on their parent's patchset rather than main
		// directly; capture edits first and then restack the stack onto main.
		quietOpts := clibase.Options{Format: "text", Quiet: true}
		if err := RunStackModify(app, deps, ctx, quietOpts, message, true, all); err != nil {
			return err
		}
		if deps.RunWorkspaceSync == nil {
			return requireHostCallback("workspace sync")
		}
		return deps.RunWorkspaceSync(ctx, opts, defaultWorkspaceSyncMergeStrategy)
	}

	var landedAncestorEdits []*corev1.FileEdit
	if cs.StackId != "" {
		stack, stackErr := corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId})
		if stackErr != nil {
			return stackErr
		}
		var landErr error
		landedAncestorEdits, _, landErr = worktree.ResolveLandedParentEdits(ctx, host, conn, cfg, oldBaseCommitID, stack, cs)
		if landErr != nil {
			return landErr
		}
	}

	if deps.PrepareModifySync == nil {
		return requireHostCallback("modify sync")
	}
	prepared, err := deps.PrepareModifySync(ctx, conn, cfg, ws, state, oldBaseCommitID, newBaseCommitID, deps.ExcludePatterns, landedAncestorEdits)
	if err != nil {
		return err
	}

	patchset, err := changesetClient.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: state.CurrentPatchsetID,
		BaseCommitId:              newBaseCommitID,
		FileEdits:                 prepared.Edits,
		Conflicts:                 worktree.ConflictsToProto(prepared.Conflicts),
		ConversationId:            ws.ConversationID,
	})
	if err != nil {
		return err
	}

	state.BaseCommitID = newBaseCommitID
	ws.BaseCommitID = newBaseCommitID
	state.CurrentPatchsetID = patchset.Id
	if cs.StackId != "" {
		state.ActiveStackID = cs.StackId
	}
	if err := prepared.Commit(ctx, ws, state, patchset.Id, prepared.Conflicts); err != nil {
		return err
	}
	secretsAllowed := false
	if deps.AllowSecrets {
		if _, err := allowPatchsetSecrets(app, deps, ctx, opts, conn, cfg, cs.Id, patchset.Id); err != nil {
			return err
		}
		secretsAllowed = true
	}
	convOut, err := maybeAttachOrAdvanceConversation(app, deps, ctx, opts, conn, cfg, cs.Id, patchset)
	if err != nil {
		return err
	}
	previousTitle := strings.TrimSpace(cs.GetTitle())
	retitledTo := ""
	if title := strings.TrimSpace(message); title != "" {
		if _, err := changesetClient.UpdateChangesetInfo(callCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title}); err != nil {
			return err
		}
		if previousTitle != "" && previousTitle != title {
			retitledTo = title
		}
	}

	restacked := []string{}
	var firstConflict *corev1.Changeset
	var firstConflictPatchset *corev1.Patchset
	if cs.StackId != "" && len(prepared.Conflicts) == 0 {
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
			firstConflict, firstConflictPatchset = FirstRestackConflict(res.Entries)
			if firstConflict != nil && firstConflictPatchset != nil {
				state.CurrentChangesetID = firstConflict.Id
				state.CurrentPatchsetID = firstConflictPatchset.Id
				nextConflict := workspace.ConflictState{
					OldBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
					NewBaseCommitID: clibase.FirstNonEmpty(firstConflictPatchset.BaseCommitId, state.BaseCommitID),
					ChangesetID:     firstConflict.Id,
					PatchsetID:      firstConflictPatchset.Id,
					Conflicts:       worktree.ConflictsFromProto(firstConflictPatchset.Conflicts),
				}
				if refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: cs.StackId}); getErr == nil {
					if targetSnapshot, snapErr := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, refreshedStack, firstConflict.Id); snapErr == nil {
						if deps.MaterializeWorkspaceSnapshot != nil {
							_ = deps.MaterializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot)
						}
						_ = worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, nextConflict.Conflicts)
					}
				}
				_ = deps.writeWorkspaceState(app, state)
				_ = deps.writeWorkspaceConflictState(app, nextConflict)
			}
		}
	}

	label := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
	if opts.JSONOutput() {
		if err := app.WriteJSONOutput(opts, ChangesetOutput{
			ChangesetID:    cs.Id,
			PatchsetID:     patchset.Id,
			PatchsetNumber: patchset.Number,
			StackID:        cs.StackId,
			WebURL:         clibase.WebResourceURL("/cs/" + label),
			Conversation:   convOut,
			SecretsAllowed: secretsAllowed,
		}); err != nil {
			return err
		}
	} else if !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "synced %s/%s from %s to %s\n", ws.Account, ws.Slice, clibase.ShortID(oldBaseCommitID), clibase.ShortID(newBaseCommitID))
		fmt.Fprintf(app.Stdout(), "updated %s v%d\n", label, patchset.Number)
		if retitledTo != "" {
			fmt.Fprintf(app.Stdout(), "retitled: %s -> %s\n", previousTitle, retitledTo)
		}
		if link := clibase.WebResourceURL("/cs/" + label); link != "" {
			fmt.Fprintf(app.Stdout(), "view: %s\n", link)
		}
		if convOut != nil {
			fmt.Fprintf(app.Stdout(), "conversation: %s\n", formatConversationBrief(*convOut))
		}
		if len(prepared.Conflicts) > 0 {
			fmt.Fprintf(app.Stdout(), "conflicts: %s\n", strings.Join(worktree.ConflictPaths(prepared.Conflicts), ", "))
		}
		if len(restacked) > 0 {
			fmt.Fprintf(app.Stdout(), "updated dependents: %s\n", strings.Join(restacked, ", "))
		}
		if firstConflict != nil {
			PrintRestackConflictGuidance(app.Stdout(), firstConflict, firstConflictPatchset)
		}
	}
	if len(prepared.Conflicts) > 0 {
		return clibase.UserError("sync_conflicts", "sync produced merge conflicts", "Resolve conflict markers in the listed files, then run gs modify.")
	}
	return nil
}
