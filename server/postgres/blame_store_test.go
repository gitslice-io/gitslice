package postgres

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

func TestBlameSnapshotStore(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	blames := store.Blames()
	owners := []string{"sha256:a", "sha256:a", "sha256:b", "sha256:a", "sha256:c", "sha256:c"}
	snapshot := storage.BlameSnapshot{CommitID: "sha256:c", Path: "/acme/payment/big.go", ContentHash: "sha256:content", Owners: owners}
	if err := blames.PutBlameSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	// Storing it again keeps the first.
	again := snapshot
	again.Owners = []string{"sha256:x"}
	if err := blames.PutBlameSnapshot(ctx, again); err != nil {
		t.Fatal(err)
	}
	got, err := blames.BlameSnapshots(ctx, []string{"sha256:c", "sha256:missing"})
	if err != nil {
		t.Fatal(err)
	}
	read := got["sha256:c"]["/acme/payment/big.go"]
	if read == nil || read.ContentHash != "sha256:content" || read.Truncated || strings.Join(read.Owners, ",") != strings.Join(owners, ",") || len(got) != 1 {
		t.Fatalf("snapshots = %+v", got)
	}
	empty, err := blames.BlameSnapshots(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("no ids: %v, %v", empty, err)
	}
}

func TestBlameSnapshotEncodingIsCompact(t *testing.T) {
	t.Parallel()
	owners := make([]string, 14000)
	for i := range owners {
		owners[i] = "sha256:" + strings.Repeat(string(rune('a'+i/1000)), 64)
	}
	data, err := encodeBlameSnapshot(storage.BlameSnapshot{Owners: owners})
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 4096 {
		t.Fatalf("a 14,000-line snapshot in 14 runs takes %d bytes", len(data))
	}
	decoded, err := decodeBlameSnapshot("c", "/p", data)
	if err != nil || strings.Join(decoded.Owners, ",") != strings.Join(owners, ",") {
		t.Fatalf("round trip: %v", err)
	}
}

type countingObjectStore struct {
	objectstore.Store
	gets atomic.Int64
}

func (c *countingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	c.gets.Add(1)
	return c.Store.Get(ctx, key, offset, length)
}

func TestBlameSnapshotsForPathsAndSingleLookupAvoidUnrelatedObjects(t *testing.T) {
	t.Parallel()
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	counting := &countingObjectStore{Store: fsStore}
	store.SetLogObjectStore(counting)

	blames := store.Blames()
	var pathBlames storage.PathBlameStore = blames

	// Store 10 snapshots in the same commit: 1 target file and 9 unrelated files.
	if err := blames.PutBlameSnapshot(ctx, storage.BlameSnapshot{
		CommitID:    "sha256:bulk",
		Path:        "/acme/app/target.go",
		ContentHash: "sha256:target",
		Owners:      []string{"sha256:a", "sha256:b"},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		if err := blames.PutBlameSnapshot(ctx, storage.BlameSnapshot{
			CommitID:    "sha256:bulk",
			Path:        "/acme/app/unrelated_" + string(rune('a'+i)) + ".go",
			ContentHash: "sha256:other",
			Owners:      []string{"sha256:a"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// BlameSnapshotsForPaths should fetch ONLY the requested path's object (1 Get, not 10).
	counting.gets.Store(0)
	got, err := pathBlames.BlameSnapshotsForPaths(ctx, []string{"sha256:bulk"}, []string{"/acme/app/target.go"})
	if err != nil {
		t.Fatalf("BlameSnapshotsForPaths: %v", err)
	}
	if len(got["sha256:bulk"]) != 1 || got["sha256:bulk"]["/acme/app/target.go"] == nil {
		t.Fatalf("unexpected snapshots map: %+v", got)
	}
	if gotGets := counting.gets.Load(); gotGets != 1 {
		t.Fatalf("BlameSnapshotsForPaths issued %d object-store Gets, want 1", gotGets)
	}

	// Direct single-snapshot lookup fetches 1 object on hit and 0 on miss.
	counting.gets.Store(0)
	single, err := pathBlames.BlameSnapshot(ctx, "sha256:bulk", "/acme/app/target.go")
	if err != nil {
		t.Fatalf("BlameSnapshot hit: %v", err)
	}
	if single == nil || single.ContentHash != "sha256:target" || strings.Join(single.Owners, ",") != "sha256:a,sha256:b" {
		t.Fatalf("BlameSnapshot hit = %+v", single)
	}
	if gotGets := counting.gets.Load(); gotGets != 1 {
		t.Fatalf("BlameSnapshot hit issued %d object-store Gets, want 1", gotGets)
	}

	counting.gets.Store(0)
	miss, err := pathBlames.BlameSnapshot(ctx, "sha256:bulk", "/acme/app/missing.go")
	if err != nil || miss != nil {
		t.Fatalf("BlameSnapshot miss = (%+v, %v), want (nil, nil)", miss, err)
	}
	if gotGets := counting.gets.Load(); gotGets != 0 {
		t.Fatalf("BlameSnapshot miss issued %d object-store Gets, want 0", gotGets)
	}
}
