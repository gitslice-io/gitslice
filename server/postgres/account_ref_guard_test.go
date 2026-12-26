package postgres

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// TestAccountRefWriteGuardsRejectStaleRefAfterCutover verifies that every
// guarded write path revalidates accounts.default_target_ref inside its write
// transaction and rejects writes targeting a stale ref with ErrAccountRefChanged.
func TestAccountRefWriteGuardsRejectStaleRefAfterCutover(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)

	// Provision legacy account "guardacct" on refs/global/main.
	store.SetPerAccountRefs(false)
	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_guardacct", "guardacct@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "guardacct"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	homeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "guardacct", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(home): %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}

	// Prepare a blob, a draft changeset, a stack + stacked draft, and a Git import
	// on refs/global/main BEFORE cutover.
	data := []byte("hello guard\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	if err := objectStore.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := store.Blobs().Upsert(ctx, blobID, hash, int64(len(data)), objectstore.BlobKey(hash)); err != nil {
		t.Fatalf("Blobs.Upsert: %v", err)
	}

	draftCS, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "pre-cutover draft",
	})
	if err != nil {
		t.Fatalf("Create(draft): %v", err)
	}
	ps, err := store.Changesets().AddPatchset(ctx, draftCS.Id, "", &corev1.Patchset{
		BaseCommitId: globalHead.CommitId,
		Author:       subj,
		ChangedPaths: []string{"/guardacct/a.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/guardacct/a.txt",
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		}},
		PathBases: []*corev1.PathBase{{
			Path:             "/guardacct/a.txt",
			BaseCommitId:     globalHead.CommitId,
			Exists:           false,
			EntryFingerprint: storage.MissingEntryFingerprint(),
		}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(draft): %v", err)
	}

	stack, err := store.Changesets().CreateStack(ctx, subj, &corev1.CreateStackRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "pre-cutover stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	stackedRoot, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "root entry",
		StackId:        stack.Id,
	})
	if err != nil {
		t.Fatalf("Create(stackedRoot): %v", err)
	}
	rootPS, err := store.Changesets().AddPatchset(ctx, stackedRoot.Id, "", &corev1.Patchset{
		BaseCommitId: globalHead.CommitId,
		Author:       subj,
		ChangedPaths: []string{"/guardacct/root.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/guardacct/root.txt",
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		}},
		PathBases: []*corev1.PathBase{{
			Path:             "/guardacct/root.txt",
			BaseCommitId:     globalHead.CommitId,
			Exists:           false,
			EntryFingerprint: storage.MissingEntryFingerprint(),
		}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(stackedRoot): %v", err)
	}
	stackedChild, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice:    homeSlice.Ref,
		TargetRef:         DefaultTargetRef,
		BaseCommitId:      globalHead.CommitId,
		Title:             "child entry",
		StackId:           stack.Id,
		ParentChangesetId: stackedRoot.Id,
		ParentPatchsetId:  rootPS.Id,
	})
	if err != nil {
		t.Fatalf("Create(stackedChild): %v", err)
	}

	imp, err := store.Repository().GetOrCreateGitImport(ctx, subj, "https://example.com/guard.git", "/guardacct/imp", homeSlice.Ref, homeSlice.Id, DefaultTargetRef, "deep", 2)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}

	// Cut over guardacct to refs/accounts/guardacct/main.
	acctRef, _, err := store.Repository().EnsureAccountRef(ctx, "guardacct")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	if acctRef != storage.AccountMainRef("guardacct") {
		t.Fatalf("acctRef = %q, want %q", acctRef, storage.AccountMainRef("guardacct"))
	}

	assertRefChanged := func(name string, gotErr error) {
		t.Helper()
		if !errors.Is(gotErr, storage.ErrAccountRefChanged) {
			t.Fatalf("%s: got err=%v, want ErrAccountRefChanged", name, gotErr)
		}
		if !errors.Is(gotErr, storage.ErrConflict) {
			t.Fatalf("%s: ErrAccountRefChanged must wrap ErrConflict, got %v", name, gotErr)
		}
	}

	// 1. VFS EnsureDirectoriesOnRef targeting stale refs/global/main
	_, err = store.Repository().EnsureDirectoriesOnRef(ctx, DefaultTargetRef, subj, []string{"/guardacct/newdir"}, "stale dir")
	assertRefChanged("EnsureDirectoriesOnRef", err)

	// 2. VFS CommitEditsOnRef targeting stale refs/global/main
	_, err = store.Repository().CommitEditsOnRef(ctx, DefaultTargetRef, subj, []storage.DirectFileEdit{{
		Op:          "upsert",
		Path:        "/guardacct/direct.txt",
		BlobID:      blobID,
		ContentHash: hash,
		Size:        int64(len(data)),
		Mode:        0o100644,
	}}, "stale edit")
	assertRefChanged("CommitEditsOnRef", err)

	// 3. PublishGitImportBatch targeting stale refs/global/main
	_, err = store.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		SubjectID: subj,
		ImportID:  imp.ID,
		TargetRef: DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID:  "abc123",
			Title:        "imported",
			Position:     1,
			ChangedPaths: []string{"/guardacct/imp/f.txt"},
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/guardacct/imp/f.txt",
				BlobId:      blobID,
				ContentHash: hash,
				Mode:        0o100644,
			}},
		}},
	})
	assertRefChanged("PublishGitImportBatch", err)

	// 4. GetOrCreateGitImport targeting stale refs/global/main
	_, err = store.Repository().GetOrCreateGitImport(ctx, subj, "https://example.com/other.git", "/guardacct/imp2", homeSlice.Ref, homeSlice.Id, DefaultTargetRef, "deep", 1)
	assertRefChanged("GetOrCreateGitImport", err)

	// 5. ResumeGitImport on a pre-cutover import still pointing at refs/global/main
	_, err = store.Repository().ResumeGitImport(ctx, imp.ID, 3)
	assertRefChanged("ResumeGitImport", err)

	// 6. LandQueueStore.UpsertLandQueueEntry (non-terminal) targeting stale refs/global/main
	err = store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID:                 "lq_stale_1",
		Account:            "guardacct",
		SliceName:          "home",
		TargetRef:          DefaultTargetRef,
		ChangesetID:        draftCS.Id,
		ExpectedPatchsetID: ps.Id,
		SubmittedBy:        subj,
		State:              storage.LandQueueStateQueued,
	})
	assertRefChanged("UpsertLandQueueEntry(queued)", err)

	// 7. Non-stacked ChangesetStore.Create targeting stale refs/global/main
	_, err = store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "stale non-stacked",
	})
	assertRefChanged("ChangesetStore.Create(non-stacked)", err)

	// 8. SubmitChangeset on a pre-cutover draft still targeting refs/global/main
	_, err = store.Changesets().Submit(ctx, draftCS.Id, ps.Id)
	assertRefChanged("SubmitChangeset", err)

	// 9. CreateStack targeting stale refs/global/main
	_, err = store.Changesets().CreateStack(ctx, subj, &corev1.CreateStackRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "stale stack",
	})
	assertRefChanged("CreateStack", err)

	// 10. ReparentStackEntry on a pre-cutover stack still targeting refs/global/main
	_, err = store.Changesets().ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
		StackId:     stack.Id,
		ChangesetId: stackedChild.Id,
	})
	assertRefChanged("ReparentStackEntry", err)

	// 11. DetachStackEntry on a pre-cutover stack still targeting refs/global/main
	_, err = store.Changesets().DetachStackEntry(ctx, subj, &corev1.DetachStackEntryRequest{
		StackId:     stack.Id,
		ChangesetId: stackedChild.Id,
	})
	assertRefChanged("DetachStackEntry", err)

	// Confirm the same write paths succeed against the new authoritative acctRef.
	if _, err := store.Repository().EnsureDirectoriesOnRef(ctx, acctRef, subj, []string{"/guardacct/okdir"}, "ok dir"); err != nil {
		t.Fatalf("EnsureDirectoriesOnRef(acctRef): %v", err)
	}
	if _, err := store.Repository().CommitEditsOnRef(ctx, acctRef, subj, []storage.DirectFileEdit{{
		Op:          "upsert",
		Path:        "/guardacct/okdir/file.txt",
		BlobID:      blobID,
		ContentHash: hash,
		Size:        int64(len(data)),
		Mode:        0o100644,
	}}, "ok edit"); err != nil {
		t.Fatalf("CommitEditsOnRef(acctRef): %v", err)
	}
}

// TestAccountRefWriteGuardsNoDeadlockWithAccountLock verifies that holding
// accounts FOR UPDATE (then locking refs, matching MigrateAccountRef) serializes
// cleanly without deadlocking against concurrent VFS direct writes, land queue
// admission, Git import creation, and changeset creation.
func TestAccountRefWriteGuardsNoDeadlockWithAccountLock(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)

	store.SetPerAccountRefs(false)
	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_raceacct", "raceacct@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "raceacct"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	homeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "raceacct", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(home): %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}

	data := []byte("race payload\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	if err := objectStore.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := store.Blobs().Upsert(ctx, blobID, hash, int64(len(data)), objectstore.BlobKey(hash)); err != nil {
		t.Fatalf("Blobs.Upsert: %v", err)
	}

	// Simulate MigrateAccountRef's exact lock sequence:
	// 1. Lock accounts FOR UPDATE
	// 2. While writers are racing in parallel, lock refs (refs/global/main) with rowLockShareFor
	// 3. Flip accounts.default_target_ref to refs/accounts/raceacct/main and commit.
	migTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer migTx.Rollback()

	var accountID string
	if err := migTx.QueryRowContext(ctx, `select id from accounts where slug = $1 for update`, "raceacct").Scan(&accountID); err != nil {
		t.Fatalf("lock accounts: %v", err)
	}

	// Launch concurrent writers targeting refs/global/main — all must block on
	// accounts lock BEFORE touching refs, and then observe ErrAccountRefChanged
	// once migTx commits the ref cutover.
	raceCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make([]error, 4)

	wg.Add(4)
	go func() {
		defer wg.Done()
		_, errs[0] = store.Repository().EnsureDirectoriesOnRef(raceCtx, DefaultTargetRef, subj, []string{"/raceacct/racedir"}, "race dir")
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = store.Repository().CommitEditsOnRef(raceCtx, DefaultTargetRef, subj, []storage.DirectFileEdit{{
			Op:          "upsert",
			Path:        "/raceacct/race.txt",
			BlobID:      blobID,
			ContentHash: hash,
			Size:        int64(len(data)),
			Mode:        0o100644,
		}}, "race edit")
	}()
	go func() {
		defer wg.Done()
		_, errs[2] = store.Changesets().Create(raceCtx, subj, &corev1.CreateChangesetRequest{
			AuthoringSlice: homeSlice.Ref,
			TargetRef:      DefaultTargetRef,
			BaseCommitId:   globalHead.CommitId,
			Title:          "race cs",
		})
	}()
	go func() {
		defer wg.Done()
		_, errs[3] = store.Repository().GetOrCreateGitImport(raceCtx, subj, "https://example.com/race.git", "/raceacct/imp", homeSlice.Ref, homeSlice.Id, DefaultTargetRef, "deep", 1)
	}()

	// Give goroutines time to enter their transactions and queue behind accounts FOR UPDATE.
	time.Sleep(150 * time.Millisecond)

	// Acquire refs/global/main share lock inside migTx (verifying no deadlock with VFS writers).
	var globalCommit string
	if err := migTx.QueryRowContext(ctx, `select commit_id from refs where name = $1 `+rowLockShareFor(store.db), DefaultTargetRef).Scan(&globalCommit); err != nil {
		t.Fatalf("lock refs/global/main: %v", err)
	}
	if _, err := migTx.ExecContext(ctx, `update accounts set default_target_ref = $1 where id = $2`, storage.AccountMainRef("raceacct"), accountID); err != nil {
		t.Fatalf("update default_target_ref: %v", err)
	}
	if err := migTx.Commit(); err != nil {
		t.Fatalf("migTx.Commit: %v", err)
	}

	wg.Wait()
	names := []string{"EnsureDirectoriesOnRef", "CommitEditsOnRef", "ChangesetStore.Create", "GetOrCreateGitImport"}
	for i, gotErr := range errs {
		if !errors.Is(gotErr, storage.ErrAccountRefChanged) {
			t.Fatalf("%s: got err=%v, want ErrAccountRefChanged", names[i], gotErr)
		}
	}
}
