package postgres

import (
	"database/sql"
	"errors"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestStoragePathHeadRejectsSamePathBeforePublish(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	path := "/acme/payment/conflict.go"
	firstBlobID, firstHash := upsertTestBlob(t, ctx, store, "package payment\nconst V = 1\n")
	secondBlobID, secondHash := upsertTestBlob(t, ctx, store, "package payment\nconst V = 2\n")

	first := createDraftPatchset(t, ctx, store, base.CommitId, path, firstBlobID, firstHash)
	second := createDraftPatchset(t, ctx, store, base.CommitId, path, secondBlobID, secondHash)

	if _, err := store.Changesets().Submit(ctx, first.ChangesetId, first.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Changesets().Submit(ctx, second.ChangesetId, second.Id); !errors.Is(err, ErrConflict) {
		t.Fatalf("second submit err = %v, want ErrConflict", err)
	}
	ref := getTestRef(t, ctx, store)
	if ref.CommitId != base.CommitId {
		t.Fatal("ref moved before pending publish was processed")
	}
}

func TestStorageDisjointPendingPublishesAsBatch(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	firstBlobID, firstHash := upsertTestBlob(t, ctx, store, "package payment\nconst A = 1\n")
	secondBlobID, secondHash := upsertTestBlob(t, ctx, store, "package payment\nconst B = 1\n")

	first := createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/a.go", firstBlobID, firstHash)
	second := createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/b.go", secondBlobID, secondHash)
	if _, err := store.Changesets().Submit(ctx, first.ChangesetId, first.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Changesets().Submit(ctx, second.ChangesetId, second.Id); err != nil {
		t.Fatal(err)
	}
	published, err := store.Changesets().PublishPending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if published != 2 {
		t.Fatalf("published = %d, want 2", published)
	}
	ref := getTestRef(t, ctx, store)
	for _, path := range []string{"/acme/payment/a.go", "/acme/payment/b.go"} {
		if _, err := store.Repository().GetFile(ctx, ref.CommitId, path); err != nil {
			t.Fatalf("GetFile(%s): %v", path, err)
		}
	}
}

func TestStorageRefreshesDirectoryPathHeadsAfterPublish(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	firstBlobID, firstHash := upsertTestBlob(t, ctx, store, "package payment\nconst A = 1\n")
	first := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "mkdir", Path: "/acme/payment/src"},
		{Op: "upsert", Path: "/acme/payment/src/a.go", BlobId: firstBlobID, ContentHash: firstHash, Mode: 0o100644},
	})
	if _, err := store.Changesets().Submit(ctx, first.ChangesetId, first.Id); err != nil {
		t.Fatal(err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}

	base = getTestRef(t, ctx, store)
	secondBlobID, secondHash := upsertTestBlob(t, ctx, store, "package payment\nconst B = 1\n")
	second := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "mkdir", Path: "/acme/payment/src"},
		{Op: "upsert", Path: "/acme/payment/src/b.go", BlobId: secondBlobID, ContentHash: secondHash, Mode: 0o100644},
	})
	if _, err := store.Changesets().Submit(ctx, second.ChangesetId, second.Id); err != nil {
		t.Fatalf("second submit should accept existing mkdir after publish: %v", err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}
	ref := getTestRef(t, ctx, store)
	for _, path := range []string{"/acme/payment/src/a.go", "/acme/payment/src/b.go"} {
		if _, err := store.Repository().GetFile(ctx, ref.CommitId, path); err != nil {
			t.Fatalf("GetFile(%s): %v", path, err)
		}
	}
}

func TestStorageRefreshesRenamedDirectoryDescendantPathHeads(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)
	firstBlobID, firstHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst A = 1\n")
	secondBlobID, secondHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst B = 1\n")
	seed := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "mkdir", Path: "/acme/payment/src"},
		{Op: "mkdir", Path: "/acme/payment/src/nested"},
		{Op: "upsert", Path: "/acme/payment/src/a.go", BlobId: firstBlobID, ContentHash: firstHash, Mode: 0o100644},
		{Op: "upsert", Path: "/acme/payment/src/nested/b.go", BlobId: secondBlobID, ContentHash: secondHash, Mode: 0o100644},
	})
	if _, err := store.Changesets().Submit(ctx, seed.ChangesetId, seed.Id); err != nil {
		t.Fatal(err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}

	base = getTestRef(t, ctx, store)
	move := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:      "rename",
		OldPath: "/acme/payment/src",
		Path:    "/acme/payment/moved",
	}})
	if _, err := store.Changesets().Submit(ctx, move.ChangesetId, move.Id); err != nil {
		t.Fatal(err)
	}
	if published, err := store.Changesets().PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	} else if published != 1 {
		t.Fatalf("published = %d, want 1", published)
	}

	ref := getTestRef(t, ctx, store)
	if _, err := store.Repository().GetFile(ctx, ref.CommitId, "/acme/payment/moved/nested/b.go"); err != nil {
		t.Fatalf("moved file not readable: %v", err)
	}
	rootTreeID, err := store.Repository().RootTreeForCommit(ctx, ref.CommitId)
	if err != nil {
		t.Fatal(err)
	}
	wantHeads := map[string]PathHead{}
	for _, p := range []string{
		"/acme",
		"/acme/payment",
		"/acme/payment/moved",
		"/acme/payment/moved/a.go",
		"/acme/payment/moved/nested",
		"/acme/payment/moved/nested/b.go",
	} {
		entry, err := store.Repository().GetEntryAtTree(ctx, rootTreeID, p)
		if err != nil {
			t.Fatal(err)
		}
		wantHeads[p] = pathHeadFromTreeEntry(*entry)
	}
	for _, p := range []string{
		"/acme/payment/src",
		"/acme/payment/src/a.go",
		"/acme/payment/src/nested",
		"/acme/payment/src/nested/b.go",
	} {
		wantHeads[p] = PathHead{
			Path:             p,
			EntryFingerprint: MissingEntryFingerprint(),
		}
	}
	assertPathHeadRowsForTest(t, ctx, store, wantHeads, move.ChangesetId, move.Id)

	report, err := store.VerifyIntegrity(ctx, objectStore)
	if err != nil || !report.OK() {
		t.Fatalf("integrity after directory rename failed: err=%v report=%#v", err, report)
	}
}

func TestHasConflictingProvisionalPathHeads(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	check := func(targetRef string, exactPaths, deletePrefixes []string) bool {
		t.Helper()
		var conflict bool
		err := execInTx(ctx, store.db, func(tx *sql.Tx) error {
			var err error
			conflict, err = hasConflictingProvisionalPathHeadsTx(ctx, tx, targetRef, exactPaths, deletePrefixes)
			return err
		})
		if err != nil {
			t.Fatalf("hasConflictingProvisionalPathHeadsTx(%q, %v, %v): %v", targetRef, exactPaths, deletePrefixes, err)
		}
		return conflict
	}

	// 1. Empty inputs always short-circuit cleanly.
	if check(DefaultTargetRef, nil, nil) {
		t.Fatal("expected false for empty exactPaths and deletePrefixes")
	}

	// 2. Seed and publish a file so path_heads has populated accepted_changeset_id,
	//    while pending_publish has zero pending/publishing rows -> fast-path returns false.
	base := getTestRef(t, ctx, store)
	blob1, hash1 := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst V = 1\n")
	ps1 := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "mkdir", Path: "/acme/payment/sub"},
		{Op: "upsert", Path: "/acme/payment/sub/published.go", BlobId: blob1, ContentHash: hash1, Mode: 0o100644},
	})
	if _, err := store.Changesets().Submit(ctx, ps1.ChangesetId, ps1.Id); err != nil {
		t.Fatalf("Submit(ps1): %v", err)
	}
	if n, err := store.Changesets().PublishPending(ctx, 10); err != nil || n != 1 {
		t.Fatalf("PublishPending(ps1) = (%d, %v), want (1, nil)", n, err)
	}
	if check(DefaultTargetRef, []string{"/acme/payment/sub/published.go"}, []string{"/acme/payment/sub"}) {
		t.Fatal("expected fast-path false when pending_publish has no pending/publishing rows")
	}

	// 3. Submit a provisional changeset on DefaultTargetRef (status = 'pending')
	//    and verify exact-path and delete-prefix conflict detection.
	base = getTestRef(t, ctx, store)
	blob2, hash2 := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst V = 2\n")
	ps2 := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/payment/sub/nested/pending.go", BlobId: blob2, ContentHash: hash2, Mode: 0o100644},
	})
	if _, err := store.Changesets().Submit(ctx, ps2.ChangesetId, ps2.Id); err != nil {
		t.Fatalf("Submit(ps2): %v", err)
	}

	if !check(DefaultTargetRef, []string{"/acme/payment/sub/nested/pending.go"}, nil) {
		t.Fatal("expected exact-path conflict while changeset is pending")
	}
	if check(DefaultTargetRef, []string{"/acme/payment/sub/unrelated.go"}, nil) {
		t.Fatal("expected no exact-path conflict for unrelated path")
	}
	if !check(DefaultTargetRef, nil, []string{"/acme/payment/sub/nested"}) {
		t.Fatal("expected delete-prefix conflict for parent directory of pending path")
	}
	if !check(DefaultTargetRef, nil, []string{"/acme/payment/sub/nested/pending.go"}) {
		t.Fatal("expected delete-prefix conflict for exact pending path")
	}
	if check(DefaultTargetRef, nil, []string{"/acme/payment/sub/nested2"}) {
		t.Fatal("expected no delete-prefix conflict for sibling directory prefix")
	}

	// 4. Transition pending_publish row to 'publishing' and verify BOTH exact-path
	//    and delete-prefix checks still detect the conflict.
	if _, err := store.db.ExecContext(ctx, `
		update pending_publish
		set status = 'publishing'
		where changeset_id = $1
	`, ps2.ChangesetId); err != nil {
		t.Fatalf("mark pending_publish publishing: %v", err)
	}
	if !check(DefaultTargetRef, []string{"/acme/payment/sub/nested/pending.go"}, nil) {
		t.Fatal("expected exact-path conflict while changeset is publishing")
	}
	if !check(DefaultTargetRef, nil, []string{"/acme/payment/sub"}) {
		t.Fatal("expected delete-prefix conflict while changeset is publishing")
	}

	// 5. Pending rows on a different target_ref must NOT block DefaultTargetRef,
	//    and DefaultTargetRef's publishing row must NOT block another target_ref.
	store.SetPerAccountRefs(true)
	otherSubject, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_other_ph", "other@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(other): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, otherSubject, "other"); err != nil {
		t.Fatalf("ChooseUsername(other): %v", err)
	}
	otherRef := storage.AccountMainRef("other")
	if check(otherRef, []string{"/acme/payment/sub/nested/pending.go"}, []string{"/acme/payment/sub"}) {
		t.Fatal("pending row on DefaultTargetRef unexpectedly blocked otherRef")
	}

	// Clear DefaultTargetRef pending_publish and leave a pending row ONLY on otherRef.
	if _, err := store.db.ExecContext(ctx, `
		update pending_publish
		set status = 'pending'
		where changeset_id = $1
	`, ps2.ChangesetId); err != nil {
		t.Fatalf("restore pending status: %v", err)
	}
	if n, err := store.Changesets().PublishPendingForRef(ctx, DefaultTargetRef, 10); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(DefaultTargetRef) = (%d, %v), want (1, nil)", n, err)
	}

	otherSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "other", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(other/home): %v", err)
	}
	otherHead, err := store.Repository().GetRef(ctx, otherRef)
	if err != nil {
		t.Fatalf("GetRef(other): %v", err)
	}
	otherBlob, otherHash := upsertTestBlobObject(t, ctx, store, objectStore, "package other\n")
	csOther, err := store.Changesets().Create(ctx, otherSubject, &corev1.CreateChangesetRequest{
		AuthoringSlice: otherSlice.Ref,
		TargetRef:      otherRef,
		BaseCommitId:   otherHead.CommitId,
		Title:          "other pending",
	})
	if err != nil {
		t.Fatalf("Create(other): %v", err)
	}
	psOther, err := store.Changesets().AddPatchset(ctx, csOther.Id, "", &corev1.Patchset{
		BaseCommitId: otherHead.CommitId,
		Author:       otherSubject,
		ChangedPaths: []string{"/other/file.go"},
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/other/file.go", BlobId: otherBlob, ContentHash: otherHash, Mode: 0o100644},
		},
		PathBases: []*corev1.PathBase{{
			Path:             "/other/file.go",
			BaseCommitId:     otherHead.CommitId,
			Exists:           false,
			EntryFingerprint: storage.MissingEntryFingerprint(),
		}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(other): %v", err)
	}
	if _, err := store.Changesets().Submit(ctx, csOther.Id, psOther.Id); err != nil {
		t.Fatalf("Submit(other): %v", err)
	}

	if check(DefaultTargetRef, []string{"/other/file.go", "/acme/payment/sub/nested/pending.go"}, []string{"/other", "/acme/payment/sub"}) {
		t.Fatal("pending row on otherRef unexpectedly blocked DefaultTargetRef")
	}
	if !check(otherRef, []string{"/other/file.go"}, nil) {
		t.Fatal("expected exact-path conflict on otherRef")
	}
	if !check(otherRef, nil, []string{"/other"}) {
		t.Fatal("expected delete-prefix conflict on otherRef")
	}
}
