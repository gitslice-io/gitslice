package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/cache"
)

type probeCountingStore struct {
	*listingFakeObjectStore

	mu        sync.Mutex
	fullGets  map[string]int
	rangeGets map[string]int
}

func newProbeCountingStore() *probeCountingStore {
	return &probeCountingStore{
		listingFakeObjectStore: &listingFakeObjectStore{fakeObjectStore: newFakeObjectStore()},
		fullGets:               make(map[string]int),
		rangeGets:              make(map[string]int),
	}
}

func (s *probeCountingStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	if offset == 0 && length == 0 {
		s.fullGets[key]++
	} else {
		s.rangeGets[key]++
	}
	s.mu.Unlock()
	return s.listingFakeObjectStore.Get(ctx, key, offset, length)
}

func (s *probeCountingStore) counts(key string) (full, ranged int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fullGets[key], s.rangeGets[key]
}

func (s *probeCountingStore) resetCounts() {
	s.mu.Lock()
	s.fullGets = make(map[string]int)
	s.rangeGets = make(map[string]int)
	s.mu.Unlock()
}

type cachedListingStore struct {
	objectstore.Store
	lister ObjectLister
}

func (c *cachedListingStore) ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	return c.lister.ListObjects(ctx, prefix)
}

func TestCollectLiveCDCChunkKeysSkipsZeroAndTinyBlobsAndUsesCachedFullRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	makeHash := func(id int) string {
		return fmt.Sprintf("sha256:%064x", id)
	}

	emptyHash := makeHash(1)
	tinyHash := makeHash(2)
	normalSmallHash := makeHash(3)
	largeRawHash := makeHash(4)
	manifestHash := makeHash(5)
	liveChunkHash := makeHash(101)
	orphanChunkHash := makeHash(102)

	manifest, err := cdc.NewManifest(manifestHash, []cdc.ChunkRef{
		{Hash: liveChunkHash, Size: 16},
	})
	if err != nil {
		t.Fatalf("cdc.NewManifest: %v", err)
	}
	manifestBytes, err := manifest.EncodeBinary()
	if err != nil {
		t.Fatalf("EncodeBinary: %v", err)
	}

	backing := newProbeCountingStore()
	backing.putWithTime(objectstore.BlobKey(emptyHash), []byte{}, oldTime)
	backing.putWithTime(objectstore.BlobKey(tinyHash), []byte("tiny-10b!"), oldTime) // 9 bytes < 17
	backing.putWithTime(objectstore.BlobKey(normalSmallHash), make([]byte, 1024), oldTime)
	backing.putWithTime(objectstore.BlobKey(largeRawHash), make([]byte, 128<<10), oldTime) // 128 KiB > 64 KiB
	backing.putWithTime(objectstore.BlobKey(manifestHash), manifestBytes, oldTime)
	backing.putWithTime(objectstore.ChunkKey(liveChunkHash), []byte("0123456789abcdef"), oldTime)
	backing.putWithTime(objectstore.ChunkKey(orphanChunkHash), []byte("orphan-chunk-123"), oldTime)

	cachedObjs := &cachedListingStore{
		Store:  cache.New(backing, 16<<20, 4<<20),
		lister: backing,
	}

	src := newFakeGCSource()
	src.roots = ObjectGCRoots{
		ContentHashes: []string{emptyHash, tinyHash, normalSmallHash, largeRawHash, manifestHash},
	}

	// Pass 1: cold cache.
	stats, err := RunObjectGC(ctx, src, cachedObjs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC pass 1: %v", err)
	}
	if stats.ReclaimedObjects != 1 {
		t.Fatalf("pass 1 ReclaimedObjects = %d, want 1 (orphan chunk)", stats.ReclaimedObjects)
	}
	if _, err := backing.Get(ctx, objectstore.ChunkKey(liveChunkHash), 0, 0); err != nil {
		t.Fatalf("live chunk must be preserved: %v", err)
	}
	if _, err := backing.Get(ctx, objectstore.ChunkKey(orphanChunkHash), 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphan chunk must be swept, err=%v", err)
	}

	// Verify exact Get counts from pass 1 (ignore the two verification Gets on chunks above).
	if full, ranged := backing.counts(objectstore.BlobKey(emptyHash)); full != 0 || ranged != 0 {
		t.Fatalf("0-byte blob must incur 0 Gets (no 416!), got full=%d ranged=%d", full, ranged)
	}
	if full, ranged := backing.counts(objectstore.BlobKey(tinyHash)); full != 0 || ranged != 0 {
		t.Fatalf("tiny (<17B) blob must incur 0 Gets, got full=%d ranged=%d", full, ranged)
	}
	if full, ranged := backing.counts(objectstore.BlobKey(manifestHash)); full != 1 || ranged != 0 {
		t.Fatalf("small CDC manifest must incur exactly 1 full Get (no 2nd Get!), got full=%d ranged=%d", full, ranged)
	}
	if full, ranged := backing.counts(objectstore.BlobKey(normalSmallHash)); full != 1 || ranged != 0 {
		t.Fatalf("normal small blob must use 1 full cached Get, got full=%d ranged=%d", full, ranged)
	}
	if full, ranged := backing.counts(objectstore.BlobKey(largeRawHash)); full != 0 || ranged != 1 {
		t.Fatalf("large (>64KiB) raw blob must use 1 ranged 64-byte probe, got full=%d ranged=%d", full, ranged)
	}

	// Pass 2: plant a second orphan chunk and run GC again over the warm cache!
	orphanChunkHash2 := makeHash(103)
	backing.putWithTime(objectstore.ChunkKey(orphanChunkHash2), []byte("orphan-chunk-456"), oldTime)
	backing.resetCounts()

	stats2, err := RunObjectGC(ctx, src, cachedObjs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC pass 2: %v", err)
	}
	if stats2.ReclaimedObjects != 1 {
		t.Fatalf("pass 2 ReclaimedObjects = %d, want 1", stats2.ReclaimedObjects)
	}
	// Small blobs and CDC manifest were cached by pass 1 -> 0 backing R2 reads in pass 2!
	for _, cachedHash := range []string{emptyHash, tinyHash, normalSmallHash, manifestHash} {
		if full, ranged := backing.counts(objectstore.BlobKey(cachedHash)); full != 0 || ranged != 0 {
			t.Fatalf("pass 2 expected 0 backing reads for %s, got full=%d ranged=%d", cachedHash, full, ranged)
		}
	}
}
