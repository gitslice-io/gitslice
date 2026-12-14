package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/cdc"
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

	// ObjectGCLeaseName is the distributed worker lease name coordinating
	// periodic online object-store garbage collection across server replicas.
	ObjectGCLeaseName = "run_object_gc"

	cdcManifestProbeBytes = 64
	maxCDCManifestBytes   = 64 << 20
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
	// commit's root tree ID.
	for head := 0; head < len(commitQueue); head++ {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		commitID := commitQueue[head]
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

	// Walk all live Merkle trees, memoizing visited tree IDs so shared subtrees
	// are traversed strictly once.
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

	for _, treeID := range rootTrees {
		if err := walkTree(treeID, "/", treeID, false); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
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

	// Optional loose-object and FastCDC chunk enumeration when the object store
	// implements ObjectLister. Scoped strictly to canonical loose whole-blob
	// keys under "blobs/" and FastCDC chunk keys under "blobs/chunks/"
	// (rejecting any unsafe/traversal keys) so non-blob prefixes (trees, packs,
	// archived logs, release assets, avatars, conversations) are never touched.
	//
	// Before sweeping any FastCDC chunk under "blobs/chunks/", every live blob
	// key (including live warm build-cache snapshots from ExtraRoots) is probed
	// for FastCDC manifests so no chunk referenced by any live file or warm
	// cache is ever deleted. If any live manifest cannot be read or decoded,
	// sweeping "blobs/chunks/" is aborted safely for this pass.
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

	// Batched deletion: remove objects from object storage first (using
	// ObjectBatchDeleter chunked up to DefaultObjectGCBatchDeleteLimit keys per
	// call when supported, otherwise single Delete), then delete corresponding
	// metadata rows in batches of BatchSize.
	batchDeleter, hasBatchDeleter := objects.(ObjectBatchDeleter)
	deletedLocations := make(map[string]struct{}, len(reclaimable))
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
		deletedBlobIDs := make([]string, 0, len(batch))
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

			if deleteErr == nil {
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
				if item.blobID != "" {
					deletedBlobIDs = append(deletedBlobIDs, item.blobID)
				}
				stats.ReclaimedObjects++
				if item.size > 0 {
					stats.ReclaimedBytes += item.size
				}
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
				if item.blobID != "" {
					deletedBlobIDs = append(deletedBlobIDs, item.blobID)
				}
				stats.ReclaimedObjects++
				if item.size > 0 {
					stats.ReclaimedBytes += item.size
				}
			}
		}

		if len(deletedBlobIDs) > 0 {
			if err := source.DeleteGCBlobs(ctx, deletedBlobIDs); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("delete blob metadata batch: %w", err)
			}
		}
		if deleteErr != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, deleteErr
		}
	}

	stats.DurationMs = time.Since(startedAt).Milliseconds()
	return stats, nil
}

type sweepCandidate struct {
	blobID          string
	storageLocation string
	size            int64
	createdAt       time.Time
}

type objectGCMarkState struct {
	visitedCommits    map[string]struct{}
	queuedRootTrees   map[string]struct{}
	visitedTrees      map[string]struct{}
	liveBlobIDs       map[string]struct{}
	liveContentHashes map[string]struct{}
	liveObjectKeys    map[string]struct{}
	liveChunkKeys     map[string]struct{}
	leafChunkBlobKeys map[string]struct{}
}

func newObjectGCMarkState() *objectGCMarkState {
	return &objectGCMarkState{
		visitedCommits:    map[string]struct{}{},
		queuedRootTrees:   map[string]struct{}{},
		visitedTrees:      map[string]struct{}{},
		liveBlobIDs:       map[string]struct{}{},
		liveContentHashes: map[string]struct{}{},
		liveObjectKeys:    map[string]struct{}{},
		liveChunkKeys:     map[string]struct{}{},
		leafChunkBlobKeys: map[string]struct{}{},
	}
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
