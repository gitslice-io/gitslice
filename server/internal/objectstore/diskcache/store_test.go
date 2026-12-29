package diskcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

type memBackingStore struct {
	mu          sync.RWMutex
	objects     map[string][]byte
	gets        atomic.Int64
	puts        atomic.Int64
	deletes     atomic.Int64
	prefetched  [][]string
	invalidated [][]string
	copies      [][2]string
	putPacks    []string
	failPut     bool
	requireSeek bool
}

func newMemBackingStore() *memBackingStore {
	return &memBackingStore{objects: make(map[string][]byte)}
}

func (m *memBackingStore) Put(_ context.Context, key string, r io.Reader) error {
	m.puts.Add(1)
	if m.failPut {
		return errors.New("backing put failed")
	}
	if m.requireSeek {
		if _, ok := r.(io.ReadSeeker); !ok {
			return fmt.Errorf("expected io.ReadSeeker for %s, got %T", key, r)
		}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.mu.Unlock()
	return nil
}

func (m *memBackingStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.gets.Add(1)
	m.mu.RLock()
	data, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return nil, fs.ErrNotExist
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

func (m *memBackingStore) Delete(_ context.Context, key string) error {
	m.deletes.Add(1)
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func (m *memBackingStore) PrefetchLocations(_ context.Context, keys []string) error {
	m.mu.Lock()
	m.prefetched = append(m.prefetched, append([]string(nil), keys...))
	m.mu.Unlock()
	return nil
}

func (m *memBackingStore) InvalidateKeys(keys []string) {
	m.mu.Lock()
	m.invalidated = append(m.invalidated, append([]string(nil), keys...))
	m.mu.Unlock()
}

func (m *memBackingStore) Copy(_ context.Context, dstKey, srcKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[srcKey]
	if !ok {
		return fs.ErrNotExist
	}
	m.objects[dstKey] = append([]byte(nil), data...)
	m.copies = append(m.copies, [2]string{dstKey, srcKey})
	return nil
}

func (m *memBackingStore) PutPack(_ context.Context, packKey string, objects map[string][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putPacks = append(m.putPacks, packKey)
	for k, v := range objects {
		m.objects[k] = append([]byte(nil), v...)
	}
	return nil
}

func mustReadAll(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	return data
}

func TestIsCacheableKeyGuardsImmutablePrefixesOnly(t *testing.T) {
	allow := []string{
		"blobs/sha256/ab/cd/abcdef",
		"blobs/chunks/sha256/11/22/112233",
		"trees/sha256/aa/bb/aabbcc",
		"codeintel/slice1/idx.bin",
		"derived/fsnodes/abc",
		"packs/trees/pack-1.pack",
	}
	for _, k := range allow {
		if !IsCacheableKey(k) {
			t.Errorf("IsCacheableKey(%q) = false, want true", k)
		}
	}

	deny := []string{
		"",
		"/blobs/sha256/ab/cd/abcdef",
		"blobs/../search/latest.json",
		"blobs/sha256\\ab",
		"blobs/sha256\x00ab",
		"search/latest.json",
		"search/scopes/gitslice/latest.json",
		"search/commits/ab/cd/abcd.json",
		"search/scopes/gitslice/commits/ab/cd/abcd.json",
		"search/manifests/sha256/ab/cd/abcd.json",
		"staged-codeintel/gitslice/deadbeef",
		"workflow-logs/v2/run_1.log",
		"workflow-caches/key1",
	}
	for _, k := range deny {
		if IsCacheableKey(k) {
			t.Errorf("IsCacheableKey(%q) = true, want false", k)
		}
	}

	// Verify mutable pointers NEVER hit or populate disk cache even across mutations.
	ctx := context.Background()
	backing := newMemBackingStore()
	dir := t.TempDir()
	st := New(backing, dir, 1<<20, DefaultMaxObjectBytes).(*Store)

	for _, mutableKey := range []string{"search/latest.json", "search/scopes/acme/latest.json", "search/commits/ab/cd/abcd.json"} {
		if err := st.Put(ctx, mutableKey, bytes.NewReader([]byte(`{"v":1}`))); err != nil {
			t.Fatalf("Put(%s): %v", mutableKey, err)
		}
		if st.CachedBytes() != 0 {
			t.Fatalf("mutable key %s was unexpectedly cached on disk (%d bytes)", mutableKey, st.CachedBytes())
		}
		// Mutate directly in backing store (simulating another replica).
		backing.mu.Lock()
		backing.objects[mutableKey] = []byte(`{"v":2}`)
		backing.mu.Unlock()

		rc, err := st.Get(ctx, mutableKey, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s): %v", mutableKey, err)
		}
		got := string(mustReadAll(t, rc))
		if got != `{"v":2}` {
			t.Fatalf("Get(%s) = %q, want fresh mutable value {\"v\":2}", mutableKey, got)
		}
		if st.CachedBytes() != 0 {
			t.Fatalf("Get on mutable key %s unexpectedly populated disk cache (%d bytes)", mutableKey, st.CachedBytes())
		}
	}
}

func TestDiskCacheReadFillWriteThroughRangeDeleteAndPrefetch(t *testing.T) {
	ctx := context.Background()
	backing := newMemBackingStore()
	backing.requireSeek = true
	dir := t.TempDir()
	st := New(backing, dir, 1<<20, 1024).(*Store)

	// 1. Write-through Put populates SSD and preserves io.ReadSeeker to backing.
	k1 := "blobs/sha256/01/02/01020304"
	payload1 := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	if err := st.Put(ctx, k1, bytes.NewReader(payload1)); err != nil {
		t.Fatalf("Put(%s): %v", k1, err)
	}
	if st.CachedBytes() != int64(len(payload1)) {
		t.Fatalf("CachedBytes = %d, want %d", st.CachedBytes(), len(payload1))
	}

	// Full & ranged Gets serve from SSD with 0 backing Gets.
	rc, err := st.Get(ctx, k1, 0, 0)
	if err != nil {
		t.Fatalf("Get full: %v", err)
	}
	if got := mustReadAll(t, rc); !bytes.Equal(got, payload1) {
		t.Fatalf("Get full mismatch: got %q, want %q", got, payload1)
	}
	rc, err = st.Get(ctx, k1, 10, 6)
	if err != nil {
		t.Fatalf("Get range: %v", err)
	}
	if got := string(mustReadAll(t, rc)); got != "abcdef" {
		t.Fatalf("Get range = %q, want %q", got, "abcdef")
	}
	rc, err = st.Get(ctx, k1, 1000, 10)
	if err != nil {
		t.Fatalf("Get past EOF: %v", err)
	}
	if got := mustReadAll(t, rc); len(got) != 0 {
		t.Fatalf("Get past EOF = %q, want empty", got)
	}
	if backing.gets.Load() != 0 {
		t.Fatalf("expected 0 backing Gets after write-through Put, got %d", backing.gets.Load())
	}

	// 2. Read-fill on full Get miss populates SSD; ranged miss does NOT.
	k2 := "trees/sha256/aa/bb/aabbccdd"
	payload2 := []byte("tree-node-payload-for-read-fill")
	backing.mu.Lock()
	backing.objects[k2] = payload2
	backing.mu.Unlock()

	// Ranged miss passes through without caching.
	rc, err = st.Get(ctx, k2, 0, 4)
	if err != nil {
		t.Fatalf("Get ranged miss: %v", err)
	}
	if got := string(mustReadAll(t, rc)); got != "tree" {
		t.Fatalf("Get ranged miss = %q, want tree", got)
	}
	if st.hasEntry(k2) {
		t.Fatalf("ranged Get miss must not populate disk cache")
	}

	// Full miss populates SSD.
	rc, err = st.Get(ctx, k2, 0, 0)
	if err != nil {
		t.Fatalf("Get full miss: %v", err)
	}
	if got := mustReadAll(t, rc); !bytes.Equal(got, payload2) {
		t.Fatalf("Get full miss mismatch")
	}
	getsBeforeHit := backing.gets.Load()
	rc, err = st.Get(ctx, k2, 5, 4)
	if err != nil {
		t.Fatalf("Get ranged hit: %v", err)
	}
	if got := string(mustReadAll(t, rc)); got != "node" {
		t.Fatalf("Get ranged hit = %q, want node", got)
	}
	if backing.gets.Load() != getsBeforeHit {
		t.Fatalf("expected ranged Get after read-fill to hit SSD, backing gets went %d -> %d", getsBeforeHit, backing.gets.Load())
	}

	// 3. PrefetchLocations filters out keys already on SSD.
	kMissing := "blobs/sha256/ff/ee/ffee0011"
	if err := st.PrefetchLocations(ctx, []string{k1, k2, kMissing}); err != nil {
		t.Fatalf("PrefetchLocations: %v", err)
	}
	if len(backing.prefetched) != 1 || len(backing.prefetched[0]) != 1 || backing.prefetched[0][0] != kMissing {
		t.Fatalf("PrefetchLocations forwarded %v, want [%s]", backing.prefetched, kMissing)
	}

	// 4. Objects > maxObjectBytes bypass disk cache cleanly.
	kBig := "blobs/sha256/99/88/99887766"
	bigPayload := bytes.Repeat([]byte("X"), 2048)
	if err := st.Put(ctx, kBig, bytes.NewReader(bigPayload)); err != nil {
		t.Fatalf("Put oversized: %v", err)
	}
	if st.hasEntry(kBig) {
		t.Fatalf("oversized object (>1024B) must not be cached on disk")
	}

	// 5. Delete and InvalidateKeys remove local SSD files and forward to backing.
	if err := st.Delete(ctx, k1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if st.hasEntry(k1) {
		t.Fatalf("Delete must remove %s from disk cache", k1)
	}
	st.InvalidateKeys([]string{k2})
	if st.hasEntry(k2) {
		t.Fatalf("InvalidateKeys must remove %s from disk cache", k2)
	}
	if len(backing.invalidated) != 1 || backing.invalidated[0][0] != k2 {
		t.Fatalf("InvalidateKeys did not forward to backing: %v", backing.invalidated)
	}
}

func TestDiskCacheLRUEvictionAndStartupAccounting(t *testing.T) {
	ctx := context.Background()
	backing := newMemBackingStore()
	dir := t.TempDir()

	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Budget 250 bytes; 3 objects of 100 bytes each -> must evict oldest!
	st := newStore(backing, dir, 250, 200, clock).(*Store)

	kA := "blobs/sha256/0a/00/0a000001"
	kB := "blobs/sha256/0b/00/0b000002"
	kC := "blobs/sha256/0c/00/0c000003"
	payload := bytes.Repeat([]byte("a"), 100)

	if err := st.Put(ctx, kA, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put kA: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if err := st.Put(ctx, kB, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put kB: %v", err)
	}
	// Touch kA so kB becomes least recently used.
	now = now.Add(2 * time.Minute)
	rc, err := st.Get(ctx, kA, 0, 0)
	if err != nil {
		t.Fatalf("Get kA: %v", err)
	}
	_ = mustReadAll(t, rc)

	// Insert kC -> total would be 300 > 250 -> must evict kB (oldest), keeping kA and kC!
	now = now.Add(2 * time.Minute)
	if err := st.Put(ctx, kC, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put kC: %v", err)
	}
	if st.CachedBytes() > 250 {
		t.Fatalf("CachedBytes = %d, want <= 250", st.CachedBytes())
	}
	if st.hasEntry(kB) {
		t.Fatalf("expected LRU key kB to be evicted")
	}
	if !st.hasEntry(kA) || !st.hasEntry(kC) {
		t.Fatalf("expected hot key kA and new key kC to remain cached")
	}

	// Plant one stale temp file (>10m old) and one active temp file (1m old) in .tmp/.
	staleTmp := filepath.Join(dir, tmpDirName, "stale.tmp")
	freshTmp := filepath.Join(dir, tmpDirName, "active.tmp")
	if err := os.WriteFile(staleTmp, []byte("old"), 0o640); err != nil {
		t.Fatalf("write staleTmp: %v", err)
	}
	if err := os.WriteFile(freshTmp, []byte("active"), 0o640); err != nil {
		t.Fatalf("write freshTmp: %v", err)
	}
	oldMod := now.Add(-20 * time.Minute)
	freshMod := now.Add(-1 * time.Minute)
	_ = os.Chtimes(staleTmp, oldMod, oldMod)
	_ = os.Chtimes(freshTmp, freshMod, freshMod)

	// Re-open fresh instance on same directory (simulating blue/green deploy restart).
	backing.gets.Store(0)
	st2 := newStore(backing, dir, 250, 200, clock).(*Store)
	if st2.CachedBytes() != 200 {
		t.Fatalf("startup CachedBytes = %d, want 200", st2.CachedBytes())
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected stale temp file cleaned on startup, err=%v", err)
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("expected fresh temp file preserved for sibling slot, err=%v", err)
	}
	// Warm hit on restarted instance incurs 0 backing Gets.
	rc, err = st2.Get(ctx, kA, 0, 0)
	if err != nil {
		t.Fatalf("Get kA after restart: %v", err)
	}
	if got := mustReadAll(t, rc); !bytes.Equal(got, payload) {
		t.Fatalf("warm payload mismatch after restart")
	}
	if backing.gets.Load() != 0 {
		t.Fatalf("expected 0 backing Gets on warm SSD restart, got %d", backing.gets.Load())
	}
}

func TestDiskCachePartialReadCloseDoesNotCommitTempFile(t *testing.T) {
	ctx := context.Background()
	backing := newMemBackingStore()
	dir := t.TempDir()
	st := New(backing, dir, 1<<20, 4096).(*Store)

	key := "blobs/sha256/12/34/12345678"
	backing.objects[key] = bytes.Repeat([]byte("Z"), 200)

	rc, err := st.Get(ctx, key, 0, 0)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	buf := make([]byte, 20)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatalf("partial read: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.hasEntry(key) || st.CachedBytes() != 0 {
		t.Fatalf("partial read closed before EOF must not commit to disk cache (bytes=%d)", st.CachedBytes())
	}
	entries, err := os.ReadDir(filepath.Join(dir, tmpDirName))
	if err != nil {
		t.Fatalf("readdir .tmp: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leftover temp files after aborted read, got %d", len(entries))
	}
}

func TestDiskCacheConcurrentReadsWritesAcrossTwoInstances(t *testing.T) {
	ctx := context.Background()
	backing := newMemBackingStore()
	dir := t.TempDir()

	// Two Store instances sharing one SSD directory (simulating blue/green slots 8081/8082).
	slotA := New(backing, dir, 16*1024, 4096)
	slotB := New(backing, dir, 16*1024, 4096)

	const numKeys = 32
	expected := make(map[string][]byte, numKeys)
	for i := 0; i < numKeys; i++ {
		key := fmt.Sprintf("blobs/sha256/%02x/%02x/%02x%02xdeadbeef", i, i, i, i)
		body := bytes.Repeat([]byte{byte('a' + (i % 26))}, 512+i*17)
		expected[key] = body
		backing.objects[key] = body
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			st := slotA
			if id%2 == 1 {
				st = slotB
			}
			for iter := 0; iter < 40; iter++ {
				idx := (id*7 + iter) % numKeys
				key := fmt.Sprintf("blobs/sha256/%02x/%02x/%02x%02xdeadbeef", idx, idx, idx, idx)
				want := expected[key]
				if iter%5 == 0 {
					if err := st.Put(ctx, key, bytes.NewReader(want)); err != nil {
						errCh <- fmt.Errorf("Put(%s): %w", key, err)
						return
					}
				}
				rc, err := st.Get(ctx, key, 0, 0)
				if err != nil {
					errCh <- fmt.Errorf("Get(%s): %w", key, err)
					return
				}
				got, rerr := io.ReadAll(rc)
				_ = rc.Close()
				if rerr != nil {
					errCh <- fmt.Errorf("Read(%s): %w", key, rerr)
					return
				}
				if !bytes.Equal(got, want) {
					errCh <- fmt.Errorf("corrupt read for %s: len=%d want=%d", key, len(got), len(want))
					return
				}
				// Also exercise ranged reads concurrently.
				rc2, err := st.Get(ctx, key, 10, 32)
				if err != nil {
					errCh <- fmt.Errorf("RangeGet(%s): %w", key, err)
					return
				}
				gotRange, rerr := io.ReadAll(rc2)
				_ = rc2.Close()
				if rerr != nil || !bytes.Equal(gotRange, want[10:42]) {
					errCh <- fmt.Errorf("corrupt range read for %s: err=%v", key, rerr)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestDiskCacheFailOpenOnDiskErrors(t *testing.T) {
	ctx := context.Background()
	backing := newMemBackingStore()

	// 1. Invalid cache directory (path points to regular file) -> returns backing unwrapped.
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o640); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if got := New(backing, filePath, 1<<20, DefaultMaxObjectBytes); got != backing {
		t.Fatalf("expected fail-open unwrapped backing store when dir init fails, got %T", got)
	}

	// 2. Unwritable .tmp directory at runtime -> Put and Get still succeed via backing!
	dir := t.TempDir()
	st := New(backing, dir, 1<<20, DefaultMaxObjectBytes)
	tmpDir := filepath.Join(dir, tmpDirName)
	// Replace .tmp with a regular file so temp creation fails even under rootless containers.
	if err := os.RemoveAll(tmpDir); err != nil {
		t.Fatalf("remove .tmp: %v", err)
	}
	if err := os.WriteFile(tmpDir, []byte("blocked"), 0o444); err != nil {
		t.Fatalf("block .tmp: %v", err)
	}
	defer func() {
		_ = os.Remove(tmpDir)
	}()

	key := "blobs/sha256/de/ad/deadbeef"
	want := []byte("fail-open-payload")
	if err := st.Put(ctx, key, bytes.NewReader(want)); err != nil {
		t.Fatalf("Put must fail open on disk error, got: %v", err)
	}
	rc, err := st.Get(ctx, key, 0, 0)
	if err != nil {
		t.Fatalf("Get must fail open on disk error, got: %v", err)
	}
	if got := mustReadAll(t, rc); !bytes.Equal(got, want) {
		t.Fatalf("Get fail-open mismatch: got %q, want %q", got, want)
	}
}

var _ objectstore.Store = (*Store)(nil)
