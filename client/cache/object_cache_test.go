package cache

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"gitslice.io/gitslice/core/objectid"
)

func TestObjectCacheDeduplicatesAcrossWorkspaceFiles(t *testing.T) {
	cache, err := New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	firstWorkspace := t.TempDir()
	secondWorkspace := t.TempDir()
	content := []byte("package payment\nconst Shared = true\n")
	firstPath := filepath.Join(firstWorkspace, "shared.go")
	secondPath := filepath.Join(secondWorkspace, "copy.go")
	if err := os.WriteFile(firstPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, content, 0o644); err != nil {
		t.Fatal(err)
	}

	first, err := cache.PutFile(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.PutFile(secondPath)
	if err != nil {
		t.Fatal(err)
	}
	if first.ContentHash != second.ContentHash {
		t.Fatalf("content hashes differ: %s vs %s", first.ContentHash, second.ContentHash)
	}
	if first.ContentHash != objectid.RawContentHash(content) {
		t.Fatalf("unexpected content hash %s", first.ContentHash)
	}

	got, err := cache.Read(first.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("unexpected cached bytes: %q", string(got))
	}
}

func TestObjectPathRejectsUnsafeHashes(t *testing.T) {
	if _, err := ObjectPath("sha256:../bad"); err == nil {
		t.Fatal("expected invalid hash to be rejected")
	}
	if _, err := ObjectPath("md5:abcdef"); err == nil {
		t.Fatal("expected unsupported algorithm to be rejected")
	}
}

func TestObjectCacheTightensPermissionsAndSkipsTempOnPutBytesHit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cache, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for _, dir := range []string{root, filepath.Join(root, "objects"), filepath.Join(root, "tmp")} {
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o700 {
				t.Fatalf("%s perm = %#o, want 0700", dir, got)
			}
		}
	}

	data := []byte("cached payload\n")
	obj, err := cache.PutBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	// Make tmp read-only to prove a PutBytes hit never creates a temp file.
	tmpDir := filepath.Join(root, "tmp")
	if err := os.Chmod(tmpDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(tmpDir, 0o700)

	hit, err := cache.PutBytes(data)
	if err != nil {
		t.Fatalf("PutBytes cache hit created temp file instead of returning immediately: %v", err)
	}
	if hit != obj {
		t.Fatalf("PutBytes hit = %+v, want %+v", hit, obj)
	}
}

type smallChunkReader struct {
	data  []byte
	chunk int
}

func (r *smallChunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := r.chunk
	if n > len(p) {
		n = len(p)
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected %s to be empty, found %d entries", dir, len(entries))
	}
}

func TestObjectPermissionsAreReadOnlyAndCleanupWorks(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	bytesPayload := []byte("read-only-put-bytes")
	obj1, err := cache.PutBytes(bytesPayload)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := cache.Path(obj1.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if got := info.Mode().Perm(); got&0o222 != 0 {
			t.Fatalf("PutBytes object perm = %#o, want read-only", got)
		}
	} else if got := info.Mode().Perm(); got != 0o400 {
		t.Fatalf("PutBytes object perm = %#o, want 0400", got)
	}

	readerPayload := []byte("read-only-put-reader")
	obj2, err := cache.PutReader(bytes.NewReader(readerPayload))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := cache.Path(obj2.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(p2)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if got := info.Mode().Perm(); got&0o222 != 0 {
			t.Fatalf("PutReader object perm = %#o, want read-only", got)
		}
	} else if got := info.Mode().Perm(); got != 0o400 {
		t.Fatalf("PutReader object perm = %#o, want 0400", got)
	}

	// PutReader cache hit creates a 0400 temp file and removes it via defer.
	obj2Hit, err := cache.PutReader(bytes.NewReader(readerPayload))
	if err != nil {
		t.Fatalf("PutReader dedup hit failed: %v", err)
	}
	if obj2Hit != obj2 {
		t.Fatalf("PutReader hit = %+v, want %+v", obj2Hit, obj2)
	}
	assertDirEmpty(t, filepath.Join(cache.Root(), "tmp"))

	// Removing a read-only object inside its shard dir must succeed, and
	// re-inserting into the existing shard dir must also succeed.
	if err := removeCacheFile(p1); err != nil {
		t.Fatalf("removeCacheFile(0400 object) failed: %v", err)
	}
	reObj1, err := cache.PutBytes(bytesPayload)
	if err != nil {
		t.Fatalf("PutBytes into warm shard dir failed: %v", err)
	}
	if reObj1 != obj1 {
		t.Fatalf("re-inserted obj = %+v, want %+v", reObj1, obj1)
	}
	info, err = os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if got := info.Mode().Perm(); got&0o222 != 0 {
			t.Fatalf("re-inserted object perm = %#o, want read-only", got)
		}
	} else if got := info.Mode().Perm(); got != 0o400 {
		t.Fatalf("re-inserted object perm = %#o, want 0400", got)
	}
	assertDirEmpty(t, filepath.Join(cache.Root(), "tmp"))
}

func TestMissingTmpDirRecovery(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := filepath.Join(cache.Root(), "tmp")

	// Remove tmp/ before PutBytes and confirm recovery.
	if err := os.RemoveAll(tmpDir); err != nil {
		t.Fatal(err)
	}
	data1 := []byte("recovered-put-bytes")
	obj1, err := cache.PutBytes(data1)
	if err != nil {
		t.Fatalf("PutBytes after removing tmp/: %v", err)
	}
	info, err := os.Stat(tmpDir)
	if err != nil {
		t.Fatalf("tmp/ was not recreated: %v", err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("recreated tmp/ perm = %#o, want 0700", got)
		}
	}
	got1, err := cache.Read(obj1.ContentHash)
	if err != nil || !bytes.Equal(got1, data1) {
		t.Fatalf("Read after PutBytes recovery: got %q, err %v", got1, err)
	}

	// Remove tmp/ before PutReader and confirm recovery with >64KiB payload.
	if err := os.RemoveAll(tmpDir); err != nil {
		t.Fatal(err)
	}
	data2 := bytes.Repeat([]byte("0123456789abcdef"), 10*1024) // 160 KiB
	obj2, err := cache.PutReader(bytes.NewReader(data2))
	if err != nil {
		t.Fatalf("PutReader after removing tmp/: %v", err)
	}
	info, err = os.Stat(tmpDir)
	if err != nil {
		t.Fatalf("tmp/ was not recreated by PutReader: %v", err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("recreated tmp/ perm = %#o, want 0700", got)
		}
	}
	assertDirEmpty(t, tmpDir)
	got2, err := cache.Read(obj2.ContentHash)
	if err != nil || !bytes.Equal(got2, data2) {
		t.Fatalf("Read after PutReader recovery: len=%d err=%v", len(got2), err)
	}
}

func TestPutReaderBufferingSmallAndLargePayloads(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sizes := []int{0, 17, 64 * 1024, 200*1024 + 13}
	for _, sz := range sizes {
		payload := make([]byte, sz)
		for i := range payload {
			payload[i] = byte((i*31 + sz) & 0xff)
		}
		var r io.Reader = bytes.NewReader(payload)
		if sz <= 64*1024 {
			r = &smallChunkReader{data: payload, chunk: 7}
		}
		obj, err := cache.PutReader(r)
		if err != nil {
			t.Fatalf("PutReader(size=%d): %v", sz, err)
		}
		if obj.Size != int64(sz) {
			t.Fatalf("size=%d: got obj.Size=%d", sz, obj.Size)
		}
		if want := objectid.RawContentHash(payload); obj.ContentHash != want {
			t.Fatalf("size=%d: hash=%s want=%s", sz, obj.ContentHash, want)
		}
		got, err := cache.Read(obj.ContentHash)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("size=%d: Read mismatch (len=%d err=%v)", sz, len(got), err)
		}
	}
	assertDirEmpty(t, filepath.Join(cache.Root(), "tmp"))
}

func TestPutBytesConcurrentSameAndDistinctObjects(t *testing.T) {
	cache, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				shared := []byte(fmt.Sprintf("shared-%d", i))
				if _, err := cache.PutBytes(shared); err != nil {
					errCh <- err
					return
				}
				unique := []byte(fmt.Sprintf("worker-%d-item-%d", id, i))
				if _, err := cache.PutBytes(unique); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent PutBytes failed: %v", err)
	}
	assertDirEmpty(t, filepath.Join(cache.Root(), "tmp"))
}

func BenchmarkPutBytes(b *testing.B) {
	b.Run("Miss", func(b *testing.B) {
		cache, err := New(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		buf := make([]byte, 4096)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			binary.LittleEndian.PutUint64(buf, uint64(i))
			if _, err := cache.PutBytes(buf); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Hit", func(b *testing.B) {
		cache, err := New(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		buf := bytes.Repeat([]byte("a"), 4096)
		if _, err := cache.PutBytes(buf); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := cache.PutBytes(buf); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkPutReader(b *testing.B) {
	cache, err := New(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 64*1024)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		binary.LittleEndian.PutUint64(buf, uint64(i))
		if _, err := cache.PutReader(bytes.NewReader(buf)); err != nil {
			b.Fatal(err)
		}
	}
}
