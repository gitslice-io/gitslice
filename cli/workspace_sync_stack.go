package cli

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// syncStackPreSnapshot reconstructs the expected workspace snapshot for the
// currently checked-out stack entry before gs sync mutates anything. When an
// ancestor entry in the stack has already landed on the server (promoting open
// children to root and advancing stack.BaseCommitId ahead of the workspace's
// base snapshot), it follows the child's BasePatchsetId through the landed
// stack entries so local dirty-file detection still matches the working tree.
func (r Runner) syncStackPreSnapshot(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	base BaseSnapshot,
	activeStack *corev1.ChangesetStack,
	currentChangesetID string,
	landed bool,
) (BaseSnapshot, error) {
	if activeStack == nil || strings.TrimSpace(currentChangesetID) == "" {
		return base, nil
	}
	if !landed && (base.CommitID == "" || activeStack.BaseCommitId == "" || base.CommitID == activeStack.BaseCommitId) {
		return r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, base, activeStack, currentChangesetID)
	}
	snapshotStack := proto.Clone(activeStack).(*corev1.ChangesetStack)
	snapshotStack.BaseCommitId = ""

	entriesByID := map[string]*corev1.ChangesetStackEntry{}
	for _, entry := range snapshotStack.Entries {
		if entry != nil && entry.ChangesetId != "" {
			entriesByID[entry.ChangesetId] = entry
		}
	}
	cur := stackEntryByChangesetSelector(snapshotStack, currentChangesetID)
	if cur == nil {
		return r.stackSnapshotThroughChangesetFromBase(ctx, conn, cfg, ws, base, snapshotStack, currentChangesetID)
	}

	callCtx := authContext(ctx, cfg)
	changesetClient := corev1.NewChangesetServiceClient(conn)
	ensureChangeset := func(entry *corev1.ChangesetStackEntry) (*corev1.Changeset, error) {
		if entry == nil {
			return nil, nil
		}
		if entry.Changeset != nil && len(entry.Changeset.Patchsets) > 0 {
			return entry.Changeset, nil
		}
		cs, err := changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: entry.ChangesetId})
		if err != nil {
			if entry.Changeset != nil && (grpcstatus.Code(err) == codes.Unimplemented || grpcstatus.Code(err) == codes.NotFound) {
				return entry.Changeset, nil
			}
			return nil, err
		}
		entry.Changeset = cs
		return cs, nil
	}

	patchsetOwner := map[string]*corev1.ChangesetStackEntry{}
	patchsetByID := map[string]*corev1.Patchset{}
	populatePatchsetIndex := func() error {
		if len(patchsetOwner) > 0 {
			return nil
		}
		for _, item := range snapshotStack.Entries {
			if item == nil {
				continue
			}
			cs, err := ensureChangeset(item)
			if err != nil {
				return err
			}
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.Id != "" {
					patchsetOwner[ps.Id] = item
					patchsetByID[ps.Id] = ps
				}
			}
		}
		return nil
	}

	type step struct {
		cs       *corev1.Changeset
		patchset *corev1.Patchset
	}
	var chain []step
	seen := map[string]bool{}
	var wantPatchsetID string
	for cur != nil && !seen[cur.ChangesetId] {
		seen[cur.ChangesetId] = true
		cs, err := ensureChangeset(cur)
		if err != nil {
			return BaseSnapshot{}, err
		}
		ps := selectSyncPreSnapshotPatchset(cs, wantPatchsetID, base.CommitID)
		chain = append(chain, step{cs: cs, patchset: ps})
		wantPatchsetID = ""
		if ps != nil && ps.BaseKind == "patchset" && ps.BasePatchsetId != "" {
			wantPatchsetID = ps.BasePatchsetId
		}
		if cur.ParentChangesetId != "" {
			cur = entriesByID[cur.ParentChangesetId]
			continue
		}
		if wantPatchsetID != "" {
			if err := populatePatchsetIndex(); err != nil {
				return BaseSnapshot{}, err
			}
			if owner := patchsetOwner[wantPatchsetID]; owner != nil && !seen[owner.ChangesetId] {
				cur = owner
				continue
			}
		}
		break
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	cloned := make(map[string]BaseSnapshotFile, len(base.Files))
	for k, v := range base.Files {
		cloned[k] = v
	}
	out := BaseSnapshot{CommitID: base.CommitID, Files: cloned}
	for _, s := range chain {
		if s.patchset != nil {
			if err := applyFileEditsToSnapshot(ws, &out, s.patchset.GetFileEdits()); err != nil {
				return BaseSnapshot{}, err
			}
		} else if s.cs != nil {
			if err := applyCurrentPatchsetToSnapshot(ws, &out, s.cs); err != nil {
				return BaseSnapshot{}, err
			}
		}
	}
	return out, nil
}

// selectSyncPreSnapshotPatchset chooses the patchset of cs that corresponds to
// what is currently materialized in the workspace before gs sync updates disk.
// When a stack was restacked on the server onto a newer base commit than the
// workspace's local base snapshot (for example via `gs restack` after submitting
// the bottom layer), the current patchset already contains 3-way merges from the
// newer base commit; selecting the patchset anchored at baseCommitID (or the
// explicit parent patchset ID from the child's BasePatchsetId chain) avoids
// falsely flagging those server-merged paths as uncommitted local changes.
func selectSyncPreSnapshotPatchset(cs *corev1.Changeset, wantPatchsetID, baseCommitID string) *corev1.Patchset {
	if cs == nil {
		return nil
	}
	if wantPatchsetID != "" {
		for _, ps := range cs.GetPatchsets() {
			if ps != nil && ps.GetId() == wantPatchsetID {
				return ps
			}
		}
	}
	if baseCommitID != "" {
		patchsets := cs.GetPatchsets()
		for i := len(patchsets) - 1; i >= 0; i-- {
			if ps := patchsets[i]; ps != nil && ps.GetBaseCommitId() == baseCommitID {
				return ps
			}
		}
	}
	return currentPatchset(cs)
}

// nextOpenStackChangesetForSync checks whether an open stack has closed
// ancestor/active entries or pending restack entries that gs sync should
// advance and restack onto the latest base commit.
func nextOpenStackChangesetForSync(stack *corev1.ChangesetStack, currentChangesetID string) (string, bool) {
	if stack == nil || stack.Status == "closed" {
		return currentChangesetID, false
	}
	isOpen := func(entry *corev1.ChangesetStackEntry) bool {
		if entry == nil || entry.Changeset == nil {
			return entry != nil
		}
		st := strings.TrimSpace(entry.Changeset.Status)
		return st != "submitted" && st != "abandoned"
	}

	var firstOpenID string
	needsAdvance := false
	submittedIDs := map[string]bool{}
	submittedPatchsets := map[string]bool{}
	for _, entry := range stack.Entries {
		if entry == nil {
			continue
		}
		if entry.Changeset != nil && entry.Changeset.Status == "submitted" {
			submittedIDs[entry.ChangesetId] = true
			for _, ps := range entry.Changeset.Patchsets {
				if ps != nil && ps.Id != "" {
					submittedPatchsets[ps.Id] = true
				}
			}
			if entry.Changeset.CurrentPatchsetId != "" {
				submittedPatchsets[entry.Changeset.CurrentPatchsetId] = true
			}
		}
		if isOpen(entry) {
			if firstOpenID == "" {
				firstOpenID = entry.ChangesetId
			}
			if entry.State == "needs_restack" {
				needsAdvance = true
			}
			if entry.ParentChangesetId == "" {
				if ps := currentPatchset(entry.Changeset); ps != nil && ps.BaseKind == "patchset" {
					needsAdvance = true
				}
			}
		}
	}
	for _, entry := range stack.Entries {
		if isOpen(entry) && entry.ParentChangesetId != "" && submittedIDs[entry.ParentChangesetId] {
			needsAdvance = true
		}
	}
	if firstOpenID == "" {
		return currentChangesetID, false
	}
	curEntry := stackEntryByChangesetSelector(stack, currentChangesetID)
	if curEntry != nil && isOpen(curEntry) {
		return curEntry.ChangesetId, needsAdvance
	}
	// Current changeset was submitted or abandoned while open entries remain:
	// pick a direct child of the closed changeset if one exists, else the stack's
	// active/root open entry, else the first open entry in display order.
	for _, entry := range stack.Entries {
		if !isOpen(entry) {
			continue
		}
		if curEntry != nil && entry.ParentChangesetId == curEntry.ChangesetId {
			return entry.ChangesetId, true
		}
		if ps := currentPatchset(entry.Changeset); ps != nil && submittedPatchsets[ps.BasePatchsetId] {
			return entry.ChangesetId, true
		}
	}
	if activeEntry := stackEntryByChangesetSelector(stack, stack.ActiveEntryId); isOpen(activeEntry) {
		return activeEntry.ChangesetId, true
	}
	if rootEntry := stackEntryByChangesetSelector(stack, stack.RootEntryId); isOpen(rootEntry) {
		return rootEntry.ChangesetId, true
	}
	return firstOpenID, true
}

// promoteOpenChildrenOfSubmittedParents ensures open children whose parent in
// stack has already landed are promoted to root before Restack runs, even when
// talking to a server where the parent landed prior to auto-advance.
func promoteOpenChildrenOfSubmittedParents(callCtx context.Context, stackClient corev1.ChangesetStackServiceClient, stack *corev1.ChangesetStack) error {
	if stack == nil {
		return nil
	}
	submitted := map[string]bool{}
	for _, entry := range stack.Entries {
		if entry != nil && entry.Changeset != nil && entry.Changeset.Status == "submitted" {
			submitted[entry.ChangesetId] = true
		}
	}
	if len(submitted) == 0 {
		return nil
	}
	for _, entry := range stack.Entries {
		if entry == nil || entry.ParentChangesetId == "" || !submitted[entry.ParentChangesetId] {
			continue
		}
		if entry.Changeset != nil && (entry.Changeset.Status == "submitted" || entry.Changeset.Status == "abandoned") {
			continue
		}
		if _, err := stackClient.ReparentStackEntry(callCtx, &corev1.ReparentStackEntryRequest{
			StackId:              stack.Id,
			ChangesetId:          entry.ChangesetId,
			NewParentChangesetId: "",
		}); err != nil && grpcstatus.Code(err) != codes.Unimplemented {
			return err
		}
	}
	return nil
}
