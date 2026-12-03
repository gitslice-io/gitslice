package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/blame"
)

func TestObjectStorePutGetRangeDeleteAndConcurrency(t *testing.T) {
	ctx := context.Background()
	store := NewObjectStore()

	if _, err := store.Get(ctx, "missing", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing Get err = %v, want os.ErrNotExist", err)
	}

	payload := []byte("abcdefghij")
	if err := store.Put(ctx, "k1", bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Propagates reader errors.
	boom := errors.New("read failed")
	if err := store.Put(ctx, "k-err", failingReader{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("failing Put err = %v, want %v", err, boom)
	}

	// Negative offset rejected.
	if _, err := store.Get(ctx, "k1", -1, 5); err == nil {
		t.Fatal("expected error for negative offset")
	}

	// Full read, middle range, clamped range, and past-EOF range.
	assertRead := func(offset, length int64, want string) {
		t.Helper()
		rc, err := store.Get(ctx, "k1", offset, length)
		if err != nil {
			t.Fatalf("Get(%d,%d): %v", offset, length, err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != want {
			t.Fatalf("Get(%d,%d) = %q, want %q", offset, length, got, want)
		}
	}
	assertRead(0, 0, "abcdefghij")
	assertRead(2, 4, "cdef")
	assertRead(7, 100, "hij")
	assertRead(100, 5, "")

	// Delete removes object and is idempotent.
	if err := store.Delete(ctx, "k1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, "k1", 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get after Delete err = %v, want os.ErrNotExist", err)
	}
	if err := store.Delete(ctx, "k1"); err != nil {
		t.Fatalf("idempotent Delete: %v", err)
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", id%4)
			val := []byte(fmt.Sprintf("val-%d", id))
			_ = store.Put(ctx, key, bytes.NewReader(val))
			if rc, err := store.Get(ctx, key, 0, 0); err == nil {
				_, _ = io.ReadAll(rc)
				_ = rc.Close()
			}
		}(i)
	}
	wg.Wait()
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestMetaStoreRefCASConcurrency(t *testing.T) {
	ctx := context.Background()
	meta := NewMetaStore()

	if _, err := meta.GetRef(ctx, "refs/main"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("missing GetRef err = %v, want vfs.ErrNotFound", err)
	}

	// Non-empty expectedCommitID on a missing ref must conflict.
	if err := meta.CompareAndSwapRef(ctx, "refs/main", "nonexistent", vfs.Ref{Name: "refs/main", CommitID: "c1"}); !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("CAS on missing ref with non-empty expected = %v, want vfs.ErrConflict", err)
	}

	// 10 rounds x 32 goroutines racing on the same expected head:
	// strictly 1 goroutine may win each generation.
	const workers = 32
	expected := ""
	for round := 1; round <= 10; round++ {
		var wins atomic.Int32
		var winnerID atomic.Value
		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				nextID := fmt.Sprintf("r%d-w%d", round, id)
				err := meta.CompareAndSwapRef(ctx, "refs/main", expected, vfs.Ref{
					Name:      "refs/main",
					CommitID:  nextID,
					Version:   int64(round),
					UpdatedAt: time.Now().UTC(),
				})
				if err == nil {
					wins.Add(1)
					winnerID.Store(nextID)
				} else if !errors.Is(err, vfs.ErrConflict) {
					t.Errorf("unexpected CAS error: %v", err)
				}
			}(w)
		}
		close(start)
		wg.Wait()

		if wins.Load() != 1 {
			t.Fatalf("round %d: expected exactly 1 CAS winner, got %d", round, wins.Load())
		}
		ref, err := meta.GetRef(ctx, "refs/main")
		if err != nil {
			t.Fatalf("round %d GetRef: %v", round, err)
		}
		if ref.CommitID != winnerID.Load().(string) || ref.Version != int64(round) {
			t.Fatalf("round %d ref = %+v, want commit=%v version=%d", round, ref, winnerID.Load(), round)
		}
		expected = ref.CommitID
	}
}

func TestMetaStoreDefensiveCopiesAndSnapshots(t *testing.T) {
	ctx := context.Background()
	meta := NewMetaStore()

	if _, err := meta.GetCommit(ctx, "missing"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("missing GetCommit err = %v, want vfs.ErrNotFound", err)
	}

	parents := []string{"p0"}
	paths := []string{"/a.txt"}
	changes := []vfs.FileChange{{Path: "/a.txt", Kind: vfs.ChangeAdded}}
	if err := meta.PutCommit(ctx, vfs.Commit{
		ID:           "c1",
		ParentIDs:    parents,
		ChangedPaths: paths,
	}, changes); err != nil {
		t.Fatal(err)
	}

	// Mutating caller slices after PutCommit must not affect stored state.
	parents[0] = "MUTATED"
	paths[0] = "/MUTATED"
	changes[0].Path = "/MUTATED"

	got, err := meta.GetCommit(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentIDs[0] != "p0" || got.ChangedPaths[0] != "/a.txt" {
		t.Fatalf("PutCommit did not defensively copy slices: %+v", got)
	}

	// Mutating returned slices from GetCommit / GetCommits / FileChanges must not affect stored state.
	got.ParentIDs[0] = "TAMPERED"
	got.ChangedPaths[0] = "/TAMPERED"
	gotChanges, err := meta.FileChanges(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	gotChanges[0].Path = "/TAMPERED"

	batch, err := meta.GetCommits(ctx, []string{"c1", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch["c1"].ParentIDs[0] != "p0" || batch["c1"].ChangedPaths[0] != "/a.txt" {
		t.Fatalf("GetCommit mutated stored commit: %+v", batch)
	}
	batch["c1"].ParentIDs[0] = "TAMPERED2"

	again, err := meta.GetCommit(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if again.ParentIDs[0] != "p0" {
		t.Fatalf("GetCommits mutated stored commit: %+v", again)
	}
	againChanges, err := meta.FileChanges(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if againChanges[0].Path != "/a.txt" {
		t.Fatalf("FileChanges mutated stored slice: %+v", againChanges)
	}

	// Blame snapshot get/put/missing + defensive Ranges copy.
	if _, err := meta.GetBlameSnapshot(ctx, "c1", "/a.txt"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("missing snapshot err = %v, want vfs.ErrNotFound", err)
	}
	ranges := []blame.Range{{StartLine: 1, LineCount: 3, CommitID: "c1"}}
	if err := meta.PutBlameSnapshot(ctx, blame.Snapshot{
		CommitID:    "c1",
		Path:        "/a.txt",
		ContentHash: "sha256:aaa",
		LineCount:   3,
		Ranges:      ranges,
	}); err != nil {
		t.Fatal(err)
	}
	ranges[0].CommitID = "MUTATED"

	snap, err := meta.GetBlameSnapshot(ctx, "c1", "/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Ranges[0].CommitID != "c1" {
		t.Fatalf("PutBlameSnapshot did not copy Ranges: %+v", snap.Ranges)
	}
	snap.Ranges[0].CommitID = "TAMPERED"

	snap2, err := meta.GetBlameSnapshot(ctx, "c1", "/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if snap2.Ranges[0].CommitID != "c1" {
		t.Fatalf("GetBlameSnapshot did not copy Ranges: %+v", snap2.Ranges)
	}
}
