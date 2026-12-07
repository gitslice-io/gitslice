package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/vfs/blame"
)

// Option configures an FS instance created by Open.
type Option func(*FS)

// WithBlameSnapshots enables caching computed blame snapshots in store.
func WithBlameSnapshots(store BlameSnapshotStore) Option {
	return func(fs *FS) {
		fs.blameSnapshots = store
	}
}

// WithClock overrides the wall clock used when stamping commits and refs.
func WithClock(now func() time.Time) Option {
	return func(fs *FS) {
		if now != nil {
			fs.now = now
		}
	}
}

// WithMaxLandingRetries overrides how many times Commit retries CAS contention.
func WithMaxLandingRetries(n int) Option {
	return func(fs *FS) {
		if n > 0 {
			fs.maxRetries = n
		}
	}
}

// WithUncachedTrees disables treestore's in-memory node cache.
func WithUncachedTrees() Option {
	return func(fs *FS) {
		fs.uncachedTrees = true
	}
}

// WithTreeStore injects an existing shared *treestore.Store (for example,
// gitslice-server's cached tree store) instead of creating a separate cache.
func WithTreeStore(trees *treestore.Store) Option {
	return func(fs *FS) {
		fs.customTrees = trees
	}
}

// WithMergeOptions configures default 3-way merge hooks and limits for Commit.
func WithMergeOptions(opts MergeOptions) Option {
	return func(fs *FS) {
		fs.mergeOpts = opts
	}
}

// FS is a Versioned File System supporting refs, immutable commits, Merkle
// tree reads and structural diffs, optimistic parallel commits, path-scoped
// views ("slices"), move-aware commit history, and line-level blame.
type FS struct {
	objects        objectstore.Store
	meta           MetaStore
	trees          *treestore.Store
	blameSnapshots BlameSnapshotStore
	now            func() time.Time
	maxRetries     int
	uncachedTrees  bool
	customTrees    *treestore.Store
	mergeOpts      MergeOptions
}

// Open constructs a Versioned File System backed by objects and meta.
// When WithTreeStore is supplied, objects may be nil (and will be inferred from
// the tree store's underlying object store when it satisfies objectstore.Store).
func Open(objects objectstore.Store, meta MetaStore, opts ...Option) (*FS, error) {
	if meta == nil {
		return nil, fmt.Errorf("vfs: metadata store is required")
	}
	fs := &FS{
		objects:    objects,
		meta:       meta,
		now:        func() time.Time { return time.Now().UTC() },
		maxRetries: DefaultMaxLandingRetries,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(fs)
		}
	}
	if fs.objects == nil && fs.customTrees != nil {
		if obj, ok := fs.customTrees.Objects().(objectstore.Store); ok {
			fs.objects = obj
		}
	}
	if fs.objects == nil && fs.customTrees == nil {
		return nil, fmt.Errorf("vfs: object store is required")
	}
	if fs.blameSnapshots == nil {
		if snap, ok := meta.(BlameSnapshotStore); ok {
			fs.blameSnapshots = snap
		}
	}
	switch {
	case fs.customTrees != nil:
		fs.trees = fs.customTrees
	case fs.uncachedTrees:
		fs.trees = treestore.NewUncached(fs.objects)
	default:
		fs.trees = treestore.New(fs.objects)
	}
	return fs, nil
}

// Objects returns the underlying content-addressed object store.
func (fs *FS) Objects() objectstore.Store { return fs.objects }

// Trees returns the underlying immutable Merkle tree store.
func (fs *FS) Trees() *treestore.Store { return fs.trees }

// Meta returns the underlying metadata store.
func (fs *FS) Meta() MetaStore { return fs.meta }

// GetRef returns the current state of refName (defaults to DefaultRef).
func (fs *FS) GetRef(ctx context.Context, refName string) (Ref, error) {
	if strings.TrimSpace(refName) == "" {
		refName = DefaultRef
	}
	return fs.meta.GetRef(ctx, refName)
}

// ResolveRevision resolves rev — either a commit ID, a ref name, or empty
// (which resolves DefaultRef) — into its Commit.
func (fs *FS) ResolveRevision(ctx context.Context, rev string) (Commit, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		rev = DefaultRef
	}
	if ref, err := fs.meta.GetRef(ctx, rev); err == nil {
		if ref.CommitID == "" {
			return Commit{RootTreeID: treestore.EmptyRootID()}, nil
		}
		return fs.meta.GetCommit(ctx, ref.CommitID)
	} else if !errors.Is(err, ErrNotFound) {
		return Commit{}, err
	}
	return fs.meta.GetCommit(ctx, rev)
}

func (fs *FS) rootTreeForRev(ctx context.Context, rev string) (Commit, string, error) {
	c, err := fs.ResolveRevision(ctx, rev)
	if err != nil {
		return Commit{}, "", err
	}
	rootID := c.RootTreeID
	if rootID == "" {
		rootID = treestore.EmptyRootID()
	}
	return c, rootID, nil
}

// Stat returns the tree entry metadata (file or directory) at rev and rawPath.
func (fs *FS) Stat(ctx context.Context, rev, rawPath string) (*treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(rawPath)
	if err != nil {
		return nil, err
	}
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	entry, err := fs.trees.GetEntry(ctx, rootID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entry, err
}

// ReadFile reads the full contents and metadata of the file at rev and rawPath.
func (fs *FS) ReadFile(ctx context.Context, rev, rawPath string) ([]byte, *treestore.FileEntry, error) {
	p, err := canonicalPath(rawPath)
	if err != nil {
		return nil, nil, err
	}
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, nil, err
	}
	entry, err := fs.trees.GetFile(ctx, rootID, p)
	if err != nil {
		if errors.Is(err, treestore.ErrNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	data, err := fs.readBlob(ctx, entry.ContentHash)
	if err != nil {
		return nil, nil, err
	}
	return data, entry, nil
}

// ListDir lists immediate children of the directory at rev and rawPath.
func (fs *FS) ListDir(ctx context.Context, rev, rawPath string) ([]treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(rawPath)
	if err != nil {
		return nil, err
	}
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListDirectory(ctx, rootID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// ListFiles recursively lists all files under prefix (or "/" for all files).
func (fs *FS) ListFiles(ctx context.Context, rev, prefix string) ([]treestore.FileEntry, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, err
	}
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListFiles(ctx, rootID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// StatAtTree returns the tree entry metadata at rootTreeID and rawPath.
func (fs *FS) StatAtTree(ctx context.Context, rootTreeID, rawPath string) (*treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(rawPath)
	if err != nil {
		return nil, err
	}
	entry, err := fs.trees.GetEntry(ctx, rootTreeID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entry, err
}

// GetFileAtTree returns file metadata at rootTreeID and rawPath without reading blob bytes.
func (fs *FS) GetFileAtTree(ctx context.Context, rootTreeID, rawPath string) (*treestore.FileEntry, error) {
	p, err := canonicalPath(rawPath)
	if err != nil {
		return nil, err
	}
	entry, err := fs.trees.GetFile(ctx, rootTreeID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entry, err
}

// ListDirAtTree lists immediate children of the directory at rootTreeID and rawPath.
func (fs *FS) ListDirAtTree(ctx context.Context, rootTreeID, rawPath string) ([]treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(rawPath)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListDirectory(ctx, rootTreeID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// ListFilesAtTree recursively lists all files under prefix at rootTreeID.
func (fs *FS) ListFilesAtTree(ctx context.Context, rootTreeID, prefix string) ([]treestore.FileEntry, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListFiles(ctx, rootTreeID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// ListTreeAtTree recursively lists all tree entries under prefix at rootTreeID.
func (fs *FS) ListTreeAtTree(ctx context.Context, rootTreeID, prefix string) ([]treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListTree(ctx, rootTreeID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// WalkTreeAtTree streams tree entries under prefix at rootTreeID in sorted
// order, starting strictly after afterPath when non-empty.
func (fs *FS) WalkTreeAtTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(treestore.TreeEntry) (bool, error)) error {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return err
	}
	err = fs.trees.WalkTree(ctx, rootTreeID, p, afterPath, visit)
	if errors.Is(err, treestore.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// WalkTree streams tree entries under prefix at rev in sorted order.
func (fs *FS) WalkTree(ctx context.Context, rev, prefix, afterPath string, visit func(treestore.TreeEntry) (bool, error)) error {
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return err
	}
	return fs.WalkTreeAtTree(ctx, rootID, prefix, afterPath, visit)
}

// ReadSubtreeAtTree returns a depth/node-bounded directory snapshot rooted at
// rawPath in rootTreeID, skipping any subtrees in opts.ExcludeTreeIDs and
// applying opts.PathFilter when set.
func (fs *FS) ReadSubtreeAtTree(ctx context.Context, rootTreeID, rawPath string, opts SubtreeOptions) (*SubtreeResult, error) {
	p, err := canonicalPathOrRoot(rawPath)
	if err != nil {
		return nil, err
	}
	res, err := fs.trees.ReadSubtree(ctx, rootTreeID, p, opts)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return res, err
}

// ReadSubtree returns a depth/node-bounded directory snapshot rooted at rawPath in rev.
func (fs *FS) ReadSubtree(ctx context.Context, rev, rawPath string, opts SubtreeOptions) (*SubtreeResult, error) {
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	return fs.ReadSubtreeAtTree(ctx, rootID, rawPath, opts)
}

// DiffAtTree computes structural differences between oldRootTreeID and
// newRootTreeID under prefix in O(changed subtrees).
func (fs *FS) DiffAtTree(ctx context.Context, oldRootTreeID, newRootTreeID, prefix string) ([]treestore.TreeEntry, []string, bool, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, nil, false, err
	}
	if oldRootTreeID == newRootTreeID {
		return nil, nil, true, nil
	}
	return fs.trees.DiffTree(ctx, oldRootTreeID, newRootTreeID, p)
}

// ListTree recursively lists all tree entries (files and directories) under prefix.
func (fs *FS) ListTree(ctx context.Context, rev, prefix string) ([]treestore.TreeEntry, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, err
	}
	_, rootID, err := fs.rootTreeForRev(ctx, rev)
	if err != nil {
		return nil, err
	}
	entries, err := fs.trees.ListTree(ctx, rootID, p)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrNotFound
	}
	return entries, err
}

// Diff computes structural differences between oldRev and newRev under prefix
// ("" or "/" diffs the entire tree) in O(changed subtrees).
func (fs *FS) Diff(ctx context.Context, oldRev, newRev, prefix string) (*TreeDiff, error) {
	p, err := canonicalPathOrRoot(prefix)
	if err != nil {
		return nil, err
	}
	oldCommit := Commit{RootTreeID: treestore.EmptyRootID()}
	if strings.TrimSpace(oldRev) != "" {
		oldCommit, err = fs.ResolveRevision(ctx, oldRev)
		if err != nil {
			return nil, err
		}
		if oldCommit.RootTreeID == "" {
			oldCommit.RootTreeID = treestore.EmptyRootID()
		}
	}
	newCommit, newRootID, err := fs.rootTreeForRev(ctx, newRev)
	if err != nil {
		return nil, err
	}
	changed, removed, ok, err := fs.trees.DiffTree(ctx, oldCommit.RootTreeID, newRootID, p)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &TreeDiff{OldCommitID: oldCommit.ID, NewCommitID: newCommit.ID}, nil
	}

	changes := make([]FileChange, 0, len(changed)+len(removed))
	for _, entry := range changed {
		if entry.Kind == "directory" {
			continue
		}
		fc := FileChange{
			Path:           entry.Path,
			Kind:           ChangeAdded,
			NewContentHash: entry.ContentHash,
			NewMode:        entry.Mode,
		}
		if prev, err := fs.trees.GetFile(ctx, oldCommit.RootTreeID, entry.Path); err == nil {
			fc.Kind = ChangeModified
			fc.OldContentHash = prev.ContentHash
			fc.OldMode = prev.Mode
		}
		changes = append(changes, fc)
	}
	for _, rem := range removed {
		if prev, err := fs.trees.GetFile(ctx, oldCommit.RootTreeID, rem); err == nil {
			changes = append(changes, FileChange{
				Path:           rem,
				Kind:           ChangeDeleted,
				OldContentHash: prev.ContentHash,
				OldMode:        prev.Mode,
			})
			continue
		}
		// If an entire directory subtree was removed, expand its deleted files.
		if files, err := fs.trees.ListFiles(ctx, oldCommit.RootTreeID, rem); err == nil {
			for _, prev := range files {
				changes = append(changes, FileChange{
					Path:           prev.Path,
					Kind:           ChangeDeleted,
					OldContentHash: prev.ContentHash,
					OldMode:        prev.Mode,
				})
			}
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })

	return &TreeDiff{
		OldCommitID: oldCommit.ID,
		NewCommitID: newCommit.ID,
		Changed:     changed,
		Removed:     removed,
		Changes:     changes,
	}, nil
}

// UnifiedDiff renders a unified text diff between oldRev and newRev for all
// changed files under prefix.
func (fs *FS) UnifiedDiff(ctx context.Context, oldRev, newRev, prefix string) (string, error) {
	td, err := fs.Diff(ctx, oldRev, newRev, prefix)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, ch := range td.Changes {
		var oldFile, newFile diffutil.File
		if ch.OldContentHash != "" {
			data, err := fs.readBlob(ctx, ch.OldContentHash)
			if err != nil {
				return "", err
			}
			oldFile = diffutil.File{Path: ch.Path, Data: data, Exists: true}
		}
		if ch.NewContentHash != "" {
			data, err := fs.readBlob(ctx, ch.NewContentHash)
			if err != nil {
				return "", err
			}
			newFile = diffutil.File{Path: ch.Path, Data: data, Exists: true}
		}
		b.WriteString(diffutil.UnifiedFileDiff(oldFile, newFile))
	}
	return b.String(), nil
}

// Blame computes per-line commit attribution for rawPath at rev, following file
// moves and consulting any configured BlameSnapshotStore.
func (fs *FS) Blame(ctx context.Context, rev, rawPath string) (*BlameResult, error) {
	p, err := canonicalPath(rawPath)
	if err != nil {
		return nil, err
	}
	commit, err := fs.ResolveRevision(ctx, rev)
	if err != nil {
		return nil, err
	}
	engine := &blame.Engine{
		History:   &vfsBlameReader{fs: fs},
		Objects:   fs.objects,
		Snapshots: fs.blameSnapshots,
	}
	return engine.Blame(ctx, commit.ID, p)
}

func (fs *FS) readBlob(ctx context.Context, contentHash string) ([]byte, error) {
	rc, err := fs.objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func canonicalPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: path contains NUL byte", ErrInvalidPath)
	}
	for _, seg := range strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path escapes root: %q", ErrInvalidPath, raw)
		}
	}
	p, err := paths.CanonicalPrefix(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	return p, nil
}

func canonicalPathOrRoot(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "/", nil
	}
	return canonicalPath(trimmed)
}
