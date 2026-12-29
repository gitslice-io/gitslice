package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectstore"
)

type objectGCSeed struct {
	commitQueue         []string
	rootTrees           []string
	extraRootsToResolve []string
	prefetchedCommits   map[string]ObjectGCCommitInfo
}

func (s *objectGCSeed) enqueueCommit(mark *objectGCMarkState, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if _, seen := mark.visitedCommits[id]; seen {
		return
	}
	mark.visitedCommits[id] = struct{}{}
	s.commitQueue = append(s.commitQueue, id)
}

func (s *objectGCSeed) addRootTree(mark *objectGCMarkState, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if _, seen := mark.queuedRootTrees[id]; seen {
		return
	}
	mark.queuedRootTrees[id] = struct{}{}
	s.rootTrees = append(s.rootTrees, id)
}

func (r *objectGCRunner) seedRoots(ctx context.Context) (*objectGCSeed, error) {
	roots, err := r.source.CollectGCRoots(ctx, r.objects, r.cutoff)
	if err != nil {
		return nil, fmt.Errorf("collect gc roots: %w", err)
	}

	seed := &objectGCSeed{
		prefetchedCommits: map[string]ObjectGCCommitInfo{},
	}

	for _, commitID := range roots.CommitIDs {
		seed.enqueueCommit(r.mark, commitID)
	}
	for _, treeID := range roots.TreeIDs {
		seed.addRootTree(r.mark, treeID)
	}
	for _, blobID := range roots.BlobIDs {
		r.mark.markBlobID(blobID)
	}
	for _, contentHash := range roots.ContentHashes {
		r.mark.markContentHash(contentHash)
	}
	for _, key := range roots.ObjectKeys {
		r.mark.markObjectKey(key)
	}

	if roots.RootCount > 0 {
		r.stats.RootsScanned = roots.RootCount
	} else {
		r.stats.RootsScanned = int64(len(seed.commitQueue) + len(seed.rootTrees))
	}

	if r.opts.ExtraRoots != nil {
		extra, err := r.opts.ExtraRoots(ctx)
		if err != nil {
			return nil, fmt.Errorf("collect extra gc roots: %w", err)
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
			r.stats.RootsScanned++

			if isDirectObjectKeyPrefix(id) {
				r.mark.markObjectKey(id)
				continue
			}
			if _, alreadyQueued := r.mark.visitedCommits[id]; alreadyQueued {
				continue
			}
			info, err := r.source.GetGCCommit(ctx, id)
			if err == nil {
				seed.prefetchedCommits[id] = info
				seed.enqueueCommit(r.mark, id)
				continue
			}
			if !errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("resolve extra gc root %s: %w", id, err)
			}
			seed.extraRootsToResolve = append(seed.extraRootsToResolve, id)
		}
	}

	return seed, nil
}

// walkCommitAncestry walks all reachable commits (BFS over parent links) to
// collect every live commit's root tree ID. Uses batched commit lookups when
// supported so large histories do not issue one query per commit.
func (r *objectGCRunner) walkCommitAncestry(ctx context.Context, seed *objectGCSeed) error {
	batchCommitSource, hasBatchCommits := r.source.(BatchCommitObjectGCSource)
	for head := 0; head < len(seed.commitQueue); {
		if err := ctx.Err(); err != nil {
			return err
		}
		if hasBatchCommits {
			batchEnd := min(head+objectGCCommitBatchSize, len(seed.commitQueue))
			var missing []string
			for i := head; i < batchEnd; i++ {
				id := seed.commitQueue[i]
				if _, ok := seed.prefetchedCommits[id]; !ok {
					missing = append(missing, id)
				}
			}
			var loaded map[string]ObjectGCCommitInfo
			if len(missing) > 0 {
				var err error
				loaded, err = batchCommitSource.GetGCCommits(ctx, missing)
				if err != nil {
					return fmt.Errorf("load commits batch: %w", err)
				}
			}
			for i := head; i < batchEnd; i++ {
				commitID := seed.commitQueue[i]
				info, ok := seed.prefetchedCommits[commitID]
				if !ok {
					info, ok = loaded[commitID]
					if !ok {
						return fmt.Errorf("load commit %s: %w", commitID, ErrNotFound)
					}
				}
				seed.addRootTree(r.mark, info.RootTreeID)
				for _, parentID := range info.ParentIDs {
					seed.enqueueCommit(r.mark, parentID)
				}
			}
			head = batchEnd
			continue
		}
		commitID := seed.commitQueue[head]
		head++
		info, ok := seed.prefetchedCommits[commitID]
		if !ok {
			var err error
			info, err = r.source.GetGCCommit(ctx, commitID)
			if err != nil {
				return fmt.Errorf("load commit %s: %w", commitID, err)
			}
		}
		seed.addRootTree(r.mark, info.RootTreeID)
		for _, parentID := range info.ParentIDs {
			seed.enqueueCommit(r.mark, parentID)
		}
	}
	return nil
}

// walkRootTrees walks all live Merkle trees with bounded concurrency, memoizing
// visited tree IDs before dispatch so shared subtrees are traversed strictly once.
func (r *objectGCRunner) walkRootTrees(ctx context.Context, rootTrees []string) error {
	if len(rootTrees) == 0 {
		return nil
	}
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
		if _, visited := r.mark.visitedTrees[memoKey]; visited {
			return
		}
		r.mark.visitedTrees[memoKey] = struct{}{}
		queue = append(queue, treeWorkItem{
			rootTreeID: rootTreeID,
			dirPath:    dirPath,
			treeID:     treeID,
		})
	}
	for _, treeID := range rootTrees {
		enqueueTreeLocked(treeID, "/", treeID)
	}
	if len(queue) == 0 {
		return nil
	}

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

				entries, err := r.source.ListGCTreeNode(walkCtx, item.rootTreeID, item.dirPath, item.treeID)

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
				r.stats.TreesVisited++
				if tid := strings.TrimSpace(item.treeID); tid != "" {
					r.mark.markTreeID(tid)
				} else if item.dirPath == "/" {
					r.mark.markTreeID(item.rootTreeID)
				}
				for _, entry := range entries {
					switch entry.Kind {
					case "file":
						r.mark.markBlobID(entry.BlobID)
						r.mark.markContentHash(entry.ContentHash)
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
		return firstErr
	}
	return ctx.Err()
}

func (r *objectGCRunner) walkTree(ctx context.Context, rootTreeID, dirPath, treeID string, allowNotFound bool) error {
	memoKey := strings.TrimSpace(treeID)
	if memoKey == "" {
		memoKey = rootTreeID + ":" + dirPath
	}
	if _, visited := r.mark.visitedTrees[memoKey]; visited {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := r.source.ListGCTreeNode(ctx, rootTreeID, dirPath, treeID)
	if err != nil {
		if allowNotFound && isObjectDeleteNotFound(err) {
			return ErrNotFound
		}
		return fmt.Errorf("walk tree %s path %s: %w", rootTreeID, dirPath, err)
	}
	r.mark.visitedTrees[memoKey] = struct{}{}
	r.stats.TreesVisited++
	if tid := strings.TrimSpace(treeID); tid != "" {
		r.mark.markTreeID(tid)
	} else if dirPath == "/" {
		r.mark.markTreeID(rootTreeID)
	}
	for _, entry := range entries {
		switch entry.Kind {
		case "file":
			r.mark.markBlobID(entry.BlobID)
			r.mark.markContentHash(entry.ContentHash)
		case "directory":
			if err := r.walkTree(ctx, rootTreeID, entry.Path, entry.TreeID, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *objectGCRunner) resolveExtraRoots(ctx context.Context, extraRootsToResolve []string) error {
	for _, id := range extraRootsToResolve {
		err := r.walkTree(ctx, id, "/", id, true)
		if err == nil {
			continue
		}
		if errors.Is(err, ErrNotFound) {
			// Extra root was not a commit or tree; treat as a direct blob ID /
			// content hash / object key, and if it is a warm build-cache
			// SnapshotManifest blob, also mark every file blob it references.
			r.mark.markBlobID(id)
			r.mark.markContentHash(id)
			r.mark.markObjectKey(id)
			if err := markCacheSnapshotManifestBlobs(ctx, r.objects, id, r.mark); err != nil {
				return fmt.Errorf("read warm cache manifest %s: %w", id, err)
			}
			continue
		}
		return err
	}
	return nil
}

// collectBlobCandidates streams candidate blobs from metadata (in bounded
// keyset pages when PagedObjectGCSource is supported), computes transitive live
// closure across BlobID, ContentHash, and StorageLocation, records LiveBlobs,
// and returns unreachable metadata candidates eligible for sweeping.
func (r *objectGCRunner) collectBlobCandidates(ctx context.Context) ([]sweepCandidate, error) {
	liveCandidateBlobIDs := make(map[string]struct{})
	var reclaimable []sweepCandidate

	classifyCandidate := func(c ObjectGCCandidate) {
		r.stats.CandidatesScanned++
		loc := strings.TrimSpace(c.StorageLocation)
		if r.hasLister && loc != "" {
			r.seenLocations[loc] = struct{}{}
		}
		if r.mark.isCandidateLive(c) {
			if id := strings.TrimSpace(c.BlobID); id != "" {
				liveCandidateBlobIDs[id] = struct{}{}
			}
			if loc != "" {
				r.mark.recordLiveBlobDBSize(loc, c.Size)
			}
			if h := strings.TrimSpace(c.ContentHash); h != "" {
				if key := objectstore.BlobKey(h); key != "" {
					r.mark.recordLiveBlobDBSize(key, c.Size)
				}
			}
			return
		}
		if c.CreatedAt.IsZero() || !c.CreatedAt.Before(r.cutoff) {
			r.stats.SkippedGraceWindow++
			return
		}
		reclaimable = append(reclaimable, sweepCandidate{
			blobID:          strings.TrimSpace(c.BlobID),
			storageLocation: loc,
			size:            c.Size,
			createdAt:       c.CreatedAt.UTC(),
		})
	}

	if pagedSource, ok := r.source.(PagedObjectGCSource); ok {
		for {
			changed := false
			if err := streamGCCandidatePages(ctx, pagedSource, DefaultObjectGCCandidatePageSize, func(page []ObjectGCCandidate) error {
				if r.mark.closeOverCandidatesPass(page) {
					changed = true
				}
				return nil
			}); err != nil {
				return nil, fmt.Errorf("list gc blob candidates: %w", err)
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
			return nil, fmt.Errorf("list gc blob candidates: %w", err)
		}
	} else {
		candidates, err := r.source.ListGCBlobCandidates(ctx)
		if err != nil {
			return nil, fmt.Errorf("list gc blob candidates: %w", err)
		}
		r.mark.closeOverCandidates(candidates)
		for _, c := range candidates {
			classifyCandidate(c)
		}
	}

	// Count live blobs accurately: all live candidates plus any directly marked
	// blob IDs that were not present in the candidates slice.
	liveBlobCount := int64(len(liveCandidateBlobIDs))
	for id := range r.mark.liveBlobIDs {
		if _, inCandidates := liveCandidateBlobIDs[id]; !inCandidates {
			liveBlobCount++
		}
	}
	r.stats.LiveBlobs = liveBlobCount
	return reclaimable, nil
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
