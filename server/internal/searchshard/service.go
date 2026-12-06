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
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/lru"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

const (
	// LatestHeadKey is the ObjectStore pointer to the most recently indexed
	// global sharded manifest. Scoped account manifests use
	// ScopedLatestHeadKey(scope) for multi-tenant isolation.
	LatestHeadKey = "search/latest.json"

	defaultManifestCacheSize = 128
	defaultCommitPtrCache    = 1024
	defaultMaxDeltaFiles     = 2000
	defaultAncestorWalkDepth = 16
	defaultBlobFetchConc     = 16
	latestPtrCacheTTL        = 5 * time.Second
	maxConcurrentWarmups     = 2
	warmupTimeout            = 2 * time.Minute
	searchShardLeaseTTL      = 2 * time.Minute
	searchShardLeaseWait     = 5 * time.Second
)

// ErrAutoIndexLimitExceeded is returned by IndexCommit / IndexScopeCommit when
// a tree scope exceeds MaxAutoIndexFiles and should be seeded offline.
var ErrAutoIndexLimitExceeded = errors.New("searchshard: tree exceeds MaxAutoIndexFiles limit for in-process indexing")

// ErrIndexLeaseHeld is returned by IndexCommit / IndexScopeCommit when another
// replica holds the distributed scope lease beyond the acquire wait window.
var ErrIndexLeaseHeld = errors.New("searchshard: scope index lease held by another replica")

// CommitStore resolves commit metadata (RootTreeId, ParentIds).
type CommitStore interface {
	GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error)
}

// ServiceConfig configures a stateless searchshard Service.
type ServiceConfig struct {
	Objects objectstore.Store
	// PointerObjects is an optional uncached ObjectStore used exclusively for
	// mutable latest.json pointers so multi-replica servers never read a stale
	// pointer from an immutable object cache. Defaults to Objects.
	PointerObjects objectstore.Store
	// BulkObjects is an optional uncached ObjectStore used for cold bulk tree
	// walks, blob reads, and shard/manifest writes so background indexing never
	// evicts or pins memory in the hot Objects cache. Defaults to Objects.
	BulkObjects   objectstore.Store
	Commits       CommitStore
	Trees         *treestore.Store
	BuildOptions  BuildOptions
	ReaderOptions ReaderOptions
	MaxDeltaFiles int
	// MaxAutoIndexFiles optionally bounds in-process cold full builds per
	// account scope so a huge initial import does not monopolize a live API
	// server (0 = unlimited).
	MaxAutoIndexFiles int
	// Leases optionally coordinates per-scope compaction and latest.json
	// pointer updates across multiple replicas via "searchshard:<scope>"
	// leases. When nil, coordination remains strictly in-process.
	Leases storage.LeaseCoordinator
	// NodeID identifies this replica when acquiring distributed searchshard leases.
	NodeID string
}

// CommitManifestPointer maps a (scope, commit) pair to an immutable sharded
// Manifest object in ObjectStore.
type CommitManifestPointer struct {
	FormatVersion uint32    `json:"format_version"`
	Scope         string    `json:"scope,omitempty"`
	CommitID      string    `json:"commit_id"`
	RootTreeID    string    `json:"root_tree_id"`
	ScopeTreeID   string    `json:"scope_tree_id,omitempty"`
	ManifestID    string    `json:"manifest_id"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CommitManifestKey returns the immutable ObjectStore key mapping commitID to
// its global indexed Manifest.
func CommitManifestKey(commitID string) string {
	return ScopedCommitManifestKey("", commitID)
}

// ScopedCommitManifestKey returns the immutable ObjectStore key mapping
// (scope, commitID) to its indexed Manifest. An empty scope targets the global
// root tree; a non-empty scope isolates one top-level account directory.
func ScopedCommitManifestKey(scope, commitID string) string {
	scope = cleanScope(scope)
	h := trimHashPrefix(commitID)
	var leaf string
	if len(h) >= 4 {
		leaf = path.Join(h[:2], h[2:4], h+".json")
	} else {
		leaf = h + ".json"
	}
	if scope == "" {
		return path.Join("search", "commits", leaf)
	}
	return path.Join("search", "scopes", scope, "commits", leaf)
}

// ScopedLatestHeadKey returns the mutable ObjectStore key pointing to the most
// recently indexed manifest for scope (or LatestHeadKey when scope is empty).
func ScopedLatestHeadKey(scope string) string {
	scope = cleanScope(scope)
	if scope == "" {
		return LatestHeadKey
	}
	return path.Join("search", "scopes", scope, "latest.json")
}

// ScopeForPrefixes extracts the shared top-level account segment when all
// prefixes fall under the same top-level directory (e.g. ["/gitslice/internal"]
// -> "gitslice"). Returns "" when prefixes are empty or span multiple accounts.
func ScopeForPrefixes(prefixes []string) string {
	norm := NormalizePathPrefixes(prefixes)
	if len(norm) == 0 {
		return ""
	}
	shared := ""
	for _, p := range norm {
		seg := p
		if slash := strings.IndexByte(seg, '/'); slash >= 0 {
			seg = seg[:slash]
		}
		seg = cleanScope(seg)
		if seg == "" {
			return ""
		}
		if shared == "" {
			shared = seg
		} else if shared != seg {
			return ""
		}
	}
	return shared
}

func cleanScope(raw string) string {
	s := strings.TrimSpace(strings.Trim(raw, "/"))
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\ \t\r\n") {
		return ""
	}
	return s
}

func scopeTreePrefix(scope string) string {
	scope = cleanScope(scope)
	if scope == "" {
		return ""
	}
	return "/" + scope
}

type scopedCommitKey struct {
	scope    string
	commitID string
}

type cachedLatest struct {
	ptr       *CommitManifestPointer
	fetchedAt time.Time
}

// Service coordinates stateless shard indexing, per-account incremental shard
// compaction, non-blocking cold-start warm-up, and commit-exact range-read
// queries with automatic treestore delta overlays.
type Service struct {
	objects           objectstore.Store
	pointerObjects    objectstore.Store
	bulkObj           objectstore.Store
	commits           CommitStore
	trees             *treestore.Store
	bulkTrees         *treestore.Store
	reader            *Reader
	buildOpts         BuildOptions
	maxDeltaFiles     int
	maxAutoIndexFiles int
	leases            storage.LeaseCoordinator
	nodeID            string

	manifestCache *lru.Cache[string, *Manifest]
	commitCache   *lru.Cache[scopedCommitKey, *CommitManifestPointer]

	latestMu      sync.RWMutex
	latestByScope map[string]cachedLatest

	indexMu sync.Mutex

	warmupCtx    context.Context
	warmupCancel context.CancelFunc
	warmupSem    chan struct{}
	warmupMu     sync.Mutex
	warmupActive map[string]struct{}
	warmupWG     sync.WaitGroup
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
	bulkObj := cfg.BulkObjects
	if bulkObj == nil {
		bulkObj = cfg.Objects
	}
	trees := cfg.Trees
	if trees == nil {
		trees = treestore.New(cfg.Objects)
	}
	bulkTrees := trees
	if cfg.BulkObjects != nil && cfg.BulkObjects != cfg.Objects {
		bulkTrees = treestore.NewUncached(bulkObj)
	} else if cfg.Trees == nil {
		bulkTrees = treestore.NewUncached(bulkObj)
	}
	maxDelta := cfg.MaxDeltaFiles
	if maxDelta <= 0 {
		maxDelta = defaultMaxDeltaFiles
	}
	warmupCtx, warmupCancel := context.WithCancel(context.Background())
	return &Service{
		objects:           cfg.Objects,
		pointerObjects:    ptrObjects,
		bulkObj:           bulkObj,
		commits:           cfg.Commits,
		trees:             trees,
		bulkTrees:         bulkTrees,
		reader:            NewReader(cfg.Objects, cfg.ReaderOptions),
		buildOpts:         cfg.BuildOptions.normalized(),
		maxDeltaFiles:     maxDelta,
		maxAutoIndexFiles: cfg.MaxAutoIndexFiles,
		leases:            cfg.Leases,
		nodeID:            strings.TrimSpace(cfg.NodeID),
		manifestCache:     lru.New[string, *Manifest](defaultManifestCacheSize),
		commitCache:       lru.New[scopedCommitKey, *CommitManifestPointer](defaultCommitPtrCache),
		latestByScope:     make(map[string]cachedLatest),
		warmupCtx:         warmupCtx,
		warmupCancel:      warmupCancel,
		warmupSem:         make(chan struct{}, maxConcurrentWarmups),
		warmupActive:      make(map[string]struct{}),
	}, nil
}

func (s *Service) bulkObjects() objectstore.Store {
	if s.bulkObj != nil {
		return s.bulkObj
	}
	return s.objects
}

// Close cancels any in-flight on-demand warm-up builds and waits for them to exit.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.warmupCancel()
	s.warmupWG.Wait()
}

// WaitWarmups waits for any currently queued on-demand background warm-up
// builds to complete (useful for deterministic testing).
func (s *Service) WaitWarmups() {
	if s == nil {
		return
	}
	s.warmupWG.Wait()
}

// Reader exposes the underlying stateless range-read Reader.
func (s *Service) Reader() *Reader {
	return s.reader
}

// HasScopeManifest reports whether a published latest.json manifest pointer
// already exists for scope ("" for the unified global manifest).
func (s *Service) HasScopeManifest(ctx context.Context, scope string) bool {
	if s == nil {
		return false
	}
	ptr, ok, err := s.getLatestPointer(ctx, cleanScope(scope))
	return err == nil && ok && ptr != nil && ptr.ManifestID != ""
}

// IndexCommit ensures a global (unscoped) sharded index manifest exists for commitID.
func (s *Service) IndexCommit(ctx context.Context, commitID string) (*CommitManifestPointer, error) {
	return s.IndexScopeCommit(ctx, "", commitID)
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
// shard compaction: unchanged shards are reused verbatim by ShardID and only
// shards touched by treestore.DiffTree under /<scope> are rebuilt. Cold full
// builds stream one shard at a time so peak memory stays O(TargetShardBytes).
func (s *Service) IndexScopeCommit(ctx context.Context, scope, commitID string) (*CommitManifestPointer, error) {
	scope = cleanScope(scope)
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, errors.New("searchshard: empty commit id")
	}

	// Fast path: already indexed.
	if existing, ok, err := s.getCommitPointer(ctx, scope, commitID); err == nil && ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	// Re-check under local lock.
	if existing, ok, err := s.getCommitPointer(ctx, scope, commitID); err == nil && ok {
		recordIndexMetrics("reused", 0, 0)
		return existing, nil
	}

	// Coordinate compaction and mutable latest.json publication across replicas.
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
			searchShardLeaseWait,
		)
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

		// Re-check commit pointer and drop our local latest.json cache entry
		// so we read the freshest pointer published by any preceding replica.
		s.latestMu.Lock()
		delete(s.latestByScope, scope)
		s.latestMu.Unlock()
		if existing, ok, err := s.getCommitPointer(ctx, scope, commitID); err == nil && ok {
			recordIndexMetrics("reused", 0, 0)
			return existing, nil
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

	// Look for a nearby base manifest for this scope.
	basePtr, baseManifest, err := s.findBaseManifest(ctx, scope, commit)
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
				UpdatedAt:     time.Now().UTC(),
			}
			if err := s.publishPointer(ctx, ptr, baseManifest); err != nil {
				return nil, err
			}
			recordIndexMetrics("reused", 0, len(baseManifest.Shards))
			return ptr, nil
		}

		if len(baseManifest.Shards) > 0 {
			newManifest, manifestID, rebuilt, reused, ok, err := s.compactIncremental(ctx, scope, commitID, basePtr.RootTreeID, rootTreeID, baseManifest)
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
					UpdatedAt:     time.Now().UTC(),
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
		UpdatedAt:     time.Now().UTC(),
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

// SearchCodeAtCommit runs a commit-exact stateless SearchCode query against
// commitID using the nearest immutable sharded Manifest (scoped to the
// requested top-level account prefix) plus a live treestore DeltaOverlay.
// When no base manifest exists yet for the account scope, it triggers a
// non-blocking singleflight background warm-up and returns usedIndex=false so
// the caller falls back cleanly for the first request.
func (s *Service) SearchCodeAtCommit(ctx context.Context, commitID string, req SearchCodeRequest) (*SearchCodeResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		if len(req.PathPrefixes) > 0 && ScopeForPrefixes(req.PathPrefixes) == "" {
			return s.searchCodeMultiScope(ctx, commitID, req)
		}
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

const (
	maxMultiScopeFanout = 32
	multiScopeConc      = 4
)

func groupPrefixesByScope(rawPrefixes []string) map[string][]string {
	norm := NormalizePathPrefixes(rawPrefixes)
	if len(norm) == 0 {
		return nil
	}
	groups := make(map[string][]string)
	for _, p := range norm {
		seg := p
		if slash := strings.IndexByte(seg, '/'); slash >= 0 {
			seg = seg[:slash]
		}
		scope := cleanScope(seg)
		if scope == "" {
			return nil
		}
		groups[scope] = append(groups[scope], "/"+p)
	}
	return groups
}

// searchCodeMultiScope handles multi-account queries while the unified global
// manifest is still cold by pruning empty account roots via a single root
// directory read and fanning out across warm per-account scoped manifests.
// Returns used=false if any non-empty account is still unindexed (while
// triggering background warm-up for it).
func (s *Service) searchCodeMultiScope(ctx context.Context, commitID string, req SearchCodeRequest) (*SearchCodeResult, bool, error) {
	groups := groupPrefixesByScope(req.PathPrefixes)
	if len(groups) < 2 {
		return nil, false, nil
	}
	commit, err := s.commits.GetCommit(ctx, strings.TrimSpace(commitID))
	if err != nil || commit.GetRootTreeId() == "" {
		return nil, false, nil
	}

	rootEntries, err := s.trees.ListDirectory(ctx, commit.GetRootTreeId(), "/")
	if err != nil {
		return nil, false, err
	}
	existingDirs := make(map[string]struct{}, len(rootEntries))
	for _, entry := range rootEntries {
		if entry.Kind == "directory" && entry.Name != "" {
			existingDirs[entry.Name] = struct{}{}
		}
	}

	scopes := make([]string, 0, len(groups))
	for sc := range groups {
		if _, ok := existingDirs[sc]; ok {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return &SearchCodeResult{}, true, nil
	}
	if len(scopes) > maxMultiScopeFanout {
		return nil, false, nil
	}
	sort.Strings(scopes)

	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}

	type scopeResult struct {
		res  *SearchCodeResult
		used bool
	}
	results := make([]scopeResult, len(scopes))
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(multiScopeConc)
	for i, sc := range scopes {
		eg.Go(func() error {
			subReq := req
			subReq.PathPrefixes = groups[sc]
			subReq.Delta = nil
			subRes, used, err := s.SearchCodeAtCommit(gctx, commitID, subReq)
			if err != nil {
				return err
			}
			results[i] = scopeResult{res: subRes, used: used}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, true, err
	}

	merged := &SearchCodeResult{}
	anyUsed := false
	anyCold := false
	for _, sr := range results {
		if !sr.used || sr.res == nil {
			// This non-empty account had no scoped manifest yet; background
			// warm-up was triggered by the recursive call above.
			anyCold = true
			continue
		}
		anyUsed = true
		merged.Stats.ShardsTotal += sr.res.Stats.ShardsTotal
		merged.Stats.ShardsRouted += sr.res.Stats.ShardsRouted
		merged.Stats.ShardsMatchedTOC += sr.res.Stats.ShardsMatchedTOC
		merged.Stats.TOCCacheHits += sr.res.Stats.TOCCacheHits
		merged.Stats.TOCCacheMisses += sr.res.Stats.TOCCacheMisses
		merged.Stats.TOCBytesRead += sr.res.Stats.TOCBytesRead
		merged.Stats.RangeReads += sr.res.Stats.RangeReads
		merged.Stats.BytesRead += sr.res.Stats.BytesRead
		merged.Stats.FileBlocksRead += sr.res.Stats.FileBlocksRead
		merged.Stats.CandidatesChecked += sr.res.Stats.CandidatesChecked
		merged.Stats.BlobsFetched += sr.res.Stats.BlobsFetched
		merged.Stats.DeltaFilesScanned += sr.res.Stats.DeltaFilesScanned
		if sr.res.Truncated {
			merged.Truncated = true
		}
		for _, m := range sr.res.Matches {
			if len(merged.Matches) >= maxResults {
				merged.Truncated = true
				break
			}
			merged.Matches = append(merged.Matches, m)
		}
	}
	if !anyUsed {
		return nil, false, nil
	}
	if anyCold {
		merged.Truncated = true
	}
	return merged, true, nil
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

func (s *Service) triggerWarmup(scope, commitID string) {
	scope = cleanScope(scope)
	if commitID == "" {
		return
	}
	s.warmupMu.Lock()
	if _, active := s.warmupActive[scope]; active {
		s.warmupMu.Unlock()
		return
	}
	select {
	case <-s.warmupCtx.Done():
		s.warmupMu.Unlock()
		return
	case s.warmupSem <- struct{}{}:
	default:
		s.warmupMu.Unlock()
		return
	}
	s.warmupActive[scope] = struct{}{}
	s.warmupWG.Add(1)
	s.warmupMu.Unlock()

	go func() {
		defer func() {
			<-s.warmupSem
			s.warmupMu.Lock()
			delete(s.warmupActive, scope)
			s.warmupMu.Unlock()
			s.warmupWG.Done()
		}()
		ctx, cancel := context.WithTimeout(s.warmupCtx, warmupTimeout)
		defer cancel()
		if _, err := s.IndexScopeCommit(ctx, scope, commitID); err != nil && ctx.Err() == nil && !errors.Is(err, ErrIndexLeaseHeld) {
			slog.Warn("on-demand searchshard warmup failed", "scope", scope, "commit_id", commitID, "error", err)
		}
	}()
}

func (s *Service) resolveScopeTreeID(ctx context.Context, rootTreeID, scope string) (string, bool, error) {
	if scope == "" {
		return rootTreeID, true, nil
	}
	entry, err := s.trees.GetEntry(ctx, rootTreeID, scopeTreePrefix(scope))
	if err != nil {
		if errors.Is(err, treestore.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if entry == nil || entry.Kind != "directory" {
		return "", false, nil
	}
	return entry.TreeID, true, nil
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

	reqScope := ScopeForPrefixes(rawPrefixes)
	activeScope := ""
	var (
		basePtr      *CommitManifestPointer
		baseManifest *Manifest
	)
	// For single-account queries, prefer a warm per-account scoped manifest
	// first so commits on isolated per-account refs (whose root tree contains
	// only /<account>) never diff against a multi-account global manifest.
	if reqScope != "" {
		sPtr, sManifest, sErr := s.findBaseManifest(ctx, reqScope, commit)
		if sErr == nil && sPtr != nil && sManifest != nil {
			basePtr, baseManifest = sPtr, sManifest
			activeScope = reqScope
		}
	}
	if basePtr == nil || baseManifest == nil {
		// Fall back to the unified global path-sorted manifest: it packs 100K+
		// top-level folders into O(total bytes) shards so single-account,
		// multi-account, and global cross-tenant queries share 1 manifest.
		basePtr, baseManifest, err = s.findBaseManifest(ctx, "", commit)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if basePtr == nil || baseManifest == nil {
		// Trigger non-blocking background warm-up. For commits from an isolated
		// per-account ref (1-entry root tree matching reqScope), only warm the
		// account scope so we never overwrite the unified global manifest.
		if reqScope != "" {
			s.triggerWarmup(reqScope, commitID)
			if entries, listErr := s.trees.ListDirectory(ctx, targetTreeID, "/"); listErr == nil && len(entries) == 1 && cleanScope(entries[0].Name) == reqScope {
				return nil, nil, false, nil
			}
		}
		s.triggerWarmup("", commitID)
		return nil, nil, false, nil
	}

	targetScopeTreeID, exists, err := s.resolveScopeTreeID(ctx, targetTreeID, activeScope)
	if err != nil {
		return nil, nil, false, err
	}
	if !exists {
		return nil, nil, false, nil
	}

	baseScopeTreeID := basePtr.ScopeTreeID
	if baseScopeTreeID == "" {
		baseScopeTreeID = basePtr.RootTreeID
	}
	if baseScopeTreeID == targetScopeTreeID {
		return baseManifest, nil, true, nil
	}

	// Even when using the unified global manifest, if the query is constrained
	// to a single top-level account (reqScope != ""), check its subtree first
	// so commits in unrelated accounts incur zero diff and zero delta work.
	diffPrefix := scopeTreePrefix(activeScope)
	if activeScope == "" && reqScope != "" {
		baseReqTree, baseHasReq, _ := s.resolveScopeTreeID(ctx, basePtr.RootTreeID, reqScope)
		targetReqTree, targetHasReq, _ := s.resolveScopeTreeID(ctx, targetTreeID, reqScope)
		if baseHasReq && targetHasReq {
			if baseReqTree == targetReqTree {
				return baseManifest, nil, true, nil
			}
			diffPrefix = scopeTreePrefix(reqScope)
		}
	}

	changed, removed, ok, err := s.trees.DiffTree(ctx, basePtr.RootTreeID, targetTreeID, diffPrefix)
	if err != nil {
		return nil, nil, false, err
	}
	if !ok && diffPrefix != "" {
		changed, removed, ok, err = s.trees.DiffTree(ctx, basePtr.RootTreeID, targetTreeID, "")
		if err != nil {
			return nil, nil, false, err
		}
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

	const autoCompactDeltaFiles = 16
	if len(upsertedEntries) > s.maxDeltaFiles {
		// Trigger background catch-up compaction for this scope and fall back cleanly.
		if activeScope != "" {
			s.triggerWarmup(activeScope, commitID)
		} else if reqScope != "" {
			s.triggerWarmup(reqScope, commitID)
		}
		return nil, nil, false, nil
	}
	if len(upsertedEntries) >= autoCompactDeltaFiles {
		if activeScope != "" {
			s.triggerWarmup(activeScope, commitID)
		} else {
			s.triggerWarmup("", commitID)
		}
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
// treestore diff under /<scope>, reusing every untouched shard verbatim.
func (s *Service) compactIncremental(
	ctx context.Context,
	scope, commitID, baseRootTreeID, targetRootTreeID string,
	baseManifest *Manifest,
) (*Manifest, string, int, int, bool, error) {
	changed, removed, ok, err := s.trees.DiffTree(ctx, baseRootTreeID, targetRootTreeID, scopeTreePrefix(scope))
	if err != nil || !ok {
		return nil, "", 0, 0, false, err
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
		CreatedAt:     time.Now().UTC(),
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

func (s *Service) findBaseManifest(ctx context.Context, scope string, target *corev1.Commit) (*CommitManifestPointer, *Manifest, error) {
	// 0. Check ScopedLatestHeadKey first (5s TTL in-memory cache, including
	//    negative caching for not-found). When a scope has never been indexed
	//    (e.g. global "" while cold), this avoids 16+ ancestor 404 RTTs against
	//    ObjectStore on every query. When target is already at latest HEAD, it
	//    returns in 0 ObjectStore RTTs.
	latestPtr, hasLatest, latestErr := s.getLatestPointer(ctx, scope)
	if !hasLatest || latestPtr == nil {
		if latestErr == nil || isObjectNotFound(latestErr) {
			return nil, nil, nil
		}
	}
	if hasLatest && latestPtr != nil && (latestPtr.CommitID == target.GetId() || latestPtr.RootTreeID == target.GetRootTreeId()) {
		if m, err := s.loadManifestCached(ctx, latestPtr.ManifestID); err == nil {
			return latestPtr, m, nil
		}
	}

	// 1. Exact commit pointer for scope (e.g. historical commit query).
	if ptr, ok, err := s.getCommitPointer(ctx, scope, target.GetId()); err == nil && ok {
		m, err := s.loadManifestCached(ctx, ptr.ManifestID)
		if err == nil {
			return ptr, m, nil
		}
	}

	// Fast path when latest.json is already target's immediate parent.
	if hasLatest && latestPtr != nil && len(target.GetParentIds()) > 0 && target.GetParentIds()[0] == latestPtr.CommitID {
		if m, err := s.loadManifestCached(ctx, latestPtr.ManifestID); err == nil {
			return latestPtr, m, nil
		}
	}

	// 2. Walk first-parent chain up to defaultAncestorWalkDepth hops.
	cur := target
	for hop := 0; hop < defaultAncestorWalkDepth && cur != nil && len(cur.GetParentIds()) > 0; hop++ {
		parentID := cur.GetParentIds()[0]
		if parentID == "" {
			break
		}
		if hasLatest && latestPtr != nil && parentID == latestPtr.CommitID {
			if m, err := s.loadManifestCached(ctx, latestPtr.ManifestID); err == nil {
				return latestPtr, m, nil
			}
		}
		if ptr, ok, err := s.getCommitPointer(ctx, scope, parentID); err == nil && ok {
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

	// 3. Fall back to ScopedLatestHeadKey pointer.
	if hasLatest && latestPtr != nil {
		if m, err := s.loadManifestCached(ctx, latestPtr.ManifestID); err == nil {
			return latestPtr, m, nil
		}
	}
	return nil, nil, nil
}

func (s *Service) getCommitPointer(ctx context.Context, scope, commitID string) (*CommitManifestPointer, bool, error) {
	scope = cleanScope(scope)
	key := scopedCommitKey{scope: scope, commitID: commitID}
	if cached, ok := s.commitCache.Get(key); ok {
		return cached, true, nil
	}
	rc, err := s.objects.Get(ctx, ScopedCommitManifestKey(scope, commitID), 0, 0)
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
	s.commitCache.Put(key, &ptr, time.Time{})
	return &ptr, true, nil
}

func (s *Service) getLatestPointer(ctx context.Context, scope string) (*CommitManifestPointer, bool, error) {
	scope = cleanScope(scope)
	s.latestMu.RLock()
	if entry, ok := s.latestByScope[scope]; ok && time.Since(entry.fetchedAt) < latestPtrCacheTTL {
		p := entry.ptr
		s.latestMu.RUnlock()
		if p == nil {
			return nil, false, os.ErrNotExist
		}
		return p, true, nil
	}
	s.latestMu.RUnlock()

	rc, err := s.pointerObjects.Get(ctx, ScopedLatestHeadKey(scope), 0, 0)
	if err != nil {
		if isObjectNotFound(err) {
			s.latestMu.Lock()
			s.latestByScope[scope] = cachedLatest{ptr: nil, fetchedAt: time.Now()}
			s.latestMu.Unlock()
		}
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
	s.latestByScope[scope] = cachedLatest{ptr: &ptr, fetchedAt: time.Now()}
	s.latestMu.Unlock()
	return &ptr, true, nil
}

func (s *Service) publishPointer(ctx context.Context, ptr *CommitManifestPointer, manifest *Manifest) error {
	scope := cleanScope(ptr.Scope)
	raw, err := json.Marshal(ptr)
	if err != nil {
		return err
	}
	if err := s.objects.Put(ctx, ScopedCommitManifestKey(scope, ptr.CommitID), bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("searchshard: put commit pointer %s/%s: %w", scope, ptr.CommitID, err)
	}
	if err := s.pointerObjects.Put(ctx, ScopedLatestHeadKey(scope), bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("searchshard: put latest pointer %s: %w", scope, err)
	}
	s.commitCache.Put(scopedCommitKey{scope: scope, commitID: ptr.CommitID}, ptr, time.Time{})
	s.manifestCache.Put(ptr.ManifestID, manifest, time.Time{})
	s.latestMu.Lock()
	s.latestByScope[scope] = cachedLatest{ptr: ptr, fetchedAt: time.Now()}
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
