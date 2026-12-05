package packed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore/cache"
)

type memObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	gets    int
	putKeys []string
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{objects: map[string][]byte{}}
}

func (m *memObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.puts++
	m.putKeys = append(m.putKeys, key)
	m.mu.Unlock()
	return nil
}

func (m *memObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.gets++
	m.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(sliceRange(data, offset, length))), nil
}

func (m *memObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

type memIndex struct {
	mu           sync.Mutex
	entries      map[string]Location
	lookups      int
	batchLookups int
	lookupHook   func(ctx context.Context, key string)
}

func newMemIndex() *memIndex {
	return &memIndex{entries: map[string]Location{}}
}

func (m *memIndex) Lookup(ctx context.Context, objectKey string) (Location, bool, error) {
	if hook := m.lookupHook; hook != nil {
		hook(ctx, objectKey)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lookups++
	loc, ok := m.entries[objectKey]
	return loc, ok, nil
}

func (m *memIndex) LookupBatch(_ context.Context, keys []string) (map[string]Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batchLookups++
	out := make(map[string]Location, len(keys))
	for _, k := range keys {
		if loc, ok := m.entries[k]; ok {
			out[k] = loc
		}
	}
	return out, nil
}

func (m *memIndex) RecordPack(_ context.Context, packKey string, entries []IndexedEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range entries {
		if _, exists := m.entries[entry.ObjectKey]; !exists {
			m.entries[entry.ObjectKey] = Location{
				PackKey:   packKey,
				Offset:    entry.Offset,
				Length:    entry.Length,
				Codec:     entry.Codec,
				RawLength: entry.RawLength,
			}
		}
	}
	return nil
}

func (m *memIndex) DeleteKey(_ context.Context, objectKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, objectKey)
	return nil
}

func TestPutPackAndGetRoundTripZstdAndRaw(t *testing.T) {
	ctx := context.Background()
	base := newMemObjectStore()
	idx := newMemIndex()
	store := New(base, idx).(*Store)

	compressible := []byte(strings.Repeat("hello gitslice packed tree node\n", 100))
	tiny := []byte("small")
	empty := []byte{}

	objects := map[string][]byte{
		"trees/sha256:aaa": compressible,
		"blobs/sha256:bbb": tiny,
		"blobs/sha256:ccc": empty,
	}
	if err := store.PutPack(ctx, "packs/trees/p1.pack", objects); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	if base.puts != 1 {
		t.Fatalf("base puts = %d, want 1", base.puts)
	}
	if loc := idx.entries["trees/sha256:aaa"]; loc.Codec != CodecZstd || loc.Length >= int64(len(compressible)) {
		t.Fatalf("expected zstd compression for compressible object, got %+v", loc)
	}
	if loc := idx.entries["blobs/sha256:bbb"]; loc.Codec != CodecRaw {
		t.Fatalf("expected raw codec for tiny object, got %+v", loc)
	}

	// Read from a fresh Store with empty locCache to verify index lookup + range reads.
	readerStore := New(base, idx)
	for key, want := range objects {
		rc, err := readerStore.Get(ctx, key, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s): %v", key, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", key, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) mismatch: got %d bytes, want %d bytes", key, len(got), len(want))
		}
	}

	// Partial range read on zstd-compressed object.
	rc, err := readerStore.Get(ctx, "trees/sha256:aaa", 6, 8)
	if err != nil {
		t.Fatalf("range Get zstd: %v", err)
	}
	gotRange, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotRange) != "gitslice" {
		t.Fatalf("zstd range = %q, want %q", gotRange, "gitslice")
	}

	// Partial range read on raw object.
	rc, err = readerStore.Get(ctx, "blobs/sha256:bbb", 1, 3)
	if err != nil {
		t.Fatalf("range Get raw: %v", err)
	}
	gotRange, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(gotRange) != "mal" {
		t.Fatalf("raw range = %q, want %q", gotRange, "mal")
	}

	// Loose object fallback and non-packable key bypass.
	if err := base.Put(ctx, "blobs/sha256:loose", bytes.NewReader([]byte("loose-bytes"))); err != nil {
		t.Fatal(err)
	}
	rc, err = readerStore.Get(ctx, "blobs/sha256:loose", 0, 0)
	if err != nil {
		t.Fatalf("Get loose: %v", err)
	}
	gotLoose, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotLoose) != "loose-bytes" {
		t.Fatalf("loose = %q, want %q", gotLoose, "loose-bytes")
	}

	lookupsBefore := idx.lookups
	if err := readerStore.Put(ctx, "avatars/u1.png", bytes.NewReader([]byte("png"))); err != nil {
		t.Fatal(err)
	}
	rc, err = readerStore.Get(ctx, "avatars/u1.png", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if idx.lookups != lookupsBefore {
		t.Fatalf("non-packable key triggered index lookup (%d -> %d)", lookupsBefore, idx.lookups)
	}
}

func TestLocCacheStripedBoundsAndConcurrency(t *testing.T) {
	c := newLocCache(32)
	for i := 0; i < 200; i++ {
		k := fmt.Sprintf("blobs/sha256/%064x", i)
		c.add(k, cachedLoc{packed: true, loc: Location{PackKey: "packs/p", Offset: int64(i), Codec: CodecZstd}})
		if c.len() > 32 {
			t.Fatalf("locCache len = %d, want <= 32", c.len())
		}
	}

	// Verify remove decrements total count accurately.
	c2 := newLocCache(16)
	c2.add("blobs/a", cachedLoc{packed: true, loc: Location{PackKey: "p1"}})
	c2.add("blobs/b", cachedLoc{packed: false})
	if c2.len() != 2 {
		t.Fatalf("len = %d, want 2", c2.len())
	}
	c2.remove("blobs/a")
	if c2.len() != 1 {
		t.Fatalf("len after remove = %d, want 1", c2.len())
	}
	if _, ok := c2.get("blobs/a"); ok {
		t.Fatal("removed key still present")
	}

	// Verify addIfAbsent does not overwrite an existing packed entry.
	c2.add("blobs/p", cachedLoc{packed: true, loc: Location{PackKey: "p-confirmed"}})
	c2.addIfAbsent("blobs/p", cachedLoc{packed: false, speculative: true})
	if got, ok := c2.get("blobs/p"); !ok || !got.packed || got.loc.PackKey != "p-confirmed" {
		t.Fatalf("addIfAbsent overwrote confirmed packed entry: got (%+v, %v)", got, ok)
	}
	c2.addIfAbsent("blobs/new-spec", cachedLoc{packed: false, speculative: true})
	if got, ok := c2.get("blobs/new-spec"); !ok || got.packed || !got.speculative {
		t.Fatalf("addIfAbsent missed insert for absent key: got (%+v, %v)", got, ok)
	}

	// Concurrent stress test under -race across 32 goroutines.
	rc := newLocCache(256)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				k := fmt.Sprintf("blobs/w%d-%d", worker, i%64)
				rc.add(k, cachedLoc{packed: true, loc: Location{PackKey: k, Offset: int64(i), Codec: CodecZstd}})
				if got, ok := rc.get(k); ok && got.loc.PackKey != k {
					t.Errorf("corrupted loc for %s: %+v", k, got)
				}
				if i%17 == 0 {
					rc.remove(k)
				}
			}
		}(g)
	}
	wg.Wait()
	if n := rc.len(); n < 0 || n > 256 {
		t.Fatalf("final locCache len = %d, want in [0, 256]", n)
	}
}

func TestSingleflightColdMissDeduplicationAndCancelIsolation(t *testing.T) {
	ctx := context.Background()
	base := newMemObjectStore()
	idx := newMemIndex()
	writer := New(base, idx).(*Store)

	want := []byte(strings.Repeat("singleflight packed payload ", 32))
	key := "blobs/sha256/sf-hot"
	if err := writer.PutPack(ctx, "packs/sf.pack", map[string][]byte{key: want}); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	idx.lookupHook = func(_ context.Context, _ string) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
	}

	reader := NewWithOptions(base, idx, Options{LocCacheSize: 1024}).(*Store)
	const waiters = 32
	var wg sync.WaitGroup
	errs := make([]error, waiters)

	// One waiter cancels while the shared lookup is in flight; the remaining
	// waiters must still succeed with the single shared lookup.
	cancelCtx, cancel := context.WithCancel(ctx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := reader.Get(cancelCtx, key, 0, 0)
		errs[0] = err
	}()
	<-started

	for i := 1; i < waiters; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc, err := reader.Get(ctx, key, 0, 0)
			if err != nil {
				errs[i] = err
				return
			}
			got, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				errs[i] = readErr
				return
			}
			if !bytes.Equal(got, want) {
				errs[i] = fmt.Errorf("payload mismatch")
			}
		}()
	}

	time.Sleep(15 * time.Millisecond)
	cancel()
	time.Sleep(5 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(errs[0], context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", errs[0])
	}
	for i := 1; i < waiters; i++ {
		if errs[i] != nil {
			t.Fatalf("waiter %d failed: %v", i, errs[i])
		}
	}
	if idx.lookups != 1 {
		t.Fatalf("singleflight lookups = %d, want 1", idx.lookups)
	}
}

func TestPrefetchLocationsBatchAndCacheForwarding(t *testing.T) {
	ctx := context.Background()
	base := newMemObjectStore()
	idx := newMemIndex()
	writer := New(base, idx).(*Store)

	const numPacked = 100
	objects := make(map[string][]byte, numPacked)
	keys := make([]string, 0, numPacked+10)
	for i := 0; i < numPacked; i++ {
		k := fmt.Sprintf("blobs/sha256/%064x", i)
		objects[k] = []byte(fmt.Sprintf("packed-object-body-%04d-%s", i, strings.Repeat("x", 80)))
		keys = append(keys, k)
	}
	if err := writer.PutPack(ctx, "packs/batch.pack", objects); err != nil {
		t.Fatal(err)
	}

	// Also seed 5 loose objects in base (absent from packed index).
	for i := 0; i < 5; i++ {
		k := fmt.Sprintf("blobs/sha256/loose-%02d", i)
		if err := base.Put(ctx, k, bytes.NewReader([]byte(fmt.Sprintf("loose-%02d", i)))); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}

	// Cold reader wrapped with cache.Store (same stack as production server).
	coldPacked := New(base, idx).(*Store)
	cached := cache.New(coldPacked, 16<<20, 4<<20)
	pf, ok := cached.(interface {
		PrefetchLocations(context.Context, []string) error
	})
	if !ok {
		t.Fatal("cache.Store does not forward PrefetchLocations")
	}

	// Prefetch all 105 keys (plus duplicates and non-packable keys) in 1 batch call.
	prefetchKeys := append(append([]string(nil), keys...), keys[0], "avatars/ignore.png")
	if err := pf.PrefetchLocations(ctx, prefetchKeys); err != nil {
		t.Fatalf("PrefetchLocations: %v", err)
	}
	if idx.batchLookups != 1 {
		t.Fatalf("batchLookups = %d, want 1", idx.batchLookups)
	}
	if idx.lookups != 0 {
		t.Fatalf("serial lookups during prefetch = %d, want 0", idx.lookups)
	}

	// Reading every packed AND loose object after PrefetchLocations fires 0 serial Lookups!
	for _, k := range keys {
		rc, err := cached.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s): %v", k, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", k, err)
		}
		if want, isPacked := objects[k]; isPacked && !bytes.Equal(got, want) {
			t.Fatalf("packed object %s mismatch", k)
		}
	}
	if idx.lookups != 0 {
		t.Fatalf("serial lookups after prefetch = %d, want 0", idx.lookups)
	}

	// Second PrefetchLocations on warm keys fires 0 batch lookups.
	if err := pf.PrefetchLocations(ctx, keys); err != nil {
		t.Fatal(err)
	}
	if idx.batchLookups != 1 {
		t.Fatalf("warm PrefetchLocations fired %d batch lookups, want 1 total", idx.batchLookups)
	}

	// Speculative loose miss recovery: prefetch a not-yet-written key, pack it
	// out-of-band (simulating another replica), and confirm Get still finds it.
	lateKey := "blobs/sha256/late-packed"
	if err := coldPacked.PrefetchLocations(ctx, []string{lateKey}); err != nil {
		t.Fatal(err)
	}
	lateBody := []byte(strings.Repeat("packed after prefetch ", 10))
	if err := writer.PutPack(ctx, "packs/late.pack", map[string][]byte{lateKey: lateBody}); err != nil {
		t.Fatal(err)
	}
	rc, err := coldPacked.Get(ctx, lateKey, 0, 0)
	if err != nil {
		t.Fatalf("Get late packed object: %v", err)
	}
	gotLate, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotLate, lateBody) {
		t.Fatalf("late packed mismatch: got %q, want %q", gotLate, lateBody)
	}
}

func TestPutPackSplitsOversizedBatchesIntoBoundedSubPacks(t *testing.T) {
	ctx := context.Background()
	base := newMemObjectStore()
	idx := newMemIndex()

	// Use a small 4 KiB sub-pack limit to test splitting without huge allocations.
	store := NewWithOptions(base, idx, Options{
		LocCacheSize: 1024,
		MaxPackBytes: 4 << 10,
	}).(*Store)

	objects := make(map[string][]byte, 20)
	for i := 0; i < 18; i++ {
		k := fmt.Sprintf("trees/sha256/%064x.json", i)
		objects[k] = bytes.Repeat([]byte{byte('a' + (i % 26))}, 1024) // 1 KiB each -> 18 KiB total
	}
	// Include one single object larger than MaxPackBytes (6 KiB) to ensure it
	// lands in its own sub-pack without error or infinite loop.
	objects["blobs/sha256/oversized"] = bytes.Repeat([]byte("Z"), 6<<10)

	if err := store.PutPack(ctx, "packs/trees/big.pack", objects); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	// 18 KiB / 4 KiB = 5 sub-packs + 1 sub-pack for the 6 KiB oversized object = 6 sub-packs.
	if base.puts < 5 {
		t.Fatalf("expected PutPack to split into >= 5 sub-packs, got %d puts (%v)", base.puts, base.putKeys)
	}
	for _, pk := range base.putKeys {
		if !strings.HasPrefix(pk, "packs/trees/big.part") || !strings.HasSuffix(pk, ".pack") {
			t.Fatalf("unexpected sub-pack key %q", pk)
		}
	}

	// Verify every object reads back identically from a cold reader.
	cold := New(base, idx)
	for k, want := range objects {
		rc, err := cold.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("cold Get(%s): %v", k, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", k, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) mismatch: got %d bytes, want %d bytes", k, len(got), len(want))
		}
	}
}
