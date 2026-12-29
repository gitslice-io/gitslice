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
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

// IndexOptions configures a single IndexScopeCommitWithOptions invocation.
type IndexOptions struct {
	// Force bypasses per-scope compaction debouncing so the target commit is
	// compacted immediately.
	Force bool
}

// IndexCommit ensures a global (unscoped) sharded index manifest exists for commitID.
func (s *Service) IndexCommit(ctx context.Context, commitID string) (*CommitManifestPointer, error) {
	return s.IndexScopeCommitWithOptions(ctx, "", commitID, IndexOptions{})
}

// ForceIndexCommit forces immediate compaction for the global scope, bypassing
// per-scope compaction debouncing.
func (s *Service) ForceIndexCommit(ctx context.Context, commitID string) (*CommitManifestPointer, error) {
	return s.IndexScopeCommitWithOptions(ctx, "", commitID, IndexOptions{Force: true})
}

// IndexChangedScopes inspects the top-level account directories that changed
// between commitID and its first parent (2 tree reads) and incrementally
// indexes only those changed account scopes, keeping multi-tenant accounts
// isolated and unaffected by other tenants' tree sizes.
func (s *Service) IndexChangedScopes(ctx context.Context, commitID string) error {
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return errors.New("searchshard: empty commit id")
	}
	commit, err := s.commits.GetCommit(ctx, commitID)
	if err != nil {
		return fmt.Errorf("searchshard: get commit %s: %w", commitID, err)
	}
	newEntries, err := s.trees.ListDirectory(ctx, commit.GetRootTreeId(), "/")
	if err != nil {
		return fmt.Errorf("searchshard: list root directory: %w", err)
	}
	oldByName := make(map[string]string)
	if len(commit.GetParentIds()) > 0 && commit.GetParentIds()[0] != "" {
		if parent, err := s.commits.GetCommit(ctx, commit.GetParentIds()[0]); err == nil && parent.GetRootTreeId() != "" {
			if oldEntries, err := s.trees.ListDirectory(ctx, parent.GetRootTreeId(), "/"); err == nil {
				for _, e := range oldEntries {
					if e.Kind == "directory" {
						oldByName[e.Name] = e.TreeID
					}
				}
			}
		}
	}

	var changedScopes []string
	for _, e := range newEntries {
		if e.Kind != "directory" {
			continue
		}
		scope := cleanScope(e.Name)
		if scope == "" {
			continue
		}
		if prevTreeID, had := oldByName[e.Name]; !had || prevTreeID != e.TreeID {
			changedScopes = append(changedScopes, scope)
		}
	}

	var firstErr error
	for _, scope := range changedScopes {
		if _, err := s.IndexScopeCommit(ctx, scope, commitID); err != nil {
			if errors.Is(err, ErrAutoIndexLimitExceeded) {
				slog.Info("searchshard auto-index skipped oversized account scope", "scope", scope, "commit_id", commitID, "error", err)
				continue
			}
			if errors.Is(err, ErrIndexLeaseHeld) {
				slog.Debug("searchshard indexing skipped; scope lease held by another replica", "scope", scope, "commit_id", commitID)
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// IndexScopeCommit ensures a sharded index manifest exists for (scope, commitID).
// When an earlier base manifest for scope is available, it performs incremental
// shard compaction (subject to per-scope compaction debouncing when configured):
// unchanged shards are reused verbatim by ShardID and only shards touched by
// treestore.DiffTree under /<scope> are rebuilt. Cold full builds stream one
// shard at a time so peak memory stays O(TargetShardBytes).
func (s *Service) IndexScopeCommit(ctx context.Context, scope, commitID string) (*CommitManifestPointer, error) {
	return s.IndexScopeCommitWithOptions(ctx, scope, commitID, IndexOptions{})
}

// ForceIndexScopeCommit forces immediate shard compaction for (scope, commitID),
// bypassing per-scope compaction debouncing.
func (s *Service) ForceIndexScopeCommit(ctx context.Context, scope, commitID string) (*CommitManifestPointer, error) {
	return s.IndexScopeCommitWithOptions(ctx, scope, commitID, IndexOptions{Force: true})
}

// IndexScopeCommitWithOptions indexes (scope, commitID) with explicit options.
func (s *Service) IndexScopeCommitWithOptions(ctx context.Context, scope, commitID string, opts IndexOptions) (*CommitManifestPointer, error) {
	scope = cleanScope(scope)
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, errors.New("searchshard: empty commit id")
	}

	// Fast path: already cached in memory (0 ObjectStore ops).
	if existing, ok := s.getCachedCommitPointer(scope, commitID); ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	// Re-check in-memory cache under local lock (0 ObjectStore ops).
	if existing, ok := s.getCachedCommitPointer(scope, commitID); ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	// Coordinate compaction and mutable latest.json publication across replicas.
	waitedForLease := false
	if s.leases != nil {
		leaseName := storage.SearchShardLeaseName(scope)
		token, randErr := objectid.RandomID("shd")
		if randErr != nil || token == "" {
			token = "search"
		}
		owner := storage.FormatLeaseOwner(s.nodeID, token)
		releaseLease, acquired, leaseErr := storage.AcquireLeaseWithRetry(
			ctx,
			s.leases,
			leaseName,
			owner,
			searchShardLeaseTTL,
			0,
		)
		if leaseErr == nil && !acquired {
			waitedForLease = true
			releaseLease, acquired, leaseErr = storage.AcquireLeaseWithRetry(
				ctx,
				s.leases,
				leaseName,
				owner,
				searchShardLeaseTTL,
				searchShardLeaseWait,
			)
		}
		if leaseErr != nil {
			return nil, fmt.Errorf("searchshard: acquire scope lease %s: %w", leaseName, leaseErr)
		}
		if !acquired {
			if existing, ok, err := s.getCommitPointer(ctx, scope, commitID); err == nil && ok {
				recordIndexMetrics("reused", 0, 0)
				return existing, nil
			}
			return nil, ErrIndexLeaseHeld
		}
		stopRenew := storage.KeepLeaseAlive(ctx, s.leases, leaseName, owner, searchShardLeaseTTL)
		defer func() {
			stopRenew()
			releaseLease()
		}()

		// Only evict the local latest.json cache when we actually waited on
		// another replica's lease (so uncontended single-VM commits avoid
		// redundant latest.json reads within the 5s TTL).
		if waitedForLease {
			s.latestMu.Lock()
			delete(s.latestByScope, scope)
			s.latestMu.Unlock()
		}
	}

	commit, err := s.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, fmt.Errorf("searchshard: get commit %s: %w", commitID, err)
	}
	rootTreeID := commit.GetRootTreeId()
	if rootTreeID == "" {
		return nil, fmt.Errorf("searchshard: commit %s has empty root_tree_id", commitID)
	}
	scopeTreeID, exists, err := s.resolveScopeTreeID(ctx, rootTreeID, scope)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("searchshard: scope %q not found in commit %s", scope, commitID)
	}

	// Check latest.json before probing a per-commit pointer: if latest.json
	// already points at commitID we're done; if commitID is a direct child of
	// latest.json we skip the guaranteed-404 getCommitPointer probe entirely.
	latestPtr, hasLatest, _ := s.getLatestPointer(ctx, scope)
	if hasLatest && latestPtr != nil && latestPtr.CommitID == commitID {
		s.commitCache.Put(scopedCommitKey{scope: scope, commitID: commitID}, latestPtr, time.Time{})
		recordIndexMetrics("reused", 0, 0)
		return latestPtr, nil
	}
	isDirectChildOfLatest := hasLatest && latestPtr != nil && len(commit.GetParentIds()) > 0 && commit.GetParentIds()[0] == latestPtr.CommitID
	if !isDirectChildOfLatest && (hasLatest || waitedForLease) {
		if existing, ok, err := s.getCommitPointer(ctx, scope, commitID); err == nil && ok {
			recordIndexMetrics("reused", 0, 0)
			return existing, nil
		}
	}

	// Look for a nearby base manifest for this scope without re-probing commitID.
	basePtr, baseManifest, err := s.findBaseManifestWithOpts(ctx, scope, commit, true)
	if err != nil {
		return nil, err
	}

	started := time.Now()
	if basePtr != nil && baseManifest != nil {
		baseScopeTree := basePtr.ScopeTreeID
		if baseScopeTree == "" {
			baseScopeTree = basePtr.RootTreeID
		}
		if baseScopeTree == scopeTreeID {
			ptr := &CommitManifestPointer{
				FormatVersion: FormatVersion,
				Scope:         scope,
				CommitID:      commitID,
				RootTreeID:    rootTreeID,
				ScopeTreeID:   scopeTreeID,
				ManifestID:    basePtr.ManifestID,
				UpdatedAt:     s.now().UTC(),
			}
			if err := s.publishPointer(ctx, ptr, baseManifest); err != nil {
				return nil, err
			}
			recordIndexMetrics("reused", 0, len(baseManifest.Shards))
			return ptr, nil
		}

		if len(baseManifest.Shards) > 0 {
			changed, removed, diffOK, diffErr := s.trees.DiffTree(ctx, basePtr.RootTreeID, rootTreeID, scopeTreePrefix(scope))
			if diffErr == nil && diffOK && !opts.Force && s.compactMinInterval > 0 {
				freshAt := basePtr.UpdatedAt
				if freshAt.IsZero() {
					freshAt = baseManifest.CreatedAt
				}
				deltaFiles := countDeltaFiles(changed, removed)
				if !freshAt.IsZero() && s.now().Sub(freshAt) < s.compactMinInterval && deltaFiles <= s.compactMaxDeltaFiles {
					recordIndexMetrics("debounced", 0, len(baseManifest.Shards))
					slog.Debug("searchshard incremental compaction debounced; live queries will use delta overlay",
						"scope", scope,
						"commit_id", commitID,
						"base_commit_id", basePtr.CommitID,
						"delta_files", deltaFiles,
						"max_delta_files", s.compactMaxDeltaFiles,
					)
					return basePtr, nil
				}
			}

			newManifest, manifestID, rebuilt, reused, ok, err := s.compactIncrementalWithDiff(ctx, commitID, baseManifest, changed, removed, diffOK, diffErr)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				slog.Warn("searchshard incremental compaction failed, falling back to full build",
					"scope", scope,
					"commit_id", commitID,
					"error", err,
				)
				ok = false
			}
			if ok {
				ptr := &CommitManifestPointer{
					FormatVersion: FormatVersion,
					Scope:         scope,
					CommitID:      commitID,
					RootTreeID:    rootTreeID,
					ScopeTreeID:   scopeTreeID,
					ManifestID:    manifestID,
					UpdatedAt:     s.now().UTC(),
				}
				if err := s.publishPointer(ctx, ptr, newManifest); err != nil {
					return nil, err
				}
				recordIndexMetrics("incremental", rebuilt, reused)
				slog.Info("searchshard indexed commit",
					"mode", "incremental",
					"scope", scope,
					"commit_id", commitID,
					"files", newManifest.TotalFiles,
					"rebuilt_shards", rebuilt,
					"reused_shards", reused,
					"duration_ms", time.Since(started).Milliseconds(),
				)
				return ptr, nil
			}
		}
	}

	// Cold full build: stream one shard at a time from treestore under /<scope>.
	manifest, manifestID, err := s.buildFullStreaming(ctx, scope, commitID, rootTreeID)
	if err != nil {
		return nil, err
	}
	ptr := &CommitManifestPointer{
		FormatVersion: FormatVersion,
		Scope:         scope,
		CommitID:      commitID,
		RootTreeID:    rootTreeID,
		ScopeTreeID:   scopeTreeID,
		ManifestID:    manifestID,
		UpdatedAt:     s.now().UTC(),
	}
	if err := s.publishPointer(ctx, ptr, manifest); err != nil {
		return nil, err
	}
	recordIndexMetrics("full", len(manifest.Shards), 0)
	slog.Info("searchshard indexed commit",
		"mode", "full",
		"scope", scope,
		"commit_id", commitID,
		"files", manifest.TotalFiles,
		"rebuilt_shards", len(manifest.Shards),
		"reused_shards", 0,
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return ptr, nil
}

func countDeltaFiles(changed []treestore.TreeEntry, removed []string) int {
	n := 0
	for _, r := range removed {
		if NormalizePath(r) != "" {
			n++
		}
	}
	for _, ch := range changed {
		if ch.Kind == "file" && NormalizePath(ch.Path) != "" {
			n++
		}
	}
	return n
}

// compactIncremental rebuilds only the shards whose path interval overlaps the
// treestore diff under /<scope>, reusing every untouched shard verbatim.
func (s *Service) compactIncremental(
	ctx context.Context,
	scope, commitID, baseRootTreeID, targetRootTreeID string,
	baseManifest *Manifest,
) (*Manifest, string, int, int, bool, error) {
	changed, removed, ok, err := s.trees.DiffTree(ctx, baseRootTreeID, targetRootTreeID, scopeTreePrefix(scope))
	return s.compactIncrementalWithDiff(ctx, commitID, baseManifest, changed, removed, ok, err)
}

func (s *Service) compactIncrementalWithDiff(
	ctx context.Context,
	commitID string,
	baseManifest *Manifest,
	changed []treestore.TreeEntry,
	removed []string,
	diffOK bool,
	diffErr error,
) (*Manifest, string, int, int, bool, error) {
	if diffErr != nil || !diffOK {
		return nil, "", 0, 0, false, diffErr
	}

	shards := baseManifest.Shards
	if len(shards) == 0 {
		return nil, "", 0, 0, false, nil
	}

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
			continue
		}

		metas := make([]FileMeta, 0, len(byPath))
		for _, fm := range byPath {
			metas = append(metas, fm)
		}
		sort.Slice(metas, func(a, b int) bool { return metas[a].Path < metas[b].Path })

		// Partition metadata FIRST so we only hold one shard's blob contents in RAM at a time.
		parts := partitionFileMetas(metas, s.buildOpts)
		bulkStore := s.bulkObjects()
		for _, partMetas := range parts {
			inputFiles, err := s.fetchFileMetasFrom(ctx, bulkStore, partMetas)
			if err != nil {
				return nil, "", 0, 0, false, err
			}
			meta, err := buildShard(ctx, bulkStore, inputFiles, s.buildOpts, true)
			inputFiles = nil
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
		CreatedAt:     s.now().UTC(),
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

// listFilesBounded walks directories under /<scope> via an uncached treestore
// using a bounded-concurrency LIFO depth-first stack, aborting immediately with
// ErrAutoIndexLimitExceeded as soon as more than limit files are discovered.
// Depth-first traversal dives straight into leaf directories so wide multi-tenant
// roots (e.g. 100K+ top-level folders) abort early without reading every
// top-level directory first.
func (s *Service) listFilesBounded(ctx context.Context, rootTreeID, scope string, limit int) ([]FileMeta, error) {
	scopeTreeID, exists, err := s.resolveScopeTreeID(ctx, rootTreeID, scope)
	if err != nil {
		return nil, fmt.Errorf("searchshard: resolve scope tree: %w", err)
	}
	if !exists {
		return nil, nil
	}

	type dirItem struct {
		treeID string
		path   string
	}
	basePath := ""
	if scope != "" {
		basePath = "/" + scope
	}

	walkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		cond     = sync.NewCond(&mu)
		stack    = []dirItem{{treeID: scopeTreeID, path: basePath}}
		inFlight = 0
		metas    []FileMeta
		firstErr error
	)
	stopWake := context.AfterFunc(walkCtx, func() {
		mu.Lock()
		cond.Broadcast()
		mu.Unlock()
	})
	defer stopWake()

	const walkWorkers = 8
	var wg sync.WaitGroup
	wg.Add(walkWorkers)
	for i := 0; i < walkWorkers; i++ {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(stack) == 0 && inFlight > 0 && firstErr == nil && walkCtx.Err() == nil {
					cond.Wait()
				}
				if firstErr != nil || walkCtx.Err() != nil || (len(stack) == 0 && inFlight == 0) {
					mu.Unlock()
					return
				}
				// Pop from end (LIFO -> depth-first).
				d := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				inFlight++
				mu.Unlock()

				entries, err := s.bulkTrees.ListDirectory(walkCtx, d.treeID, "/")

				mu.Lock()
				inFlight--
				if err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				var localDirs []dirItem
				for _, e := range entries {
					childPath := d.path + "/" + e.Name
					switch e.Kind {
					case "directory":
						if e.TreeID != "" {
							localDirs = append(localDirs, dirItem{treeID: e.TreeID, path: childPath})
						}
					case "file":
						np := NormalizePath(childPath)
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
				}
				if limit > 0 && len(metas) > limit {
					if firstErr == nil {
						firstErr = fmt.Errorf("%w (>%d files)", ErrAutoIndexLimitExceeded, limit)
						cancel()
					}
					cond.Broadcast()
					mu.Unlock()
					return
				}
				// Push child dirs in reverse order so lexicographically first child is popped next.
				for j := len(localDirs) - 1; j >= 0; j-- {
					stack = append(stack, localDirs[j])
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		if errors.Is(firstErr, ErrAutoIndexLimitExceeded) {
			return nil, firstErr
		}
		return nil, fmt.Errorf("searchshard: list tree files: %w", firstErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sort.Slice(metas, func(i, j int) bool { return metas[i].Path < metas[j].Path })
	return metas, nil
}

// buildFullStreaming lists file metadata under /<scope> with early-abort
// bounds, partitions into shard buckets before reading any blob content, and
// builds one shard at a time via uncached bulk I/O so peak heap stays strictly
// O(1 shard) even inside a 2 GiB single-VM container.
func (s *Service) buildFullStreaming(ctx context.Context, scope, commitID, rootTreeID string) (*Manifest, string, error) {
	metas, err := s.listFilesBounded(ctx, rootTreeID, scope, s.maxAutoIndexFiles)
	if err != nil {
		return nil, "", err
	}

	totalFiles := len(metas)
	partitions := partitionFileMetas(metas, s.buildOpts)
	shardMetas := make([]ShardMeta, len(partitions))
	bulkStore := s.bulkObjects()

	for idx, part := range partitions {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		inputFiles, err := s.fetchFileMetasFrom(ctx, bulkStore, part)
		if err != nil {
			return nil, "", err
		}
		meta, err := buildShard(ctx, bulkStore, inputFiles, s.buildOpts, true)
		inputFiles = nil
		partitions[idx] = nil
		if err != nil {
			return nil, "", err
		}
		shardMetas[idx] = meta
	}
	metas = nil

	var totalRaw int64
	for _, m := range shardMetas {
		totalRaw += m.RawBytes
	}

	manifest := &Manifest{
		FormatVersion: FormatVersion,
		CommitHash:    commitID,
		CreatedAt:     s.now().UTC(),
		TotalFiles:    totalFiles,
		TotalRawBytes: totalRaw,
		Shards:        shardMetas,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", fmt.Errorf("searchshard: marshal manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	manifestID := "sha256:" + hex.EncodeToString(sum[:])
	if err := bulkStore.Put(ctx, ManifestKey(manifestID), bytes.NewReader(raw)); err != nil {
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
	return s.fetchFileMetasFrom(ctx, s.objects, metas)
}

func (s *Service) fetchFileMetasFrom(ctx context.Context, store objectstore.Store, metas []FileMeta) ([]InputFile, error) {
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
				rc, err := store.Get(gCtx, objectstore.BlobKey(fm.ContentHash), 0, 0)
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

func isObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "nosuchkey")
}
