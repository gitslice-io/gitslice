package resilient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"

	"gitslice.io/gitslice/core/objectstore/packed"
)

type countingRawStore struct {
	*memRawStore

	countMu   sync.Mutex
	fullGets  map[string]int
	rangeGets map[string]int
}

func newCountingRawStore() *countingRawStore {
	return &countingRawStore{
		memRawStore: newMemRawStore(),
		fullGets:    make(map[string]int),
		rangeGets:   make(map[string]int),
	}
}

func (c *countingRawStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	c.countMu.Lock()
	if offset == 0 && length == 0 {
		c.fullGets[key]++
	} else {
		c.rangeGets[key]++
	}
	c.countMu.Unlock()
	return c.memRawStore.Get(ctx, key, offset, length)
}

func (c *countingRawStore) counts(key string) (full, ranged int) {
	c.countMu.Lock()
	defer c.countMu.Unlock()
	return c.fullGets[key], c.rangeGets[key]
}

func TestCompactWithOptionsReadsCompactingPackInSingleGetObject(t *testing.T) {
	ctx := context.Background()
	raw := newCountingRawStore()
	idx := newMemPackedIndex()

	packBase := WrapPackReadBuffer(raw)
	packedStore := packed.NewWithOptions(packBase, idx, packed.Options{})
	store := Wrap(packedStore, raw, idx).(*Store)

	const (
		liveCount = 30
		deadCount = 50
	)
	packKey := "packs/trees/sparse_pack.pack"
	objs := make(map[string][]byte, liveCount+deadCount)
	liveKeys := make(map[string][]byte, liveCount)
	deadKeys := make([]string, 0, deadCount)

	for i := 0; i < liveCount; i++ {
		k := fmt.Sprintf("trees/sha256/live_%04d", i)
		v := []byte(fmt.Sprintf("live-tree-payload-%04d-%s", i, bytes.Repeat([]byte("L"), 256)))
		objs[k] = v
		liveKeys[k] = v
	}
	for i := 0; i < deadCount; i++ {
		k := fmt.Sprintf("trees/sha256/dead_%04d", i)
		v := []byte(fmt.Sprintf("dead-tree-payload-%04d-%s", i, bytes.Repeat([]byte("D"), 512)))
		objs[k] = v
		deadKeys = append(deadKeys, k)
	}

	if err := store.PutPack(ctx, packKey, objs); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	// Remove dead keys from index so pack live-byte ratio drops well below 0.50.
	for _, dk := range deadKeys {
		if err := idx.DeleteKey(ctx, dk); err != nil {
			t.Fatalf("DeleteKey(%s): %v", dk, err)
		}
	}

	// Reset counters before compaction.
	raw.countMu.Lock()
	raw.fullGets = make(map[string]int)
	raw.rangeGets = make(map[string]int)
	raw.countMu.Unlock()

	stats, err := store.CompactWithOptions(ctx, nil, packed.CompactOptions{
		MinLiveRatio: 0.50,
	})
	if err != nil {
		t.Fatalf("CompactWithOptions: %v", err)
	}
	if stats.PacksCompacted != 1 || stats.ObjectsKept != liveCount {
		t.Fatalf("unexpected compact stats: %+v", stats)
	}

	fullReads, rangeReads := raw.counts(packKey)
	if fullReads != 1 || rangeReads != 0 {
		t.Fatalf("expected compacting pack %s to be read in 1 full GetObject and 0 ranged GetObjects, got full=%d range=%d", packKey, fullReads, rangeReads)
	}

	// Verify old pack was deleted and every surviving live object reads back identically.
	raw.mu.RLock()
	_, oldStillPresent := raw.objects[packKey]
	raw.mu.RUnlock()
	if oldStillPresent {
		t.Fatalf("expected old pack %s to be deleted after compaction", packKey)
	}
	for k, want := range liveKeys {
		rc, err := store.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s) after compaction: %v", k, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("Read(%s): %v", k, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch for %s after compaction", k)
		}
	}
}

func TestPackReadBufferOversizedPackFallsBackToRangedReads(t *testing.T) {
	ctx := context.Background()
	raw := newCountingRawStore()
	packKey := "packs/trees/huge.pack"
	payload := bytes.Repeat([]byte("ABCDEFGH"), 64) // 512 bytes
	if err := raw.Put(ctx, packKey, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	wrapped := WrapPackReadBuffer(raw)
	// Tiny buffer cap (128 bytes) forces oversized fallback.
	buf := newPackReadBuffer(128)
	defer buf.clear()
	bctx := withPackReadBuffer(ctx, buf)

	// Full read streams cleanly despite exceeding maxBytes and marks pack oversized.
	rc, err := wrapped.Get(bctx, packKey, 0, 0)
	if err != nil {
		t.Fatalf("Get full: %v", err)
	}
	gotFull, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(gotFull, payload) {
		t.Fatalf("oversized full read mismatch: err=%v len=%d", err, len(gotFull))
	}

	// Subsequent ranged reads pass straight through to raw.
	rc2, err := wrapped.Get(bctx, packKey, 16, 8)
	if err != nil {
		t.Fatalf("Get range: %v", err)
	}
	gotRange, err := io.ReadAll(rc2)
	_ = rc2.Close()
	if err != nil || string(gotRange) != "ABCDEFGH" {
		t.Fatalf("oversized range read = %q (err=%v), want ABCDEFGH", gotRange, err)
	}
	full, ranged := raw.counts(packKey)
	if full != 1 || ranged != 1 {
		t.Fatalf("expected 1 full + 1 ranged read for oversized pack, got full=%d ranged=%d", full, ranged)
	}
}
