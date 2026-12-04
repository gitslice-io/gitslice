package treestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type countingObjectStore struct {
	ObjectStore
	mu   sync.Mutex
	gets map[string]int
}

func newCountingObjectStore(inner ObjectStore) *countingObjectStore {
	return &countingObjectStore{ObjectStore: inner, gets: map[string]int{}}
}

func (c *countingObjectStore) Get(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	c.mu.Lock()
	c.gets[key]++
	c.mu.Unlock()
	return c.ObjectStore.Get(ctx, key, off, length)
}

func (c *countingObjectStore) totalGets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.gets {
		n += v
	}
	return n
}

func (c *countingObjectStore) getCount(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[key]
}

func buildSubtreeFixture(t *testing.T, store *Store) string {
	t.Helper()
	ctx := context.Background()
	if err := store.EnsureEmptyRoot(ctx); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"/acme/app/README.md",
		"/acme/app/a/a1.go",
		"/acme/app/a/deep/d1.go",
		"/acme/app/a/deep/deeper/d2.go",
		"/acme/app/b/b1.go",
		"/acme/app/b/sub/s1.go",
		"/acme/secret/private.txt",
		"/other/repo/file.txt",
	}
	edits := make([]FileEdit, 0, len(paths))
	for i, p := range paths {
		edits = append(edits, FileEdit{
			Op:   "upsert",
			Path: p,
			File: &FileEntry{
				Path:        p,
				BlobID:      fmt.Sprintf("blob-%d", i),
				ContentHash: fmt.Sprintf("sha256:%064x", i+1),
				Mode:        0o100644,
				Size:        int64(10 + i),
			},
		})
	}
	root, err := store.ApplyEdits(ctx, EmptyRootID(), edits)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestReadSubtreeDepthBoundsAndOrder(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())
	root := buildSubtreeFixture(t, store)

	// MaxDepth=0 returns only the requested directory.
	res0, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{MaxDepth: 0})
	if err != nil {
		t.Fatal(err)
	}
	if res0.Truncated {
		t.Fatalf("MaxDepth=0 unexpectedly truncated")
	}
	if len(res0.Nodes) != 1 || res0.Nodes[0].Path != "/acme/app" {
		t.Fatalf("MaxDepth=0 nodes = %+v, want [/acme/app]", res0.Nodes)
	}
	if len(res0.Nodes[0].Entries) != 3 {
		t.Fatalf("MaxDepth=0 entries = %+v, want 3 (README.md, a, b)", res0.Nodes[0].Entries)
	}

	// MaxDepth=1 returns /acme/app + immediate child dirs /acme/app/a, /acme/app/b.
	res1, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Truncated {
		t.Fatalf("MaxDepth=1 unexpectedly truncated")
	}
	gotPaths1 := make([]string, len(res1.Nodes))
	for i, n := range res1.Nodes {
		gotPaths1[i] = n.Path
	}
	wantPaths1 := []string{"/acme/app", "/acme/app/a", "/acme/app/b"}
	if strings.Join(gotPaths1, ",") != strings.Join(wantPaths1, ",") {
		t.Fatalf("MaxDepth=1 paths = %v, want %v", gotPaths1, wantPaths1)
	}

	// MaxDepth=2 includes /acme/app/a/deep and /acme/app/b/sub, but NOT /acme/app/a/deep/deeper.
	res2, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{MaxDepth: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Truncated {
		t.Fatalf("MaxDepth=2 unexpectedly truncated")
	}
	gotPaths2 := make([]string, len(res2.Nodes))
	for i, n := range res2.Nodes {
		gotPaths2[i] = n.Path
	}
	wantPaths2 := []string{"/acme/app", "/acme/app/a", "/acme/app/b", "/acme/app/a/deep", "/acme/app/b/sub"}
	if strings.Join(gotPaths2, ",") != strings.Join(wantPaths2, ",") {
		t.Fatalf("MaxDepth=2 paths = %v, want %v", gotPaths2, wantPaths2)
	}

	// Negative MaxDepth is clamped to 0.
	resNeg, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{MaxDepth: -5})
	if err != nil {
		t.Fatal(err)
	}
	if len(resNeg.Nodes) != 1 || resNeg.Nodes[0].Path != "/acme/app" {
		t.Fatalf("negative MaxDepth nodes = %+v, want only /acme/app", resNeg.Nodes)
	}
}

func TestReadSubtreeClampsDepthToMaxSubtreeDepth(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())
	if err := store.EnsureEmptyRoot(ctx); err != nil {
		t.Fatal(err)
	}
	// Build a chain 11 levels deep: /d1/d2/.../d11/leaf.txt.
	deepPath := "/d1/d2/d3/d4/d5/d6/d7/d8/d9/d10/d11/leaf.txt"
	root, err := store.ApplyEdits(ctx, EmptyRootID(), []FileEdit{{
		Op:   "upsert",
		Path: deepPath,
		File: &FileEntry{Path: deepPath, BlobID: "b", ContentHash: "sha256:01", Mode: 0o100644, Size: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.ReadSubtree(ctx, root, "/", SubtreeOptions{MaxDepth: 99})
	if err != nil {
		t.Fatal(err)
	}
	// Depth 0 is "/", depth 8 is "/d1/.../d8" => 9 nodes total.
	if len(res.Nodes) != MaxSubtreeDepth+1 {
		t.Fatalf("got %d nodes for MaxDepth=99, want %d", len(res.Nodes), MaxSubtreeDepth+1)
	}
	if res.Nodes[len(res.Nodes)-1].Path != "/d1/d2/d3/d4/d5/d6/d7/d8" {
		t.Fatalf("deepest node = %q, want /d1/.../d8", res.Nodes[len(res.Nodes)-1].Path)
	}
}

func TestReadSubtreeMaxNodesAndMaxEntriesTruncation(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())
	root := buildSubtreeFixture(t, store)

	// 1. MaxNodes truncates deterministically in BFS order.
	resNodes, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth: 3,
		MaxNodes: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resNodes.Truncated {
		t.Fatal("expected Truncated=true when MaxNodes=2 is hit")
	}
	if len(resNodes.Nodes) != 2 || resNodes.Nodes[0].Path != "/acme/app" || resNodes.Nodes[1].Path != "/acme/app/a" {
		t.Fatalf("MaxNodes=2 nodes = %+v", resNodes.Nodes)
	}

	// Exact MaxNodes boundary with remaining deeper level still triggers Truncated=true.
	resBoundary, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth: 2,
		MaxNodes: 3, // /acme/app, /acme/app/a, /acme/app/b; leaves depth-2 dirs unvisited
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resBoundary.Truncated || len(resBoundary.Nodes) != 3 {
		t.Fatalf("MaxNodes=3 boundary: len=%d truncated=%v, want 3 and true", len(resBoundary.Nodes), resBoundary.Truncated)
	}

	// Exact MaxNodes boundary with NO remaining work is NOT truncated.
	resExact, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth: 1,
		MaxNodes: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resExact.Truncated || len(resExact.Nodes) != 3 {
		t.Fatalf("MaxNodes=3 exact: len=%d truncated=%v, want 3 and false", len(resExact.Nodes), resExact.Truncated)
	}

	// 2. MaxEntries truncates within a node and clears that node's TreeID.
	resEntries, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth:   2,
		MaxEntries: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resEntries.Truncated {
		t.Fatal("expected result Truncated=true when MaxEntries=2 is hit")
	}
	if len(resEntries.Nodes) != 1 {
		t.Fatalf("expected 1 truncated node, got %d", len(resEntries.Nodes))
	}
	if !resEntries.Nodes[0].Truncated {
		t.Fatal("expected node[0].Truncated=true")
	}
	if resEntries.Nodes[0].TreeID != "" {
		t.Fatalf("truncated node should have empty TreeID, got %q", resEntries.Nodes[0].TreeID)
	}
	if len(resEntries.Nodes[0].Entries) != 2 {
		t.Fatalf("expected 2 entries on truncated node, got %d", len(resEntries.Nodes[0].Entries))
	}

	// MaxEntries hitting exact total entries of depth=0 (3 entries) is NOT truncated.
	resEntriesExact, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth:   0,
		MaxEntries: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resEntriesExact.Truncated || resEntriesExact.Nodes[0].Truncated {
		t.Fatalf("exact MaxEntries=3 should not truncate: %+v", resEntriesExact)
	}
}

func TestReadSubtreeExcludeTreeIDsSkipsObjectReads(t *testing.T) {
	ctx := context.Background()
	mem := newMemoryObjectStore()
	seedStore := New(mem)
	root := buildSubtreeFixture(t, seedStore)

	// Discover the tree ID of /acme/app/a and /acme/app/a/deep.
	entryA, err := seedStore.GetEntry(ctx, root, "/acme/app/a")
	if err != nil {
		t.Fatal(err)
	}
	entryDeep, err := seedStore.GetEntry(ctx, root, "/acme/app/a/deep")
	if err != nil {
		t.Fatal(err)
	}

	// Use an uncached store wrapped with a counting object store to prove
	// excluded subtrees are never fetched from object storage.
	counting := newCountingObjectStore(mem)
	uncached := NewUncached(counting)

	res, err := uncached.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth: 3,
		ExcludeTreeIDs: map[string]struct{}{
			entryA.TreeID: {},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Truncated {
		t.Fatal("excluding cached subtrees must not set Truncated=true")
	}
	for _, n := range res.Nodes {
		if n.Path == "/acme/app/a" || strings.HasPrefix(n.Path, "/acme/app/a/") {
			t.Fatalf("excluded subtree node %q should not be returned", n.Path)
		}
	}
	if counting.getCount(Key(entryA.TreeID)) != 0 {
		t.Fatalf("excluded dir /acme/app/a was read %d times, want 0", counting.getCount(Key(entryA.TreeID)))
	}
	if counting.getCount(Key(entryDeep.TreeID)) != 0 {
		t.Fatalf("descendant /acme/app/a/deep was read %d times, want 0", counting.getCount(Key(entryDeep.TreeID)))
	}

	// Excluding the starting directory itself returns empty result with no node read.
	entryApp, err := seedStore.GetEntry(ctx, root, "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	before := counting.getCount(Key(entryApp.TreeID))
	resSelf, err := uncached.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{
		MaxDepth: 2,
		ExcludeTreeIDs: map[string]struct{}{
			entryApp.TreeID: {},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resSelf.Nodes) != 0 || resSelf.Truncated {
		t.Fatalf("excluding root dir returned %+v, want empty non-truncated", resSelf)
	}
	if counting.getCount(Key(entryApp.TreeID)) != before {
		t.Fatalf("excluded start dir /acme/app should not have been read")
	}
}

func TestReadSubtreePathFilterHidesDisallowedSubtreesAndRecomputesTreeID(t *testing.T) {
	ctx := context.Background()
	mem := newMemoryObjectStore()
	seedStore := New(mem)
	root := buildSubtreeFixture(t, seedStore)

	secretEntry, err := seedStore.GetEntry(ctx, root, "/acme/secret")
	if err != nil {
		t.Fatal(err)
	}
	acmeEntry, err := seedStore.GetEntry(ctx, root, "/acme")
	if err != nil {
		t.Fatal(err)
	}

	counting := newCountingObjectStore(mem)
	uncached := NewUncached(counting)

	// Allow only paths leading to or inside /acme/app.
	filter := func(p string) bool {
		return p == "/acme" || p == "/acme/app" || strings.HasPrefix(p, "/acme/app/")
	}
	res, err := uncached.ReadSubtree(ctx, root, "/", SubtreeOptions{
		MaxDepth:   3,
		PathFilter: filter,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range res.Nodes {
		if strings.HasPrefix(n.Path, "/acme/secret") || strings.HasPrefix(n.Path, "/other") {
			t.Fatalf("disallowed node leaked: %q", n.Path)
		}
		for _, e := range n.Entries {
			if strings.HasPrefix(e.Path, "/acme/secret") || strings.HasPrefix(e.Path, "/other") {
				t.Fatalf("disallowed entry leaked in %q: %+v", n.Path, e)
			}
		}
		if n.Path == "/acme" && n.TreeID == acmeEntry.TreeID {
			t.Fatalf("filtered /acme node kept global TreeID %q; must use projection-local TreeID", n.TreeID)
		}
	}
	if counting.getCount(Key(secretEntry.TreeID)) != 0 {
		t.Fatalf("filtered-out /acme/secret was read %d times, want 0", counting.getCount(Key(secretEntry.TreeID)))
	}

	// Filtered-out startPath returns empty result.
	resBlocked, err := uncached.ReadSubtree(ctx, root, "/acme/secret", SubtreeOptions{
		MaxDepth:   2,
		PathFilter: filter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resBlocked.Nodes) != 0 {
		t.Fatalf("disallowed start path returned %+v, want empty", resBlocked.Nodes)
	}
}

func TestReadSubtreeErrorsAndConcurrentReads(t *testing.T) {
	ctx := context.Background()
	store := New(newMemoryObjectStore())
	root := buildSubtreeFixture(t, store)

	if _, err := store.ReadSubtree(ctx, root, "/does/not/exist", SubtreeOptions{MaxDepth: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing path err = %v, want ErrNotFound", err)
	}
	if _, err := store.ReadSubtree(ctx, root, "/acme/app/README.md", SubtreeOptions{MaxDepth: 1}); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("file path err = %v, want ErrNotDirectory", err)
	}
	if _, err := store.ReadSubtree(ctx, root, "relative/path", SubtreeOptions{MaxDepth: 1}); err == nil {
		t.Fatal("expected error for relative path")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ReadSubtree(canceled, root, "/acme/app", SubtreeOptions{MaxDepth: 2}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}

	// Concurrent readers share nodeCache safely under -race.
	var failed atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				res, err := store.ReadSubtree(ctx, root, "/acme/app", SubtreeOptions{MaxDepth: 3})
				if err != nil || len(res.Nodes) != 6 {
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	if failed.Load() {
		t.Fatal("concurrent ReadSubtree encountered unexpected result or error")
	}
}
