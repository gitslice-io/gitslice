package clientcache

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/objectid"
)

// TestPruneRemovesLeastRecentlyUsed: over the limit, Prune removes the
// objects used longest ago until the cache is at its target, and keeps
// pinned objects and recently used ones.
func TestPruneRemovesLeastRecentlyUsed(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(fill byte, age time.Duration) Object {
		t.Helper()
		object, err := cache.PutBytes(bytes.Repeat([]byte{fill}, 100))
		if err != nil {
			t.Fatal(err)
		}
		p, _ := cache.Path(object.ContentHash)
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return object
	}
	oldest := put('a', 30*24*time.Hour)
	pinned := put('b', 20*24*time.Hour)
	older := put('c', 10*24*time.Hour)
	old := put('d', 5*24*time.Hour)
	recent := put('e', time.Hour)

	// Under the limit: nothing goes.
	if res, err := cache.Prune(PruneOptions{MaxBytes: 1000}); err != nil || res.Removed != 0 || res.Objects != 5 || res.Bytes != 500 {
		t.Fatalf("under the limit: %+v, %v", res, err)
	}
	keep := func(hash string) bool { return hash == pinned.ContentHash }
	res, err := cache.Prune(PruneOptions{MaxBytes: 400, TargetBytes: 250, Keep: keep})
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 3 || res.RemovedBytes != 300 || res.Kept != 1 {
		t.Fatalf("prune = %+v, want 3 removed and 1 pinned", res)
	}
	for _, gone := range []Object{oldest, older, old} {
		if cache.Exists(gone.ContentHash) {
			t.Fatalf("%s is still there", gone.ContentHash)
		}
	}
	for _, kept := range []Object{pinned, recent} {
		if !cache.Exists(kept.ContentHash) {
			t.Fatalf("%s was removed", kept.ContentHash)
		}
	}

	// What was used recently stays even when the cache is still over.
	res, err = cache.Prune(PruneOptions{MaxBytes: 10, Keep: keep})
	if err != nil || res.Removed != 0 {
		t.Fatalf("recent objects: %+v, %v", res, err)
	}
}

// TestExistsMarksUse: checking for a stale object refreshes its last use, so
// Prune does not take something a caller is about to read.
func TestExistsMarksUse(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	object, err := cache.PutBytes([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := cache.Path(object.ContentHash)
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, stale, stale); err != nil {
		t.Fatal(err)
	}
	if !cache.Exists(object.ContentHash) {
		t.Fatal("object missing")
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("last use = %v, want now", info.ModTime())
	}
	if res, _ := cache.Prune(PruneOptions{MaxBytes: 0}); res.Removed != 0 {
		t.Fatal("no limit removed something")
	}
}

func TestPruneRemovesEmptyShardDirs(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-48 * time.Hour)

	evict, err := cache.PutBytes([]byte("evict-me-empty-shard"))
	if err != nil {
		t.Fatal(err)
	}
	evictPath, err := cache.Path(evict.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	evictBB := filepath.Dir(evictPath)
	evictAA := filepath.Dir(evictBB)
	if err := os.Chtimes(evictPath, stale, stale); err != nil {
		t.Fatal(err)
	}

	// Find a second payload in a different aa shard to keep.
	evictAAName := filepath.Base(evictAA)
	var stay Object
	var stayPath string
	for i := 0; i < 1000; i++ {
		data := []byte(fmt.Sprintf("stay-different-aa-%d", i))
		h := objectid.RawContentHash(data)
		if h[len("sha256:"):len("sha256:")+2] != evictAAName {
			cand, err := cache.PutBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			stay = cand
			stayPath, _ = cache.Path(cand.ContentHash)
			break
		}
	}
	if stayPath == "" {
		t.Fatal("failed to find payload in different aa shard")
	}

	// DryRun must leave object and shard directories untouched.
	res, err := cache.Prune(PruneOptions{MaxBytes: 1, TargetBytes: 1, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("dry-run removed = %d, want 1", res.Removed)
	}
	if _, err := os.Stat(evictPath); err != nil {
		t.Fatalf("dry-run deleted object: %v", err)
	}
	if _, err := os.Stat(evictBB); err != nil {
		t.Fatalf("dry-run deleted bb dir: %v", err)
	}

	// Real prune removes object and both empty bb and aa shard dirs.
	res, err = cache.Prune(PruneOptions{MaxBytes: 1, TargetBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("prune removed = %d, want 1", res.Removed)
	}
	if _, err := os.Stat(evictPath); !os.IsNotExist(err) {
		t.Fatalf("evicted object still exists: err=%v", err)
	}
	if _, err := os.Stat(evictBB); !os.IsNotExist(err) {
		t.Fatalf("empty bb shard dir still exists: err=%v", err)
	}
	if _, err := os.Stat(evictAA); !os.IsNotExist(err) {
		t.Fatalf("empty aa shard dir still exists: err=%v", err)
	}
	if !cache.Exists(stay.ContentHash) {
		t.Fatalf("recent stay object was removed")
	}

	// Verify shared aa dir is preserved when only one bb subdir becomes empty.
	stayBB := filepath.Dir(stayPath)
	stayAA := filepath.Dir(stayBB)
	stayAAPrefix := filepath.Base(stayAA)
	stayBBPrefix := filepath.Base(stayBB)
	var sibling Object
	var siblingPath string
	for i := 0; i < 10000; i++ {
		data := []byte(fmt.Sprintf("sibling-for-%s-%d", stayAAPrefix, i))
		h := objectid.RawContentHash(data)
		digest := strings.TrimPrefix(h, "sha256:")
		if digest[:2] == stayAAPrefix && digest[2:4] != stayBBPrefix {
			cand, err := cache.PutBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			sibling = cand
			siblingPath, _ = cache.Path(cand.ContentHash)
			break
		}
	}
	if siblingPath == "" {
		t.Fatal("failed to find sibling in same aa shard")
	}
	if err := os.Chtimes(siblingPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	res, err = cache.Prune(PruneOptions{MaxBytes: 1, TargetBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("sibling prune removed = %d, want 1", res.Removed)
	}
	if _, err := os.Stat(filepath.Dir(siblingPath)); !os.IsNotExist(err) {
		t.Fatalf("empty sibling bb dir was not removed: err=%v", err)
	}
	if _, err := os.Stat(stayAA); err != nil {
		t.Fatalf("shared aa dir should still exist: %v", err)
	}
	if !cache.Exists(stay.ContentHash) || cache.Exists(sibling.ContentHash) {
		t.Fatalf("unexpected cache state after sibling prune")
	}
}

func TestPruneRemovesStaleTempFilesAndKeepsFresh(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := filepath.Join(cache.Root(), "tmp")
	stalePath := filepath.Join(tmpDir, "object-stale")
	freshPath := filepath.Join(tmpDir, "object-fresh")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshPath, []byte("fresh"), 0o400); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stalePath, old, old); err != nil {
		t.Fatal(err)
	}

	if _, err := cache.Prune(PruneOptions{MaxBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("stale temp file still exists: err=%v", err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("fresh temp file was removed: %v", err)
	}
}

func TestPruneIgnoresStrayEntriesInObjects(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("valid-object"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := cache.Path(obj.ContentHash)
	bbDir := filepath.Dir(p)
	aaDir := filepath.Dir(bbDir)
	shaDir := filepath.Dir(aaDir)
	aa := filepath.Base(aaDir)
	bb := filepath.Base(bbDir)

	// Create stray files and a 64-char directory matching the prefix.
	if err := os.WriteFile(filepath.Join(shaDir, "stray-top"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aaDir, "stray-mid"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bbDir, "short-name"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bbDir, strings.Repeat("z", 64)), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(bbDir, aa+bb+strings.Repeat("0", 60)), 0o700); err != nil {
		t.Fatal(err)
	}

	count, totalBytes, err := cache.Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if count != 1 || totalBytes != obj.Size {
		t.Fatalf("Usage = (%d, %d), want (1, %d)", count, totalBytes, obj.Size)
	}
}

func TestConcurrentPutBytesAndPrune(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate objects and backdate them so Prune actively deletes
	// objects and their empty bb/aa shard dirs while writers re-insert
	// into those exact same shard directories.
	const numPayloads = 60
	payloads := make([][]byte, numPayloads)
	paths := make([]string, numPayloads)
	stale := time.Now().Add(-48 * time.Hour)
	for i := 0; i < numPayloads; i++ {
		payloads[i] = bytes.Repeat([]byte(fmt.Sprintf("concurrent-%02d-", i)), 16)
		obj, err := cache.PutBytes(payloads[i])
		if err != nil {
			t.Fatal(err)
		}
		p, err := cache.Path(obj.ContentHash)
		if err != nil {
			t.Fatal(err)
		}
		paths[i] = p
		if err := os.Chtimes(p, stale, stale); err != nil {
			t.Fatal(err)
		}
	}

	var done atomic.Bool
	var prunedTotal atomic.Int64
	errCh := make(chan error, 64)
	var wg sync.WaitGroup

	// Pruner goroutines repeatedly prune and remove empty shard dirs.
	for p := 0; p < 2; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				res, err := cache.Prune(PruneOptions{MaxBytes: 1, TargetBytes: 1})
				if err != nil {
					errCh <- fmt.Errorf("Prune: %w", err)
					return
				}
				prunedTotal.Add(res.Removed)
			}
		}()
	}

	// Aging helper periodically backdates existing objects so Prune keeps
	// racing with writers to remove shard directories throughout the test.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !done.Load() {
			for _, p := range paths {
				_ = os.Chtimes(p, stale, stale)
			}
		}
	}()

	// Writer goroutines repeatedly PutBytes the same payloads (hitting shard
	// dirs being concurrently removed by Prune) plus unique payloads.
	var writerWG sync.WaitGroup
	for w := 0; w < 4; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for round := 0; round < 40; round++ {
				idx := (id*17 + round) % numPayloads
				if _, err := cache.PutBytes(payloads[idx]); err != nil {
					errCh <- fmt.Errorf("PutBytes(shared): %w", err)
					return
				}
				unique := []byte(fmt.Sprintf("unique-w%d-r%d", id, round))
				if _, err := cache.PutBytes(unique); err != nil {
					errCh <- fmt.Errorf("PutBytes(unique): %w", err)
					return
				}
			}
		}(w)
	}

	writerWG.Wait()
	done.Store(true)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	if prunedTotal.Load() == 0 {
		t.Fatal("expected Prune to remove at least some objects during concurrency test")
	}

	// Verify cache remains healthy after concurrent PutBytes + Prune.
	for i := 0; i < 10; i++ {
		obj, err := cache.PutBytes(payloads[i])
		if err != nil {
			t.Fatalf("post-test PutBytes(%d): %v", i, err)
		}
		got, err := cache.Read(obj.ContentHash)
		if err != nil || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("post-test Read(%d): mismatch err=%v", i, err)
		}
	}
	assertDirEmpty(t, filepath.Join(cache.Root(), "tmp"))
}

func BenchmarkPrune(b *testing.B) {
	cache, err := New(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const numObjects = 1000
	stale := time.Now().Add(-48 * time.Hour)
	buf := make([]byte, 128)
	for i := 0; i < numObjects; i++ {
		binary.LittleEndian.PutUint64(buf, uint64(i))
		obj, err := cache.PutBytes(buf)
		if err != nil {
			b.Fatal(err)
		}
		p, err := cache.Path(obj.ContentHash)
		if err != nil {
			b.Fatal(err)
		}
		if err := os.Chtimes(p, stale, stale); err != nil {
			b.Fatal(err)
		}
	}

	b.Run("Scan", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			res, err := cache.Prune(PruneOptions{MaxBytes: 1 << 30})
			if err != nil {
				b.Fatal(err)
			}
			if res.Objects != numObjects {
				b.Fatalf("objects = %d, want %d", res.Objects, numObjects)
			}
		}
	})

	b.Run("DryRunEvict", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			res, err := cache.Prune(PruneOptions{MaxBytes: 1024, TargetBytes: 512, DryRun: true})
			if err != nil {
				b.Fatal(err)
			}
			if res.Removed == 0 {
				b.Fatal("expected dry-run removals")
			}
		}
	})
}
