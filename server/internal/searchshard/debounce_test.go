package searchshard

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/objectstore/diskcache"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestServiceCompactionDebouncingDeltaParityAndThresholds(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	trees := treestore.New(store)
	repo := newTestCommitRepo()

	// Seed 20 files in /acme across 1 shard.
	c1Files := make(map[string]string, 20)
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/acme/pkg/file_%02d.go", i)
		c1Files[p] = fmt.Sprintf("package pkg\n\nfunc StableFunc_%02d() string { return \"marker_v1_%02d\" }\n", i, i)
	}
	c1 := commitTreeEdits(t, ctx, store, trees, repo, "", c1Files, nil)

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	svc, err := NewService(ServiceConfig{
		Objects:              store,
		PointerObjects:       store,
		BulkObjects:          store,
		Commits:              repo,
		Trees:                trees,
		CompactMinInterval:   15 * time.Minute,
		CompactMaxDeltaFiles: 3,
		Now:                  func() time.Time { return now },
		BuildOptions: BuildOptions{
			TargetShardBytes: 1 << 20,
			MaxFilesPerShard: 100,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// 1. Cold scope MUST build immediately (never debounced).
	ptr1, err := svc.IndexScopeCommit(ctx, "acme", c1.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c1): %v", err)
	}
	if ptr1.CommitID != c1.Id {
		t.Fatalf("cold ptr1.CommitID = %q, want %q", ptr1.CommitID, c1.Id)
	}

	// 2. Commit 2 (2m later, 1 edited file + 1 deleted file = 2 delta files <= 3):
	//    MUST debounce (0 blob reads from BulkObjects, latest.json stays at c1)!
	now = now.Add(2 * time.Minute)
	c2 := commitTreeEdits(t, ctx, store, trees, repo, c1.Id, map[string]string{
		"/acme/pkg/file_00.go": "package pkg\n\nfunc StableFunc_00() string { return \"marker_v2_debounced\" }\n",
	}, []string{"/acme/pkg/file_01.go"})

	store.resetStats()
	ptr2, err := svc.IndexScopeCommit(ctx, "acme", c2.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c2): %v", err)
	}
	if ptr2.ManifestID != ptr1.ManifestID || ptr2.CommitID != c1.Id {
		t.Fatalf("expected c2 compaction to be debounced (keeping base c1 manifest), got ptr2=%+v ptr1=%+v", ptr2, ptr1)
	}
	if got := countBlobReads(store); got != 0 {
		t.Fatalf("expected 0 blob reads on debounced commit c2, got %d", got)
	}

	// Live queries at debounced c2 MUST return exact results via delta overlay with 0 commit-pointer 404s!
	var queryKeys []string
	queryObserver := &recordingStore{countingStore: store, onGet: func(key string) {
		queryKeys = append(queryKeys, key)
	}}
	origObjects, origPtrObjects := svc.objects, svc.pointerObjects
	svc.objects = queryObserver
	svc.pointerObjects = queryObserver
	store.resetStats()
	resNew, used, err := svc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		PathPrefixes: []string{"/acme"},
		Pattern:      "marker_v2_debounced",
	})
	if err != nil || !used || len(resNew.Matches) != 1 || resNew.Matches[0].Path != "acme/pkg/file_00.go" {
		t.Fatalf("SearchCodeAtCommit(c2 new): used=%v err=%v res=%+v", used, err, resNew)
	}
	resOld, used, err := svc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		PathPrefixes: []string{"/acme"},
		Pattern:      "marker_v1_00",
	})
	if err != nil || !used || len(resOld.Matches) != 0 {
		t.Fatalf("SearchCodeAtCommit(c2 old replaced): used=%v err=%v res=%+v", used, err, resOld)
	}
	resDel, used, err := svc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		PathPrefixes: []string{"/acme"},
		Pattern:      "marker_v1_01",
	})
	svc.objects = origObjects
	svc.pointerObjects = origPtrObjects
	if err != nil || !used || len(resDel.Matches) != 0 {
		t.Fatalf("SearchCodeAtCommit(c2 deleted): used=%v err=%v res=%+v", used, err, resDel)
	}
	for _, k := range queryKeys {
		if strings.Contains(k, "/commits/") {
			t.Fatalf("expected 0 commit pointer 404 probes on debounced queries, saw %s", k)
		}
	}

	// 3. Commit 3 (4m later, total delta from c1 = 4 files > CompactMaxDeltaFiles=3):
	//    MUST force compaction immediately even inside the 15m interval!
	now = now.Add(2 * time.Minute)
	c3 := commitTreeEdits(t, ctx, store, trees, repo, c2.Id, map[string]string{
		"/acme/pkg/file_02.go": "package pkg\n\nfunc StableFunc_02() string { return \"marker_v3_02\" }\n",
		"/acme/pkg/file_03.go": "package pkg\n\nfunc StableFunc_03() string { return \"marker_v3_03\" }\n",
	}, nil)

	ptr3, err := svc.IndexScopeCommit(ctx, "acme", c3.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c3): %v", err)
	}
	if ptr3.CommitID != c3.Id || ptr3.ManifestID == ptr1.ManifestID {
		t.Fatalf("expected delta threshold (>3) to trigger compaction at c3, got ptr3=%+v", ptr3)
	}

	// 4. Commit 4 (1m later, 1 changed file): debounced again.
	now = now.Add(1 * time.Minute)
	c4 := commitTreeEdits(t, ctx, store, trees, repo, c3.Id, map[string]string{
		"/acme/pkg/file_04.go": "package pkg\n\nfunc StableFunc_04() string { return \"marker_v4_04\" }\n",
	}, nil)
	ptr4, err := svc.IndexScopeCommit(ctx, "acme", c4.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c4): %v", err)
	}
	if ptr4.CommitID != c3.Id {
		t.Fatalf("expected c4 to be debounced after c3 compaction, got %q", ptr4.CommitID)
	}

	// 5. Explicit ForceIndexScopeCommit bypasses debounce immediately!
	ptr4Forced, err := svc.ForceIndexScopeCommit(ctx, "acme", c4.Id)
	if err != nil {
		t.Fatalf("ForceIndexScopeCommit(c4): %v", err)
	}
	if ptr4Forced.CommitID != c4.Id {
		t.Fatalf("ForceIndexScopeCommit(c4) CommitID = %q, want %q", ptr4Forced.CommitID, c4.Id)
	}

	// 6. Advance clock past CompactMinInterval (16m) -> next single-file commit compacts!
	now = now.Add(16 * time.Minute)
	c5 := commitTreeEdits(t, ctx, store, trees, repo, c4.Id, map[string]string{
		"/acme/pkg/file_05.go": "package pkg\n\nfunc StableFunc_05() string { return \"marker_v5_05\" }\n",
	}, nil)
	ptr5, err := svc.IndexScopeCommit(ctx, "acme", c5.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c5): %v", err)
	}
	if ptr5.CommitID != c5.Id {
		t.Fatalf("expected interval expiry (16m >= 15m) to trigger compaction at c5, got %q", ptr5.CommitID)
	}
}

func TestServiceBulkObjectsUsesDiskCacheAvoidingBackingR2Reads(t *testing.T) {
	ctx := context.Background()
	backing := newCountingStore()
	diskStore := diskcache.New(backing, t.TempDir(), 16<<20, diskcache.DefaultMaxObjectBytes)
	trees := treestore.New(diskStore)
	repo := newTestCommitRepo()

	c1Files := make(map[string]string, 20)
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/acme/src/f_%02d.go", i)
		c1Files[p] = fmt.Sprintf("package src\n\nfunc Fn_%02d() int { return %d }\n", i, i)
	}
	// Write blobs directly to backing (simulating cold SSD before first compaction).
	c1 := commitTreeEdits(t, ctx, backing, treestore.New(backing), repo, "", c1Files, nil)

	svc, err := NewService(ServiceConfig{
		Objects:        diskStore,
		PointerObjects: backing,
		BulkObjects:    diskStore,
		Commits:        repo,
		Trees:          trees,
		BuildOptions: BuildOptions{
			TargetShardBytes: 1 << 20,
			MaxFilesPerShard: 100,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// Cold build reads all 20 blobs once from backing and read-fills the SSD disk cache.
	if _, err := svc.IndexScopeCommit(ctx, "acme", c1.Id); err != nil {
		t.Fatalf("IndexScopeCommit(c1): %v", err)
	}

	// Commit 2 touches only 1 file; write new blob directly into backing (uncached on SSD).
	c2 := commitTreeEdits(t, ctx, backing, treestore.New(backing), repo, c1.Id, map[string]string{
		"/acme/src/f_00.go": "package src\n\nfunc Fn_00() int { return 999 }\n",
	}, nil)

	backing.resetStats()
	if _, err := svc.IndexScopeCommit(ctx, "acme", c2.Id); err != nil {
		t.Fatalf("IndexScopeCommit(c2): %v", err)
	}

	// Only the 1 newly modified blob should be read from backing; all 19 unchanged blobs hit SSD!
	if got := countBlobReads(backing); got != 1 {
		t.Fatalf("expected 1 backing blob read (19 unchanged blobs served from SSD diskcache), got %d", got)
	}
}

func TestServiceNoRedundant404CommitProbesOrLatestEvictions(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	store := newCountingStore()
	trees := treestore.New(store)
	repo := newTestCommitRepo()

	c1 := commitTreeEdits(t, ctx, store, trees, repo, "", map[string]string{
		"/acme/a.go": "package acme\nfunc A() {}\n",
	}, nil)
	c2 := commitTreeEdits(t, ctx, store, trees, repo, c1.Id, map[string]string{
		"/acme/b.go": "package acme\nfunc B() {}\n",
	}, nil)

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	svc, err := NewService(ServiceConfig{
		Objects:        store,
		PointerObjects: store,
		BulkObjects:    store,
		Commits:        repo,
		Trees:          trees,
		Leases:         mem.Coordinator,
		NodeID:         "vm-prod-1",
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	if _, err := svc.IndexScopeCommit(ctx, "acme", c1.Id); err != nil {
		t.Fatalf("IndexScopeCommit(c1): %v", err)
	}

	// Track every Get key on uncontended c2 indexing (within 5s latest.json TTL).
	var gotKeys []string
	keyObserver := &recordingStore{countingStore: store, onGet: func(key string) {
		gotKeys = append(gotKeys, key)
	}}
	svc.objects = keyObserver
	svc.pointerObjects = keyObserver

	if _, err := svc.IndexScopeCommit(ctx, "acme", c2.Id); err != nil {
		t.Fatalf("IndexScopeCommit(c2): %v", err)
	}

	for _, k := range gotKeys {
		if strings.Contains(k, "/commits/") {
			t.Fatalf("unexpected redundant commit-pointer 404 probe for direct child commit: %s", k)
		}
		if strings.HasSuffix(k, "/latest.json") || k == LatestHeadKey {
			t.Fatalf("unexpected latest.json re-read after uncontended lease acquisition (latestByScope was evicted unnecessarily): %s", k)
		}
	}
}

func countBlobReads(s *countingStore) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for k, n := range s.fullReads {
		if strings.HasPrefix(k, "blobs/") {
			total += n
		}
	}
	return total
}

type recordingStore struct {
	*countingStore
	onGet func(key string)
}

func (r *recordingStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if r.onGet != nil {
		r.onGet(key)
	}
	return r.countingStore.Get(ctx, key, offset, length)
}
