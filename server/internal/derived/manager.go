package derived

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/lru"
	"golang.org/x/sync/errgroup"
)

// ErrColdDeriveBudgetExceeded is returned internally when a bounded online
// query exhausts its cold per-directory derivation budget.
var ErrColdDeriveBudgetExceeded = errors.New("derived: cold derivation directory limit exceeded")

const (
	defaultCommitCacheSize     = 4096
	defaultTreeCacheSize       = 16384
	defaultNodeCacheSize       = 16384
	defaultSymbolFileCacheSize = 16384
	// DefaultMaxCacheBytes is the default total estimated in-memory byte budget
	// (128 MiB) across Manager's commit, tree, skeleton-node, and symbol-file LRUs.
	DefaultMaxCacheBytes     = int64(128 << 20)
	defaultMaxCacheBytes     = DefaultMaxCacheBytes
	defaultMaxTreeDepth      = 256
	defaultGlobalDeriveLimit = 64

	// DefaultMCPMaxColdDeriveDirs caps synchronous cold subtree derivations
	// during inline MCP symbol/reference fallback queries so a cold 1M-file
	// slice never blocks a request indefinitely.
	DefaultMCPMaxColdDeriveDirs = 256
)

// Config configures a derived data Manager.
type Config struct {
	// Objects is the immutable ObjectStore backing both tree reads and derived
	// artifact persistence (required).
	Objects objectstore.Store
	// Commits resolves commit metadata (RootTreeId, ParentIds) for derivation
	// (required).
	Commits CommitStore
	// Trees optionally injects an existing treestore.Store (defaults to
	// treestore.New(Objects)).
	Trees *treestore.Store
	// CommitCacheSize bounds the in-memory commit-level LRU cache (default 4096).
	CommitCacheSize int
	// TreeCacheSize bounds the in-memory tree-level LRU cache (default 16384).
	TreeCacheSize int
	// NodeCacheSize bounds the in-memory skeleton-node LRU cache (default 16384).
	NodeCacheSize int
	// SymbolFileCacheSize bounds the content-addressed per-blob symbol analysis
	// cache used to avoid re-reading/re-parsing unchanged sibling files (default 16384).
	SymbolFileCacheSize int
	// MaxCacheBytes bounds the total estimated in-memory byte footprint across
	// commitCache, treeCache, nodeCache, and symbolFileCache (default 128 MiB).
	MaxCacheBytes int64
}

type commitCacheKey struct {
	commitID string
	name     string
	version  int
}

type treeCacheKey struct {
	treeID  string
	name    string
	version int
}

type skeletonNodeCacheKey struct {
	skeletonID string
	version    int
}

type symbolFileCacheKey struct {
	contentHash string
	ext         string
}

type coldDeriveBudget struct {
	remaining atomic.Int64
}

// Manager coordinates versioned derived data registration, LRU caching,
// singleflight deduplication, incremental subtree reuse, ObjectStore
// persistence, and online backfill.
type Manager struct {
	objects       objectstore.Store
	commits       CommitStore
	trees         *treestore.Store
	maxCacheBytes int64

	mu       sync.RWMutex
	derivers map[string]Deriver

	commitCache     *lru.Cache[commitCacheKey, any]
	treeCache       *lru.Cache[treeCacheKey, any]
	nodeCache       *lru.Cache[skeletonNodeCacheKey, *SkeletonNode]
	symbolFileCache *lru.Cache[symbolFileCacheKey, *codesearch.FileAnalysis]
	deriveSem       chan struct{}

	commitCacheHits        atomic.Int64
	commitObjectHits       atomic.Int64
	commitDerivations      atomic.Int64
	treeCacheHits          atomic.Int64
	treeObjectHits         atomic.Int64
	treeDerivations        atomic.Int64
	skeletonNodeCacheHits  atomic.Int64
	skeletonNodeObjectHits atomic.Int64
}

// NewManager creates an empty Manager with no derivers registered.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.Objects == nil {
		return nil, fmt.Errorf("derived: object store is required")
	}
	if cfg.Commits == nil {
		return nil, fmt.Errorf("derived: commit store is required")
	}
	trees := cfg.Trees
	if trees == nil {
		trees = treestore.New(cfg.Objects)
	}
	commitCap := cfg.CommitCacheSize
	if commitCap <= 0 {
		commitCap = defaultCommitCacheSize
	}
	treeCap := cfg.TreeCacheSize
	if treeCap <= 0 {
		treeCap = defaultTreeCacheSize
	}
	nodeCap := cfg.NodeCacheSize
	if nodeCap <= 0 {
		nodeCap = defaultNodeCacheSize
	}
	symFileCap := cfg.SymbolFileCacheSize
	if symFileCap <= 0 {
		symFileCap = defaultSymbolFileCacheSize
	}
	maxCacheBytes := cfg.MaxCacheBytes
	if maxCacheBytes <= 0 {
		maxCacheBytes = defaultMaxCacheBytes
	}
	treeBytes, symFileBytes, nodeBytes, commitBytes := partitionCacheBytes(maxCacheBytes)
	return &Manager{
		objects:       cfg.Objects,
		commits:       cfg.Commits,
		trees:         trees,
		maxCacheBytes: maxCacheBytes,
		derivers:      make(map[string]Deriver),
		commitCache: lru.New[commitCacheKey, any](
			commitCap,
			lru.WithMaxBytes(commitBytes, estimateDerivedValueBytes),
		),
		treeCache: lru.New[treeCacheKey, any](
			treeCap,
			lru.WithMaxBytes(treeBytes, estimateDerivedValueBytes),
		),
		nodeCache: lru.New[skeletonNodeCacheKey, *SkeletonNode](
			nodeCap,
			lru.WithClone(cloneSkeletonNode),
			lru.WithMaxBytes(nodeBytes, estimateSkeletonNodeBytes),
		),
		symbolFileCache: lru.New[symbolFileCacheKey, *codesearch.FileAnalysis](
			symFileCap,
			lru.WithMaxBytes(symFileBytes, estimateFileAnalysisBytes),
		),
		deriveSem: make(chan struct{}, defaultGlobalDeriveLimit),
	}, nil
}

// MaxCacheBytes returns the total configured byte budget across Manager's LRUs.
func (m *Manager) MaxCacheBytes() int64 {
	if m == nil {
		return 0
	}
	return m.maxCacheBytes
}

// Close cancels any in-flight derived singleflight loads across all internal
// caches and blocks until their goroutines have exited so shutdown does not
// leave background derivations writing to the object store.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	var wg sync.WaitGroup
	for _, closeFn := range []func(){
		m.commitCache.Close,
		m.treeCache.Close,
		m.nodeCache.Close,
		m.symbolFileCache.Close,
	} {
		wg.Add(1)
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(closeFn)
	}
	wg.Wait()
}

func partitionCacheBytes(total int64) (treeBytes, symFileBytes, nodeBytes, commitBytes int64) {
	if total < 4 {
		return 1, 1, 1, 1
	}
	treeBytes = max(1, total*50/100)
	symFileBytes = max(1, total*25/100)
	nodeBytes = max(1, total*15/100)
	commitBytes = max(1, total-treeBytes-symFileBytes-nodeBytes)
	return treeBytes, symFileBytes, nodeBytes, commitBytes
}

// CacheBytes returns the total estimated bytes currently resident across all
// in-memory LRU caches in Manager.
func (m *Manager) CacheBytes() int64 {
	if m == nil {
		return 0
	}
	return m.commitCache.Bytes() + m.treeCache.Bytes() + m.nodeCache.Bytes() + m.symbolFileCache.Bytes()
}

// NewDefaultManager creates a Manager pre-registered with the built-in
// production derivers: fsnodes (v1), skeleton_manifests (v1), and symbols (v1).
func NewDefaultManager(cfg Config) (*Manager, error) {
	m, err := NewManager(cfg)
	if err != nil {
		return nil, err
	}
	if err := m.Register(NewFsnodesDeriver()); err != nil {
		return nil, err
	}
	if err := m.Register(NewSkeletonManifestsDeriver()); err != nil {
		return nil, err
	}
	if err := m.Register(NewSymbolsDeriver()); err != nil {
		return nil, err
	}
	return m, nil
}

// Register adds a Deriver to the Manager, returning an error if a deriver with
// the same Name is already registered or if its Name/Version is invalid.
func (m *Manager) Register(d Deriver) error {
	if err := validateDeriver(d); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.derivers[d.Name()]; exists {
		return fmt.Errorf("derived: deriver %q is already registered", d.Name())
	}
	m.derivers[d.Name()] = d
	return nil
}

// RegisterOrReplace registers d, replacing any previously registered deriver
// with the same Name (for example when upgrading to a bumped Version). Existing
// cached artifacts for older versions remain isolated by their version key.
func (m *Manager) RegisterOrReplace(d Deriver) error {
	if err := validateDeriver(d); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.derivers[d.Name()] = d
	return nil
}

func validateDeriver(d Deriver) error {
	if d == nil {
		return fmt.Errorf("derived: deriver is nil")
	}
	if err := ValidateName(d.Name()); err != nil {
		return err
	}
	return ValidateVersion(d.Version())
}

// Deriver returns the registered Deriver for name, if any.
func (m *Manager) Deriver(name string) (Deriver, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.derivers[name]
	return d, ok
}

// Names returns all registered deriver names in sorted order.
func (m *Manager) Names() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.derivers))
	for name := range m.derivers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Stats returns a snapshot of cache hit and derivation counters.
func (m *Manager) Stats() Stats {
	return Stats{
		CommitCacheHits:        m.commitCacheHits.Load(),
		CommitObjectHits:       m.commitObjectHits.Load(),
		CommitDerivations:      m.commitDerivations.Load(),
		TreeCacheHits:          m.treeCacheHits.Load(),
		TreeObjectHits:         m.treeObjectHits.Load(),
		TreeDerivations:        m.treeDerivations.Load(),
		SkeletonNodeCacheHits:  m.skeletonNodeCacheHits.Load(),
		SkeletonNodeObjectHits: m.skeletonNodeObjectHits.Load(),
	}
}

// TryGet fetches an already-derived commit artifact from LRU or ObjectStore
// without triggering derivation. Returns (nil, false, nil) on miss.
func (m *Manager) TryGet(ctx context.Context, commitID, name string) (any, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	d, ok := m.Deriver(name)
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrUnknownDeriver, name)
	}
	key, err := CommitArtifactKey(d.Name(), d.Version(), commitID)
	if err != nil {
		return nil, false, err
	}
	ck := commitCacheKey{commitID: commitID, name: d.Name(), version: d.Version()}
	if val, hit := m.commitCache.Get(ck); hit {
		m.commitCacheHits.Add(1)
		return cloneDerived(d, val), true, nil
	}
	raw, found, err := readCompressedObject(ctx, m.objects, key)
	if err != nil || !found {
		return nil, false, err
	}
	val, err := d.Decode(raw)
	if err != nil {
		return nil, false, fmt.Errorf("decode %s v%d for %s: %w", d.Name(), d.Version(), commitID, err)
	}
	m.commitObjectHits.Add(1)
	m.commitCache.Put(ck, cloneDerived(d, val), time.Time{})
	return cloneDerived(d, val), true, nil
}

// DeriveOrGet returns the derived artifact for (commitID, name) at the
// registered deriver's Version. It checks LRU -> ObjectStore -> derives
// (coalescing concurrent requests via singleflight) -> persists atomically to
// ObjectStore -> populates LRU.
func (m *Manager) DeriveOrGet(ctx context.Context, commitID, name string) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, ok := m.Deriver(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, name)
	}
	objKey, err := CommitArtifactKey(d.Name(), d.Version(), commitID)
	if err != nil {
		return nil, err
	}
	ck := commitCacheKey{commitID: commitID, name: d.Name(), version: d.Version()}
	if val, hit := m.commitCache.Get(ck); hit {
		m.commitCacheHits.Add(1)
		return cloneDerived(d, val), nil
	}

	sfKey := fmt.Sprintf("commit:%s:v%d:%s", d.Name(), d.Version(), commitID)
	val, err := m.commitCache.GetOrLoad(ctx, ck, sfKey, func(loadCtx context.Context) (any, time.Time, bool, error) {
		raw, found, err := readCompressedObject(loadCtx, m.objects, objKey)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if found {
			decoded, err := d.Decode(raw)
			if err != nil {
				return nil, time.Time{}, false, fmt.Errorf("decode %s v%d for %s: %w", d.Name(), d.Version(), commitID, err)
			}
			m.commitObjectHits.Add(1)
			return cloneDerived(d, decoded), time.Time{}, true, nil
		}

		commit, err := m.commits.GetCommit(loadCtx, commitID)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if commit == nil {
			return nil, time.Time{}, false, fmt.Errorf("commit %s not found", commitID)
		}

		env := newEnv(m, d)
		derivedVal, err := d.Derive(loadCtx, env, commit)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		encoded, err := d.Encode(derivedVal)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("encode %s v%d for %s: %w", d.Name(), d.Version(), commitID, err)
		}
		if err := writeCompressedObject(loadCtx, m.objects, objKey, encoded); err != nil {
			return nil, time.Time{}, false, err
		}
		m.commitDerivations.Add(1)
		return cloneDerived(d, derivedVal), time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneDerived(d, val), nil
}

// DeriveOrGetTree derives or fetches a per-tree_id artifact for a TreeDeriver.
// Unchanged subtrees are reused directly from LRU or ObjectStore in O(1).
func (m *Manager) DeriveOrGetTree(ctx context.Context, treeID, name string) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, ok := m.Deriver(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, name)
	}
	td, ok := d.(TreeDeriver)
	if !ok {
		return nil, fmt.Errorf("derived: deriver %q does not support per-tree derivation", name)
	}
	return m.deriveOrGetTreeWithEnv(ctx, td, treeID, newEnv(m, td), true)
}

// deriveOrGetTreeReadOnly returns the cached per-tree artifact without making
// a defensive deep copy. Callers MUST treat the returned value as immutable.
func (m *Manager) deriveOrGetTreeReadOnly(ctx context.Context, treeID, name string, budget *coldDeriveBudget) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, ok := m.Deriver(name)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDeriver, name)
	}
	td, ok := d.(TreeDeriver)
	if !ok {
		return nil, fmt.Errorf("derived: deriver %q does not support per-tree derivation", name)
	}
	env := newEnv(m, td)
	env.coldBudget = budget
	return m.deriveOrGetTreeWithEnv(ctx, td, treeID, env, false)
}

func (m *Manager) deriveOrGetTreeWithEnv(ctx context.Context, td TreeDeriver, treeID string, env *Env, defensiveCopy bool) (any, error) {
	if treeID == "" {
		treeID = treestore.EmptyRootID()
	}
	if env.depth > defaultMaxTreeDepth {
		return nil, fmt.Errorf("%w: depth %d at tree %s", ErrMaxDepthExceeded, env.depth, treeID)
	}
	if _, seen := env.ancestors[treeID]; seen {
		return nil, fmt.Errorf("%w: %s", ErrCycleDetected, treeID)
	}
	objKey, err := TreeArtifactKey(td.Name(), td.Version(), treeID)
	if err != nil {
		return nil, err
	}
	tk := treeCacheKey{treeID: treeID, name: td.Name(), version: td.Version()}
	if val, hit := m.treeCache.Get(tk); hit {
		m.treeCacheHits.Add(1)
		if defensiveCopy {
			return cloneTreeDerived(td, val), nil
		}
		return val, nil
	}

	sfKey := fmt.Sprintf("tree:%s:v%d:%s", td.Name(), td.Version(), treeID)
	if env.coldBudget != nil {
		// Isolate bounded online derivations from unlimited background backfills
		// so a cold-budget abort never fails a concurrent backfill singleflight.
		sfKey = "bounded:" + sfKey
	}
	val, err := m.treeCache.GetOrLoad(ctx, tk, sfKey, func(loadCtx context.Context) (any, time.Time, bool, error) {
		raw, found, err := readCompressedObject(loadCtx, m.objects, objKey)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if found {
			decoded, err := td.DecodeTree(raw)
			if err != nil {
				return nil, time.Time{}, false, fmt.Errorf("decode tree %s v%d for %s: %w", td.Name(), td.Version(), treeID, err)
			}
			m.treeObjectHits.Add(1)
			return decoded, time.Time{}, true, nil
		}

		if env.coldBudget != nil && env.coldBudget.remaining.Add(-1) < 0 {
			return nil, time.Time{}, false, ErrColdDeriveBudgetExceeded
		}

		childEnv := env.descend(treeID)
		derivedVal, err := td.DeriveTree(loadCtx, childEnv, treeID)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		encoded, err := td.EncodeTree(derivedVal)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("encode tree %s v%d for %s: %w", td.Name(), td.Version(), treeID, err)
		}
		if err := writeCompressedObject(loadCtx, m.objects, objKey, encoded); err != nil {
			return nil, time.Time{}, false, err
		}
		m.treeDerivations.Add(1)
		return derivedVal, time.Time{}, true, nil
	})
	if err != nil {
		return nil, err
	}
	if defensiveCopy {
		return cloneTreeDerived(td, val), nil
	}
	return val, nil
}

// acquireLeafSlot bounds concurrent non-recursive leaf I/O & parsing across
// deep trees without risking recursive semaphore deadlock.
func (m *Manager) acquireLeafSlot(ctx context.Context) (func(), error) {
	if m == nil || m.deriveSem == nil {
		return func() {}, nil
	}
	select {
	case m.deriveSem <- struct{}{}:
		return func() { <-m.deriveSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *Manager) getCachedSymbolFile(contentHash, ext string) (*codesearch.FileAnalysis, bool) {
	if m == nil || m.symbolFileCache == nil || contentHash == "" {
		return nil, false
	}
	return m.symbolFileCache.Get(symbolFileCacheKey{contentHash: contentHash, ext: ext})
}

func (m *Manager) putCachedSymbolFile(contentHash, ext string, analysis *codesearch.FileAnalysis) {
	if m == nil || m.symbolFileCache == nil || contentHash == "" || analysis == nil {
		return
	}
	m.symbolFileCache.Put(symbolFileCacheKey{contentHash: contentHash, ext: ext}, analysis, time.Time{})
}

// Backfill derives the requested deriver names for each commitID online without
// holding database locks. Commits are processed in order (ideally oldest-first)
// so each commit's derived subtrees are warm in LRU for its descendants, while
// independent derivers for the same commit run concurrently.
//
// When names is empty, all registered derivers are backfilled.
func (m *Manager) Backfill(ctx context.Context, commitIDs []string, names []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(commitIDs) == 0 {
		return nil
	}
	if len(names) == 0 {
		names = m.Names()
	}
	if len(names) == 0 {
		return nil
	}
	uniqueNames := make([]string, 0, len(names))
	seenNames := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := m.Deriver(name); !ok {
			return fmt.Errorf("%w: %q", ErrUnknownDeriver, name)
		}
		if _, dup := seenNames[name]; dup {
			continue
		}
		seenNames[name] = struct{}{}
		uniqueNames = append(uniqueNames, name)
	}

	seenCommits := make(map[string]struct{}, len(commitIDs))
	for _, commitID := range commitIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if commitID == "" {
			continue
		}
		if _, dup := seenCommits[commitID]; dup {
			continue
		}
		seenCommits[commitID] = struct{}{}

		if len(uniqueNames) == 1 {
			if _, err := m.DeriveOrGet(ctx, commitID, uniqueNames[0]); err != nil {
				return err
			}
			continue
		}
		g, gctx := errgroup.WithContext(ctx)
		for _, name := range uniqueNames {
			deriverName := name
			g.Go(func() error {
				_, err := m.DeriveOrGet(gctx, commitID, deriverName)
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	return nil
}

// Env gives a Deriver read-only access to trees, objects, already-derived
// parent commit artifacts, and incremental subtree derivation.
type Env struct {
	manager    *Manager
	deriver    Deriver
	depth      int
	ancestors  map[string]struct{}
	coldBudget *coldDeriveBudget
}

func newEnv(m *Manager, d Deriver) *Env {
	return &Env{
		manager: m,
		deriver: d,
	}
}

func (e *Env) descend(treeID string) *Env {
	next := make(map[string]struct{}, len(e.ancestors)+1)
	for id := range e.ancestors {
		next[id] = struct{}{}
	}
	next[treeID] = struct{}{}
	return &Env{
		manager:    e.manager,
		deriver:    e.deriver,
		depth:      e.depth + 1,
		ancestors:  next,
		coldBudget: e.coldBudget,
	}
}

// Trees returns the Manager's treestore.Store for reading Merkle tree nodes.
func (e *Env) Trees() *treestore.Store {
	return e.manager.trees
}

// Objects returns the Manager's underlying ObjectStore.
func (e *Env) Objects() objectstore.Store {
	return e.manager.objects
}

// ParentArtifact fetches an already-derived artifact for parentCommitID (at the
// current deriver's Name and Version) from LRU or ObjectStore without triggering
// recursive ancestor derivation. Returns (nil, false, nil) if unavailable.
func (e *Env) ParentArtifact(ctx context.Context, parentCommitID string) (any, bool, error) {
	if parentCommitID == "" {
		return nil, false, nil
	}
	return e.manager.TryGet(ctx, parentCommitID, e.deriver.Name())
}

// DeriveTree returns the derived per-tree artifact for treeID, reusing cached
// or persisted subtree artifacts whenever available. Returned artifacts are
// read-only views shared with the LRU cache.
func (e *Env) DeriveTree(ctx context.Context, td TreeDeriver, treeID string) (any, error) {
	return e.manager.deriveOrGetTreeWithEnv(ctx, td, treeID, e, false)
}

func cloneDerived(d Deriver, val any) any {
	if cloner, ok := d.(Cloner); ok {
		return cloner.Clone(val)
	}
	return val
}

func cloneTreeDerived(td TreeDeriver, val any) any {
	if cloner, ok := td.(TreeCloner); ok {
		return cloner.CloneTree(val)
	}
	return val
}

type byteSized interface {
	EstimatedBytes() int64
}

func estimateDerivedValueBytes(val any) int64 {
	if val == nil {
		return 64
	}
	switch v := val.(type) {
	case *SymbolTreeManifest:
		return estimateSymbolTreeManifestBytes(v)
	case *SymbolCommit:
		if v == nil {
			return 64
		}
		return 160 + int64(len(v.CommitID)+len(v.RootTreeID))
	case *SkeletonManifest:
		if v == nil {
			return 64
		}
		return estimateSkeletonEntriesBytes(v.Entries) + 128 + int64(len(v.TreeID)+len(v.SkeletonID))
	case *SkeletonCommit:
		if v == nil {
			return 64
		}
		return estimateSkeletonEntriesBytes(v.Root.Entries) + 192 + int64(len(v.CommitID)+len(v.RootTreeID)+len(v.Root.TreeID)+len(v.Root.SkeletonID))
	case *SkeletonNode:
		return estimateSkeletonNodeBytes(v)
	case *FsnodeSummary:
		if v == nil {
			return 64
		}
		return 160 + int64(len(v.TreeID)+len(v.SimpleContentDigest))
	case *FsnodeCommit:
		if v == nil {
			return 64
		}
		return 224 + int64(len(v.CommitID)+len(v.RootTreeID)+len(v.Root.TreeID)+len(v.Root.SimpleContentDigest))
	case []byte:
		return 64 + int64(len(v))
	case string:
		return 64 + int64(len(v))
	case byteSized:
		if n := v.EstimatedBytes(); n > 0 {
			return n
		}
		return 64
	default:
		return 256
	}
}

func estimateSymbolTreeManifestBytes(m *SymbolTreeManifest) int64 {
	if m == nil {
		return 64
	}
	size := int64(256) + int64(len(m.TreeID)+len(m.DeclBloom)+len(m.RefBloom))
	for i := range m.Files {
		f := &m.Files[i]
		size += 128 + int64(len(f.Name)+len(f.Language)+len(f.ContentHash))
		for j := range f.Symbols {
			s := &f.Symbols[j]
			size += 80 + int64(len(s.Name)+len(s.Kind)+len(s.Signature)+len(s.Receiver))
		}
		for j := range f.Imports {
			imp := &f.Imports[j]
			size += 64 + int64(len(imp.Name)+len(imp.Target)+len(imp.Snippet))
		}
		for j := range f.References {
			ref := &f.References[j]
			size += 48 + int64(len(ref.Name)+len(ref.Snippet))
		}
		for _, ts := range f.TruncatedSymbols {
			size += 16 + int64(len(ts))
		}
	}
	for i := range m.Subdirs {
		sub := &m.Subdirs[i]
		size += 80 + int64(len(sub.Name)+len(sub.TreeID))
	}
	return size
}

func estimateSkeletonNodeBytes(n *SkeletonNode) int64 {
	if n == nil {
		return 64
	}
	return 96 + int64(len(n.SkeletonID)) + estimateSkeletonEntriesBytes(n.Entries)
}

func estimateSkeletonEntriesBytes(entries []SkeletonEntry) int64 {
	var size int64
	for i := range entries {
		e := &entries[i]
		size += 48 + int64(len(e.Name)+len(e.Kind)+len(e.ChildSkeletonID))
	}
	return size
}

func estimateFileAnalysisBytes(a *codesearch.FileAnalysis) int64 {
	if a == nil {
		return 64
	}
	size := int64(128)
	for i := range a.Symbols {
		s := &a.Symbols[i]
		size += 96 + int64(len(s.Name)+len(s.Kind)+len(s.Path)+len(s.Signature)+len(s.Receiver))
	}
	for i := range a.Imports {
		imp := &a.Imports[i]
		size += 80 + int64(len(imp.Name)+len(imp.Target)+len(imp.Path)+len(imp.Snippet))
	}
	for i := range a.References {
		ref := &a.References[i]
		size += 80 + int64(len(ref.Name)+len(ref.Kind)+len(ref.Path)+len(ref.Snippet)+len(ref.Target))
	}
	for _, ts := range a.TruncatedSymbols {
		size += 16 + int64(len(ts))
	}
	return size
}
