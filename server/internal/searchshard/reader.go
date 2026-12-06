package searchshard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/internal/lru"
)

const (
	defaultTOCCacheSize     = 512
	defaultDeltaCacheSize   = 4096
	defaultShardConcurrency = 16
	defaultRangeConcurrency = 16
)

// BlobFetcher retrieves raw source blob content by content hash for lazy
// candidate verification and snippet extraction.
type BlobFetcher func(ctx context.Context, contentHash string) ([]byte, error)

// ReaderOptions configures a stateless searchshard Reader.
type ReaderOptions struct {
	TOCCacheSize     int
	DeltaCacheSize   int
	ShardConcurrency int
	RangeConcurrency int
	BlobFetcher      BlobFetcher
}

// Reader executes stateless byte-range queries over immutable search shards
// stored in an objectstore.Store. It holds no durable local state and is safe
// for concurrent use by multiple goroutines.
type Reader struct {
	objects          objectstore.Store
	tocCache         *lru.Cache[string, *ShardTOC]
	deltaCache       *lru.Cache[string, *codesearch.FileAnalysis]
	blobFetcher      BlobFetcher
	shardConcurrency int
	rangeConcurrency int
}

// NewReader creates a stateless Reader backed by objects.
func NewReader(objects objectstore.Store, opts ReaderOptions) *Reader {
	tocCap := opts.TOCCacheSize
	if tocCap <= 0 {
		tocCap = defaultTOCCacheSize
	}
	deltaCap := opts.DeltaCacheSize
	if deltaCap <= 0 {
		deltaCap = defaultDeltaCacheSize
	}
	shardConc := opts.ShardConcurrency
	if shardConc <= 0 {
		shardConc = defaultShardConcurrency
	}
	rangeConc := opts.RangeConcurrency
	if rangeConc <= 0 {
		rangeConc = defaultRangeConcurrency
	}
	fetcher := opts.BlobFetcher
	if fetcher == nil {
		fetcher = func(ctx context.Context, contentHash string) ([]byte, error) {
			rc, err := objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return &Reader{
		objects:          objects,
		tocCache:         lru.New[string, *ShardTOC](tocCap),
		deltaCache:       lru.New[string, *codesearch.FileAnalysis](deltaCap),
		blobFetcher:      fetcher,
		shardConcurrency: shardConc,
		rangeConcurrency: rangeConc,
	}
}

type atomicStats struct {
	shardsTotal       atomic.Int64
	shardsRouted      atomic.Int64
	shardsMatchedTOC  atomic.Int64
	tocCacheHits      atomic.Int64
	tocCacheMisses    atomic.Int64
	tocBytesRead      atomic.Int64
	rangeReads        atomic.Int64
	bytesRead         atomic.Int64
	fileBlocksRead    atomic.Int64
	candidatesChecked atomic.Int64
	blobsFetched      atomic.Int64
	deltaFilesScanned atomic.Int64
	earlyStopped      atomic.Bool
}

func (s *atomicStats) snapshot() QueryStats {
	return QueryStats{
		ShardsTotal:       int(s.shardsTotal.Load()),
		ShardsRouted:      int(s.shardsRouted.Load()),
		ShardsMatchedTOC:  int(s.shardsMatchedTOC.Load()),
		TOCCacheHits:      s.tocCacheHits.Load(),
		TOCCacheMisses:    s.tocCacheMisses.Load(),
		TOCBytesRead:      s.tocBytesRead.Load(),
		RangeReads:        s.rangeReads.Load(),
		BytesRead:         s.bytesRead.Load(),
		FileBlocksRead:    s.fileBlocksRead.Load(),
		CandidatesChecked: s.candidatesChecked.Load(),
		BlobsFetched:      s.blobsFetched.Load(),
		DeltaFilesScanned: s.deltaFilesScanned.Load(),
		EarlyStopped:      s.earlyStopped.Load(),
	}
}

// LoadTOC returns the parsed ShardTOC for shardID, using the bounded LRU cache
// with singleflight coalescing on misses.
func (r *Reader) LoadTOC(ctx context.Context, shardID string) (*ShardTOC, error) {
	return r.loadTOC(ctx, shardID, nil)
}

func (r *Reader) loadTOC(ctx context.Context, shardID string, stats *atomicStats) (*ShardTOC, error) {
	if r.objects == nil {
		return nil, errors.New("searchshard: nil object store")
	}
	if toc, ok := r.tocCache.Get(shardID); ok {
		if stats != nil {
			stats.tocCacheHits.Add(1)
		}
		return toc, nil
	}
	var fetchedBytes int64
	var missed bool
	toc, err := r.tocCache.GetOrLoad(ctx, shardID, "toc:"+shardID, func(loadCtx context.Context) (*ShardTOC, time.Time, bool, error) {
		missed = true
		rc, err := r.objects.Get(loadCtx, ShardTOCKey(shardID), 0, 0)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("searchshard: get toc %s: %w", shardID, err)
		}
		defer rc.Close()
		raw, err := io.ReadAll(rc)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("searchshard: read toc %s: %w", shardID, err)
		}
		fetchedBytes = int64(len(raw))
		parsed, err := DecodeTOC(raw)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		return parsed, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if stats != nil {
		if missed {
			stats.tocCacheMisses.Add(1)
			stats.tocBytesRead.Add(fetchedBytes)
		} else {
			stats.tocCacheHits.Add(1)
		}
	}
	return toc, nil
}

// readRange issues an exact byte-range Get against the immutable .gidx payload.
func (r *Reader) readRange(ctx context.Context, shardID string, offset uint64, length uint32, stats *atomicStats) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	rc, err := r.objects.Get(ctx, ShardDataKey(shardID), int64(offset), int64(length))
	if err != nil {
		return nil, fmt.Errorf("searchshard: range get %s [%d:+%d]: %w", shardID, offset, length, err)
	}
	defer rc.Close()
	buf := make([]byte, int(length))
	if _, err := io.ReadFull(rc, buf); err != nil {
		return nil, fmt.Errorf("searchshard: range read %s [%d:+%d]: %w", shardID, offset, length, err)
	}
	if stats != nil {
		stats.rangeReads.Add(1)
		stats.bytesRead.Add(int64(len(buf)))
	}
	return buf, nil
}

// readDocPostingsParallel fetches and decodes multiple trigram posting ranges
// concurrently via byte-range reads.
func (r *Reader) readDocPostingsParallel(ctx context.Context, shardID string, entries []TrigramEntry, stats *atomicStats) ([][]uint32, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	results := make([][]uint32, len(entries))
	if len(entries) == 1 {
		raw, err := r.readRange(ctx, shardID, uint64(entries[0].Offset), entries[0].Length, stats)
		if err != nil {
			return nil, err
		}
		docs, err := decodeDocPostings(raw)
		if err != nil {
			return nil, err
		}
		results[0] = docs
		return results, nil
	}

	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	sem := make(chan struct{}, min(r.rangeConcurrency, len(entries)))
	for i, entry := range entries {
		wg.Add(1)
		go func(idx int, te TrigramEntry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			raw, err := r.readRange(ctx, shardID, uint64(te.Offset), te.Length, stats)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			docs, err := decodeDocPostings(raw)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			results[idx] = docs
		}(i, entry)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// resolveFiles fetches only the file-table blocks touched by docIDs via
// parallel byte-range reads and returns FileMeta for each requested docID.
func (r *Reader) resolveFiles(ctx context.Context, shardID string, toc *ShardTOC, docIDs []uint32, stats *atomicStats) (map[uint32]FileMeta, error) {
	if len(docIDs) == 0 {
		return nil, nil
	}
	blockSize := toc.FileBlockSize
	if blockSize == 0 {
		blockSize = DefaultFileBlockSize
	}

	// Group docIDs by file-table block index.
	blockDocs := make(map[uint32][]uint32)
	for _, id := range docIDs {
		if id >= toc.DocCount {
			continue
		}
		blkIdx := id / blockSize
		if int(blkIdx) >= len(toc.FileBlocks) {
			continue
		}
		blockDocs[blkIdx] = append(blockDocs[blkIdx], id)
	}
	if len(blockDocs) == 0 {
		return nil, nil
	}

	blkIndices := make([]uint32, 0, len(blockDocs))
	for b := range blockDocs {
		blkIndices = append(blkIndices, b)
	}
	sort.Slice(blkIndices, func(i, j int) bool { return blkIndices[i] < blkIndices[j] })

	var mu sync.Mutex
	out := make(map[uint32]FileMeta, len(docIDs))
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	sem := make(chan struct{}, min(r.rangeConcurrency, len(blkIndices)))

	for _, blkIdx := range blkIndices {
		wg.Add(1)
		go func(b uint32) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			loc := toc.FileBlocks[b]
			raw, err := r.readRange(ctx, shardID, loc.Offset, loc.Length, stats)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			if stats != nil {
				stats.fileBlocksRead.Add(1)
			}
			metas, err := decodeFileBlock(raw)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			baseDocID := b * blockSize
			mu.Lock()
			for _, docID := range blockDocs[b] {
				slot := int(docID - baseDocID)
				if slot >= 0 && slot < len(metas) {
					out[docID] = metas[slot]
				}
			}
			mu.Unlock()
		}(blkIdx)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// analyzeDeltaFile parses a commit-delta file with content-hash memoization so
// repeated queries against an active HEAD commit avoid redundant AST parsing.
func (r *Reader) analyzeDeltaFile(f InputFile) *codesearch.FileAnalysis {
	if !codesearch.SupportsSymbols(f.Path) || len(f.Content) == 0 {
		return nil
	}
	hash := f.ContentHash
	if hash == "" {
		sum := sha256.Sum256(f.Content)
		hash = hex.EncodeToString(sum[:])
	}
	ext := strings.ToLower(path.Ext(f.Path))
	cacheKey := hash + "|" + ext
	if cached, ok := r.deltaCache.Get(cacheKey); ok {
		return cached
	}
	res := codesearch.AnalyzeFile(f.Path, f.Content)
	r.deltaCache.Put(cacheKey, &res, time.Time{})
	return &res
}
