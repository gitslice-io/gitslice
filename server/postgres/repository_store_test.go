package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/proto/core/v1"
)

type countingTreeObjectStore struct {
	base treestore.ObjectStore
	gets atomic.Int64
}

func (s *countingTreeObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *countingTreeObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.gets.Add(1)
	return s.base.Get(ctx, key, offset, length)
}

func (s *countingTreeObjectStore) resetGets() {
	s.gets.Store(0)
}

func (s *countingTreeObjectStore) getCount() int64 {
	return s.gets.Load()
}

func TestRepositoryStoreGetFileAtMaterializedHeadUsesFlatIndex(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	blobID, contentHash := upsertTestBlob(t, ctx, store, "flat index head file\n")
	filePath := "/acme/payment/deep/one/two/head.txt"
	headCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      blobID,
		ContentHash: contentHash,
		Mode:        0o100644,
	}})
	requireMaterializedHead(t, ctx, store, headCommitID)

	rootTreeID, err := store.Repository().RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := store.Repository().GetFileAtTree(ctx, rootTreeID, filePath)
	if err != nil {
		t.Fatal(err)
	}

	counter.resetGets()
	got, err := store.Repository().GetFile(ctx, headCommitID, filePath)
	if err != nil {
		t.Fatal(err)
	}
	if *got != *want {
		t.Fatalf("GetFile = %#v, want tree entry %#v", got, want)
	}
	if gotReads := counter.getCount(); gotReads != 0 {
		t.Fatalf("tree object reads = %d, want 0 for materialized-head file read", gotReads)
	}
}

func TestRepositoryStoreGetFileHistoricalCommitFallsBackToTree(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	filePath := "/acme/payment/deep/history/file.txt"
	firstBlobID, firstHash := upsertTestBlob(t, ctx, store, "historical content\n")
	firstCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      firstBlobID,
		ContentHash: firstHash,
		Mode:        0o100644,
	}})

	secondBlobID, secondHash := upsertTestBlob(t, ctx, store, "head content\n")
	secondCommitID := publishRepositoryTestEdits(t, ctx, store, firstCommitID, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      secondBlobID,
		ContentHash: secondHash,
		Mode:        0o100755,
	}})
	requireMaterializedHead(t, ctx, store, secondCommitID)

	counter.resetGets()
	got, err := store.Repository().GetFile(ctx, firstCommitID, filePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.BlobID != firstBlobID || got.ContentHash != firstHash || got.Mode != 0o100644 {
		t.Fatalf("historical GetFile = %#v, want first blob/hash/mode", got)
	}
	if gotReads := counter.getCount(); gotReads == 0 {
		t.Fatal("tree object reads = 0, want historical commit read to fall back to tree")
	}
}

func TestRepositoryStoreGetFileStaleMarkerFallsBackToNewHeadTree(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	filePath := "/acme/payment/deep/stale/file.txt"
	firstBlobID, firstHash := upsertTestBlob(t, ctx, store, "old materialized content\n")
	firstCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      firstBlobID,
		ContentHash: firstHash,
		Mode:        0o100644,
	}})
	requireMaterializedHead(t, ctx, store, firstCommitID)

	secondBlobID, secondHash := upsertTestBlob(t, ctx, store, "new unmaterialized content\n")
	secondCommitID := publishRepositoryTestEdits(t, ctx, store, firstCommitID, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      secondBlobID,
		ContentHash: secondHash,
		Mode:        0o100755,
	}})

	counter.resetGets()
	got, err := store.Repository().GetFile(ctx, secondCommitID, filePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.BlobID != secondBlobID || got.ContentHash != secondHash || got.Mode != 0o100755 {
		t.Fatalf("stale-marker GetFile = %#v, want new head blob/hash/mode", got)
	}
	if gotReads := counter.getCount(); gotReads == 0 {
		t.Fatal("tree object reads = 0, want stale marker read to fall back to tree")
	}
}

func TestRepositoryStoreGetEntryDirectoryAtMaterializedHeadFallsBackToTree(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	dirPath := "/acme/payment/materialized_dir"
	headCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:   "mkdir",
		Path: dirPath,
	}})
	requireMaterializedHead(t, ctx, store, headCommitID)

	rootTreeID, err := store.Repository().RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := store.Repository().GetEntryAtTree(ctx, rootTreeID, dirPath)
	if err != nil {
		t.Fatal(err)
	}

	counter.resetGets()
	got, err := store.Repository().GetEntry(ctx, headCommitID, dirPath)
	if err != nil {
		t.Fatal(err)
	}
	if *got != *want {
		t.Fatalf("GetEntry directory = %#v, want tree entry %#v", got, want)
	}
	if got.Kind != "directory" || got.TreeID == "" {
		t.Fatalf("GetEntry directory = %#v, want directory with non-empty TreeID", got)
	}
	if gotReads := counter.getCount(); gotReads == 0 {
		t.Fatal("tree object reads = 0, want directory read to fall back to tree")
	}
}

func TestRepositoryStoreGetFileMissingPathAtMaterializedHead(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	blobID, contentHash := upsertTestBlob(t, ctx, store, "present content\n")
	headCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        "/acme/payment/present.txt",
		BlobId:      blobID,
		ContentHash: contentHash,
		Mode:        0o100644,
	}})
	requireMaterializedHead(t, ctx, store, headCommitID)

	counter.resetGets()
	_, err := store.Repository().GetFile(ctx, headCommitID, "/acme/payment/missing.txt")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing GetFile err = %v, want ErrNotFound", err)
	}
	if gotReads := counter.getCount(); gotReads != 0 {
		t.Fatalf("tree object reads = %d, want 0 for materialized-head missing file", gotReads)
	}

	counter.resetGets()
	_, err = store.Repository().GetEntry(ctx, headCommitID, "/acme/payment/missing.txt")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing GetEntry err = %v, want ErrNotFound", err)
	}
}

// TestRepositoryStoreIncrementalOutboxAdvancesMaterializedHead guards the
// production path: the index worker advances current_path_entities via
// ProcessOutbox (incremental), NOT RebuildDerivedIndexes. The materialized-head
// marker must be set on that path too, or the read fast path never engages.
func TestRepositoryStoreIncrementalOutboxAdvancesMaterializedHead(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	counter := useCountingTreeStore(store, objects)
	base := getTestRef(t, ctx, store)
	blobID, contentHash := upsertTestBlob(t, ctx, store, "incremental head file\n")
	filePath := "/acme/payment/deep/incremental/head.txt"
	headCommitID := publishRepositoryTestEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      blobID,
		ContentHash: contentHash,
		Mode:        0o100644,
	}})

	// Drain the outbox through the production incremental path. Do NOT call
	// RebuildDerivedIndexes here — that would mask a marker that is only set by
	// the full rebuild.
	if err := store.Changesets().WaitForOutboxDrain(ctx); err != nil {
		t.Fatal(err)
	}

	gotCommitID, ok, err := store.Repository().materializedHeadCommit(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || gotCommitID != headCommitID {
		t.Fatalf("materialized head = %q ok=%v, want %q from incremental outbox drain", gotCommitID, ok, headCommitID)
	}

	counter.resetGets()
	got, err := store.Repository().GetFile(ctx, headCommitID, filePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.ContentHash != contentHash {
		t.Fatalf("GetFile content hash = %q, want %q", got.ContentHash, contentHash)
	}
	if gotReads := counter.getCount(); gotReads != 0 {
		t.Fatalf("tree object reads = %d, want 0 after incremental materialization", gotReads)
	}
}

func TestCurrentPathEntityPrefixQueriesEscapeLikeMetacharacters(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	metaPrefix := `/acme/literal%_\dir`
	deletePrefix := `/acme/delete%_\dir`
	paths := []string{
		"/acme/pay",
		"/acme/pay/ledger.txt",
		"/acme/pay/reports/q1.txt",
		"/acme/payment/ledger.txt",
		"/acme/payroll/ledger.txt",
		metaPrefix,
		metaPrefix + "/inside.txt",
		`/acme/literalABCZ\dir/inside.txt`,
		`/acme/literal%_\dirish/inside.txt`,
		deletePrefix,
		deletePrefix + "/child.txt",
		deletePrefix + "/nested/grandchild.txt",
		`/acme/deleteABCZ\dir/child.txt`,
		`/acme/delete%_\dirish/child.txt`,
	}
	insertCurrentPathEntitiesForTest(t, ctx, store, paths)

	payEntities, err := store.Repository().CurrentPathEntitiesByPrefixes(ctx, DefaultTargetRef, []string{"/acme/pay"})
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, payEntities, []string{
		"/acme/pay",
		"/acme/pay/ledger.txt",
		"/acme/pay/reports/q1.txt",
	})

	metaEntities, err := store.Repository().CurrentPathEntitiesByPrefixes(ctx, DefaultTargetRef, []string{metaPrefix})
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, metaEntities, []string{
		metaPrefix,
		metaPrefix + "/inside.txt",
	})

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := deleteCurrentPathEntityTx(ctx, tx, DefaultTargetRef, deletePrefix, true); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	deletedEntities, err := store.Repository().CurrentPathEntitiesByPrefixes(ctx, DefaultTargetRef, []string{deletePrefix})
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, deletedEntities, nil)

	remainingEntities, err := store.Repository().CurrentPathEntitiesByPaths(ctx, DefaultTargetRef, []string{
		`/acme/deleteABCZ\dir/child.txt`,
		`/acme/delete%_\dirish/child.txt`,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertCurrentEntityPaths(t, remainingEntities, []string{
		`/acme/delete%_\dirish/child.txt`,
		`/acme/deleteABCZ\dir/child.txt`,
	})
}

func insertCurrentPathEntitiesForTest(t *testing.T, ctx context.Context, store *DB, paths []string) {
	t.Helper()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i, p := range paths {
		entityID := fmt.Sprintf("ent_prefix_query_%02d", i)
		if _, err := tx.ExecContext(ctx, `
			insert into fs_entities(account_id, entity_id, kind, created_at)
			values ('acct_acme', $1, 'file', now())
		`, entityID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into current_path_entities(target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at)
			values ($1, $2, 'acct_acme', $3, 'file', '', 33188, now())
		`, DefaultTargetRef, p, entityID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func assertCurrentEntityPaths(t *testing.T, entities []CurrentPathEntity, want []string) {
	t.Helper()
	got := make([]string, 0, len(entities))
	for _, entity := range entities {
		got = append(got, entity.Path)
	}
	if len(got) != len(want) {
		t.Fatalf("paths = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("paths = %#v, want %#v", got, want)
		}
	}
}

func useCountingTreeStore(store *DB, base treestore.ObjectStore) *countingTreeObjectStore {
	counter := &countingTreeObjectStore{base: base}
	// Uncached, so every node read reaches the counter.
	store.SetTreeStore(treestore.NewUncached(counter))
	return counter
}

func publishRepositoryTestEdits(t *testing.T, ctx context.Context, store *DB, baseCommitID string, edits []*corev1.FileEdit) string {
	t.Helper()
	patchset := createDraftPatchsetWithEdits(t, ctx, store, baseCommitID, edits)
	if _, err := store.Changesets().Submit(ctx, patchset.ChangesetId, patchset.Id); err != nil {
		t.Fatal(err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}
	return getTestRef(t, ctx, store).CommitId
}

func requireMaterializedHead(t *testing.T, ctx context.Context, store *DB, wantCommitID string) {
	t.Helper()
	if err := store.Changesets().RebuildDerivedIndexes(ctx, DefaultTargetRef); err != nil {
		t.Fatal(err)
	}
	gotCommitID, ok, err := store.Repository().materializedHeadCommit(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("materialized head marker was not recorded")
	}
	if gotCommitID != wantCommitID {
		t.Fatalf("materialized head = %s, want %s", gotCommitID, wantCommitID)
	}
}

func TestTreeAuthorizationLookups(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	baseTreeID, err := store.Repository().RootTreeForCommit(ctx, base.CommitId)
	if err != nil {
		t.Fatal(err)
	}

	blobID, contentHash := upsertTestBlob(t, ctx, store, "# Design\n")
	ps := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        "/acme/payment/design.md",
		BlobId:      blobID,
		ContentHash: contentHash,
		Mode:        0o100644,
	}})

	published, err := store.Repository().HasCommitWithRootTree(ctx, baseTreeID)
	if err != nil {
		t.Fatal(err)
	}
	if !published {
		t.Fatalf("HasCommitWithRootTree(%s) = false, want true", baseTreeID)
	}

	draftPublished, err := store.Repository().HasCommitWithRootTree(ctx, ps.ResultTreeId)
	if err != nil {
		t.Fatal(err)
	}
	if draftPublished {
		t.Fatalf("HasCommitWithRootTree(%s) = true, want false for draft tree", ps.ResultTreeId)
	}

	slices, err := store.Changesets().AuthoringSlicesForTree(ctx, ps.ResultTreeId)
	if err != nil {
		t.Fatal(err)
	}
	if len(slices) != 1 || slices[0].GetAccount() != "acme" || slices[0].GetSlice() != "payment" {
		t.Fatalf("AuthoringSlicesForTree(%s) = %+v, want [acme/payment]", ps.ResultTreeId, slices)
	}

	baseSlices, err := store.Changesets().AuthoringSlicesForTree(ctx, ps.BaseTreeId)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseSlices) != 1 || baseSlices[0].GetAccount() != "acme" || baseSlices[0].GetSlice() != "payment" {
		t.Fatalf("AuthoringSlicesForTree(%s) = %+v, want [acme/payment]", ps.BaseTreeId, baseSlices)
	}

	none, err := store.Changesets().AuthoringSlicesForTree(ctx, "sha256:missing")
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("AuthoringSlicesForTree(missing) = %+v, want empty", none)
	}

	byID, err := store.Changesets().AuthoringSlicesByIDs(ctx, []string{ps.GetChangesetId(), ps.GetChangesetId(), "cs_missing", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(byID) != 1 || byID[ps.GetChangesetId()].GetAccount() != "acme" || byID[ps.GetChangesetId()].GetSlice() != "payment" {
		t.Fatalf("AuthoringSlicesByIDs = %+v, want {%s: acme/payment}", byID, ps.GetChangesetId())
	}
	emptyByID, err := store.Changesets().AuthoringSlicesByIDs(ctx, nil)
	if err != nil || len(emptyByID) != 0 {
		t.Fatalf("AuthoringSlicesByIDs(nil) = (%+v, %v), want empty", emptyByID, err)
	}
}
