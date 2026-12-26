package worktree

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// SnapshotEditsStats reports scan, blob upload, and diff timing telemetry.
type SnapshotEditsStats struct {
	Scan         ScanStats
	Blobs        transfer.AttachStats
	DiffDuration time.Duration
}

// EditReview inspects computed file edits before any blobs are uploaded.
type EditReview func(edits []*corev1.FileEdit) error

// ChangedPathsFromSnapshot returns sorted paths whose content hash or mode
// differs between base and current.
func ChangedPathsFromSnapshot(base workspace.BaseSnapshot, current map[string]WorkingFile) []string {
	pathSet := map[string]struct{}{}
	for p := range base.Files {
		pathSet[p] = struct{}{}
	}
	for p := range current {
		pathSet[p] = struct{}{}
	}
	out := make([]string, 0, len(pathSet))
	for p := range pathSet {
		baseFile, baseOK := base.Files[p]
		localFile, localOK := current[p]
		if !SameSnapshotFile(baseFile, baseOK, localFile.BaseSnapshotFile, localOK) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// WorkingFilesFromSnapshot wraps each BaseSnapshotFile into a WorkingFile.
func WorkingFilesFromSnapshot(snapshot workspace.BaseSnapshot) map[string]WorkingFile {
	out := make(map[string]WorkingFile, len(snapshot.Files))
	for p, file := range snapshot.Files {
		out[p] = WorkingFile{BaseSnapshotFile: file}
	}
	return out
}

// SameSnapshotFile reports whether two optional snapshot file entries have the
// same presence, content hash, and normalized mode.
func SameSnapshotFile(a workspace.BaseSnapshotFile, aOK bool, b workspace.BaseSnapshotFile, bOK bool) bool {
	if aOK != bOK {
		return false
	}
	if !aOK {
		return true
	}
	return a.ContentHash == b.ContentHash && NormalizedSnapshotMode(a.Mode) == NormalizedSnapshotMode(b.Mode)
}

// NormalizedSnapshotMode maps mode 0 to 0100644.
func NormalizedSnapshotMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o100644
	}
	return mode
}

// SameWorkspaceMode compares a base mode with a scanned one. A symlink the
// workspace had to materialize as a regular file (an absolute target, or a
// filesystem without symlinks) still counts as unchanged.
func SameWorkspaceMode(base, local uint32) bool {
	if base == local {
		return true
	}
	return workspace.IsSymlinkMode(base) && local == 0o100644
}

func workingFileRefs(files map[string]WorkingFile) map[string]transfer.WorkingFileRef {
	if len(files) == 0 {
		return nil
	}
	out := make(map[string]transfer.WorkingFileRef, len(files))
	for k, v := range files {
		out[k] = transfer.WorkingFileRef{AbsPath: v.AbsPath, Mode: v.Mode}
	}
	return out
}

// SnapshotEdits scans the workspace against its base snapshot (or lazy layer
// base) and optionally uploads blobs.
func SnapshotEdits(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, upload bool) ([]*corev1.FileEdit, map[string]WorkingFile, error) {
	edits, current, _, err := SnapshotEditsWithStats(ctx, h, conn, cfg, ws, upload, transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency())
	return edits, current, err
}

// SnapshotEditsWithStats scans the workspace against its base snapshot (or lazy
// layer base) with explicit concurrency and returns telemetry.
func SnapshotEditsWithStats(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, upload bool, hashConcurrency, uploadConcurrency int) ([]*corev1.FileEdit, map[string]WorkingFile, SnapshotEditsStats, error) {
	if _, source, isLazy, err := LazyLayerEditSourceFor(h, ws, nil); err != nil {
		return nil, nil, SnapshotEditsStats{}, err
	} else if isLazy {
		found, stats, err := SnapshotEditsFromSourceWithStats(ctx, h, conn, cfg, ws, source, workspace.BaseSnapshot{}, upload, hashConcurrency, uploadConcurrency, nil)
		return found.Edits, found.Files, stats, err
	}
	base, err := h.readBaseSnapshot()
	if err != nil {
		return nil, nil, SnapshotEditsStats{}, err
	}
	return SnapshotEditsAgainstBaseWithStats(ctx, h, conn, cfg, ws, base, upload, hashConcurrency, uploadConcurrency, nil)
}

// SnapshotEditsAgainstBase computes workspace edits against base and optionally
// uploads blobs.
func SnapshotEditsAgainstBase(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot, upload bool) ([]*corev1.FileEdit, map[string]WorkingFile, error) {
	edits, current, _, err := SnapshotEditsAgainstBaseWithStats(ctx, h, conn, cfg, ws, base, upload, transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(), nil)
	return edits, current, err
}

// SnapshotEditsReviewed is SnapshotEditsAgainstBase that uploads, after review
// has looked at the edits and before any blob is sent.
func SnapshotEditsReviewed(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot, review EditReview) ([]*corev1.FileEdit, map[string]WorkingFile, error) {
	edits, current, _, err := SnapshotEditsAgainstBaseWithStats(ctx, h, conn, cfg, ws, base, true, transfer.DefaultCaptureHashConcurrency(), transfer.DefaultUploadConcurrency(), review)
	return edits, current, err
}

// SnapshotEditsAgainstBaseWithStats computes edits against base using the
// workspace's edit source, runs review (if set), optionally uploads blobs, and
// returns telemetry.
func SnapshotEditsAgainstBaseWithStats(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot, upload bool, hashConcurrency, uploadConcurrency int, review EditReview) ([]*corev1.FileEdit, map[string]WorkingFile, SnapshotEditsStats, error) {
	source, err := EditSourceFor(h, ws)
	if err != nil {
		return nil, nil, SnapshotEditsStats{}, err
	}
	var reviewFn func(Edits) error
	if review != nil {
		reviewFn = func(found Edits) error {
			return review(found.Edits)
		}
	}
	found, stats, err := SnapshotEditsFromSourceWithStats(ctx, h, conn, cfg, ws, source, base, upload, hashConcurrency, uploadConcurrency, reviewFn)
	return found.Edits, found.Files, stats, err
}

// SnapshotEditsFromSourceWithStats computes edits from source, applies exclude
// patterns from h, runs review (if set), and optionally attaches/uploads blobs.
func SnapshotEditsFromSourceWithStats(
	ctx context.Context,
	h Host,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	source EditSource,
	base workspace.BaseSnapshot,
	upload bool,
	hashConcurrency, uploadConcurrency int,
	review func(Edits) error,
) (Edits, SnapshotEditsStats, error) {
	var stats SnapshotEditsStats
	found, err := source.Edits(ctx, base, hashConcurrency)
	stats.Scan = found.Scan
	stats.DiffDuration = found.DiffDuration
	if err != nil {
		return Edits{}, stats, err
	}
	if len(h.ExcludePatterns) > 0 {
		found = FilterExcludedWorkspaceEdits(ws, found, h.ExcludePatterns)
	}
	if review != nil {
		if err := review(found); err != nil {
			return Edits{}, stats, err
		}
	}
	if upload {
		if !h.AllowConflictMarkers {
			if err := CheckEditsConflictMarkers(h, ws, found); err != nil {
				return Edits{}, stats, err
			}
		}
		if conn == nil {
			return Edits{}, stats, fmt.Errorf("connection is required for blob upload")
		}
		cache, err := h.objectCache()
		if err != nil {
			return Edits{}, stats, err
		}
		blobStats, err := transfer.AttachBlobIDsFromFilesWithStats(
			h.authContext(ctx, cfg),
			corev1.NewBlobServiceClient(conn),
			&corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
			cache,
			found.Edits,
			workingFileRefs(found.Files),
			uploadConcurrency,
		)
		stats.Blobs = blobStats
		if err != nil {
			return found, stats, err
		}
	}
	return found, stats, nil
}

// StackBaseSnapshotThroughChangeset reads the workspace base snapshot and
// applies all ancestor changesets in stack through throughChangesetID.
func StackBaseSnapshotThroughChangeset(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, stack *corev1.ChangesetStack, throughChangesetID string) (workspace.BaseSnapshot, error) {
	base, err := h.readBaseSnapshot()
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	return StackSnapshotThroughChangesetFromBase(ctx, h, conn, cfg, ws, base, stack, throughChangesetID)
}

// StackSnapshotThroughChangesetFromBase clones base and applies all ancestor
// changesets in stack through throughChangesetID.
func StackSnapshotThroughChangesetFromBase(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot, stack *corev1.ChangesetStack, throughChangesetID string) (workspace.BaseSnapshot, error) {
	if stack == nil || strings.TrimSpace(throughChangesetID) == "" {
		return base, nil
	}
	clonedFiles := make(map[string]workspace.BaseSnapshotFile, len(base.Files))
	for k, v := range base.Files {
		clonedFiles[k] = v
	}
	base.Files = clonedFiles
	patchsets, err := ResolveStackPathPatchsets(ctx, h, conn, cfg, base.CommitID, stack, throughChangesetID)
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	for _, ps := range patchsets {
		if ps == nil {
			continue
		}
		if err := ApplyFileEditsToSnapshot(ws, &base, ps.FileEdits); err != nil {
			return workspace.BaseSnapshot{}, err
		}
	}
	return base, nil
}

// ResolveStackPathPatchsets resolves the ordered patchsets from the root of
// stack through throughChangesetID's current patchset. When an ancestor has
// already landed on the server (advancing stack.BaseCommitId ahead of the
// workspace's baseCommitID) while throughChangesetID's current patchset still
// chains via BasePatchsetId back to a commit-based root at baseCommitID, it
// returns that full patchset chain (including landed ancestors) so commands
// like gs modify, gs modify --sync, and gs status match the workspace tree
// without deadlocking on workspace_base_mismatch.
func ResolveStackPathPatchsets(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.Patchset, error) {
	if stack == nil || strings.TrimSpace(throughChangesetID) == "" {
		return nil, nil
	}
	if baseCommitID == "" || stack.BaseCommitId == "" || baseCommitID == stack.BaseCommitId {
		changesets, err := ResolveStackPathChangesets(ctx, h, conn, cfg, baseCommitID, stack, throughChangesetID)
		if err != nil {
			return nil, err
		}
		out := make([]*corev1.Patchset, 0, len(changesets))
		for _, cs := range changesets {
			if ps := CurrentPatchset(cs); ps != nil {
				out = append(out, ps)
			}
		}
		return out, nil
	}
	entries := map[string]*corev1.ChangesetStackEntry{}
	for _, entry := range stack.Entries {
		if entry != nil && entry.ChangesetId != "" {
			entries[entry.ChangesetId] = entry
		}
	}
	targetEntry := entries[strings.TrimSpace(throughChangesetID)]
	if targetEntry == nil {
		return nil, UserError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	targetCS, err := ensureStackEntryChangeset(ctx, h, conn, cfg, targetEntry)
	if err != nil {
		return nil, err
	}
	if ps := CurrentPatchset(targetCS); ps != nil && ps.Id != "" {
		chain, ok, err := resolvePatchsetChainAnchoredAtBase(ctx, h, conn, cfg, baseCommitID, stack, ps.Id)
		if err != nil {
			return nil, err
		}
		if ok {
			return chain, nil
		}
	}
	return nil, UserError(
		"workspace_base_mismatch",
		"workspace base does not match the active dependency tree base",
		"Run gs sync before editing these dependencies, or initialize a fresh workspace.",
	)
}

// ResolveLandedParentEdits reports whether cs (a promoted root with
// ParentChangesetId == "") still has a current patchset based on a landed
// ancestor patchset chain in stack rooted at baseCommitID. When true, it
// returns the ordered FileEdits of those landed ancestors so callers can
// reconstruct the materialized base of cs without folding landed ancestor
// changes into cs.
func ResolveLandedParentEdits(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, cs *corev1.Changeset) ([]*corev1.FileEdit, bool, error) {
	if cs == nil || strings.TrimSpace(cs.ParentChangesetId) != "" || stack == nil {
		return nil, false, nil
	}
	if baseCommitID == "" || stack.BaseCommitId == "" || baseCommitID == stack.BaseCommitId {
		return nil, false, nil
	}
	ps := CurrentPatchset(cs)
	if ps == nil || strings.TrimSpace(ps.BasePatchsetId) == "" {
		return nil, false, nil
	}
	if ps.BaseKind != "" && ps.BaseKind != "patchset" {
		return nil, false, nil
	}
	chain, ok, err := resolvePatchsetChainAnchoredAtBase(ctx, h, conn, cfg, baseCommitID, stack, ps.BasePatchsetId)
	if err != nil || !ok {
		return nil, false, err
	}
	var edits []*corev1.FileEdit
	for _, ancestorPS := range chain {
		if ancestorPS != nil {
			edits = append(edits, ancestorPS.FileEdits...)
		}
	}
	return edits, true, nil
}

func ensureStackEntryChangeset(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, entry *corev1.ChangesetStackEntry) (*corev1.Changeset, error) {
	if entry == nil {
		return nil, nil
	}
	if entry.Changeset != nil && len(entry.Changeset.Patchsets) > 0 {
		return entry.Changeset, nil
	}
	if conn == nil {
		return entry.Changeset, nil
	}
	cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(h.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: entry.ChangesetId})
	if err != nil {
		if entry.Changeset != nil && (grpcstatus.Code(err) == codes.Unimplemented || grpcstatus.Code(err) == codes.NotFound) {
			return entry.Changeset, nil
		}
		return nil, err
	}
	entry.Changeset = cs
	return cs, nil
}

func resolvePatchsetChainAnchoredAtBase(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, startPatchsetID string) ([]*corev1.Patchset, bool, error) {
	startPatchsetID = strings.TrimSpace(startPatchsetID)
	if stack == nil || baseCommitID == "" || startPatchsetID == "" {
		return nil, false, nil
	}
	patchsetByID := map[string]*corev1.Patchset{}
	for _, item := range stack.Entries {
		if item == nil {
			continue
		}
		cs, err := ensureStackEntryChangeset(ctx, h, conn, cfg, item)
		if err != nil {
			return nil, false, err
		}
		for _, ps := range cs.GetPatchsets() {
			if ps != nil && ps.Id != "" {
				patchsetByID[ps.Id] = ps
			}
		}
	}

	var chain []*corev1.Patchset
	seen := map[string]bool{}
	curID := startPatchsetID
	for curID != "" && !seen[curID] {
		seen[curID] = true
		ps := patchsetByID[curID]
		if ps == nil {
			return nil, false, nil
		}
		chain = append(chain, ps)
		if (ps.BaseKind == "" || ps.BaseKind == "patchset") && strings.TrimSpace(ps.BasePatchsetId) != "" {
			curID = strings.TrimSpace(ps.BasePatchsetId)
			continue
		}
		if ps.BaseCommitId != baseCommitID {
			return nil, false, nil
		}
		for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
			chain[i], chain[j] = chain[j], chain[i]
		}
		return chain, true, nil
	}
	return nil, false, nil
}

// ResolveStackPathChangesets resolves the ordered ancestor changesets from the
// root of stack through throughChangesetID, caching any fetched Changeset onto
// stack.Entries for offline status caching.
func ResolveStackPathChangesets(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.Changeset, error) {
	if stack == nil || strings.TrimSpace(throughChangesetID) == "" {
		return nil, nil
	}
	if baseCommitID != "" && stack.BaseCommitId != "" && baseCommitID != stack.BaseCommitId {
		return nil, UserError(
			"workspace_base_mismatch",
			"workspace base does not match the active dependency tree base",
			"Run gs sync before editing these dependencies, or initialize a fresh workspace.",
		)
	}
	entries := map[string]*corev1.ChangesetStackEntry{}
	for _, entry := range stack.Entries {
		if entry == nil || entry.ChangesetId == "" {
			continue
		}
		entries[entry.ChangesetId] = entry
	}
	entry := entries[strings.TrimSpace(throughChangesetID)]
	if entry == nil {
		return nil, UserError("stack_entry_not_found", "changeset not found", "Run gs deps to inspect available changesets.")
	}
	pathEntries := []*corev1.ChangesetStackEntry{}
	for entry != nil {
		pathEntries = append(pathEntries, entry)
		if entry.ParentChangesetId == "" {
			break
		}
		entry = entries[entry.ParentChangesetId]
	}
	for i, j := 0, len(pathEntries)-1; i < j; i, j = i+1, j-1 {
		pathEntries[i], pathEntries[j] = pathEntries[j], pathEntries[i]
	}
	changesetClient := corev1.NewChangesetServiceClient(conn)
	callCtx := h.authContext(ctx, cfg)
	out := make([]*corev1.Changeset, 0, len(pathEntries))
	for _, pathEntry := range pathEntries {
		cs := pathEntry.Changeset
		if cs == nil {
			var err error
			cs, err = changesetClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: pathEntry.ChangesetId})
			if err != nil {
				return nil, err
			}
			// Keep it on the entry: gs status saves the tree, with these,
			// for when the server is unreachable.
			pathEntry.Changeset = cs
		}
		out = append(out, cs)
	}
	return out, nil
}

// ResolveStackAncestorEdits returns the ordered FileEdits of all ancestor
// changesets in stack through throughChangesetID.
func ResolveStackAncestorEdits(ctx context.Context, h Host, conn *grpc.ClientConn, cfg workspace.UserConfig, baseCommitID string, stack *corev1.ChangesetStack, throughChangesetID string) ([]*corev1.FileEdit, error) {
	patchsets, err := ResolveStackPathPatchsets(ctx, h, conn, cfg, baseCommitID, stack, throughChangesetID)
	if err != nil {
		return nil, err
	}
	var edits []*corev1.FileEdit
	for _, patchset := range patchsets {
		if patchset != nil {
			edits = append(edits, patchset.FileEdits...)
		}
	}
	return edits, nil
}

// ApplyCurrentPatchsetToSnapshot applies cs's current patchset edits to base.
func ApplyCurrentPatchsetToSnapshot(ws workspace.Config, base *workspace.BaseSnapshot, cs *corev1.Changeset) error {
	patchset := CurrentPatchset(cs)
	if patchset == nil {
		return nil
	}
	return ApplyFileEditsToSnapshot(ws, base, patchset.FileEdits)
}

// ApplyFileEditsToSnapshot mutates base.Files in place by applying edits.
func ApplyFileEditsToSnapshot(ws workspace.Config, base *workspace.BaseSnapshot, edits []*corev1.FileEdit) error {
	if base.Files == nil {
		base.Files = map[string]workspace.BaseSnapshotFile{}
	}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "delete":
			DeleteSnapshotPath(base.Files, edit.Path)
		case "rename":
			if err := RenameSnapshotPath(ws, base.Files, edit.OldPath, edit.Path); err != nil {
				return err
			}
			if edit.ContentHash != "" {
				rel, err := RelPath(ws, edit.Path)
				if err != nil {
					return err
				}
				mode := edit.Mode
				if mode == 0 {
					mode = 0o100644
				}
				base.Files[edit.Path] = workspace.BaseSnapshotFile{
					Path:        edit.Path,
					RelPath:     rel,
					ContentHash: edit.ContentHash,
					Mode:        mode,
				}
			}
		case "copy":
			if err := CopySnapshotPath(ws, base.Files, edit.OldPath, edit.Path); err != nil {
				return err
			}
		case "mkdir":
			continue
		default:
			if edit.ContentHash == "" {
				return UserError("invalid_patchset", "patchset file edit has no content hash", "Run gs update-dependents before switching or modifying it.")
			}
			rel, err := RelPath(ws, edit.Path)
			if err != nil {
				return err
			}
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			base.Files[edit.Path] = workspace.BaseSnapshotFile{
				Path:        edit.Path,
				RelPath:     rel,
				ContentHash: edit.ContentHash,
				Mode:        mode,
			}
		}
	}
	return nil
}

// DeleteSnapshotPath deletes p and any entries beneath p/ from files.
func DeleteSnapshotPath(files map[string]workspace.BaseSnapshotFile, p string) {
	delete(files, p)
	prefix := strings.TrimRight(p, "/") + "/"
	for existing := range files {
		if strings.HasPrefix(existing, prefix) {
			delete(files, existing)
		}
	}
}

// RenameSnapshotPath moves oldPath (and any files beneath oldPath/) to newPath in files.
func RenameSnapshotPath(ws workspace.Config, files map[string]workspace.BaseSnapshotFile, oldPath, newPath string) error {
	oldPrefix := strings.TrimRight(oldPath, "/") + "/"
	for existing, file := range files {
		nextPath := ""
		switch {
		case existing == oldPath:
			nextPath = newPath
		case strings.HasPrefix(existing, oldPrefix):
			nextPath = strings.TrimRight(newPath, "/") + strings.TrimPrefix(existing, strings.TrimRight(oldPath, "/"))
		default:
			continue
		}
		delete(files, existing)
		rel, err := RelPath(ws, nextPath)
		if err != nil {
			return err
		}
		file.Path = nextPath
		file.RelPath = rel
		files[nextPath] = file
	}
	return nil
}

// CopySnapshotPath copies the file at oldPath, or every file under it, to
// newPath, leaving the originals.
func CopySnapshotPath(ws workspace.Config, files map[string]workspace.BaseSnapshotFile, oldPath, newPath string) error {
	oldPrefix := strings.TrimRight(oldPath, "/") + "/"
	copies := map[string]workspace.BaseSnapshotFile{}
	for existing, file := range files {
		nextPath := ""
		switch {
		case existing == oldPath:
			nextPath = newPath
		case strings.HasPrefix(existing, oldPrefix):
			nextPath = strings.TrimRight(newPath, "/") + strings.TrimPrefix(existing, strings.TrimRight(oldPath, "/"))
		default:
			continue
		}
		rel, err := RelPath(ws, nextPath)
		if err != nil {
			return err
		}
		file.Path = nextPath
		file.RelPath = rel
		copies[nextPath] = file
	}
	for p, file := range copies {
		files[p] = file
	}
	return nil
}

// DiffSnapshots returns the sorted FileEdits transforming fromBase into
// toTarget using the exact same upsert/delete and mode comparison semantics as
// WalkEditSource.Edits.
func DiffSnapshots(fromBase, toTarget workspace.BaseSnapshot) []*corev1.FileEdit {
	var edits []*corev1.FileEdit
	for p, file := range toTarget.Files {
		baseFile, ok := fromBase.Files[p]
		if ok && baseFile.ContentHash == file.ContentHash && SameWorkspaceMode(baseFile.Mode, file.Mode) {
			continue
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			ContentHash: file.ContentHash,
			Mode:        file.Mode,
		})
	}
	for p := range fromBase.Files {
		if _, ok := toTarget.Files[p]; !ok {
			edits = append(edits, &corev1.FileEdit{
				Op:   "delete",
				Path: p,
			})
		}
	}
	SortFileEdits(edits)
	return edits
}

// EffectiveWorkspaceEdits computes the exact cumulative FileEdits from
// localBase to the tree produced by applying deltaEdits on top of
// parentEffectiveBase. Stacked `gs create` and `gs modify` use this to match
// `.gs/local-ci-cache.json` written by `gs ci` without falsely matching when
// `--exclude`, interactive review, or cross-workspace attach drops disk edits.
func EffectiveWorkspaceEdits(
	ws workspace.Config,
	localBase workspace.BaseSnapshot,
	parentEffectiveBase workspace.BaseSnapshot,
	deltaEdits []*corev1.FileEdit,
) ([]*corev1.FileEdit, error) {
	cloned := make(map[string]workspace.BaseSnapshotFile, len(parentEffectiveBase.Files)+len(deltaEdits))
	for p, f := range parentEffectiveBase.Files {
		cloned[p] = f
	}
	target := workspace.BaseSnapshot{
		CommitID: parentEffectiveBase.CommitID,
		Files:    cloned,
	}
	if err := ApplyFileEditsToSnapshot(ws, &target, deltaEdits); err != nil {
		return nil, err
	}
	return DiffSnapshots(localBase, target), nil
}

// ComposeLazyEffectiveEdits computes the cumulative FileEdits relative to
// baseManifest for a stacked lazy workspace by applying ancestorEdits followed
// by deltaEdits over only the touched paths from baseManifest.
func ComposeLazyEffectiveEdits(
	ws workspace.Config,
	baseManifest *lazyfs.Manifest,
	ancestorEdits []*corev1.FileEdit,
	deltaEdits []*corev1.FileEdit,
) ([]*corev1.FileEdit, error) {
	if len(ancestorEdits) == 0 {
		return deltaEdits, nil
	}
	seed := make(map[string]workspace.BaseSnapshotFile, len(ancestorEdits)+len(deltaEdits))
	seedPath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || baseManifest == nil {
			return
		}
		if _, exists := seed[p]; exists {
			return
		}
		entry, ok := baseManifest.Lookup(p)
		if !ok || entry.Kind == lazyfs.KindDir {
			return
		}
		rel, err := RelPath(ws, p)
		if err != nil {
			return
		}
		mode := entry.Mode
		if mode == 0 {
			mode = 0o100644
		}
		seed[p] = workspace.BaseSnapshotFile{
			Path:        p,
			RelPath:     rel,
			ContentHash: entry.ContentHash,
			Mode:        mode,
		}
	}
	for _, list := range [][]*corev1.FileEdit{ancestorEdits, deltaEdits} {
		for _, e := range list {
			if e == nil {
				continue
			}
			seedPath(e.Path)
			seedPath(e.OldPath)
		}
	}
	localBase := workspace.BaseSnapshot{Files: seed}
	cloned := make(map[string]workspace.BaseSnapshotFile, len(seed))
	for p, f := range seed {
		cloned[p] = f
	}
	target := workspace.BaseSnapshot{Files: cloned}
	if err := ApplyFileEditsToSnapshot(ws, &target, ancestorEdits); err != nil {
		return nil, err
	}
	if err := ApplyFileEditsToSnapshot(ws, &target, deltaEdits); err != nil {
		return nil, err
	}
	return DiffSnapshots(localBase, target), nil
}
