package server

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/cache"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/internal/objectstore/resilient"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type cacheBackendStub struct {
	storage.Backend
	caches storage.CacheStore
}

func (s cacheBackendStub) Caches() storage.CacheStore { return s.caches }

func TestAppBuildObjectGCOptionsPreservesLiveWarmCacheAndSweepsExpired(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	now := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	putBlob := func(data []byte, createdAt time.Time) (blobID, hash, key string) {
		blobID = objectid.BlobID(data)
		hash = objectid.RawContentHash(data)
		key = objectstore.BlobKey(hash)
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		mem.SetBlobCreatedAt(blobID, createdAt)
		mem.SetObjectModTime(key, createdAt)
		return blobID, hash, key
	}

	// 1. Live warm build-cache snapshot backed by a SnapshotManifest blob.
	_, liveBlobHash, liveBlobKey := putBlob([]byte("live cache payload"), oldTime)
	liveManifest, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{{
			Path:        "pkg/mod.a",
			Kind:        cachecfg.SnapshotEntryFile,
			ContentHash: liveBlobHash,
			Mode:        0o644,
			Size:        int64(len("live cache payload")),
		}},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest live: %v", err)
	}
	_, liveManifestHash, liveManifestKey := putBlob(liveManifest, oldTime)
	if _, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		MountName:        "gocache",
		Key:              "go-linux-amd64-live",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       liveManifestHash,
		TotalBytes:       int64(len("live cache payload")),
		FileCount:        1,
		RetentionSeconds: 3600,
		MaxSnapshots:     10,
		Now:              now,
	}); err != nil {
		t.Fatalf("CommitCacheSnapshot live: %v", err)
	}

	// 2. Live warm build-cache snapshot backed by a Merkle tree root.
	treeBlobID, treeBlobHash, treeBlobKey := putBlob([]byte("live tree cache payload"), oldTime)
	liveTreeID := mem.PutTree([]storage.FileEntry{{
		Path:        "/cache/tree.o",
		BlobID:      treeBlobID,
		ContentHash: treeBlobHash,
		Mode:        0o644,
		Size:        int64(len("live tree cache payload")),
	}})
	if _, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		MountName:        "tree-cache",
		Key:              "tree-linux-amd64-live",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       liveTreeID,
		TotalBytes:       int64(len("live tree cache payload")),
		FileCount:        1,
		RetentionSeconds: 3600,
		MaxSnapshots:     10,
		Now:              now,
	}); err != nil {
		t.Fatalf("CommitCacheSnapshot live tree: %v", err)
	}

	// 3. Expired warm build-cache snapshot -> must be swept (manifest + blob).
	_, expBlobHash, expBlobKey := putBlob([]byte("expired cache payload"), oldTime)
	expManifest, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{{
			Path:        "pkg/old.a",
			Kind:        cachecfg.SnapshotEntryFile,
			ContentHash: expBlobHash,
			Mode:        0o644,
			Size:        int64(len("expired cache payload")),
		}},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest expired: %v", err)
	}
	_, expManifestHash, expManifestKey := putBlob(expManifest, oldTime)
	if _, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		MountName:        "gocache",
		Key:              "go-linux-amd64-expired",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       expManifestHash,
		TotalBytes:       int64(len("expired cache payload")),
		FileCount:        1,
		RetentionSeconds: 3600,
		MaxSnapshots:     10,
		Now:              oldTime,
	}); err != nil {
		t.Fatalf("CommitCacheSnapshot expired: %v", err)
	}

	app := &App{
		infra: &infra{
			db:          cacheBackendStub{caches: mem.Caches},
			objectStore: mem.Objects,
		},
	}
	opts := app.buildObjectGCOptions(objectGCConfig{
		enabled:     true,
		apply:       true,
		gracePeriod: time.Hour,
		batchSize:   10,
	}, func() time.Time { return now })
	if opts.ExtraRoots == nil {
		t.Fatalf("expected buildObjectGCOptions to wire ExtraRoots from CacheStore")
	}

	stats, err := mem.RunObjectGC(ctx, mem.Objects, opts)
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 2 {
		t.Fatalf("ReclaimedObjects = %d, want 2 (expired manifest + expired blob); stats=%+v", stats.ReclaimedObjects, stats)
	}
	for _, keep := range []string{liveManifestKey, liveBlobKey, treeBlobKey} {
		if _, err := mem.Objects.Get(ctx, keep, 0, 0); err != nil {
			t.Fatalf("expected live cache object %s preserved, err=%v", keep, err)
		}
	}
	for _, swept := range []string{expManifestKey, expBlobKey} {
		if _, err := mem.Objects.Get(ctx, swept, 0, 0); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("expected expired cache object %s swept, err=%v", swept, err)
		}
	}
}

type stubPackedIndex struct {
	deleted []string
}

func (s *stubPackedIndex) Lookup(context.Context, string) (packed.Location, bool, error) {
	return packed.Location{}, false, nil
}
func (s *stubPackedIndex) RecordPack(context.Context, string, []packed.IndexedEntry) error {
	return nil
}
func (s *stubPackedIndex) DeleteKey(_ context.Context, objectKey string) error {
	s.deleted = append(s.deleted, objectKey)
	return nil
}

type stubGCBackend struct {
	storage.Backend
	coord     storage.LeaseCoordinator
	packedIdx packed.Index
}

func (s stubGCBackend) Coordinator() storage.LeaseCoordinator { return s.coord }
func (s stubGCBackend) PackedObjects() packed.Index           { return s.packedIdx }

func TestAppGCObjectStoreUnwrapsRawListerAndBatchDeleter(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	packedIdx := &stubPackedIndex{}
	uncached := packed.New(mem.Objects, packedIdx)
	cached := cache.New(uncached, 1<<20, 64<<10)

	// Verify cache.New strips ObjectLister and ObjectBatchDeleter directly.
	if _, ok := cached.(storage.ObjectLister); ok {
		t.Fatalf("expected cache.Store not to implement ObjectLister directly")
	}
	if _, ok := cached.(storage.ObjectBatchDeleter); ok {
		t.Fatalf("expected cache.Store not to implement ObjectBatchDeleter directly")
	}

	app := &App{
		infra: &infra{
			db:                  stubGCBackend{packedIdx: packedIdx},
			rawObjectStore:      mem.Objects,
			uncachedObjectStore: uncached,
			objectStore:         cached,
		},
	}

	gcStore := app.gcObjectStore()
	lister, ok := gcStore.(storage.ObjectLister)
	if !ok {
		t.Fatalf("expected gcObjectStore to implement storage.ObjectLister")
	}
	deleter, ok := gcStore.(storage.ObjectBatchDeleter)
	if !ok {
		t.Fatalf("expected gcObjectStore to implement storage.ObjectBatchDeleter")
	}

	blobKey := objectstore.BlobKey("sha256:abcd0123")
	chunkKey := objectstore.ChunkKey("sha256:ef012345")
	if err := mem.Objects.Put(ctx, blobKey, bytes.NewReader([]byte("blob"))); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := mem.Objects.Put(ctx, chunkKey, bytes.NewReader([]byte("chunk"))); err != nil {
		t.Fatalf("Put chunk: %v", err)
	}

	listed, err := lister.ListObjects(ctx, "blobs/")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("ListObjects len = %d, want 2", len(listed))
	}

	if err := deleter.DeleteBatch(ctx, []string{blobKey, chunkKey}); err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}
	// Non-chunk blob key must also be deleted from packed index; chunk key skipped.
	if len(packedIdx.deleted) != 1 || packedIdx.deleted[0] != blobKey {
		t.Fatalf("packedIdx.deleted = %v, want [%s]", packedIdx.deleted, blobKey)
	}
	for _, k := range []string{blobKey, chunkKey} {
		if _, err := mem.Objects.Get(ctx, k, 0, 0); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("expected %s deleted via DeleteBatch, err=%v", k, err)
		}
	}
}

type fakePackCompactor struct {
	objectstore.Store
	calls    atomic.Int32
	lastOpts packed.CompactOptions
	err      error
	doneCh   chan struct{}
}

func (f *fakePackCompactor) CompactWithOptions(_ context.Context, _ func(string) bool, opts packed.CompactOptions) (packed.CompactStats, error) {
	f.lastOpts = opts
	if f.calls.Add(1) == 1 && f.doneCh != nil {
		close(f.doneCh)
	}
	if f.err != nil {
		return packed.CompactStats{}, f.err
	}
	return packed.CompactStats{PacksScanned: 2, PacksCompacted: 1, BytesReclaimed: 1024}, nil
}

func TestRunPackCompactionWiringAndConfig(t *testing.T) {
	// Default-on with opt-out via =0.
	t.Setenv("GITSLICE_PACK_COMPACT_ENABLED", "")
	t.Setenv("GITSLICE_OBJECT_GC_ENABLED", "")
	t.Setenv("GITSLICE_OBJECT_GC_APPLY", "")
	if defCfg := ConfigFromEnv(); !defCfg.Workers.PackCompactEnabled || defCfg.Workers.PackCompactDryRun {
		t.Fatalf("expected default PackCompactEnabled=true, PackCompactDryRun=false, got %+v", defCfg.Workers)
	}
	if defGC := loadObjectGCConfigFromEnv(); !defGC.enabled || !defGC.apply {
		t.Fatalf("expected default object GC enabled=true, apply=true, got %+v", defGC)
	}
	t.Setenv("GITSLICE_PACK_COMPACT_ENABLED", "0")
	t.Setenv("GITSLICE_OBJECT_GC_ENABLED", "0")
	t.Setenv("GITSLICE_OBJECT_GC_APPLY", "0")
	if offCfg := ConfigFromEnv(); offCfg.Workers.PackCompactEnabled {
		t.Fatalf("expected PackCompactEnabled=false when set to 0")
	}
	if offGC := loadObjectGCConfigFromEnv(); offGC.enabled || offGC.apply {
		t.Fatalf("expected object GC enabled=false, apply=false when set to 0, got %+v", offGC)
	}

	t.Setenv("GITSLICE_PACK_COMPACT_ENABLED", "1")
	t.Setenv("GITSLICE_PACK_COMPACT_DRY_RUN", "1")
	t.Setenv("GITSLICE_PACK_COMPACT_INTERVAL", "20ms")
	t.Setenv("GITSLICE_PACK_COMPACT_MIN_LIVE_RATIO", "0.35")

	cfg := ConfigFromEnv()
	if !cfg.Workers.PackCompactEnabled || !cfg.Workers.PackCompactDryRun {
		t.Fatalf("expected PackCompactEnabled and PackCompactDryRun true, got %+v", cfg.Workers)
	}
	if cfg.Workers.PackCompactInterval != 20*time.Millisecond {
		t.Fatalf("PackCompactInterval = %v, want 20ms", cfg.Workers.PackCompactInterval)
	}
	if cfg.Workers.PackCompactMinLiveRatio != 0.35 {
		t.Fatalf("PackCompactMinLiveRatio = %v, want 0.35", cfg.Workers.PackCompactMinLiveRatio)
	}

	mem := memory.New()
	compactor := &fakePackCompactor{
		Store:  mem.Objects,
		doneCh: make(chan struct{}),
	}
	app := &App{
		cfg:    cfg,
		nodeID: "node-1",
		infra: &infra{
			db:                  stubGCBackend{coord: mem.Coordinator},
			uncachedObjectStore: compactor,
			objectStore:         mem.Objects,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.runPackCompaction(ctx)
	}()

	select {
	case <-compactor.doneCh:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for runPackCompaction to invoke CompactWithOptions")
	}
	cancel()
	<-done

	if !compactor.lastOpts.DryRun || compactor.lastOpts.MinLiveRatio != 0.35 {
		t.Fatalf("unexpected CompactOptions: %+v", compactor.lastOpts)
	}

	// Verify ErrCompactionUnsupported exits the loop cleanly without waiting for ctx cancel.
	unsupportedCompactor := &fakePackCompactor{
		Store: mem.Objects,
		err:   packed.ErrCompactionUnsupported,
	}
	app2 := &App{
		cfg:    cfg,
		nodeID: "node-2",
		infra: &infra{
			db:                  stubGCBackend{coord: mem.Coordinator},
			uncachedObjectStore: unsupportedCompactor,
			objectStore:         mem.Objects,
		},
	}
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		app2.runPackCompaction(context.Background())
	}()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected runPackCompaction to exit cleanly on ErrCompactionUnsupported")
	}
	if unsupportedCompactor.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 call before exiting on ErrCompactionUnsupported, got %d", unsupportedCompactor.calls.Load())
	}
}

func TestAppResilientPackedStorePreservesCompactorAndGCWiring(t *testing.T) {
	mem := memory.New()
	packedIdx := &stubPackedIndex{}
	packedStore := packed.New(mem.Objects, packedIdx)
	uncached := resilient.Wrap(packedStore, mem.Objects, packedIdx)
	cached := cache.New(uncached, 1<<20, 64<<10)

	app := &App{
		infra: &infra{
			db:                  stubGCBackend{packedIdx: packedIdx},
			rawObjectStore:      mem.Objects,
			uncachedObjectStore: uncached,
			objectStore:         cached,
		},
	}

	if app.packCompactor() == nil {
		t.Fatalf("expected app.packCompactor() to remain non-nil when wrapped by resilient.Wrap")
	}
	if _, ok := uncached.(keyInvalidator); !ok {
		t.Fatalf("expected resilient.Wrap to implement keyInvalidator for GC batch deletes")
	}
	gcStore := app.gcObjectStore()
	if _, ok := gcStore.(storage.ObjectLister); !ok {
		t.Fatalf("expected gcObjectStore to preserve ObjectLister")
	}
	if _, ok := gcStore.(storage.ObjectBatchDeleter); !ok {
		t.Fatalf("expected gcObjectStore to preserve ObjectBatchDeleter")
	}
}
