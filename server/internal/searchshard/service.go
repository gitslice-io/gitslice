package searchshard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/lru"
	"gitslice.io/gitslice/server/storage"
)

const (
	// LatestHeadKey is the ObjectStore pointer to the most recently indexed
	// global sharded manifest. Scoped account manifests use
	// ScopedLatestHeadKey(scope) for multi-tenant isolation.
	LatestHeadKey = "search/latest.json"

	// DefaultCompactMinInterval is the default per-scope debounce window during
	// which incremental shard compaction is skipped when delta files remain
	// within DefaultCompactMaxDeltaFiles.
	DefaultCompactMinInterval = 15 * time.Minute
	// DefaultCompactMaxDeltaFiles is the default uncompacted delta file threshold
	// above which incremental shard compaction runs immediately even within
	// DefaultCompactMinInterval.
	DefaultCompactMaxDeltaFiles = 256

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
	// CompactMinInterval optionally debounces per-scope incremental shard
	// compaction when the scope's latest shard is fresher than this duration
	// and the file delta is at most CompactMaxDeltaFiles (0 disables debouncing).
	CompactMinInterval time.Duration
	// CompactMaxDeltaFiles sets the delta file threshold above which compaction
	// runs immediately even inside CompactMinInterval (defaults to 256 when
	// CompactMinInterval > 0).
	CompactMaxDeltaFiles int
	// Now optionally overrides the clock for testing debounce windows and
	// pointer freshness (defaults to time.Now).
	Now func() time.Time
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
	objects              objectstore.Store
	pointerObjects       objectstore.Store
	bulkObj              objectstore.Store
	commits              CommitStore
	trees                *treestore.Store
	bulkTrees            *treestore.Store
	reader               *Reader
	buildOpts            BuildOptions
	maxDeltaFiles        int
	maxAutoIndexFiles    int
	compactMinInterval   time.Duration
	compactMaxDeltaFiles int
	nowFn                func() time.Time
	leases               storage.LeaseCoordinator
	nodeID               string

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
	compactMaxDelta := cfg.CompactMaxDeltaFiles
	if compactMaxDelta <= 0 {
		compactMaxDelta = DefaultCompactMaxDeltaFiles
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	warmupCtx, warmupCancel := context.WithCancel(context.Background())
	return &Service{
		objects:              cfg.Objects,
		pointerObjects:       ptrObjects,
		bulkObj:              bulkObj,
		commits:              cfg.Commits,
		trees:                trees,
		bulkTrees:            bulkTrees,
		reader:               NewReader(cfg.Objects, cfg.ReaderOptions),
		buildOpts:            cfg.BuildOptions.normalized(),
		maxDeltaFiles:        maxDelta,
		maxAutoIndexFiles:    cfg.MaxAutoIndexFiles,
		compactMinInterval:   cfg.CompactMinInterval,
		compactMaxDeltaFiles: compactMaxDelta,
		nowFn:                nowFn,
		leases:               cfg.Leases,
		nodeID:               strings.TrimSpace(cfg.NodeID),
		manifestCache:        lru.New[string, *Manifest](defaultManifestCacheSize),
		commitCache:          lru.New[scopedCommitKey, *CommitManifestPointer](defaultCommitPtrCache),
		latestByScope:        make(map[string]cachedLatest),
		warmupCtx:            warmupCtx,
		warmupCancel:         warmupCancel,
		warmupSem:            make(chan struct{}, maxConcurrentWarmups),
		warmupActive:         make(map[string]struct{}),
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

func (s *Service) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Service) getCachedCommitPointer(scope, commitID string) (*CommitManifestPointer, bool) {
	scope = cleanScope(scope)
	return s.commitCache.Get(scopedCommitKey{scope: scope, commitID: commitID})
}

func (s *Service) findBaseManifest(ctx context.Context, scope string, target *corev1.Commit) (*CommitManifestPointer, *Manifest, error) {
	return s.findBaseManifestWithOpts(ctx, scope, target, false)
}

func (s *Service) findBaseManifestWithOpts(ctx context.Context, scope string, target *corev1.Commit, skipExactTarget bool) (*CommitManifestPointer, *Manifest, error) {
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

	// 1. Check in-memory exact commit pointer cache first (0 ObjectStore ops).
	if !skipExactTarget {
		if ptr, ok := s.getCachedCommitPointer(scope, target.GetId()); ok {
			if m, err := s.loadManifestCached(ctx, ptr.ManifestID); err == nil {
				return ptr, m, nil
			}
		}
	}

	// 2. Walk first-parent chain in memory up to defaultAncestorWalkDepth hops
	//    looking for latestPtr or an in-memory cached commit pointer BEFORE
	//    issuing any remote getCommitPointer 404 probes. When target is a newer
	//    descendant of latest.json (e.g. uncompacted debounced commits), this
	//    resolves latestPtr in 0 ObjectStore RTTs.
	ancestorIDs := make([]string, 0, defaultAncestorWalkDepth)
	cur := target
	for hop := 0; hop < defaultAncestorWalkDepth && cur != nil && len(cur.GetParentIds()) > 0; hop++ {
		parentID := cur.GetParentIds()[0]
		if parentID == "" {
			break
		}
		ancestorIDs = append(ancestorIDs, parentID)
		if hasLatest && latestPtr != nil && parentID == latestPtr.CommitID {
			if m, err := s.loadManifestCached(ctx, latestPtr.ManifestID); err == nil {
				return latestPtr, m, nil
			}
		}
		if ptr, ok := s.getCachedCommitPointer(scope, parentID); ok {
			if m, err := s.loadManifestCached(ctx, ptr.ManifestID); err == nil {
				return ptr, m, nil
			}
		}
		parentCommit, err := s.commits.GetCommit(ctx, parentID)
		if err != nil {
			break
		}
		cur = parentCommit
	}

	// 3. Historical / non-descendant fallback: probe exact commit and walked
	//    ancestors in ObjectStore.
	if !skipExactTarget {
		if ptr, ok, err := s.getCommitPointer(ctx, scope, target.GetId()); err == nil && ok {
			if m, err := s.loadManifestCached(ctx, ptr.ManifestID); err == nil {
				return ptr, m, nil
			}
		}
	}
	for _, parentID := range ancestorIDs {
		if ptr, ok, err := s.getCommitPointer(ctx, scope, parentID); err == nil && ok {
			if m, err := s.loadManifestCached(ctx, ptr.ManifestID); err == nil {
				return ptr, m, nil
			}
		}
	}

	// 4. Fall back to ScopedLatestHeadKey pointer.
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
	now := s.now()
	s.latestMu.RLock()
	if entry, ok := s.latestByScope[scope]; ok && now.Sub(entry.fetchedAt) < latestPtrCacheTTL {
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
			s.latestByScope[scope] = cachedLatest{ptr: nil, fetchedAt: s.now()}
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
	s.latestByScope[scope] = cachedLatest{ptr: &ptr, fetchedAt: s.now()}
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
	s.latestByScope[scope] = cachedLatest{ptr: ptr, fetchedAt: s.now()}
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
