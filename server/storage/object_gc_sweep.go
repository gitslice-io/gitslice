package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

type sweepCandidate struct {
	blobID          string
	storageLocation string
	packedTreeKey   string
	packedPackKey   string
	size            int64
	createdAt       time.Time
}

type listedObjectSweepState struct {
	looseTreeByKey          map[string]ObjectInfo
	treePacksByKey          map[string]ObjectInfo
	alreadyOrphanedPackKeys []string
}

// collectListedObjects enumerates loose blobs, FastCDC chunks, loose trees, and
// tree pack files when the object store implements ObjectLister.
//
// Loose blob/chunk sweeping is scoped strictly to "blobs/" and "blobs/chunks/".
// Before sweeping any FastCDC chunk, every live blob key is probed for FastCDC
// manifests; any unreadable or corrupt manifest aborts sweeping "blobs/chunks/"
// safely for this pass.
func (r *objectGCRunner) collectListedObjects(ctx context.Context) (listedObjectSweepState, []sweepCandidate, error) {
	var state listedObjectSweepState
	if r.objects == nil {
		return state, nil, nil
	}
	lister, ok := r.objects.(ObjectLister)
	if !ok {
		return state, nil, nil
	}

	var reclaimable []sweepCandidate
	listed, err := lister.ListObjects(ctx, "blobs/")
	if err != nil {
		return state, nil, fmt.Errorf("list blob objects: %w", err)
	}
	var chunkObjects []ObjectInfo
	listedBlobSizes := make(map[string]int64, len(listed))
	hasEligibleChunkCandidate := false
	for _, obj := range listed {
		key := strings.TrimSpace(obj.Key)
		if isSafeSweepableChunkKey(key) {
			if _, alreadySeen := r.seenLocations[key]; alreadySeen {
				continue
			}
			r.seenLocations[key] = struct{}{}
			chunkObjects = append(chunkObjects, obj)
			if !r.mark.isChunkKeyLive(key) && !obj.LastModified.IsZero() && obj.LastModified.Before(r.cutoff) {
				hasEligibleChunkCandidate = true
			}
			continue
		}
		if !isSafeSweepableLooseBlobKey(key) {
			continue
		}
		if prev, exists := listedBlobSizes[key]; !exists || obj.Size > prev {
			listedBlobSizes[key] = obj.Size
		}
		if _, alreadySeen := r.seenLocations[key]; alreadySeen {
			continue
		}
		r.seenLocations[key] = struct{}{}
		r.stats.CandidatesScanned++
		if r.mark.isObjectKeyLive(key) {
			continue
		}
		if obj.LastModified.IsZero() || !obj.LastModified.Before(r.cutoff) {
			r.stats.SkippedGraceWindow++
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
			ok, err := collectLiveCDCChunkKeys(ctx, r.objects, r.mark, listedBlobSizes)
			if err != nil {
				return state, nil, err
			}
			chunkSweepSafe = ok
		}
		if chunkSweepSafe {
			for _, obj := range chunkObjects {
				key := strings.TrimSpace(obj.Key)
				r.stats.CandidatesScanned++
				if r.mark.isChunkKeyLive(key) {
					continue
				}
				if obj.LastModified.IsZero() || !obj.LastModified.Before(r.cutoff) {
					r.stats.SkippedGraceWindow++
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
		return state, nil, fmt.Errorf("list tree objects: %w", err)
	}
	for _, obj := range listedTrees {
		key := strings.TrimSpace(obj.Key)
		if !isSafeSweepableTreeKey(key) {
			continue
		}
		if _, alreadySeen := r.seenLocations[key]; alreadySeen {
			continue
		}
		r.seenLocations[key] = struct{}{}
		if state.looseTreeByKey == nil {
			state.looseTreeByKey = make(map[string]ObjectInfo, len(listedTrees))
		}
		obj.Key = key
		state.looseTreeByKey[key] = obj
	}

	if r.hasPackedPackSource {
		listedPacks, err := lister.ListObjects(ctx, "packs/trees/")
		if err != nil {
			return state, nil, fmt.Errorf("list tree pack objects: %w", err)
		}
		if len(listedPacks) > 0 {
			state.treePacksByKey = make(map[string]ObjectInfo, len(listedPacks))
			packKeys := make([]string, 0, len(listedPacks))
			for _, obj := range listedPacks {
				key := strings.TrimSpace(obj.Key)
				if !isSafeSweepableTreePackKey(key) {
					continue
				}
				if _, dup := state.treePacksByKey[key]; dup {
					continue
				}
				obj.Key = key
				state.treePacksByKey[key] = obj
				packKeys = append(packKeys, key)
			}
			if len(packKeys) > 0 {
				state.alreadyOrphanedPackKeys, err = r.packedPackSource.FilterUnreferencedPackKeys(ctx, packKeys)
				if err != nil {
					return state, nil, fmt.Errorf("check unreferenced tree packs: %w", err)
				}
				sort.Strings(state.alreadyOrphanedPackKeys)
			}
		}
	}

	return state, reclaimable, nil
}

// collectTreeAndPackCandidates inspects loose "trees/" objects, packed "trees/"
// index rows (deleting only packed_objects rows without issuing wasteful
// per-key object-store Delete calls), and already-orphaned "packs/trees/*.pack"
// files. Before sweeping any tree object or pack, every live tree node
// (including multi-level v2 binary Prolly-tree internal and leaf chunks) is
// read and decoded; any unreadable or corrupt live tree node aborts all tree
// sweeping safely for this pass (fail closed).
func (r *objectGCRunner) collectTreeAndPackCandidates(ctx context.Context, listed listedObjectSweepState) ([]sweepCandidate, error) {
	var packedTreeByKey map[string]PackedTreeGCCandidate
	if r.hasPackedTreeSource {
		if err := streamGCPackedTreeCandidatePages(ctx, r.packedTreeSource, DefaultObjectGCCandidatePageSize, func(page []PackedTreeGCCandidate) error {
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
			return nil, fmt.Errorf("list gc packed tree candidates: %w", err)
		}
	}

	if len(listed.looseTreeByKey) == 0 && len(packedTreeByKey) == 0 && len(listed.alreadyOrphanedPackKeys) == 0 {
		return nil, nil
	}

	hasEligibleTreeCandidate := false
	for key, obj := range listed.looseTreeByKey {
		if !r.mark.isTreeKeyLive(key) && !obj.LastModified.IsZero() && obj.LastModified.Before(r.cutoff) {
			hasEligibleTreeCandidate = true
			break
		}
	}
	if !hasEligibleTreeCandidate {
		for key, c := range packedTreeByKey {
			if !r.mark.isTreeKeyLive(key) && !c.CreatedAt.IsZero() && c.CreatedAt.Before(r.cutoff) {
				hasEligibleTreeCandidate = true
				break
			}
		}
	}
	if !hasEligibleTreeCandidate {
		for _, pk := range listed.alreadyOrphanedPackKeys {
			obj := listed.treePacksByKey[pk]
			if !obj.LastModified.IsZero() && obj.LastModified.Before(r.cutoff) {
				hasEligibleTreeCandidate = true
				break
			}
		}
	}

	treeSweepSafe := true
	if hasEligibleTreeCandidate {
		ok, err := collectLiveTreeNodeKeys(ctx, r.objects, r.treeFallbackReader, r.mark)
		if err != nil {
			return nil, err
		}
		treeSweepSafe = ok
	}
	if !treeSweepSafe {
		return nil, nil
	}

	treeKeySet := make(map[string]struct{}, len(listed.looseTreeByKey)+len(packedTreeByKey))
	for key := range listed.looseTreeByKey {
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

	var reclaimable []sweepCandidate
	for _, key := range allTreeKeys {
		r.stats.CandidatesScanned++
		if r.mark.isTreeKeyLive(key) {
			continue
		}
		looseObj, isLoose := listed.looseTreeByKey[key]
		packedCand, isPacked := packedTreeByKey[key]
		switch {
		case isLoose && !isPacked:
			if looseObj.LastModified.IsZero() || !looseObj.LastModified.Before(r.cutoff) {
				r.stats.SkippedGraceWindow++
				continue
			}
			reclaimable = append(reclaimable, sweepCandidate{
				storageLocation: key,
				size:            looseObj.Size,
				createdAt:       looseObj.LastModified.UTC(),
			})
		case !isLoose && isPacked:
			if packedCand.CreatedAt.IsZero() || !packedCand.CreatedAt.Before(r.cutoff) {
				r.stats.SkippedGraceWindow++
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
			if looseObj.LastModified.IsZero() || !looseObj.LastModified.Before(r.cutoff) ||
				packedCand.CreatedAt.IsZero() || !packedCand.CreatedAt.Before(r.cutoff) {
				r.stats.SkippedGraceWindow++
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

	for _, packKey := range listed.alreadyOrphanedPackKeys {
		obj := listed.treePacksByKey[packKey]
		r.stats.CandidatesScanned++
		if obj.LastModified.IsZero() || !obj.LastModified.Before(r.cutoff) {
			r.stats.SkippedGraceWindow++
			continue
		}
		reclaimable = append(reclaimable, sweepCandidate{
			storageLocation: packKey,
			size:            obj.Size,
			createdAt:       obj.LastModified.UTC(),
		})
	}

	return reclaimable, nil
}

// sortAndCapSweepCandidates orders oldest unreachable objects first for
// deterministic behavior under MaxObjects bounds.
func sortAndCapSweepCandidates(reclaimable []sweepCandidate, maxObjects int) []sweepCandidate {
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
	if maxObjects > 0 && len(reclaimable) > maxObjects {
		reclaimable = reclaimable[:maxObjects]
	}
	return reclaimable
}

// sweepReclaimableBatches removes loose objects from object storage first
// (using ObjectBatchDeleter chunked up to DefaultObjectGCBatchDeleteLimit keys
// per call when supported, otherwise single Delete), then deletes corresponding
// blob metadata rows and packed_objects tree index rows in batches of
// BatchSize. Packed-only trees have storageLocation == "" so no wasteful
// per-key object-store Delete calls are issued for them.
func (r *objectGCRunner) sweepReclaimableBatches(ctx context.Context, reclaimable []sweepCandidate, batchDeleter ObjectBatchDeleter, hasBatchDeleter bool) (map[string]struct{}, error) {
	deletedLocations := make(map[string]struct{}, len(reclaimable))
	touchedPackKeys := make(map[string]struct{})

	for start := 0; start < len(reclaimable); start += r.batchSize {
		if err := ctx.Err(); err != nil {
			return touchedPackKeys, err
		}
		end := start + r.batchSize
		if end > len(reclaimable) {
			end = len(reclaimable)
		}
		batch := reclaimable[start:end]
		succeededItems := make([]sweepCandidate, 0, len(batch))
		var deleteErr error

		if r.objects != nil && hasBatchDeleter {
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
				if r.objects != nil && item.storageLocation != "" {
					if !isSafeObjectKey(item.storageLocation) {
						deleteErr = fmt.Errorf("refusing to delete unsafe object key %q: %w", item.storageLocation, ErrInvalid)
						break
					}
					if _, alreadyDeleted := deletedLocations[item.storageLocation]; !alreadyDeleted {
						if err := r.objects.Delete(ctx, item.storageLocation); err != nil && !isObjectDeleteNotFound(err) {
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
			if err := r.source.DeleteGCBlobs(ctx, deletedBlobIDs); err != nil {
				return touchedPackKeys, fmt.Errorf("delete blob metadata batch: %w", err)
			}
		}
		if len(deletedPackedTreeKeys) > 0 && r.hasPackedTreeSource {
			if err := r.packedTreeSource.DeleteGCPackedTreeKeys(ctx, deletedPackedTreeKeys); err != nil {
				return touchedPackKeys, fmt.Errorf("delete packed tree index batch: %w", err)
			}
		}
		for _, item := range succeededItems {
			r.stats.ReclaimedObjects++
			if item.size > 0 {
				r.stats.ReclaimedBytes += item.size
			}
			if item.packedPackKey != "" {
				touchedPackKeys[item.packedPackKey] = struct{}{}
			}
		}
		if deleteErr != nil {
			return touchedPackKeys, deleteErr
		}
	}

	return touchedPackKeys, nil
}

// reclaimEmptiedTreePacks deletes any "packs/trees/*.pack" files that became
// 100% empty after this pass removed their last packed_objects rows.
// Partially-live packs still have rows in packed_objects and are compacted by
// runPackCompaction.
func (r *objectGCRunner) reclaimEmptiedTreePacks(
	ctx context.Context,
	touchedPackKeys map[string]struct{},
	listedTreePacksByKey map[string]ObjectInfo,
	batchDeleter ObjectBatchDeleter,
	hasBatchDeleter bool,
) error {
	if r.objects == nil || !r.hasPackedPackSource || len(touchedPackKeys) == 0 {
		return nil
	}
	safeTouched := make([]string, 0, len(touchedPackKeys))
	for pk := range touchedPackKeys {
		if isSafeSweepableTreePackKey(pk) {
			safeTouched = append(safeTouched, pk)
		}
	}
	sort.Strings(safeTouched)
	if len(safeTouched) == 0 {
		return nil
	}
	emptiedPacks, err := r.packedPackSource.FilterUnreferencedPackKeys(ctx, safeTouched)
	if err != nil {
		return fmt.Errorf("check emptied tree packs: %w", err)
	}
	packsToDelete := make([]string, 0, len(emptiedPacks))
	for _, pk := range emptiedPacks {
		if !isSafeSweepableTreePackKey(pk) {
			continue
		}
		if r.hasLister {
			info, exists := listedTreePacksByKey[pk]
			if !exists || info.LastModified.IsZero() || !info.LastModified.Before(r.cutoff) {
				continue
			}
		}
		packsToDelete = append(packsToDelete, pk)
	}
	sort.Strings(packsToDelete)
	if len(packsToDelete) == 0 {
		return nil
	}
	if err := deleteObjectKeys(ctx, r.objects, batchDeleter, hasBatchDeleter, packsToDelete); err != nil {
		return fmt.Errorf("delete emptied tree packs: %w", err)
	}
	return nil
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
