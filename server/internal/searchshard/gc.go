package searchshard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

const (
	// DefaultGCGracePeriod protects recently written search shards, manifests,
	// and commit pointers from deletion so concurrent queries and in-flight
	// index builds are never disrupted.
	DefaultGCGracePeriod = 24 * time.Hour

	// DefaultGCBatchDeleteLimit caps keys per ObjectBatchDeleter.DeleteBatch
	// call (matching S3/R2 DeleteObjects' 1,000-key limit).
	DefaultGCBatchDeleteLimit = storage.DefaultObjectGCBatchDeleteLimit

	// GCLeaseName is the distributed worker lease name coordinating periodic
	// search shard garbage collection across server replicas.
	GCLeaseName = "run_search_shard_gc"

	maxGCPointerBytes = 1 << 20
)

// GCOptions configures a fail-closed search shard mark-and-sweep GC pass.
type GCOptions struct {
	// PointerObjects is an optional uncached ObjectStore used to read mutable
	// latest.json pointers so multi-replica servers and repeated GC passes
	// never read stale head pointers from an immutable object cache.
	// Defaults to the objects store passed to RunGC when nil.
	PointerObjects objectstore.Store
	// GracePeriod protects objects modified within [now-GracePeriod, now]
	// (and objects with zero LastModified) from reclamation. Defaults to
	// DefaultGCGracePeriod (24h) when <= 0.
	GracePeriod time.Duration
	// DryRun computes reclaimable objects and bytes without deleting anything.
	DryRun bool
	// MaxObjects caps how many unreferenced objects are reclaimed (or counted
	// in DryRun) in a single pass, choosing oldest objects first. Zero or
	// negative means unlimited.
	MaxObjects int
	// Now optionally overrides the clock used for grace-window evaluation.
	// Defaults to time.Now().UTC().
	Now func() time.Time
}

// GCStats summarizes one RunGC mark-and-sweep pass over search/ objects.
type GCStats struct {
	HeadsScanned       int64 `json:"heads_scanned"`
	RecentCommits      int64 `json:"recent_commits"`
	LiveManifests      int64 `json:"live_manifests"`
	LiveShards         int64 `json:"live_shards"`
	CandidatesScanned  int64 `json:"candidates_scanned"`
	ReclaimedObjects   int64 `json:"reclaimed_objects"`
	ReclaimedBytes     int64 `json:"reclaimed_bytes"`
	SkippedGraceWindow int64 `json:"skipped_grace_window"`
	SkippedUnsupported bool  `json:"skipped_unsupported"`
	DurationMs         int64 `json:"duration_ms"`
	DryRun             bool  `json:"dry_run"`
}

// RunGC executes a fail-closed mark-and-sweep garbage collection pass over
// search/ objects in objects.
//
// If objects does not implement storage.ObjectLister, RunGC returns cleanly
// with SkippedUnsupported=true without deleting anything.
//
// Mark phase (strictly fail-closed — any read or parse error on a live root
// aborts before any deletion occurs):
//  1. Reads search/latest.json (if present) and every search/scopes/<scope>/latest.json
//     found in the listing; marks each head's ManifestID and ScopedCommitManifestKey
//     as live.
//  2. Marks every search/commits/... and search/scopes/<scope>/commits/... pointer
//     whose LastModified is zero or >= now-GracePeriod as live and reads it to
//     mark its ManifestID as live.
//  3. Reads ManifestKey(manifestID) for every live ManifestID and marks every
//     ShardTOCKey and ShardDataKey as live.
//
// Sweep phase:
//   - Reclaims ONLY unreferenced keys under search/shards/ (.toc/.gidx),
//     search/manifests/ (.json), search/commits/ (.json), and
//     search/scopes/<scope>/commits/ (.json) whose non-zero LastModified is
//     strictly older than now-GracePeriod.
//   - Never deletes any latest.json pointer or unrecognized prefix.
func RunGC(ctx context.Context, objects objectstore.Store, opts GCOptions) (GCStats, error) {
	startedAt := time.Now()
	stats := GCStats{DryRun: opts.DryRun}
	if objects == nil {
		return stats, errors.New("searchshard: nil object store")
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	lister, ok := objects.(storage.ObjectLister)
	if !ok {
		stats.SkippedUnsupported = true
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, nil
	}

	ptrObjects := opts.PointerObjects
	if ptrObjects == nil {
		ptrObjects = objects
	}
	gracePeriod := opts.GracePeriod
	if gracePeriod <= 0 {
		gracePeriod = DefaultGCGracePeriod
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	cutoff := nowFn().UTC().Add(-gracePeriod)

	listed, err := lister.ListObjects(ctx, "search/")
	if err != nil {
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, fmt.Errorf("searchshard gc: list search objects: %w", err)
	}
	if len(listed) == 0 {
		stats.DurationMs = time.Since(startedAt).Milliseconds()
		return stats, nil
	}

	type listedHead struct {
		key   string
		scope string
	}
	type listedCommit struct {
		key   string
		scope string
	}

	seenListed := make(map[string]struct{}, len(listed))
	var (
		heads           []listedHead
		sawGlobalHead   bool
		recentCommits   []listedCommit
		sweepCandidates []storage.ObjectInfo
	)
	for _, obj := range listed {
		key := obj.Key
		if _, dup := seenListed[key]; dup {
			continue
		}
		seenListed[key] = struct{}{}

		kind, scope := classifySearchKey(key)
		switch kind {
		case searchKeyLatestHead:
			if key == LatestHeadKey {
				sawGlobalHead = true
			}
			heads = append(heads, listedHead{key: key, scope: scope})
		case searchKeyCommitPointer:
			sweepCandidates = append(sweepCandidates, obj)
			if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
				recentCommits = append(recentCommits, listedCommit{key: key, scope: scope})
			}
		case searchKeyManifest, searchKeyShard:
			sweepCandidates = append(sweepCandidates, obj)
		}
	}

	sort.Slice(heads, func(i, j int) bool { return heads[i].key < heads[j].key })
	sort.Slice(recentCommits, func(i, j int) bool { return recentCommits[i].key < recentCommits[j].key })

	liveKeys := make(map[string]struct{})
	liveManifests := make(map[string]string) // ManifestKey(id) -> id
	markManifest := func(manifestID string) {
		mk := ManifestKey(manifestID)
		liveKeys[mk] = struct{}{}
		if _, exists := liveManifests[mk]; !exists {
			liveManifests[mk] = manifestID
		}
	}
	markHeadPointer := func(key, keyScope string, ptr *CommitManifestPointer) {
		stats.HeadsScanned++
		liveKeys[key] = struct{}{}
		markManifest(ptr.ManifestID)
		if trimHashPrefix(ptr.CommitID) != "" {
			liveKeys[ScopedCommitManifestKey(keyScope, ptr.CommitID)] = struct{}{}
			if ptrScope := cleanScope(ptr.Scope); ptrScope != "" && ptrScope != keyScope {
				liveKeys[ScopedCommitManifestKey(ptrScope, ptr.CommitID)] = struct{}{}
			}
		}
	}

	// Mark step 1: live global and scoped latest.json head pointers.
	for _, h := range heads {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		ptr, err := readCommitManifestPointer(ctx, ptrObjects, h.key)
		if err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("searchshard gc: read head pointer %s: %w", h.key, err)
		}
		markHeadPointer(h.key, h.scope, ptr)
	}
	if !sawGlobalHead {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		ptr, err := readCommitManifestPointer(ctx, ptrObjects, LatestHeadKey)
		if err == nil {
			markHeadPointer(LatestHeadKey, "", ptr)
		} else if !isGCObjectNotFound(err) {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("searchshard gc: read head pointer %s: %w", LatestHeadKey, err)
		}
	}

	// Mark step 2: retained recent commit pointers (zero timestamp or within grace window).
	for _, rc := range recentCommits {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		liveKeys[rc.key] = struct{}{}
		ptr, err := readCommitManifestPointer(ctx, objects, rc.key)
		if err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("searchshard gc: read recent commit pointer %s: %w", rc.key, err)
		}
		stats.RecentCommits++
		markManifest(ptr.ManifestID)
	}

	// Mark step 3: every live manifest and all shards (.toc + .gidx) it references.
	liveManifestKeys := make([]string, 0, len(liveManifests))
	for mk := range liveManifests {
		liveManifestKeys = append(liveManifestKeys, mk)
	}
	sort.Strings(liveManifestKeys)

	liveShardIDs := make(map[string]struct{})
	for _, mk := range liveManifestKeys {
		if err := ctx.Err(); err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, err
		}
		manifestID := liveManifests[mk]
		manifest, err := LoadManifest(ctx, objects, manifestID)
		if err != nil {
			stats.DurationMs = time.Since(startedAt).Milliseconds()
			return stats, fmt.Errorf("searchshard gc: load live manifest %s (%s): %w", manifestID, mk, err)
		}
		stats.LiveManifests++
		for _, sh := range manifest.Shards {
			normShardID := trimHashPrefix(sh.ShardID)
			if normShardID == "" {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("searchshard gc: live manifest %s contains empty shard_id", manifestID)
			}
			liveShardIDs[normShardID] = struct{}{}
			liveKeys[ShardTOCKey(sh.ShardID)] = struct{}{}
			liveKeys[ShardDataKey(sh.ShardID)] = struct{}{}
		}
	}
	stats.LiveShards = int64(len(liveShardIDs))

	// Sweep phase: collect unreferenced past-grace-window objects.
	type sweepCandidate struct {
		key          string
		size         int64
		lastModified time.Time
	}
	var reclaimable []sweepCandidate
	for _, obj := range sweepCandidates {
		stats.CandidatesScanned++
		if _, live := liveKeys[obj.Key]; live {
			continue
		}
		if obj.LastModified.IsZero() || !obj.LastModified.Before(cutoff) {
			stats.SkippedGraceWindow++
			continue
		}
		reclaimable = append(reclaimable, sweepCandidate{
			key:          obj.Key,
			size:         obj.Size,
			lastModified: obj.LastModified.UTC(),
		})
	}

	// Sweep oldest unreferenced objects first for deterministic MaxObjects bounds.
	sort.Slice(reclaimable, func(i, j int) bool {
		if !reclaimable[i].lastModified.Equal(reclaimable[j].lastModified) {
			return reclaimable[i].lastModified.Before(reclaimable[j].lastModified)
		}
		return reclaimable[i].key < reclaimable[j].key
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

	// Batched deletion via ObjectBatchDeleter (chunked <= 1,000 keys) with
	// single-key Delete fallback.
	if batchDeleter, hasBatchDeleter := objects.(storage.ObjectBatchDeleter); hasBatchDeleter {
		for start := 0; start < len(reclaimable); start += DefaultGCBatchDeleteLimit {
			if err := ctx.Err(); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, err
			}
			end := start + DefaultGCBatchDeleteLimit
			if end > len(reclaimable) {
				end = len(reclaimable)
			}
			chunk := reclaimable[start:end]
			keys := make([]string, len(chunk))
			for i, item := range chunk {
				if !isSweepableSearchKey(item.key) {
					stats.DurationMs = time.Since(startedAt).Milliseconds()
					return stats, fmt.Errorf("searchshard gc: refusing to delete non-sweepable key %q", item.key)
				}
				keys[i] = item.key
			}
			if err := batchDeleter.DeleteBatch(ctx, keys); err != nil && !isGCObjectNotFound(err) {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("searchshard gc: delete object batch (%d keys): %w", len(keys), err)
			}
			for _, item := range chunk {
				stats.ReclaimedObjects++
				if item.size > 0 {
					stats.ReclaimedBytes += item.size
				}
			}
		}
	} else {
		for _, item := range reclaimable {
			if err := ctx.Err(); err != nil {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, err
			}
			if !isSweepableSearchKey(item.key) {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("searchshard gc: refusing to delete non-sweepable key %q", item.key)
			}
			if err := objects.Delete(ctx, item.key); err != nil && !isGCObjectNotFound(err) {
				stats.DurationMs = time.Since(startedAt).Milliseconds()
				return stats, fmt.Errorf("searchshard gc: delete object %s: %w", item.key, err)
			}
			stats.ReclaimedObjects++
			if item.size > 0 {
				stats.ReclaimedBytes += item.size
			}
		}
	}

	stats.DurationMs = time.Since(startedAt).Milliseconds()
	return stats, nil
}

func readCommitManifestPointer(ctx context.Context, objects objectstore.Store, key string) (*CommitManifestPointer, error) {
	rc, err := objects.Get(ctx, key, 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	raw, err := io.ReadAll(io.LimitReader(rc, maxGCPointerBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxGCPointerBytes {
		return nil, fmt.Errorf("pointer %s exceeds max size (%d bytes)", key, maxGCPointerBytes)
	}
	var ptr CommitManifestPointer
	if err := json.Unmarshal(raw, &ptr); err != nil {
		return nil, fmt.Errorf("unmarshal pointer %s: %w", key, err)
	}
	if ptr.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("unsupported pointer format version %d in %s", ptr.FormatVersion, key)
	}
	if trimHashPrefix(ptr.ManifestID) == "" {
		return nil, fmt.Errorf("empty manifest_id in pointer %s", key)
	}
	return &ptr, nil
}

func isGCObjectNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || isObjectNotFound(err)
}

type searchKeyKind int

const (
	searchKeyUnknown searchKeyKind = iota
	searchKeyLatestHead
	searchKeyCommitPointer
	searchKeyManifest
	searchKeyShard
)

func classifySearchKey(key string) (searchKeyKind, string) {
	if !isSafeSearchObjectKey(key) {
		return searchKeyUnknown, ""
	}
	if key == LatestHeadKey {
		return searchKeyLatestHead, ""
	}
	if strings.HasPrefix(key, "search/scopes/") {
		rest := strings.TrimPrefix(key, "search/scopes/")
		slash := strings.IndexByte(rest, '/')
		if slash <= 0 {
			return searchKeyUnknown, ""
		}
		scope := rest[:slash]
		if cleanScope(scope) != scope {
			return searchKeyUnknown, ""
		}
		sub := rest[slash+1:]
		if sub == "latest.json" {
			return searchKeyLatestHead, scope
		}
		if strings.HasPrefix(sub, "commits/") {
			leaf := strings.TrimPrefix(sub, "commits/")
			if isValidSearchLeaf(leaf, ".json") {
				return searchKeyCommitPointer, scope
			}
		}
		return searchKeyUnknown, ""
	}
	if strings.HasPrefix(key, "search/commits/") {
		leaf := strings.TrimPrefix(key, "search/commits/")
		if isValidSearchLeaf(leaf, ".json") {
			return searchKeyCommitPointer, ""
		}
		return searchKeyUnknown, ""
	}
	if strings.HasPrefix(key, "search/manifests/") {
		leaf := strings.TrimPrefix(key, "search/manifests/")
		if isValidSearchLeaf(leaf, ".json") {
			return searchKeyManifest, ""
		}
		return searchKeyUnknown, ""
	}
	if strings.HasPrefix(key, "search/shards/") {
		leaf := strings.TrimPrefix(key, "search/shards/")
		if isValidSearchLeaf(leaf, ".toc", ".gidx") {
			return searchKeyShard, ""
		}
		return searchKeyUnknown, ""
	}
	return searchKeyUnknown, ""
}

func isSweepableSearchKey(key string) bool {
	kind, _ := classifySearchKey(key)
	switch kind {
	case searchKeyCommitPointer, searchKeyManifest, searchKeyShard:
		return true
	default:
		return false
	}
}

func isValidSearchLeaf(leaf string, exts ...string) bool {
	if leaf == "" {
		return false
	}
	base := path.Base(leaf)
	if base == "latest.json" {
		return false
	}
	for _, ext := range exts {
		if strings.HasSuffix(base, ext) && len(base) > len(ext) {
			return true
		}
	}
	return false
}

func isSafeSearchObjectKey(key string) bool {
	if key == "" || key != strings.TrimSpace(key) || !strings.HasPrefix(key, "search/") {
		return false
	}
	if strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\\\x00") {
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
