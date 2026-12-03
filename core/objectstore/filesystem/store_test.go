package filesystem

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNewValidation(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("expected error for empty root")
	}

	root := filepath.Join(t.TempDir(), "nested", "objects")
	store, err := New(root)
	if err != nil {
		t.Fatalf("New nested root: %v", err)
	}
	if store == nil {
		t.Fatal("expected non-nil store")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected root directory to exist, err=%v", err)
	}
}

func TestPutGetRangeAndIdempotency(t *testing.T) {
	ctx := context.Background()
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const key = "blobs/sha256/ab/cd/abcdef"
	payload := []byte("0123456789abcdefghij")

	if err := store.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Idempotent re-Put should keep the original immutable content.
	if err := store.Put(ctx, key, strings.NewReader("OVERWRITTEN")); err != nil {
		t.Fatalf("second Put: %v", err)
	}

	// Full read (offset=0, length=0).
	got := readObject(t, store, key, 0, 0)
	if !bytes.Equal(got, payload) {
		t.Fatalf("full Get = %q, want %q", got, payload)
	}

	// Leading slash normalizes to the same key.
	got = readObject(t, store, "/"+key, 0, 0)
	if !bytes.Equal(got, payload) {
		t.Fatalf("leading slash Get = %q, want %q", got, payload)
	}

	// Middle slice read.
	got = readObject(t, store, key, 5, 6)
	if string(got) != "56789a" {
		t.Fatalf("slice Get(5,6) = %q, want %q", got, "56789a")
	}

	// Offset with length=0 reads until EOF.
	got = readObject(t, store, key, 15, 0)
	if string(got) != "fghij" {
		t.Fatalf("tail Get(15,0) = %q, want %q", got, "fghij")
	}

	// Offset + length past EOF clamps to EOF.
	got = readObject(t, store, key, 16, 100)
	if string(got) != "ghij" {
		t.Fatalf("clamped Get(16,100) = %q, want %q", got, "ghij")
	}

	// Offset past EOF returns empty stream.
	got = readObject(t, store, key, 100, 10)
	if len(got) != 0 {
		t.Fatalf("past-EOF Get(100,10) = %q, want empty", got)
	}

	// Missing key returns os.ErrNotExist.
	if _, err := store.Get(ctx, "blobs/sha256/missing", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing Get err = %v, want os.ErrNotExist", err)
	}
}

func TestCopyAndDelete(t *testing.T) {
	ctx := context.Background()
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const src = "blobs/src/item"
	const dst = "blobs/dst/nested/item"
	if err := store.Put(ctx, src, strings.NewReader("copy-me")); err != nil {
		t.Fatal(err)
	}

	// Copy to new destination.
	if err := store.Copy(ctx, dst, src); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if got := string(readObject(t, store, dst, 0, 0)); got != "copy-me" {
		t.Fatalf("copied value = %q, want copy-me", got)
	}

	// Copy to already-existing destination is a no-op.
	if err := store.Copy(ctx, dst, src); err != nil {
		t.Fatalf("idempotent Copy: %v", err)
	}

	// Copy onto itself succeeds when key exists.
	if err := store.Copy(ctx, src, src); err != nil {
		t.Fatalf("self Copy: %v", err)
	}

	// Copy from missing source fails with os.ErrNotExist.
	if err := store.Copy(ctx, "blobs/dst/other", "blobs/src/missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing src Copy err = %v, want os.ErrNotExist", err)
	}

	// Copy onto itself fails if missing.
	if err := store.Copy(ctx, "blobs/src/missing", "blobs/src/missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing self Copy err = %v, want os.ErrNotExist", err)
	}

	// Delete removes the source without breaking the hard-linked destination.
	if err := store.Delete(ctx, src); err != nil {
		t.Fatalf("Delete src: %v", err)
	}
	if _, err := store.Get(ctx, src, 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get after Delete err = %v, want os.ErrNotExist", err)
	}
	if got := string(readObject(t, store, dst, 0, 0)); got != "copy-me" {
		t.Fatalf("dst after src Delete = %q, want copy-me", got)
	}

	// Delete is idempotent for missing keys.
	if err := store.Delete(ctx, src); err != nil {
		t.Fatalf("idempotent Delete: %v", err)
	}
}

func TestInvalidKeysRejected(t *testing.T) {
	ctx := context.Background()
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	badKeys := []string{
		"",
		"/",
		".",
		"..",
		"../escape",
		"a/../../etc/passwd",
		"//etc/passwd",
	}
	for _, key := range badKeys {
		if err := store.Put(ctx, key, strings.NewReader("x")); err == nil {
			t.Errorf("Put(%q) succeeded, want error", key)
		}
		if _, err := store.Get(ctx, key, 0, 0); err == nil {
			t.Errorf("Get(%q) succeeded, want error", key)
		}
		if err := store.Delete(ctx, key); err == nil {
			t.Errorf("Delete(%q) succeeded, want error", key)
		}
		if err := store.Copy(ctx, key, "valid/src"); err == nil {
			t.Errorf("Copy(dst=%q) succeeded, want error", key)
		}
		if err := store.Copy(ctx, "valid/dst", key); err == nil {
			t.Errorf("Copy(src=%q) succeeded, want error", key)
		}
	}
}

func TestContextCancellationDuringPutAndIOAcquire(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Already cancelled context fails during readerWithContext.Read and cleans up temp file.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Fill ioSem to verify acquireIO respects ctx.Done().
	for i := 0; i < cap(store.ioSem); i++ {
		store.ioSem <- struct{}{}
	}
	if err := store.Put(ctx, "blobs/blocked", strings.NewReader("data")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put with full sem + canceled ctx = %v, want context.Canceled", err)
	}
	if err := store.Copy(ctx, "blobs/b", "blobs/a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy with full sem + canceled ctx = %v, want context.Canceled", err)
	}
	for i := 0; i < cap(store.ioSem); i++ {
		<-store.ioSem
	}

	// Cancel mid-read: Put fails with context.Canceled and leaves neither target nor temp file.
	midCtx, midCancel := context.WithCancel(context.Background())
	r := &cancelingReader{cancel: midCancel, data: []byte("partial")}
	if err := store.Put(midCtx, "blobs/cancelled", r); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put mid-cancel = %v, want context.Canceled", err)
	}
	if _, err := store.Get(context.Background(), "blobs/cancelled", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled target should not exist, err=%v", err)
	}
	entries, err := os.ReadDir(filepath.Join(store.root, "blobs"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp files cleaned up, found %d entries", len(entries))
	}
}

type cancelingReader struct {
	cancel context.CancelFunc
	data   []byte
	reads  int
}

func (c *cancelingReader) Read(p []byte) (int, error) {
	if c.reads == 0 {
		c.reads++
		n := copy(p, c.data)
		c.cancel()
		return n, nil
	}
	return 0, io.EOF
}

func TestConcurrentPutGetCopy(t *testing.T) {
	ctx := context.Background()
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	sharedPayload := bytes.Repeat([]byte("concurrent-blob-data-"), 256)

	// 16 goroutines racing to Put the exact same key and distinct keys simultaneously.
	var wg sync.WaitGroup
	errs := make(chan error, workers*3)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if err := store.Put(ctx, "blobs/shared/key", bytes.NewReader(sharedPayload)); err != nil {
				errs <- err
				return
			}
			uniqueKey := filepath.Join("blobs/unique", string(rune('a'+id)))
			uniquePayload := []byte("worker-" + string(rune('a'+id)))
			if err := store.Put(ctx, uniqueKey, bytes.NewReader(uniquePayload)); err != nil {
				errs <- err
				return
			}
			if err := store.Copy(ctx, "blobs/copied/shared", "blobs/shared/key"); err != nil {
				errs <- err
				return
			}
			rc, err := store.Get(ctx, "blobs/shared/key", 0, 0)
			if err != nil {
				errs <- err
				return
			}
			got, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				errs <- readErr
				return
			}
			if !bytes.Equal(got, sharedPayload) {
				errs <- errors.New("shared payload mismatch")
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent op failed: %v", err)
	}
}

func readObject(t *testing.T, store *Store, key string, offset, length int64) []byte {
	t.Helper()
	rc, err := store.Get(context.Background(), key, offset, length)
	if err != nil {
		t.Fatalf("Get(%q, %d, %d): %v", key, offset, length, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%q): %v", key, err)
	}
	return data
}
