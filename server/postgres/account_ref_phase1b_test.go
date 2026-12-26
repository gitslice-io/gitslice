package postgres

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestAccountRefPhase1BWriteGuardsAndMutationLog(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)

	store.SetPerAccountRefs(false)
	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_p1b_guard", "p1b_guard@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "p1bguard"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	homeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "p1bguard", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(home): %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}

	data := []byte("phase1b guard payload\n")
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
		Title:          "draft before cutover",
	})
	if err != nil {
		t.Fatalf("Create(draft): %v", err)
	}
	stack, err := store.Changesets().CreateStack(ctx, subj, &corev1.CreateStackRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "stack before cutover",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	stackedCS, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		StackId:        stack.Id,
		Title:          "stacked draft",
	})
	if err != nil {
		t.Fatalf("Create(stacked): %v", err)
	}
	imp, err := store.Repository().GetOrCreateGitImport(ctx, subj, "https://github.com/p1b/repo.git", "/p1bguard/imported", homeSlice.Ref, homeSlice.Id, DefaultTargetRef, "history", 1)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}

	// Verify mutation log recorded the pre-cutover writes.
	var preMutationCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from account_ref_mutations where account_slug = $1`, "p1bguard").Scan(&preMutationCount); err != nil {
		t.Fatalf("count pre mutations: %v", err)
	}
	if preMutationCount < 4 {
		t.Fatalf("expected >= 4 mutation log rows before cutover, got %d", preMutationCount)
	}

	// Cut account over to per-account ref.
	accountRef, _, err := store.Repository().EnsureAccountRef(ctx, "p1bguard")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}

	// Existing global-ref records MUST reject further mutations after cutover.
	if _, err := store.Changesets().AddPatchset(ctx, draftCS.Id, "", &corev1.Patchset{
		BaseCommitId: globalHead.CommitId,
		Author:       subj,
		ChangedPaths: []string{"/p1bguard/a.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/p1bguard/a.txt",
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		}},
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("AddPatchset(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Changesets().SetStackBaseCommit(ctx, stack.Id, globalHead.CommitId); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("SetStackBaseCommit(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Changesets().SetStackStatus(ctx, stack.Id, "closed"); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("SetStackStatus(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if _, err := store.Changesets().MoveStackEntry(ctx, &corev1.MoveStackEntryRequest{
		StackId:      stack.Id,
		ChangesetId:  stackedCS.Id,
		SiblingOrder: 1,
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("MoveStackEntry(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Repository().CompleteGitImport(ctx, imp.ID, globalHead.CommitId); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("CompleteGitImport(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Repository().FailGitImport(ctx, imp.ID); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("FailGitImport(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Repository().RecordGitImportCommit(ctx, GitImportedCommitRecord{
		ImportID:       imp.ID,
		GitCommitID:    "deadbeef",
		NativeCommitID: globalHead.CommitId,
		Message:        "imported",
		Position:       1,
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("RecordGitImportCommit(stale) err = %v, want ErrAccountRefChanged", err)
	}

	// Post-cutover writes against the authoritative per-account ref succeed and advance mutation log.
	var baselineMaxID int64
	if err := store.db.QueryRowContext(ctx, `select coalesce(max(id), 0) from account_ref_mutations where account_slug = $1`, "p1bguard").Scan(&baselineMaxID); err != nil {
		t.Fatalf("max mutation id: %v", err)
	}
	acctHead, err := store.Repository().GetRef(ctx, accountRef)
	if err != nil {
		t.Fatalf("GetRef(account): %v", err)
	}
	newDraft, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
		AuthoringSlice: homeSlice.Ref,
		TargetRef:      accountRef,
		BaseCommitId:   acctHead.CommitId,
		Title:          "post-cutover draft",
	})
	if err != nil {
		t.Fatalf("Create(post-cutover): %v", err)
	}
	if _, err := store.Changesets().AddPatchset(ctx, newDraft.Id, "", &corev1.Patchset{
		BaseCommitId: acctHead.CommitId,
		Author:       subj,
		ChangedPaths: []string{"/p1bguard/b.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/p1bguard/b.txt",
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("AddPatchset(post-cutover): %v", err)
	}
	var afterMaxID int64
	if err := store.db.QueryRowContext(ctx, `select coalesce(max(id), 0) from account_ref_mutations where account_slug = $1`, "p1bguard").Scan(&afterMaxID); err != nil {
		t.Fatalf("max mutation id after: %v", err)
	}
	if afterMaxID <= baselineMaxID {
		t.Fatalf("expected mutation watermark to advance after post-cutover AddPatchset: before=%d after=%d", baselineMaxID, afterMaxID)
	}
}

func TestAccountRefPhase1BTransactionalProjectorGuards(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)

	store.SetPerAccountRefs(false)
	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_p1b_proj", "p1b_proj@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "p1bproj"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	homeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "p1bproj", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(home): %v", err)
	}

	// Cut account over to per-account ref.
	accountRef, _, err := store.Repository().EnsureAccountRef(ctx, "p1bproj")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}

	// Stale projector context targeting refs/global/main must fail inside the persistence tx.
	staleCtx := storage.WithExpectedAccountRef(ctx, "p1bproj", DefaultTargetRef)
	if err := store.Automations().SyncFolderSchedules(staleCtx, "p1bproj", "/p1bproj", []storage.AutomationSchedule{{
		Account:            "p1bproj",
		Folder:             "/p1bproj",
		AutomationID:       "p1bproj/nightly",
		CronExpr:           "0 0 * * *",
		Timezone:           "UTC",
		NextFireAt:         time.Now().UTC().Add(time.Hour),
		DefinitionCommitID: "sha256:1111",
	}}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("SyncFolderSchedules(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.Automations().SyncFolderInboundWebhooks(staleCtx, "p1bproj", "/p1bproj", []storage.InboundWebhook{{
		Account:            "p1bproj",
		Folder:             "/p1bproj",
		AutomationID:       "p1bproj/hook",
		SecretName:         "HOOK_SECRET",
		DefinitionCommitID: "sha256:1111",
	}}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("SyncFolderInboundWebhooks(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if _, err := store.Slices().CreateDefinition(staleCtx, subj, &corev1.SliceRef{Account: "p1bproj", Slice: "proj-new"}, &corev1.SliceDefinition{
		IncludedPaths: []string{"/p1bproj/app"},
		Visibility:    "private",
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("CreateDefinition(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if _, err := store.Slices().UpdateDefinition(staleCtx, subj, homeSlice.Id, homeSlice.DefinitionHash, &corev1.SliceDefinition{
		SliceId:       homeSlice.Id,
		IncludedPaths: []string{"/p1bproj"},
		Visibility:    "private",
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("UpdateDefinition(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if _, err := store.Slices().SetDescription(staleCtx, homeSlice.Id, "stale description"); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("SetDescription(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if _, err := store.GitMirrors().PutGitMirror(staleCtx, storage.GitMirror{
		SliceID: homeSlice.Id,
		Account: "p1bproj",
		Slice:   "home",
		URL:     "https://github.com/p1bproj/stale.git",
		Branch:  "main",
	}); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("PutGitMirror(stale) err = %v, want ErrAccountRefChanged", err)
	}
	if err := store.GitMirrors().DeleteGitMirror(staleCtx, homeSlice.Id); !errors.Is(err, storage.ErrAccountRefChanged) {
		t.Fatalf("DeleteGitMirror(stale) err = %v, want ErrAccountRefChanged", err)
	}

	// Authoritative projector context targeting refs/accounts/p1bproj/main succeeds cleanly.
	authCtx := storage.WithExpectedAccountRef(ctx, "p1bproj", accountRef)
	if _, err := store.Slices().SetDescription(authCtx, homeSlice.Id, "authoritative description"); err != nil {
		t.Fatalf("SetDescription(authoritative): %v", err)
	}
	if err := store.Automations().SyncFolderSchedules(authCtx, "p1bproj", "/p1bproj", []storage.AutomationSchedule{{
		Account:            "p1bproj",
		Folder:             "/p1bproj",
		AutomationID:       "p1bproj/nightly",
		CronExpr:           "0 0 * * *",
		Timezone:           "UTC",
		NextFireAt:         time.Now().UTC().Add(time.Hour),
		DefinitionCommitID: "sha256:2222",
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules(authoritative): %v", err)
	}
}

func TestAccountRefPhase1BRebuildStrictHydrationAndEntityPreservation(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	store.SetLogObjectStore(objectStore)

	store.SetPerAccountRefs(true)
	subjAlpha, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_p1b_alpha", "p1b_alpha@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alpha): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subjAlpha, "p1balpha"); err != nil {
		t.Fatalf("ChooseUsername(alpha): %v", err)
	}
	subjBeta, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_p1b_beta", "p1b_beta@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(beta): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subjBeta, "p1bbeta"); err != nil {
		t.Fatalf("ChooseUsername(beta): %v", err)
	}

	alphaSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "p1balpha", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(alpha): %v", err)
	}
	alphaRef := storage.AccountMainRef("p1balpha")

	putBlob := func(content string) (string, string) {
		raw := []byte(content)
		h := objectid.RawContentHash(raw)
		id := objectid.BlobID(raw)
		if err := objectStore.Put(ctx, objectstore.BlobKey(h), bytes.NewReader(raw)); err != nil {
			t.Fatalf("Put blob: %v", err)
		}
		if err := store.Blobs().Upsert(ctx, id, h, int64(len(raw)), objectstore.BlobKey(h)); err != nil {
			t.Fatalf("Upsert blob: %v", err)
		}
		return id, h
	}

	landEdits := func(title string, edits []*corev1.FileEdit, changed []string) (string, string) {
		head, err := store.Repository().GetRef(ctx, alphaRef)
		if err != nil {
			t.Fatalf("GetRef(%s): %v", alphaRef, err)
		}
		cs, err := store.Changesets().Create(ctx, subjAlpha, &corev1.CreateChangesetRequest{
			AuthoringSlice: alphaSlice.Ref,
			TargetRef:      alphaRef,
			BaseCommitId:   head.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("Create(%s): %v", title, err)
		}
		ps, err := store.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
			BaseCommitId: head.CommitId,
			Author:       subjAlpha,
			ChangedPaths: changed,
			FileEdits:    edits,
		})
		if err != nil {
			t.Fatalf("AddPatchset(%s): %v", title, err)
		}
		if _, err := store.Changesets().Submit(ctx, cs.Id, ps.Id); err != nil {
			t.Fatalf("Submit(%s): %v", title, err)
		}
		published, err := store.Changesets().PublishPending(ctx, 10)
		if err != nil || published != 1 {
			t.Fatalf("PublishPending(%s): published=%d err=%v", title, published, err)
		}
		if err := store.Changesets().WaitForOutboxDrain(ctx); err != nil {
			t.Fatalf("WaitForOutboxDrain(%s): %v", title, err)
		}
		newHead, err := store.Repository().GetRef(ctx, alphaRef)
		if err != nil {
			t.Fatalf("GetRef(%s after publish): %v", alphaRef, err)
		}
		return ps.Id, newHead.CommitId
	}

	// Commit 1: Create enough files in one patchset (> 2 KiB JSON) so the
	// patchset payload is archived to object storage (payload_object_key != "").
	var c1Edits []*corev1.FileEdit
	var c1Paths []string
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/p1balpha/src/file_%02d.txt", i)
		bid, bh := putBlob(fmt.Sprintf("file %02d initial content\n", i))
		c1Edits = append(c1Edits, &corev1.FileEdit{Op: "upsert", Path: p, BlobId: bid, ContentHash: bh, Mode: 0o100644})
		c1Paths = append(c1Paths, p)
	}
	ps1ID, _ := landEdits("add initial files", c1Edits, c1Paths)

	// Verify ps1 was offloaded to object storage.
	var ps1Key string
	if err := store.db.QueryRowContext(ctx, `select payload_object_key from patchsets where id = $1`, ps1ID).Scan(&ps1Key); err != nil {
		t.Fatalf("query ps1 payload_object_key: %v", err)
	}
	if ps1Key == "" || ps1Key == storage.EmptyObjectKeySentinel {
		t.Fatalf("expected ps1 to be offloaded to object storage, got key=%q", ps1Key)
	}

	// Commit 2: Rename file_00.txt -> renamed.txt and copy /p1balpha/src/file_01.txt -> /p1balpha/copied.txt.
	landEdits("rename and copy", []*corev1.FileEdit{
		{Op: "rename", OldPath: "/p1balpha/src/file_00.txt", Path: "/p1balpha/src/renamed.txt"},
		{Op: "copy", OldPath: "/p1balpha/src/file_01.txt", Path: "/p1balpha/copied.txt"},
	}, []string{"/p1balpha/src/file_00.txt", "/p1balpha/src/renamed.txt", "/p1balpha/copied.txt"})

	type entitySnap struct {
		path      string
		entityID  string
		parentID  string
		changeCnt int
	}
	snapshotEntities := func() map[string]entitySnap {
		rows, err := store.db.QueryContext(ctx, `
			select cpe.path, cpe.entity_id, coalesce(fe.parent_entity_id, ''),
			       (select count(*) from commit_entity_changes cec
			        where cec.target_ref = cpe.target_ref and cec.entity_id = cpe.entity_id)
			from current_path_entities cpe
			join fs_entities fe on fe.account_id = cpe.account_id and fe.entity_id = cpe.entity_id
			where cpe.target_ref = $1
			order by cpe.path
		`, alphaRef)
		if err != nil {
			t.Fatalf("snapshotEntities: %v", err)
		}
		defer rows.Close()
		out := map[string]entitySnap{}
		for rows.Next() {
			var s entitySnap
			if err := rows.Scan(&s.path, &s.entityID, &s.parentID, &s.changeCnt); err != nil {
				t.Fatalf("scan snapshot: %v", err)
			}
			out[s.path] = s
		}
		return out
	}

	before := snapshotEntities()
	if before["/p1balpha/copied.txt"].parentID == "" {
		t.Fatalf("expected /p1balpha/copied.txt to have parent_entity_id copy lineage, got %+v", before["/p1balpha/copied.txt"])
	}
	if before["/p1balpha/copied.txt"].parentID != before["/p1balpha/src/file_01.txt"].entityID {
		t.Fatalf("copied.txt parent = %q, want file_01 entity %q", before["/p1balpha/copied.txt"].parentID, before["/p1balpha/src/file_01.txt"].entityID)
	}

	// Read and temporarily delete ps1's archived object from objectStore.
	rc, err := objectStore.Get(ctx, ps1Key, 0, 0)
	if err != nil {
		t.Fatalf("Get(%s): %v", ps1Key, err)
	}
	ps1ArchiveBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", ps1Key, err)
	}
	if err := objectStore.Delete(ctx, ps1Key); err != nil {
		t.Fatalf("Delete(%s): %v", ps1Key, err)
	}

	// Rebuild MUST fail strictly and preserve existing indexes intact!
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); !errors.Is(err, storage.ErrArchivedPayloadMissing) {
		t.Fatalf("RebuildDerivedIndexes(missing archive) err = %v, want ErrArchivedPayloadMissing", err)
	}
	afterFailed := snapshotEntities()
	if !reflect.DeepEqual(before, afterFailed) {
		t.Fatalf("failed rebuild mutated existing indexes: before=%+v after=%+v", before, afterFailed)
	}

	// Restore archived payload and run TWO consecutive rebuilds.
	if err := objectStore.Put(ctx, ps1Key, bytes.NewReader(ps1ArchiveBytes)); err != nil {
		t.Fatalf("restore %s: %v", ps1Key, err)
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes #1: %v", err)
	}
	afterRebuild1 := snapshotEntities()
	// Every previously tracked entity (all files plus /p1balpha root dir) must
	// preserve its exact entity_id, parent copy lineage, and change count;
	// backfillCurrentEntitiesFromHeadTree also indexes implicit directories like
	// /p1balpha/src deterministically.
	for path, want := range before {
		got, ok := afterRebuild1[path]
		if !ok {
			t.Fatalf("rebuild #1 dropped path %s", path)
		}
		if got != want {
			t.Fatalf("rebuild #1 changed %s: got=%+v want=%+v", path, got, want)
		}
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes #2: %v", err)
	}
	afterRebuild2 := snapshotEntities()
	if !reflect.DeepEqual(afterRebuild1, afterRebuild2) {
		t.Fatalf("rebuild #2 was not identical to rebuild #1:\nafter1=%+v\nafter2=%+v", afterRebuild1, afterRebuild2)
	}

	// VerifyAccountRef passes cleanly for alpha.
	report, err := store.VerifyAccountRef(ctx, "p1balpha", objectStore)
	if err != nil || !report.OK() {
		t.Fatalf("VerifyAccountRef(p1balpha): report=%+v err=%v", report, err)
	}
}
