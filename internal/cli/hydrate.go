package cli

import (
	"bytes"
	"context"
	"fmt"
	"gitslice.io/gitslice/internal/cli/clibase"
	"gitslice.io/gitslice/internal/workspace"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type hydrateResult struct {
	FileCount   int  `json:"file_count"`
	CacheHits   int  `json:"cache_hits"`
	CacheMisses int  `json:"cache_misses"`
	CowClones   int  `json:"cow_clones,omitempty"`
	TreeCloned  bool `json:"tree_cloned,omitempty"`
}

func (r Runner) hydrateWorkspacePaths(ctx context.Context, conn *grpc.ClientConn, ws WorkspaceConfig, commitID string, requested []string, cache *clientcache.ObjectCache) (hydrateResult, error) {
	return r.hydrateWith(ctx, conn, ws, commitID, cache, func(h *workspaceHydrator) error {
		for _, requestedPath := range requested {
			globalPath, err := workspaceInputToGlobalPath(ws, requestedPath)
			if err != nil {
				return err
			}
			if err := h.hydratePath(ctx, globalPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// hydrateListing writes the files of a listing Checkout streamed: everything
// under the workspace's included paths. It operates on root directly so gs init
// can hydrate before writing .gs/slice.json.
func (r Runner) hydrateListing(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, checkout *receivedCheckout, cache *clientcache.ObjectCache) (hydrateResult, error) {
	entries := checkout.entries
	fileCount := 0
	for _, entry := range entries {
		if entry.GetKind() == corev1.EntryKind_ENTRY_KIND_FILE {
			fileCount++
		}
	}
	treeKey := ""
	if cache != nil && fileCount > 0 {
		treeKey = workspace.TreeTemplateCacheKey(ws.SliceID, ws.DefinitionHash, checkout.commitID, fileCount)
		if meta, ok, _ := workspace.TryCloneCachedTree(cache.Root(), treeKey, root); ok {
			return hydrateResult{
				FileCount:  meta.FileCount,
				CacheHits:  meta.FileCount,
				CowClones:  meta.CowClones,
				TreeCloned: true,
			}, nil
		}
	}
	res, err := r.hydrateWithRoot(ctx, conn, root, ws, checkout.commitID, cache, true, func(h *workspaceHydrator) error {
		h.fetched = checkout.fetched
		for _, included := range ws.IncludedPaths {
			prefix := strings.TrimSuffix(included, "/") + "/"
			for _, entry := range entries {
				if strings.HasPrefix(entry.GetPath(), prefix) {
					if err := h.makeDirectory(included); err != nil {
						return err
					}
					break
				}
			}
		}
		return h.addListed(entries)
	})
	if err != nil {
		return res, err
	}
	if cache != nil && treeKey != "" && res.CowClones > 0 {
		workspace.SaveCachedTree(cache.Root(), treeKey, root, workspace.TreeTemplateMeta{
			SliceID:        ws.SliceID,
			DefinitionHash: ws.DefinitionHash,
			CommitID:       checkout.commitID,
			FileCount:      res.FileCount,
			CowClones:      res.CowClones,
		})
	}
	return res, nil
}

// hydrateWith writes the files add queues (and those it lists below them),
// then records them in the base snapshot and the stat cache.
func (r Runner) hydrateWith(ctx context.Context, conn *grpc.ClientConn, ws WorkspaceConfig, commitID string, cache *clientcache.ObjectCache, add func(*workspaceHydrator) error) (hydrateResult, error) {
	root, err := r.workspaceRoot()
	if err != nil {
		return hydrateResult{}, err
	}
	return r.hydrateWithRoot(ctx, conn, root, ws, commitID, cache, false, add)
}

func (r Runner) hydrateWithRoot(ctx context.Context, conn *grpc.ClientConn, root string, ws WorkspaceConfig, commitID string, cache *clientcache.ObjectCache, fullSlice bool, add func(*workspaceHydrator) error) (hydrateResult, error) {
	base, err := workspace.ReadBaseSnapshot(root)
	if err != nil {
		return hydrateResult{}, err
	}
	startedEmpty := len(base.Files) == 0
	if base.CommitID == "" {
		base.CommitID = commitID
	}
	if base.Files == nil {
		base.Files = map[string]BaseSnapshotFile{}
	}
	writer, err := workspace.NewConfinedWriter(root)
	if err != nil {
		return hydrateResult{}, translateWorkspaceError(err)
	}
	defer writer.Close()
	if startedEmpty && fullSlice {
		writer.SetFreshRoot(true)
	}

	repo := corev1.NewRepositoryServiceClient(conn)
	hydrator := workspaceHydrator{
		runner:   r,
		root:     root,
		writer:   writer,
		repo:     repo,
		blob:     corev1.NewBlobServiceClient(conn),
		cache:    cache,
		ws:       ws,
		commitID: commitID,
		base:     base,
		progress: startProgress(ctx, "hydrating", "files", 0),
	}
	defer hydrator.progress.Finish()
	if err := add(&hydrator); err != nil {
		return hydrateResult{}, err
	}
	if n := len(hydrator.pending); n > 0 {
		if len(hydrator.base.Files) == 0 {
			hydrator.base.Files = make(map[string]BaseSnapshotFile, n)
		}
		if hydrator.stats == nil {
			hydrator.stats = make(map[string]workspace.StatCacheEntry, n)
		}
	}
	if err := hydrator.materialize(ctx); err != nil {
		return hydrateResult{}, err
	}
	cacheRoot, snapKey := "", ""
	if fullSlice && startedEmpty && cache != nil {
		cacheRoot = cache.Root()
		snapKey = workspace.BaseSnapshotCacheKey(ws.SliceID, ws.DefinitionHash, hydrator.base.CommitID, len(hydrator.base.Files))
	}
	if err := workspace.WriteBaseSnapshotCached(root, hydrator.base, cacheRoot, snapKey); err != nil {
		return hydrateResult{}, err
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

type workspaceHydrator struct {
	runner   Runner
	root     string
	writer   *workspace.ConfinedWriter
	repo     corev1.RepositoryServiceClient
	blob     corev1.BlobServiceClient
	cache    *clientcache.ObjectCache
	ws       WorkspaceConfig
	commitID string
	base     BaseSnapshot
	result   hydrateResult
	progress *clibase.ProgressReporter
	// pending are the files hydratePath found; materialize writes them.
	pending []*corev1.TreeEntry
	// stats are the written files' stat cache entries, by relative path.
	stats map[string]workspace.StatCacheEntry
	// fetched are contents just downloaded into the cache (by Checkout);
	// they count as misses, not hits (true until counted).
	fetched map[string]bool
	// mu guards base, stats, and result while materialize's workers write files.
	mu sync.Mutex
}

func (h *workspaceHydrator) hydratePath(ctx context.Context, globalPath string) error {
	// One recursive listing says what is at the path (a file lists as
	// itself) and everything under it (design/28_benchmarks.md).
	entries, recursive, err := listDirectoryPages(ctx, h.repo, &corev1.ListDirectoryRequest{CommitId: h.commitID, Path: globalPath, PageSize: 10000, Recursive: true})
	if err != nil {
		return err
	}
	if !recursive {
		return fmt.Errorf("the server listed %s one level only; upgrade the server", globalPath)
	}
	if len(entries) == 1 && entries[0].Kind == corev1.EntryKind_ENTRY_KIND_FILE && entries[0].Path == globalPath {
		h.queueFile(entries[0])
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
	if err := h.makeDirectory(globalPath); err != nil {
		return err
	}
	return h.addListed(entries)
}

// addListed queues a recursive listing's files and creates its directories.
func (h *workspaceHydrator) addListed(entries []*corev1.TreeEntry) error {
	for _, entry := range entries {
		switch entry.GetKind() {
		case corev1.EntryKind_ENTRY_KIND_FILE:
			h.queueFile(entry)
		case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
			if err := h.makeDirectory(entry.GetPath()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *workspaceHydrator) makeDirectory(globalPath string) error {
	if strings.TrimSpace(globalPath) == "/" {
		return nil
	}
	rel, err := workspaceRelPath(h.ws, globalPath)
	if err != nil {
		return err
	}
	_, err = h.writer.EnsureDir(rel)
	return translateWorkspaceError(err)
}

// queueFile adds a file for materialize to write.
func (h *workspaceHydrator) queueFile(entry *corev1.TreeEntry) {
	h.pending = append(h.pending, entry)
}

func (h *workspaceHydrator) fileRelAndMode(entry *corev1.TreeEntry) (string, uint32, error) {
	rel, err := workspaceRelPath(h.ws, entry.Path)
	if err != nil {
		return "", 0, err
	}
	if err := ensureNotReservedGsPath(rel); err != nil {
		return "", 0, err
	}
	mode := uint32(entry.Mode)
	if mode == 0 {
		mode = 0o100644
	}
	return rel, mode, nil
}

func (h *workspaceHydrator) fileTarget(entry *corev1.TreeEntry) (string, string, uint32, error) {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return "", "", 0, err
	}
	parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if h.writer != nil {
		if _, err := h.writer.EnsureDir(parentRel); err != nil {
			return "", "", 0, translateWorkspaceError(err)
		}
	} else if _, err := ensureConfinedDir(h.root, parentRel); err != nil {
		return "", "", 0, err
	}
	target := filepath.Join(h.root, filepath.FromSlash(rel))
	return rel, target, mode, nil
}

func (h *workspaceHydrator) writeFile(entry *corev1.TreeEntry, data []byte) error {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return err
	}
	target, info, _, err := h.writer.WriteFromReader(rel, mode, bytes.NewReader(data))
	if err != nil {
		return translateWorkspaceError(err)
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

func (h *workspaceHydrator) cloneCachedFileRecord(entry *corev1.TreeEntry, srcPath string, srcInfo os.FileInfo, size int64) (recordedHydrateFile, error) {
	rel, mode, err := h.fileRelAndMode(entry)
	if err != nil {
		return recordedHydrateFile{}, err
	}
	target, info, cloned, err := h.writer.CloneFromFileWithInfo(rel, mode, srcPath, srcInfo)
	if err != nil {
		return recordedHydrateFile{}, translateWorkspaceError(err)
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

func (h *workspaceHydrator) recordFileBatch(batch []recordedHydrateFile) {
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
		h.base.Files[rec.entry.Path] = BaseSnapshotFile{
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
	h.progress.Add(len(batch))
}

func (h *workspaceHydrator) cloneCachedFile(entry *corev1.TreeEntry, srcPath string, srcInfo os.FileInfo, size int64) error {
	rec, err := h.cloneCachedFileRecord(entry, srcPath, srcInfo, size)
	if err != nil {
		return err
	}
	h.recordFileBatch([]recordedHydrateFile{rec})
	return nil
}

func (h *workspaceHydrator) writeLargeFile(ctx context.Context, entry *corev1.TreeEntry) error {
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

func (h *workspaceHydrator) recordFile(entry *corev1.TreeEntry, rel, target string, info os.FileInfo, mode uint32, size int64, cloned bool) {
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
	h.base.Files[entry.Path] = BaseSnapshotFile{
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
	h.progress.Add(1)
}

// writeWorkspaceFile materializes one file. A symlink whose target is a
// safe relative path inside the workspace becomes a real symlink (its content
// is the link target, as in Git). Other symlinks are written as regular files
// containing the target; the workspace scan treats that fallback as unchanged.
// A regular file never writes through an existing symlink at the same path.
func writeWorkspaceFile(target string, mode uint32, r io.Reader) (int64, error) {
	root, rel, err := workspace.InferConfiningRootForTarget(target)
	if err != nil {
		return 0, err
	}
	_, n, err := writeConfinedWorkspaceFile(root, rel, mode, r)
	return n, err
}
