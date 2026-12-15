package storage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
)

const (
	// DefaultObjectGCGracePeriod protects recently uploaded blobs and recent
	// abandoned patchsets from deletion so in-flight uploads that have not yet
	// been committed to a tree or patchset are never swept.
	DefaultObjectGCGracePeriod = 24 * time.Hour

	// DefaultObjectGCBatchSize is the default number of objects deleted per
	// sweep batch when DryRun is false.
	DefaultObjectGCBatchSize = 500

	// DefaultObjectGCBatchDeleteLimit caps how many keys are sent per
	// ObjectBatchDeleter.DeleteBatch call (matching S3/R2 DeleteObjects'
	// 1,000-key limit).
	DefaultObjectGCBatchDeleteLimit = 1000

	// DefaultObjectGCCandidatePageSize is the number of metadata rows fetched
	// per page when the ObjectGCSource implements PagedObjectGCSource.
	DefaultObjectGCCandidatePageSize = 5000

	objectGCCommitBatchSize     = 1000
	objectGCTreeWalkConcurrency = 16

	// ObjectGCLeaseName is the distributed worker lease name coordinating
	// periodic online object-store garbage collection across server replicas.
	ObjectGCLeaseName = "run_object_gc"

	cdcManifestProbeBytes = 64
	maxCDCManifestBytes   = 64 << 20
	maxTreeNodeBytes      = 64 << 20

	// Binary gitslice.tree.v2 header/flag constants matching core/treestore.
	treeV2Magic                 = "GST2"
	treeVersionV1               = "gitslice.tree.v1"
	treeV2NodeKindLeaf    uint8 = 1
	treeV2NodeKindInt     uint8 = 2
	treeV2EntryKindOther  uint8 = 0
	treeV2EntryKindFile   uint8 = 1
	treeV2EntryKindDir    uint8 = 2
	treeV2FlagHasTreeID   uint8 = 1 << 0
	treeV2FlagTreeIDRaw32 uint8 = 1 << 1
	treeV2FlagHasBlobID   uint8 = 1 << 2
	treeV2FlagBlobIDRaw32 uint8 = 1 << 3
	treeV2FlagHasContent  uint8 = 1 << 4
	treeV2FlagContentRaw  uint8 = 1 << 5
	treeV2FlagContentEqB  uint8 = 1 << 6
	treeV2FlagKnownMask   uint8 = (1 << 7) - 1
)

// ObjectGCOptions configures an online reachable-graph mark-and-sweep GC pass.
type ObjectGCOptions struct {
	// GracePeriod protects objects created within [now-GracePeriod, now] from
	// deletion. Defaults to DefaultObjectGCGracePeriod (24h) when <= 0.
	GracePeriod time.Duration
	// DryRun counts reclaimable objects and bytes without deleting anything.
	DryRun bool
	// BatchSize limits how many objects are deleted per sweep batch.
	// Defaults to DefaultObjectGCBatchSize (500) when <= 0.
	BatchSize int
	// MaxObjects caps how many unreachable objects are reclaimed (or counted as
	// reclaimable in DryRun) in a single pass. Zero or negative means unlimited.
	MaxObjects int
	// ExtraRoots optionally supplies additional live root identifiers (tree IDs,
	// commit IDs, blob IDs, content hashes, or object keys — for example active
	// warm build-cache snapshot heads) to protect from sweeping.
	ExtraRoots func(ctx context.Context) ([]string, error)
	// Now optionally overrides the clock used for grace-window evaluation.
	// Defaults to time.Now().UTC().
	Now func() time.Time
}

// ObjectGCStats summarizes one RunObjectGC pass.
type ObjectGCStats struct {
	RootsScanned       int64 `json:"roots_scanned"`
	TreesVisited       int64 `json:"trees_visited"`
	LiveBlobs          int64 `json:"live_blobs"`
	CandidatesScanned  int64 `json:"candidates_scanned"`
	ReclaimedObjects   int64 `json:"reclaimed_objects"`
	ReclaimedBytes     int64 `json:"reclaimed_bytes"`
	SkippedGraceWindow int64 `json:"skipped_grace_window"`
	DurationMs         int64 `json:"duration_ms"`
	DryRun             bool  `json:"dry_run"`
}

// Add merges delta into s.
func (s *ObjectGCStats) Add(delta ObjectGCStats) {
	s.RootsScanned += delta.RootsScanned
	s.TreesVisited += delta.TreesVisited
	s.LiveBlobs += delta.LiveBlobs
	s.CandidatesScanned += delta.CandidatesScanned
	s.ReclaimedObjects += delta.ReclaimedObjects
	s.ReclaimedBytes += delta.ReclaimedBytes
	s.SkippedGraceWindow += delta.SkippedGraceWindow
	s.DurationMs += delta.DurationMs
}

// ObjectInfo describes a single object returned by an ObjectLister.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// ObjectLister is optionally implemented by objectstore.Store implementations
// that support prefix-based key enumeration with sizes and modification times.
// When an objectstore.Store does not implement ObjectLister, RunObjectGC safely
// falls back to sweeping metadata-tracked blob candidates only.
type ObjectLister interface {
	ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error)
}

// ObjectBatchDeleter is optionally implemented by objectstore.Store
// implementations that support deleting multiple keys in a single request
// (such as S3/R2 DeleteObjects). RunObjectGC chunks batch deletes up to
// DefaultObjectGCBatchDeleteLimit (1,000) keys per call when supported,
// falling back to per-key Delete otherwise.
type ObjectBatchDeleter interface {
	DeleteBatch(ctx context.Context, keys []string) error
}

// PagedObjectGCSource is optionally implemented by ObjectGCSource
// implementations that support keyset-paginated enumeration of metadata-tracked
// blob candidates ordered strictly by BlobID ascending. When implemented,
// RunObjectGC streams candidates in bounded pages instead of loading the entire
// blobs table into memory at once.
type PagedObjectGCSource interface {
	ListGCBlobCandidatesPage(ctx context.Context, afterBlobID string, limit int) ([]ObjectGCCandidate, error)
}

// PackedTreeGCCandidate represents one packed_objects index row for a "trees/"
// object inspected during the sweep phase.
type PackedTreeGCCandidate struct {
	ObjectKey string
	PackKey   string
	Size      int64
	CreatedAt time.Time
}

// PagedPackedTreeGCSource is optionally implemented by ObjectGCSource
// implementations backed by a packed_objects index. RunObjectGC streams
// "trees/" index rows in bounded keyset pages, skips live and grace-window
// rows, and removes unreachable rows via DeleteGCPackedTreeKeys without issuing
// per-key object-store Delete calls for packed-only trees.
type PagedPackedTreeGCSource interface {
	ListGCPackedTreeCandidatesPage(ctx context.Context, afterObjectKey string, limit int) ([]PackedTreeGCCandidate, error)
	DeleteGCPackedTreeKeys(ctx context.Context, objectKeys []string) error
}

// PackedPackGCSource is optionally implemented alongside PagedPackedTreeGCSource
// to identify pack keys that no longer have any referencing rows in
// packed_objects so RunObjectGC can reclaim fully-emptied or orphaned
// "packs/trees/*.pack" files while leaving partially-live packs for pack
// compaction.
type PackedPackGCSource interface {
	FilterUnreferencedPackKeys(ctx context.Context, packKeys []string) ([]string, error)
}

// TreeObjectReaderSource is optionally implemented by ObjectGCSource
// implementations that can supply a fallback ObjectReader (such as a packed
// tree store) for decoding live tree nodes when the object store passed to
// RunObjectGC does not wrap the packed index.
type TreeObjectReaderSource interface {
	GCTreeObjectReader() ObjectReader
}

// ObjectGCCandidate represents one metadata-tracked blob candidate inspected
// during the sweep phase.
type ObjectGCCandidate struct {
	BlobID          string
	ContentHash     string
	StorageLocation string
	Size            int64
	CreatedAt       time.Time
}

// ObjectGCRoots holds the live root seeds collected during the mark phase.
type ObjectGCRoots struct {
	// RootCount optionally records the number of logical roots scanned (refs,
	// slice tags, slice releases, live/recent changesets, pending_publish).
	// When zero, RunObjectGC counts unique commit and tree roots.
	RootCount int64
	// CommitIDs are tip/pinned commit IDs whose full commit ancestry and Merkle
	// trees must be retained.
	CommitIDs []string
	// TreeIDs are standalone Merkle tree roots (e.g. draft/recent patchset
	// base/result/path_base trees).
	TreeIDs []string
	// BlobIDs are directly referenced blob IDs.
	BlobIDs []string
	// ContentHashes are directly referenced blob content hashes.
	ContentHashes []string
	// ObjectKeys are directly referenced object-store keys (e.g. release assets
	// or archived patchset payloads).
	ObjectKeys []string
}

// ObjectGCTreeEntry represents one immediate entry inside a Merkle tree node.
type ObjectGCTreeEntry struct {
	Path        string
	Kind        string // "file" or "directory"
	TreeID      string
	BlobID      string
	ContentHash string
}

// ObjectGCCommitInfo describes a commit's parents and root Merkle tree.
type ObjectGCCommitInfo struct {
	CommitID   string
	ParentIDs  []string
	RootTreeID string
}

// ObjectGCSource abstracts metadata root collection, Merkle tree traversal,
// candidate enumeration, and batched metadata deletion for RunObjectGC.
type ObjectGCSource interface {
	// CollectGCRoots returns live roots from refs, slice tags, slice releases,
	// open/draft/recent changeset patchsets, and pending_publish rows.
	// cutoff is now - GracePeriod; recently abandoned/closed changesets updated
	// at or after cutoff are still included as live roots.
	CollectGCRoots(ctx context.Context, objects objectstore.Store, cutoff time.Time) (ObjectGCRoots, error)
	// GetGCCommit returns parent commit IDs and the root tree ID for commitID.
	GetGCCommit(ctx context.Context, commitID string) (ObjectGCCommitInfo, error)
	// ListGCTreeNode lists immediate entries of a directory node within
	// rootTreeID. dirTreeID is the content-addressed subtree ID when known.
	ListGCTreeNode(ctx context.Context, rootTreeID, dirPath, dirTreeID string) ([]ObjectGCTreeEntry, error)
	// ListGCBlobCandidates returns all metadata-tracked blob candidates.
	ListGCBlobCandidates(ctx context.Context) ([]ObjectGCCandidate, error)
	// DeleteGCBlobs deletes metadata rows for swept blob IDs in a batch.
	DeleteGCBlobs(ctx context.Context, blobIDs []string) error
}

// BatchCommitObjectGCSource is an optional extension to ObjectGCSource that
// fetches commit parent links and root tree IDs in batches instead of one SQL
// round-trip per commit.
type BatchCommitObjectGCSource interface {
	GetGCCommits(ctx context.Context, commitIDs []string) (map[string]ObjectGCCommitInfo, error)
}

// RunObjectGC executes an online reachable-graph mark-and-sweep GC pass.
//
// It walks all live commit roots (including full ancestor chains), standalone
// tree roots, direct blob references, and optional ExtraRoots, memoizing every
// visited Merkle tree ID so shared subtrees are walked once. Any error during
// root collection or mark traversal aborts immediately before sweeping (fail
// closed). Unreachable objects created within GracePeriod (or with an unknown
// zero timestamp) are skipped so in-flight uploads are never swept.
func RunObjectGC(ctx context.Context, source ObjectGCSource, objects objectstore.Store, opts ObjectGCOptions) (ObjectGCStats, error) {
	startedAt := time.Now()
	stats := ObjectGCStats{DryRun: opts.DryRun}
	if source == nil {
		return stats, fmt.Errorf("object gc source is required: %w", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	gracePeriod := opts.GracePeriod
	if gracePeriod <= 0 {
		gracePeriod = DefaultObjectGCGracePeriod
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultObjectGCBatchSize
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	cutoff := nowFn().UTC().Add(-gracePeriod)

	roots, err := source.CollectGCRoots(ctx, objects, cutoff)
	if err != nil {
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, fmt.Errorf("collect gc roots: %w", err)
	}

	mark := newObjectGCMarkState()
	var commitQueue []string
	var rootTrees []string
	var extraRootsToResolve []string

	enqueueCommit := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, seen := mark.visitedCommits[id]; seen {
			return
		}
		mark.visitedCommits[id] = struct{}{}
		commitQueue = append(commitQueue, id)
	}
	addRootTree := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, seen := mark.queuedRootTrees[id]; seen {
			return
		}
		mark.queuedRootTrees[id] = struct{}{}
		rootTrees = append(rootTrees, id)
	}

	for _, commitID := range roots.CommitIDs {
		enqueueCommit(commitID)
	}
	for _, treeID := range roots.TreeIDs {
		addRootTree(treeID)
	}
	for _, blobID := range roots.BlobIDs {
		mark.markBlobID(blobID)
	}
	for _, contentHash := range roots.ContentHashes {
		mark.markContentHash(contentHash)
	}
	for _, key := range roots.ObjectKeys {
		mark.markObjectKey(key)
	}

	if roots.RootCount > 0 {
		stats.RootsScanned = roots.RootCount
	} else {
		stats.RootsScanned = int64(len(commitQueue) + len(rootTrees))
	}

	prefetchedCommits := map[string]ObjectGCCommitInfo{}
	if opts.ExtraRoots != nil {
		extra, err := opts.ExtraRoots(ctx)
		if err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("collect extra gc roots: %w", err)
		}
		seenExtra := make(map[string]struct{}, len(extra))
		for _, raw := range extra {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seenExtra[id]; dup {
				continue
			}
			seenExtra[id] = struct{}{}
			stats.RootsScanned++

			if isDirectObjectKeyPrefix(id) {
				mark.markObjectKey(id)
				continue
			}
			if _, alreadyQueued := mark.visitedCommits[id]; alreadyQueued {
				continue
			}
			info, err := source.GetGCCommit(ctx, id)
			if err == nil {
				prefetchedCommits[id] = info
				enqueueCommit(id)
				continue
			}
			if !errors.Is(err, ErrNotFound) {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("resolve extra gc root %s: %w", id, err)
			}
			extraRootsToResolve = append(extraRootsToResolve, id)
		}
	}

	// Walk all reachable commits (BFS over parent links) to collect every live
	// commit's root tree ID. Use batched commit lookups when supported so large
	// histories do not issue one query per commit.
	batchCommitSource, hasBatchCommits := source.(BatchCommitObjectGCSource)
	for head := 0; head < len(commitQueue); {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		if hasBatchCommits {
			batchEnd := min(head+objectGCCommitBatchSize, len(commitQueue))
			var missing []string
			for i := head; i < batchEnd; i++ {
				id := commitQueue[i]
				if _, ok := prefetchedCommits[id]; !ok {
					missing = append(missing, id)
				}
			}
			var loaded map[string]ObjectGCCommitInfo
			if len(missing) > 0 {
				var err error
				loaded, err = batchCommitSource.GetGCCommits(ctx, missing)
				if err != nil {
					stats.DurationMs = time.Since(startedAt).Milliseconds()
					return stats, fmt.Errorf("load commits batch: %w", err)
				}
			}
			for i := head; i < batchEnd; i++ {
				commitID := commitQueue[i]
				info, ok := prefetchedCommits[commitID]
				if !ok {
					info, ok = loaded[commitID]
					if !ok {
						stats.DurationMs = time.Since(startedAt).Milliseconds()
						return stats, fmt.Errorf("load commit %s: %w", commitID, ErrNotFound)
					}
				}
				addRootTree(info.RootTreeID)
				for _, parentID := range info.ParentIDs {
					enqueueCommit(parentID)
				}
			}
			head = batchEnd
			continue
		}
		commitID := commitQueue[head]
		head++
		info, ok := prefetchedCommits[commitID]
		if !ok {
			var err error
			info, err = source.GetGCCommit(ctx, commitID)
			if err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("load commit %s: %w", commitID, err)
			}
		}
		addRootTree(info.RootTreeID)
		for _, parentID := range info.ParentIDs {
			enqueueCommit(parentID)
		}
	}

	// Walk all live Merkle trees with bounded concurrency, memoizing visited
	// tree IDs before dispatch so shared subtrees are traversed strictly once.
	if len(rootTrees) > 0 {
		type treeWorkItem struct {
			rootTreeID string
			dirPath    string
			treeID     string
		}
		walkCtx, walkCancel := context.WithCancel(ctx)
		defer walkCancel()

		var (
			workMu   sync.Mutex
			cond     = sync.NewCond(&workMu)
			queue    = make([]treeWorkItem, 0, len(rootTrees))
			active   int
			firstErr error
		)
		enqueueTreeLocked := func(rootTreeID, dirPath, treeID string) {
			memoKey := strings.TrimSpace(treeID)
			if memoKey == "" {
				memoKey = rootTreeID + ":" + dirPath
			}
			if _, visited := mark.visitedTrees[memoKey]; visited {
				return
			}
			mark.visitedTrees[memoKey] = struct{}{}
			queue = append(queue, treeWorkItem{
				rootTreeID: rootTreeID,
				dirPath:    dirPath,
				treeID:     treeID,
			})
		}
		for _, treeID := range rootTrees {
			enqueueTreeLocked(treeID, "/", treeID)
		}

		if len(queue) > 0 {
			stopWatch := make(chan struct{})
			go func() {
				select {
				case <-walkCtx.Done():
					workMu.Lock()
					cond.Broadcast()
					workMu.Unlock()
				case <-stopWatch:
				}
			}()

			workers := min(objectGCTreeWalkConcurrency, len(queue))
			var wg sync.WaitGroup
			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for {
						workMu.Lock()
						for len(queue) == 0 && active > 0 && firstErr == nil && walkCtx.Err() == nil {
							cond.Wait()
						}
						if firstErr != nil || walkCtx.Err() != nil || (len(queue) == 0 && active == 0) {
							workMu.Unlock()
							return
						}
						item := queue[len(queue)-1]
						queue = queue[:len(queue)-1]
						active++
						workMu.Unlock()

						entries, err := source.ListGCTreeNode(walkCtx, item.rootTreeID, item.dirPath, item.treeID)

						workMu.Lock()
						active--
						if err != nil {
							if firstErr == nil {
								firstErr = fmt.Errorf("walk tree %s path %s: %w", item.rootTreeID, item.dirPath, err)
								walkCancel()
							}
							cond.Broadcast()
							workMu.Unlock()
							return
						}
						stats.TreesVisited++
						if tid := strings.TrimSpace(item.treeID); tid != "" {
							mark.markTreeID(tid)
						} else if item.dirPath == "/" {
							mark.markTreeID(item.rootTreeID)
						}
						for _, entry := range entries {
							switch entry.Kind {
							case "file":
								mark.markBlobID(entry.BlobID)
								mark.markContentHash(entry.ContentHash)
							case "directory":
								enqueueTreeLocked(item.rootTreeID, entry.Path, entry.TreeID)
							}
						}
						if len(queue) > 0 || active == 0 {
							cond.Broadcast()
						}
						workMu.Unlock()
					}
				}()
			}
			wg.Wait()
			close(stopWatch)
			if firstErr != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, firstErr
			}
			if err := ctx.Err(); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, err
			}
		}
	}

	var walkTree func(rootTreeID, dirPath, treeID string, allowNotFound bool) error
	walkTree = func(rootTreeID, dirPath, treeID string, allowNotFound bool) error {
		memoKey := strings.TrimSpace(treeID)
		if memoKey == "" {
			memoKey = rootTreeID + ":" + dirPath
		}
		if _, visited := mark.visitedTrees[memoKey]; visited {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := source.ListGCTreeNode(ctx, rootTreeID, dirPath, treeID)
		if err != nil {
			if allowNotFound && isObjectDeleteNotFound(err) {
				return ErrNotFound
			}
			return fmt.Errorf("walk tree %s path %s: %w", rootTreeID, dirPath, err)
		}
		mark.visitedTrees[memoKey] = struct{}{}
		stats.TreesVisited++
		if tid := strings.TrimSpace(treeID); tid != "" {
			mark.markTreeID(tid)
		} else if dirPath == "/" {
			mark.markTreeID(rootTreeID)
		}
		for _, entry := range entries {
			switch entry.Kind {
			case "file":
				mark.markBlobID(entry.BlobID)
				mark.markContentHash(entry.ContentHash)
			case "directory":
				if err := walkTree(rootTreeID, entry.Path, entry.TreeID, false); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, id := range extraRootsToResolve {
		err := walkTree(id, "/", id, true)
		if err == nil {
			continue
		}
		if errors.Is(err, ErrNotFound) {
			// Extra root was not a commit or tree; treat as a direct blob ID /
			// content hash / object key, and if it is a warm build-cache
			// SnapshotManifest blob, also mark every file blob it references.
			mark.markBlobID(id)
			mark.markContentHash(id)
			mark.markObjectKey(id)
			if err := markCacheSnapshotManifestBlobs(ctx, objects, id, mark); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("read warm cache manifest %s: %w", id, err)
			}
			continue
		}
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, err
	}

	// Stream candidate blobs from metadata (in bounded keyset pages when
	// PagedObjectGCSource is supported) and compute transitive live closure
	// across BlobID, ContentHash, and StorageLocation so shared object keys are
	// never deleted when any live blob points to them.
	_, hasLister := objects.(ObjectLister)
	var seenLocations map[string]struct{}
	if hasLister {
		seenLocations = make(map[string]struct{})
	}
	liveCandidateBlobIDs := make(map[string]struct{})
	var reclaimable []sweepCandidate

	classifyCandidate := func(c ObjectGCCandidate) {
		stats.CandidatesScanned++
		loc := strings.TrimSpace(c.StorageLocation)
		if hasLister && loc != "" {
			seenLocations[loc] = struct{}{}
		}
		if mark.isCandidateLive(c) {
			if id := strings.TrimSpace(c.BlobID); id != "" {
				liveCandidateBlobIDs[id] = struct{}{}
			}
			return
		}
		if c.CreatedAt.IsZero() || !c.CreatedAt.Before(cutoff) {
			stats.SkippedGraceWindow++
			return
		}
		reclaimable = append(reclaimable, sweepCandidate{
			blobID:          strings.TrimSpace(c.BlobID),
			storageLocation: loc,
			size:            c.Size,
			createdAt:       c.CreatedAt.UTC(),
		})
	}

	if pagedSource, ok := source.(PagedObjectGCSource); ok {
		for {
			changed := false
			if err := streamGCCandidatePages(ctx, pagedSource, DefaultObjectGCCandidatePageSize, func(page []ObjectGCCandidate) error {
				if mark.closeOverCandidatesPass(page) {
					changed = true
				}
				return nil
			}); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("list gc blob candidates: %w", err)
			}
			if !changed {
				break
			}
		}
		if err := streamGCCandidatePages(ctx, pagedSource, DefaultObjectGCCandidatePageSize, func(page []ObjectGCCandidate) error {
			for _, c := range page {
				classifyCandidate(c)
			}
			return nil
		}); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("list gc blob candidates: %w", err)
		}
	} else {
		candidates, err := source.ListGCBlobCandidates(ctx)
		if err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("list gc blob candidates: %w", err)
		}
		mark.closeOverCandidates(candidates)
		for _, c := range candidates {
			classifyCandidate(c)
		}
	}

	// Count live blobs accurately: all live candidates plus any directly marked
	// blob IDs that were not present in the candidates slice.
	liveBlobCount := int64(len(liveCandidateBlobIDs))
	for id := range mark.liveBlobIDs {
		if _, inCandidates := liveCandidateBlobIDs[id]; !inCandidates {
			liveBlobCount++
		}
	}
	stats.LiveBlobs = liveBlobCount

	// Optional loose-object, FastCDC chunk, and tree-object enumeration when
	// the object store implements ObjectLister and/or the source implements
	// PagedPackedTreeGCSource.
	//
	// Loose blob/chunk sweeping is scoped strictly to "blobs/" and
	// "blobs/chunks/". Before sweeping any FastCDC chunk, every live blob key
	// is probed for FastCDC manifests; any unreadable or corrupt manifest
	// aborts sweeping "blobs/chunks/" safely for this pass.
	//
	// Tree sweeping covers loose "trees/" objects, packed "trees/" index rows
	// (deleting only packed_objects rows without issuing wasteful per-key
	// object-store Delete calls), and unreferenced "packs/trees/*.pack" files.
	// Before sweeping any tree object or pack, every live tree node (including
	// multi-level v2 binary Prolly-tree internal and leaf chunks) is read and
	// decoded; any unreadable or corrupt live tree node aborts all tree
	// sweeping safely for this pass (fail closed).
	var (
		looseTreeByKey          map[string]ObjectInfo
		packedTreeByKey         map[string]PackedTreeGCCandidate
		listedTreePacksByKey    map[string]ObjectInfo
		alreadyOrphanedPackKeys []string
	)
	packedTreeSource, hasPackedTreeSource := source.(PagedPackedTreeGCSource)
	packedPackSource, hasPackedPackSource := source.(PackedPackGCSource)
	var treeFallbackReader ObjectReader
	if trs, ok := source.(TreeObjectReaderSource); ok {
		treeFallbackReader = trs.GCTreeObjectReader()
	}

	if objects != nil {
		if lister, ok := objects.(ObjectLister); ok {
			listed, err := lister.ListObjects(ctx, "blobs/")
			if err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("list blob objects: %w", err)
			}
			var chunkObjects []ObjectInfo
			hasEligibleChunkCandidate := false
			for _, obj := range listed {
				key := strings.TrimSpace(obj.Key)
				if isSafeSweepableChunkKey(key) {
					if _, alreadySeen := seenLocations[key]; alreadySeen {
						continue
					}
					seenLocations[key] = struct{}{}
					chunkObjects = append(chunkObjects, obj)
					if !mark.isChunkKeyLive(key) && !obj.LastModified.IsZero() && obj.LastModified.Before(cutoff) {
						hasEligibleChunkCandidate = true
					}
					continue
				}
				if !isSafeSweepableLooseBlobKey(key) {
					continue
				}
				if _, alreadySeen := seenLocations[key]; alreadySeen {
					continue
				}
				seenLocations[key] = struct{}{}
				stats.CandidatesScanned++
				if mark.isObjectKeyLive(key) {
					continue
				}
				if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
					stats.SkippedGraceWindow++
					continue
				}
				reclaimable = append(reclaimable, sweepCandidate{
					storageLocation: key,
					size:            obj.Size,
					createdAt:       obj.LastModified.UTC(),
				})
			}

			if len(chunkObjects) > 0 {
				chunkSweepSafe := true
				if hasEligibleChunkCandidate {
					ok, err := collectLiveCDCChunkKeys(ctx, objects, mark)
					if err != nil {
						stats.DurationMs = time.Since(startedAt).Milliseconds()
						return stats, err
					}
					chunkSweepSafe = ok
				}
				if chunkSweepSafe {
					for _, obj := range chunkObjects {
						key := strings.TrimSpace(obj.Key)
						stats.CandidatesScanned++
						if mark.isChunkKeyLive(key) {
							continue
						}
						if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
							stats.SkippedGraceWindow++
							continue
						}
						reclaimable = append(reclaimable, sweepCandidate{
							storageLocation: key,
							size:            obj.Size,
							createdAt:       obj.LastModified.UTC(),
						})
					}
				}
			}

			listedTrees, err := lister.ListObjects(ctx, "trees/")
			if err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("list tree objects: %w", err)
			}
			for _, obj := range listedTrees {
				key := strings.TrimSpace(obj.Key)
				if !isSafeSweepableTreeKey(key) {
					continue
				}
				if _, alreadySeen := seenLocations[key]; alreadySeen {
					continue
				}
				seenLocations[key] = struct{}{}
				if looseTreeByKey == nil {
					looseTreeByKey = make(map[string]ObjectInfo, len(listedTrees))
				}
				obj.Key = key
				looseTreeByKey[key] = obj
			}

			if hasPackedPackSource {
				listedPacks, err := lister.ListObjects(ctx, "packs/trees/")
				if err != nil {
					stats.DurationMs = time.Since(startedAt).Milliseconds()
					return stats, fmt.Errorf("list tree pack objects: %w", err)
				}
				if len(listedPacks) > 0 {
					listedTreePacksByKey = make(map[string]ObjectInfo, len(listedPacks))
					packKeys := make([]string, 0, len(listedPacks))
					for _, obj := range listedPacks {
						key := strings.TrimSpace(obj.Key)
						if !isSafeSweepableTreePackKey(key) {
							continue
						}
						if _, dup := listedTreePacksByKey[key]; dup {
							continue
						}
						obj.Key = key
						listedTreePacksByKey[key] = obj
						packKeys = append(packKeys, key)
					}
					if len(packKeys) > 0 {
						alreadyOrphanedPackKeys, err = packedPackSource.FilterUnreferencedPackKeys(ctx, packKeys)
						if err != nil {
							stats.DurationMs = time.Since(startedAt).Milliseconds()
							return stats, fmt.Errorf("check unreferenced tree packs: %w", err)
						}
						sort.Strings(alreadyOrphanedPackKeys)
					}
				}
			}
		}
	}

	if hasPackedTreeSource {
		if err := streamGCPackedTreeCandidatePages(ctx, packedTreeSource, DefaultObjectGCCandidatePageSize, func(page []PackedTreeGCCandidate) error {
			for _, c := range page {
				key := strings.TrimSpace(c.ObjectKey)
				if !isSafeSweepableTreeKey(key) {
					continue
				}
				if packedTreeByKey == nil {
					packedTreeByKey = make(map[string]PackedTreeGCCandidate, len(page))
				}
				c.ObjectKey = key
				c.PackKey = strings.TrimSpace(c.PackKey)
				packedTreeByKey[key] = c
			}
			return nil
		}); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("list gc packed tree candidates: %w", err)
		}
	}

	if len(looseTreeByKey) > 0 || len(packedTreeByKey) > 0 || len(alreadyOrphanedPackKeys) > 0 {
		hasEligibleTreeCandidate := false
		for key, obj := range looseTreeByKey {
			if !mark.isTreeKeyLive(key) && !obj.LastModified.IsZero() && obj.LastModified.Before(cutoff) {
				hasEligibleTreeCandidate = true
				break
			}
		}
		if !hasEligibleTreeCandidate {
			for key, c := range packedTreeByKey {
				if !mark.isTreeKeyLive(key) && !c.CreatedAt.IsZero() && c.CreatedAt.Before(cutoff) {
					hasEligibleTreeCandidate = true
					break
				}
			}
		}
		if !hasEligibleTreeCandidate {
			for _, pk := range alreadyOrphanedPackKeys {
				obj := listedTreePacksByKey[pk]
				if !obj.LastModified.IsZero() && obj.LastModified.Before(cutoff) {
					hasEligibleTreeCandidate = true
					break
				}
			}
		}

		treeSweepSafe := true
		if hasEligibleTreeCandidate {
			ok, err := collectLiveTreeNodeKeys(ctx, objects, treeFallbackReader, mark)
			if err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, err
			}
			treeSweepSafe = ok
		}

		if treeSweepSafe {
			treeKeySet := make(map[string]struct{}, len(looseTreeByKey)+len(packedTreeByKey))
			for key := range looseTreeByKey {
				treeKeySet[key] = struct{}{}
			}
			for key := range packedTreeByKey {
				treeKeySet[key] = struct{}{}
			}
			allTreeKeys := make([]string, 0, len(treeKeySet))
			for key := range treeKeySet {
				allTreeKeys = append(allTreeKeys, key)
			}
			sort.Strings(allTreeKeys)

			for _, key := range allTreeKeys {
				stats.CandidatesScanned++
				if mark.isTreeKeyLive(key) {
					continue
				}
				looseObj, isLoose := looseTreeByKey[key]
				packedCand, isPacked := packedTreeByKey[key]
				switch {
				case isLoose && !isPacked:
					if looseObj.LastModified.IsZero() || !looseObj.LastModified.Before(cutoff) {
						stats.SkippedGraceWindow++
						continue
					}
					reclaimable = append(reclaimable, sweepCandidate{
						storageLocation: key,
						size:            looseObj.Size,
						createdAt:       looseObj.LastModified.UTC(),
					})
				case !isLoose && isPacked:
					if packedCand.CreatedAt.IsZero() || !packedCand.CreatedAt.Before(cutoff) {
						stats.SkippedGraceWindow++
						continue
					}
					reclaimable = append(reclaimable, sweepCandidate{
						packedTreeKey: key,
						packedPackKey: packedCand.PackKey,
						size:          packedCand.Size,
						createdAt:     packedCand.CreatedAt.UTC(),
					})
				case isLoose && isPacked:
					// Conservative grace check: if either the loose object or
					// packed_objects row is recent or lacks a timestamp, skip both.
					if looseObj.LastModified.IsZero() || !looseObj.LastModified.Before(cutoff) ||
						packedCand.CreatedAt.IsZero() || !packedCand.CreatedAt.Before(cutoff) {
						stats.SkippedGraceWindow++
						continue
					}
					ts := looseObj.LastModified.UTC()
					if packedCand.CreatedAt.UTC().After(ts) {
						ts = packedCand.CreatedAt.UTC()
					}
					size := looseObj.Size
					if packedCand.Size > 0 {
						size += packedCand.Size
					}
					reclaimable = append(reclaimable, sweepCandidate{
						storageLocation: key,
						packedTreeKey:   key,
						packedPackKey:   packedCand.PackKey,
						size:            size,
						createdAt:       ts,
					})
				}
			}

			for _, packKey := range alreadyOrphanedPackKeys {
				obj := listedTreePacksByKey[packKey]
				stats.CandidatesScanned++
				if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
					stats.SkippedGraceWindow++
					continue
				}
				reclaimable = append(reclaimable, sweepCandidate{
					storageLocation: packKey,
					size:            obj.Size,
					createdAt:       obj.LastModified.UTC(),
				})
			}
		}
	}

	// Sweep oldest unreachable objects first for deterministic behavior under
	// MaxObjects bounds.
	sort.Slice(reclaimable, func(i, j int) bool {
		if !reclaimable[i].createdAt.Equal(reclaimable[j].createdAt) {
			return reclaimable[i].createdAt.Before(reclaimable[j].createdAt)
		}
		if reclaimable[i].storageLocation != reclaimable[j].storageLocation {
			return reclaimable[i].storageLocation < reclaimable[j].storageLocation
		}
		if reclaimable[i].packedTreeKey != reclaimable[j].packedTreeKey {
			return reclaimable[i].packedTreeKey < reclaimable[j].packedTreeKey
		}
		return reclaimable[i].blobID < reclaimable[j].blobID
	})
	if opts.MaxObjects > 0 && len(reclaimable) > opts.MaxObjects {
		reclaimable = reclaimable[:opts.MaxObjects]
	}

	if opts.DryRun {
		for _, item := range reclaimable {
			stats.ReclaimedObjects++
			if item.size > 0 {
				stats.ReclaimedBytes += item.size
			}
		}
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, nil
	}

	// Batched deletion: remove loose objects from object storage first (using
	// ObjectBatchDeleter chunked up to DefaultObjectGCBatchDeleteLimit keys per
	// call when supported, otherwise single Delete), then delete corresponding
	// blob metadata rows and packed_objects tree index rows in batches of
	// BatchSize. Packed-only trees have storageLocation == "" so no wasteful
	// per-key object-store Delete calls are issued for them.
	batchDeleter, hasBatchDeleter := objects.(ObjectBatchDeleter)
	deletedLocations := make(map[string]struct{}, len(reclaimable))
	touchedPackKeys := make(map[string]struct{})
	for start := 0; start < len(reclaimable); start += batchSize {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		end := start + batchSize
		if end > len(reclaimable) {
			end = len(reclaimable)
		}
		batch := reclaimable[start:end]
		succeededItems := make([]sweepCandidate, 0, len(batch))
		var deleteErr error

		if objects != nil && hasBatchDeleter {
			keysToDelete := make([]string, 0, len(batch))
			queuedInBatch := make(map[string]struct{}, len(batch))
			for _, item := range batch {
				if item.storageLocation == "" {
					continue
				}
				if !isSafeObjectKey(item.storageLocation) {
					deleteErr = fmt.Errorf("refusing to delete unsafe object key %q: %w", item.storageLocation, ErrInvalid)
					break
				}
				if _, alreadyDeleted := deletedLocations[item.storageLocation]; alreadyDeleted {
					continue
				}
				if _, dup := queuedInBatch[item.storageLocation]; dup {
					continue
				}
				queuedInBatch[item.storageLocation] = struct{}{}
				keysToDelete = append(keysToDelete, item.storageLocation)
			}

			if deleteErr == nil && len(keysToDelete) > 0 {
				for kStart := 0; kStart < len(keysToDelete); kStart += DefaultObjectGCBatchDeleteLimit {
					if err := ctx.Err(); err != nil {
						deleteErr = err
						break
					}
					kEnd := kStart + DefaultObjectGCBatchDeleteLimit
					if kEnd > len(keysToDelete) {
						kEnd = len(keysToDelete)
					}
					keyChunk := keysToDelete[kStart:kEnd]
					if err := batchDeleter.DeleteBatch(ctx, keyChunk); err != nil && !isObjectDeleteNotFound(err) {
						deleteErr = fmt.Errorf("delete object batch (%d keys): %w", len(keyChunk), err)
						break
					}
					for _, k := range keyChunk {
						deletedLocations[k] = struct{}{}
					}
				}
			}

			for _, item := range batch {
				if item.storageLocation != "" {
					if _, ok := deletedLocations[item.storageLocation]; !ok {
						continue
					}
				} else if deleteErr != nil {
					continue
				}
				succeededItems = append(succeededItems, item)
			}
		} else {
			for _, item := range batch {
				if err := ctx.Err(); err != nil {
					deleteErr = err
					break
				}
				if objects != nil && item.storageLocation != "" {
					if !isSafeObjectKey(item.storageLocation) {
						deleteErr = fmt.Errorf("refusing to delete unsafe object key %q: %w", item.storageLocation, ErrInvalid)
						break
					}
					if _, alreadyDeleted := deletedLocations[item.storageLocation]; !alreadyDeleted {
						if err := objects.Delete(ctx, item.storageLocation); err != nil && !isObjectDeleteNotFound(err) {
							deleteErr = fmt.Errorf("delete object %s: %w", item.storageLocation, err)
							break
						}
						deletedLocations[item.storageLocation] = struct{}{}
					}
				}
				succeededItems = append(succeededItems, item)
			}
		}

		deletedBlobIDs := make([]string, 0, len(succeededItems))
		deletedPackedTreeKeys := make([]string, 0, len(succeededItems))
		for _, item := range succeededItems {
			if item.blobID != "" {
				deletedBlobIDs = append(deletedBlobIDs, item.blobID)
			}
			if item.packedTreeKey != "" {
				deletedPackedTreeKeys = append(deletedPackedTreeKeys, item.packedTreeKey)
			}
		}

		if len(deletedBlobIDs) > 0 {
			if err := source.DeleteGCBlobs(ctx, deletedBlobIDs); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("delete blob metadata batch: %w", err)
			}
		}
		if len(deletedPackedTreeKeys) > 0 && hasPackedTreeSource {
			if err := packedTreeSource.DeleteGCPackedTreeKeys(ctx, deletedPackedTreeKeys); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("delete packed tree index batch: %w", err)
			}
		}
		for _, item := range succeededItems {
			stats.ReclaimedObjects++
			if item.size > 0 {
				stats.ReclaimedBytes += item.size
			}
			if item.packedPackKey != "" {
				touchedPackKeys[item.packedPackKey] = struct{}{}
			}
		}
		if deleteErr != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, deleteErr
		}
	}

	// Reclaim any "packs/trees/*.pack" files that became 100% empty after this
	// pass removed their last packed_objects rows. Partially-live packs still
	// have rows in packed_objects and are compacted by runPackCompaction.
	if objects != nil && hasPackedPackSource && len(touchedPackKeys) > 0 {
		safeTouched := make([]string, 0, len(touchedPackKeys))
		for pk := range touchedPackKeys {
			if isSafeSweepableTreePackKey(pk) {
				safeTouched = append(safeTouched, pk)
			}
		}
		sort.Strings(safeTouched)
		if len(safeTouched) > 0 {
			emptiedPacks, err := packedPackSource.FilterUnreferencedPackKeys(ctx, safeTouched)
			if err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("check emptied tree packs: %w", err)
			}
			packsToDelete := make([]string, 0, len(emptiedPacks))
			for _, pk := range emptiedPacks {
				if !isSafeSweepableTreePackKey(pk) {
					continue
				}
				if hasLister {
					info, exists := listedTreePacksByKey[pk]
					if !exists || info.LastModified.IsZero() || !info.LastModified.Before(cutoff) {
						continue
					}
				}
				packsToDelete = append(packsToDelete, pk)
			}
			sort.Strings(packsToDelete)
			if len(packsToDelete) > 0 {
				if err := deleteObjectKeys(ctx, objects, batchDeleter, hasBatchDeleter, packsToDelete); err != nil {
					stats.DurationMs = time.Since(startedAt).Milliseconds()
					return stats, fmt.Errorf("delete emptied tree packs: %w", err)
				}
			}
		}
	}

	stats.DurationMs = time.Since(startedAt).Milliseconds()
	return stats, nil
}

type sweepCandidate struct {
	blobID          string
	storageLocation string
	packedTreeKey   string
	packedPackKey   string
	size            int64
	createdAt       time.Time
}

type objectGCMarkState struct {
	visitedCommits    map[string]struct{}
	queuedRootTrees   map[string]struct{}
	visitedTrees      map[string]struct{}
	liveTreeIDs       map[string]struct{}
	liveTreeKeys      map[string]struct{}
	liveBlobIDs       map[string]struct{}
	liveContentHashes map[string]struct{}
	liveObjectKeys    map[string]struct{}
	liveChunkKeys     map[string]struct{}
	leafChunkBlobKeys map[string]struct{}
}

func newObjectGCMarkState() *objectGCMarkState {
	m := &objectGCMarkState{
		visitedCommits:    map[string]struct{}{},
		queuedRootTrees:   map[string]struct{}{},
		visitedTrees:      map[string]struct{}{},
		liveTreeIDs:       map[string]struct{}{},
		liveTreeKeys:      map[string]struct{}{},
		liveBlobIDs:       map[string]struct{}{},
		liveContentHashes: map[string]struct{}{},
		liveObjectKeys:    map[string]struct{}{},
		liveChunkKeys:     map[string]struct{}{},
		leafChunkBlobKeys: map[string]struct{}{},
	}
	// Always retain the canonical empty root tree object written by EnsureEmptyRoot.
	if emptyKey := treestore.Key(treestore.EmptyRootID()); emptyKey != "" {
		m.liveTreeKeys[emptyKey] = struct{}{}
		m.liveObjectKeys[emptyKey] = struct{}{}
	}
	return m
}

func (m *objectGCMarkState) markTreeID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	m.liveTreeIDs[id] = struct{}{}
	if strings.HasPrefix(id, "trees/") {
		m.liveTreeKeys[id] = struct{}{}
		m.liveObjectKeys[id] = struct{}{}
		return
	}
	if key := treestore.Key(id); key != "" {
		m.liveTreeKeys[key] = struct{}{}
		m.liveObjectKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) isTreeKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveTreeKeys[key]; ok {
		return true
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	if strings.HasPrefix(key, "trees/") {
		suffix := strings.TrimPrefix(key, "trees/")
		if _, ok := m.liveTreeIDs[suffix]; ok {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) markChunkHash(hash string) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return
	}
	if key := objectstore.ChunkKey(hash); key != "" {
		m.liveChunkKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) isChunkKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveChunkKeys[key]; ok {
		return true
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	return false
}

func (m *objectGCMarkState) markBlobID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	m.liveBlobIDs[id] = struct{}{}
}

func (m *objectGCMarkState) markContentHash(hash string) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return
	}
	m.liveContentHashes[hash] = struct{}{}
	if key := objectstore.BlobKey(hash); key != "" {
		m.liveObjectKeys[key] = struct{}{}
	}
}

func (m *objectGCMarkState) markObjectKey(key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	m.liveObjectKeys[key] = struct{}{}
	if strings.HasPrefix(key, "trees/") {
		m.liveTreeKeys[key] = struct{}{}
	}
	if strings.HasPrefix(key, "blobs/") {
		suffix := strings.TrimPrefix(key, "blobs/")
		if suffix != "" {
			m.liveContentHashes[suffix] = struct{}{}
			if !strings.HasPrefix(suffix, "sha256:") && !strings.HasPrefix(suffix, "cdc:") {
				m.liveContentHashes["sha256:"+suffix] = struct{}{}
			}
		}
	}
}

func (m *objectGCMarkState) isCandidateLive(c ObjectGCCandidate) bool {
	if id := strings.TrimSpace(c.BlobID); id != "" {
		if _, ok := m.liveBlobIDs[id]; ok {
			return true
		}
	}
	if h := strings.TrimSpace(c.ContentHash); h != "" {
		if _, ok := m.liveContentHashes[h]; ok {
			return true
		}
		if key := objectstore.BlobKey(h); key != "" {
			if _, ok := m.liveObjectKeys[key]; ok {
				return true
			}
		}
	}
	if loc := strings.TrimSpace(c.StorageLocation); loc != "" {
		if m.isObjectKeyLive(loc) {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) isObjectKeyLive(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if _, ok := m.liveObjectKeys[key]; ok {
		return true
	}
	if strings.HasPrefix(key, "blobs/") {
		suffix := strings.TrimPrefix(key, "blobs/")
		if _, ok := m.liveContentHashes[suffix]; ok {
			return true
		}
		if _, ok := m.liveContentHashes["sha256:"+suffix]; ok {
			return true
		}
		if _, ok := m.liveBlobIDs[suffix]; ok {
			return true
		}
		if _, ok := m.liveBlobIDs["sha256:"+suffix]; ok {
			return true
		}
	}
	return false
}

func (m *objectGCMarkState) closeOverCandidates(candidates []ObjectGCCandidate) {
	for m.closeOverCandidatesPass(candidates) {
	}
}

func (m *objectGCMarkState) closeOverCandidatesPass(candidates []ObjectGCCandidate) bool {
	changed := false
	for _, c := range candidates {
		if !m.isCandidateLive(c) {
			continue
		}
		if id := strings.TrimSpace(c.BlobID); id != "" {
			if _, ok := m.liveBlobIDs[id]; !ok {
				m.liveBlobIDs[id] = struct{}{}
				changed = true
			}
		}
		if h := strings.TrimSpace(c.ContentHash); h != "" {
			if _, ok := m.liveContentHashes[h]; !ok {
				m.liveContentHashes[h] = struct{}{}
				changed = true
			}
			if key := objectstore.BlobKey(h); key != "" {
				if _, ok := m.liveObjectKeys[key]; !ok {
					m.liveObjectKeys[key] = struct{}{}
					changed = true
				}
			}
		}
		if loc := strings.TrimSpace(c.StorageLocation); loc != "" {
			if _, ok := m.liveObjectKeys[loc]; !ok {
				m.liveObjectKeys[loc] = struct{}{}
				changed = true
			}
		}
	}
	return changed
}

func streamGCCandidatePages(ctx context.Context, source PagedObjectGCSource, pageSize int, fn func(page []ObjectGCCandidate) error) error {
	if pageSize <= 0 {
		pageSize = DefaultObjectGCCandidatePageSize
	}
	afterBlobID := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := source.ListGCBlobCandidatesPage(ctx, afterBlobID, pageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := fn(page); err != nil {
			return err
		}
		lastID := page[len(page)-1].BlobID
		if lastID == "" || (afterBlobID != "" && lastID <= afterBlobID) {
			return fmt.Errorf("paged gc candidate cursor did not advance (%q <= %q)", lastID, afterBlobID)
		}
		afterBlobID = lastID
		if len(page) < pageSize {
			return nil
		}
	}
}

// collectLiveCDCChunkKeys inspects every live blob key in mark.liveObjectKeys
// for a FastCDC manifest (probing the first 64 bytes before reading full
// manifests) and marks every referenced chunk key live in mark.liveChunkKeys.
//
// Returns (true, nil) only when every live blob was successfully inspected.
// If any live blob cannot be read or has an unreadable/corrupt CDC manifest,
// returns (false, nil) so the caller aborts sweeping "blobs/chunks/" safely
// rather than risking data loss. Context cancellation returns (false, err).
func collectLiveCDCChunkKeys(ctx context.Context, objects objectstore.Store, mark *objectGCMarkState) (bool, error) {
	if objects == nil {
		return false, nil
	}
	liveBlobKeys := make([]string, 0, len(mark.liveObjectKeys))
	for key := range mark.liveObjectKeys {
		if !isSafeSweepableLooseBlobKey(key) {
			continue
		}
		liveBlobKeys = append(liveBlobKeys, key)
	}
	sort.Strings(liveBlobKeys)

	for _, key := range liveBlobKeys {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		rc, err := objects.Get(ctx, key, 0, cdcManifestProbeBytes)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if _, isLeafChunk := mark.leafChunkBlobKeys[key]; isLeafChunk && isObjectDeleteNotFound(err) {
				continue
			}
			// R2/S3 returns HTTP 416 InvalidRange for ranged reads (bytes=0-63)
			// on 0-byte objects (such as empty files). Fall back to an unranged
			// Get limited to cdcManifestProbeBytes before aborting chunk sweep.
			if !isObjectDeleteNotFound(err) {
				rc, err = objects.Get(ctx, key, 0, 0)
			}
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				slog.Warn("aborting FastCDC chunk sweep: failed to probe live blob manifest", "key", key, "error", err)
				return false, nil
			}
		}
		probe, readErr := io.ReadAll(io.LimitReader(rc, cdcManifestProbeBytes))
		_ = rc.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to read live blob manifest probe", "key", key, "error", readErr)
			return false, nil
		}
		if !cdc.HasManifestPrefix(probe) {
			continue
		}

		fullRC, err := objects.Get(ctx, key, 0, 0)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to read live CDC manifest", "key", key, "error", err)
			return false, nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(fullRC, maxCDCManifestBytes+1))
		_ = fullRC.Close()
		if readErr != nil || len(raw) > maxCDCManifestBytes {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			slog.Warn("aborting FastCDC chunk sweep: failed to load live CDC manifest", "key", key, "error", readErr, "bytes", len(raw))
			return false, nil
		}
		manifest, decErr := cdc.DecodeManifest(raw)
		if decErr != nil {
			slog.Warn("aborting FastCDC chunk sweep: failed to decode live CDC manifest", "key", key, "error", decErr)
			return false, nil
		}
		for _, ch := range manifest.Chunks {
			mark.markChunkHash(ch.Hash)
		}
	}
	return true, nil
}

func isDirectObjectKeyPrefix(s string) bool {
	return strings.HasPrefix(s, "blobs/") ||
		strings.HasPrefix(s, "trees/") ||
		strings.HasPrefix(s, "chunks/") ||
		strings.HasPrefix(s, "cache/")
}

// isSafeObjectKey rejects empty, absolute, backslash, control-character, or
// path-traversal object keys before passing them to objectstore.Store.Delete.
func isSafeObjectKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00") {
		return false
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	cleaned := path.Clean(key)
	if cleaned != key || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || strings.HasSuffix(cleaned, "/..") {
		return false
	}
	return true
}

// isSafeSweepableLooseBlobKey permits only canonical loose whole-blob keys
// under "blobs/" and excludes FastCDC chunk storage under "blobs/chunks/".
func isSafeSweepableLooseBlobKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	if !strings.HasPrefix(key, "blobs/") || len(key) <= len("blobs/") {
		return false
	}
	if strings.HasPrefix(key, "blobs/chunks/") {
		return false
	}
	return true
}

// isSafeSweepableChunkKey permits only canonical FastCDC chunk keys under
// "blobs/chunks/".
func isSafeSweepableChunkKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "blobs/chunks/") && len(key) > len("blobs/chunks/")
}

// isSafeSweepableTreeKey permits only safe object keys under "trees/".
func isSafeSweepableTreeKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "trees/") && len(key) > len("trees/")
}

// isSafeSweepableTreePackKey permits only safe ".pack" object keys under
// "packs/trees/".
func isSafeSweepableTreePackKey(key string) bool {
	if !isSafeObjectKey(key) {
		return false
	}
	return strings.HasPrefix(key, "packs/trees/") &&
		strings.HasSuffix(key, ".pack") &&
		len(key) > len("packs/trees/")+len(".pack")
}

func deleteObjectKeys(ctx context.Context, objects objectstore.Store, batchDeleter ObjectBatchDeleter, hasBatchDeleter bool, keys []string) error {
	if objects == nil || len(keys) == 0 {
		return nil
	}
	for _, k := range keys {
		if !isSafeObjectKey(k) {
			return fmt.Errorf("refusing to delete unsafe object key %q: %w", k, ErrInvalid)
		}
	}
	if hasBatchDeleter {
		for start := 0; start < len(keys); start += DefaultObjectGCBatchDeleteLimit {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := start + DefaultObjectGCBatchDeleteLimit
			if end > len(keys) {
				end = len(keys)
			}
			chunk := keys[start:end]
			if err := batchDeleter.DeleteBatch(ctx, chunk); err != nil && !isObjectDeleteNotFound(err) {
				return err
			}
		}
		return nil
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := objects.Delete(ctx, k); err != nil && !isObjectDeleteNotFound(err) {
			return err
		}
	}
	return nil
}

func streamGCPackedTreeCandidatePages(ctx context.Context, source PagedPackedTreeGCSource, pageSize int, fn func(page []PackedTreeGCCandidate) error) error {
	if pageSize <= 0 {
		pageSize = DefaultObjectGCCandidatePageSize
	}
	afterKey := ""
	seenCursors := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := source.ListGCPackedTreeCandidatesPage(ctx, afterKey, pageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := fn(page); err != nil {
			return err
		}
		lastKey := page[len(page)-1].ObjectKey
		if lastKey == "" {
			return fmt.Errorf("paged gc packed tree cursor returned empty object key")
		}
		if _, dup := seenCursors[lastKey]; dup || lastKey == afterKey {
			return fmt.Errorf("paged gc packed tree cursor did not advance (%q)", lastKey)
		}
		seenCursors[lastKey] = struct{}{}
		afterKey = lastKey
	}
}

// collectLiveTreeNodeKeys walks every marked live tree object key (BFS over
// both v1 JSON and v2 binary Prolly-tree nodes) to mark all referenced internal
// chunk nodes and child directory trees live in mark.liveTreeKeys.
//
// Returns (true, nil) only when every live tree node (other than an absent
// canonical empty root tree) was successfully read and decoded. If any live
// tree node cannot be read or has an unrecognized/corrupt payload, returns
// (false, nil) so the caller aborts all tree sweeping safely for this pass.
// Context cancellation returns (false, err).
func collectLiveTreeNodeKeys(ctx context.Context, objects objectstore.Store, fallback ObjectReader, mark *objectGCMarkState) (bool, error) {
	emptyRootKey := treestore.Key(treestore.EmptyRootID())
	queue := make([]string, 0, len(mark.liveTreeKeys))
	enqueued := make(map[string]struct{}, len(mark.liveTreeKeys))
	for key := range mark.liveTreeKeys {
		if !isSafeSweepableTreeKey(key) {
			continue
		}
		queue = append(queue, key)
		enqueued[key] = struct{}{}
	}
	if len(queue) == 0 {
		return true, nil
	}
	sort.Strings(queue)

	if objects == nil && fallback == nil {
		for _, key := range queue {
			if key == emptyRootKey {
				continue
			}
			slog.Warn("aborting tree sweep: no object reader available to verify live tree node", "key", key)
			return false, nil
		}
		return true, nil
	}

	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	var (
		mu       sync.Mutex
		cond     = sync.NewCond(&mu)
		active   int
		aborted  bool
		fatalErr error
	)
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-walkCtx.Done():
			mu.Lock()
			cond.Broadcast()
			mu.Unlock()
		case <-stopWatch:
		}
	}()

	workers := min(objectGCTreeWalkConcurrency, len(queue))
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && active > 0 && !aborted && fatalErr == nil && walkCtx.Err() == nil {
					cond.Wait()
				}
				if aborted || fatalErr != nil || walkCtx.Err() != nil || (len(queue) == 0 && active == 0) {
					mu.Unlock()
					return
				}
				key := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				active++
				mu.Unlock()

				var (
					rc  io.ReadCloser
					err error
				)
				if objects != nil {
					rc, err = objects.Get(walkCtx, key, 0, 0)
					if err != nil && isObjectDeleteNotFound(err) && fallback != nil {
						rc, err = fallback.Get(walkCtx, key, 0, 0)
					}
				} else {
					rc, err = fallback.Get(walkCtx, key, 0, 0)
				}
				if err != nil {
					mu.Lock()
					active--
					if ctx.Err() != nil {
						if fatalErr == nil {
							fatalErr = ctx.Err()
						}
						walkCancel()
						cond.Broadcast()
						mu.Unlock()
						return
					}
					if key == emptyRootKey && isObjectDeleteNotFound(err) {
						if len(queue) > 0 || active == 0 {
							cond.Broadcast()
						}
						mu.Unlock()
						continue
					}
					if !aborted {
						slog.Warn("aborting tree sweep: failed to read live tree node", "key", key, "error", err)
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				raw, readErr := io.ReadAll(io.LimitReader(rc, maxTreeNodeBytes+1))
				_ = rc.Close()
				if readErr != nil || len(raw) > maxTreeNodeBytes {
					mu.Lock()
					active--
					if ctx.Err() != nil {
						if fatalErr == nil {
							fatalErr = ctx.Err()
						}
						walkCancel()
						cond.Broadcast()
						mu.Unlock()
						return
					}
					if !aborted {
						slog.Warn("aborting tree sweep: failed to load live tree node", "key", key, "error", readErr, "bytes", len(raw))
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				childTreeIDs, decErr := decodeTreeNodeChildIDs(raw)
				if decErr != nil {
					mu.Lock()
					active--
					if !aborted {
						slog.Warn("aborting tree sweep: failed to decode live tree node", "key", key, "error", decErr)
						aborted = true
						walkCancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}

				mu.Lock()
				active--
				for _, childID := range childTreeIDs {
					mark.markTreeID(childID)
					childKey := childID
					if !strings.HasPrefix(childKey, "trees/") {
						childKey = treestore.Key(childID)
					}
					if !isSafeSweepableTreeKey(childKey) {
						continue
					}
					if _, seen := enqueued[childKey]; !seen {
						enqueued[childKey] = struct{}{}
						queue = append(queue, childKey)
					}
				}
				if len(queue) > 0 || active == 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(stopWatch)
	if fatalErr != nil {
		return false, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if aborted {
		return false, nil
	}
	return true, nil
}

// decodeTreeNodeChildIDs validates a raw treestore object payload (v1 JSON or
// v2 binary leaf/internal Prolly-tree node) and returns all child tree IDs
// referenced by it (v2 internal ChunkTreeIDs or leaf directory entry TreeIDs).
func decodeTreeNodeChildIDs(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty tree node payload")
	}
	if len(data) >= len(treeV2Magic) && string(data[:len(treeV2Magic)]) == treeV2Magic {
		return decodeTreeV2ChildIDs(data)
	}
	trimmed := data
	for len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '\r' || trimmed[0] == '\n') {
		trimmed = trimmed[1:]
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("unrecognized tree payload magic")
	}
	var node treestore.Node
	if err := json.Unmarshal(data, &node); err != nil {
		return nil, err
	}
	if node.Version != "" && node.Version != treeVersionV1 {
		return nil, fmt.Errorf("unsupported json tree version %q", node.Version)
	}
	var children []string
	for _, entry := range node.Entries {
		if entry.Kind == "directory" {
			if tid := strings.TrimSpace(entry.TreeID); tid != "" {
				children = append(children, tid)
			}
		}
	}
	return children, nil
}

func decodeTreeV2ChildIDs(data []byte) ([]string, error) {
	if len(data) < 5 {
		return nil, fmt.Errorf("truncated tree v2 header")
	}
	kind := data[4]
	rem := data[5:]
	switch kind {
	case treeV2NodeKindLeaf:
		return decodeTreeV2LeafChildIDs(rem)
	case treeV2NodeKindInt:
		return decodeTreeV2InternalChildIDs(rem)
	default:
		return nil, fmt.Errorf("unsupported tree v2 node kind %d", kind)
	}
}

func decodeTreeV2LeafChildIDs(rem []byte) ([]string, error) {
	count, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 leaf count: %w", err)
	}
	if count > uint64(len(rem))/5 {
		return nil, fmt.Errorf("tree v2 leaf count %d exceeds payload length %d", count, len(rem))
	}
	var (
		prevName string
		children []string
	)
	for i := 0; i < int(count); i++ {
		var name string
		name, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d name: %w", i, err)
		}
		if i > 0 && name <= prevName {
			return nil, fmt.Errorf("tree v2 leaf entries out of order or duplicate at %q", name)
		}
		prevName = name
		if len(rem) < 1 {
			return nil, fmt.Errorf("tree v2 entry %d truncated kind", i)
		}
		kindByte := rem[0]
		rem = rem[1:]
		var entryKind string
		switch kindByte {
		case treeV2EntryKindFile:
			entryKind = "file"
		case treeV2EntryKindDir:
			entryKind = "directory"
		case treeV2EntryKindOther:
			entryKind, rem, err = gcReadLenString(rem)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d custom kind: %w", i, err)
			}
		default:
			return nil, fmt.Errorf("tree v2 entry %d unknown kind byte %d", i, kindByte)
		}
		var mode uint64
		mode, rem, err = gcReadUvarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d mode: %w", i, err)
		}
		if mode > uint64(^uint32(0)) {
			return nil, fmt.Errorf("tree v2 entry %d mode overflow", i)
		}
		_, rem, err = gcReadVarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 entry %d size: %w", i, err)
		}
		if len(rem) < 1 {
			return nil, fmt.Errorf("tree v2 entry %d truncated flags", i)
		}
		flags := rem[0]
		rem = rem[1:]
		if flags&^treeV2FlagKnownMask != 0 {
			return nil, fmt.Errorf("tree v2 entry %d unknown flags 0x%02x", i, flags)
		}
		var treeID string
		if flags&treeV2FlagHasTreeID != 0 {
			treeID, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagTreeIDRaw32 != 0)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d tree_id: %w", i, err)
			}
		}
		if flags&treeV2FlagHasBlobID != 0 {
			_, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagBlobIDRaw32 != 0)
			if err != nil {
				return nil, fmt.Errorf("tree v2 entry %d blob_id: %w", i, err)
			}
		}
		if flags&treeV2FlagHasContent != 0 {
			if flags&treeV2FlagContentEqB != 0 {
				if flags&treeV2FlagHasBlobID == 0 {
					return nil, fmt.Errorf("tree v2 entry %d sets content_hash==blob_id without blob_id", i)
				}
			} else {
				_, rem, err = gcReadDigestOrString(rem, flags&treeV2FlagContentRaw != 0)
				if err != nil {
					return nil, fmt.Errorf("tree v2 entry %d content_hash: %w", i, err)
				}
			}
		}
		if entryKind == "directory" {
			if tid := strings.TrimSpace(treeID); tid != "" {
				children = append(children, tid)
			}
		}
	}
	if len(rem) != 0 {
		return nil, fmt.Errorf("tree v2 leaf has %d trailing bytes", len(rem))
	}
	return children, nil
}

func decodeTreeV2InternalChildIDs(rem []byte) ([]string, error) {
	if len(rem) < 1 {
		return nil, fmt.Errorf("tree v2 internal truncated height")
	}
	height := rem[0]
	rem = rem[1:]
	if height == 0 {
		return nil, fmt.Errorf("tree v2 internal height must be >= 1")
	}
	totalEntries, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 internal total entries: %w", err)
	}
	chunkCount, rem, err := gcReadUvarint(rem)
	if err != nil {
		return nil, fmt.Errorf("tree v2 internal chunk count: %w", err)
	}
	if chunkCount == 0 {
		return nil, fmt.Errorf("tree v2 internal has 0 chunks")
	}
	if chunkCount > uint64(len(rem))/35 {
		return nil, fmt.Errorf("tree v2 internal chunk count %d exceeds payload length %d", chunkCount, len(rem))
	}
	children := make([]string, 0, int(chunkCount))
	var (
		prevMaxName string
		sumEntries  uint64
	)
	for i := 0; i < int(chunkCount); i++ {
		var minName, maxName string
		minName, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d min_name: %w", i, err)
		}
		maxName, rem, err = gcReadLenString(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d max_name: %w", i, err)
		}
		if minName == "" || maxName == "" || minName > maxName {
			return nil, fmt.Errorf("tree v2 chunk %d invalid range [%q, %q]", i, minName, maxName)
		}
		if i > 0 && minName <= prevMaxName {
			return nil, fmt.Errorf("tree v2 chunk %d overlaps previous chunk (%q <= %q)", i, minName, prevMaxName)
		}
		prevMaxName = maxName
		if len(rem) < sha256.Size {
			return nil, fmt.Errorf("tree v2 chunk %d truncated hash", i)
		}
		chunkID := "sha256:" + hex.EncodeToString(rem[:sha256.Size])
		rem = rem[sha256.Size:]
		var entryCount uint64
		entryCount, rem, err = gcReadUvarint(rem)
		if err != nil {
			return nil, fmt.Errorf("tree v2 chunk %d entry_count: %w", i, err)
		}
		if entryCount == 0 {
			return nil, fmt.Errorf("tree v2 chunk %d has zero entry_count", i)
		}
		if sumEntries+entryCount < sumEntries {
			return nil, fmt.Errorf("tree v2 internal entry_count overflow")
		}
		sumEntries += entryCount
		children = append(children, chunkID)
	}
	if len(rem) != 0 {
		return nil, fmt.Errorf("tree v2 internal has %d trailing bytes", len(rem))
	}
	if sumEntries != totalEntries {
		return nil, fmt.Errorf("tree v2 internal entry count mismatch: header=%d sum=%d", totalEntries, sumEntries)
	}
	return children, nil
}

func gcReadUvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid uvarint")
	}
	return v, b[n:], nil
}

func gcReadVarint(b []byte) (int64, []byte, error) {
	v, n := binary.Varint(b)
	if n <= 0 {
		return 0, nil, fmt.Errorf("invalid varint")
	}
	return v, b[n:], nil
}

func gcReadLenString(b []byte) (string, []byte, error) {
	n, rem, err := gcReadUvarint(b)
	if err != nil {
		return "", nil, err
	}
	if n > uint64(len(rem)) {
		return "", nil, fmt.Errorf("string length %d exceeds remaining %d bytes", n, len(rem))
	}
	return string(rem[:int(n)]), rem[int(n):], nil
}

func gcReadDigestOrString(b []byte, raw32 bool) (string, []byte, error) {
	if raw32 {
		if len(b) < sha256.Size {
			return "", nil, fmt.Errorf("truncated 32-byte digest")
		}
		return "sha256:" + hex.EncodeToString(b[:sha256.Size]), b[sha256.Size:], nil
	}
	return gcReadLenString(b)
}

func isObjectDeleteNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

// LiveCacheExtraRootsFunc returns an ObjectGCOptions.ExtraRoots callback backed
// by CacheStore.ListLiveCacheRootTrees so online and admin GC preserve all
// Merkle trees and SnapshotManifest blobs referenced by live warm build-cache
// snapshots while allowing expired snapshots to be reclaimed.
func LiveCacheExtraRootsFunc(caches CacheStore, nowFn func() time.Time) func(context.Context) ([]string, error) {
	if caches == nil {
		return nil
	}
	return func(ctx context.Context) ([]string, error) {
		now := time.Now().UTC()
		if nowFn != nil {
			now = nowFn().UTC()
		}
		return caches.ListLiveCacheRootTrees(ctx, now)
	}
}

func markCacheSnapshotManifestBlobs(ctx context.Context, objects objectstore.Store, rootID string, mark *objectGCMarkState) error {
	if objects == nil {
		return nil
	}
	key := objectstore.BlobKey(strings.TrimSpace(rootID))
	if key == "" || !isSafeObjectKey(key) {
		return nil
	}
	rc, err := objects.Get(ctx, key, 0, 0)
	if err != nil {
		if isObjectDeleteNotFound(err) {
			return nil
		}
		return err
	}
	defer rc.Close()

	raw, err := io.ReadAll(io.LimitReader(rc, cachecfg.MaxSnapshotManifestBytes+1))
	if err != nil {
		return err
	}
	if !cachecfg.LooksLikeSnapshotManifest(raw) {
		return nil
	}
	if len(raw) > cachecfg.MaxSnapshotManifestBytes {
		return fmt.Errorf("warm cache snapshot manifest %s exceeds max size (%d bytes)", key, cachecfg.MaxSnapshotManifestBytes)
	}
	manifest, err := cachecfg.DecodeSnapshotManifest(raw)
	if err != nil {
		return fmt.Errorf("decode warm cache snapshot manifest %s: %w", key, err)
	}
	for _, entry := range manifest.Entries {
		if entry.Kind == cachecfg.SnapshotEntryFile {
			if entry.ContentHash != "" {
				mark.markContentHash(entry.ContentHash)
			}
			for _, ch := range entry.Chunks {
				if ch.ContentHash != "" {
					mark.markContentHash(ch.ContentHash)
					mark.markChunkHash(ch.ContentHash)
					if blobKey := objectstore.BlobKey(ch.ContentHash); blobKey != "" {
						mark.leafChunkBlobKeys[blobKey] = struct{}{}
					}
				}
			}
		}
	}
	return nil
}
