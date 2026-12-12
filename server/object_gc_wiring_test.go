package server

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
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
