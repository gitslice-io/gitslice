package storage

import (
	"context"
	"fmt"
	"time"

	"gitslice.io/gitslice/core/objectstore"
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

type objectGCRunner struct {
	source              ObjectGCSource
	objects             objectstore.Store
	opts                ObjectGCOptions
	batchSize           int
	cutoff              time.Time
	mark                *objectGCMarkState
	stats               ObjectGCStats
	hasLister           bool
	seenLocations       map[string]struct{}
	packedTreeSource    PagedPackedTreeGCSource
	hasPackedTreeSource bool
	packedPackSource    PackedPackGCSource
	hasPackedPackSource bool
	treeFallbackReader  ObjectReader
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

	_, hasLister := objects.(ObjectLister)
	var seenLocations map[string]struct{}
	if hasLister {
		seenLocations = make(map[string]struct{})
	}
	packedTreeSource, hasPackedTreeSource := source.(PagedPackedTreeGCSource)
	packedPackSource, hasPackedPackSource := source.(PackedPackGCSource)
	var treeFallbackReader ObjectReader
	if trs, ok := source.(TreeObjectReaderSource); ok {
		treeFallbackReader = trs.GCTreeObjectReader()
	}

	r := &objectGCRunner{
		source:              source,
		objects:             objects,
		opts:                opts,
		batchSize:           batchSize,
		cutoff:              nowFn().UTC().Add(-gracePeriod),
		mark:                newObjectGCMarkState(),
		stats:               stats,
		hasLister:           hasLister,
		seenLocations:       seenLocations,
		packedTreeSource:    packedTreeSource,
		hasPackedTreeSource: hasPackedTreeSource,
		packedPackSource:    packedPackSource,
		hasPackedPackSource: hasPackedPackSource,
		treeFallbackReader:  treeFallbackReader,
	}

	finish := func(err error) (ObjectGCStats, error) {
		r.stats.DurationMs = time.Since(startedAt).Milliseconds()
		return r.stats, err
	}

	seed, err := r.seedRoots(ctx)
	if err != nil {
		return finish(err)
	}
	if err := r.walkCommitAncestry(ctx, seed); err != nil {
		return finish(err)
	}
	if err := r.walkRootTrees(ctx, seed.rootTrees); err != nil {
		return finish(err)
	}
	if err := r.resolveExtraRoots(ctx, seed.extraRootsToResolve); err != nil {
		return finish(err)
	}

	reclaimable, err := r.collectBlobCandidates(ctx)
	if err != nil {
		return finish(err)
	}

	listed, looseReclaimable, err := r.collectListedObjects(ctx)
	if err != nil {
		return finish(err)
	}
	reclaimable = append(reclaimable, looseReclaimable...)

	treeReclaimable, err := r.collectTreeAndPackCandidates(ctx, listed)
	if err != nil {
		return finish(err)
	}
	reclaimable = append(reclaimable, treeReclaimable...)

	reclaimable = sortAndCapSweepCandidates(reclaimable, opts.MaxObjects)
	if opts.DryRun {
		for _, item := range reclaimable {
			r.stats.ReclaimedObjects++
			if item.size > 0 {
				r.stats.ReclaimedBytes += item.size
			}
		}
		return finish(nil)
	}

	batchDeleter, hasBatchDeleter := objects.(ObjectBatchDeleter)
	touchedPackKeys, err := r.sweepReclaimableBatches(ctx, reclaimable, batchDeleter, hasBatchDeleter)
	if err != nil {
		return finish(err)
	}
	if err := r.reclaimEmptiedTreePacks(ctx, touchedPackKeys, listed.treePacksByKey, batchDeleter, hasBatchDeleter); err != nil {
		return finish(err)
	}
	return finish(nil)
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
