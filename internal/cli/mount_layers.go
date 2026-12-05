package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/internal/mountd"
	"gitslice.io/gitslice/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Moving a lazy workspace's layers (design/30_lazy_workspaces.md, "Moving the
// base"). gs sync, gs submit and the stack commands decide what a mounted
// workspace should show; its mount daemon, which owns the layers, applies
// that in one step and tells the kernel what changed. Paths nobody touched
// cost nothing: a new base is one listing, and a changeset's files become
// references, fetched only when something reads them.

// lazyWorkspace is a mounted lazy workspace, as a command sees it.
type lazyWorkspace struct {
	r            Runner
	id           string
	root         string
	rec          mountRecord
	manifest     *lazyfs.Manifest
	lazyManifest bool
	editsCache   *lazyEditsSnapshot
}

func (lw *lazyWorkspace) isLazyTree() bool {
	return lw != nil && (lw.rec.LazyTree || isLazyTreeEnv(lw.r.Getenv))
}

// lazyEditsSnapshot holds the result of a single "edits" IPC to the mount
// daemon, reusable across checkpointing, dirty checking, rebase, and switch
// within one command invocation.
type lazyEditsSnapshot struct {
	raw        []lazyfs.Edit
	baseCommit string
	baseFiles  map[string]BaseSnapshotFile
	baseDigest string
	liveMount  bool
	reported   *workspaceEdits
}

type cachedLayerView struct {
	inner *daemonLayerView
	snap  *lazyEditsSnapshot
}

func (v cachedLayerView) EditsWithBase() ([]lazyfs.Edit, string, map[string]BaseSnapshotFile, string, bool, error) {
	return v.snap.raw, v.snap.baseCommit, v.snap.baseFiles, v.snap.baseDigest, v.snap.liveMount, nil
}

func (v cachedLayerView) Edits() ([]lazyfs.Edit, error) {
	return v.snap.raw, nil
}

func (v cachedLayerView) Base() *lazyfs.Manifest {
	return v.inner.Base()
}

func (v cachedLayerView) ReadFile(ctx context.Context, p string) ([]byte, error) {
	return v.inner.ReadFile(ctx, p)
}

func (v cachedLayerView) Redirects() []mountd.Redirect {
	return v.inner.Redirects()
}

func baseFilesFromControlReply(reply mountControlReply) map[string]BaseSnapshotFile {
	if len(reply.BaseFiles) == 0 {
		return nil
	}
	baseFiles := make(map[string]BaseSnapshotFile, len(reply.BaseFiles))
	for k, f := range reply.BaseFiles {
		baseFiles[k] = BaseSnapshotFile{
			Path:        f.Path,
			RelPath:     f.RelPath,
			ContentHash: f.ContentHash,
			Mode:        f.Mode,
			Size:        f.Size,
		}
	}
	return baseFiles
}

// fetchEditsSnapshot fetches raw local-layer edits and base-file metadata from
// the live mount daemon in a single IPC call.
func (lw *lazyWorkspace) fetchEditsSnapshot() (*lazyEditsSnapshot, error) {
	reply, err := lw.call(mountControlRequest{Op: "edits"})
	if err != nil {
		return nil, err
	}
	if reply.BaseCommit != "" && reply.BaseCommit != lw.baseCommit() {
		return nil, userError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	return &lazyEditsSnapshot{
		raw:        reply.Edits,
		baseCommit: reply.BaseCommit,
		baseFiles:  baseFilesFromControlReply(reply),
		baseDigest: reply.BaseFilesDigest,
		liveMount:  true,
	}, nil
}

// fetchEditsSnapshotAllowOffline fetches raw edits from the mount daemon,
// falling back to offline local-layer inspection when the mount is unreachable.
func (lw *lazyWorkspace) fetchEditsSnapshotAllowOffline() (*lazyEditsSnapshot, error) {
	view := lw.layerView()
	raw, baseCommit, baseFiles, baseDigest, liveMount, err := view.EditsWithBase()
	if err != nil {
		return nil, err
	}
	if liveMount && baseCommit != "" && baseCommit != lw.baseCommit() {
		return nil, userError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	if !liveMount && view.manifest != nil && lw.manifest == nil {
		lw.manifest = view.manifest
	}
	return &lazyEditsSnapshot{
		raw:        raw,
		baseCommit: baseCommit,
		baseFiles:  baseFiles,
		baseDigest: baseDigest,
		liveMount:  liveMount,
	}, nil
}

func (s *lazyEditsSnapshot) reportedEdits(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig) (*workspaceEdits, error) {
	if s.reported != nil {
		return s.reported, nil
	}
	source := overlayEditSource{
		fs:           cachedLayerView{inner: lw.layerView(), snap: s},
		ws:           ws,
		mountRoot:    lw.root,
		useLayerBase: true,
	}
	found, err := source.edits(ctx, BaseSnapshot{CommitID: lw.baseCommit()}, 0)
	if err != nil {
		return nil, err
	}
	s.reported = &found
	return s.reported, nil
}

func (s *lazyEditsSnapshot) reportedEditsAgainstAncestors(ctx context.Context, lw *lazyWorkspace, ws WorkspaceConfig, ancestorEdits []*corev1.FileEdit) (workspaceEdits, error) {
	if len(ancestorEdits) == 0 {
		reported, err := s.reportedEdits(ctx, lw, ws)
		if err != nil {
			return workspaceEdits{}, err
		}
		return *reported, nil
	}
	source := overlayEditSource{
		fs:            cachedLayerView{inner: lw.layerView(), snap: s},
		ws:            ws,
		mountRoot:     lw.root,
		useLayerBase:  true,
		ancestorEdits: ancestorEdits,
	}
	return source.edits(ctx, BaseSnapshot{CommitID: lw.baseCommit()}, 0)
}

// currentLazyWorkspace returns the lazy workspace the command runs in, or
// nil in a gs init workspace. Its manifest is loaded lazily only when a
// rebase or full snapshot diff needs it.
func (r Runner) currentLazyWorkspace() (*lazyWorkspace, error) {
	root, err := r.workspaceRoot()
	if err != nil {
		return nil, err
	}
	id := lazyWorkspaceID(root)
	if id == "" {
		return nil, nil
	}
	rec, err := r.readMountRecord(id)
	if err != nil {
		return nil, err
	}
	return &lazyWorkspace{r: r, id: id, root: root, rec: rec}, nil
}

func (lw *lazyWorkspace) baseCommit() string {
	if lw.manifest != nil {
		return lw.manifest.CommitID()
	}
	return lw.rec.BaseCommit
}

func (lw *lazyWorkspace) baseManifest() (*lazyfs.Manifest, error) {
	if lw.manifest != nil {
		return lw.manifest, nil
	}
	m, err := lw.r.loadMountManifest(lw.rec)
	if err != nil {
		return nil, err
	}
	lw.manifest = m
	return m, nil
}

func (lw *lazyWorkspace) call(req mountControlRequest) (mountControlReply, error) {
	reply, err := lw.r.callMountDaemon(lw.id, req)
	if errors.Is(err, errMountUnreachable) {
		return reply, userError("lazy_workspace_not_mounted", "cannot reach the mount of the lazy workspace at "+lw.root+": "+err.Error(), "Mount it again: gs mount "+lw.rec.Account+":"+lw.rec.Slice+" "+lw.root+".")
	}
	if err != nil && strings.Contains(err.Error(), lazyfs.ErrChanged.Error()) {
		return reply, userError("workspace_changed", "files in the workspace changed while gs was moving it: "+err.Error(), "Nothing was changed; run the command again.")
	}
	return reply, err
}

// rawEdits returns every change in the local layer, untracked and ignored
// files included.
func (lw *lazyWorkspace) rawEdits() ([]lazyfs.Edit, error) {
	reply, err := lw.call(mountControlRequest{Op: "edits"})
	if err != nil {
		return nil, err
	}
	if reply.BaseCommit != "" && reply.BaseCommit != lw.baseCommit() {
		return nil, userError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	return reply.Edits, nil
}

// layerView reads the workspace's layers through its daemon.
func (lw *lazyWorkspace) layerView() *daemonLayerView {
	return lw.r.newDaemonLayerView(lw.rec, lw.root, lw.manifest)
}

// listingAt returns the slice's listing at commitID, stored where the daemon
// reads it when moving the workspace there. For LazyTree workspaces it loads
// only the root directory via ReadTrees/ListDirectory and attaches an on-demand
// RPCTreeLoader so gs sync never triggers a full Checkout listing download.
func (r Runner) lazyListingAt(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, lw *lazyWorkspace, commitID string) (*lazyfs.Manifest, error) {
	if lw.isLazyTree() {
		return r.lazyTreeManifestAt(ctx, conn, cfg, lw, commitID)
	}
	if commitID == lw.baseCommit() {
		return lw.baseManifest()
	}
	cache, err := r.objectCache()
	if err != nil {
		return nil, err
	}
	checkout, err := receiveCheckoutListingAt(authContext(ctx, cfg), conn, lw.rec.Ref(), commitID, cache)
	if err != nil {
		return nil, err
	}
	entries := manifestEntries(checkout.entries)
	manifest, err := lazyfs.NewManifest(checkout.commitID, entries)
	if err != nil {
		return nil, err
	}
	if err := writeManifest(r.mountManifestPath(lw.id, checkout.commitID), entries); err != nil {
		return nil, err
	}
	return manifest, nil
}

func (r Runner) lazyTreeManifestAt(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, lw *lazyWorkspace, commitID string) (*lazyfs.Manifest, error) {
	if commitID == lw.baseCommit() && lw.manifest != nil && lw.lazyManifest {
		return lw.manifest, nil
	}
	loader := mountd.NewConnTreeLoader(conn, lw.rec.Ref(), mountd.WithTreeLoaderAuth(func(c context.Context) (context.Context, error) {
		return authContext(c, cfg), nil
	}))
	var (
		rootEntries []lazyfs.BaseEntry
		err         error
	)
	if commitID == lw.baseCommit() {
		if lw.rec.LazyTree {
			rootEntries, err = mountd.ReadManifestEntries(r.mountManifestPath(lw.id, commitID))
			if errors.Is(err, fs.ErrNotExist) {
				rootEntries, err = loader.ListDir(authContext(ctx, cfg), commitID, "/")
			}
		} else {
			rootEntries, err = loader.ListDir(authContext(ctx, cfg), commitID, "/")
		}
		if err != nil {
			return nil, err
		}
		manifest, err := lazyfs.NewLazyManifest(commitID, rootEntries, loader)
		if err != nil {
			return nil, err
		}
		lw.manifest = manifest
		lw.lazyManifest = true
		return manifest, nil
	}
	rootEntries, err = loader.ListDir(authContext(ctx, cfg), commitID, "/")
	if err != nil {
		return nil, err
	}
	manifest, err := lazyfs.NewLazyManifest(commitID, rootEntries, loader)
	if err != nil {
		return nil, err
	}
	if err := writeManifest(r.mountManifestPath(lw.id, commitID), rootEntries); err != nil {
		return nil, err
	}
	return manifest, nil
}

// preloadLazyManifestEditDirs loads only the parent directories of locally
// edited paths in both oldManifest and newManifest so RPC/auth errors propagate
// loudly instead of being swallowed by Manifest.Lookup while untouched
// directories remain completely unloaded.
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

// manifestSnapshot is a manifest as a base snapshot, as .gs keeps it.
func manifestSnapshot(manifest *lazyfs.Manifest) BaseSnapshot {
	snapshot := BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		snapshot.Files[entry.Path] = BaseSnapshotFile{Path: entry.Path, RelPath: strings.TrimPrefix(entry.Path, "/"), ContentHash: entry.ContentHash, Mode: entry.Mode, Size: entry.Size}
	})
	return snapshot
}

// rebaseLazyWorkspace moves a lazy workspace onto newManifest, keeping its
// local changes. resolve decides every change the new base also made to the
// same path (lazyfs.NeedsMerge); the daemon refuses the rebase if a decided
// path changed again meanwhile.
func (r Runner) rebaseLazyWorkspace(lw *lazyWorkspace, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountResolution) (mountControlReply, error) {
	oldManifest, err := lw.baseManifest()
	if err != nil {
		return mountControlReply{}, err
	}
	editsSnap := lw.editsCache
	if editsSnap == nil {
		editsSnap, err = lw.fetchEditsSnapshot()
		if err != nil {
			return mountControlReply{}, err
		}
	}
	var precomputed *workspaceEdits
	if ws, wsErr := r.readWorkspaceConfig(); wsErr == nil {
		if reported, rErr := editsSnap.reportedEdits(context.Background(), lw, ws); rErr == nil {
			precomputed = reported
		}
	}
	r.autoCheckpointWithEdits(context.Background(), lw, "before gs moved the workspace to "+shortCommitLabel(newManifest.CommitID()), precomputed)
	resolutions := map[string]mountResolution{}
	for _, edit := range editsSnap.raw {
		if !lazyfs.NeedsMerge(edit, oldManifest, newManifest) {
			continue
		}
		res := resolve(edit)
		res.Ours = editFingerprint(edit)
		resolutions[edit.Path] = res
	}
	reply, err := lw.call(mountControlRequest{Op: "rebase", Commit: newManifest.CommitID(), Resolutions: resolutions})
	if err != nil {
		return reply, err
	}
	lw.manifest = newManifest
	lw.lazyManifest = lw.isLazyTree()
	lw.rec.BaseCommit = newManifest.CommitID()
	lw.editsCache = nil
	return reply, nil
}

type lazySwitchOptions struct {
	editsSnap                 *lazyEditsSnapshot
	reported                  *workspaceEdits
	existingCheckpoints       []checkpointRecord
	existingCheckpointsLoaded bool
	skipAutoCheckpoint        bool
}

// switchLazyWorkspaceWithDiff applies a precomputed diff to a lazy workspace
// using at most one "edits" IPC (or zero if opts.editsSnap / lw.editsCache is
// already populated) and without expanding an N-entry BaseSnapshot.
func (r Runner) switchLazyWorkspaceWithDiff(
	ctx context.Context,
	lw *lazyWorkspace,
	ws WorkspaceConfig,
	newManifest *lazyfs.Manifest,
	diff map[string]*lazyfs.BaseEntry,
	opts lazySwitchOptions,
) error {
	for p := range diff {
		if err := ensureNotReservedGsPath(p); err != nil {
			return err
		}
	}
	editsSnap := opts.editsSnap
	if editsSnap == nil {
		editsSnap = lw.editsCache
	}
	var err error
	if editsSnap == nil {
		editsSnap, err = lw.fetchEditsSnapshot()
		if err != nil {
			return err
		}
	}
	reported := opts.reported
	if reported == nil {
		reported, err = editsSnap.reportedEdits(ctx, lw, ws)
		if err != nil {
			return err
		}
	}
	if !opts.skipAutoCheckpoint {
		if _, _, _, err := r.takeCheckpointWithState(ctx, lw, ws, "before gs replaced the workspace's files", true, opts.existingCheckpoints, opts.existingCheckpointsLoaded, reported); err != nil {
			fmt.Fprintf(r.stderr(), "warning: no checkpoint before replacing the workspace's files: %v\n", err)
		}
	}
	reportedPaths := make(map[string]bool, len(reported.edits))
	for _, edit := range reported.edits {
		reportedPaths[edit.Path] = true
	}
	var keep []string
	for _, edit := range editsSnap.raw {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return err
		}
		if edit.Op == "delete" || reportedPaths[edit.Path] {
			continue
		}
		if entry, inDiff := diff[edit.Path]; inDiff && entry != nil {
			continue
		}
		keep = append(keep, edit.Path)
	}
	commit := ""
	if newManifest != nil {
		commit = newManifest.CommitID()
	}
	if _, err := lw.call(mountControlRequest{Op: "switch", Commit: commit, Diff: diff, Keep: keep, Expect: editsSnap.raw}); err != nil {
		return err
	}
	if newManifest != nil {
		lw.manifest = newManifest
		lw.rec.BaseCommit = newManifest.CommitID()
	}
	lw.editsCache = nil
	return nil
}

// switchLazyWorkspace makes a lazy workspace show snapshot, every file of a
// changeset as gs switch writes them into a gs init workspace, over
// newManifest, or over the workspace's base when newManifest is nil. Untracked
// files that .gitignore covers stay; every other local change is replaced, so
// the caller checks first that there is none it would lose. Nothing is
// fetched but symlink targets, and the sizes of files neither the cache nor
// the base knows.
func (r Runner) switchLazyWorkspace(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, lw *lazyWorkspace, newManifest *lazyfs.Manifest, snapshot BaseSnapshot) error {
	for p := range snapshot.Files {
		if err := ensureNotReservedGsPath(p); err != nil {
			return err
		}
	}
	manifest := newManifest
	var err error
	if manifest == nil {
		manifest, err = lw.baseManifest()
		if err != nil {
			return err
		}
	}
	diff, err := r.lazySnapshotDiff(ctx, conn, cfg, ws, manifest, snapshot)
	if err != nil {
		return err
	}
	return r.switchLazyWorkspaceWithDiff(ctx, lw, ws, newManifest, diff, lazySwitchOptions{})
}

// lazyCheckpointEditsDiff builds a lazyfs.FS.Switch diff directly from k
// checkpoint edits in O(k) without expanding an N-entry BaseSnapshot. It avoids
// reading the base manifest from disk whenever all file sizes are known in the
// local object cache.
func (r Runner) lazyCheckpointEditsDiff(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	lw *lazyWorkspace,
	targetManifest *lazyfs.Manifest,
	edits []checkpointEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if len(edits) == 0 {
		return map[string]*lazyfs.BaseEntry{}, nil
	}
	cache, err := r.objectCache()
	if err != nil {
		return nil, err
	}
	diff := make(map[string]*lazyfs.BaseEntry, len(edits))
	sizes := make(map[string]int64, len(edits))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for _, edit := range edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return nil, err
		}
		if edit.Op == "delete" {
			diff[edit.Path] = nil
			continue
		}
		if workspace.IsSymlinkMode(edit.Mode) {
			target, err := readSnapshotContent(authContext(ctx, cfg), blob, cache, sliceRef, edit.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", edit.Path, err)
			}
			diff[edit.Path] = &lazyfs.BaseEntry{
				Path:        edit.Path,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: edit.ContentHash,
				Target:      string(target),
			}
			continue
		}
		diff[edit.Path] = &lazyfs.BaseEntry{
			Path:        edit.Path,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(edit.Mode),
			ContentHash: edit.ContentHash,
		}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, edit.ContentHash)
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		if targetManifest != nil {
			return targetManifest, nil
		}
		if lw == nil {
			return nil, nil
		}
		return lw.baseManifest()
	}
	if err := r.resolveLazyDiffSizes(ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// lazyCrossBaseCheckpointDiff computes the lazyfs.FS.Switch diff to display
// (sourceManifest + edits) on top of targetManifest without allocating an
// N-entry BaseSnapshot copy.
func (r Runner) lazyCrossBaseCheckpointDiff(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	sourceManifest, targetManifest *lazyfs.Manifest,
	edits []checkpointEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if sourceManifest == nil || targetManifest == nil {
		return nil, fmt.Errorf("source and target manifests are required")
	}
	if sourceManifest.CommitID() == targetManifest.CommitID() {
		return r.lazyCheckpointEditsDiff(ctx, conn, cfg, ws, nil, targetManifest, edits)
	}
	editByPath := make(map[string]checkpointEdit, len(edits))
	for _, edit := range edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return nil, err
		}
		editByPath[edit.Path] = edit
	}
	diff := map[string]*lazyfs.BaseEntry{}
	sourceManifest.Files(func(src lazyfs.BaseEntry) {
		if _, overridden := editByPath[src.Path]; overridden {
			return
		}
		dst, inDst := targetManifest.Lookup(src.Path)
		if inDst && dst.Kind == src.Kind && dst.ContentHash == src.ContentHash && sameWorkspaceMode(dst.Mode, src.Mode) {
			return
		}
		copied := src
		diff[src.Path] = &copied
	})
	targetManifest.Files(func(dst lazyfs.BaseEntry) {
		if _, overridden := editByPath[dst.Path]; overridden {
			return
		}
		if src, inSrc := sourceManifest.Lookup(dst.Path); !inSrc || src.Kind == lazyfs.KindDir {
			diff[dst.Path] = nil
		}
	})
	if len(edits) == 0 {
		return diff, nil
	}
	cache, err := r.objectCache()
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64, len(edits))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for _, edit := range edits {
		dst, inDst := targetManifest.Lookup(edit.Path)
		if edit.Op == "delete" {
			if inDst && dst.Kind != lazyfs.KindDir {
				diff[edit.Path] = nil
			}
			continue
		}
		if workspace.IsSymlinkMode(edit.Mode) {
			if inDst && dst.Kind == lazyfs.KindSymlink && dst.ContentHash == edit.ContentHash {
				continue
			}
			target, err := readSnapshotContent(authContext(ctx, cfg), blob, cache, sliceRef, edit.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", edit.Path, err)
			}
			diff[edit.Path] = &lazyfs.BaseEntry{
				Path:        edit.Path,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: edit.ContentHash,
				Target:      string(target),
			}
			continue
		}
		if inDst && dst.Kind == lazyfs.KindFile && dst.ContentHash == edit.ContentHash && sameWorkspaceMode(dst.Mode, edit.Mode) {
			continue
		}
		diff[edit.Path] = &lazyfs.BaseEntry{
			Path:        edit.Path,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(edit.Mode),
			ContentHash: edit.ContentHash,
		}
		if src, inSrc := sourceManifest.Lookup(edit.Path); inSrc && src.Kind == lazyfs.KindFile && src.ContentHash == edit.ContentHash {
			sizes[edit.ContentHash] = src.Size
		} else {
			recordLazyEntrySizeCandidate(cache, sizes, &unknown, edit.ContentHash)
		}
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		return targetManifest, nil
	}
	if err := r.resolveLazyDiffSizes(ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// lazyFileEditsDiff converts ordered changeset FileEdits (e.g. ancestor edits
// in a dependency stack) into a lazyfs.FS.Switch diff in O(k) without building
// an N-entry BaseSnapshot.
func (r Runner) lazyFileEditsDiff(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	lw *lazyWorkspace,
	targetManifest *lazyfs.Manifest,
	edits []*corev1.FileEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if len(edits) == 0 {
		return map[string]*lazyfs.BaseEntry{}, nil
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		if targetManifest != nil {
			return targetManifest, nil
		}
		if lw == nil {
			return nil, fmt.Errorf("lazy workspace base manifest is unavailable")
		}
		return lw.baseManifest()
	}
	delta, err := overlayEditSource{ws: ws, ancestorEdits: edits}.applyAncestorEditsDelta(loadManifest, nil, false)
	if err != nil {
		return nil, err
	}
	cache, err := r.objectCache()
	if err != nil {
		return nil, err
	}
	diff := make(map[string]*lazyfs.BaseEntry, len(delta))
	sizes := make(map[string]int64, len(delta))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for p, file := range delta {
		if err := ensureNotReservedGsPath(p); err != nil {
			return nil, err
		}
		if file == nil {
			diff[p] = nil
			continue
		}
		if workspace.IsSymlinkMode(file.Mode) {
			target, err := readSnapshotContent(authContext(ctx, cfg), blob, cache, sliceRef, file.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", p, err)
			}
			diff[p] = &lazyfs.BaseEntry{
				Path:        p,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: file.ContentHash,
				Target:      string(target),
			}
			continue
		}
		diff[p] = &lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(file.Mode),
			ContentHash: file.ContentHash,
		}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, file.ContentHash)
	}
	if err := r.resolveLazyDiffSizes(ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

func recordLazyEntrySizeCandidate(cache *clientcache.ObjectCache, sizes map[string]int64, unknown *[]string, hash string) {
	if _, known := sizes[hash]; known {
		return
	}
	if path, err := cache.Path(hash); err == nil && cache.Exists(hash) {
		if info, err := os.Stat(path); err == nil {
			sizes[hash] = info.Size()
			return
		}
	}
	sizes[hash] = -1
	*unknown = append(*unknown, hash)
}

func (r Runner) resolveLazyDiffSizes(
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg UserConfig,
	ws WorkspaceConfig,
	loadManifest func() (*lazyfs.Manifest, error),
	diff map[string]*lazyfs.BaseEntry,
	sizes map[string]int64,
	unknown []string,
) error {
	if len(unknown) > 0 && loadManifest != nil {
		if m, err := loadManifest(); err == nil && m != nil {
			// Check direct paths first in O(k), only scanning the full manifest
			// if any hash still remains unknown (e.g., renamed/copied content).
			for p, entry := range diff {
				if entry == nil || entry.Kind != lazyfs.KindFile || sizes[entry.ContentHash] >= 0 {
					continue
				}
				if baseEntry, ok := m.Lookup(p); ok && baseEntry.Kind == lazyfs.KindFile && baseEntry.ContentHash == entry.ContentHash {
					sizes[entry.ContentHash] = baseEntry.Size
				}
			}
			remaining := unknown[:0]
			for _, h := range unknown {
				if sizes[h] < 0 {
					remaining = append(remaining, h)
				}
			}
			if len(remaining) > 0 {
				m.Files(func(entry lazyfs.BaseEntry) {
					if entry.Kind == lazyfs.KindFile {
						if prev, exists := sizes[entry.ContentHash]; exists && prev < 0 {
							sizes[entry.ContentHash] = entry.Size
						}
					}
				})
				stillUnknown := remaining[:0]
				for _, h := range remaining {
					if sizes[h] < 0 {
						stillUnknown = append(stillUnknown, h)
					}
				}
				unknown = stillUnknown
			} else {
				unknown = nil
			}
		}
	}
	if len(unknown) > 0 {
		if conn == nil {
			return fmt.Errorf("connection is required to resolve file sizes")
		}
		blob := corev1.NewBlobServiceClient(conn)
		sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
		sort.Strings(unknown)
		const batchSize = 512
		for start := 0; start < len(unknown); start += batchSize {
			end := min(start+batchSize, len(unknown))
			res, err := blob.GetBlobStatus(authContext(ctx, cfg), &corev1.GetBlobStatusRequest{ContentHashes: unknown[start:end], Slice: sliceRef})
			if err != nil {
				return err
			}
			for _, record := range res.GetBlobs() {
				sizes[record.GetContentHash()] = record.GetSize()
			}
		}
	}
	for p, entry := range diff {
		if entry == nil || entry.Kind != lazyfs.KindFile {
			continue
		}
		size, ok := sizes[entry.ContentHash]
		if !ok {
			// Cross-base entries copied directly from sourceManifest already carry Size.
			continue
		}
		if size < 0 {
			return userError("content_unavailable", "the server has no content "+entry.ContentHash+" for "+p, "Run gs deps and gs cs show to check the changeset.")
		}
		entry.Size = size
	}
	return nil
}

// lazySnapshotDiff returns where snapshot differs from manifest, as
// lazyfs.FS.Switch takes it: files and symlinks the snapshot has differently,
// and nil for the manifest's files it does not have.
func (r Runner) lazySnapshotDiff(ctx context.Context, conn *grpc.ClientConn, cfg UserConfig, ws WorkspaceConfig, manifest *lazyfs.Manifest, snapshot BaseSnapshot) (map[string]*lazyfs.BaseEntry, error) {
	cache, err := r.objectCache()
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		sizes[entry.ContentHash] = entry.Size
	})
	diff := map[string]*lazyfs.BaseEntry{}
	var unknown []string
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	for p, file := range snapshot.Files {
		if err := ensureNotReservedGsPath(p); err != nil {
			return nil, err
		}
		entry, inBase := manifest.Lookup(p)
		if workspace.IsSymlinkMode(file.Mode) {
			if inBase && entry.Kind == lazyfs.KindSymlink && entry.ContentHash == file.ContentHash {
				continue
			}
			target, err := readSnapshotContent(authContext(ctx, cfg), blob, cache, sliceRef, file.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", p, err)
			}
			diff[p] = &lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindSymlink, Mode: lazyfs.ModeSymlink, Size: int64(len(target)), ContentHash: file.ContentHash, Target: string(target)}
			continue
		}
		if inBase && entry.Kind == lazyfs.KindFile && entry.ContentHash == file.ContentHash && sameWorkspaceMode(entry.Mode, file.Mode) {
			continue
		}
		diff[p] = &lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Mode: normalizedSnapshotMode(file.Mode), ContentHash: file.ContentHash}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, file.ContentHash)
	}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if _, ok := snapshot.Files[entry.Path]; !ok {
			diff[entry.Path] = nil
		}
	})
	if err := r.resolveLazyDiffSizes(ctx, conn, cfg, ws, nil, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// readSnapshotContent reads content by its hash: from the cache, else from
// the server, keeping a copy.
func readSnapshotContent(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, hash string) ([]byte, error) {
	if cache.Exists(hash) {
		return cache.Read(hash)
	}
	data, err := readBlobStreamBytes(ctx, blob, sliceRef, hash, 0, 0)
	if err != nil {
		return nil, err
	}
	cached, err := cache.PutBytes(data)
	if err != nil {
		return nil, err
	}
	if cached.ContentHash != hash {
		return nil, fmt.Errorf("content hash mismatch: got %s, want %s", cached.ContentHash, hash)
	}
	return data, nil
}
