package searchshard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/codesearch"
	"gitslice.io/gitslice/internal/lru"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const (
	// LatestHeadKey is the ObjectStore pointer to the most recently indexed
	// sharded manifest. Any stale value read through caches remains 100% exact
	// because queries always compute the treestore diff from base.RootTreeID
	// to target.RootTreeID.
	LatestHeadKey = "search/latest.json"

	defaultManifestCacheSize = 128
	defaultCommitPtrCache    = 1024
	defaultMaxDeltaFiles     = 2000
	defaultAncestorWalkDepth = 16
	defaultBlobFetchConc     = 16
	latestPtrCacheTTL        = 5 * time.Second
)

// ErrAutoIndexLimitExceeded is returned by IndexCommit when a repository tree
// exceeds MaxAutoIndexFiles and should be seeded via an offline backfill job.
var ErrAutoIndexLimitExceeded = errors.New("searchshard: tree exceeds MaxAutoIndexFiles limit for in-process indexing")

// CommitStore resolves commit metadata (RootTreeId, ParentIds).
type CommitStore interface {
	GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error)
}

// ServiceConfig configures a stateless searchshard Service.
type ServiceConfig struct {
	Objects objectstore.Store
	// PointerObjects is an optional uncached ObjectStore used exclusively for
	// the mutable LatestHeadKey pointer so multi-replica servers never read a
	// stale latest.json from an immutable object cache. Defaults to Objects.
	PointerObjects objectstore.Store
	Commits        CommitStore
	Trees          *treestore.Store
	BuildOptions   BuildOptions
	ReaderOptions  ReaderOptions
	MaxDeltaFiles  int
	// MaxAutoIndexFiles optionally bounds in-process cold full builds so a
	// huge initial import does not monopolize a live API server (0 = unlimited).
	MaxAutoIndexFiles int
}

// CommitManifestPointer maps a commit (and its root tree) to an immutable
// sharded Manifest object in ObjectStore.
type CommitManifestPointer struct {
	FormatVersion uint32    `json:"format_version"`
	CommitID      string    `json:"commit_id"`
	RootTreeID    string    `json:"root_tree_id"`
	ManifestID    string    `json:"manifest_id"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CommitManifestKey returns the immutable ObjectStore key mapping commitID to
// its indexed Manifest.
func CommitManifestKey(commitID string) string {
	h := trimHashPrefix(commitID)
	if len(h) >= 4 {
		return path.Join("search", "commits", h[:2], h[2:4], h+".json")
	}
	return path.Join("search", "commits", h+".json")
}

// Service coordinates stateless shard indexing, incremental shard compaction,
// and commit-exact range-read queries with automatic treestore delta overlays.
type Service struct {
	objects           objectstore.Store
	pointerObjects    objectstore.Store
	commits           CommitStore
	trees             *treestore.Store
	reader            *Reader
	buildOpts         BuildOptions
	maxDeltaFiles     int
	maxAutoIndexFiles int

	manifestCache *lru.Cache[string, *Manifest]
	commitCache   *lru.Cache[string, *CommitManifestPointer]

	latestMu      sync.RWMutex
	latestPtr     *CommitManifestPointer
	latestFetched time.Time

	indexMu sync.Mutex
}

// NewService constructs a stateless searchshard Service backed only by
// ObjectStore and CommitStore.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Objects == nil {
		return nil, errors.New("searchshard: Objects store is required")
	}
	if cfg.Commits == nil {
		return nil, errors.New("searchshard: Commits store is required")
	}
	ptrObjects := cfg.PointerObjects
	if ptrObjects == nil {
		ptrObjects = cfg.Objects
	}
	trees := cfg.Trees
	if trees == nil {
		trees = treestore.New(cfg.Objects)
	}
	maxDelta := cfg.MaxDeltaFiles
	if maxDelta <= 0 {
		maxDelta = defaultMaxDeltaFiles
	}
	return &Service{
		objects:           cfg.Objects,
		pointerObjects:    ptrObjects,
		commits:           cfg.Commits,
		trees:             trees,
		reader:            NewReader(cfg.Objects, cfg.ReaderOptions),
		buildOpts:         cfg.BuildOptions.normalized(),
		maxDeltaFiles:     maxDelta,
		maxAutoIndexFiles: cfg.MaxAutoIndexFiles,
		manifestCache:     lru.New[string, *Manifest](defaultManifestCacheSize),
		commitCache:       lru.New[string, *CommitManifestPointer](defaultCommitPtrCache),
	}, nil
}

// Reader exposes the underlying stateless range-read Reader.
func (s *Service) Reader() *Reader {
	return s.reader
}

// IndexCommit ensures a sharded index manifest exists for commitID. When an
// earlier base manifest is available, it performs incremental shard compaction:
// unchanged shards are reused verbatim by content-addressed ShardID and only
// shards touched by treestore.DiffTree are rebuilt. Cold full builds stream
// one shard at a time so peak memory stays O(TargetShardBytes).
func (s *Service) IndexCommit(ctx context.Context, commitID string) (*CommitManifestPointer, error) {
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, errors.New("searchshard: empty commit id")
	}

	// Fast path: already indexed.
	if existing, ok, err := s.getCommitPointer(ctx, commitID); err == nil && ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	// Re-check under lock.
	if existing, ok, err := s.getCommitPointer(ctx, commitID); err == nil && ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	commit, err := s.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, fmt.Errorf("searchshard: get commit %s: %w", commitID, err)
	}
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		return nil, fmt.Errorf("searchshard: commit %s has empty root_tree_id", commitID)
	}

	// Look for a nearby base manifest (parent chain first, then latest pointer).
	basePtr, baseManifest, err := s.findBaseManifest(ctx, commit)
	if err != nil {
		return nil, err
	}

	if basePtr != nil && baseManifest != nil {
		if basePtr.RootTreeID == rootTreeID {
			ptr := &CommitManifestPointer{
				FormatVersion: FormatVersion,
				CommitID:      commitID,
				RootTreeID:    rootTreeID,
				ManifestID:    basePtr.ManifestID,
				UpdatedAt:     time.Now().UTC(),
			}
			if err := s.publishPointer(ctx, ptr, baseManifest); err != nil {
				return nil, err
			}
			recordIndexMetrics("reused", 0, len(baseManifest.Shards))
			return ptr, nil
		}

		if len(baseManifest.Shards) > 0 {
			newManifest, manifestID, rebuilt, reused, ok, err := s.compactIncremental(ctx, commitID, basePtr.RootTreeID, rootTreeID, baseManifest)
			if err != nil {
				return nil, err
			}
			if ok {
				ptr := &CommitManifestPointer{
					FormatVersion: FormatVersion,
					CommitID:      commitID,
					RootTreeID:    rootTreeID,
					ManifestID:    manifestID,
					UpdatedAt:     time.Now().UTC(),
				}
				if err := s.publishPointer(ctx, ptr, newManifest); err != nil {
					return nil, err
				}
				recordIndexMetrics("incremental", rebuilt, reused)
				return ptr, nil
			}
		}
	}

	// Cold full build: stream shard-by-shard from treestore so peak heap stays
	// bounded to O(TargetShardBytes) regardless of total repository size.
	manifest, manifestID, err := s.buildFullStreaming(ctx, commitID, rootTreeID)
	if err != nil {
		return nil, err
	}
	ptr := &CommitManifestPointer{
		FormatVersion: FormatVersion,
		CommitID:      commitID,
		RootTreeID:    rootTreeID,
		ManifestID:    manifestID,
		UpdatedAt:     time.Now().UTC(),
	}
	if err := s.publishPointer(ctx, ptr, manifest); err != nil {
		return nil, err
	}
	recordIndexMetrics("full", len(manifest.Shards), 0)
	return ptr, nil
}

// SearchCodeAtCommit runs a commit-exact stateless SearchCode query against
// commitID using the nearest immutable sharded Manifest plus a live treestore
// DeltaOverlay. Returns usedIndex=false when no base manifest exists yet, the
// delta exceeds MaxDeltaFiles, or the query is too broad (so callers can fall
// back gracefully to live scanning).
func (s *Service) SearchCodeAtCommit(ctx context.Context, commitID string, req SearchCodeRequest) (*SearchCodeResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.SearchCode(ctx, manifest, req)
	if err != nil {
		if errors.Is(err, ErrQueryTooBroad) {
			recordQueryMetrics("search_code", "too_broad", QueryStats{})
			return nil, false, nil
		}
		recordQueryMetrics("search_code", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("search_code", "ok", res.Stats)
	return res, true, nil
}

// FindSymbolsAtCommit runs a commit-exact stateless exact-name FindSymbols
// query against commitID.
func (s *Service) FindSymbolsAtCommit(ctx context.Context, commitID string, req FindSymbolsRequest) (*FindSymbolsResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.FindSymbols(ctx, manifest, req)
	if err != nil {
		recordQueryMetrics("find_symbols", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("find_symbols", "ok", res.Stats)
	return res, true, nil
}

// FindReferencesAtCommit runs a commit-exact stateless FindReferences query
// against commitID.
func (s *Service) FindReferencesAtCommit(ctx context.Context, commitID string, req FindReferencesRequest) (*FindReferencesResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.FindReferences(ctx, manifest, req)
	if err != nil {
		recordQueryMetrics("find_references", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("find_references", "ok", res.Stats)
	return res, true, nil
}

func (s *Service) resolveManifestAndDelta(
	ctx context.Context,
	commitID string,
	rawPrefixes []string,
	pathFilter func(string) bool,
) (*Manifest, *DeltaOverlay, bool, error) {
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, nil, false, nil
	}
	commit, err := s.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, nil, false, nil
	}
	targetTreeID := commit.GetRootTreeId()
	if targetTreeID == "" {
		return nil, nil, false, nil
	}

	basePtr, baseManifest, err := s.findBaseManifest(ctx, commit)
	if err != nil || basePtr == nil || baseManifest == nil {
		return nil, nil, false, err
	}
	if basePtr.RootTreeID == targetTreeID {
		return baseManifest, nil, true, nil
	}

	changed, removed, ok, err := s.trees.DiffTree(ctx, basePtr.RootTreeID, targetTreeID, "")
	if err != nil {
		return nil, nil, false, err
	}
	if !ok {
		return nil, nil, false, nil
	}

	prefixes := NormalizePathPrefixes(rawPrefixes)
	var upsertedEntries []treestore.TreeEntry
	var deletedPaths []string
	var deletedPrefixes []string

	for _, r := range removed {
		np := NormalizePath(r)
		if np == "" {
			continue
		}
		// DiffTree reports removed files and topmost removed directories alike.
		// Recording in DeletedPrefixes suppresses both exact path matches and
		// every descendant under a removed directory in O(1).
		deletedPaths = append(deletedPaths, np)
		deletedPrefixes = append(deletedPrefixes, np)
	}

	for _, ch := range changed {
		if ch.Kind != "file" {
			continue
		}
		np := NormalizePath(ch.Path)
		if np == "" {
			continue
		}
		// Always suppress the old base version of modified files (even if filtered out below).
		deletedPaths = append(deletedPaths, np)
		if !PathMatchesPrefixes(np, prefixes) {
			continue
		}
		if pathFilter != nil && !pathFilter(np) {
			continue
		}
		if ch.Size > int64(s.buildOpts.MaxIndexableFileBytes) || codesearch.IsLikelyBinaryPath(np) {
			continue
		}
		upsertedEntries = append(upsertedEntries, ch)
	}

	if len(upsertedEntries) > s.maxDeltaFiles {
		// Commit is too far diverged from the base manifest; fall back cleanly.
		return nil, nil, false, nil
	}

	upserted, err := s.fetchTreeEntries(ctx, upsertedEntries)
	if err != nil {
		return nil, nil, false, err
	}
	return baseManifest, &DeltaOverlay{
		Deleted:         deletedPaths,
		DeletedPrefixes: deletedPrefixes,
		Upserted:        upserted,
	}, true, nil
}

// compactIncremental rebuilds only the shards whose path interval overlaps the
// treestore diff between baseRootTreeID and targetRootTreeID, reusing every
// untouched shard verbatim by ShardID.
func (s *Service) compactIncremental(
	ctx context.Context,
	commitID, baseRootTreeID, targetRootTreeID string,
	baseManifest *Manifest,
) (*Manifest, string, int, int, bool, error) {
	changed, removed, ok, err := s.trees.DiffTree(ctx, baseRootTreeID, targetRootTreeID, "")
	if err != nil || !ok {
		return nil, "", 0, 0, false, err
	}

	shards := baseManifest.Shards
	if len(shards) == 0 {
		return nil, "", 0, 0, false, nil
	}

	// Map changed files and removed paths/prefixes onto existing shard intervals.
	affected := make([]bool, len(shards))
	changedByShard := make([][]treestore.TreeEntry, len(shards))
	removedPrefixes := make([]string, 0, len(removed))

	for _, r := range removed {
		np := NormalizePath(r)
		if np == "" {
			continue
		}
		removedPrefixes = append(removedPrefixes, np)
		for i, sh := range shards {
			if PathRangeOverlapsPrefixes(sh.MinPath, sh.MaxPath, []string{np}) {
				affected[i] = true
			}
		}
	}

	for _, ch := range changed {
		if ch.Kind != "file" {
			continue
		}
		np := NormalizePath(ch.Path)
		if np == "" {
			continue
		}
		idx := locateShardInterval(shards, np)
		affected[idx] = true
		changedByShard[idx] = append(changedByShard[idx], ch)
	}

	newShards := make([]ShardMeta, 0, len(shards))
	rebuilt := 0
	reused := 0

	for i, sh := range shards {
		if !affected[i] {
			newShards = append(newShards, sh)
			reused++
			continue
		}

		// Read existing FileMetas from ONLY this single affected shard's file blocks.
		existingMetas, err := s.readAllShardFileMetas(ctx, sh.ShardID)
		if err != nil {
			return nil, "", 0, 0, false, err
		}

		byPath := make(map[string]FileMeta, len(existingMetas)+len(changedByShard[i]))
		for _, fm := range existingMetas {
			if matchesAnyPrefix(fm.Path, removedPrefixes) {
				continue
			}
			byPath[fm.Path] = fm
		}
		for _, ch := range changedByShard[i] {
			np := NormalizePath(ch.Path)
			byPath[np] = FileMeta{
				Path:        np,
				ContentHash: ch.ContentHash,
				Language:    inferLanguage(np),
				RawSize:     uint64(max(ch.Size, 0)),
			}
		}

		if len(byPath) == 0 {
			// All files in this shard were removed.
			continue
		}

		metas := make([]FileMeta, 0, len(byPath))
		for _, fm := range byPath {
			metas = append(metas, fm)
		}
		sort.Slice(metas, func(a, b int) bool { return metas[a].Path < metas[b].Path })

		// Partition metadata FIRST so we only hold one shard's blob contents in RAM at a time.
		parts := partitionFileMetas(metas, s.buildOpts)
		for _, partMetas := range parts {
			inputFiles, err := s.fetchFileMetas(ctx, partMetas)
			if err != nil {
				return nil, "", 0, 0, false, err
			}
			meta, err := BuildShard(ctx, s.objects, inputFiles, s.buildOpts)
			if err != nil {
				return nil, "", 0, 0, false, err
			}
			newShards = append(newShards, meta)
			rebuilt++
		}
	}

	sort.Slice(newShards, func(i, j int) bool { return newShards[i].MinPath < newShards[j].MinPath })
	var totalFiles int
	var totalRaw int64
	for _, sh := range newShards {
		totalFiles += sh.DocCount
		totalRaw += sh.RawBytes
	}

	manifest := &Manifest{
		FormatVersion: FormatVersion,
		CommitHash:    commitID,
		CreatedAt:     time.Now().UTC(),
		TotalFiles:    totalFiles,
		TotalRawBytes: totalRaw,
		Shards:        newShards,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", 0, 0, false, err
	}
	sum := sha256.Sum256(raw)
	manifestID := "sha256:" + hex.EncodeToString(sum[:])
	if err := s.objects.Put(ctx, ManifestKey(manifestID), bytes.NewReader(raw)); err != nil {
		return nil, "", 0, 0, false, err
	}
	return manifest, manifestID, rebuilt, reused, true, nil
}

func locateShardInterval(shards []ShardMeta, p string) int {
	// Partition space: shard i owns [start(i), start(i+1)) where start(0)=""
	// and start(i)=shards[i].MinPath for i>0.
	idx := sort.Search(len(shards), func(i int) bool {
		return i > 0 && shards[i].MinPath > p
	})
	if idx == 0 {
		return 0
	}
	return idx - 1
}

func matchesAnyPrefix(p string, prefixes []string) bool {
	for _, pref := range prefixes {
		if p == pref || strings.HasPrefix(p, pref+"/") {
			return true
		}
	}
	return false
}

func partitionFileMetas(sorted []FileMeta, opts BuildOptions) [][]FileMeta {
	var parts [][]FileMeta
	start := 0
	var curBytes int64
	for i, fm := range sorted {
		sz := int64(fm.RawSize)
		if i > start && (curBytes+sz > opts.TargetShardBytes || i-start >= opts.MaxFilesPerShard) {
			parts = append(parts, sorted[start:i])
			start = i
			curBytes = 0
		}
		curBytes += sz
	}
	if start < len(sorted) {
		parts = append(parts, sorted[start:])
	}
	return parts
}

func (s *Service) readAllShardFileMetas(ctx context.Context, shardID string) ([]FileMeta, error) {
	toc, err := s.reader.LoadTOC(ctx, shardID)
	if err != nil {
		return nil, err
	}
	out := make([]FileMeta, 0, toc.DocCount)
	for _, loc := range toc.FileBlocks {
		raw, err := s.reader.readRange(ctx, shardID, loc.Offset, loc.Length, nil)
		if err != nil {
			return nil, err
		}
		metas, err := decodeFileBlock(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, metas...)
	}
	return out, nil
}

// buildFullStreaming lists file metadata, partitions into shard buckets before
// reading any blob content, and builds shards with bounded in-flight shard
// concurrency (<= 2) so peak heap stays O(TargetShardBytes) even for multi-GB
// repositories on 1 GiB Cloud Run instances.
func (s *Service) buildFullStreaming(ctx context.Context, commitID, rootTreeID string) (*Manifest, string, error) {
	entries, err := s.trees.ListFiles(ctx, rootTreeID, "")
	if err != nil {
		return nil, "", fmt.Errorf("searchshard: list tree files: %w", err)
	}
	if s.maxAutoIndexFiles > 0 && len(entries) > s.maxAutoIndexFiles {
		return nil, "", fmt.Errorf("%w (%d files > limit %d)", ErrAutoIndexLimitExceeded, len(entries), s.maxAutoIndexFiles)
	}

	metas := make([]FileMeta, 0, len(entries))
	for _, e := range entries {
		np := NormalizePath(e.Path)
		if np == "" {
			continue
		}
		metas = append(metas, FileMeta{
			Path:        np,
			ContentHash: e.ContentHash,
			Language:    inferLanguage(np),
			RawSize:     uint64(max(e.Size, 0)),
		})
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].Path < metas[j].Path })

	partitions := partitionFileMetas(metas, s.buildOpts)
	shardMetas := make([]ShardMeta, len(partitions))

	// Cap concurrent shards in memory to 2 so peak RAM stays <= ~2x TargetShardBytes.
	shardWorkers := min(s.buildOpts.Concurrency, 2)
	if shardWorkers < 1 {
		shardWorkers = 1
	}
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(shardWorkers)
	for idx, part := range partitions {
		idx, part := idx, part
		g.Go(func() error {
			inputFiles, err := s.fetchFileMetas(gCtx, part)
			if err != nil {
				return err
			}
			meta, err := BuildShard(gCtx, s.objects, inputFiles, s.buildOpts)
			if err != nil {
				return err
			}
			shardMetas[idx] = meta
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, "", err
	}

	var totalRaw int64
	for _, m := range shardMetas {
		totalRaw += m.RawBytes
	}

	manifest := &Manifest{
		FormatVersion: FormatVersion,
		CommitHash:    commitID,
		CreatedAt:     time.Now().UTC(),
		TotalFiles:    len(metas),
		TotalRawBytes: totalRaw,
		Shards:        shardMetas,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", fmt.Errorf("searchshard: marshal manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	manifestID := "sha256:" + hex.EncodeToString(sum[:])
	if err := s.objects.Put(ctx, ManifestKey(manifestID), bytes.NewReader(raw)); err != nil {
		return nil, "", fmt.Errorf("searchshard: put manifest %s: %w", manifestID, err)
	}
	return manifest, manifestID, nil
}

func (s *Service) fetchTreeEntries(ctx context.Context, entries []treestore.TreeEntry) ([]InputFile, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	metas := make([]FileMeta, 0, len(entries))
	for _, e := range entries {
		np := NormalizePath(e.Path)
		if np == "" {
			continue
		}
		metas = append(metas, FileMeta{
			Path:        np,
			ContentHash: e.ContentHash,
			Language:    inferLanguage(np),
			RawSize:     uint64(max(e.Size, 0)),
		})
	}
	return s.fetchFileMetas(ctx, metas)
}

func (s *Service) fetchFileMetas(ctx context.Context, metas []FileMeta) ([]InputFile, error) {
	if len(metas) == 0 {
		return nil, nil
	}
	out := make([]InputFile, len(metas))
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(defaultBlobFetchConc)
	for i, fm := range metas {
		i, fm := i, fm
		g.Go(func() error {
			var content []byte
			if fm.ContentHash != "" && fm.RawSize <= uint64(s.buildOpts.MaxIndexableFileBytes) && !codesearch.IsLikelyBinaryPath(fm.Path) {
				rc, err := s.objects.Get(gCtx, objectstore.BlobKey(fm.ContentHash), 0, 0)
				if err != nil {
					return fmt.Errorf("searchshard: read blob %s (%s): %w", fm.Path, fm.ContentHash, err)
				}
				content, err = io.ReadAll(rc)
				_ = rc.Close()
				if err != nil {
					return fmt.Errorf("searchshard: drain blob %s: %w", fm.Path, err)
				}
			}
			out[i] = InputFile{
				Path:        fm.Path,
				ContentHash: fm.ContentHash,
				Content:     content,
				Language:    fm.Language,
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) findBaseManifest(ctx context.Context, target *corev1.Commit) (*CommitManifestPointer, *Manifest, error) {
	// 1. Exact commit pointer.
	if ptr, ok, err := s.getCommitPointer(ctx, target.GetId()); err == nil && ok {
		m, err := s.loadManifestCached(ctx, ptr.ManifestID)
		if err == nil {
			return ptr, m, nil
		}
	}

	// 2. Walk first-parent chain up to defaultAncestorWalkDepth hops.
	cur := target
	for hop := 0; hop < defaultAncestorWalkDepth && cur != nil && len(cur.GetParentIds()) > 0; hop++ {
		parentID := cur.GetParentIds()[0]
		if parentID == "" {
			break
		}
		if ptr, ok, err := s.getCommitPointer(ctx, parentID); err == nil && ok {
			m, err := s.loadManifestCached(ctx, ptr.ManifestID)
			if err == nil {
				return ptr, m, nil
			}
		}
		parentCommit, err := s.commits.GetCommit(ctx, parentID)
		if err != nil {
			break
		}
		cur = parentCommit
	}

	// 3. Fall back to LatestHeadKey pointer (allows delta diff from latest indexed snapshot).
	if ptr, ok, err := s.getLatestPointer(ctx); err == nil && ok {
		m, err := s.loadManifestCached(ctx, ptr.ManifestID)
		if err == nil {
			return ptr, m, nil
		}
	}
	return nil, nil, nil
}

func (s *Service) getCommitPointer(ctx context.Context, commitID string) (*CommitManifestPointer, bool, error) {
	if cached, ok := s.commitCache.Get(commitID); ok {
		return cached, true, nil
	}
	rc, err := s.objects.Get(ctx, CommitManifestKey(commitID), 0, 0)
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, false, err
	}
	var ptr CommitManifestPointer
	if err := json.Unmarshal(raw, &ptr); err != nil {
		return nil, false, err
	}
	if ptr.FormatVersion != FormatVersion || ptr.ManifestID == "" {
		return nil, false, nil
	}
	s.commitCache.Put(commitID, &ptr, time.Time{})
	return &ptr, true, nil
}

func (s *Service) getLatestPointer(ctx context.Context) (*CommitManifestPointer, bool, error) {
	s.latestMu.RLock()
	if s.latestPtr != nil && time.Since(s.latestFetched) < latestPtrCacheTTL {
		p := s.latestPtr
		s.latestMu.RUnlock()
		return p, true, nil
	}
	s.latestMu.RUnlock()

	rc, err := s.pointerObjects.Get(ctx, LatestHeadKey, 0, 0)
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, false, err
	}
	var ptr CommitManifestPointer
	if err := json.Unmarshal(raw, &ptr); err != nil {
		return nil, false, err
	}
	if ptr.FormatVersion != FormatVersion || ptr.ManifestID == "" {
		return nil, false, nil
	}
	s.latestMu.Lock()
	s.latestPtr = &ptr
	s.latestFetched = time.Now()
	s.latestMu.Unlock()
	return &ptr, true, nil
}

func (s *Service) publishPointer(ctx context.Context, ptr *CommitManifestPointer, manifest *Manifest) error {
	raw, err := json.Marshal(ptr)
	if err != nil {
		return err
	}
	if err := s.objects.Put(ctx, CommitManifestKey(ptr.CommitID), bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("searchshard: put commit pointer %s: %w", ptr.CommitID, err)
	}
	if err := s.pointerObjects.Put(ctx, LatestHeadKey, bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("searchshard: put latest pointer: %w", err)
	}
	s.commitCache.Put(ptr.CommitID, ptr, time.Time{})
	s.manifestCache.Put(ptr.ManifestID, manifest, time.Time{})
	s.latestMu.Lock()
	s.latestPtr = ptr
	s.latestFetched = time.Now()
	s.latestMu.Unlock()
	return nil
}

func (s *Service) loadManifestCached(ctx context.Context, manifestID string) (*Manifest, error) {
	return s.manifestCache.GetOrLoad(ctx, manifestID, "manifest:"+manifestID, func(loadCtx context.Context) (*Manifest, time.Time, bool, error) {
		m, err := LoadManifest(loadCtx, s.objects, manifestID)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		return m, time.Time{}, true, nil
	})
}
