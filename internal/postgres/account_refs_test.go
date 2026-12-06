package postgres

import (
	"bytes"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestAccountRefsAutoProvisionEnsureForkAndPerRefPublishOutbox(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)

	// 1. Auto-provisioning when PerAccountRefs is enabled across personal, org, and agent accounts.
	store.SetPerAccountRefs(true)

	aliceSubject, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_acctrefs", "alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(alice): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, aliceSubject, "alice"); err != nil {
		t.Fatalf("ChooseUsername(alice): %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, "alice"); err != nil || got != storage.AccountMainRef("alice") {
		t.Fatalf("alice default_target_ref = (%q, %v), want %q", got, err, storage.AccountMainRef("alice"))
	}
	aliceRef, err := store.Repository().GetRef(ctx, storage.AccountMainRef("alice"))
	if err != nil || aliceRef.GetCommitId() == "" {
		t.Fatalf("GetRef(alice) = (%v, %v)", aliceRef, err)
	}

	if err := store.Auth().CreateOrganization(ctx, "acme-org", []string{aliceSubject}, aliceSubject); err != nil {
		t.Fatalf("CreateOrganization(acme-org): %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, "acme-org"); err != nil || got != storage.AccountMainRef("acme-org") {
		t.Fatalf("acme-org default_target_ref = (%q, %v), want %q", got, err, storage.AccountMainRef("acme-org"))
	}

	agent, err := store.Auth().RegisterAgent(ctx, storage.RegisterAgentInput{
		Username:   "iso-bot",
		OwnerEmail: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("RegisterAgent(iso-bot): %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, agent.Account); err != nil || got != storage.AccountMainRef(agent.Account) {
		t.Fatalf("iso-bot default_target_ref = (%q, %v), want %q", got, err, storage.AccountMainRef(agent.Account))
	}

	delegated, err := store.Auth().CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:  aliceSubject,
		Username: "del-bot",
	})
	if err != nil {
		t.Fatalf("CreateDelegatedAgent(del-bot): %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, delegated.Account); err != nil || got != storage.AccountMainRef(delegated.Account) {
		t.Fatalf("del-bot default_target_ref = (%q, %v), want %q", got, err, storage.AccountMainRef(delegated.Account))
	}

	// 2. Zero-downtime lazy fork via EnsureAccountRef for a legacy account on refs/global/main.
	store.SetPerAccountRefs(false)
	bobbySubject, err := store.Auth().EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bobby_acctrefs", "bobby@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject(bobby): %v", err)
	}
	if _, err := store.Auth().ChooseUsername(ctx, bobbySubject, "bobby"); err != nil {
		t.Fatalf("ChooseUsername(bobby): %v", err)
	}
	if got, err := store.Auth().AccountDefaultTargetRef(ctx, "bobby"); err != nil || got != DefaultTargetRef {
		t.Fatalf("legacy bobby default_target_ref = (%q, %v), want %q", got, err, DefaultTargetRef)
	}

	// Commit /bobby/hello.txt onto refs/global/main before forking.
	bobbyData := []byte("bobby legacy file\n")
	bobbyHash := objectid.RawContentHash(bobbyData)
	if err := objectStore.Put(ctx, objectstore.BlobKey(bobbyHash), bytes.NewReader(bobbyData)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	bobbyBlobID := objectid.BlobID(bobbyData)
	bobbyHomeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "bobby", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(bobby/home): %v", err)
	}
	if err := store.Blobs().Upsert(ctx, bobbyBlobID, bobbyHash, int64(len(bobbyData)), bobbyHomeSlice.Id); err != nil {
		t.Fatalf("Blobs.Upsert: %v", err)
	}
	globalHead, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef(global): %v", err)
	}
	csLegacy, err := store.Changesets().Create(ctx, bobbySubject, &corev1.CreateChangesetRequest{
		AuthoringSlice: bobbyHomeSlice.Ref,
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   globalHead.CommitId,
		Title:          "bobby legacy",
	})
	if err != nil {
		t.Fatalf("Create(bobby legacy): %v", err)
	}
	psLegacy, err := store.Changesets().AddPatchset(ctx, csLegacy.Id, "", &corev1.Patchset{
		BaseCommitId: globalHead.CommitId,
		Author:       bobbySubject,
		ChangedPaths: []string{"/bobby/hello.txt"},
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/bobby/hello.txt",
			BlobId:      bobbyBlobID,
			ContentHash: bobbyHash,
			Mode:        0o100644,
		}},
		PathBases: []*corev1.PathBase{{
			Path:             "/bobby/hello.txt",
			BaseCommitId:     globalHead.CommitId,
			Exists:           false,
			EntryFingerprint: storage.MissingEntryFingerprint(),
		}},
	})
	if err != nil {
		t.Fatalf("AddPatchset(bobby legacy): %v", err)
	}
	if _, err := store.Changesets().SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               csLegacy.Id,
		ExpectedCurrentPatchsetID: psLegacy.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(bobby legacy): %v", err)
	}
	if n, err := store.Changesets().PublishPendingForRef(ctx, DefaultTargetRef, 16); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(global) = (%d, %v), want (1, nil)", n, err)
	}

	// Fork bobby lazily into refs/accounts/bobby/main.
	bobbyTargetRef, bobbyForkHead, err := store.Repository().EnsureAccountRef(ctx, "bobby")
	if err != nil {
		t.Fatalf("EnsureAccountRef(bobby): %v", err)
	}
	if bobbyTargetRef != storage.AccountMainRef("bobby") || bobbyForkHead == "" {
		t.Fatalf("EnsureAccountRef(bobby) = (%q, %q)", bobbyTargetRef, bobbyForkHead)
	}
	// Root tree of forked ref must contain ONLY "bobby" (never "acme" from global main!).
	rootEntries, err := store.Repository().ListDirectory(ctx, bobbyForkHead, "/")
	if err != nil {
		t.Fatalf("ListDirectory(bobbyForkHead, /): %v", err)
	}
	if len(rootEntries) != 1 || rootEntries[0].Name != "bobby" {
		t.Fatalf("forked bobby root entries = %+v, want single entry 'bobby'", rootEntries)
	}
	if _, err := store.Repository().GetFile(ctx, bobbyForkHead, "/bobby/hello.txt"); err != nil {
		t.Fatalf("GetFile(/bobby/hello.txt) on forked ref: %v", err)
	}

	// 3. Submit concurrently to alice and bobby refs and verify ListPendingPublishRefs,
	// PublishPendingForRef, ListUnprocessedOutboxRefs, ProcessOutboxForRef, and
	// ref-scoped path_heads(target_ref, path).
	aliceData := []byte("alice isolated\n")
	aliceHash := objectid.RawContentHash(aliceData)
	if err := objectStore.Put(ctx, objectstore.BlobKey(aliceHash), bytes.NewReader(aliceData)); err != nil {
		t.Fatalf("Put alice blob: %v", err)
	}
	aliceBlobID := objectid.BlobID(aliceData)
	aliceHomeSlice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "alice", Slice: "home"})
	if err != nil {
		t.Fatalf("Resolve(alice/home): %v", err)
	}
	if err := store.Blobs().Upsert(ctx, aliceBlobID, aliceHash, int64(len(aliceData)), aliceHomeSlice.Id); err != nil {
		t.Fatalf("Blobs.Upsert(alice): %v", err)
	}

	submitOne := func(subjectID string, slice *corev1.Slice, targetRef, baseCommit, filePath, blobID, contentHash string) {
		t.Helper()
		cs, err := store.Changesets().Create(ctx, subjectID, &corev1.CreateChangesetRequest{
			AuthoringSlice: slice.Ref,
			TargetRef:      targetRef,
			BaseCommitId:   baseCommit,
			Title:          "write " + filePath,
		})
		if err != nil {
			t.Fatalf("Create(%s): %v", filePath, err)
		}
		ps, err := store.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
			BaseCommitId: baseCommit,
			Author:       subjectID,
			ChangedPaths: []string{filePath},
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        filePath,
				BlobId:      blobID,
				ContentHash: contentHash,
				Mode:        0o100644,
			}},
			PathBases: []*corev1.PathBase{{
				Path:             filePath,
				BaseCommitId:     baseCommit,
				Exists:           false,
				EntryFingerprint: storage.MissingEntryFingerprint(),
			}},
		})
		if err != nil {
			t.Fatalf("AddPatchset(%s): %v", filePath, err)
		}
		if _, err := store.Changesets().SubmitChangeset(ctx, storage.SubmitInput{
			ChangesetID:               cs.Id,
			ExpectedCurrentPatchsetID: ps.Id,
		}); err != nil {
			t.Fatalf("SubmitChangeset(%s): %v", filePath, err)
		}
	}

	submitOne(aliceSubject, aliceHomeSlice, storage.AccountMainRef("alice"), aliceRef.CommitId, "/alice/isolated.txt", aliceBlobID, aliceHash)
	submitOne(bobbySubject, bobbyHomeSlice, bobbyTargetRef, bobbyForkHead, "/bobby/second.txt", bobbyBlobID, bobbyHash)

	pendingRefs, err := store.Changesets().ListPendingPublishRefs(ctx, 16)
	if err != nil {
		t.Fatalf("ListPendingPublishRefs: %v", err)
	}
	if len(pendingRefs) != 2 {
		t.Fatalf("ListPendingPublishRefs = %v, want 2 refs", pendingRefs)
	}

	// Publish ONLY Alice's ref first: Bob's ref must remain queued and untouched!
	if n, err := store.Changesets().PublishPendingForRef(ctx, storage.AccountMainRef("alice"), 16); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(alice) = (%d, %v), want (1, nil)", n, err)
	}
	bobbyRefMid, err := store.Repository().GetRef(ctx, bobbyTargetRef)
	if err != nil || bobbyRefMid.CommitId != bobbyForkHead {
		t.Fatalf("bobby ref moved during alice publish: %v, want %s", bobbyRefMid, bobbyForkHead)
	}
	if n, err := store.Changesets().PublishPendingForRef(ctx, bobbyTargetRef, 16); err != nil || n != 1 {
		t.Fatalf("PublishPendingForRef(bobby) = (%d, %v), want (1, nil)", n, err)
	}

	// Outbox must list BOTH refs and process each independently via ProcessOutboxForRef.
	outboxRefs, err := store.Repository().ListUnprocessedOutboxRefs(ctx, 16)
	if err != nil {
		t.Fatalf("ListUnprocessedOutboxRefs: %v", err)
	}
	foundAlice, foundBob := false, false
	for _, r := range outboxRefs {
		if r == storage.AccountMainRef("alice") {
			foundAlice = true
		}
		if r == bobbyTargetRef {
			foundBob = true
		}
	}
	if !foundAlice || !foundBob {
		t.Fatalf("ListUnprocessedOutboxRefs = %v, want both alice and bobby refs", outboxRefs)
	}
	if res, err := store.Changesets().ProcessOutboxForRef(ctx, storage.AccountMainRef("alice"), 16); err != nil || res.Processed == 0 {
		t.Fatalf("ProcessOutboxForRef(alice) = (%+v, %v)", res, err)
	}
	if res, err := store.Changesets().ProcessOutboxForRef(ctx, bobbyTargetRef, 16); err != nil || res.Processed == 0 {
		t.Fatalf("ProcessOutboxForRef(bobby) = (%+v, %v)", res, err)
	}

	// Verify path_heads stores distinct rows keyed by (target_ref, path):
	// /bobby/hello.txt on global main and /bobby/second.txt on refs/accounts/bobby/main.
	var bobbyRefCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from path_heads where target_ref = $1 and path = '/bobby/second.txt'`, bobbyTargetRef).Scan(&bobbyRefCount); err != nil || bobbyRefCount != 1 {
		t.Fatalf("path_heads count for (%s, /bobby/second.txt) = (%d, %v), want 1", bobbyTargetRef, bobbyRefCount, err)
	}
}
