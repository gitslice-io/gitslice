package mount

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// Moving a lazy workspace's layers (design/30_lazy_workspaces.md, "Moving the
// base"). gs sync, gs submit and the stack commands decide what a mounted
// workspace should show; its mount daemon, which owns the layers, applies
// that in one step and tells the kernel what changed. Paths nobody touched
// cost nothing: a new base is one listing, and a changeset's files become
// references, fetched only when something reads them.

// LazyWorkspace is a mounted lazy workspace, as a command sees it.
type LazyWorkspace struct {
	app          clibase.App
	deps         Deps
	ID           string
	Root         string
	Rec          mountd.Record
	Manifest     *lazyfs.Manifest
	LazyManifest bool
	EditsCache   *LazyEditsSnapshot
}

// NewLazyWorkspace constructs a LazyWorkspace handle for rec rooted at root.
func NewLazyWorkspace(app clibase.App, deps Deps, rec mountd.Record, root string) *LazyWorkspace {
	return &LazyWorkspace{
		app:  app,
		deps: deps,
		ID:   rec.ID,
		Root: root,
		Rec:  rec,
	}
}

// CurrentLazyWorkspace returns the lazy workspace enclosing app.Cwd(), or nil
// in an eager gs init workspace. Its manifest is loaded lazily only when a
// rebase or full snapshot diff needs it.
func CurrentLazyWorkspace(app clibase.App, deps Deps) (*LazyWorkspace, error) {
	root, err := workspaceRootFrom(app.Cwd())
	if err != nil {
		return nil, err
	}
	id := mountd.LazyWorkspaceID(root)
	if id == "" {
		return nil, nil
	}
	rec, err := ReadRecord(app, deps, id)
	if err != nil {
		return nil, err
	}
	return &LazyWorkspace{app: app, deps: deps, ID: id, Root: root, Rec: rec}, nil
}

// IsLazyTree reports whether lw uses on-demand directory tree loading.
func (lw *LazyWorkspace) IsLazyTree() bool {
	return lw != nil && (lw.Rec.LazyTree || IsLazyTreeEnv(lw.app.Getenv))
}

// LazyEditsSnapshot holds the result of a single "edits" IPC to the mount
// daemon, reusable across checkpointing, dirty checking, rebase, and switch
// within one command invocation.
type LazyEditsSnapshot struct {
	Raw        []lazyfs.Edit
	BaseCommit string
	BaseFiles  map[string]workspace.BaseSnapshotFile
	BaseDigest string
	LiveMount  bool
	Reported   any
}

// CachedLayerView adapts a DaemonLayerView with a pre-fetched LazyEditsSnapshot
// so edit sources avoid repeating the "edits" daemon IPC.
type CachedLayerView struct {
	Inner *DaemonLayerView
	Snap  *LazyEditsSnapshot
}

func (v CachedLayerView) EditsWithBase() ([]lazyfs.Edit, string, map[string]workspace.BaseSnapshotFile, string, bool, error) {
	return v.Snap.Raw, v.Snap.BaseCommit, v.Snap.BaseFiles, v.Snap.BaseDigest, v.Snap.LiveMount, nil
}

func (v CachedLayerView) Edits() ([]lazyfs.Edit, error) {
	return v.Snap.Raw, nil
}

func (v CachedLayerView) Base() *lazyfs.Manifest {
	return v.Inner.Base()
}

func (v CachedLayerView) ReadFile(ctx context.Context, p string) ([]byte, error) {
	return v.Inner.ReadFile(ctx, p)
}

func (v CachedLayerView) Redirects() []mountd.Redirect {
	return v.Inner.Redirects()
}

// BaseFilesFromControlReply converts daemon base-file metadata into workspace.BaseSnapshotFile map.
func BaseFilesFromControlReply(reply mountd.ControlReply) map[string]workspace.BaseSnapshotFile {
	if len(reply.BaseFiles) == 0 {
		return nil
	}
	baseFiles := make(map[string]workspace.BaseSnapshotFile, len(reply.BaseFiles))
	for k, f := range reply.BaseFiles {
		baseFiles[k] = workspace.BaseSnapshotFile{
			Path:        f.Path,
			RelPath:     f.RelPath,
			ContentHash: f.ContentHash,
			Mode:        f.Mode,
			Size:        f.Size,
		}
	}
	return baseFiles
}

// FetchEditsSnapshot fetches raw local-layer edits and base-file metadata from
// the live mount daemon in a single IPC call.
func (lw *LazyWorkspace) FetchEditsSnapshot() (*LazyEditsSnapshot, error) {
	reply, err := lw.Call(mountd.ControlRequest{Op: "edits"})
	if err != nil {
		return nil, err
	}
	if reply.BaseCommit != "" && reply.BaseCommit != lw.BaseCommit() {
		return nil, clibase.UserError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	return &LazyEditsSnapshot{
		Raw:        reply.Edits,
		BaseCommit: reply.BaseCommit,
		BaseFiles:  BaseFilesFromControlReply(reply),
		BaseDigest: reply.BaseFilesDigest,
		LiveMount:  true,
	}, nil
}

// FetchEditsSnapshotAllowOffline fetches raw edits from the mount daemon,
// falling back to offline local-layer inspection when the mount is unreachable.
func (lw *LazyWorkspace) FetchEditsSnapshotAllowOffline() (*LazyEditsSnapshot, error) {
	view := lw.LayerView()
	raw, baseCommit, baseFiles, baseDigest, liveMount, err := view.EditsWithBase()
	if err != nil {
		return nil, err
	}
	if liveMount && baseCommit != "" && baseCommit != lw.BaseCommit() {
		return nil, clibase.UserError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	if !liveMount && view.manifest != nil && lw.Manifest == nil {
		lw.Manifest = view.manifest
	}
	return &LazyEditsSnapshot{
		Raw:        raw,
		BaseCommit: baseCommit,
		BaseFiles:  baseFiles,
		BaseDigest: baseDigest,
		LiveMount:  liveMount,
	}, nil
}

// BaseCommit returns the workspace's current base commit ID.
func (lw *LazyWorkspace) BaseCommit() string {
	if lw.Manifest != nil {
		return lw.Manifest.CommitID()
	}
	return lw.Rec.BaseCommit
}

// BaseManifest loads and caches the workspace's base manifest.
func (lw *LazyWorkspace) BaseManifest() (*lazyfs.Manifest, error) {
	if lw.Manifest != nil {
		return lw.Manifest, nil
	}
	m, err := LoadManifest(lw.app, lw.deps, lw.Rec)
	if err != nil {
		return nil, err
	}
	lw.Manifest = m
	return m, nil
}

// Call sends a control request to lw's mount daemon, translating common errors.
func (lw *LazyWorkspace) Call(req mountd.ControlRequest) (mountd.ControlReply, error) {
	reply, err := CallDaemon(lw.app, lw.deps, lw.ID, req)
	if errors.Is(err, mountd.ErrUnreachable) {
		return reply, clibase.UserError("lazy_workspace_not_mounted", "cannot reach the mount of the lazy workspace at "+lw.Root+": "+err.Error(), "Mount it again: gs mount "+lw.Rec.Account+":"+lw.Rec.Slice+" "+lw.Root+".")
	}
	if err != nil && strings.Contains(err.Error(), lazyfs.ErrChanged.Error()) {
		return reply, clibase.UserError("workspace_changed", "files in the workspace changed while gs was moving it: "+err.Error(), "Nothing was changed; run the command again.")
	}
	return reply, err
}

// LayerView reads the workspace's layers through its daemon.
func (lw *LazyWorkspace) LayerView() *DaemonLayerView {
	return NewDaemonLayerView(lw.app, lw.deps, lw.Rec, lw.Root, lw.Manifest)
}

// LazyListingAt returns the slice's listing at commitID, stored where the daemon
// reads it when moving the workspace there. For LazyTree workspaces it loads
// only the root directory via ReadTrees/ListDirectory and attaches an on-demand
// RPCTreeLoader so gs sync never triggers a full Checkout listing download.
func LazyListingAt(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, lw *LazyWorkspace, commitID string) (*lazyfs.Manifest, error) {
	if lw.IsLazyTree() {
		return LazyTreeManifestAt(app, deps, ctx, conn, cfg, lw, commitID)
	}
	if commitID == lw.BaseCommit() {
		return lw.BaseManifest()
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	if deps.ReceiveCheckoutListingAt == nil {
		return nil, clibase.UserError("unsupported", "checkout listing callback is not configured", "")
	}
	checkout, err := deps.ReceiveCheckoutListingAt(deps.authContext(ctx, cfg), conn, lw.Rec.Ref(), commitID, cache)
	if err != nil {
		return nil, err
	}
	entries := mountd.ManifestEntries(checkout.Entries)
	manifest, err := lazyfs.NewManifest(checkout.CommitID, entries)
	if err != nil {
		return nil, err
	}
	if err := WriteManifest(ManifestPath(app, deps, lw.ID, checkout.CommitID), entries); err != nil {
		return nil, err
	}
	return manifest, nil
}

// LazyTreeManifestAt loads a lazy-tree manifest at commitID with an attached ConnTreeLoader.
func LazyTreeManifestAt(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, lw *LazyWorkspace, commitID string) (*lazyfs.Manifest, error) {
	if commitID == lw.BaseCommit() && lw.Manifest != nil && lw.LazyManifest {
		return lw.Manifest, nil
	}
	loader := mountd.NewConnTreeLoader(conn, lw.Rec.Ref(), mountd.WithTreeLoaderAuth(func(c context.Context) (context.Context, error) {
		return deps.authContext(c, cfg), nil
	}))
	var (
		rootEntries []lazyfs.BaseEntry
		err         error
	)
	if commitID == lw.BaseCommit() {
		if lw.Rec.LazyTree {
			rootEntries, err = mountd.ReadManifestEntries(ManifestPath(app, deps, lw.ID, commitID))
			if errors.Is(err, fs.ErrNotExist) {
				rootEntries, err = loader.ListDir(deps.authContext(ctx, cfg), commitID, "/")
			}
		} else {
			rootEntries, err = loader.ListDir(deps.authContext(ctx, cfg), commitID, "/")
		}
		if err != nil {
			return nil, err
		}
		manifest, err := lazyfs.NewLazyManifest(commitID, rootEntries, loader)
		if err != nil {
			return nil, err
		}
		lw.Manifest = manifest
		lw.LazyManifest = true
		return manifest, nil
	}
	rootEntries, err = loader.ListDir(deps.authContext(ctx, cfg), commitID, "/")
	if err != nil {
		return nil, err
	}
	manifest, err := lazyfs.NewLazyManifest(commitID, rootEntries, loader)
	if err != nil {
		return nil, err
	}
	if err := WriteManifest(ManifestPath(app, deps, lw.ID, commitID), rootEntries); err != nil {
		return nil, err
	}
	return manifest, nil
}

// PreloadLazyManifestEditDirs loads only the parent directories of locally
// edited paths in both oldManifest and newManifest so RPC/auth errors propagate
// loudly instead of being swallowed by Manifest.Lookup while untouched
// directories remain completely unloaded.
func PreloadLazyManifestEditDirs(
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

// RebaseLazyWorkspace moves a lazy workspace onto newManifest, keeping its
// local changes. resolve decides every change the new base also made to the
// same path (lazyfs.NeedsMerge); the daemon refuses the rebase if a decided
// path changed again meanwhile.
func RebaseLazyWorkspace(app clibase.App, deps Deps, lw *LazyWorkspace, newManifest *lazyfs.Manifest, resolve func(edit lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
	oldManifest, err := lw.BaseManifest()
	if err != nil {
		return mountd.ControlReply{}, err
	}
	editsSnap := lw.EditsCache
	if editsSnap == nil {
		editsSnap, err = lw.FetchEditsSnapshot()
		if err != nil {
			return mountd.ControlReply{}, err
		}
	}
	if deps.AutoCheckpoint != nil {
		deps.AutoCheckpoint(context.Background(), lw, "before gs moved the workspace to "+clibase.ShortID(newManifest.CommitID()), editsSnap)
	}
	resolutions := map[string]mountd.Resolution{}
	for _, edit := range editsSnap.Raw {
		if !lazyfs.NeedsMerge(edit, oldManifest, newManifest) {
			continue
		}
		res := resolve(edit)
		res.Ours = mountd.EditFingerprint(edit)
		resolutions[edit.Path] = res
	}
	reply, err := lw.Call(mountd.ControlRequest{Op: "rebase", Commit: newManifest.CommitID(), Resolutions: resolutions})
	if err != nil {
		return reply, err
	}
	lw.Manifest = newManifest
	lw.LazyManifest = lw.IsLazyTree()
	lw.Rec.BaseCommit = newManifest.CommitID()
	lw.EditsCache = nil
	return reply, nil
}

// SwitchOptions configures SwitchLazyWorkspaceWithDiff so callers can reuse
// pre-fetched edits, reported edit paths, and checkpoint state.
type SwitchOptions struct {
	EditsSnap                 *LazyEditsSnapshot
	ReportedEditPaths         map[string]bool
	ReportedPayload           any
	ExistingCheckpoints       any
	ExistingCheckpointsLoaded bool
	SkipAutoCheckpoint        bool
}

// SwitchLazyWorkspaceWithDiff applies a precomputed diff to a lazy workspace
// using at most one "edits" IPC (or zero if opts.EditsSnap / lw.EditsCache is
// already populated) and without expanding an N-entry BaseSnapshot.
func SwitchLazyWorkspaceWithDiff(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	lw *LazyWorkspace,
	ws workspace.Config,
	newManifest *lazyfs.Manifest,
	diff map[string]*lazyfs.BaseEntry,
	opts SwitchOptions,
) error {
	for p := range diff {
		if err := ensureNotReservedGsPath(p); err != nil {
			return err
		}
	}
	editsSnap := opts.EditsSnap
	if editsSnap == nil {
		editsSnap = lw.EditsCache
	}
	var err error
	if editsSnap == nil {
		editsSnap, err = lw.FetchEditsSnapshot()
		if err != nil {
			return err
		}
	}
	reportedPaths := opts.ReportedEditPaths
	reportedPayload := opts.ReportedPayload
	if reportedPaths == nil && deps.ComputeReportedEdits != nil {
		reportedPaths, reportedPayload, err = deps.ComputeReportedEdits(ctx, lw, ws, editsSnap)
		if err != nil {
			return err
		}
	}
	if !opts.SkipAutoCheckpoint && deps.TakeSwitchCheckpoint != nil {
		if err := deps.TakeSwitchCheckpoint(ctx, lw, ws, "before gs replaced the workspace's files", opts.ExistingCheckpoints, opts.ExistingCheckpointsLoaded, reportedPayload); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: no checkpoint before replacing the workspace's files: %v\n", err)
		}
	}
	var keep []string
	for _, edit := range editsSnap.Raw {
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
	if _, err := lw.Call(mountd.ControlRequest{Op: "switch", Commit: commit, Diff: diff, Keep: keep, Expect: editsSnap.Raw}); err != nil {
		return err
	}
	if newManifest != nil {
		lw.Manifest = newManifest
		lw.Rec.BaseCommit = newManifest.CommitID()
	}
	lw.EditsCache = nil
	return nil
}

// SwitchLazyWorkspace makes a lazy workspace show snapshot, every file of a
// changeset as gs switch writes them into a gs init workspace, over
// newManifest, or over the workspace's base when newManifest is nil. Untracked
// files that .gitignore covers stay; every other local change is replaced, so
// the caller checks first that there is none it would lose. Nothing is
// fetched but symlink targets, and the sizes of files neither the cache nor
// the base knows.
func SwitchLazyWorkspace(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lw *LazyWorkspace, newManifest *lazyfs.Manifest, snapshot workspace.BaseSnapshot) error {
	for p := range snapshot.Files {
		if err := ensureNotReservedGsPath(p); err != nil {
			return err
		}
	}
	manifest := newManifest
	var err error
	if manifest == nil {
		manifest, err = lw.BaseManifest()
		if err != nil {
			return err
		}
	}
	diff, err := LazySnapshotDiff(deps, ctx, conn, cfg, ws, manifest, snapshot)
	if err != nil {
		return err
	}
	return SwitchLazyWorkspaceWithDiff(app, deps, ctx, lw, ws, newManifest, diff, SwitchOptions{})
}
