package resilient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/storage"
)

// memRawStore is an in-memory ObjectStore whose Get/Stat return errors matching
// both storage.ErrNotFound and fs.ErrNotExist (mirroring r2.Store).
type memRawStore struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

func newMemRawStore() *memRawStore {
	return &memRawStore{objects: make(map[string][]byte)}
}

type testNotFoundErr struct {
	key string
}

func (e testNotFoundErr) Error() string {
	return "not found: operation error S3: GetObject, StatusCode: 404, NoSuchKey: " + e.key
}

func (e testNotFoundErr) Is(target error) bool {
	return target == storage.ErrNotFound || target == fs.ErrNotExist
}

func (m *memRawStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.mu.Unlock()
	return nil
}

func (m *memRawStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.RLock()
	data, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return nil, testNotFoundErr{key: key}
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= int64(len(data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	cp := append([]byte(nil), data[offset:end]...)
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (m *memRawStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func (m *memRawStore) Stat(_ context.Context, key string) (int64, error) {
	m.mu.RLock()
	data, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return 0, testNotFoundErr{key: key}
	}
	return int64(len(data)), nil
}

func (m *memRawStore) has(key string) bool {
	m.mu.RLock()
	_, ok := m.objects[key]
	m.mu.RUnlock()
	return ok
}

// memPackedIndex models postgres.PackedObjectStore semantics including
// ON CONFLICT (object_key) DO NOTHING, CompactIndex, BatchIndex, and optional
// read-replica lag vs primary lookups.
type memPackedIndex struct {
	mu      sync.RWMutex
	primary map[string]packed.Location
	replica map[string]packed.Location // optional lagging replica override

	onLookupPrimary func(attempt int, key string) (packed.Location, bool, bool)
	primaryCalls    int
}

func newMemPackedIndex() *memPackedIndex {
	return &memPackedIndex{
		primary: make(map[string]packed.Location),
	}
}

func (idx *memPackedIndex) Lookup(_ context.Context, key string) (packed.Location, bool, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.replica != nil {
		if loc, ok := idx.replica[key]; ok {
			return loc, true, nil
		}
	}
	loc, ok := idx.primary[key]
	return loc, ok, nil
}

func (idx *memPackedIndex) LookupPrimary(_ context.Context, key string) (packed.Location, bool, error) {
	idx.mu.Lock()
	idx.primaryCalls++
	attempt := idx.primaryCalls
	hook := idx.onLookupPrimary
	idx.mu.Unlock()
	if hook != nil {
		if loc, found, handled := hook(attempt, key); handled {
			return loc, found, nil
		}
	}
	idx.mu.RLock()
	loc, ok := idx.primary[key]
	idx.mu.RUnlock()
	return loc, ok, nil
}

func (idx *memPackedIndex) LookupBatch(_ context.Context, keys []string) (map[string]packed.Location, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make(map[string]packed.Location, len(keys))
	for _, k := range keys {
		if idx.replica != nil {
			if loc, ok := idx.replica[k]; ok {
				out[k] = loc
				continue
			}
		}
		if loc, ok := idx.primary[k]; ok {
			out[k] = loc
		}
	}
	return out, nil
}

func (idx *memPackedIndex) LookupBatchPrimary(_ context.Context, keys []string) (map[string]packed.Location, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make(map[string]packed.Location, len(keys))
	for _, k := range keys {
		if loc, ok := idx.primary[k]; ok {
			out[k] = loc
		}
	}
	return out, nil
}

// RecordPack mirrors Postgres ON CONFLICT (object_key) DO NOTHING.
func (idx *memPackedIndex) RecordPack(_ context.Context, packKey string, entries []packed.IndexedEntry) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, e := range entries {
		if _, exists := idx.primary[e.ObjectKey]; exists {
			continue
		}
		idx.primary[e.ObjectKey] = packed.Location{
			PackKey:   packKey,
			Offset:    e.Offset,
			Length:    e.Length,
			Codec:     e.Codec,
			RawLength: e.RawLength,
		}
	}
	return nil
}

func (idx *memPackedIndex) DeleteKey(_ context.Context, objectKey string) error {
	idx.mu.Lock()
	delete(idx.primary, objectKey)
	idx.mu.Unlock()
	return nil
}

func (idx *memPackedIndex) ListPacks(_ context.Context) ([]string, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	seen := make(map[string]struct{})
	for _, loc := range idx.primary {
		seen[loc.PackKey] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for pk := range seen {
		out = append(out, pk)
	}
	sort.Strings(out)
	return out, nil
}

func (idx *memPackedIndex) ListPackEntries(_ context.Context, packKey string) ([]packed.IndexedEntry, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var out []packed.IndexedEntry
	for key, loc := range idx.primary {
		if loc.PackKey == packKey {
			out = append(out, packed.IndexedEntry{
				ObjectKey: key,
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

func (idx *memPackedIndex) ReplacePack(_ context.Context, oldPackKey, newPackKey string, entries []packed.IndexedEntry) error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	updated := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		cur, ok := idx.primary[e.ObjectKey]
		if ok && (oldPackKey == "" || cur.PackKey == oldPackKey) {
			idx.primary[e.ObjectKey] = packed.Location{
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
		for k, loc := range idx.primary {
			if loc.PackKey == oldPackKey {
				if _, kept := updated[k]; !kept {
					delete(idx.primary, k)
				}
			}
		}
	}
	return nil
}

func readAll(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return data
}

func TestPutPackDeduplicatesAlreadyIndexedKeysPreventingPoisonedLocCache(t *testing.T) {
	ctx := context.Background()
	raw := newMemRawStore()
	idx := newMemPackedIndex()
	inner := packed.New(raw, idx)
	store := WrapWithOptions(inner, raw, idx, Options{RetryDelay: -1}).(*Store)

	liveKey := "trees/sha256/aa/bb/live.json"
	livePayload := []byte(strings.Repeat(`{"name":"README.md","kind":"file"}`, 8))
	ephemeralKey := "trees/sha256/cc/dd/ephemeral.json"
	ephemeralPayload := []byte(`{"name":"temp.txt","kind":"file"}`)

	if err := store.PutPack(ctx, "packs/trees/pack_a.pack", map[string][]byte{
		liveKey: livePayload,
	}); err != nil {
		t.Fatalf("PutPack pack_a: %v", err)
	}

	// Re-packing an already-indexed key alone must be a no-op (no orphan pack written).
	if err := store.PutPack(ctx, "packs/trees/pack_dup.pack", map[string][]byte{
		liveKey: livePayload,
	}); err != nil {
		t.Fatalf("PutPack pack_dup: %v", err)
	}
	if raw.has("packs/trees/pack_dup.pack") {
		t.Fatalf("expected duplicate-only PutPack not to write orphan pack_dup.pack")
	}

	// Mixed PutPack writes only the new key into pack_b and never overwrites liveKey's locCache.
	if err := store.PutPack(ctx, "packs/trees/pack_b.pack", map[string][]byte{
		liveKey:      livePayload,
		ephemeralKey: ephemeralPayload,
	}); err != nil {
		t.Fatalf("PutPack pack_b: %v", err)
	}

	// Simulate 24h ObjectGC deleting ephemeralKey + its now-empty pack_b.
	if err := idx.DeleteKey(ctx, ephemeralKey); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if err := raw.Delete(ctx, "packs/trees/pack_b.pack"); err != nil {
		t.Fatalf("Delete pack_b: %v", err)
	}

	// Even inner.Get(liveKey) stays pointed at pack_a and succeeds directly!
	rc, err := inner.Get(ctx, liveKey, 0, 0)
	if err != nil {
		t.Fatalf("inner.Get(liveKey) failed after pack_b deletion: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, livePayload) {
		t.Fatalf("liveKey payload mismatch: got %d bytes, want %d", len(got), len(livePayload))
	}
}

func TestGetRecoversFromStaleLocCacheAfterGCAndRepeatedCompaction(t *testing.T) {
	ctx := context.Background()
	raw := newMemRawStore()
	idx := newMemPackedIndex()
	inner := packed.New(raw, idx).(*packed.Store)
	store := WrapWithOptions(inner, raw, idx, Options{RetryDelay: -1}).(*Store)

	zstdKey := "blobs/sha256:compressible"
	zstdPayload := []byte(strings.Repeat("hello resilient packed world! ", 20))
	rawKey := "blobs/sha256:tiny"
	rawPayload := []byte("tiny-raw")

	// 1. Pack live keys into pack_a (recorded in primary DB).
	if err := inner.PutPack(ctx, "packs/blobs/pack_a.pack", map[string][]byte{
		zstdKey: zstdPayload,
		rawKey:  rawPayload,
	}); err != nil {
		t.Fatalf("inner.PutPack pack_a: %v", err)
	}

	// 2. Poison inner's locCache directly (simulating a concurrent PutPack race
	// where ON CONFLICT DO NOTHING kept pack_a in DB while locCache took pack_b).
	if err := inner.PutPack(ctx, "packs/blobs/pack_b.pack", map[string][]byte{
		zstdKey: zstdPayload,
		rawKey:  rawPayload,
	}); err != nil {
		t.Fatalf("inner.PutPack pack_b: %v", err)
	}

	// 3. ObjectGC sees pack_b has zero rows in packed_objects and deletes pack_b from R2.
	if err := raw.Delete(ctx, "packs/blobs/pack_b.pack"); err != nil {
		t.Fatalf("Delete pack_b: %v", err)
	}

	// Verify the pre-fix bug reproduces on unwrapped inner: 404 NoSuchKey!
	if _, err := inner.Get(ctx, zstdKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected unwrapped inner.Get(zstdKey) to fail with ErrNotFound on poisoned locCache, got %v", err)
	}
	if _, err := inner.Get(ctx, rawKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected unwrapped inner.Get(rawKey) to fail with ErrNotFound on poisoned locCache, got %v", err)
	}

	// 4. Resilient store transparently recovers BOTH zstd-compressed and raw objects,
	// including ranged reads!
	rc, err := store.Get(ctx, zstdKey, 0, 0)
	if err != nil {
		t.Fatalf("store.Get(zstdKey) failed: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, zstdPayload) {
		t.Fatalf("zstdKey payload mismatch")
	}
	rc, err = store.Get(ctx, zstdKey, 6, 9)
	if err != nil {
		t.Fatalf("store.Get(zstdKey range) failed: %v", err)
	}
	if got := string(readAll(t, rc)); got != "resilient" {
		t.Fatalf("zstdKey range = %q, want %q", got, "resilient")
	}

	rc, err = store.Get(ctx, rawKey, 0, 0)
	if err != nil {
		t.Fatalf("store.Get(rawKey) failed: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, rawPayload) {
		t.Fatalf("rawKey payload mismatch: got %q, want %q", got, rawPayload)
	}
	rc, err = store.Get(ctx, rawKey, 5, 3)
	if err != nil {
		t.Fatalf("store.Get(rawKey range) failed: %v", err)
	}
	if got := string(readAll(t, rc)); got != "raw" {
		t.Fatalf("rawKey range = %q, want %q", got, "raw")
	}

	// 5. Simulate another replica compacting pack_a -> pack_c and deleting pack_a
	// while THIS replica still holds healed locations pointing at pack_a.
	otherReplica := packed.New(raw, idx).(*packed.Store)
	if err := otherReplica.PutPack(ctx, "packs/blobs/pack_c_src.pack", map[string][]byte{
		"blobs/sha256:dead": bytes.Repeat([]byte("dead"), 200),
	}); err != nil {
		t.Fatalf("put dead pack: %v", err)
	}
	// Replace pack_a directly via another replica's CompactWithOptions (add a dead hole first).
	deadKey := "blobs/sha256:hole"
	if err := raw.Delete(ctx, "packs/blobs/pack_a.pack"); err != nil {
		t.Fatalf("delete pack_a: %v", err)
	}
	// Write pack_c containing the live objects and update primary index.
	_ = deadKey
	if err := idx.DeleteKey(ctx, zstdKey); err != nil {
		t.Fatalf("delete zstdKey: %v", err)
	}
	if err := idx.DeleteKey(ctx, rawKey); err != nil {
		t.Fatalf("delete rawKey: %v", err)
	}
	if err := otherReplica.PutPack(ctx, "packs/blobs/pack_c.pack", map[string][]byte{
		zstdKey: zstdPayload,
		rawKey:  rawPayload,
	}); err != nil {
		t.Fatalf("otherReplica.PutPack pack_c: %v", err)
	}

	// Reading again on THIS replica must detect stale healed pack_a and re-heal to pack_c!
	rc, err = store.Get(ctx, zstdKey, 0, 0)
	if err != nil {
		t.Fatalf("store.Get(zstdKey) after second compaction failed: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, zstdPayload) {
		t.Fatalf("zstdKey payload mismatch after second compaction")
	}
}

func TestGetRecoversFromReadReplicaLagViaLookupPrimary(t *testing.T) {
	ctx := context.Background()
	raw := newMemRawStore()
	idx := newMemPackedIndex()

	key := "trees/sha256/11/22/tree.json"
	payload := []byte(strings.Repeat(`{"name":"main.go"}`, 16))

	// Write live pack_new on primary.
	writer := packed.New(raw, idx).(*packed.Store)
	if err := writer.PutPack(ctx, "packs/trees/pack_new.pack", map[string][]byte{
		key: payload,
	}); err != nil {
		t.Fatalf("PutPack pack_new: %v", err)
	}

	// Lagging read replica still returns deleted pack_old!
	idx.replica = map[string]packed.Location{
		key: {
			PackKey:   "packs/trees/pack_old.pack",
			Offset:    0,
			Length:    10,
			Codec:     packed.CodecRaw,
			RawLength: 10,
		},
	}

	coldInner := packed.New(raw, idx)
	store := WrapWithOptions(coldInner, raw, idx, Options{RetryDelay: -1})

	// Unwrapped packed.Store hits lagging read replica and fails with 404.
	if _, err := coldInner.Get(ctx, key, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected coldInner.Get to fail on lagging replica, got %v", err)
	}

	// Resilient store recovers via LookupPrimary!
	rc, err := store.Get(ctx, key, 0, 0)
	if err != nil {
		t.Fatalf("store.Get failed: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch after LookupPrimary recovery")
	}
}

func TestGetRetriesOnceDuringMidFlightCompactionSwap(t *testing.T) {
	ctx := context.Background()
	raw := newMemRawStore()
	idx := newMemPackedIndex()

	key := "blobs/sha256:swap"
	payload := []byte("compacted-payload")
	writer := packed.New(raw, idx).(*packed.Store)
	if err := writer.PutPack(ctx, "packs/blobs/pack_live.pack", map[string][]byte{
		key: payload,
	}); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	liveLoc, _, _ := idx.LookupPrimary(ctx, key)

	// Simulate first LookupPrimary returning a just-deleted pack while compaction commits,
	// and second LookupPrimary returning the live compacted pack.
	idx.replica = map[string]packed.Location{
		key: {PackKey: "packs/blobs/pack_deleted.pack", Offset: 0, Length: 5, Codec: packed.CodecRaw, RawLength: 5},
	}
	idx.primaryCalls = 0
	idx.onLookupPrimary = func(attempt int, k string) (packed.Location, bool, bool) {
		if k != key {
			return packed.Location{}, false, false
		}
		if attempt == 1 {
			return packed.Location{PackKey: "packs/blobs/pack_deleted.pack", Offset: 0, Length: 5, Codec: packed.CodecRaw, RawLength: 5}, true, true
		}
		return liveLoc, true, true
	}

	coldInner := packed.New(raw, idx)
	store := WrapWithOptions(coldInner, raw, idx, Options{RetryDelay: time.Millisecond})

	rc, err := store.Get(ctx, key, 0, 0)
	if err != nil {
		t.Fatalf("store.Get failed across mid-flight compaction swap: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}
}

func TestGetFallsBackToLooseObjectAndReturnsNotFoundWhenTrulyMissing(t *testing.T) {
	ctx := context.Background()
	raw := newMemRawStore()
	idx := newMemPackedIndex()

	looseKey := "blobs/sha256:loose-only"
	looseData := []byte("loose-fallback-data")
	if err := raw.Put(ctx, looseKey, bytes.NewReader(looseData)); err != nil {
		t.Fatalf("raw.Put: %v", err)
	}
	// Stale index row pointing to a missing pack while loose object exists.
	idx.primary[looseKey] = packed.Location{
		PackKey:   "packs/blobs/missing.pack",
		Offset:    0,
		Length:    10,
		Codec:     packed.CodecRaw,
		RawLength: 10,
	}

	inner := packed.New(raw, idx)
	store := WrapWithOptions(inner, raw, idx, Options{RetryDelay: -1}).(*Store)

	rc, err := store.Get(ctx, looseKey, 0, 0)
	if err != nil {
		t.Fatalf("store.Get(looseKey) failed: %v", err)
	}
	if got := readAll(t, rc); !bytes.Equal(got, looseData) {
		t.Fatalf("got %q, want %q", got, looseData)
	}

	// Truly missing key returns original NotFound matching storage.ErrNotFound and fs.ErrNotExist.
	_, err = store.Get(ctx, "blobs/sha256:does-not-exist", 0, 0)
	if !errors.Is(err, storage.ErrNotFound) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing key err = %v, want storage.ErrNotFound + fs.ErrNotExist", err)
	}

	// InvalidateKeys clears healed entries.
	if !store.hasHealed.Load() {
		t.Fatalf("expected hasHealed=true after recovery")
	}
	store.InvalidateKeys([]string{looseKey})
	if store.hasHealed.Load() {
		t.Fatalf("expected hasHealed=false after invalidating only healed key")
	}
}
