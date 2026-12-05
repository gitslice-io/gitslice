package searchshard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type testCommitRepo struct {
	mu      sync.RWMutex
	commits map[string]*corev1.Commit
}

func newTestCommitRepo() *testCommitRepo {
	return &testCommitRepo{commits: make(map[string]*corev1.Commit)}
}

func (r *testCommitRepo) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.commits[commitID]
	if !ok {
		return nil, errors.New("commit not found")
	}
	return c, nil
}

func commitTreeEdits(
	t *testing.T,
	ctx context.Context,
	store objectstore.Store,
	trees *treestore.Store,
	repo *testCommitRepo,
	parentID string,
	upserts map[string]string,
	deletes []string,
) *corev1.Commit {
	t.Helper()
	baseTree := treestore.EmptyRootID()
	var parents []string
	if parentID != "" {
		p, err := repo.GetCommit(ctx, parentID)
		if err != nil {
			t.Fatalf("get parent commit: %v", err)
		}
		baseTree = p.RootTreeId
		parents = []string{parentID}
	}

	edits := make([]treestore.FileEdit, 0, len(upserts)+len(deletes))
	for _, dp := range deletes {
		edits = append(edits, treestore.FileEdit{Op: "delete", Path: dp})
	}
	for fp, body := range upserts {
		data := []byte(body)
		hash := objectid.RawContentHash(data)
		if err := store.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
			t.Fatalf("put blob %s: %v", fp, err)
		}
		edits = append(edits, treestore.FileEdit{
			Op:   "upsert",
			Path: fp,
			File: &treestore.FileEntry{
				Path:        fp,
				BlobID:      objectid.BlobID(data),
				ContentHash: hash,
				Mode:        0o100644,
				Size:        int64(len(data)),
			},
		})
	}

	rootID, err := trees.ApplyEdits(ctx, baseTree, edits)
	if err != nil {
		t.Fatalf("ApplyEdits: %v", err)
	}
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:  parents,
		RootTreeID: rootID,
		Author:     "searchshard-test",
		Message:    fmt.Sprintf("edits:%d/%d", len(upserts), len(deletes)),
		CreatedAt:  time.Now().UTC(),
	})
	c := &corev1.Commit{Id: commitID, ParentIds: parents, RootTreeId: rootID}
	repo.mu.Lock()
	repo.commits[commitID] = c
	repo.mu.Unlock()
	return c
}

func TestServiceIncrementalCompactionDeltaOverlayAndColdRestart(t *testing.T) {
	ctx := context.Background()
	store := newCountingStore()
	trees := treestore.New(store)
	repo := newTestCommitRepo()

	// Commit 1: 6 directories × 6 files = 36 files -> 6 shards.
	c1Files := make(map[string]string)
	for d := 0; d < 6; d++ {
		for f := 0; f < 6; f++ {
			p := fmt.Sprintf("/acme/svc_%02d/file_%02d.go", d, f)
			var b strings.Builder
			fmt.Fprintf(&b, "package svc%02d\n\nfunc Worker_%02d_%02d() string {\n", d, d, f)
			if d == 2 && f == 3 {
				fmt.Fprintf(&b, "\treturn \"v1_original_marker\"\n}\n")
			} else if d == 4 && f == 1 {
				fmt.Fprintf(&b, "\treturn \"doomed_directory_marker\"\n}\n")
			} else {
				fmt.Fprintf(&b, "\treturn \"steady_state\"\n}\n")
			}
			c1Files[p] = b.String()
		}
	}
	c1 := commitTreeEdits(t, ctx, store, trees, repo, "", c1Files, nil)

	svc, err := NewService(ServiceConfig{
		Objects: store,
		Commits: repo,
		Trees:   trees,
		BuildOptions: BuildOptions{
			TargetShardBytes: 4 * 1024,
			MaxFilesPerShard: 6,
			FileBlockSize:    4,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Before any commit is indexed, queries cleanly report usedIndex=false.
	_, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{Pattern: "v1_original_marker"})
	if err != nil || used {
		t.Fatalf("expected used=false before indexing, got used=%v err=%v", used, err)
	}

	// Index Commit 1 (full build).
	ptr1, err := svc.IndexCommit(ctx, c1.Id)
	if err != nil {
		t.Fatalf("IndexCommit(c1): %v", err)
	}
	m1, err := LoadManifest(ctx, store, ptr1.ManifestID)
	if err != nil {
		t.Fatalf("LoadManifest(m1): %v", err)
	}
	if len(m1.Shards) != 6 {
		t.Fatalf("expected 6 shards in m1, got %d", len(m1.Shards))
	}

	// Commit 2: edit ONLY 1 file in svc_02 -> incremental compaction must reuse 5 of 6 shards!
	c2 := commitTreeEdits(t, ctx, store, trees, repo, c1.Id, map[string]string{
		"/acme/svc_02/file_03.go": "package svc02\n\nfunc Worker_02_03() string {\n\treturn \"v2_compacted_marker\"\n}\n",
	}, nil)

	ptr2, err := svc.IndexCommit(ctx, c2.Id)
	if err != nil {
		t.Fatalf("IndexCommit(c2): %v", err)
	}
	m2, err := LoadManifest(ctx, store, ptr2.ManifestID)
	if err != nil {
		t.Fatalf("LoadManifest(m2): %v", err)
	}
	if len(m2.Shards) != 6 {
		t.Fatalf("expected 6 shards in m2, got %d", len(m2.Shards))
	}
	m1IDs := make(map[string]bool, len(m1.Shards))
	for _, sh := range m1.Shards {
		m1IDs[sh.ShardID] = true
	}
	reusedCount := 0
	for _, sh := range m2.Shards {
		if m1IDs[sh.ShardID] {
			reusedCount++
		}
	}
	if reusedCount != 5 {
		t.Fatalf("expected incremental compaction to reuse 5/6 unchanged shards, reused=%d", reusedCount)
	}

	// Commit 3 (NOT indexed yet!):
	// - edits /acme/svc_02/file_03.go (replacing v2_compacted_marker -> v3_live_delta_marker)
	// - adds /acme/svc_01/brand_new.go defining BrandNewDeltaFunc calling Worker_02_03
	// - deletes all files under /acme/svc_04/ (removing the directory from the tree)
	var delSvc04 []string
	for f := 0; f < 6; f++ {
		delSvc04 = append(delSvc04, fmt.Sprintf("/acme/svc_04/file_%02d.go", f))
	}
	c3 := commitTreeEdits(t, ctx, store, trees, repo, c2.Id, map[string]string{
		"/acme/svc_02/file_03.go":   "package svc02\n\nfunc Worker_02_03() string {\n\treturn \"v3_live_delta_marker\"\n}\n",
		"/acme/svc_01/brand_new.go": "package svc01\n\nfunc BrandNewDeltaFunc() string {\n\treturn Worker_02_03()\n}\n",
	}, delSvc04)

	// Simulate a completely stateless cold-started server replica (fresh Service, empty RAM caches).
	coldSvc, err := NewService(ServiceConfig{
		Objects: store,
		Commits: repo,
		Trees:   treestore.New(store),
	})
	if err != nil {
		t.Fatalf("NewService(cold): %v", err)
	}
	store.resetStats()

	// 1. Deleted directory /acme/svc_04 must be completely suppressed at c3!
	delRes, used, err := coldSvc.SearchCodeAtCommit(ctx, c3.Id, SearchCodeRequest{
		Pattern: "doomed_directory_marker",
	})
	if err != nil || !used {
		t.Fatalf("SearchCodeAtCommit(deleted dir): used=%v err=%v", used, err)
	}
	if len(delRes.Matches) != 0 {
		t.Fatalf("expected deleted directory to be suppressed, got %+v", delRes.Matches)
	}
	if store.gidxFullGet != 0 {
		t.Fatalf("expected 0 full .gidx downloads on cold replica, got %d", store.gidxFullGet)
	}

	// 2. Old v2 marker must be suppressed at c3, while still present at c2!
	oldAtC3, used, err := coldSvc.SearchCodeAtCommit(ctx, c3.Id, SearchCodeRequest{
		Pattern: "v2_compacted_marker",
	})
	if err != nil || !used || len(oldAtC3.Matches) != 0 {
		t.Fatalf("expected v2_compacted_marker gone at c3: used=%v err=%v matches=%+v", used, err, oldAtC3)
	}
	oldAtC2, used, err := coldSvc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		Pattern: "v2_compacted_marker",
	})
	if err != nil || !used || len(oldAtC2.Matches) != 1 {
		t.Fatalf("expected v2_compacted_marker present at c2: used=%v err=%v matches=%+v", used, err, oldAtC2)
	}

	// 3. New v3 marker and newly added symbol/references must be immediately visible at c3!
	newAtC3, used, err := coldSvc.SearchCodeAtCommit(ctx, c3.Id, SearchCodeRequest{
		Pattern: "v3_live_delta_marker",
	})
	if err != nil || !used || len(newAtC3.Matches) != 1 || newAtC3.Matches[0].Path != "acme/svc_02/file_03.go" {
		t.Fatalf("unexpected v3 delta search: used=%v err=%v res=%+v", used, err, newAtC3)
	}

	symAtC3, used, err := coldSvc.FindSymbolsAtCommit(ctx, c3.Id, FindSymbolsRequest{
		Name: "BrandNewDeltaFunc",
	})
	if err != nil || !used || len(symAtC3.Symbols) != 1 || symAtC3.Symbols[0].Path != "acme/svc_01/brand_new.go" {
		t.Fatalf("unexpected v3 delta FindSymbols: used=%v err=%v res=%+v", used, err, symAtC3)
	}

	refAtC3, used, err := coldSvc.FindReferencesAtCommit(ctx, c3.Id, FindReferencesRequest{
		Symbol:        "Worker_02_03",
		CaseSensitive: true,
	})
	if err != nil || !used || len(refAtC3.References) != 2 {
		t.Fatalf("expected 2 references for Worker_02_03 at c3 (decl + delta caller), got used=%v err=%v refs=%+v", used, err, refAtC3)
	}
}

func TestServiceProdHardeningStreamingLimitAndHighRefCap(t *testing.T) {
	ctx := context.Background()
	objStore := newCountingStore()
	ptrStore := newCountingStore()
	trees := treestore.New(objStore)
	repo := newTestCommitRepo()

	// Build a file with 30 references to the same symbol (exceeding the legacy 16/symbol cap).
	var heavy strings.Builder
	heavy.WriteString("package heavy\n\nfunc HotHelper() int { return 1 }\n\nfunc RunAll() int {\n\tsum := 0\n")
	for i := 0; i < 30; i++ {
		heavy.WriteString("\tsum += HotHelper()\n")
	}
	heavy.WriteString("\treturn sum\n}\n")

	c1 := commitTreeEdits(t, ctx, objStore, trees, repo, "", map[string]string{
		"/acme/heavy/a.go": heavy.String(),
		"/acme/heavy/b.go": "package heavy\n\nfunc Other() {}\n",
		"/acme/heavy/c.go": "package heavy\n\nfunc Third() {}\n",
	}, nil)

	// 1. MaxAutoIndexFiles guard must cleanly reject trees above the limit.
	cappedSvc, err := NewService(ServiceConfig{
		Objects:           objStore,
		PointerObjects:    ptrStore,
		Commits:           repo,
		Trees:             trees,
		MaxAutoIndexFiles: 2,
	})
	if err != nil {
		t.Fatalf("NewService(capped): %v", err)
	}
	if _, err := cappedSvc.IndexCommit(ctx, c1.Id); !errors.Is(err, ErrAutoIndexLimitExceeded) {
		t.Fatalf("expected ErrAutoIndexLimitExceeded, got %v", err)
	}

	// 2. Streaming build succeeds under limit, writes LatestHeadKey only to ptrStore,
	//    and indexes all 31 occurrences (1 decl + 30 calls) of HotHelper.
	svc, err := NewService(ServiceConfig{
		Objects:           objStore,
		PointerObjects:    ptrStore,
		Commits:           repo,
		Trees:             trees,
		MaxAutoIndexFiles: 100,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.IndexCommit(ctx, c1.Id); err != nil {
		t.Fatalf("IndexCommit: %v", err)
	}
	if _, ok := ptrStore.data[LatestHeadKey]; !ok {
		t.Fatalf("expected LatestHeadKey to be written to PointerObjects")
	}
	if _, ok := objStore.data[LatestHeadKey]; ok {
		t.Fatalf("expected LatestHeadKey NOT to be written to cached Objects store")
	}

	refRes, used, err := svc.FindReferencesAtCommit(ctx, c1.Id, FindReferencesRequest{
		Symbol:        "HotHelper",
		CaseSensitive: true,
		MaxResults:    100,
	})
	if err != nil || !used {
		t.Fatalf("FindReferencesAtCommit: used=%v err=%v", used, err)
	}
	if len(refRes.References) != 31 {
		t.Fatalf("expected all 31 occurrences (1 decl + 30 calls), got %d", len(refRes.References))
	}
}

func TestServiceMultiTenantScopeIsolationAndColdStartWarmup(t *testing.T) {
	ctx := context.Background()
	objStore := newCountingStore()
	ptrStore := newCountingStore()
	trees := treestore.New(objStore)
	repo := newTestCommitRepo()

	// Multi-tenant tree:
	// - /gitslice has 3 files (well under MaxAutoIndexFiles=5)
	// - /giant_tenant has 10 files (EXCEEDS MaxAutoIndexFiles=5!)
	// Global root "/" has 13 files (> 5), so global indexing would fail,
	// while per-account scope "gitslice" must warm up and serve searchshard cleanly!
	files := map[string]string{
		"/gitslice/internal/searchshard/builder.go": "package searchshard\n\nfunc BuildShardedIndex() {}\n",
		"/gitslice/internal/searchshard/reader.go":  "package searchshard\n\nfunc UseBuilder() { BuildShardedIndex() }\n",
		"/gitslice/docs/readme.md":                  "# gitslice\n",
	}
	for i := 0; i < 10; i++ {
		files[fmt.Sprintf("/giant_tenant/pkg/f_%02d.go", i)] = "package pkg\n\nfunc BuildShardedIndex() {}\n"
	}
	c1 := commitTreeEdits(t, ctx, objStore, trees, repo, "", files, nil)

	svc, err := NewService(ServiceConfig{
		Objects:           objStore,
		PointerObjects:    ptrStore,
		Commits:           repo,
		Trees:             trees,
		MaxAutoIndexFiles: 5,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// 1. Cold first query for /gitslice (no IndexCommit ever called!):
	//    returns used=false immediately AND triggers background warmup for scope "gitslice".
	_, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{
		Pattern:      "BuildShardedIndex",
		PathPrefixes: []string{"/gitslice"},
	})
	if err != nil || used {
		t.Fatalf("expected cold query used=false err=nil, got used=%v err=%v", used, err)
	}

	// Wait for the background warmup goroutine to finish.
	svc.WaitWarmups()

	// 2. Subsequent query for /gitslice MUST hit searchshard and return ONLY /gitslice matches!
	res, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{
		Pattern:      "BuildShardedIndex",
		PathPrefixes: []string{"/gitslice"},
	})
	if err != nil || !used {
		t.Fatalf("expected warm scoped query used=true err=nil, got used=%v err=%v", used, err)
	}
	if len(res.Matches) != 2 {
		t.Fatalf("expected 2 matches inside /gitslice (none from /giant_tenant), got %+v", res.Matches)
	}
	for _, m := range res.Matches {
		if !strings.HasPrefix(m.Path, "gitslice/") {
			t.Fatalf("cross-tenant leak detected: %s", m.Path)
		}
	}

	// 3. Another tenant commits (c2 modifies only /giant_tenant): /gitslice's ScopeTreeID
	//    is unchanged, so queries for /gitslice at c2 need ZERO delta files and ZERO diff!
	c2 := commitTreeEdits(t, ctx, objStore, trees, repo, c1.Id, map[string]string{
		"/giant_tenant/pkg/f_00.go": "package pkg\n\nfunc UpdatedGiant() {}\n",
	}, nil)
	resC2, used, err := svc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		Pattern:      "BuildShardedIndex",
		PathPrefixes: []string{"/gitslice"},
	})
	if err != nil || !used || len(resC2.Matches) != 2 || resC2.Stats.DeltaFilesScanned != 0 {
		t.Fatalf("expected zero-delta reuse when unrelated tenant commits: used=%v err=%v stats=%+v", used, err, resC2.Stats)
	}

	// 4. IndexChangedScopes on c2 skips oversized /giant_tenant gracefully without erroring.
	if err := svc.IndexChangedScopes(ctx, c2.Id); err != nil {
		t.Fatalf("IndexChangedScopes(c2) should skip oversized tenant cleanly, got %v", err)
	}
}

func TestServiceUnifiedGlobalPackingAcrossManyTopLevelFolders(t *testing.T) {
	ctx := context.Background()
	objStore := newCountingStore()
	ptrStore := newCountingStore()
	trees := treestore.New(objStore)
	repo := newTestCommitRepo()

	// 120 top-level account folders × 2 files = 240 files total.
	// With MaxFilesPerShard=64, all 120 top-level folders must pack cleanly
	// into 4 unified shards (NOT 120 shards!).
	files := make(map[string]string, 240)
	for acct := 0; acct < 120; acct++ {
		dir := fmt.Sprintf("/acct_%03d/app", acct)
		extra := "normal_tenant_code"
		if acct == 12 || acct == 87 {
			extra = "cross_tenant_global_token"
		}
		files[dir+"/main.go"] = fmt.Sprintf("package app\n\nfunc Run_%03d() string { return %q }\n", acct, extra)
		files[dir+"/util.go"] = fmt.Sprintf("package app\n\nfunc Helper_%03d() int { return %d }\n", acct, acct)
	}
	c1 := commitTreeEdits(t, ctx, objStore, trees, repo, "", files, nil)

	svc, err := NewService(ServiceConfig{
		Objects:        objStore,
		PointerObjects: ptrStore,
		Commits:        repo,
		Trees:          trees,
		BuildOptions: BuildOptions{
			TargetShardBytes: 1 << 20,
			MaxFilesPerShard: 64,
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// 1. Cold global cross-tenant query triggers background global warmup.
	_, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{
		Pattern: "cross_tenant_global_token",
	})
	if err != nil || used {
		t.Fatalf("expected cold global query used=false err=nil, got used=%v err=%v", used, err)
	}
	svc.WaitWarmups()

	// 2. Global cross-tenant query hits unified manifest (4 packed shards covering all 120 folders!).
	globalRes, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{
		Pattern: "cross_tenant_global_token",
	})
	if err != nil || !used {
		t.Fatalf("expected warm global query used=true err=nil, got used=%v err=%v", used, err)
	}
	if globalRes.Stats.ShardsTotal != 4 {
		t.Fatalf("expected 120 folders to pack into 4 unified shards, got %d", globalRes.Stats.ShardsTotal)
	}
	if len(globalRes.Matches) != 2 {
		t.Fatalf("expected 2 cross-tenant global matches (acct_012 + acct_087), got %+v", globalRes.Matches)
	}

	// 3. Single-account query against the same unified global manifest routes to ONLY 1/4 shards!
	singleRes, used, err := svc.SearchCodeAtCommit(ctx, c1.Id, SearchCodeRequest{
		Pattern:      "cross_tenant_global_token",
		PathPrefixes: []string{"/acct_087"},
	})
	if err != nil || !used {
		t.Fatalf("single-account query failed: used=%v err=%v", used, err)
	}
	if singleRes.Stats.ShardsRouted != 1 || len(singleRes.Matches) != 1 || singleRes.Matches[0].Path != "acct_087/app/main.go" {
		t.Fatalf("expected 1 routed shard and 1 match in acct_087, got routed=%d matches=%+v", singleRes.Stats.ShardsRouted, singleRes.Matches)
	}

	// 4. Unrelated tenant commit (acct_001) incurs ZERO delta files when querying acct_087 on global manifest!
	c2 := commitTreeEdits(t, ctx, objStore, trees, repo, c1.Id, map[string]string{
		"/acct_001/app/main.go": "package app\n\nfunc Run_001() string { return \"edited\" }\n",
	}, nil)
	acct87AtC2, used, err := svc.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		Pattern:      "cross_tenant_global_token",
		PathPrefixes: []string{"/acct_087"},
	})
	if err != nil || !used || len(acct87AtC2.Matches) != 1 || acct87AtC2.Stats.DeltaFilesScanned != 0 {
		t.Fatalf("expected zero delta when unrelated tenant commits on global manifest: used=%v err=%v stats=%+v", used, err, acct87AtC2.Stats)
	}
}

type countingWrapStore struct {
	objectstore.Store
	mu        sync.Mutex
	fullReads int
	blobReads int
}

func (c *countingWrapStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset == 0 && length == 0 {
		c.mu.Lock()
		c.fullReads++
		if strings.HasPrefix(key, "blobs/") {
			c.blobReads++
		}
		c.mu.Unlock()
	}
	return c.Store.Get(ctx, key, offset, length)
}

func (c *countingWrapStore) reset() {
	c.mu.Lock()
	c.fullReads = 0
	c.blobReads = 0
	c.mu.Unlock()
}

func (c *countingWrapStore) fullReadCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fullReads
}

func (c *countingWrapStore) blobReadCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blobReads
}

func TestServiceBoundedTreeWalkEarlyAbortAndUncachedBulkBuilds(t *testing.T) {
	ctx := context.Background()
	backing := newCountingStore()
	hotReads := &countingWrapStore{Store: backing}
	bulkRaw := &countingWrapStore{Store: backing}
	trees := treestore.New(backing)
	repo := newTestCommitRepo()

	// Create 60 directories with 2 files each (120 files total).
	files := make(map[string]string, 120)
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("/tenant%03d/pkg/a.go", i)] = fmt.Sprintf("package pkg\nfunc Alpha%03d() {}\n", i)
		files[fmt.Sprintf("/tenant%03d/pkg/b.go", i)] = fmt.Sprintf("package pkg\nfunc Beta%03d() {}\n", i)
	}
	c1 := commitTreeEdits(t, ctx, backing, trees, repo, "", files, nil)

	// 1. Bounded tree walk must abort early with ErrAutoIndexLimitExceeded without
	//    walking the entire tree or touching hotReads.
	cappedSvc, err := NewService(ServiceConfig{
		Objects:           hotReads,
		PointerObjects:    bulkRaw,
		BulkObjects:       bulkRaw,
		Commits:           repo,
		MaxAutoIndexFiles: 10,
	})
	if err != nil {
		t.Fatalf("NewService(capped): %v", err)
	}
	defer cappedSvc.Close()

	hotReads.reset()
	bulkRaw.reset()
	if _, err := cappedSvc.IndexCommit(ctx, c1.Id); !errors.Is(err, ErrAutoIndexLimitExceeded) {
		t.Fatalf("expected ErrAutoIndexLimitExceeded, got %v", err)
	}
	// Total tree has 1 root + 60 tenant dirs + 60 pkg dirs = 121 directory nodes.
	// LIFO DFS early abort at 10 files must read far fewer nodes than the full tree.
	if got := bulkRaw.fullReadCount(); got >= 80 {
		t.Fatalf("expected listFilesBounded to abort early, got %d bulk full reads", got)
	}

	// 2. Full streaming build on a single scope must read blobs and write shards
	//    through BulkObjects (bulkRaw), never polluting the hot Objects cache
	//    with cold bulk blobs.
	hotReads.reset()
	bulkRaw.reset()
	ptr, err := cappedSvc.IndexScopeCommit(ctx, "tenant001", c1.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(tenant001): %v", err)
	}
	if bulkRaw.blobReadCount() != 2 {
		t.Fatalf("expected bulk build to read 2 blobs via BulkObjects, got %d", bulkRaw.blobReadCount())
	}
	if got := hotReads.blobReadCount(); got != 0 {
		t.Fatalf("expected 0 cold blobs read through hot Objects cache, got %d", got)
	}

	// 3. buildShard(..., releaseInput=true) must produce a byte-identical ShardID
	//    to BuildShard(..., releaseInput=false) while clearing input blob slices.
	sample := []InputFile{
		{Path: "tenant001/pkg/a.go", Content: []byte("package pkg\nfunc Alpha001() {}\n")},
		{Path: "tenant001/pkg/b.go", Content: []byte("package pkg\nfunc Beta001() {}\n")},
	}
	copySample := append([]InputFile(nil), sample...)
	metaKeep, err := BuildShard(ctx, backing, sample, BuildOptions{})
	if err != nil {
		t.Fatalf("BuildShard(keep): %v", err)
	}
	metaRelease, err := buildShard(ctx, backing, copySample, BuildOptions{}, true)
	if err != nil {
		t.Fatalf("buildShard(release): %v", err)
	}
	if metaKeep.ShardID != metaRelease.ShardID {
		t.Fatalf("ShardID mismatch between keep (%s) and release (%s)", metaKeep.ShardID, metaRelease.ShardID)
	}
	for i, f := range copySample {
		if f.Content != nil {
			t.Fatalf("expected copySample[%d].Content to be released, still len=%d", i, len(f.Content))
		}
	}
	if ptr.Scope != "tenant001" {
		t.Fatalf("unexpected ptr scope: %q", ptr.Scope)
	}
}

func TestServiceFindBaseManifestZeroAncestorReadsWhenGlobalAbsent(t *testing.T) {
	ctx := context.Background()
	backing := newCountingStore()
	hotReads := &countingWrapStore{Store: backing}
	ptrReads := &countingWrapStore{Store: backing}
	trees := treestore.New(backing)
	repo := newTestCommitRepo()

	// Build a 10-commit chain under /gitslice.
	var last *corev1.Commit
	parentID := ""
	for i := 0; i < 10; i++ {
		last = commitTreeEdits(t, ctx, backing, trees, repo, parentID, map[string]string{
			"/gitslice/pkg/a.go": fmt.Sprintf("package pkg\nfunc FastLookup%d() { /* ZeroAncestor404Token */ }\n", i),
		}, nil)
		parentID = last.Id
	}

	svc, err := NewService(ServiceConfig{
		Objects:        hotReads,
		PointerObjects: ptrReads,
		BulkObjects:    backing,
		Commits:        repo,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	// Index only the "gitslice" scope (global "" stays absent).
	if _, err := svc.IndexScopeCommit(ctx, "gitslice", last.Id); err != nil {
		t.Fatalf("IndexScopeCommit: %v", err)
	}

	// First query populates negative cache for global "" and TOC cache for "gitslice".
	res1, used, err := svc.SearchCodeAtCommit(ctx, last.Id, SearchCodeRequest{
		Pattern:      "ZeroAncestor404Token",
		PathPrefixes: []string{"/gitslice"},
		MaxResults:   10,
	})
	if err != nil || !used || len(res1.Matches) != 1 {
		t.Fatalf("first SearchCodeAtCommit: used=%v err=%v res=%+v", used, err, res1)
	}

	// Second warm query must incur 0 pointer reads (negative-cached global +
	// positive-cached gitslice latest.json) and 0 search/commits/* 404 lookups!
	hotReads.reset()
	ptrReads.reset()
	res2, used, err := svc.SearchCodeAtCommit(ctx, last.Id, SearchCodeRequest{
		Pattern:      "ZeroAncestor404Token",
		PathPrefixes: []string{"/gitslice"},
		MaxResults:   10,
	})
	if err != nil || !used || len(res2.Matches) != 1 {
		t.Fatalf("second SearchCodeAtCommit: used=%v err=%v res=%+v", used, err, res2)
	}
	if got := ptrReads.fullReadCount(); got != 0 {
		t.Fatalf("expected 0 latest.json pointer reads on warm repeat query, got %d", got)
	}
	// Only the 1 verified candidate blob read should hit hotReads (0 commit pointer reads).
	if got := hotReads.fullReadCount() - hotReads.blobReadCount(); got != 0 {
		t.Fatalf("expected 0 non-blob full reads (no 16-hop ancestor 404s), got %d", got)
	}

	// Publishing global manifest must immediately invalidate the negative cache.
	if _, err := svc.IndexCommit(ctx, last.Id); err != nil {
		t.Fatalf("IndexCommit: %v", err)
	}
	if !svc.HasScopeManifest(ctx, "") {
		t.Fatalf("expected HasScopeManifest(\"\")=true immediately after IndexCommit")
	}
}

func TestIndexScopeCommitDistributedLeaseCoordination(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	obj := newCountingStore()
	trees := treestore.New(obj)
	repo := newTestCommitRepo()

	c1 := commitTreeEdits(t, ctx, obj, trees, repo, "", map[string]string{
		"/acme/a.go": "package acme\nfunc One() string { return \"TokenOne\" }\n",
	}, nil)
	c2 := commitTreeEdits(t, ctx, obj, trees, repo, c1.Id, map[string]string{
		"/acme/a.go": "package acme\nfunc One() string { return \"TokenOne\" }\n",
		"/acme/b.go": "package acme\nfunc Two() string { return \"TokenTwo\" }\n",
	}, nil)

	svcA, err := NewService(ServiceConfig{
		Objects: obj,
		Commits: repo,
		Leases:  mem.Coordinator,
		NodeID:  "pod-a",
	})
	if err != nil {
		t.Fatalf("NewService(pod-a): %v", err)
	}
	defer svcA.Close()

	svcB, err := NewService(ServiceConfig{
		Objects: obj,
		Commits: repo,
		Leases:  mem.Coordinator,
		NodeID:  "pod-b",
	})
	if err != nil {
		t.Fatalf("NewService(pod-b): %v", err)
	}
	defer svcB.Close()

	// Seed c1 on pod-a and populate pod-b's latestByScope cache.
	if _, err := svcA.IndexScopeCommit(ctx, "acme", c1.Id); err != nil {
		t.Fatalf("pod-a IndexScopeCommit(c1): %v", err)
	}
	if !svcB.HasScopeManifest(ctx, "acme") {
		t.Fatal("expected pod-b to observe c1 manifest")
	}

	// While another replica holds "searchshard:acme", IndexScopeCommit must not clobber latest.json.
	leaseName := storage.SearchShardLeaseName("acme")
	ok, err := mem.Coordinator.TryAcquireLease(ctx, leaseName, "pod-holder", time.Minute)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(pod-holder) = (%v, %v)", ok, err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if _, err := svcB.IndexScopeCommit(shortCtx, "acme", c2.Id); err == nil {
		t.Fatal("expected pod-b IndexScopeCommit to fail while pod-holder holds scope lease")
	}
	// Release asynchronously while pod-b is waiting -> pod-b acquires, refreshes latest.json, and indexes c2.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = mem.Coordinator.ReleaseLease(context.Background(), leaseName, "pod-holder")
	}()
	ptr2, err := svcB.IndexScopeCommit(ctx, "acme", c2.Id)
	if err != nil {
		t.Fatalf("pod-b IndexScopeCommit(c2) after lease release: %v", err)
	}
	if ptr2.CommitID != c2.Id {
		t.Fatalf("ptr2.CommitID = %q, want %q", ptr2.CommitID, c2.Id)
	}

	// Verify lease was released cleanly after indexing completed.
	ok, err = mem.Coordinator.TryAcquireLease(ctx, leaseName, "pod-verify", time.Second)
	if err != nil || !ok {
		t.Fatalf("expected searchshard:acme lease to be released after IndexScopeCommit, got (%v, %v)", ok, err)
	}
	_ = mem.Coordinator.ReleaseLease(ctx, leaseName, "pod-verify")
}
