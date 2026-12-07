package stack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type recordLayerView interface {
	Record() mountd.Record
}

// RunRestackContinue verifies that conflict markers in the active changeset
// have been resolved, uploads the resolved patchset, clears local conflict
// state, and resumes restacking remaining entries in the dependency tree from
// bottom to top.
func RunRestackContinue(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options) error {
	cfg, ws, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" || state.CurrentChangesetID == "" {
		return clibase.UserError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app)
	if err != nil {
		return err
	}

	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	stackClient := corev1.NewChangesetStackServiceClient(conn)

	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		return err
	}
	curPatchset := currentPatchset(cs)
	if !hasConflicts && len(curPatchset.GetConflicts()) == 0 {
		return clibase.UserError("no_restack_in_progress", "no unresolved conflicts to continue from", "Run gs restack to update dependent changesets.")
	}

	conflictPaths := map[string]struct{}{}
	for _, c := range conflictState.Conflicts {
		if strings.TrimSpace(c.Path) != "" {
			conflictPaths[c.Path] = struct{}{}
		}
	}
	for _, c := range curPatchset.GetConflicts() {
		if c != nil && strings.TrimSpace(c.GetPath()) != "" {
			conflictPaths[c.GetPath()] = struct{}{}
		}
	}
	if len(conflictPaths) > 0 {
		root, rootErr := deps.workspaceRoot(app)
		if rootErr != nil {
			return rootErr
		}
		var unresolved []string
		sortedPaths := make([]string, 0, len(conflictPaths))
		for p := range conflictPaths {
			sortedPaths = append(sortedPaths, p)
		}
		sort.Strings(sortedPaths)
		for _, p := range sortedPaths {
			rel, relErr := worktree.RelPath(ws, p)
			if relErr != nil {
				continue
			}
			data, readErr := worktree.ReadConfinedFile(root, rel)
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			if readErr != nil {
				return readErr
			}
			if worktree.HasConflictMarkers(data) {
				unresolved = append(unresolved, rel)
			}
		}
		if len(unresolved) > 0 {
			return clibase.UserError(
				"unresolved_conflicts",
				fmt.Sprintf("conflict markers remain in %s", strings.Join(unresolved, ", ")),
				"Remove <<<<<<< / ======= / >>>>>>> conflict markers in the file(s) above, then run gs restack --continue.",
			)
		}
	}

	st, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	baseCommitID := clibase.FirstNonEmpty(state.BaseCommitID, st.GetBaseCommitId(), cs.GetBaseCommitId())
	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: clibase.FirstNonEmpty(state.CurrentPatchsetID, cs.CurrentPatchsetId),
		BaseCommitId:              baseCommitID,
	}
	if cs.ParentChangesetId != "" {
		parent, parentErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: cs.ParentChangesetId})
		if parentErr != nil {
			return parentErr
		}
		if parent.CurrentPatchsetId == "" {
			return clibase.UserError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs restack after the base changeset has a patchset.")
		}
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parent.CurrentPatchsetId
		updateReq.ExpectedParentPatchsetId = parent.CurrentPatchsetId
	}

	// Compare against stack snapshot with BaseCommitId relaxed if stack base advanced.
	snapshotStack := st
	host := deps.worktreeHost(app)
	var edits []*corev1.FileEdit
	if view, source, isLazy, lazyErr := worktree.LazyLayerEditSourceFor(host, ws, nil); lazyErr != nil {
		return lazyErr
	} else if isLazy {
		layerBaseCommit := ""
		if rv, ok := view.(recordLayerView); ok {
			layerBaseCommit = rv.Record().BaseCommit
		} else if view != nil && view.Base() != nil {
			layerBaseCommit = view.Base().CommitID()
		}
		ancestorBaseCommit := clibase.FirstNonEmpty(state.BaseCommitID, layerBaseCommit, ws.BaseCommitID)
		ancestorEdits, ancErr := worktree.ResolveStackAncestorEdits(ctx, host, conn, cfg, ancestorBaseCommit, snapshotStack, cs.ParentChangesetId)
		if ancErr != nil {
			return ancErr
		}
		source.AncestorEdits = ancestorEdits
		found, _, snapErr := worktree.SnapshotEditsFromSourceWithStats(
			ctx, host, conn, cfg, ws, source, workspace.BaseSnapshot{}, true,
			transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(),
			nil,
		)
		if snapErr != nil {
			return snapErr
		}
		edits = found.Edits
	} else {
		base, snapErr := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, snapshotStack, cs.ParentChangesetId)
		if snapErr != nil {
			return snapErr
		}
		edits, _, snapErr = worktree.SnapshotEditsAgainstBase(ctx, host, conn, cfg, ws, base, true)
		if snapErr != nil {
			return snapErr
		}
	}
	updateReq.FileEdits = edits
	patchset, err := changesetClient.UpdateChangeset(callCtx, updateReq)
	if err != nil {
		return err
	}

	resolvedID := cs.Id
	state.CurrentPatchsetID = patchset.Id
	if err := deps.writeWorkspaceState(app, state); err != nil {
		return err
	}
	if err := deps.clearWorkspaceConflictState(app); err != nil {
		return err
	}

	// Resume restacking remaining entries in the stack.
	res, err := stackClient.Restack(callCtx, &corev1.RestackRequest{
		StackId:         state.ActiveStackID,
		IncludeSiblings: true,
	})
	if err != nil {
		return err
	}
	ids := []string{resolvedID}
	for _, entry := range res.GetEntries() {
		if entry == nil {
			continue
		}
		if entry.Id != resolvedID {
			ids = append(ids, entry.Id)
		}
		if entry.Id == state.CurrentChangesetID {
			state.CurrentPatchsetID = entry.CurrentPatchsetId
		}
	}

	firstConflict, firstConflictPatchset := FirstRestackConflict(res.GetEntries())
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
		refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if getErr != nil {
			return getErr
		}
		targetSnapshot, snapErr := worktree.StackBaseSnapshotThroughChangeset(ctx, host, conn, cfg, ws, refreshedStack, firstConflict.Id)
		if snapErr != nil {
			return snapErr
		}
		if err := MaterializeWorkspaceSnapshot(app, deps, ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
		if err := worktree.MaterializeStackRestackConflicts(ctx, host, conn, cfg, ws, nextConflict.Conflicts); err != nil {
			return err
		}
		if err := deps.writeWorkspaceState(app, state); err != nil {
			return err
		}
		if err := deps.writeWorkspaceConflictState(app, nextConflict); err != nil {
			return err
		}
	} else {
		if err := deps.writeWorkspaceState(app, state); err != nil {
			return err
		}
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, StackOutput{
			StackID:             res.GetStackId(),
			Status:              res.GetStatus(),
			RestackedChangesets: ids,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "resolved %s (patchset %d)\n", clibase.FirstNonEmpty(displayChangesetID(cs), resolvedID), patchset.Number)
	if len(ids) > 1 {
		fmt.Fprintf(app.Stdout(), "updated: %s\n", strings.Join(ids[1:], ", "))
	}
	if firstConflict != nil {
		PrintRestackConflictGuidance(app.Stdout(), firstConflict, firstConflictPatchset)
		return nil
	}
	fmt.Fprintln(app.Stdout(), "restack complete")
	return nil
}
