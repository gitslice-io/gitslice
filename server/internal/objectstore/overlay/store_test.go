package overlay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/server/storage"
)

type readOnlyGuardStore struct {
	inner    objectstore.Store
	putCalls atomic.Int32
	delCalls atomic.Int32
}

func (g *readOnlyGuardStore) Put(ctx context.Context, key string, r io.Reader) error {
	g.putCalls.Add(1)
	return errors.New("read-only fallback must never receive Put")
}

func (g *readOnlyGuardStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return g.inner.Get(ctx, key, offset, length)
}

func (g *readOnlyGuardStore) Delete(ctx context.Context, key string) error {
	g.delCalls.Add(1)
	return errors.New("read-only fallback must never receive Delete")
}

func TestOverlayStoreIsolatesWritesAndDeletes(t *testing.T) {
	ctx := context.Background()
	backingFS, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New(backing): %v", err)
	}
	if err := backingFS.Put(ctx, "trees/prod_tree", bytes.NewReader([]byte("prod-tree-bytes"))); err != nil {
		t.Fatalf("seed backing: %v", err)
	}
	if err := backingFS.Put(ctx, "blobs/shared", bytes.NewReader([]byte("v1-from-prod"))); err != nil {
		t.Fatalf("seed shared: %v", err)
	}

	writableFS, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New(writable): %v", err)
	}
	guard := &readOnlyGuardStore{inner: backingFS}
	ov := Wrap(writableFS, guard)

	// 1. Read untouched object from read-only fallback.
	readAll := func(key string) string {
		t.Helper()
		rc, err := ov.Get(ctx, key, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s): %v", key, err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", key, err)
		}
		return string(b)
	}
	if got := readAll("trees/prod_tree"); got != "prod-tree-bytes" {
		t.Fatalf("Get(trees/prod_tree) = %q, want prod-tree-bytes", got)
	}

	// 2. Put new object and overwrite existing key go ONLY to writable overlay.
	if err := ov.Put(ctx, "trees/new_fork_root", bytes.NewReader([]byte("staging-root"))); err != nil {
		t.Fatalf("Put(new): %v", err)
	}
	if err := ov.Put(ctx, "blobs/shared", bytes.NewReader([]byte("v2-in-overlay"))); err != nil {
		t.Fatalf("Put(overwrite): %v", err)
	}
	if got := readAll("trees/new_fork_root"); got != "staging-root" {
		t.Fatalf("Get(new) = %q", got)
	}
	if got := readAll("blobs/shared"); got != "v2-in-overlay" {
		t.Fatalf("Get(shared) = %q, want v2-in-overlay", got)
	}

	// 3. Copy from fallback writes only to overlay.
	if err := ov.Copy(ctx, "trees/copied", "trees/prod_tree"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if got := readAll("trees/copied"); got != "prod-tree-bytes" {
		t.Fatalf("Get(copied) = %q", got)
	}

	// 4. Delete tombstones locally without touching backing store.
	if err := ov.Delete(ctx, "trees/prod_tree"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ov.Get(ctx, "trees/prod_tree", 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get after Delete err = %v, want ErrNotFound", err)
	}

	// 5. Verify backing store was NEVER mutated.
	if guard.putCalls.Load() != 0 || guard.delCalls.Load() != 0 {
		t.Fatalf("backing store mutated: puts=%d deletes=%d", guard.putCalls.Load(), guard.delCalls.Load())
	}
	rc, err := backingFS.Get(ctx, "blobs/shared", 0, 0)
	if err != nil {
		t.Fatalf("backingFS.Get(blobs/shared): %v", err)
	}
	orig, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(orig) != "v1-from-prod" {
		t.Fatalf("backing store content changed to %q", string(orig))
	}
}
