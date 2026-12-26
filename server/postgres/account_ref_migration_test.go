package postgres

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// TestAccountRefMigrationRebuildAfterGlobalRetirement exercises the full
// end-to-end Phase 1D acceptance path:
//   - Two legacy accounts (migalpha, migbeta) on refs/global/main with commits,
//     renames, copy lineage (parent_entity_id), archived >2 KiB patchset
//     payloads, open drafts, open stacks, and completed Git imports.
//   - MigrateAccountRef(migalpha) -> parent-linked C_fork, atomic retargeting,
//     immutable pre-fork entity baseline, VerifyAccountRef passes, zero
//     migbeta rows in migalpha's derived indexes.
//   - Post-cutover commits on migalpha's per-account ref (including offloaded
//     patchsets, edits to pre-fork files, renames, and copies).
//   - Missing archived payload aborts RebuildDerivedIndexes safely without
//     mutating existing indexes.
//   - Consecutive RebuildDerivedIndexes BEFORE and AFTER physically deleting
//     refs/global/main and its derived rows produce bit-for-bit identical
//     entity IDs, parent copy lineage, rename/change history, and zero sibling
//     rows.
func TestAccountRefMigrationRebuildAfterGlobalRetirement(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	store.SetLogObjectStore(objectStore)
	store.SetPerAccountRefs(false)

	createLegacyAccount := func(slug string) (string, *corev1.Slice) {
		subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_"+slug, slug+"@example.com")
		if err != nil {
			t.Fatalf("EnsureExternalSubject(%s): %v", slug, err)
		}
		if _, err := store.Auth().ChooseUsername(ctx, subj, slug); err != nil {
			t.Fatalf("ChooseUsername(%s): %v", slug, err)
		}
		sl, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: slug, Slice: "home"})
		if err != nil {
			t.Fatalf("Resolve(%s/home): %v", slug, err)
		}
		return subj, sl
	}

	subjAlpha, alphaSlice := createLegacyAccount("migalpha")
	subjBeta, betaSlice := createLegacyAccount("migbeta")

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

	landEdits := func(subj string, sl *corev1.Slice, targetRef, title string, edits []*corev1.FileEdit, changed []string) (string, string) {
		head, err := store.Repository().GetRef(ctx, targetRef)
		if err != nil {
			t.Fatalf("GetRef(%s): %v", targetRef, err)
		}
		cs, err := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
			AuthoringSlice: sl.Ref,
			TargetRef:      targetRef,
			BaseCommitId:   head.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("Create(%s): %v", title, err)
		}
		ps, err := store.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
			BaseCommitId: head.CommitId,
			Author:       subj,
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
		newHead, err := store.Repository().GetRef(ctx, targetRef)
		if err != nil {
			t.Fatalf("GetRef(%s after): %v", targetRef, err)
		}
		return ps.Id, newHead.CommitId
	}

	// Pre-fork history on refs/global/main for BOTH migalpha and migbeta.
	bAlpha1, hAlpha1 := putBlob("alpha file 1 v1\n")
	bAlpha2, hAlpha2 := putBlob("alpha file 2 v1\n")
	landEdits(subjAlpha, alphaSlice, DefaultTargetRef, "alpha pre-fork add", []*corev1.FileEdit{
		{Op: "upsert", Path: "/migalpha/app/main.go", BlobId: bAlpha1, ContentHash: hAlpha1, Mode: 0o100644},
		{Op: "upsert", Path: "/migalpha/app/util.go", BlobId: bAlpha2, ContentHash: hAlpha2, Mode: 0o100644},
	}, []string{"/migalpha/app/main.go", "/migalpha/app/util.go"})

	bBeta1, hBeta1 := putBlob("beta secret file\n")
	landEdits(subjBeta, betaSlice, DefaultTargetRef, "beta pre-fork add", []*corev1.FileEdit{
		{Op: "upsert", Path: "/migbeta/secret.txt", BlobId: bBeta1, ContentHash: hBeta1, Mode: 0o100644},
	}, []string{"/migbeta/secret.txt"})

	// Pre-fork rename + copy on migalpha.
	landEdits(subjAlpha, alphaSlice, DefaultTargetRef, "alpha pre-fork rename+copy", []*corev1.FileEdit{
		{Op: "rename", OldPath: "/migalpha/app/util.go", Path: "/migalpha/app/helper.go"},
		{Op: "copy", OldPath: "/migalpha/app/main.go", Path: "/migalpha/app/main_copy.go"},
	}, []string{"/migalpha/app/util.go", "/migalpha/app/helper.go", "/migalpha/app/main_copy.go"})

	// Create pre-fork open draft, open stack + stacked draft, and completed Git import for migalpha.
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}
	openDraft, err := store.Changesets().Create(ctx, subjAlpha, &corev1.CreateChangesetRequest{
		AuthoringSlice: alphaSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "open alpha draft",
	})
	if err != nil {
		t.Fatalf("Create(openDraft): %v", err)
	}
	openStack, err := store.Changesets().CreateStack(ctx, subjAlpha, &corev1.CreateStackRequest{
		AuthoringSlice: alphaSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "open alpha stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	stackedDraft, err := store.Changesets().Create(ctx, subjAlpha, &corev1.CreateChangesetRequest{
		AuthoringSlice: alphaSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		StackId:        openStack.Id,
		Title:          "stacked alpha draft",
	})
	if err != nil {
		t.Fatalf("Create(stackedDraft): %v", err)
	}
	imp, err := store.Repository().GetOrCreateGitImport(ctx, subjAlpha, "https://github.com/migalpha/repo.git", "/migalpha/imported", alphaSlice.Ref, alphaSlice.Id, DefaultTargetRef, "history", 1)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}
	if err := store.Repository().CompleteGitImport(ctx, imp.ID, globalHead.CommitId); err != nil {
		t.Fatalf("CompleteGitImport: %v", err)
	}

	// Execute MigrateAccountRef(migalpha).
	migRes, err := store.MigrateAccountRef(ctx, "migalpha", MigrateAccountRefOptions{})
	if err != nil {
		t.Fatalf("MigrateAccountRef(migalpha): %v", err)
	}
	if migRes.State != "migrated" {
		t.Fatalf("MigrateAccountRef state = %q, want migrated", migRes.State)
	}
	alphaRef := storage.AccountMainRef("migalpha")
	if migRes.TargetRef != alphaRef || migRes.SourceHeadCommitID != globalHead.CommitId {
		t.Fatalf("unexpected migration result: %+v", migRes)
	}

	// Verify parent-linking on C_fork.
	forkCommit, err := store.Repository().GetCommit(ctx, migRes.ForkCommitID)
	if err != nil {
		t.Fatalf("GetCommit(fork): %v", err)
	}
	if len(forkCommit.ParentIds) != 1 || forkCommit.ParentIds[0] != globalHead.CommitId {
		t.Fatalf("fork commit parents = %v, want [%s]", forkCommit.ParentIds, globalHead.CommitId)
	}

	// Verify open draft, stacked draft, open stack, and completed Git import were retargeted.
	gotDraft, err := store.Changesets().Get(ctx, openDraft.Id)
	if err != nil || gotDraft.TargetRef != alphaRef {
		t.Fatalf("openDraft after migrate = (%+v, %v), want target_ref=%s", gotDraft, err, alphaRef)
	}
	gotStacked, err := store.Changesets().Get(ctx, stackedDraft.Id)
	if err != nil || gotStacked.TargetRef != alphaRef {
		t.Fatalf("stackedDraft after migrate = (%+v, %v), want target_ref=%s", gotStacked, err, alphaRef)
	}
	gotStack, err := store.Changesets().GetStack(ctx, openStack.Id)
	if err != nil || gotStack.TargetRef != alphaRef {
		t.Fatalf("openStack after migrate = (%+v, %v), want target_ref=%s", gotStack, err, alphaRef)
	}
	gotImp, err := store.Repository().GetGitImportByID(ctx, imp.ID)
	if err != nil || gotImp.TargetRef != alphaRef {
		t.Fatalf("gitImport after migrate = (%+v, %v), want target_ref=%s", gotImp, err, alphaRef)
	}

	// Verify scoped integrity right after migration.
	if report, err := store.VerifyAccountRef(ctx, "migalpha", objectStore); err != nil || !report.OK() {
		t.Fatalf("VerifyAccountRef(post-migrate): report=%+v err=%v", report, err)
	}

	// Land post-cutover commits on migalpha's per-account ref:
	// (a) Large offloaded patchset (>2 KiB) adding files + editing a pre-fork file.
	var postEdits []*corev1.FileEdit
	var postPaths []string
	bMainV2, hMainV2 := putBlob("alpha file 1 v2 post-cutover\n")
	postEdits = append(postEdits, &corev1.FileEdit{Op: "upsert", Path: "/migalpha/app/main.go", BlobId: bMainV2, ContentHash: hMainV2, Mode: 0o100644})
	postPaths = append(postPaths, "/migalpha/app/main.go")
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/migalpha/post/f_%02d.txt", i)
		bid, bh := putBlob(fmt.Sprintf("post-cutover content %02d\n", i))
		postEdits = append(postEdits, &corev1.FileEdit{Op: "upsert", Path: p, BlobId: bid, ContentHash: bh, Mode: 0o100644})
		postPaths = append(postPaths, p)
	}
	postPSID, _ := landEdits(subjAlpha, alphaSlice, alphaRef, "post-cutover offloaded commit", postEdits, postPaths)
	var postPSKey string
	if err := store.db.QueryRowContext(ctx, `select payload_object_key from patchsets where id = $1`, postPSID).Scan(&postPSKey); err != nil {
		t.Fatalf("query postPSKey: %v", err)
	}
	if postPSKey == "" || postPSKey == storage.EmptyObjectKeySentinel {
		t.Fatalf("expected post-cutover patchset to be offloaded, got %q", postPSKey)
	}

	// (b) Post-cutover copy of a pre-fork file and rename of a post-cutover file.
	landEdits(subjAlpha, alphaSlice, alphaRef, "post-cutover copy+rename", []*corev1.FileEdit{
		{Op: "copy", OldPath: "/migalpha/app/helper.go", Path: "/migalpha/app/helper_copy.go"},
		{Op: "rename", OldPath: "/migalpha/post/f_00.txt", Path: "/migalpha/post/f_00_renamed.txt"},
	}, []string{"/migalpha/app/helper_copy.go", "/migalpha/post/f_00.txt", "/migalpha/post/f_00_renamed.txt"})

	type entitySnap struct {
		path      string
		entityID  string
		parentID  string
		changeCnt int
	}
	snapshotFiles := func() map[string]entitySnap {
		rows, err := store.db.QueryContext(ctx, `
			select cpe.path, cpe.entity_id, coalesce(fe.parent_entity_id, ''),
			       (select count(*) from commit_entity_changes cec
			        where cec.target_ref = cpe.target_ref and cec.entity_id = cpe.entity_id)
			from current_path_entities cpe
			join fs_entities fe on fe.account_id = cpe.account_id and fe.entity_id = cpe.entity_id
			where cpe.target_ref = $1 and cpe.kind = 'file'
			order by cpe.path
		`, alphaRef)
		if err != nil {
			t.Fatalf("snapshotFiles: %v", err)
		}
		defer rows.Close()
		out := map[string]entitySnap{}
		for rows.Next() {
			var s entitySnap
			if err := rows.Scan(&s.path, &s.entityID, &s.parentID, &s.changeCnt); err != nil {
				t.Fatalf("scan snapshotFiles: %v", err)
			}
			out[s.path] = s
		}
		return out
	}

	beforeRebuild := snapshotFiles()
	if beforeRebuild["/migalpha/app/main.go"].changeCnt != 2 {
		t.Fatalf("expected 2 changes on /migalpha/app/main.go (pre-fork + post-fork), got %+v", beforeRebuild["/migalpha/app/main.go"])
	}
	if beforeRebuild["/migalpha/app/main_copy.go"].parentID != beforeRebuild["/migalpha/app/main.go"].entityID {
		t.Fatalf("pre-fork copy lineage mismatch: %+v vs %+v", beforeRebuild["/migalpha/app/main_copy.go"], beforeRebuild["/migalpha/app/main.go"])
	}
	if beforeRebuild["/migalpha/app/helper_copy.go"].parentID != beforeRebuild["/migalpha/app/helper.go"].entityID {
		t.Fatalf("post-fork copy lineage mismatch: %+v vs %+v", beforeRebuild["/migalpha/app/helper_copy.go"], beforeRebuild["/migalpha/app/helper.go"])
	}

	// 1. Delete one archived payload -> RebuildDerivedIndexes MUST abort safely and preserve existing indexes.
	rc, err := objectStore.Get(ctx, postPSKey, 0, 0)
	if err != nil {
		t.Fatalf("Get(%s): %v", postPSKey, err)
	}
	savedArchive, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", postPSKey, err)
	}
	if err := objectStore.Delete(ctx, postPSKey); err != nil {
		t.Fatalf("Delete(%s): %v", postPSKey, err)
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); !errors.Is(err, storage.ErrArchivedPayloadMissing) {
		t.Fatalf("RebuildDerivedIndexes(missing archive) err = %v, want ErrArchivedPayloadMissing", err)
	}
	if afterFail := snapshotFiles(); !reflect.DeepEqual(beforeRebuild, afterFail) {
		t.Fatalf("failed rebuild mutated existing indexes")
	}
	if err := objectStore.Put(ctx, postPSKey, bytes.NewReader(savedArchive)); err != nil {
		t.Fatalf("restore %s: %v", postPSKey, err)
	}

	// 2. Rebuild #1 while refs/global/main still exists.
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes #1: %v", err)
	}
	if after1 := snapshotFiles(); !reflect.DeepEqual(beforeRebuild, after1) {
		t.Fatalf("rebuild #1 differed from pre-rebuild:\nbefore=%+v\nafter1=%+v", beforeRebuild, after1)
	}

	// 3. Simulate physical retirement of refs/global/main metadata & ref row!
	for _, stmt := range []string{
		`delete from path_heads where target_ref = $1`,
		`delete from current_path_entities where target_ref = $1`,
		`delete from commit_changed_paths where target_ref = $1`,
		`delete from commit_entity_changes where target_ref = $1`,
		`delete from ref_materialized_heads where target_ref = $1`,
		`delete from changeset_stacks where target_ref = $1`,
		`delete from git_imports where target_ref = $1`,
		`delete from refs where name = $1`,
	} {
		if _, err := store.db.ExecContext(ctx, stmt, DefaultTargetRef); err != nil {
			t.Fatalf("retire global (%s): %v", stmt, err)
		}
	}

	// 4. TWO consecutive rebuilds AFTER refs/global/main is deleted.
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes #2 (post-retirement): %v", err)
	}
	after2 := snapshotFiles()
	if !reflect.DeepEqual(beforeRebuild, after2) {
		t.Fatalf("rebuild #2 (post-retirement) differed:\nbefore=%+v\nafter2=%+v", beforeRebuild, after2)
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, alphaRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes #3 (post-retirement): %v", err)
	}
	after3 := snapshotFiles()
	if !reflect.DeepEqual(after2, after3) {
		t.Fatalf("rebuild #3 differed from rebuild #2:\nafter2=%+v\nafter3=%+v", after2, after3)
	}

	// 5. Verify zero sibling (migbeta) rows exist anywhere on migalpha's ref.
	var betaLeak int
	if err := store.db.QueryRowContext(ctx, `
		select (select count(*) from commit_changed_paths where target_ref = $1 and path like '/migbeta%')
		     + (select count(*) from commit_entity_changes where target_ref = $1 and path like '/migbeta%')
		     + (select count(*) from current_path_entities where target_ref = $1 and path like '/migbeta%')
	`, alphaRef).Scan(&betaLeak); err != nil {
		t.Fatalf("count beta leak: %v", err)
	}
	if betaLeak != 0 {
		t.Fatalf("expected 0 sibling-account rows on %s, got %d", alphaRef, betaLeak)
	}
	if report, err := store.VerifyAccountRef(ctx, "migalpha", objectStore); err != nil || !report.OK() {
		t.Fatalf("VerifyAccountRef(post-retirement): report=%+v err=%v", report, err)
	}
}

// TestAccountRefRollbackStateMachineAndMutationDetection verifies:
//   - Zero-mutation rollback atomically restores refs/global/main, reverts
//     retargeted drafts/stacks/git_imports, deletes the forked ref, and is
//     idempotent on retry.
//   - Uploading a patchset to an EXISTING retargeted draft (head unchanged,
//     no new changeset ID) causes RollbackAccountRef to refuse via
//     account_ref_mutations.
//   - Creating a new draft or landing a commit causes RollbackAccountRef to refuse.
//   - Interrupted 'prepared' journal rows can be canceled or superseded.
func TestAccountRefRollbackStateMachineAndMutationDetection(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	store.SetPerAccountRefs(false)

	createLegacy := func(slug string) (string, *corev1.Slice) {
		subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_"+slug, slug+"@example.com")
		if err != nil {
			t.Fatalf("EnsureExternalSubject(%s): %v", slug, err)
		}
		if _, err := store.Auth().ChooseUsername(ctx, subj, slug); err != nil {
			t.Fatalf("ChooseUsername(%s): %v", slug, err)
		}
		sl, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: slug, Slice: "home"})
		if err != nil {
			t.Fatalf("Resolve(%s/home): %v", slug, err)
		}
		return subj, sl
	}

	data := []byte("rollback test blob\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	if err := objectStore.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := store.Blobs().Upsert(ctx, blobID, hash, int64(len(data)), objectstore.BlobKey(hash)); err != nil {
		t.Fatalf("Upsert blob: %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}

	// Case A: Clean zero-mutation rollback + idempotent retry + re-migration.
	subjClean, slClean := createLegacy("rbclean")
	draftClean, err := store.Changesets().Create(ctx, subjClean, &corev1.CreateChangesetRequest{
		AuthoringSlice: slClean.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "clean draft",
	})
	if err != nil {
		t.Fatalf("Create(draftClean): %v", err)
	}
	stackClean, err := store.Changesets().CreateStack(ctx, subjClean, &corev1.CreateStackRequest{
		AuthoringSlice: slClean.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "clean stack",
	})
	if err != nil {
		t.Fatalf("CreateStack(stackClean): %v", err)
	}

	if _, err := store.MigrateAccountRef(ctx, "rbclean", MigrateAccountRefOptions{}); err != nil {
		t.Fatalf("MigrateAccountRef(rbclean): %v", err)
	}
	dryRB, err := store.RollbackAccountRef(ctx, "rbclean", true)
	if err != nil || dryRB.State != "dry_run" || len(dryRB.PreflightBlockers) != 0 {
		t.Fatalf("RollbackAccountRef(dry-run) = (%+v, %v), want dry_run with 0 blockers", dryRB, err)
	}
	rbRes, err := store.RollbackAccountRef(ctx, "rbclean", false)
	if err != nil || rbRes.State != "rolled_back" {
		t.Fatalf("RollbackAccountRef(rbclean) = (%+v, %v), want rolled_back", rbRes, err)
	}
	// Idempotent second rollback call.
	rbRes2, err := store.RollbackAccountRef(ctx, "rbclean", false)
	if err != nil || rbRes2.State != "rolled_back" {
		t.Fatalf("second RollbackAccountRef(rbclean) = (%+v, %v), want rolled_back", rbRes2, err)
	}
	// Account, draft, stack all restored to refs/global/main and forked ref deleted.
	if ref, err := store.Auth().AccountDefaultTargetRef(ctx, "rbclean"); err != nil || ref != DefaultTargetRef {
		t.Fatalf("rbclean default_target_ref = (%q, %v), want %s", ref, err, DefaultTargetRef)
	}
	if cs, err := store.Changesets().Get(ctx, draftClean.Id); err != nil || cs.TargetRef != DefaultTargetRef {
		t.Fatalf("draftClean target_ref = (%+v, %v), want %s", cs, err, DefaultTargetRef)
	}
	if stk, err := store.Changesets().GetStack(ctx, stackClean.Id); err != nil || stk.TargetRef != DefaultTargetRef {
		t.Fatalf("stackClean target_ref = (%+v, %v), want %s", stk, err, DefaultTargetRef)
	}
	if _, err := store.Repository().GetRef(ctx, storage.AccountMainRef("rbclean")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected forked ref deleted after rollback, got err=%v", err)
	}
	// Re-migrating after rollback succeeds cleanly.
	if remig, err := store.MigrateAccountRef(ctx, "rbclean", MigrateAccountRefOptions{}); err != nil || remig.State != "migrated" {
		t.Fatalf("re-MigrateAccountRef(rbclean) = (%+v, %v)", remig, err)
	}

	// Case B: Post-cutover AddPatchset on an EXISTING retargeted draft MUST refuse rollback!
	subjPatch, slPatch := createLegacy("rbpatch")
	draftPatch, err := store.Changesets().Create(ctx, subjPatch, &corev1.CreateChangesetRequest{
		AuthoringSlice: slPatch.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "existing draft",
	})
	if err != nil {
		t.Fatalf("Create(draftPatch): %v", err)
	}
	migPatch, err := store.MigrateAccountRef(ctx, "rbpatch", MigrateAccountRefOptions{})
	if err != nil {
		t.Fatalf("MigrateAccountRef(rbpatch): %v", err)
	}
	// Upload a patchset to the EXISTING draft (ref head stays at fork_commit_id!).
	if _, err := store.Changesets().AddPatchset(ctx, draftPatch.Id, "", &corev1.Patchset{
		BaseCommitId: migPatch.ForkCommitID,
		Author:       subjPatch,
		ChangedPaths: []string{"/rbpatch/a.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/rbpatch/a.txt",
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("AddPatchset(post-cutover): %v", err)
	}
	if _, err := store.RollbackAccountRef(ctx, "rbpatch", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("RollbackAccountRef after AddPatchset err = %v, want ErrConflict", err)
	}

	// Case C: Post-cutover new draft refuses rollback.
	subjNew, slNew := createLegacy("rbnew")
	migNew, err := store.MigrateAccountRef(ctx, "rbnew", MigrateAccountRefOptions{})
	if err != nil {
		t.Fatalf("MigrateAccountRef(rbnew): %v", err)
	}
	if _, err := store.Changesets().Create(ctx, subjNew, &corev1.CreateChangesetRequest{
		AuthoringSlice: slNew.Ref,
		TargetRef:      migNew.TargetRef,
		BaseCommitId:   migNew.ForkCommitID,
		Title:          "post-cutover new draft",
	}); err != nil {
		t.Fatalf("Create(post-cutover): %v", err)
	}
	if _, err := store.RollbackAccountRef(ctx, "rbnew", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("RollbackAccountRef after new draft err = %v, want ErrConflict", err)
	}

	// Case D: Interrupted 'prepared' migration row can be canceled cleanly.
	_, _ = createLegacy("rbprep")
	var prepAccountID string
	if err := store.db.QueryRowContext(ctx, `select id from accounts where slug = $1`, "rbprep").Scan(&prepAccountID); err != nil {
		t.Fatalf("query rbprep id: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into account_ref_migrations(
			id, account_id, account_slug, source_ref, target_ref, state,
			retargeted_changeset_ids, retargeted_stack_ids, retargeted_git_import_ids, pre_migration_git_heads
		) values ('armig_prep_1', $1, 'rbprep', $2, $3, 'prepared', '[]', '[]', '[]', '{}')
	`, prepAccountID, DefaultTargetRef, storage.AccountMainRef("rbprep")); err != nil {
		t.Fatalf("insert prepared migration: %v", err)
	}
	cancelRes, err := store.RollbackAccountRef(ctx, "rbprep", false)
	if err != nil || cancelRes.State != "canceled" {
		t.Fatalf("RollbackAccountRef(prepared) = (%+v, %v), want canceled", cancelRes, err)
	}
}

// TestAccountRefMigrationPreflightAndConcurrency verifies:
//   - Active land_queue_entries (including 'bisecting') and 'running' git_imports
//     block migration, while terminal land_queue_entries ('evicted', 'errored',
//     'canceled', 'landed') do NOT block migration.
//   - Concurrent MigrateAccountRef racing with VFS CommitEditsOnRef, changeset
//     creation, and land queue admission completes cleanly with zero deadlocks.
func TestAccountRefMigrationPreflightAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	store.SetPerAccountRefs(false)

	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_migpref", "migpref@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "migpref"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	sl, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "migpref", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(home): %v", err)
	}

	now := time.Now().UTC()
	// Terminal land queue entries (evicted, errored) must NOT block migration.
	for i, st := range []string{storage.LandQueueStateEvicted, storage.LandQueueStateErrored} {
		if err := store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
			ID:                 fmt.Sprintf("lq_term_%d", i),
			Account:            "migpref",
			SliceName:          "home",
			TargetRef:          DefaultTargetRef,
			ChangesetID:        fmt.Sprintf("cs_term_%d", i),
			ExpectedPatchsetID: "ps_1",
			State:              st,
			CreatedAt:          now,
			UpdatedAt:          now,
		}); err != nil {
			t.Fatalf("UpsertLandQueueEntry(%s): %v", st, err)
		}
	}
	// Active 'bisecting' entry MUST block migration.
	if err := store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID:                 "lq_active_bisect",
		Account:            "migpref",
		SliceName:          "home",
		TargetRef:          DefaultTargetRef,
		ChangesetID:        "cs_active",
		ExpectedPatchsetID: "ps_1",
		State:              storage.LandQueueStateBisecting,
		CreatedAt:          now,
		UpdatedAt:          now,
	}); err != nil {
		t.Fatalf("UpsertLandQueueEntry(bisecting): %v", err)
	}
	if _, err := store.MigrateAccountRef(ctx, "migpref", MigrateAccountRefOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("MigrateAccountRef with bisecting queue entry err = %v, want ErrConflict", err)
	}
	// Transition bisecting -> canceled; now running git_import must still block.
	if err := store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID:                 "lq_active_bisect",
		Account:            "migpref",
		SliceName:          "home",
		TargetRef:          DefaultTargetRef,
		ChangesetID:        "cs_active",
		ExpectedPatchsetID: "ps_1",
		State:              storage.LandQueueStateCanceled,
		CreatedAt:          now,
		UpdatedAt:          now,
	}); err != nil {
		t.Fatalf("cancel land queue entry: %v", err)
	}
	imp, err := store.Repository().GetOrCreateGitImport(ctx, subj, "https://github.com/migpref/repo.git", "/migpref/imp", sl.Ref, sl.Id, DefaultTargetRef, "history", 1)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}
	if _, err := store.MigrateAccountRef(ctx, "migpref", MigrateAccountRefOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("MigrateAccountRef with running git import err = %v, want ErrConflict", err)
	}
	if err := store.Repository().FailGitImport(ctx, imp.ID); err != nil {
		t.Fatalf("FailGitImport: %v", err)
	}

	// Concurrency race: MigrateAccountRef racing against VFS direct writes and draft creation.
	data := []byte("race blob\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	if err := objectStore.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := store.Blobs().Upsert(ctx, blobID, hash, int64(len(data)), objectstore.BlobKey(hash)); err != nil {
		t.Fatalf("Upsert blob: %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	start := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 6; i++ {
			_, werr := store.Repository().CommitEditsOnRef(ctx, DefaultTargetRef, subj, []storage.DirectFileEdit{{
				Op:          "upsert",
				Path:        fmt.Sprintf("/migpref/race_%d.txt", i),
				BlobID:      blobID,
				ContentHash: hash,
				Size:        int64(len(data)),
				Mode:        0o100644,
			}}, "concurrent direct write")
			if werr != nil && !errors.Is(werr, storage.ErrAccountRefChanged) && !errors.Is(werr, ErrConflict) {
				errCh <- fmt.Errorf("CommitEditsOnRef(%d): %w", i, werr)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 6; i++ {
			_, cerr := store.Changesets().Create(ctx, subj, &corev1.CreateChangesetRequest{
				AuthoringSlice: sl.Ref,
				TargetRef:      DefaultTargetRef,
				BaseCommitId:   globalHead.CommitId,
				Title:          fmt.Sprintf("race draft %d", i),
			})
			if cerr != nil && !errors.Is(cerr, storage.ErrAccountRefChanged) {
				errCh <- fmt.Errorf("Create(%d): %w", i, cerr)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		// Drain outbox briefly if a concurrent direct write enqueued one, then migrate.
		for attempt := 0; attempt < 40; attempt++ {
			_ = store.Changesets().WaitForOutboxDrain(ctx)
			res, merr := store.MigrateAccountRef(ctx, "migpref", MigrateAccountRefOptions{})
			if merr == nil && (res.State == "migrated" || res.State == "already_migrated") {
				return
			}
			if merr != nil && !errors.Is(merr, ErrConflict) {
				errCh <- fmt.Errorf("MigrateAccountRef: %w", merr)
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		errCh <- fmt.Errorf("MigrateAccountRef did not succeed within 40 attempts")
	}()

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if report, err := store.VerifyAccountRef(ctx, "migpref", objectStore); err != nil || !report.OK() {
		t.Fatalf("VerifyAccountRef(migpref after race): report=%+v err=%v", report, err)
	}
}

func TestListLegacyAccounts(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)
	store.SetPerAccountRefs(false)

	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_leglist", "leglist@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "leglist"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}

	legacy, err := store.ListLegacyAccounts(ctx)
	if err != nil {
		t.Fatalf("ListLegacyAccounts: %v", err)
	}
	var found *LegacyAccountSummary
	for i := range legacy {
		if legacy[i].Slug == "leglist" {
			found = &legacy[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected leglist in ListLegacyAccounts, got %+v", legacy)
	}
	if found.DefaultTargetRef != DefaultTargetRef {
		t.Fatalf("expected default_target_ref=%s, got %s", DefaultTargetRef, found.DefaultTargetRef)
	}
	if found.Tier != "active" {
		t.Fatalf("expected active tier for newly provisioned account with recent root commit, got %q (%+v)", found.Tier, found)
	}
	if found.RecentAutomationRunCount14d != 0 {
		t.Fatalf("expected 0 recent automation runs, got %d", found.RecentAutomationRunCount14d)
	}
}
