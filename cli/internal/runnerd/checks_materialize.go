package runnerd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

const (
	CheckMaterializePageSize        = 1000
	CheckMaterializeDirConcurrency  = 32
	CheckMaterializeReadConcurrency = 32
)

type RepoClient interface {
	ListDirectory(ctx context.Context, req *corev1.ListDirectoryRequest, opts ...grpc.CallOption) (*corev1.ListDirectoryResponse, error)
	ReadFile(ctx context.Context, req *corev1.ReadFileRequest, opts ...grpc.CallOption) (*corev1.ReadFileResponse, error)
}

type BatchReadClient interface {
	ReadFiles(ctx context.Context, req *corev1.ReadFilesRequest, opts ...grpc.CallOption) (*corev1.ReadFilesResponse, error)
}

type BatchReadTarget struct {
	Path        string
	ContentHash string
	Size        int64
}

type BatchFetcherFunc func(ctx context.Context, repo BatchReadClient, cache *clientcache.ObjectCache, rootTreeID string, targets []BatchReadTarget, workers int) error

type CheckTreeWriter struct {
	EnsureDir func(root, relDir string) (string, error)
	WriteFile func(root, rel string, mode uint32, r io.Reader) (string, int64, error)
}

func MaterializeCheckTree(ctx context.Context, repo RepoClient, cache *clientcache.ObjectCache, fetchBatch BatchFetcherFunc, writer CheckTreeWriter, rootTreeID string, paths []string, destRoot string) error {
	if repo == nil {
		return fmt.Errorf("repository client is required")
	}
	if strings.TrimSpace(rootTreeID) == "" {
		return fmt.Errorf("root tree id is required")
	}
	if strings.TrimSpace(destRoot) == "" {
		return fmt.Errorf("destination root is required")
	}
	prefixes, err := NormalizeCheckMaterializePrefixes(paths)
	if err != nil {
		return err
	}
	if len(prefixes) == 0 {
		prefixes = []string{"/"}
	}
	plan, err := fetchCheckTreePlan(ctx, repo, cache, fetchBatch, rootTreeID, prefixes)
	if err != nil {
		return err
	}
	return materializeCheckTreePlan(ctx, repo, cache, writer, rootTreeID, plan, destRoot)
}

func fetchCheckTreePlan(
	ctx context.Context,
	repo RepoClient,
	cache *clientcache.ObjectCache,
	fetchBatch BatchFetcherFunc,
	rootTreeID string,
	prefixes []string,
) (*CheckMaterializePlan, error) {
	tree, ok := repo.(CheckTreeRepoClient)
	if !ok {
		tree = CheckTreeRepoClient{Inner: repo}
	}
	plan := NewCheckMaterializePlan()
	err := tree.StreamTree(ctx, rootTreeID, prefixes, plan, cache)
	switch {
	case errors.Is(err, ErrNoTreeCheckout):
		plan = NewCheckMaterializePlan()
		if err := walkCheckTree(ctx, repo, rootTreeID, prefixes, plan); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	files := plan.SortedFiles()
	if err := prefetchCheckFiles(ctx, repo, cache, fetchBatch, rootTreeID, files); err != nil {
		return nil, err
	}
	return plan, nil
}

func materializeCheckTreePlan(
	ctx context.Context,
	repo RepoClient,
	cache *clientcache.ObjectCache,
	writer CheckTreeWriter,
	rootTreeID string,
	plan *CheckMaterializePlan,
	destRoot string,
) error {
	var cw *workspace.ConfinedWriter
	if writer.EnsureDir == nil || writer.WriteFile == nil {
		var err error
		cw, err = workspace.NewConfinedWriter(destRoot)
		if err != nil {
			return err
		}
		defer cw.Close()
	}

	for _, dir := range plan.SortedDirs() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir == "/" {
			if writer.EnsureDir != nil {
				if _, err := writer.EnsureDir(destRoot, "."); err != nil {
					return err
				}
			} else if _, err := cw.EnsureDir("."); err != nil {
				return err
			}
			continue
		}
		if _, err := CheckTreeLocalPath(destRoot, dir); err != nil {
			return err
		}
		if writer.EnsureDir != nil {
			if _, err := writer.EnsureDir(destRoot, dir); err != nil {
				return err
			}
		} else if _, err := cw.EnsureDir(dir); err != nil {
			return err
		}
	}

	files := plan.SortedFiles()
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(CheckMaterializeReadConcurrency)
	for _, entry := range files {
		entry := entry
		g.Go(func() error {
			return materializeCheckFile(groupCtx, repo, cache, writer, cw, rootTreeID, entry, destRoot)
		})
	}
	return g.Wait()
}

func walkCheckTree(ctx context.Context, repo RepoClient, rootTreeID string, prefixes []string, plan *CheckMaterializePlan) error {
	for _, prefix := range prefixes {
		if prefix == "/" {
			if err := materializeCheckDirectory(ctx, repo, rootTreeID, "/", plan); err != nil {
				return err
			}
			continue
		}
		entry, err := lookupCheckTreeEntry(ctx, repo, rootTreeID, prefix)
		if err != nil {
			return err
		}
		switch entry.GetKind() {
		case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
			entryPath, err := entryLogicalPath(entry)
			if err != nil {
				return err
			}
			if err := materializeCheckDirectory(ctx, repo, rootTreeID, entryPath, plan); err != nil {
				return err
			}
		case corev1.EntryKind_ENTRY_KIND_FILE:
			if err := plan.AddFile(entry); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported check tree entry kind for %s: %s", prefix, entryKindName(entry.GetKind()))
		}
	}
	return nil
}

func materializeCheckDirectory(ctx context.Context, repo RepoClient, rootTreeID, dir string, plan *CheckMaterializePlan) error {
	if plan == nil {
		return fmt.Errorf("check materialize plan is required")
	}
	dir, err := NormalizeCheckMaterializePath(dir)
	if err != nil {
		return err
	}
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(CheckMaterializeDirConcurrency)
	g.Go(func() error {
		return materializeCheckDirectoryWalk(groupCtx, g, repo, rootTreeID, dir, plan)
	})
	return g.Wait()
}

func materializeCheckDirectoryWalk(ctx context.Context, g *errgroup.Group, repo RepoClient, rootTreeID, dir string, plan *CheckMaterializePlan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := plan.AddDir(dir); err != nil {
		return err
	}
	entries, err := listCheckDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
		RootTreeId: rootTreeID,
		Path:       logicalAbsPath(dir),
		PageSize:   CheckMaterializePageSize,
	})
	if err != nil {
		return err
	}
	var subdirs []string
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		switch entry.GetKind() {
		case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
			entryPath, err := entryLogicalPath(entry)
			if err != nil {
				return err
			}
			subdirs = append(subdirs, entryPath)
		case corev1.EntryKind_ENTRY_KIND_FILE:
			if err := plan.AddFile(entry); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported check tree entry kind for %s: %s", entry.GetPath(), entryKindName(entry.GetKind()))
		}
	}
	for _, subdir := range subdirs {
		subdir := subdir
		if g.TryGo(func() error {
			return materializeCheckDirectoryWalk(ctx, g, repo, rootTreeID, subdir, plan)
		}) {
			continue
		}
		if err := materializeCheckDirectoryWalk(ctx, g, repo, rootTreeID, subdir, plan); err != nil {
			return err
		}
	}
	return nil
}

type CheckMaterializePlan struct {
	mu    sync.Mutex
	dirs  map[string]struct{}
	files map[string]*corev1.TreeEntry
}

func NewCheckMaterializePlan() *CheckMaterializePlan {
	return &CheckMaterializePlan{
		dirs:  map[string]struct{}{},
		files: map[string]*corev1.TreeEntry{},
	}
}

func (p *CheckMaterializePlan) AddDir(dir string) error {
	dir, err := NormalizeCheckMaterializePath(dir)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dirs[dir] = struct{}{}
	return nil
}

func (p *CheckMaterializePlan) AddFile(entry *corev1.TreeEntry) error {
	entryPath, err := entryLogicalPath(entry)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.files[entryPath] = entry
	p.dirs[checkMaterializeParentDir(entryPath)] = struct{}{}
	return nil
}

func (p *CheckMaterializePlan) SortedDirs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.dirs))
	for dir := range p.dirs {
		out = append(out, dir)
	}
	sort.Slice(out, func(i, j int) bool {
		leftDepth := checkPathDepth(out[i])
		rightDepth := checkPathDepth(out[j])
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		return out[i] < out[j]
	})
	return out
}

func (p *CheckMaterializePlan) SortedFiles() []*corev1.TreeEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	paths := make([]string, 0, len(p.files))
	for filePath := range p.files {
		paths = append(paths, filePath)
	}
	sort.Strings(paths)
	out := make([]*corev1.TreeEntry, 0, len(paths))
	for _, filePath := range paths {
		out = append(out, p.files[filePath])
	}
	return out
}

func prefetchCheckFiles(ctx context.Context, repo RepoClient, cache *clientcache.ObjectCache, fetchBatch BatchFetcherFunc, rootTreeID string, files []*corev1.TreeEntry) error {
	rf, ok := repo.(BatchReadClient)
	if !ok || cache == nil || fetchBatch == nil {
		return nil
	}
	if tree, isTree := repo.(CheckTreeRepoClient); isTree {
		if _, hasBatch := tree.Inner.(BatchReadClient); !hasBatch {
			return nil
		}
	}
	seen := make(map[string]struct{}, len(files))
	var targets []BatchReadTarget
	for _, entry := range files {
		hash := entry.GetContentHash()
		if hash == "" {
			continue
		}
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		if cache.Exists(hash) {
			continue
		}
		entryPath, err := entryLogicalPath(entry)
		if err != nil {
			return err
		}
		targets = append(targets, BatchReadTarget{Path: logicalAbsPath(entryPath), ContentHash: hash, Size: entry.GetSize()})
	}
	if len(targets) == 0 {
		return nil
	}
	return fetchBatch(ctx, rf, cache, rootTreeID, targets, CheckMaterializeReadConcurrency/8)
}

func materializeCheckFile(
	ctx context.Context,
	repo RepoClient,
	cache *clientcache.ObjectCache,
	writer CheckTreeWriter,
	cw *workspace.ConfinedWriter,
	rootTreeID string,
	entry *corev1.TreeEntry,
	destRoot string,
) error {
	entryPath, err := entryLogicalPath(entry)
	if err != nil {
		return err
	}
	if _, err := CheckTreeTarget(destRoot, entryPath); err != nil {
		return err
	}
	mode := entry.GetMode()
	if mode == 0 {
		mode = 0o100644
	}
	contentHash := entry.GetContentHash()

	// Fast path: clone/copy directly from the local ObjectCache without
	// allocating a full-file []byte slice in RAM or reopening os.Root per file.
	if contentHash != "" && cache != nil {
		if writer.WriteFile == nil {
			if srcPath, srcInfo, ok := cache.Lookup(contentHash); ok {
				_, _, _, err := cw.CloneFromFileWithInfo(entryPath, mode, srcPath, srcInfo)
				return err
			}
		} else {
			if f, err := cache.Open(contentHash); err == nil {
				_, _, writeErr := writer.WriteFile(destRoot, entryPath, mode, f)
				closeErr := f.Close()
				if writeErr != nil {
					return writeErr
				}
				return closeErr
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}

	read, err := repo.ReadFile(ctx, &corev1.ReadFileRequest{
		RootTreeId: rootTreeID,
		Path:       logicalAbsPath(entryPath),
	})
	if err != nil {
		return err
	}
	data := read.GetData()
	if contentHash != "" && cache != nil {
		cached, err := cache.PutBytes(data)
		if err != nil {
			return err
		}
		if cached.ContentHash != contentHash {
			return fmt.Errorf("check materialize content hash mismatch for %s: got %s, want %s", entryPath, cached.ContentHash, contentHash)
		}
	}
	if writer.WriteFile != nil {
		_, _, err = writer.WriteFile(destRoot, entryPath, mode, bytes.NewReader(data))
		return err
	}
	_, _, _, err = cw.WriteFromReader(entryPath, mode, bytes.NewReader(data))
	return err
}
