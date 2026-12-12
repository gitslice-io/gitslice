package memory

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestCacheStoreExactFallbackTTLAndEviction(t *testing.T) {
	ctx := context.Background()
	mem := New()
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}

	// Commit two snapshots with different keys under main.
	c1, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:            "acme",
		SliceID:            "sl_1",
		Slice:              sliceRef,
		MountName:          "cargo-target",
		Key:                "rust-linux-amd64-aaa",
		Scope:              storage.CacheScopeMain,
		RootTreeID:         "tree_1",
		TotalBytes:         1024,
		FileCount:          10,
		RetentionSeconds:   3600,
		MaxSnapshots:       3,
		CreatedBySubjectID: "subj_1",
		Now:                t0,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #1: %v", err)
	}
	c2, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:            "acme",
		SliceID:            "sl_1",
		Slice:              sliceRef,
		MountName:          "cargo-target",
		Key:                "rust-linux-amd64-bbb",
		Scope:              storage.CacheScopeMain,
		RootTreeID:         "tree_2",
		TotalBytes:         2048,
		FileCount:          20,
		RetentionSeconds:   7200,
		MaxSnapshots:       3,
		CreatedBySubjectID: "subj_1",
		Now:                t0.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #2: %v", err)
	}

	// Exact hit returns c1 even though c2 is newer.
	res, err := mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID:      "sl_1",
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-aaa",
		FallbackKeys: []string{"rust-linux-amd64-"},
		Scopes:       []string{storage.CacheScopeMain},
		Now:          t0.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("ResolveCache exact: %v", err)
	}
	if !res.Hit || !res.ExactMatch || res.Snapshot.GetId() != c1.Snapshot.GetId() || res.MatchedKey != "rust-linux-amd64-aaa" {
		t.Fatalf("unexpected exact hit: %+v", res)
	}

	// Fallback prefix hit returns newest matching snapshot (c2).
	res, err = mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID:      "sl_1",
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-ccc",
		FallbackKeys: []string{"rust-darwin-arm64-", "rust-linux-amd64-"},
		Scopes:       []string{storage.CacheScopeMain},
		Now:          t0.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("ResolveCache fallback: %v", err)
	}
	if !res.Hit || res.ExactMatch || res.Snapshot.GetId() != c2.Snapshot.GetId() || res.MatchedFallbackPrefix != "rust-linux-amd64-" {
		t.Fatalf("unexpected fallback hit: %+v", res)
	}

	// Advance clock past c1's 1h TTL (c1 expired, c2 still live).
	tAfter1h := t0.Add(3601 * time.Second)
	res, err = mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID:      "sl_1",
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-aaa",
		FallbackKeys: []string{"rust-linux-amd64-"},
		Scopes:       []string{storage.CacheScopeMain},
		Now:          tAfter1h,
	})
	if err != nil {
		t.Fatalf("ResolveCache after c1 expiry: %v", err)
	}
	if !res.Hit || res.ExactMatch || res.Snapshot.GetId() != c2.Snapshot.GetId() {
		t.Fatalf("expected expired c1 to fall back to live c2, got: %+v", res)
	}

	// Live root trees excludes expired tree_1 and keeps live tree_2.
	trees, err := mem.Caches.ListLiveCacheRootTrees(ctx, tAfter1h)
	if err != nil {
		t.Fatalf("ListLiveCacheRootTrees: %v", err)
	}
	if !reflect.DeepEqual(trees, []string{"tree_2"}) {
		t.Fatalf("live root trees = %v, want [tree_2]", trees)
	}

	// Commit with max_snapshots=2 prunes expired c1 and keeps c2 + new commits, then evicts oldest on overflow.
	c3, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		Slice:            sliceRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-ccc",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       "tree_3",
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
		Now:              tAfter1h,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #3: %v", err)
	}
	if c3.PrunedExpiredCount != 1 || c3.EvictedOverflowCount != 0 {
		t.Fatalf("c3 prune/evict = (%d, %d), want (1, 0)", c3.PrunedExpiredCount, c3.EvictedOverflowCount)
	}

	c4, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		Slice:            sliceRef,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-ddd",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       "tree_4",
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
		Now:              tAfter1h.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #4: %v", err)
	}
	if c4.PrunedExpiredCount != 0 || c4.EvictedOverflowCount != 1 {
		t.Fatalf("c4 prune/evict = (%d, %d), want (0, 1)", c4.PrunedExpiredCount, c4.EvictedOverflowCount)
	}

	// Only c4 and c3 should remain (c2 was oldest and evicted).
	list, err := mem.Caches.ListCacheSnapshots(ctx, storage.ListCacheSnapshotsFilter{
		SliceID:   "sl_1",
		MountName: "cargo-target",
		Now:       tAfter1h.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("ListCacheSnapshots: %v", err)
	}
	if len(list) != 2 || list[0].GetId() != c4.Snapshot.GetId() || list[1].GetId() != c3.Snapshot.GetId() {
		t.Fatalf("unexpected remaining snapshots: %+v", list)
	}

	// Cross-slice get/delete must return ErrNotFound.
	if _, err := mem.Caches.GetCacheSnapshot(ctx, "sl_other", c4.Snapshot.GetId()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-slice GetCacheSnapshot err = %v, want ErrNotFound", err)
	}
	if err := mem.Caches.DeleteCacheSnapshot(ctx, "sl_other", c4.Snapshot.GetId()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-slice DeleteCacheSnapshot err = %v, want ErrNotFound", err)
	}

	// Same-slice delete succeeds.
	if err := mem.Caches.DeleteCacheSnapshot(ctx, "sl_1", c4.Snapshot.GetId()); err != nil {
		t.Fatalf("DeleteCacheSnapshot: %v", err)
	}
}

func TestCacheStoreDraftVsMainIsolation(t *testing.T) {
	ctx := context.Background()
	mem := New()
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	mainSnap, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		SliceID: "sl_1", MountName: "target", Key: "k-shared", Scope: storage.CacheScopeMain,
		RootTreeID: "tree_main", RetentionSeconds: 3600, MaxSnapshots: 10, Now: t0,
	})
	if err != nil {
		t.Fatalf("commit main: %v", err)
	}
	draft1Snap, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		SliceID: "sl_1", MountName: "target", Key: "k-shared", Scope: "draft:cs_1",
		RootTreeID: "tree_d1", RetentionSeconds: 3600, MaxSnapshots: 10, Now: t0.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("commit draft1: %v", err)
	}
	_, err = mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		SliceID: "sl_1", MountName: "target", Key: "k-only-d2", Scope: "draft:cs_2",
		RootTreeID: "tree_d2", RetentionSeconds: 3600, MaxSnapshots: 10, Now: t0.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("commit draft2: %v", err)
	}

	// Main scope sees mainSnap, never draft1Snap or draft2.
	res, err := mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID: "sl_1", MountName: "target", Key: "k-shared", Scopes: []string{storage.CacheScopeMain}, Now: t0.Add(5 * time.Second),
	})
	if err != nil || !res.Hit || res.Snapshot.GetId() != mainSnap.Snapshot.GetId() {
		t.Fatalf("main lookup got %+v, err=%v", res, err)
	}
	res, err = mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID: "sl_1", MountName: "target", Key: "k-only-d2", FallbackKeys: []string{"k-only-"}, Scopes: []string{storage.CacheScopeMain}, Now: t0.Add(5 * time.Second),
	})
	if err != nil || res.Hit {
		t.Fatalf("main lookup should miss draft2 key, got %+v, err=%v", res, err)
	}

	// draft:cs_1 prefers its own exact match over main.
	res, err = mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID: "sl_1", MountName: "target", Key: "k-shared", Scopes: []string{"draft:cs_1", storage.CacheScopeMain}, Now: t0.Add(5 * time.Second),
	})
	if err != nil || !res.Hit || res.Snapshot.GetId() != draft1Snap.Snapshot.GetId() {
		t.Fatalf("draft:cs_1 lookup got %+v, err=%v", res, err)
	}

	// draft:cs_1 cannot see draft:cs_2.
	res, err = mem.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID: "sl_1", MountName: "target", Key: "k-only-d2", FallbackKeys: []string{"k-only-"}, Scopes: []string{"draft:cs_1", storage.CacheScopeMain}, Now: t0.Add(5 * time.Second),
	})
	if err != nil || res.Hit {
		t.Fatalf("draft:cs_1 should not see draft:cs_2, got %+v, err=%v", res, err)
	}
}
