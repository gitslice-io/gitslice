package postgres

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestPackedObjectStoreAndColdRead(t *testing.T) {
	t.Parallel()
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)

	packedStore := packed.New(fsStore, store.PackedObjects())
	pw, ok := packedStore.(*packed.Store)
	if !ok {
		t.Fatal("packed.New did not return *packed.Store")
	}
	objects := map[string][]byte{
		"blobs/sha256:compressible": []byte(strings.Repeat("hello packed world ", 200)),
		"blobs/sha256:tiny":         []byte("tiny"),
		"trees/sha256:tree1":        []byte(`{"entries":[{"name":"README.md","kind":"file"}]}`),
	}
	if err := pw.PutPack(ctx, "packs/blobs/test.pack", objects); err != nil {
		t.Fatalf("PutPack: %v", err)
	}

	// Simulate a cold restart with a fresh packed.Store instance (empty LRU cache).
	coldStore := packed.New(fsStore, store.PackedObjects())
	for key, want := range objects {
		rc, err := coldStore.Get(ctx, key, 0, 0)
		if err != nil {
			t.Fatalf("cold Get(%s): %v", key, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read cold Get(%s): %v", key, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("cold Get(%s) mismatch: got %d bytes, want %d", key, len(got), len(want))
		}
	}

	// Range read on a compressed packed blob.
	rc, err := coldStore.Get(ctx, "blobs/sha256:compressible", 6, 6)
	if err != nil {
		t.Fatalf("range Get: %v", err)
	}
	slice, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read range Get: %v", err)
	}
	if string(slice) != "packed" {
		t.Fatalf("range Get = %q, want %q", string(slice), "packed")
	}

	// Verify LookupPrimary and LookupBatchPrimary return the live primary rows.
	if loc, ok, err := store.PackedObjects().LookupPrimary(ctx, "blobs/sha256:compressible"); err != nil || !ok || loc.PackKey != "packs/blobs/test.pack" {
		t.Fatalf("LookupPrimary = (%+v, %v, %v), want packs/blobs/test.pack", loc, ok, err)
	}
	batchPrimary, err := store.PackedObjects().LookupBatchPrimary(ctx, []string{"blobs/sha256:compressible", "blobs/sha256:missing"})
	if err != nil {
		t.Fatalf("LookupBatchPrimary: %v", err)
	}
	if len(batchPrimary) != 1 || batchPrimary["blobs/sha256:compressible"].PackKey != "packs/blobs/test.pack" {
		t.Fatalf("LookupBatchPrimary = %+v, want only compressible", batchPrimary)
	}

	// DeleteKey removes the index entry cleanly.
	if err := store.PackedObjects().DeleteKey(ctx, "blobs/sha256:tiny"); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if _, ok, err := store.PackedObjects().Lookup(ctx, "blobs/sha256:tiny"); err != nil {
		t.Fatalf("Lookup after delete: %v", err)
	} else if ok {
		t.Fatal("expected deleted key to be absent from packed_objects")
	}
}

func TestPublishGitImportBatchPacksTreesAndDrainsBatchOutbox(t *testing.T) {
	t.Parallel()
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	packedStore := packed.New(fsStore, store.PackedObjects())
	store.SetTreeStore(treestore.New(packedStore))

	blobA, hashA := upsertTestBlob(t, ctx, store, "package payment\nconst V = 1\n")
	blobB, hashB := upsertTestBlob(t, ctx, store, "package payment\nconst V = 2\n")
	blobC, hashC := upsertTestBlob(t, ctx, store, "package payment\nconst C = 3\n")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	imp, err := store.Repository().GetOrCreateGitImport(ctx, "user_alice", "https://example.com/repo.git", "/acme/payment", sliceRef, "slice_acme_payment", DefaultTargetRef, "deep", 3)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}

	// Publish 3 commits in one batch: create files, update one, delete one.
	published, err := store.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		SubjectID: "user_alice",
		TargetRef: DefaultTargetRef,
		ImportID:  imp.ID,
		Commits: []storage.GitImportCommitSpec{
			{
				GitCommitID:  "git-commit-1",
				Position:     1,
				Title:        "initial",
				ChangedPaths: []string{"/acme/payment/a.go", "/acme/payment/sub/c.go"},
				FileEdits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/acme/payment/a.go", BlobId: blobA, Mode: 0o100644},
					{Op: "upsert", Path: "/acme/payment/sub/c.go", BlobId: blobC, Mode: 0o100644},
				},
			},
			{
				GitCommitID:  "git-commit-2",
				Position:     2,
				Title:        "update a",
				ChangedPaths: []string{"/acme/payment/a.go"},
				FileEdits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/acme/payment/a.go", BlobId: blobB, Mode: 0o100644},
				},
			},
			{
				GitCommitID:  "git-commit-3",
				Position:     3,
				Title:        "delete c",
				ChangedPaths: []string{"/acme/payment/sub/c.go"},
				FileEdits: []*corev1.FileEdit{
					{Op: "delete", Path: "/acme/payment/sub/c.go"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("PublishGitImportBatch: %v", err)
	}
	if len(published) != 3 {
		t.Fatalf("published = %d, want 3", len(published))
	}

	// commit_changed_paths should already be indexed synchronously inside the publish tx.
	if count := commitChangedPathCountForTest(t, ctx, store, published[0].NativeCommitID, "/acme/payment/a.go"); count != 1 {
		t.Fatalf("commit_changed_paths for commit 1 = %d, want 1", count)
	}
	if count := commitChangedPathCountForTest(t, ctx, store, published[2].NativeCommitID, "/acme/payment/sub/c.go"); count != 1 {
		t.Fatalf("commit_changed_paths for commit 3 = %d, want 1", count)
	}

	// Only 1 collapsed outbox row should be enqueued for the whole batch.
	if depth := outboxDepthForTest(t, ctx, store); depth != 1 {
		t.Fatalf("outbox depth = %d, want 1", depth)
	}

	drainCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := store.Changesets().WaitForOutboxDrain(drainCtx); err != nil {
		t.Fatalf("WaitForOutboxDrain: %v", err)
	}
	if depth := outboxDepthForTest(t, ctx, store); depth != 0 {
		t.Fatalf("outbox depth after drain = %d, want 0", depth)
	}

	// Targeted git import commit lookup should find only requested git IDs.
	byIDs, err := store.Repository().ListGitImportCommitsByGitIDs(ctx, imp.ID, []string{"git-commit-1", "git-commit-3", "missing"})
	if err != nil {
		t.Fatalf("ListGitImportCommitsByGitIDs: %v", err)
	}
	if len(byIDs) != 2 || byIDs[0].GitCommitID != "git-commit-1" || byIDs[1].GitCommitID != "git-commit-3" {
		t.Fatalf("ListGitImportCommitsByGitIDs = %#v, want commits 1 and 3", byIDs)
	}

	// Verify final files read back cleanly (including cold packed tree reads).
	store.SetTreeStore(treestore.New(packed.New(fsStore, store.PackedObjects())))
	head := getTestRef(t, ctx, store)
	entryA, err := store.Repository().GetFile(ctx, head.CommitId, "/acme/payment/a.go")
	if err != nil {
		t.Fatalf("GetFile a.go: %v", err)
	}
	if entryA.BlobID != blobB || entryA.ContentHash != hashB {
		t.Fatalf("a.go = %#v, want blob=%s hash=%s", entryA, blobB, hashB)
	}
	if _, err := store.Repository().GetFile(ctx, head.CommitId, "/acme/payment/sub/c.go"); err != ErrNotFound {
		t.Fatalf("GetFile deleted c.go err = %v, want ErrNotFound", err)
	}

	// Verify historical commit 1 still reads original blobA and c.go from packed trees.
	histA, err := store.Repository().GetFile(ctx, published[0].NativeCommitID, "/acme/payment/a.go")
	if err != nil || histA.ContentHash != hashA {
		t.Fatalf("historical commit 1 a.go = %#v, err=%v, want hash=%s", histA, err, hashA)
	}
	histC, err := store.Repository().GetFile(ctx, published[0].NativeCommitID, "/acme/payment/sub/c.go")
	if err != nil || histC.ContentHash != hashC {
		t.Fatalf("historical commit 1 c.go = %#v, err=%v, want hash=%s", histC, err, hashC)
	}

	// Verify current_path_entities reflects final state (a.go present, sub/c.go deleted).
	var aCount, cCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from current_path_entities where target_ref = $1 and path = '/acme/payment/a.go'`, DefaultTargetRef).Scan(&aCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `select count(*) from current_path_entities where target_ref = $1 and path = '/acme/payment/sub/c.go'`, DefaultTargetRef).Scan(&cCount); err != nil {
		t.Fatal(err)
	}
	if aCount != 1 || cCount != 0 {
		t.Fatalf("current_path_entities counts: a.go=%d c.go=%d, want 1 and 0", aCount, cCount)
	}
}

func TestPackedObjectStoreCompactIndexAndGCQueries(t *testing.T) {
	t.Parallel()
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)

	packedIdx := store.PackedObjects()
	packedStore := packed.New(fsStore, packedIdx).(*packed.Store)

	// Populate 3 packs:
	// - p_sparse: 10 trees (2 live, 8 dead -> compacted)
	// - p_dense:  4 trees  (4 live -> skipped)
	// - p_dead:   3 trees  (0 live -> deleted via keep predicate)
	// Plus 1 blob row in p_blobs to verify ListTreeCandidatesPage excludes blobs/.
	sparseObjs := map[string][]byte{}
	liveSet := map[string]bool{}
	for i := 0; i < 10; i++ {
		k := fmt.Sprintf("trees/sha256/aa/%02x/%060x.json", i, i+1)
		// Incompressible-ish distinct bytes so 2/10 live ratio is strictly < 0.50.
		payload := bytes.Repeat([]byte{byte(i*17 + 1), byte(i*31 + 3), byte(i*13 + 7), byte(i*29 + 11)}, 1024)
		for j := range payload {
			payload[j] ^= byte((j*37 + i*19) & 0xff)
		}
		sparseObjs[k] = payload
		if i < 2 {
			liveSet[k] = true
		}
	}
	if err := packedStore.PutPack(ctx, "packs/trees/p_sparse.pack", sparseObjs); err != nil {
		t.Fatalf("PutPack sparse: %v", err)
	}

	denseObjs := map[string][]byte{}
	for i := 0; i < 4; i++ {
		k := fmt.Sprintf("trees/sha256/bb/%02x/%060x.json", i, i+100)
		denseObjs[k] = []byte(fmt.Sprintf(`{"version":"gitslice.tree.v1","entries":[{"name":"d%d","kind":"file"}]}`, i))
		liveSet[k] = true
	}
	if err := packedStore.PutPack(ctx, "packs/trees/p_dense.pack", denseObjs); err != nil {
		t.Fatalf("PutPack dense: %v", err)
	}

	deadObjs := map[string][]byte{}
	for i := 0; i < 3; i++ {
		k := fmt.Sprintf("trees/sha256/cc/%02x/%060x.json", i, i+200)
		deadObjs[k] = []byte(fmt.Sprintf(`{"version":"gitslice.tree.v1","entries":[{"name":"x%d","kind":"file"}]}`, i))
	}
	if err := packedStore.PutPack(ctx, "packs/trees/p_dead.pack", deadObjs); err != nil {
		t.Fatalf("PutPack dead: %v", err)
	}

	if err := packedStore.PutPack(ctx, "packs/blobs/p_blobs.pack", map[string][]byte{
		"blobs/sha256/00/11/blob1": []byte("blob payload"),
	}); err != nil {
		t.Fatalf("PutPack blobs: %v", err)
	}
	liveSet["blobs/sha256/00/11/blob1"] = true

	// Backdate a live key in p_sparse to verify ReplacePack preserves its original created_at!
	keepKey := "trees/sha256/aa/00/" + fmt.Sprintf("%060x.json", 1)
	oldCreatedAt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := store.SQLDB().ExecContext(ctx, `update packed_objects set created_at = $1 where object_key = $2`, oldCreatedAt, keepKey); err != nil {
		t.Fatalf("backdate created_at: %v", err)
	}

	// Verify ListTreeCandidatesPage paginates strictly over trees/ and excludes blobs/.
	var allTreeCandidates []storage.PackedTreeGCCandidate
	after := ""
	pages := 0
	for {
		page, err := packedIdx.ListTreeCandidatesPage(ctx, after, 5)
		if err != nil {
			t.Fatalf("ListTreeCandidatesPage: %v", err)
		}
		if len(page) == 0 {
			break
		}
		pages++
		for _, c := range page {
			if !strings.HasPrefix(c.ObjectKey, "trees/") {
				t.Fatalf("ListTreeCandidatesPage returned non-tree key %q", c.ObjectKey)
			}
		}
		allTreeCandidates = append(allTreeCandidates, page...)
		after = page[len(page)-1].ObjectKey
	}
	if len(allTreeCandidates) != 17 || pages < 4 {
		t.Fatalf("ListTreeCandidatesPage got %d rows in %d pages, want 17 rows in >=4 pages", len(allTreeCandidates), pages)
	}

	// Verify FilterUnreferencedPackKeys identifies only packs with 0 rows.
	unref, err := packedIdx.FilterUnreferencedPackKeys(ctx, []string{
		"packs/trees/p_sparse.pack",
		"packs/trees/p_never_indexed.pack",
		"packs/blobs/p_blobs.pack",
	})
	if err != nil {
		t.Fatalf("FilterUnreferencedPackKeys: %v", err)
	}
	if len(unref) != 1 || unref[0] != "packs/trees/p_never_indexed.pack" {
		t.Fatalf("FilterUnreferencedPackKeys = %v, want [packs/trees/p_never_indexed.pack]", unref)
	}

	// CompactWithOptions using keep predicate must compact p_sparse, delete p_dead, skip p_dense & p_blobs!
	stats, err := packedStore.CompactWithOptions(ctx, func(id string) bool { return liveSet[id] }, packed.CompactOptions{
		MinLiveRatio: packed.DefaultCompactMinLiveRatio,
	})
	if err != nil {
		t.Fatalf("CompactWithOptions: %v", err)
	}
	if stats.PacksScanned != 4 || stats.PacksCompacted != 1 || stats.PacksDeleted != 1 || stats.PacksSkipped != 2 {
		t.Fatalf("unexpected CompactStats: %+v", stats)
	}
	if stats.BytesReclaimed <= 0 {
		t.Fatalf("expected positive BytesReclaimed, got %+v", stats)
	}

	// Old sparse pack and dead pack must be deleted from filesystem store.
	for _, gonePack := range []string{"packs/trees/p_sparse.pack", "packs/trees/p_dead.pack"} {
		if _, err := fsStore.Get(ctx, gonePack, 0, 0); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s deleted after compaction, err=%v", gonePack, err)
		}
	}

	// Verify created_at on keepKey was preserved across ReplacePack!
	var gotCreatedAt time.Time
	if err := store.SQLDB().QueryRowContext(ctx, `select created_at from packed_objects where object_key = $1`, keepKey).Scan(&gotCreatedAt); err != nil {
		t.Fatalf("query created_at after ReplacePack: %v", err)
	}
	if !gotCreatedAt.UTC().Equal(oldCreatedAt) {
		t.Fatalf("ReplacePack reset created_at: got %v, want %v", gotCreatedAt.UTC(), oldCreatedAt)
	}

	// Verify concurrently deleted keys are NOT resurrected by ReplacePack.
	deletedBeforeReplace := "trees/sha256/bb/00/" + fmt.Sprintf("%060x.json", 100)
	if err := packedIdx.DeleteKeys(ctx, []string{deletedBeforeReplace}); err != nil {
		t.Fatalf("DeleteKeys: %v", err)
	}
	if err := packedIdx.ReplacePack(ctx, "packs/trees/p_dense.pack", "packs/trees/p_dense.compact.pack", []packed.IndexedEntry{
		{ObjectKey: deletedBeforeReplace, Offset: 0, Length: 10, Codec: packed.CodecRaw, RawLength: 10},
	}); err != nil {
		t.Fatalf("ReplacePack: %v", err)
	}
	if _, found, err := packedIdx.Lookup(ctx, deletedBeforeReplace); err != nil || found {
		t.Fatalf("ReplacePack resurrected deleted key %s: found=%v err=%v", deletedBeforeReplace, found, err)
	}

	// Cold reads of surviving sparse live trees must succeed bit-for-bit!
	cold := packed.New(fsStore, packedIdx)
	for k := range sparseObjs {
		if !liveSet[k] {
			continue
		}
		rc, err := cold.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("cold Get(%s): %v", k, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, sparseObjs[k]) {
			t.Fatalf("cold Get(%s) mismatch: err=%v len=%d want=%d", k, err, len(got), len(sparseObjs[k]))
		}
	}
}

type fakeRows struct {
	cols []string
	data [][]driver.Value
	pos  int
}

func (r *fakeRows) Columns() []string { return r.cols }

func (r *fakeRows) Close() error { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.pos])
	r.pos++
	return nil
}

func makeRandomBytesForPackTest(seed int64, size int) []byte {
	rng := rand.New(rand.NewSource(seed))
	b := make([]byte, size)
	_, _ = rng.Read(b)
	return b
}

func runPackedCompactionScenario(t *testing.T, ctx context.Context, fsStore *filesystem.Store, idx *PackedObjectStore) {
	t.Helper()
	store := packed.New(fsStore, idx).(*packed.Store)

	// Pack 1 (sparse: 20% live -> compacted into a smaller pack).
	liveObjects := map[string][]byte{}
	deadKeys := []string{}
	p1 := map[string][]byte{}
	for i := 0; i < 10; i++ {
		k := fmt.Sprintf("blobs/sha256/p1-%02d", i)
		payload := makeRandomBytesForPackTest(int64(i+1), 4096)
		p1[k] = payload
		if i < 2 {
			liveObjects[k] = payload
		} else {
			deadKeys = append(deadKeys, k)
		}
	}
	if err := store.PutPack(ctx, "packs/blobs/p1.pack", p1); err != nil {
		t.Fatalf("PutPack p1: %v", err)
	}

	// Pack 2 (dense: 80% live -> skipped).
	p2 := map[string][]byte{}
	for i := 0; i < 5; i++ {
		k := fmt.Sprintf("blobs/sha256/p2-%02d", i)
		payload := makeRandomBytesForPackTest(int64(i+100), 4096)
		p2[k] = payload
		if i < 4 {
			liveObjects[k] = payload
		} else {
			deadKeys = append(deadKeys, k)
		}
	}
	if err := store.PutPack(ctx, "packs/blobs/p2.pack", p2); err != nil {
		t.Fatalf("PutPack p2: %v", err)
	}

	// Pack 3 (0% live trees -> deleted outright).
	p3 := map[string][]byte{
		"trees/sha256/dead-tree-1": []byte(strings.Repeat("dead-tree-1 ", 100)),
		"trees/sha256/dead-tree-2": []byte(strings.Repeat("dead-tree-2 ", 100)),
	}
	for k := range p3 {
		deadKeys = append(deadKeys, k)
	}
	if err := store.PutPack(ctx, "packs/trees/p3.pack", p3); err != nil {
		t.Fatalf("PutPack p3: %v", err)
	}

	stats, err := store.Compact(ctx, func(id string) bool {
		_, ok := liveObjects[id]
		return ok
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if stats.PacksScanned != 3 || stats.PacksCompacted != 1 || stats.PacksDeleted != 1 || stats.PacksSkipped != 1 {
		t.Fatalf("unexpected CompactStats: %+v", stats)
	}
	if stats.BytesReclaimed <= 0 {
		t.Fatalf("expected BytesReclaimed > 0, got %+v", stats)
	}

	// Verify old sparse pack and fully dead pack were removed from index and filesystem.
	packsAfter, err := idx.ListPacks(ctx)
	if err != nil {
		t.Fatalf("ListPacks after compact: %v", err)
	}
	if len(packsAfter) != 2 {
		t.Fatalf("packsAfter = %v, want 2 (compacted p1 + untouched p2)", packsAfter)
	}
	for _, pk := range packsAfter {
		if pk == "packs/blobs/p1.pack" || pk == "packs/trees/p3.pack" {
			t.Fatalf("expected old pack %s to be replaced/deleted, still in %v", pk, packsAfter)
		}
	}
	if _, err := fsStore.Get(ctx, "packs/blobs/p1.pack", 0, 0); err == nil {
		t.Fatal("expected old p1.pack deleted from backing store")
	}
	if _, err := fsStore.Get(ctx, "packs/trees/p3.pack", 0, 0); err == nil {
		t.Fatal("expected dead p3.pack deleted from backing store")
	}

	// Verify all live objects remain readable from a cold packed.Store instance.
	cold := packed.New(fsStore, idx)
	for k, want := range liveObjects {
		rc, err := cold.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("cold Get(%s) after compact: %v", k, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read cold Get(%s): %v", k, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("cold Get(%s) payload mismatch", k)
		}
	}

	// Verify dead keys from compacted/deleted packs are removed from the index.
	for _, k := range deadKeys {
		if strings.HasPrefix(k, "blobs/sha256/p2-") {
			continue // p2 was skipped (dense)
		}
		if _, found, err := idx.Lookup(ctx, k); err != nil {
			t.Fatalf("Lookup(%s): %v", k, err)
		} else if found {
			t.Fatalf("expected dead key %s to be absent from packed_objects index", k)
		}
	}
}

func TestPackedObjectStoreCompactionEndToEnd_Postgres(t *testing.T) {
	t.Parallel()
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	runPackedCompactionScenario(t, ctx, fsStore, store.PackedObjects())
}
