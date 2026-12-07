package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// runStackRestackContinue verifies that conflict markers in the active
// changeset have been resolved, uploads the resolved patchset, clears local
// conflict state, and resumes restacking remaining entries in the dependency
// tree from bottom to top.
func (r Runner) runStackRestackContinue(ctx context.Context, opts commandOptions) error {
	cfg, ws, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	if state.ActiveStackID == "" || state.CurrentChangesetID == "" {
		return userError("no_active_stack", "no active dependency tree in workspace", "Run gs create first.")
	}
	conflictState, hasConflicts, err := r.readWorkspaceConflictState()
	if err != nil {
		return err
	}

	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	stackClient := corev1.NewChangesetStackServiceClient(conn)

	cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: state.CurrentChangesetID})
	if err != nil {
		return err
	}
	curPatchset := currentPatchset(cs)
	if !hasConflicts && len(curPatchset.GetConflicts()) == 0 {
		return userError("no_restack_in_progress", "no unresolved conflicts to continue from", "Run gs restack to update dependent changesets.")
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
		root, rootErr := r.workspaceRoot()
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
			rel, relErr := workspaceRelPath(ws, p)
			if relErr != nil {
				continue
			}
			data, readErr := readConfinedWorkspaceFile(root, rel)
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			if readErr != nil {
				return readErr
			}
			if hasWorkspaceConflictMarkers(data) {
				unresolved = append(unresolved, rel)
			}
		}
		if len(unresolved) > 0 {
			return userError(
				"unresolved_conflicts",
				fmt.Sprintf("conflict markers remain in %s", strings.Join(unresolved, ", ")),
				"Remove <<<<<<< / ======= / >>>>>>> conflict markers in the file(s) above, then run gs restack --continue.",
			)
		}
	}

	stack, err := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
	if err != nil {
		return err
	}
	baseCommitID := firstNonEmpty(state.BaseCommitID, stack.GetBaseCommitId(), cs.GetBaseCommitId())
	updateReq := &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: firstNonEmpty(state.CurrentPatchsetID, cs.CurrentPatchsetId),
		BaseCommitId:              baseCommitID,
	}
	if cs.ParentChangesetId != "" {
		parent, parentErr := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: cs.ParentChangesetId})
		if parentErr != nil {
			return parentErr
		}
		if parent.CurrentPatchsetId == "" {
			return userError("parent_has_no_patchset", "base changeset has no current patchset", "Run gs restack after the base changeset has a patchset.")
		}
		updateReq.BaseKind = "patchset"
		updateReq.BasePatchsetId = parent.CurrentPatchsetId
		updateReq.ExpectedParentPatchsetId = parent.CurrentPatchsetId
	}

	// Compare against stack snapshot with BaseCommitId relaxed if stack base advanced.
	snapshotStack := stack
	var edits []*corev1.FileEdit
	if view, source, isLazy, lazyErr := r.lazyLayerEditSourceFor(ws, nil); lazyErr != nil {
		return lazyErr
	} else if isLazy {
		ancestorBaseCommit := firstNonEmpty(state.BaseCommitID, view.Record().BaseCommit, ws.BaseCommitID)
		ancestorEdits, ancErr := r.resolveStackAncestorEdits(ctx, conn, cfg, ancestorBaseCommit, snapshotStack, cs.ParentChangesetId)
		if ancErr != nil {
			return ancErr
		}
		source.ancestorEdits = ancestorEdits
		found, _, snapErr := r.snapshotEditsFromSourceWithStats(
			ctx, conn, cfg, ws, source, BaseSnapshot{}, true,
			defaultCaptureHashConcurrency(), defaultUploadConcurrency(),
			nil,
		)
		if snapErr != nil {
			return snapErr
		}
		edits = found.edits
	} else {
		base, snapErr := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, snapshotStack, cs.ParentChangesetId)
		if snapErr != nil {
			return snapErr
		}
		edits, _, snapErr = r.snapshotEditsAgainstBase(ctx, conn, cfg, ws, base, true)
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
	if err := r.writeWorkspaceState(state); err != nil {
		return err
	}
	if err := r.clearWorkspaceConflictState(); err != nil {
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

	firstConflict, firstConflictPatchset := firstRestackConflict(res.GetEntries())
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
		refreshedStack, getErr := stackClient.GetStack(callCtx, &corev1.GetStackRequest{StackId: state.ActiveStackID})
		if getErr != nil {
			return getErr
		}
		targetSnapshot, snapErr := r.stackBaseSnapshotThroughChangeset(ctx, conn, cfg, ws, refreshedStack, firstConflict.Id)
		if snapErr != nil {
			return snapErr
		}
		if err := r.materializeWorkspaceSnapshot(ctx, conn, cfg, ws, targetSnapshot); err != nil {
			return err
		}
		if err := r.materializeStackRestackConflicts(ctx, conn, cfg, ws, nextConflict.Conflicts); err != nil {
			return err
		}
		if err := r.writeWorkspaceState(state); err != nil {
			return err
		}
		if err := r.writeWorkspaceConflictState(nextConflict); err != nil {
			return err
		}
	} else {
		if err := r.writeWorkspaceState(state); err != nil {
			return err
		}
	}

	if opts.JSONOutput() {
		return r.writeJSONOutput(opts, stackOutput{
			StackID:             res.GetStackId(),
			Status:              res.GetStatus(),
			RestackedChangesets: ids,
		})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(r.Stdout, "resolved %s (patchset %d)\n", firstNonEmpty(displayChangesetID(cs), resolvedID), patchset.Number)
	if len(ids) > 1 {
		fmt.Fprintf(r.Stdout, "updated: %s\n", strings.Join(ids[1:], ", "))
	}
	if firstConflict != nil {
		printRestackConflictGuidance(r.Stdout, firstConflict, firstConflictPatchset)
		return nil
	}
	fmt.Fprintln(r.Stdout, "restack complete")
	return nil
}

func printRestackConflictGuidance(w interface{ Write([]byte) (int, error) }, cs *corev1.Changeset, ps *corev1.Patchset) {
	if cs == nil {
		return
	}
	fmt.Fprintf(w, "conflicts: %s\n", firstNonEmpty(model.ShortChangesetID(cs.Id), cs.Id))
	for _, c := range ps.GetConflicts() {
		if c != nil && strings.TrimSpace(c.GetPath()) != "" {
			fmt.Fprintf(w, "  %s\n", c.GetPath())
		}
	}
	fmt.Fprintln(w, "Resolve conflicts in the file(s) above, then run gs restack --continue.")
}
