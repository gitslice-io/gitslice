package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/cache"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/objectstore/diskcache"
	"gitslice.io/gitslice/server/internal/objectstore/resilient"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/protobuf/proto"
)

// r2NotFoundErr mirrors r2.Store's not-found error semantics so resilient.Store
// and core/objectstore treat missing objects identically to production R2.
type r2NotFoundErr struct {
	key string
}

func (e r2NotFoundErr) Error() string {
	return "not found: operation error S3: GetObject, StatusCode: 404, NoSuchKey: " + e.key
}

func (e r2NotFoundErr) Is(target error) bool {
	return target == storage.ErrNotFound || target == fs.ErrNotExist
}

type r2StoredObject struct {
	data    []byte
	modTime time.Time
}

// r2OpCounts summarizes backing-store (R2) Class B reads and Class A mutations
// observed since the last Reset.
type r2OpCounts struct {
	GetFull     int64
	GetRange    int64
	Stat        int64
	Put         int64
	List        int64
	Delete      int64
	DeleteBatch int64
	Copy        int64

	BlobGets                int64
	BlobRangeGets           int64
	ChunkGets               int64
	TreeGets                int64
	PackGets                int64
	PackRangeGets           int64
	SearchPointerGets       int64
	SearchCommitProbeGets   int64
	SearchShardGets         int64
	ZeroOrTinyBlobRangeGets int64

	Keys map[string]int64
}

func (c r2OpCounts) ClassBReads() int64 {
	return c.GetFull + c.GetRange + c.Stat
}

func (c r2OpCounts) String() string {
	return fmt.Sprintf(
		"classB=%d (getFull=%d getRange=%d stat=%d) [blobs=%d blobRange=%d chunks=%d trees=%d packFull=%d packRange=%d searchPtr=%d searchCommitProbe=%d searchShard=%d zeroOrTinyRange=%d] classA(put=%d list=%d del=%d delBatch=%d)",
		c.ClassBReads(), c.GetFull, c.GetRange, c.Stat,
		c.BlobGets, c.BlobRangeGets, c.ChunkGets, c.TreeGets,
		c.PackGets, c.PackRangeGets,
		c.SearchPointerGets, c.SearchCommitProbeGets, c.SearchShardGets, c.ZeroOrTinyBlobRangeGets,
		c.Put, c.List, c.Delete, c.DeleteBatch,
	)
}

type r2StatReadCloser struct {
	*bytes.Reader
	info r2ObjectFileInfo
}

func (r *r2StatReadCloser) Close() error { return nil }

func (r *r2StatReadCloser) Stat() (fs.FileInfo, error) { return r.info, nil }

type r2ObjectFileInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (fi r2ObjectFileInfo) Name() string       { return fi.name }
func (fi r2ObjectFileInfo) Size() int64        { return fi.size }
func (fi r2ObjectFileInfo) Mode() fs.FileMode  { return 0o444 }
func (fi r2ObjectFileInfo) ModTime() time.Time { return fi.modTime }
func (fi r2ObjectFileInfo) IsDir() bool        { return false }
func (fi r2ObjectFileInfo) Sys() any           { return nil }

// countingBackingStore simulates Cloudflare R2 beneath the full server object
// store stack (RAM LRU -> SSD diskcache -> resilient/packed -> backing store),
// counting every Class B read (full Get, ranged Get, Stat/Head) and Class A op
// (Put, ListObjects, Delete, DeleteBatch, Copy).
type countingBackingStore struct {
	mu      sync.RWMutex
	objects map[string]r2StoredObject
	now     func() time.Time
	counts  r2OpCounts
}

var (
	_ objectstore.Store          = (*countingBackingStore)(nil)
	_ storage.ObjectLister       = (*countingBackingStore)(nil)
	_ storage.ObjectBatchDeleter = (*countingBackingStore)(nil)
)

func newCountingBackingStore(nowFn func() time.Time) *countingBackingStore {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &countingBackingStore{
		objects: make(map[string]r2StoredObject),
		now:     nowFn,
		counts:  r2OpCounts{Keys: make(map[string]int64)},
	}
}

func (s *countingBackingStore) Reset() {
	s.mu.Lock()
	s.counts = r2OpCounts{Keys: make(map[string]int64)}
	s.mu.Unlock()
}

func (s *countingBackingStore) Snapshot() r2OpCounts {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.counts
	cp.Keys = make(map[string]int64, len(s.counts.Keys))
	for k, v := range s.counts.Keys {
		cp.Keys[k] = v
	}
	return cp
}

func (s *countingBackingStore) Has(key string) bool {
	s.mu.RLock()
	_, ok := s.objects[key]
	s.mu.RUnlock()
	return ok
}

func (s *countingBackingStore) PutWithTime(key string, data []byte, modTime time.Time) {
	s.mu.Lock()
	s.objects[key] = r2StoredObject{
		data:    append([]byte(nil), data...),
		modTime: modTime.UTC(),
	}
	s.mu.Unlock()
}

func (s *countingBackingStore) SetAllModTimes(modTime time.Time) {
	s.mu.Lock()
	for k, obj := range s.objects {
		obj.modTime = modTime.UTC()
		s.objects[k] = obj
	}
	s.mu.Unlock()
}

func (s *countingBackingStore) Put(ctx context.Context, key string, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.counts.Put++
	s.objects[key] = r2StoredObject{
		data:    data,
		modTime: s.now().UTC(),
	}
	s.mu.Unlock()
	return nil
}

func (s *countingBackingStore) recordGetLocked(key string, isRange bool, objSize int64, exists bool) {
	if isRange {
		s.counts.GetRange++
	} else {
		s.counts.GetFull++
	}
	s.counts.Keys[key]++
	switch {
	case strings.HasPrefix(key, "blobs/chunks/"):
		s.counts.ChunkGets++
	case strings.HasPrefix(key, "blobs/"):
		s.counts.BlobGets++
		if isRange {
			s.counts.BlobRangeGets++
			if exists && objSize < 17 {
				s.counts.ZeroOrTinyBlobRangeGets++
			}
		}
	case strings.HasPrefix(key, "trees/"):
		s.counts.TreeGets++
	case strings.HasPrefix(key, "packs/"):
		if isRange {
			s.counts.PackRangeGets++
		} else {
			s.counts.PackGets++
		}
	case strings.HasPrefix(key, "search/"):
		switch {
		case key == searchshard.LatestHeadKey || strings.HasSuffix(key, "/latest.json"):
			s.counts.SearchPointerGets++
		case strings.Contains(key, "/commits/"):
			s.counts.SearchCommitProbeGets++
		default:
			s.counts.SearchShardGets++
		}
	}
}

func (s *countingBackingStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d length=%d", offset, length)
	}
	isRange := offset > 0 || length > 0

	s.mu.Lock()
	obj, ok := s.objects[key]
	s.recordGetLocked(key, isRange, int64(len(obj.data)), ok)
	s.mu.Unlock()

	if !ok {
		return nil, r2NotFoundErr{key: key}
	}
	// Mirror Cloudflare R2 / S3 HTTP 416 InvalidRange on ranged reads against
	// 0-byte objects so any regression back to probing 0-byte blobs is caught.
	if isRange && len(obj.data) == 0 {
		return nil, fmt.Errorf("operation error S3: GetObject, StatusCode: 416, InvalidRange: %s", key)
	}
	if !isRange {
		cp := append([]byte(nil), obj.data...)
		return &r2StatReadCloser{
			Reader: bytes.NewReader(cp),
			info: r2ObjectFileInfo{
				name:    path.Base(key),
				size:    int64(len(cp)),
				modTime: obj.modTime,
			},
		}, nil
	}
	if offset >= int64(len(obj.data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(obj.data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	cp := append([]byte(nil), obj.data[offset:end]...)
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (s *countingBackingStore) Stat(ctx context.Context, key string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.counts.Stat++
	s.counts.Keys["STAT:"+key]++
	obj, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return 0, r2NotFoundErr{key: key}
	}
	return int64(len(obj.data)), nil
}

func (s *countingBackingStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.counts.Delete++
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

func (s *countingBackingStore) DeleteBatch(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.counts.DeleteBatch++
	for _, k := range keys {
		delete(s.objects, k)
	}
	s.mu.Unlock()
	return nil
}

func (s *countingBackingStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.counts.List++
	out := make([]storage.ObjectInfo, 0, len(s.objects))
	for k, obj := range s.objects {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		out = append(out, storage.ObjectInfo{
			Key:          k,
			Size:         int64(len(obj.data)),
			LastModified: obj.modTime,
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *countingBackingStore) Copy(ctx context.Context, dstKey, srcKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts.Copy++
	src, ok := s.objects[srcKey]
	if !ok {
		return r2NotFoundErr{key: srcKey}
	}
	s.objects[dstKey] = r2StoredObject{
		data:    append([]byte(nil), src.data...),
		modTime: s.now().UTC(),
	}
	return nil
}

// budgetPackedIndex mirrors postgres.PackedObjectStore semantics in memory for
// packed.Store, resilient.Store, and pack compaction.
type budgetPackedIndex struct {
	mu      sync.RWMutex
	entries map[string]packed.Location
}

var (
	_ packed.Index                      = (*budgetPackedIndex)(nil)
	_ packed.BatchIndex                 = (*budgetPackedIndex)(nil)
	_ packed.CompactIndex               = (*budgetPackedIndex)(nil)
	_ resilient.PrimaryLookupIndex      = (*budgetPackedIndex)(nil)
	_ resilient.PrimaryBatchLookupIndex = (*budgetPackedIndex)(nil)
)

func newBudgetPackedIndex() *budgetPackedIndex {
	return &budgetPackedIndex{entries: make(map[string]packed.Location)}
}

func (idx *budgetPackedIndex) Lookup(_ context.Context, key string) (packed.Location, bool, error) {
	idx.mu.RLock()
	loc, ok := idx.entries[key]
	idx.mu.RUnlock()
	return loc, ok, nil
}

func (idx *budgetPackedIndex) LookupPrimary(ctx context.Context, key string) (packed.Location, bool, error) {
	return idx.Lookup(ctx, key)
}

func (idx *budgetPackedIndex) LookupBatch(_ context.Context, keys []string) (map[string]packed.Location, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make(map[string]packed.Location, len(keys))
	for _, k := range keys {
		if loc, ok := idx.entries[k]; ok {
			out[k] = loc
		}
	}
	return out, nil
}

func (idx *budgetPackedIndex) LookupBatchPrimary(ctx context.Context, keys []string) (map[string]packed.Location, error) {
	return idx.LookupBatch(ctx, keys)
}

func (idx *budgetPackedIndex) RecordPack(_ context.Context, packKey string, entries []packed.IndexedEntry) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, e := range entries {
		if _, exists := idx.entries[e.ObjectKey]; exists {
			continue
		}
		idx.entries[e.ObjectKey] = packed.Location{
			PackKey:   packKey,
			Offset:    e.Offset,
			Length:    e.Length,
			Codec:     e.Codec,
			RawLength: e.RawLength,
		}
	}
	return nil
}

func (idx *budgetPackedIndex) DeleteKey(_ context.Context, objectKey string) error {
	idx.mu.Lock()
	delete(idx.entries, objectKey)
	idx.mu.Unlock()
	return nil
}

func (idx *budgetPackedIndex) ListPacks(_ context.Context) ([]string, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	seen := make(map[string]struct{})
	for _, loc := range idx.entries {
		seen[loc.PackKey] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for pk := range seen {
		out = append(out, pk)
	}
	sort.Strings(out)
	return out, nil
}

func (idx *budgetPackedIndex) ListPackEntries(_ context.Context, packKey string) ([]packed.IndexedEntry, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var out []packed.IndexedEntry
	for k, loc := range idx.entries {
		if loc.PackKey == packKey {
			out = append(out, packed.IndexedEntry{
				ObjectKey: k,
				Offset:    loc.Offset,
				Length:    loc.Length,
				Codec:     loc.Codec,
				RawLength: loc.RawLength,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ObjectKey < out[j].ObjectKey })
	return out, nil
}

func (idx *budgetPackedIndex) ReplacePack(_ context.Context, oldPackKey, newPackKey string, entries []packed.IndexedEntry) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	updated := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		cur, ok := idx.entries[e.ObjectKey]
		if ok && (oldPackKey == "" || cur.PackKey == oldPackKey) {
			idx.entries[e.ObjectKey] = packed.Location{
				PackKey:   newPackKey,
				Offset:    e.Offset,
				Length:    e.Length,
				Codec:     e.Codec,
				RawLength: e.RawLength,
			}
			updated[e.ObjectKey] = struct{}{}
		}
	}
	if oldPackKey != "" && oldPackKey != newPackKey {
		for k, loc := range idx.entries {
			if loc.PackKey == oldPackKey {
				if _, kept := updated[k]; !kept {
					delete(idx.entries, k)
				}
			}
		}
	}
	return nil
}

// treeBackedCommitStore maps memory.RepositoryStore commit IDs to real
// treestore.Store root tree IDs stored in the server object store stack, so
// searchshard exercises real Merkle tree diffs and tree reads.
type treeBackedCommitStore struct {
	repo storage.RepositoryStore

	mu          sync.RWMutex
	rootTrees   map[string]string
	parentLinks map[string][]string
}

func newTreeBackedCommitStore(repo storage.RepositoryStore) *treeBackedCommitStore {
	return &treeBackedCommitStore{
		repo:        repo,
		rootTrees:   make(map[string]string),
		parentLinks: make(map[string][]string),
	}
}

func (s *treeBackedCommitStore) record(commitID string, parentIDs []string, rootTreeID string) {
	s.mu.Lock()
	s.rootTrees[commitID] = rootTreeID
	s.parentLinks[commitID] = append([]string(nil), parentIDs...)
	s.mu.Unlock()
}

func (s *treeBackedCommitStore) rootTree(commitID string) string {
	s.mu.RLock()
	rt := s.rootTrees[commitID]
	s.mu.RUnlock()
	return rt
}

func (s *treeBackedCommitStore) GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error) {
	c, err := s.repo.GetCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	rt, hasRT := s.rootTrees[commitID]
	parents, hasParents := s.parentLinks[commitID]
	s.mu.RUnlock()
	cp := proto.Clone(c).(*corev1.Commit)
	if hasRT {
		cp.RootTreeId = rt
	}
	if hasParents {
		cp.ParentIds = append([]string(nil), parents...)
	}
	return cp, nil
}

// r2BudgetSlot represents one server process / blue-green slot wired with the
// exact production objectstore stack from server/infra.go and server/server.go:
// RAM LRU -> SSD diskcache -> resilient/packed -> countingBackingStore.
type r2BudgetSlot struct {
	nodeID        string
	uncachedStore service.ObjectStore
	diskCache     service.ObjectStore
	ramStore      service.ObjectStore
	treeStore     *treestore.Store
	searchSvc     *searchshard.Service
	handlers      *service.Handlers
	app           *App
}

func (s *r2BudgetSlot) Close() {
	if s != nil && s.searchSvc != nil {
		s.searchSvc.Close()
	}
}

type r2BudgetHarness struct {
	t            *testing.T
	now          time.Time
	nowMu        sync.Mutex
	diskCacheDir string
	backing      *countingBackingStore
	packedIdx    *budgetPackedIndex
	mem          *memory.Stores
	commits      *treeBackedCommitStore
	aliceCtx     context.Context
	sliceRef     *corev1.SliceRef
	targetRef    string
	headCommitID string
	slot         *r2BudgetSlot
}

func newR2BudgetHarness(t *testing.T) *r2BudgetHarness {
	t.Helper()
	ctx := context.Background()
	h := &r2BudgetHarness{
		t:            t,
		now:          time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		diskCacheDir: t.TempDir(),
		packedIdx:    newBudgetPackedIndex(),
		mem:          memory.New(),
	}
	h.backing = newCountingBackingStore(h.clock)
	h.mem.SetPerAccountRefs(true)
	h.commits = newTreeBackedCommitStore(h.mem.Repository)

	subjectID, err := h.mem.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "alice_budget_ext", "alice@acme.test")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := h.mem.Auth.ChooseUsername(ctx, subjectID, "alice"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	h.mem.AddAccount(subjectID, "acme")
	targetRef, baseCommitID, err := h.mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	h.targetRef = targetRef
	h.headCommitID = baseCommitID
	h.commits.record(baseCommitID, nil, treestore.EmptyRootID())
	h.aliceCtx = authctx.WithSubjectID(ctx, subjectID)
	h.sliceRef = &corev1.SliceRef{Account: "acme", Slice: "app"}

	h.slot = h.newSlot("vm-slot-blue")
	t.Cleanup(func() { h.slot.Close() })

	if _, err := h.slot.handlers.Slice.CreateSlice(h.aliceCtx, &corev1.CreateSliceRequest{
		Ref:           h.sliceRef,
		Visibility:    "private",
		IncludedPaths: []string{"/acme/app"},
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}
	return h
}

func (h *r2BudgetHarness) clock() time.Time {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	return h.now
}

func (h *r2BudgetHarness) advanceClock(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

// newSlot constructs a fresh server objectstore + service + searchshard stack
// with a cold RAM LRU backed by the shared SSD diskcache directory and backing
// R2 store (matching server/infra.go and server/server.go).
func (h *r2BudgetHarness) newSlot(nodeID string) *r2BudgetSlot {
	return h.newSlotWithDiskDir(nodeID, h.diskCacheDir)
}

func (h *r2BudgetHarness) newSlotWithDiskDir(nodeID, diskDir string) *r2BudgetSlot {
	h.t.Helper()

	packBase := resilient.WrapPackReadBuffer(h.backing)
	packedStore := packed.NewWithOptions(packBase, h.packedIdx, packed.Options{
		LocCacheSize: 8192,
	})
	uncachedStore := resilient.Wrap(packedStore, h.backing, h.packedIdx)
	diskStore := diskcache.New(uncachedStore, diskDir, 64<<20, diskcache.DefaultMaxObjectBytes)
	ramStore := cache.New(diskStore, 32<<20, 4<<20)
	treeStore := treestore.NewWithOptions(ramStore, treestore.Options{
		TreeFormat: treestore.TreeFormatAuto,
	})

	searchSvc, err := searchshard.NewService(searchshard.ServiceConfig{
		Objects:              ramStore,
		PointerObjects:       h.backing,
		BulkObjects:          diskStore,
		Commits:              h.commits,
		Trees:                treeStore,
		CompactMinInterval:   searchshard.DefaultCompactMinInterval,
		CompactMaxDeltaFiles: searchshard.DefaultCompactMaxDeltaFiles,
		Leases:               h.mem.Coordinator,
		NodeID:               nodeID,
		Now:                  h.clock,
		BuildOptions: searchshard.BuildOptions{
			TargetShardBytes: 4 << 20,
			MaxFilesPerShard: 8192,
		},
	})
	if err != nil {
		h.t.Fatalf("searchshard.NewService(%s): %v", nodeID, err)
	}

	tracker, _ := analytics.New("", "", "")
	handlers := service.New(service.Stores{
		Auth:       h.mem.Auth,
		Blobs:      h.mem.Blobs,
		Changesets: h.mem.Changesets,
		Repository: h.mem.Repository,
		Slices:     h.mem.Slices,
		Runners:    h.mem.Runners,
		Workflows:  h.mem.Workflows,
		Caches:     h.mem.Caches,
	}, ramStore, tracker, service.Options{
		LeaseCoordinator: h.mem.Coordinator,
		NodeID:           nodeID,
		SearchIndex:      searchSvc,
	})

	app := &App{
		nodeID: nodeID,
		infra: &infra{
			db:                    budgetGCBackend{packedIdx: h.packedIdx, coord: h.mem.Coordinator, caches: h.mem.Caches},
			rawObjectStore:        h.backing,
			uncachedObjectStore:   uncachedStore,
			diskCachedObjectStore: diskStore,
			objectStore:           ramStore,
			treeStore:             treeStore,
		},
		searchSvc: searchSvc,
		handlers:  handlers,
	}

	return &r2BudgetSlot{
		nodeID:        nodeID,
		uncachedStore: uncachedStore,
		diskCache:     diskStore,
		ramStore:      ramStore,
		treeStore:     treeStore,
		searchSvc:     searchSvc,
		handlers:      handlers,
		app:           app,
	}
}

type budgetGCBackend struct {
	storage.Backend
	packedIdx packed.Index
	coord     storage.LeaseCoordinator
	caches    storage.CacheStore
}

func (b budgetGCBackend) PackedObjects() packed.Index           { return b.packedIdx }
func (b budgetGCBackend) Coordinator() storage.LeaseCoordinator { return b.coord }
func (b budgetGCBackend) Caches() storage.CacheStore            { return b.caches }

type seededRepoFile struct {
	Path        string
	Data        []byte
	BlobID      string
	ContentHash string
}

// seedRealisticRepo seeds 160 files across 8 folders (10 zero-byte files,
// 10 tiny <17B files, 110 small source files, and 30 multi-KB files) through
// the real BlobService + ChangesetService + treestore stack.
func (h *r2BudgetHarness) seedRealisticRepo(ctx context.Context) []seededRepoFile {
	h.t.Helper()

	folders := []string{
		"/acme/app/cmd",
		"/acme/app/pkg/auth",
		"/acme/app/pkg/billing",
		"/acme/app/pkg/cache",
		"/acme/app/pkg/diff",
		"/acme/app/pkg/search",
		"/acme/app/pkg/storage",
		"/acme/app/docs",
	}

	files := make([]seededRepoFile, 0, 160)
	// 10 zero-byte files.
	for i := 0; i < 10; i++ {
		dir := folders[i%len(folders)]
		files = append(files, seededRepoFile{
			Path: fmt.Sprintf("%s/empty_%02d.keep", dir, i),
			Data: []byte{},
		})
	}
	// 10 tiny (<17 byte) text files.
	for i := 0; i < 10; i++ {
		dir := folders[i%len(folders)]
		files = append(files, seededRepoFile{
			Path: fmt.Sprintf("%s/tiny_%02d.txt", dir, i),
			Data: []byte(fmt.Sprintf("tiny_%02d\n", i)),
		})
	}
	// 110 small Go source files (~200-350 bytes each).
	for i := 0; i < 110; i++ {
		dir := folders[i%len(folders)]
		body := fmt.Sprintf(
			"package mod%02d\n\n// SeedFile_%03d provides budget regression fixtures.\nfunc SeedHandler_%03d(input string) string {\n\treturn \"seed_baseline_token_%03d:\" + input\n}\n",
			i%len(folders), i, i, i,
		)
		files = append(files, seededRepoFile{
			Path: fmt.Sprintf("%s/file_%03d.go", dir, i),
			Data: []byte(body),
		})
	}
	// 30 multi-KB files (~6 KiB each).
	for i := 0; i < 30; i++ {
		dir := folders[i%len(folders)]
		var b strings.Builder
		fmt.Fprintf(&b, "package large%02d\n\n// LargeFixture_%02d exercises multi-KB blob caching.\n", i%len(folders), i)
		for line := 0; line < 80; line++ {
			fmt.Fprintf(&b, "const LargeFixtureLine_%02d_%03d = \"multi_kb_payload_%02d_%03d_abcdefghijklmnopqrstuvwxyz\"\n", i, line, i, line)
		}
		files = append(files, seededRepoFile{
			Path: fmt.Sprintf("%s/large_%02d.go", dir, i),
			Data: []byte(b.String()),
		})
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	uploadEntries := make([]*corev1.UploadBlobsEntry, len(files))
	for i := range files {
		uploadEntries[i] = &corev1.UploadBlobsEntry{
			ContentHash: objectid.RawContentHash(files[i].Data),
			Data:        files[i].Data,
		}
	}
	upResp, err := h.slot.handlers.Blob.UploadBlobs(h.aliceCtx, &corev1.UploadBlobsRequest{
		Slice: h.sliceRef,
		Blobs: uploadEntries,
	})
	if err != nil {
		h.t.Fatalf("UploadBlobs seed: %v", err)
	}
	if len(upResp.GetBlobs()) != len(files) {
		h.t.Fatalf("UploadBlobs returned %d blobs, want %d", len(upResp.GetBlobs()), len(files))
	}

	csEdits := make([]*corev1.FileEdit, len(files))
	tsEdits := make([]treestore.FileEdit, len(files))
	for i, resp := range upResp.GetBlobs() {
		files[i].BlobID = resp.GetBlobId()
		files[i].ContentHash = resp.GetContentHash()
		csEdits[i] = &corev1.FileEdit{
			Path:        files[i].Path,
			Op:          "upsert",
			BlobId:      resp.GetBlobId(),
			ContentHash: resp.GetContentHash(),
			Mode:        0o100644,
		}
		tsEdits[i] = treestore.FileEdit{
			Op:   "upsert",
			Path: files[i].Path,
			File: &treestore.FileEntry{
				Path:        files[i].Path,
				BlobID:      resp.GetBlobId(),
				ContentHash: resp.GetContentHash(),
				Mode:        0o100644,
				Size:        int64(len(files[i].Data)),
			},
		}
	}

	h.landPreparedEdits(ctx, h.slot, "Seed realistic 160-file repo", csEdits, tsEdits)
	return files
}

// landFileEdits uploads modified file contents via BlobService, creates +
// updates + submits a changeset via ChangesetService, and updates treestore.
func (h *r2BudgetHarness) landFileEdits(ctx context.Context, slot *r2BudgetSlot, title string, edits map[string][]byte) string {
	h.t.Helper()

	pathsSorted := make([]string, 0, len(edits))
	for p := range edits {
		pathsSorted = append(pathsSorted, p)
	}
	sort.Strings(pathsSorted)

	csEdits := make([]*corev1.FileEdit, 0, len(pathsSorted))
	tsEdits := make([]treestore.FileEdit, 0, len(pathsSorted))
	for _, p := range pathsSorted {
		raw := edits[p]
		up, err := slot.handlers.Blob.UploadBlob(h.aliceCtx, &corev1.UploadBlobRequest{
			Slice:       h.sliceRef,
			ContentHash: objectid.RawContentHash(raw),
			Data:        raw,
		})
		if err != nil {
			h.t.Fatalf("UploadBlob(%s): %v", p, err)
		}
		csEdits = append(csEdits, &corev1.FileEdit{
			Path:        p,
			Op:          "upsert",
			BlobId:      up.GetBlobId(),
			ContentHash: up.GetContentHash(),
			Mode:        0o100644,
		})
		tsEdits = append(tsEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{
				Path:        p,
				BlobID:      up.GetBlobId(),
				ContentHash: up.GetContentHash(),
				Mode:        0o100644,
				Size:        int64(len(raw)),
			},
		})
	}
	return h.landPreparedEdits(ctx, slot, title, csEdits, tsEdits)
}

func (h *r2BudgetHarness) landPreparedEdits(ctx context.Context, slot *r2BudgetSlot, title string, csEdits []*corev1.FileEdit, tsEdits []treestore.FileEdit) string {
	h.t.Helper()
	prevCommitID := h.headCommitID
	prevRootTreeID := h.commits.rootTree(prevCommitID)

	cs, err := slot.handlers.Changeset.CreateChangeset(h.aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: h.sliceRef,
		TargetRef:      h.targetRef,
		BaseCommitId:   prevCommitID,
		Title:          title,
	})
	if err != nil {
		h.t.Fatalf("CreateChangeset(%s): %v", title, err)
	}
	ps, err := slot.handlers.Changeset.UpdateChangeset(h.aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: cs.GetCurrentPatchsetId(),
		BaseCommitId:              prevCommitID,
		FileEdits:                 csEdits,
	})
	if err != nil {
		h.t.Fatalf("UpdateChangeset(%s): %v", title, err)
	}
	sub, err := slot.handlers.Changeset.SubmitChangeset(h.aliceCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	})
	if err != nil {
		h.t.Fatalf("SubmitChangeset(%s): %v", title, err)
	}
	commitID := sub.GetCommitId()
	if commitID == "" {
		if _, err := h.mem.Changesets.PublishPendingForRef(ctx, h.targetRef, 16); err != nil {
			h.t.Fatalf("PublishPendingForRef(%s): %v", title, err)
		}
		ref, err := h.mem.Repository.GetRef(ctx, h.targetRef)
		if err != nil {
			h.t.Fatalf("GetRef(%s): %v", h.targetRef, err)
		}
		commitID = ref.GetCommitId()
	}

	newRootTreeID, err := slot.treeStore.ApplyEdits(ctx, prevRootTreeID, tsEdits)
	if err != nil {
		h.t.Fatalf("treeStore.ApplyEdits(%s): %v", title, err)
	}
	h.commits.record(commitID, []string{prevCommitID}, newRootTreeID)
	h.headCommitID = commitID
	return commitID
}

// hydrateAllFiles reads all seeded files through ReadBlobs, ReadFiles,
// ReadTrees, and a full treestore WalkFiles pass, verifying byte parity.
func (h *r2BudgetHarness) hydrateAllFiles(ctx context.Context, slot *r2BudgetSlot, files []seededRepoFile) {
	h.t.Helper()

	uniqueHashes := make([]string, 0, len(files))
	seenHash := make(map[string]struct{}, len(files))
	expectedByHash := make(map[string][]byte, len(files))
	allPaths := make([]string, len(files))
	expectedByPath := make(map[string][]byte, len(files))
	for i, f := range files {
		allPaths[i] = f.Path
		expectedByPath[f.Path] = f.Data
		if _, dup := seenHash[f.ContentHash]; !dup {
			seenHash[f.ContentHash] = struct{}{}
			uniqueHashes = append(uniqueHashes, f.ContentHash)
			expectedByHash[f.ContentHash] = f.Data
		}
	}

	// 1. BlobService.ReadBlobs (batch blob hydration).
	blobsResp, err := slot.handlers.Blob.ReadBlobs(h.aliceCtx, &corev1.ReadBlobsRequest{
		Slice:         h.sliceRef,
		ContentHashes: uniqueHashes,
	})
	if err != nil {
		h.t.Fatalf("ReadBlobs: %v", err)
	}
	if len(blobsResp.GetMissingHashes()) != 0 {
		h.t.Fatalf("ReadBlobs missing hashes: %v", blobsResp.GetMissingHashes())
	}
	if len(blobsResp.GetBlobs()) != len(uniqueHashes) {
		h.t.Fatalf("ReadBlobs count = %d, want %d", len(blobsResp.GetBlobs()), len(uniqueHashes))
	}
	for _, b := range blobsResp.GetBlobs() {
		if !bytes.Equal(b.GetData(), expectedByHash[b.GetContentHash()]) {
			h.t.Fatalf("ReadBlobs payload mismatch for %s", b.GetContentHash())
		}
	}

	// 2. RepositoryService.ReadFiles (checkout path hydration).
	filesResp, err := slot.handlers.Repository.ReadFiles(h.aliceCtx, &corev1.ReadFilesRequest{
		Slice:    h.sliceRef,
		CommitId: h.headCommitID,
		Paths:    allPaths,
	})
	if err != nil {
		h.t.Fatalf("ReadFiles: %v", err)
	}
	if len(filesResp.GetFiles()) != len(files) {
		h.t.Fatalf("ReadFiles count = %d, want %d", len(filesResp.GetFiles()), len(files))
	}
	for _, fe := range filesResp.GetFiles() {
		if !bytes.Equal(fe.GetData(), expectedByPath[fe.GetPath()]) {
			h.t.Fatalf("ReadFiles payload mismatch for %s", fe.GetPath())
		}
	}

	// 3. RepositoryService.ReadTrees + treestore.WalkFiles (archive/checkout tree walk).
	treesResp, err := slot.handlers.Repository.ReadTrees(h.aliceCtx, &corev1.ReadTreesRequest{
		Slice:    h.sliceRef,
		CommitId: h.headCommitID,
		Path:     "/acme/app",
		MaxDepth: 8,
	})
	if err != nil {
		h.t.Fatalf("ReadTrees: %v", err)
	}
	if len(treesResp.GetTrees()) == 0 {
		h.t.Fatalf("ReadTrees returned 0 trees")
	}

	walkedCount := 0
	rootTreeID := h.commits.rootTree(h.headCommitID)
	var walkDir func(dirPath string) error
	walkDir = func(dirPath string) error {
		entries, err := slot.treeStore.ListDirectory(ctx, rootTreeID, dirPath)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Kind == "directory" {
				if err := walkDir(entry.Path); err != nil {
					return err
				}
				continue
			}
			rc, err := slot.ramStore.Get(ctx, objectstore.BlobKey(entry.ContentHash), 0, 0)
			if err != nil {
				return err
			}
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				return err
			}
			if !bytes.Equal(got, expectedByPath[entry.Path]) {
				return fmt.Errorf("archive walk payload mismatch for %s", entry.Path)
			}
			walkedCount++
		}
		return nil
	}
	if err := walkDir("/acme/app"); err != nil {
		h.t.Fatalf("treestore archive walk: %v", err)
	}
	if walkedCount != len(files) {
		h.t.Fatalf("treestore archive walk visited %d files, want %d", walkedCount, len(files))
	}
}
