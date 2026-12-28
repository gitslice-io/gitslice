package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/vfs"
)

func TestPhase3AExplicitAccountDefaultsOrphanedRefAndLegacyFreeze(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)

	// Record initial refs/global/main head & version; per-account provisioning
	// must never advance it.
	globalHeadBefore, globalVersionBefore := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)

	// Drop the SQL column DEFAULT on accounts.default_target_ref to prove all 4
	// INSERT INTO accounts statements explicitly populate default_target_ref (A3).
	if isMySQLDialect(store.Dialect()) {
		if _, err := store.db.ExecContext(ctx, `alter table accounts alter column default_target_ref drop default`); err != nil {
			t.Fatalf("mysql drop default_target_ref default: %v", err)
		}
	} else {
		if _, err := store.db.ExecContext(ctx, `alter table accounts alter column default_target_ref drop default`); err != nil {
			t.Fatalf("postgres drop default_target_ref default: %v", err)
		}
	}

	store.SetPerAccountRefs(true)
	store.SetFreezeGlobalRef(true)

	// 1. ChooseUsername (provisionAccountForSubject)
	aliceSubj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_p3a_alice", "p3a-alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alice): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, aliceSubj, "p3aalice"); err != nil {
		t.Fatalf("ChooseUsername(p3aalice): %v", err)
	}
	assertAccountOnPerAccountRef(t, ctx, store, "p3aalice")

	// 2. CreateOrganization
	if err := store.Auth().CreateOrganization(ctx, "p3aorg", []string{aliceSubj}, aliceSubj); err != nil {
		t.Fatalf("CreateOrganization(p3aorg): %v", err)
	}
	assertAccountOnPerAccountRef(t, ctx, store, "p3aorg")

	// 3. RegisterAgent (provisionAccountForSubject)
	if _, err := store.Auth().RegisterAgent(ctx, storage.RegisterAgentInput{
		Username:   "p3abot",
		OwnerEmail: "p3a-alice@example.com",
	}); err != nil {
		t.Fatalf("RegisterAgent(p3abot): %v", err)
	}
	assertAccountOnPerAccountRef(t, ctx, store, "p3abot")

	// 4. CreateDelegatedAgent
	if _, err := store.Auth().CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:  aliceSubj,
		Username: "p3adelbot",
	}); err != nil {
		t.Fatalf("CreateDelegatedAgent(p3adelbot): %v", err)
	}
	assertAccountOnPerAccountRef(t, ctx, store, "p3adelbot")

	// 5. JoinAgentInvite
	aliceHome, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "p3aalice", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(p3aalice/home): %v", err)
	}
	inv, err := store.Auth().CreateAgentInvite(ctx, storage.CreateAgentInviteInput{
		ActorID:           aliceSubj,
		SliceID:           aliceHome.Id,
		SliceAccount:      "p3aalice",
		SliceSlug:         "home",
		SliceRole:         "contributor",
		SuggestedUsername: "p3ainvbot",
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateAgentInvite: %v", err)
	}
	if _, err := store.Auth().JoinAgentInvite(ctx, storage.JoinAgentInviteInput{
		Token:       inv.Token,
		Username:    "p3ainvbot",
		DisplayName: "Invite Bot",
	}); err != nil {
		t.Fatalf("JoinAgentInvite: %v", err)
	}
	assertAccountOnPerAccountRef(t, ctx, store, "p3ainvbot")

	// Global ref must still be completely untouched.
	globalHeadAfter, globalVersionAfter := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if globalHeadAfter != globalHeadBefore || globalVersionAfter != globalVersionBefore {
		t.Fatalf("refs/global/main mutated during per-account provisioning: (%s v%d) -> (%s v%d)",
			globalHeadBefore, globalVersionBefore, globalHeadAfter, globalVersionAfter)
	}

	// A8: Pre-existing orphaned ref for a brand-new account must fail closed
	// with ErrConflict and leave no partial SQL account row.
	orphanRef := storage.AccountMainRef("p3aorphan")
	if _, err := store.db.ExecContext(ctx, `
		insert into refs(name, commit_id, version, updated_at, updated_by)
		values ($1, $2, 1, now(), 'orphan-test')
	`, orphanRef, globalHeadBefore); err != nil {
		t.Fatalf("seed orphaned ref: %v", err)
	}
	if err := store.Auth().CreateOrganization(ctx, "p3aorphan", []string{aliceSubj}, aliceSubj); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateOrganization with orphaned ref err = %v, want ErrConflict", err)
	}
	var orphanAcctCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from accounts where slug = 'p3aorphan'`).Scan(&orphanAcctCount); err != nil {
		t.Fatalf("count orphan account: %v", err)
	}
	if orphanAcctCount != 0 {
		t.Fatalf("orphaned account row persisted after failed CreateOrganization: count=%d", orphanAcctCount)
	}

	// P0-2: Legacy provisioning (PerAccountRefs=false) must be rejected when FreezeGlobalRef=true.
	store.SetPerAccountRefs(false)
	store.SetFreezeGlobalRef(true)
	if err := store.Auth().CreateOrganization(ctx, "p3alegacyblocked", []string{aliceSubj}, aliceSubj); !errors.Is(err, storage.ErrGlobalRefFrozen) {
		t.Fatalf("legacy CreateOrganization while frozen err = %v, want ErrGlobalRefFrozen", err)
	}
	globalHeadCheck, globalVerCheck := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if globalHeadCheck != globalHeadBefore || globalVerCheck != globalVersionBefore {
		t.Fatalf("refs/global/main mutated on rejected legacy CreateOrganization")
	}

	// A2: With both PerAccountRefs=false and FreezeGlobalRef=false, legacy provisioning works.
	store.SetFreezeGlobalRef(false)
	if err := store.Auth().CreateOrganization(ctx, "p3alegacyok", []string{aliceSubj}, aliceSubj); err != nil {
		t.Fatalf("legacy CreateOrganization while unfrozen: %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, "p3alegacyok"); err != nil || got != DefaultTargetRef {
		t.Fatalf("p3alegacyok default_target_ref = (%q, %v), want %q", got, err, DefaultTargetRef)
	}
}

func TestPhase3ABootstrapGuardMatrix(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)

	// 1. Existing DB with refs/global/main present: seedBootstrap leaves head untouched.
	store.SetPerAccountRefs(true)
	subj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_boot_a", "boot-a@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, subj, "bootuser"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	headBefore, verBefore := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if err := store.seedBootstrap(ctx); err != nil {
		t.Fatalf("seedBootstrap(global present): %v", err)
	}
	headAfter, verAfter := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if headAfter != headBefore || verAfter != verBefore {
		t.Fatalf("seedBootstrap mutated existing global ref")
	}

	// 2. Fully migrated DB with refs/global/main retired (including any
	// pre-seeded fixture accounts such as acme): seedBootstrap must NOT recreate it.
	if _, err := store.db.ExecContext(ctx, `
		update accounts
		set default_target_ref = concat('refs/accounts/', slug, '/main')
		where default_target_ref = $1
	`, DefaultTargetRef); err != nil {
		t.Fatalf("retarget fixture accounts off global: %v", err)
	}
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
	if err := store.seedBootstrap(ctx); err != nil {
		t.Fatalf("seedBootstrap(fully migrated, global absent): %v", err)
	}
	if _, err := store.Repository().GetRef(ctx, DefaultTargetRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRef(global) after migrated seedBootstrap = %v, want ErrNotFound", err)
	}

	// 3. Global authority configured on an account while refs/global/main is missing: fail closed!
	if _, err := store.db.ExecContext(ctx, `
		update accounts set default_target_ref = $1 where slug = 'bootuser'
	`, DefaultTargetRef); err != nil {
		t.Fatalf("set legacy default_target_ref: %v", err)
	}
	if err := store.seedBootstrap(ctx); err == nil || !strings.Contains(err.Error(), "bootstrap integrity error") {
		t.Fatalf("seedBootstrap(legacy account + missing global) = %v, want bootstrap integrity error", err)
	}

	// 4. Non-canonical default_target_ref while refs/global/main is missing: fail closed!
	if _, err := store.db.ExecContext(ctx, `
		update accounts set default_target_ref = 'refs/accounts/wrong/main' where slug = 'bootuser'
	`); err != nil {
		t.Fatalf("set invalid default_target_ref: %v", err)
	}
	if err := store.seedBootstrap(ctx); err == nil || !strings.Contains(err.Error(), "bootstrap integrity error") {
		t.Fatalf("seedBootstrap(non-canonical default + missing global) = %v, want bootstrap integrity error", err)
	}

	// 5. Completely fresh empty DB (0 accounts, 0 refs): seedBootstrap creates refs/global/main.
	for _, stmt := range []string{
		`delete from ref_materialized_heads`,
		`delete from current_path_entities`,
		`delete from commit_entity_changes`,
		`delete from commit_changed_paths`,
		`delete from path_heads`,
		`delete from entity_allocations`,
		`delete from fs_entities`,
		`delete from account_ref_entity_baselines`,
		`delete from account_ref_mutations`,
		`delete from account_ref_migrations`,
		`delete from changeset_stacks`,
		`delete from git_imports`,
		`delete from refs`,
		`delete from slice_included_paths`,
		`delete from slice_definition_versions`,
		`delete from slices`,
		`delete from account_memberships`,
		`delete from accounts`,
	} {
		if _, err := store.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("clean table (%s): %v", stmt, err)
		}
	}
	if err := store.seedBootstrap(ctx); err != nil {
		t.Fatalf("seedBootstrap(fresh empty DB): %v", err)
	}
	if ref, err := store.Repository().GetRef(ctx, DefaultTargetRef); err != nil || ref.GetCommitId() == "" {
		t.Fatalf("GetRef(global) on fresh DB = (%v, %v), want initialized ref", ref, err)
	}
}

func TestPhase3BGlobalRefFreezeComprehensive(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	store.SetLogObjectStore(objectStore)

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

	// Seed a legacy global account and a migrated per-account ref before freezing.
	store.SetPerAccountRefs(false)
	store.SetFreezeGlobalRef(false)
	legSubj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_frz_leg", "frz-leg@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(legacy): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, legSubj, "frzleg"); err != nil {
		t.Fatalf("ChooseUsername(frzleg): %v", err)
	}
	legSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "frzleg", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(frzleg/home): %v", err)
	}

	// Seed a second legacy account that we migrate so we can test RollbackAccountRef interlock (B9).
	migSubj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_frz_mig", "frz-mig@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(mig): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, migSubj, "frzmig"); err != nil {
		t.Fatalf("ChooseUsername(frzmig): %v", err)
	}
	if _, err := store.MigrateAccountRef(ctx, "frzmig", MigrateAccountRefOptions{}); err != nil {
		t.Fatalf("MigrateAccountRef(frzmig): %v", err)
	}

	// Seed a healthy per-account ref user.
	store.SetPerAccountRefs(true)
	isoSubj, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_frz_iso", "frz-iso@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(iso): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, isoSubj, "frziso"); err != nil {
		t.Fatalf("ChooseUsername(frziso): %v", err)
	}
	isoSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "frziso", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(frziso/home): %v", err)
	}
	isoRef := storage.AccountMainRef("frziso")

	blobID1, blobHash1 := putBlob("pre-freeze submitted\n")
	blobID2, blobHash2 := putBlob("pre-freeze pending\n")
	blobID3, blobHash3 := putBlob("pre-freeze draft\n")
	blobID4, blobHash4 := putBlob("healthy account file\n")

	globalHead0, _ := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)

	// 1. Pre-freeze submitted changeset (for idempotent Submit check).
	csSubmitted, err := store.Changesets().Create(ctx, legSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: globalHead0, Title: "pre-freeze submitted",
	})
	if err != nil {
		t.Fatalf("Create(submitted): %v", err)
	}
	psSubmitted, err := store.Changesets().AddPatchset(ctx, csSubmitted.Id, "", &corev1.Patchset{
		BaseCommitId: globalHead0, Author: legSubj, ChangedPaths: []string{"/frzleg/sub.txt"},
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/sub.txt", BlobId: blobID1, ContentHash: blobHash1, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(submitted): %v", err)
	}
	if _, err := store.Changesets().Submit(ctx, csSubmitted.Id, psSubmitted.Id); err != nil {
		t.Fatalf("Submit(submitted): %v", err)
	}
	if n, err := store.Changesets().PublishPendingForRef(ctx, DefaultTargetRef, 10); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(pre-freeze) = (%d, %v)", n, err)
	}
	if err := store.Changesets().WaitForOutboxDrain(ctx); err != nil {
		t.Fatalf("WaitForOutboxDrain: %v", err)
	}

	globalHeadBefore, _ := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)

	// 2. Pre-freeze pending_publish row targeting refs/global/main (B5).
	csPending, err := store.Changesets().Create(ctx, legSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: globalHeadBefore, Title: "pre-freeze pending",
	})
	if err != nil {
		t.Fatalf("Create(pending): %v", err)
	}
	psPending, err := store.Changesets().AddPatchset(ctx, csPending.Id, "", &corev1.Patchset{
		BaseCommitId: globalHeadBefore, Author: legSubj, ChangedPaths: []string{"/frzleg/pending.txt"},
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/pending.txt", BlobId: blobID2, ContentHash: blobHash2, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(pending): %v", err)
	}
	if _, err := store.Changesets().Submit(ctx, csPending.Id, psPending.Id); err != nil {
		t.Fatalf("Submit(pending): %v", err)
	}

	// 3. Pre-freeze open draft + stack + git import targeting refs/global/main.
	legStack, err := store.Changesets().CreateStack(ctx, legSubj, &corev1.CreateStackRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: globalHeadBefore, Title: "pre-freeze stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	csDraftRoot, err := store.Changesets().Create(ctx, legSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: globalHeadBefore,
		StackId: legStack.Id, Title: "pre-freeze root draft",
	})
	if err != nil {
		t.Fatalf("Create(draftRoot): %v", err)
	}
	psDraftRoot, err := store.Changesets().AddPatchset(ctx, csDraftRoot.Id, "", &corev1.Patchset{
		BaseCommitId: globalHeadBefore, Author: legSubj, ChangedPaths: []string{"/frzleg/draft.txt"},
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/draft.txt", BlobId: blobID3, ContentHash: blobHash3, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(draftRoot): %v", err)
	}
	csDraftChild, err := store.Changesets().Create(ctx, legSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: globalHeadBefore,
		StackId: legStack.Id, ParentChangesetId: csDraftRoot.Id, ParentPatchsetId: psDraftRoot.Id, Title: "pre-freeze child draft",
	})
	if err != nil {
		t.Fatalf("Create(draftChild): %v", err)
	}
	legImport, err := store.Repository().GetOrCreateGitImport(ctx, legSubj, "https://example.com/repo.git", "/frzleg/imp", legSlice.Ref, legSlice.Id, DefaultTargetRef, "import", 1)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport(pre-freeze): %v", err)
	}

	// Claim the pre-freeze global pending batch BEFORE enabling freeze so we can
	// also prove finalizePendingPublishBatch rejects already-claimed batches (B5)!
	preClaim, err := store.Changesets().claimPendingPublishBatchForRef(ctx, DefaultTargetRef, 10)
	if err != nil || len(preClaim.Rows) != 1 {
		t.Fatalf("pre-freeze claimPendingPublishBatchForRef = (%+v, %v)", preClaim, err)
	}
	preBuild, err := store.Changesets().buildPendingPublishBatch(ctx, preClaim)
	if err != nil {
		t.Fatalf("buildPendingPublishBatch: %v", err)
	}

	// --- ACTIVATE GLOBAL REF FREEZE ---
	store.SetFreezeGlobalRef(true)
	frozenHead, frozenVer := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	assertGlobalFrozenErr := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, storage.ErrGlobalRefFrozen) {
			t.Fatalf("%s: err = %v, want ErrGlobalRefFrozen", label, err)
		}
		if errors.Is(err, storage.ErrConflict) {
			t.Fatalf("%s: ErrGlobalRefFrozen must NOT wrap ErrConflict", label)
		}
	}

	// B5: finalizePendingPublishBatch must refuse an already-claimed global batch.
	if _, err := store.Changesets().finalizePendingPublishBatch(ctx, preClaim, preBuild); err == nil {
		t.Fatalf("finalizePendingPublishBatch on frozen global succeeded, want ErrGlobalRefFrozen")
	} else {
		assertGlobalFrozenErr("finalizePendingPublishBatch", err)
	}
	store.Changesets().releasePendingPublishClaims(ctx, preClaim)

	// B5: Explicit PublishPendingForRef(global) fails; ListPendingPublishRefs excludes global.
	_, err = store.Changesets().PublishPendingForRef(ctx, DefaultTargetRef, 10)
	assertGlobalFrozenErr("PublishPendingForRef(global)", err)

	// Queue a healthy account changeset and verify ListPendingPublishRefs + unscoped PublishPending
	// publish the account changeset while skipping frozen global!
	isoHead0, _ := readRefHeadAndVersion(t, ctx, store, isoRef)
	csIso, err := store.Changesets().Create(ctx, isoSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: isoSlice.Ref, TargetRef: isoRef, BaseCommitId: isoHead0, Title: "healthy iso change",
	})
	if err != nil {
		t.Fatalf("Create(iso): %v", err)
	}
	psIso, err := store.Changesets().AddPatchset(ctx, csIso.Id, "", &corev1.Patchset{
		BaseCommitId: isoHead0, Author: isoSubj, ChangedPaths: []string{"/frziso/ok.txt"},
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frziso/ok.txt", BlobId: blobID4, ContentHash: blobHash4, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(iso): %v", err)
	}
	if _, err := store.Changesets().Submit(ctx, csIso.Id, psIso.Id); err != nil {
		t.Fatalf("Submit(iso): %v", err)
	}
	pendingRefs, err := store.Changesets().ListPendingPublishRefs(ctx, 16)
	if err != nil {
		t.Fatalf("ListPendingPublishRefs: %v", err)
	}
	for _, r := range pendingRefs {
		if r == DefaultTargetRef {
			t.Fatalf("ListPendingPublishRefs leaked frozen global ref: %v", pendingRefs)
		}
	}
	if len(pendingRefs) != 1 || pendingRefs[0] != isoRef {
		t.Fatalf("ListPendingPublishRefs = %v, want [%s]", pendingRefs, isoRef)
	}
	if n, err := store.Changesets().PublishPending(ctx, 16); err != nil || n != 1 {
		t.Fatalf("PublishPending(unscoped) = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := store.Changesets().PublishPending(ctx, 16); err != nil || n != 0 {
		t.Fatalf("PublishPending(second pass with only frozen global remaining) = (%d, %v), want (0, nil)", n, err)
	}

	// B1/B2/B7: Direct VFS CAS (update & insert), EnsureDirectories, EnsureDirectoriesOnRef, CommitEditsOnRef.
	_, err = store.Repository().VFS().Commit(ctx, vfs.CommitRequest{
		Ref: DefaultTargetRef, Author: legSubj, Message: "vfs direct", Edits: []vfs.Edit{{Path: "/frzleg/vfsdir", Mkdir: true}},
	})
	assertGlobalFrozenErr("VFS.Commit(global)", err)
	_, err = store.Repository().EnsureDirectories(ctx, legSubj, []string{"/frzleg/dir1"}, "mkdir")
	assertGlobalFrozenErr("EnsureDirectories(legacy global)", err)
	_, err = store.Repository().EnsureDirectories(ctx, legSubj, []string{"/nonexistentacct/dir1"}, "mkdir")
	assertGlobalFrozenErr("EnsureDirectories(missing account fallback)", err)
	_, err = store.Repository().EnsureDirectoriesOnRef(ctx, "  ", legSubj, []string{"/frzleg/dir2"}, "mkdir")
	assertGlobalFrozenErr("EnsureDirectoriesOnRef(whitespace)", err)
	_, err = store.Repository().CommitEditsOnRef(ctx, DefaultTargetRef, legSubj, []storage.DirectFileEdit{{Op: "mkdir", Path: "/frzleg/dir3"}}, "edit")
	assertGlobalFrozenErr("CommitEditsOnRef(global)", err)

	// Changeset admission & evolution blocked; already-submitted idempotent & Abandon allowed.
	_, err = store.Changesets().Create(ctx, legSubj, &corev1.CreateChangesetRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: "", BaseCommitId: frozenHead, Title: "blocked empty ref",
	})
	assertGlobalFrozenErr("Changesets.Create(empty->global)", err)
	_, err = store.Changesets().AddPatchset(ctx, csDraftRoot.Id, psDraftRoot.Id, &corev1.Patchset{
		BaseCommitId: frozenHead, Author: legSubj, ChangedPaths: []string{"/frzleg/draft.txt"},
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/draft.txt", BlobId: blobID3, ContentHash: blobHash3, Mode: 0o100644}},
	})
	assertGlobalFrozenErr("AddPatchset(global draft)", err)
	newTitle := "blocked rename"
	_, err = store.Changesets().UpdateInfo(ctx, csDraftRoot.Id, &newTitle, nil)
	assertGlobalFrozenErr("UpdateInfo(global draft)", err)
	_, err = store.Changesets().MarkSubmittedFromExternal(ctx, csDraftRoot.Id, frozenHead)
	assertGlobalFrozenErr("MarkSubmittedFromExternal(global draft)", err)
	_, err = store.Changesets().SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID: csDraftRoot.Id, ExpectedCurrentPatchsetID: psDraftRoot.Id, BypassRequirements: true,
	})
	assertGlobalFrozenErr("SubmitChangeset(bypass, global draft)", err)
	// Idempotent already-submitted response must still succeed!
	if resp, err := store.Changesets().Submit(ctx, csSubmitted.Id, psSubmitted.Id); err != nil || resp.GetStatus() != "submitted" {
		t.Fatalf("idempotent Submit(already submitted global) = (%+v, %v), want submitted", resp, err)
	}

	// Stacks blocked; closing allowed.
	_, err = store.Changesets().CreateStack(ctx, legSubj, &corev1.CreateStackRequest{
		AuthoringSlice: legSlice.Ref, TargetRef: DefaultTargetRef, BaseCommitId: frozenHead, Title: "blocked stack",
	})
	assertGlobalFrozenErr("CreateStack(global)", err)
	assertGlobalFrozenErr("SetStackBaseCommit(global)", store.Changesets().SetStackBaseCommit(ctx, legStack.Id, frozenHead))
	assertGlobalFrozenErr("SetStackStatus(open, global)", store.Changesets().SetStackStatus(ctx, legStack.Id, "open"))
	_, err = store.Changesets().MoveStackEntry(ctx, &corev1.MoveStackEntryRequest{StackId: legStack.Id, ChangesetId: csDraftChild.Id})
	assertGlobalFrozenErr("MoveStackEntry(global)", err)
	_, err = store.Changesets().ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{StackId: legStack.Id, ChangesetId: csDraftChild.Id})
	assertGlobalFrozenErr("ReparentStackEntry(global)", err)
	_, err = store.Changesets().DetachStackEntry(ctx, legSubj, &corev1.DetachStackEntryRequest{StackId: legStack.Id, ChangesetId: csDraftChild.Id})
	assertGlobalFrozenErr("DetachStackEntry(global)", err)

	// Terminal cleanup allowed: abandon child + root draft, close stack!
	if err := store.Changesets().Abandon(ctx, csDraftChild.Id); err != nil {
		t.Fatalf("Abandon(global child draft) while frozen: %v", err)
	}
	if err := store.Changesets().Abandon(ctx, csDraftRoot.Id); err != nil {
		t.Fatalf("Abandon(global root draft) while frozen: %v", err)
	}
	if err := store.Changesets().SetStackStatus(ctx, legStack.Id, "closed"); err != nil {
		t.Fatalf("SetStackStatus(closed, global) while frozen: %v", err)
	}

	// B8: Git imports blocked; FailGitImport terminal cleanup allowed.
	_, err = store.Repository().GetOrCreateGitImport(ctx, legSubj, "https://example.com/new.git", "/frzleg/new", legSlice.Ref, legSlice.Id, DefaultTargetRef, "import", 1)
	assertGlobalFrozenErr("GetOrCreateGitImport(global)", err)
	_, err = store.Repository().ResumeGitImport(ctx, legImport.ID, 2)
	assertGlobalFrozenErr("ResumeGitImport(global)", err)
	assertGlobalFrozenErr("RecordGitImportCommit(global)", store.Repository().RecordGitImportCommit(ctx, GitImportedCommitRecord{
		ImportID: legImport.ID, GitCommitID: "abc123", NativeCommitID: frozenHead, Message: "m", Position: 1,
	}))
	assertGlobalFrozenErr("CompleteGitImport(global)", store.Repository().CompleteGitImport(ctx, legImport.ID, frozenHead))
	_, err = store.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		SubjectID: legSubj, ImportID: legImport.ID, TargetRef: DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID: "g1", Title: "t", ChangedPaths: []string{"/frzleg/g1.txt"},
			FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/g1.txt", BlobId: blobID3, ContentHash: blobHash3, Mode: 0o100644}},
		}},
	})
	assertGlobalFrozenErr("PublishGitImportBatch(global)", err)
	// Mirror-follow without ImportID targeting empty/global must also be blocked!
	_, err = store.Changesets().PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		SubjectID: legSubj, ImportID: "", TargetRef: "",
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID: "g2", Title: "t2", ChangedPaths: []string{"/frzleg/g2.txt"},
			FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/frzleg/g2.txt", BlobId: blobID3, ContentHash: blobHash3, Mode: 0o100644}},
		}},
	})
	assertGlobalFrozenErr("PublishGitImportBatch(follow empty->global)", err)
	// Terminal FailGitImport allowed!
	if err := store.Repository().FailGitImport(ctx, legImport.ID); err != nil {
		t.Fatalf("FailGitImport(global) while frozen: %v", err)
	}

	// LandQueue: non-terminal blocked, terminal allowed.
	assertGlobalFrozenErr("UpsertLandQueueEntry(queued global)", store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID: "lq_frz_1", Account: "frzleg", SliceName: "home", TargetRef: DefaultTargetRef,
		ChangesetID: csPending.Id, ExpectedPatchsetID: psPending.Id, SubmittedBy: legSubj, State: "queued",
	}))
	if err := store.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID: "lq_frz_1", Account: "frzleg", SliceName: "home", TargetRef: DefaultTargetRef,
		ChangesetID: csPending.Id, ExpectedPatchsetID: psPending.Id, SubmittedBy: legSubj, State: "canceled",
	}); err != nil {
		t.Fatalf("UpsertLandQueueEntry(canceled global): %v", err)
	}

	// B9: RollbackAccountRef interlock while frozen (3rd arg is dryRun).
	rbDry, err := store.RollbackAccountRef(ctx, "frzmig", true)
	if err != nil {
		t.Fatalf("RollbackAccountRef(dryRun while frozen): %v", err)
	}
	foundFreezeBlocker := false
	for _, b := range rbDry.PreflightBlockers {
		if strings.Contains(b, "frozen") {
			foundFreezeBlocker = true
		}
	}
	if !foundFreezeBlocker {
		t.Fatalf("RollbackAccountRef dry-run blockers = %v, want freeze blocker", rbDry.PreflightBlockers)
	}
	_, err = store.RollbackAccountRef(ctx, "frzmig", false)
	assertGlobalFrozenErr("RollbackAccountRef(apply while frozen)", err)
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, "frzmig"); err != nil || got != storage.AccountMainRef("frzmig") {
		t.Fatalf("frzmig default_target_ref changed during blocked rollback: (%q, %v)", got, err)
	}

	// B10: Historical reads and derived-index rebuilds STILL work while frozen!
	if _, err := store.Repository().GetFile(ctx, frozenHead, "/frzleg/sub.txt"); err != nil {
		t.Fatalf("GetFile(historical global while frozen): %v", err)
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, DefaultTargetRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes(global while frozen): %v", err)
	}
	if err := store.Changesets().RebuildDerivedIndexes(ctx, isoRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes(isoRef while frozen): %v", err)
	}

	// Verify refs/global/main head & version NEVER moved during all negative tests,
	// and rejection counter recorded rejections.
	finalHead, finalVer := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if finalHead != frozenHead || finalVer != frozenVer {
		t.Fatalf("refs/global/main moved while frozen: (%s v%d) -> (%s v%d)", frozenHead, frozenVer, finalHead, finalVer)
	}
	if store.GlobalRefFreezeRejections() == 0 {
		t.Fatal("GlobalRefFreezeRejections() = 0, want > 0")
	}

	// B14: Disabling freeze restores legacy writes without schema changes!
	store.SetFreezeGlobalRef(false)
	if n, err := store.Changesets().PublishPendingForRef(ctx, DefaultTargetRef, 10); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(global after unfreeze) = (%d, %v), want (1, nil)", n, err)
	}
	unfrozenHead, unfrozenVer := readRefHeadAndVersion(t, ctx, store, DefaultTargetRef)
	if unfrozenHead == frozenHead || unfrozenVer != frozenVer+1 {
		t.Fatalf("refs/global/main did not advance after unfreeze: (%s v%d)", unfrozenHead, unfrozenVer)
	}
}

func readRefHeadAndVersion(t *testing.T, ctx context.Context, store *DB, refName string) (string, int64) {
	t.Helper()
	var commitID string
	var version int64
	if err := store.db.QueryRowContext(ctx, `select commit_id, version from refs where name = $1`, refName).Scan(&commitID, &version); err != nil {
		t.Fatalf("query refs(%s): %v", refName, err)
	}
	return commitID, version
}

func assertAccountOnPerAccountRef(t *testing.T, ctx context.Context, store *DB, slug string) {
	t.Helper()
	wantRef := storage.AccountMainRef(slug)
	got, err := store.Auth().AccountDefaultTargetRef(ctx, slug)
	if err != nil || got != wantRef {
		t.Fatalf("account %q default_target_ref = (%q, %v), want %q", slug, got, err, wantRef)
	}
	ref, err := store.Repository().GetRef(ctx, wantRef)
	if err != nil || ref.GetCommitId() == "" {
		t.Fatalf("GetRef(%s) = (%v, %v), want initialized ref", wantRef, ref, err)
	}
	if _, err := store.Repository().GetEntry(ctx, ref.GetCommitId(), fmt.Sprintf("/%s", slug)); err != nil {
		t.Fatalf("account root /%s missing on %s: %v", slug, wantRef, err)
	}
}
