package worktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// HydrateResult summarizes files materialized during workspace hydration.
type HydrateResult struct {
	FileCount   int  `json:"file_count"`
	CacheHits   int  `json:"cache_hits"`
	CacheMisses int  `json:"cache_misses"`
	CowClones   int  `json:"cow_clones,omitempty"`
	TreeCloned  bool `json:"tree_cloned,omitempty"`
}

type noopProgress struct{}

func (noopProgress) Add(int) {}
func (noopProgress) Finish() {}

func startHydrateProgress(ctx context.Context) transfer.ProgressSink {
	if transfer.StartProgressHook != nil {
		if p := transfer.StartProgressHook(ctx, "hydrating", "files", 0); p != nil {
			return p
		}
	}
	return noopProgress{}
}

// HydrateWorkspacePaths hydrates requested global or workspace-relative paths
// into the current workspace root.
func HydrateWorkspacePaths(ctx context.Context, h Host, conn *grpc.ClientConn, ws workspace.Config, commitID string, requested []string, cache *clientcache.ObjectCache) (HydrateResult, error) {
	return HydrateWith(ctx, h, conn, ws, commitID, cache, func(hyd *Hydrator) error {
		for _, requestedPath := range requested {
			globalPath, err := InputToGlobalPath(ws, requestedPath)
			if err != nil {
				return err
			}
			if err := hyd.HydratePath(ctx, globalPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// HydrateListing writes the files of a listing Checkout streamed: everything
// under the workspace's included paths. It operates on root directly so gs init
// can hydrate before writing .gs/slice.json.
func HydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws workspace.Config, checkout *ReceivedCheckout, cache *clientcache.ObjectCache) (HydrateResult, error) {
	entries := checkout.Entries
	fileCount := 0
	for _, entry := range entries {
		if entry.GetKind() == corev1.EntryKind_ENTRY_KIND_FILE {
			fileCount++
		}
	}
	treeKey := ""
	if cache != nil && fileCount > 0 {
		treeKey = workspace.TreeTemplateCacheKey(ws.SliceID, ws.DefinitionHash, checkout.CommitID, fileCount, ws.Layout, workspace.EffectiveRootPrefix(ws))
		if meta, ok, _ := workspace.TryCloneCachedTree(cache.Root(), treeKey, root); ok {
			return HydrateResult{
				FileCount:  meta.FileCount,
				CacheHits:  meta.FileCount,
				CowClones:  meta.CowClones,
				TreeCloned: true,
			}, nil
		}
	}
	res, err := HydrateWithRoot(ctx, conn, root, ws, checkout.CommitID, cache, true, func(h *Hydrator) error {
		h.fetched = checkout.Fetched
		for _, included := range ws.IncludedPaths {
			prefix := strings.TrimSuffix(included, "/") + "/"
			for _, entry := range entries {
				if strings.HasPrefix(entry.GetPath(), prefix) {
					if err := h.MakeDirectory(included); err != nil {
						return err
					}
					break
				}
			}
		}
		return h.AddListed(entries)
	})
	if err != nil {
		return res, err
	}
	if cache != nil && treeKey != "" && res.CowClones > 0 {
		workspace.SaveCachedTree(cache.Root(), treeKey, root, workspace.TreeTemplateMeta{
			SliceID:        ws.SliceID,
			DefinitionHash: ws.DefinitionHash,
			CommitID:       checkout.CommitID,
			FileCount:      res.FileCount,
			CowClones:      res.CowClones,
		})
	}
	return res, nil
}

// HydrateWith writes the files add queues (and those it lists below them),
// then records them in the base snapshot and the stat cache.
func HydrateWith(ctx context.Context, h Host, conn *grpc.ClientConn, ws workspace.Config, commitID string, cache *clientcache.ObjectCache, add func(*Hydrator) error) (HydrateResult, error) {
	root, err := h.workspaceRoot()
	if err != nil {
		return HydrateResult{}, err
	}
	return HydrateWithRoot(ctx, conn, root, ws, commitID, cache, false, add)
}

// HydrateWithRoot hydrates queued entries directly into root and updates
// .gs/base_snapshot and the stat cache.
func HydrateWithRoot(ctx context.Context, conn *grpc.ClientConn, root string, ws workspace.Config, commitID string, cache *clientcache.ObjectCache, fullSlice bool, add func(*Hydrator) error) (HydrateResult, error) {
	base, err := workspace.ReadBaseSnapshot(root)
	if err != nil {
		return HydrateResult{}, err
	}
	startedEmpty := len(base.Files) == 0
	if base.CommitID == "" {
		base.CommitID = commitID
	}
	if base.Files == nil {
		base.Files = map[string]workspace.BaseSnapshotFile{}
	}
	writer, err := workspace.NewConfinedWriter(root)
	if err != nil {
		return HydrateResult{}, TranslateWorkspaceError(err)
	}
	defer writer.Close()
	if startedEmpty && fullSlice {
		writer.SetFreshRoot(true)
	}

	repo := corev1.NewRepositoryServiceClient(conn)
	hydrator := Hydrator{
		Root:     root,
		WS:       ws,
		writer:   writer,
		repo:     repo,
		blob:     corev1.NewBlobServiceClient(conn),
		cache:    cache,
		commitID: commitID,
		base:     base,
		progress: startHydrateProgress(ctx),
	}
	defer hydrator.progress.Finish()
	if err := add(&hydrator); err != nil {
		return HydrateResult{}, err
	}
	if n := len(hydrator.pending); n > 0 {
		if len(hydrator.base.Files) == 0 {
			hydrator.base.Files = make(map[string]workspace.BaseSnapshotFile, n)
		}
		if hydrator.stats == nil {
			hydrator.stats = make(map[string]workspace.StatCacheEntry, n)
		}
	}
	if err := hydrator.materialize(ctx); err != nil {
		return HydrateResult{}, err
	}
	cacheRoot, snapKey := "", ""
	if fullSlice && startedEmpty && cache != nil {
		cacheRoot = cache.Root()
		snapKey = workspace.BaseSnapshotCacheKey(ws.SliceID, ws.DefinitionHash, hydrator.base.CommitID, len(hydrator.base.Files), ws.Layout, workspace.EffectiveRootPrefix(ws))
	}
	if err := workspace.WriteBaseSnapshotCached(root, hydrator.base, cacheRoot, snapKey); err != nil {
		return HydrateResult{}, err
	}
	// The files just written need not be hashed by the next scan.
	if len(hydrator.stats) > 0 {
		if startedEmpty {
			workspace.WriteStatCacheWithBase(root, hydrator.stats, hydrator.base.Files)
		} else {
			sc := workspace.ReadStatCacheWithBase(root, hydrator.base.Files)
			for rel, entry := range hydrator.stats {
				sc.Files[rel] = entry
			}
			workspace.WriteStatCacheWithBase(root, sc.Files, hydrator.base.Files)
		}
	}
	return hydrator.result, nil
}

// Hydrator queues tree entries and materializes them safely inside Root.
type Hydrator struct {
	Root     string
	WS       workspace.Config
	writer   *workspace.ConfinedWriter
	repo     corev1.RepositoryServiceClient
	blob     corev1.BlobServiceClient
	cache    *clientcache.ObjectCache
	commitID string
	base     workspace.BaseSnapshot
	result   HydrateResult
	progress transfer.ProgressSink
	// pending are the files HydratePath found; materialize writes them.
	pending []*corev1.TreeEntry
	// stats are the written files' stat cache entries, by relative path.
	stats map[string]workspace.StatCacheEntry
	// fetched are contents just downloaded into the cache (by Checkout);
	// they count as misses, not hits (true until counted).
	fetched map[string]bool
	// mu guards base, stats, and result while materialize's workers write files.
	mu sync.Mutex
}

// HydratePath recursively lists globalPath and queues its files for materialization.
func (h *Hydrator) HydratePath(ctx context.Context, globalPath string) error {
	// One recursive listing says what is at the path (a file lists as
	// itself) and everything under it (design/28_benchmarks.md).
	entries, recursive, err := ListDirectoryPages(ctx, h.repo, &corev1.ListDirectoryRequest{CommitId: h.commitID, Path: globalPath, PageSize: 10000, Recursive: true})
	if err != nil {
		return err
	}
	if !recursive {
		return fmt.Errorf("the server listed %s one level only; upgrade the server", globalPath)
	}
	if len(entries) == 1 && entries[0].Kind == corev1.EntryKind_ENTRY_KIND_FILE && entries[0].Path == globalPath {
		h.QueueFile(entries[0])
		return nil
	}
	if len(entries) == 0 {
		// An empty directory, or nothing there.
		resolved, err := h.repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: h.commitID, Path: globalPath})
		if grpcstatus.Code(err) == codes.NotFound || (err == nil && resolved.GetEntry().GetKind() != corev1.EntryKind_ENTRY_KIND_DIRECTORY) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if err := h.MakeDirectory(globalPath); err != nil {
		return err
	}
	return h.AddListed(entries)
}

// AddListed queues a recursive listing's files and creates its directories.
func (h *Hydrator) AddListed(entries []*corev1.TreeEntry) error {
	for _, entry := range entries {
		switch entry.GetKind() {
		case corev1.EntryKind_ENTRY_KIND_FILE:
			h.QueueFile(entry)
		case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
			if err := h.MakeDirectory(entry.GetPath()); err != nil {
				return err
			}
		}
	}
	return nil
}

// MakeDirectory ensures globalPath exists inside the confined workspace root.
func (h *Hydrator) MakeDirectory(globalPath string) error {
	if strings.TrimSpace(globalPath) == "/" {
		return nil
	}
	rel, err := RelPath(h.WS, globalPath)
	if err != nil {
		return err
	}
	if rel == "" {
		return nil
	}
	_, err = h.writer.EnsureDir(rel)
	return TranslateWorkspaceError(err)
}

// QueueFile adds a file for materialize to write.
func (h *Hydrator) QueueFile(entry *corev1.TreeEntry) {
	h.pending = append(h.pending, entry)
}

func (h *Hydrator) fileRelAndMode(entry *corev1.TreeEntry) (string, uint32, error) {
	rel, err := RelPath(h.WS, entry.Path)
	if err != nil {
		return "", 0, err
	}
	if rel == "" {
		return "", 0, UserError("outside_slice", "path is outside the workspace slice: "+entry.Path, "Use a file path under the workspace's bound slice.")
	}
	if err := EnsureNotReservedGsPath(rel); err != nil {
		return "", 0, err
	}
	mode := uint32(entry.Mode)
	if mode == 0 {
		mode = 0o100644
	}
	return rel, mode, nil
}

// FileTarget validates entry's path, ensures its parent directory exists inside
// Root, and returns (relPath, absTargetPath, mode).
func (h *Hydrator) FileTarget(entry *corev1.TreeEntry) (string, string, uint32, error) {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return "", "", 0, err
	}
	parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if h.writer != nil {
		if _, err := h.writer.EnsureDir(parentRel); err != nil {
			return "", "", 0, TranslateWorkspaceError(err)
		}
	} else if _, err := EnsureConfinedDir(h.Root, parentRel); err != nil {
		return "", "", 0, err
	}
	target := filepath.Join(h.Root, filepath.FromSlash(rel))
	return rel, target, mode, nil
}

func (h *Hydrator) writeFile(entry *corev1.TreeEntry, data []byte) error {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return err
	}
	target, info, _, err := h.writer.WriteFromReader(rel, mode, bytes.NewReader(data))
	if err != nil {
		return TranslateWorkspaceError(err)
	}
	h.recordFile(entry, rel, target, info, mode, int64(len(data)), false)
	return nil
}

type recordedHydrateFile struct {
	entry   *corev1.TreeEntry
	rel     string
	stat    workspace.StatCacheEntry
	hasStat bool
	mode    uint32
	size    int64
	cloned  bool
}

func (h *Hydrator) cloneCachedFileRecord(entry *corev1.TreeEntry, srcPath string, srcInfo os.FileInfo, size int64) (recordedHydrateFile, error) {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return recordedHydrateFile{}, err
	}
	target, info, cloned, err := h.writer.CloneFromFileWithInfo(rel, mode, srcPath, srcInfo)
	if err != nil {
		return recordedHydrateFile{}, TranslateWorkspaceError(err)
	}
	if info == nil {
		info, _ = os.Lstat(target)
	}
	if info != nil && info.Mode().IsRegular() {
		size = info.Size()
	}
	rec := recordedHydrateFile{
		entry:  entry,
		rel:    rel,
		mode:   mode,
		size:   size,
		cloned: cloned,
	}
	if info != nil {
		if stat, ok := workspace.StatCacheEntryFor(info, entry.ContentHash); ok {
			rec.stat = stat
			rec.hasStat = true
		}
	}
	return rec, nil
}

func (h *Hydrator) recordFileBatch(batch []recordedHydrateFile) {
	if len(batch) == 0 {
		return
	}
	h.mu.Lock()
	if h.stats == nil {
		h.stats = make(map[string]workspace.StatCacheEntry, len(batch))
	}
	for _, rec := range batch {
		if rec.hasStat {
			h.stats[rec.rel] = rec.stat
		}
		h.base.Files[rec.entry.Path] = workspace.BaseSnapshotFile{
			Path:        rec.entry.Path,
			RelPath:     rec.rel,
			ContentHash: rec.entry.ContentHash,
			Mode:        rec.mode,
			Size:        rec.size,
		}
		h.result.FileCount++
		if rec.cloned {
			h.result.CowClones++
		}
	}
	h.mu.Unlock()
	if h.progress != nil {
		h.progress.Add(len(batch))
	}
}

func (h *Hydrator) cloneCachedFile(entry *corev1.TreeEntry, srcPath string, srcInfo os.FileInfo, size int64) error {
	rec, err := h.cloneCachedFileRecord(entry, srcPath, srcInfo, size)
	if err != nil {
		return err
	}
	h.recordFileBatch([]recordedHydrateFile{rec})
	return nil
}

func (h *Hydrator) writeLargeFile(ctx context.Context, entry *corev1.TreeEntry) error {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return err
	}
	target, info, size, cloned, err := h.hydrateLargeFile(ctx, entry, rel, mode)
	if err != nil {
		return err
	}
	h.recordFile(entry, rel, target, info, mode, size, cloned)
	return nil
}

func (h *Hydrator) recordFile(entry *corev1.TreeEntry, rel, target string, info os.FileInfo, mode uint32, size int64, cloned bool) {
	if info == nil {
		info, _ = os.Lstat(target)
	}
	h.mu.Lock()
	if info != nil {
		if stat, ok := workspace.StatCacheEntryFor(info, entry.ContentHash); ok {
			if h.stats == nil {
				h.stats = map[string]workspace.StatCacheEntry{}
			}
			h.stats[rel] = stat
		}
	}
	h.base.Files[entry.Path] = workspace.BaseSnapshotFile{
		Path:        entry.Path,
		RelPath:     rel,
		ContentHash: entry.ContentHash,
		Mode:        mode,
		Size:        size,
	}
	h.result.FileCount++
	if cloned {
		h.result.CowClones++
	}
	h.mu.Unlock()
	if h.progress != nil {
		h.progress.Add(1)
	}
}
