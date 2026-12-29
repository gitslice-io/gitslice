package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLocalCheckAttestationNonTerminalStatusBlocksSubmitAndShortHandleResolves(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "bundled-invalid"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/payment/bundled-invalid"}, "private", 0)
	autoFile := []byte("version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: \"echo unit\"\n")
	autoHash := objectid.RawContentHash(autoFile)
	mem.PutObject(objectstore.BlobKey(autoHash), autoFile)
	mem.PutCommitWithFiles("commit_bundled_invalid_checks", []storage.FileEntry{{
		Path:        "/acme/payment/bundled-invalid/.gitslice/config.yaml",
		BlobID:      objectid.BlobID(autoFile),
		ContentHash: autoHash,
		Mode:        0o100644,
		Size:        int64(len(autoFile)),
	}}, []string{"/acme/payment/bundled-invalid/.gitslice/config.yaml"})

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("package bundledinvalid\nconst V = 1\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "bundled invalid",
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "add",
			Path:        "/acme/payment/bundled-invalid/change.go",
			BlobId:      upload.BlobId,
			ContentHash: upload.ContentHash,
			Mode:        0o100644,
		}},
		LocalAttestations: []*corev1.LocalCheckAttestation{{
			CheckKey: "payment/bundled-invalid/unit",
			Status:   "running",
			Runtime:  "container",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	checks, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: cs.Id, PatchsetId: patchset.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(checks.Checks) != 1 || checks.Checks[0].GetCheckKey() != "payment/bundled-invalid/unit" {
		t.Fatalf("ListChecks returned %#v, want 1 check for payment/bundled-invalid/unit", checks.Checks)
	}
	// Short changeset handle must also resolve cleanly in ListChecks.
	if shortID := strings.TrimPrefix(cs.Id, "cs_"); shortID != cs.Id && len(shortID) >= 10 {
		shortChecks, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: shortID[:10], PatchsetId: patchset.Id})
		if err != nil {
			t.Fatalf("ListChecks(short handle): %v", err)
		}
		if len(shortChecks.Checks) != 1 {
			t.Fatalf("ListChecks(short handle) returned %d checks, want 1", len(shortChecks.Checks))
		}
	}
	if got := checks.Checks[0].GetStatus(); got == "passed" {
		t.Fatalf("non-terminal local attestation unexpectedly satisfied check: %#v", checks.Checks[0])
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: patchset.Id,
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `payment/bundled-invalid/unit`) {
		t.Fatalf("SubmitChangeset error = %v, want FailedPrecondition for payment/bundled-invalid/unit", err)
	}
}

func TestSubmitRejectsPatchsetConflicts(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "conflicted sync",
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		PatchsetKind: "sync",
		Conflicts: []*corev1.PatchsetConflict{{
			Path:          "/acme/conflict.txt",
			ConflictClass: "content",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: patchset.Id,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "unresolved patchset conflicts") {
		t.Fatalf("SubmitChangeset error = %v, want unresolved conflict FailedPrecondition", err)
	}
}

func TestInMemoryPublishPendingPreservesAdmissionOrder(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	older, olderPatchset := createStandaloneChangesetWithPatchset(t, ctx, handlers, ref.CommitId, "older entry", "/acme/payment/order_older.go", "package payment\nconst OrderOlder = 1\n")
	newer, newerPatchset := createStandaloneChangesetWithPatchset(t, ctx, handlers, ref.CommitId, "newer entry", "/acme/payment/order_newer.go", "package payment\nconst OrderNewer = 1\n")

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               newer.Id,
		ExpectedCurrentPatchsetId: newerPatchset.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               older.Id,
		ExpectedCurrentPatchsetId: olderPatchset.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if published, err := mem.Changesets.PublishPending(ctx, 10); err != nil || published != 2 {
		t.Fatalf("PublishPending = %d, %v; want 2, nil", published, err)
	}

	currentRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	finalCommit, err := handlers.Repository.GetCommit(ctx, &corev1.GetCommitRequest{CommitId: currentRef.CommitId})
	if err != nil {
		t.Fatal(err)
	}
	if finalCommit.Message != "older entry" || len(finalCommit.ParentIds) != 1 {
		t.Fatalf("final commit = %#v, want older entry on top of admission chain", finalCommit)
	}
	parentCommit, err := handlers.Repository.GetCommit(ctx, &corev1.GetCommitRequest{CommitId: finalCommit.ParentIds[0]})
	if err != nil {
		t.Fatal(err)
	}
	if parentCommit.Message != "newer entry" || len(parentCommit.ParentIds) != 1 || parentCommit.ParentIds[0] != ref.CommitId {
		t.Fatalf("parent commit = %#v, want newer entry first after base %s", parentCommit, ref.CommitId)
	}
}

func TestChangesetDiffListAndAbandonUseInMemoryStorage(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	oldData := []byte("old\n")
	oldHash := objectid.RawContentHash(oldData)
	mem.PutObject(objectstore.BlobKey(oldHash), oldData)
	mem.PutCommitWithFiles("commit_old", []storage.FileEntry{{
		Path:        "/acme/payment/value.txt",
		BlobID:      objectid.BlobID(oldData),
		ContentHash: oldHash,
		Mode:        0o100644,
		Size:        int64(len(oldData)),
	}}, []string{"/acme/payment/value.txt"})
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	newBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("new\n"), Slice: &corev1.SliceRef{Account: "acme", Slice: "payment"}})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "update value",
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/value.txt",
			BlobId:      newBlob.BlobId,
			ContentHash: newBlob.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	diff, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{ChangesetId: cs.Id, Patchset: patchset.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff.Diff, "-old") || !strings.Contains(diff.Diff, "+new") {
		t.Fatalf("diff did not include old/new content:\n%s", diff.Diff)
	}
	listed, err := handlers.Changeset.ListChangesets(ctx, &corev1.ListChangesetsRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Changesets) != 1 || listed.Changesets[0].Id != cs.Id {
		t.Fatalf("unexpected changeset list: %#v", listed.Changesets)
	}
	if _, err := handlers.Changeset.AbandonChangeset(ctx, &corev1.AbandonChangesetRequest{ChangesetId: cs.Id}); err != nil {
		t.Fatal(err)
	}
	abandoned, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if abandoned.Status != "abandoned" {
		t.Fatalf("status = %q, want abandoned", abandoned.Status)
	}
}

func TestChangesetAuthorsResolveToPersonalUsernameInMemoryStorage(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	subjectID, err := mem.Auth.EnsureExternalSubject(context.Background(), storage.ProviderClerk, "clerk_taylor", "taylor@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ctx := authctx.WithSubjectID(context.Background(), subjectID)
	if _, err := handlers.Auth.ChooseUsername(ctx, &corev1.ChooseUsernameRequest{Username: "Taylor_Name"}); err != nil {
		t.Fatal(err)
	}

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "taylor-name", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "show username",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cs.Author != "taylor-name" {
		t.Fatalf("CreateChangeset author = %q, want taylor-name", cs.Author)
	}

	uploaded, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("hello\n"),
		Slice: &corev1.SliceRef{Account: "taylor-name", Slice: "home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/taylor-name/hello.txt",
			BlobId:      uploaded.BlobId,
			ContentHash: uploaded.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if patchset.Author != "taylor-name" {
		t.Fatalf("UpdateChangeset patchset author = %q, want taylor-name", patchset.Author)
	}

	got, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if got.Author != "taylor-name" {
		t.Fatalf("GetChangeset author = %q, want taylor-name", got.Author)
	}
	if len(got.Patchsets) != 1 || got.Patchsets[0].Author != "taylor-name" {
		t.Fatalf("GetChangeset patchset authors = %#v, want taylor-name", got.Patchsets)
	}

	listed, err := handlers.Changeset.ListChangesets(ctx, &corev1.ListChangesetsRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "taylor-name", Slice: "home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Changesets) != 1 || listed.Changesets[0].Author != "taylor-name" {
		t.Fatalf("ListChangesets authors = %#v, want taylor-name", listed.Changesets)
	}
	if len(listed.Changesets[0].Patchsets) != 1 || listed.Changesets[0].Patchsets[0].Author != "taylor-name" {
		t.Fatalf("ListChangesets patchset authors = %#v, want taylor-name", listed.Changesets[0].Patchsets)
	}

	unresolvedCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	unresolved, err := handlers.Changeset.CreateChangeset(unresolvedCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "fallback author",
	})
	if err != nil {
		t.Fatal(err)
	}
	if unresolved.Author != "user_alice" {
		t.Fatalf("unresolved CreateChangeset author = %q, want user_alice", unresolved.Author)
	}
	unresolvedGot, err := handlers.Changeset.GetChangeset(unresolvedCtx, &corev1.GetChangesetRequest{ChangesetId: unresolved.Id})
	if err != nil {
		t.Fatal(err)
	}
	if unresolvedGot.Author != "user_alice" {
		t.Fatalf("unresolved GetChangeset author = %q, want user_alice", unresolvedGot.Author)
	}
}

func TestCreateChangesetRejectsNonDefaultTargetRef(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	_, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      "refs/global/branches/feature",
		Title:          "branch attempt",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateChangeset target ref error = %v, want InvalidArgument", err)
	}
}

func TestCreateChangesetDefaultsEmptyTargetRef(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		Title:          "omitted target ref",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cs.TargetRef != storage.DefaultTargetRef {
		t.Fatalf("CreateChangeset target ref = %q, want %q", cs.TargetRef, storage.DefaultTargetRef)
	}
}

func TestChangesetUpdateRejectsMalformedFileEdits(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		edit *corev1.FileEdit
	}{
		{name: "empty delete path", edit: &corev1.FileEdit{Op: "delete"}},
		{name: "empty mkdir path", edit: &corev1.FileEdit{Op: "mkdir"}},
		{name: "rename missing old path", edit: &corev1.FileEdit{Op: "rename", Path: "/acme/new.txt"}},
		{name: "rename missing new path", edit: &corev1.FileEdit{Op: "rename", OldPath: "/acme/old.txt"}},
		{name: "rename same path", edit: &corev1.FileEdit{Op: "rename", OldPath: "/acme/same.txt", Path: "/acme/same.txt"}},
		{name: "old path on upsert", edit: &corev1.FileEdit{Op: "upsert", OldPath: "/acme/old.txt", Path: "/acme/new.txt", BlobId: "blob_missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
				AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
				TargetRef:      storage.DefaultTargetRef,
				BaseCommitId:   ref.CommitId,
				Title:          tc.name,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
				ChangesetId:  cs.Id,
				BaseCommitId: ref.CommitId,
				FileEdits:    []*corev1.FileEdit{tc.edit},
			})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("UpdateChangeset error = %v, want InvalidArgument", err)
			}
		})
	}
}

func TestChangesetUpdateValidatesAndHydratesBlobContentHash(t *testing.T) {
	_, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	uploaded, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("blob metadata\n"), Slice: &corev1.SliceRef{Account: "acme", Slice: "home"}})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "blob metadata",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/wrong-hash.txt",
			BlobId:      uploaded.BlobId,
			ContentHash: "sha256:not-the-uploaded-bytes",
			Mode:        0o100644,
		}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateChangeset wrong hash error = %v, want InvalidArgument", err)
	}
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:     "upsert",
			Path:   "/acme/hydrated-hash.txt",
			BlobId: uploaded.BlobId,
			Mode:   0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := patchset.FileEdits[0].ContentHash; got != uploaded.ContentHash {
		t.Fatalf("patchset content hash = %q, want %q", got, uploaded.ContentHash)
	}
}

func TestBranchProtectionAndOffboardingEnforcement(t *testing.T) {
	mem, handlers := newSliceMemberHandlers(t)
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")
	mem.AddAccountRole("user_bob", "acme", "writer")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "protected"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/payment/protected"}, "private", 0)
	putV2CheckConfig(t, mem, "cmt_branch_prot_cfg", "/acme/.gitslice/config.yaml", "version: 2\nchecks:\n  unit:\n    required: true\n    container:\n      image: alpine\n    run: \"echo unit\"\n")
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{SubjectID: "user_alice", Account: "acme", Name: "daemon-ci", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(alice, slice.Id, []string{runner.Id}); err != nil {
		t.Fatal(err)
	}

	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, patchset := createStandaloneChangesetWithPatchsetForSlice(t, bob, handlers, sliceRef, ref.CommitId, "bob change", "/acme/payment/protected/a.go", "package protected\n")

	// 1. Author cannot self-mark a workflow-owned required check as passing via ReportCheck.
	_, err = handlers.Check.ReportCheck(bob, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.Id,
		CheckKey:    "unit",
		Status:      "passed",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ReportCheck self-pass error = %v, want PermissionDenied", err)
	}

	// 2. Oversized LocalAttestations log is rejected.
	upload, err := handlers.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{Data: []byte("package protected\n// v2\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: patchset.Id,
		BaseCommitId:              ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/protected/a.go",
			BlobId:      upload.BlobId,
			ContentHash: upload.ContentHash,
			Mode:        0o100644,
		}},
		LocalAttestations: []*corev1.LocalCheckAttestation{{
			CheckKey: "lint",
			Status:   "passed",
			Log:      strings.Repeat("x", maxBundledCheckLogBytes+1),
		}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("UpdateChangeset oversized local attestation log error = %v, want InvalidArgument", err)
	}

	// 3. Revoked ex-member cannot submit a pre-staged changeset even if requirements are cleared.
	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole("user_bob", "labs", "writer")
	unprotectedRef := &corev1.SliceRef{Account: "labs", Slice: "offboard"}
	mem.PutSliceWithSubmitSettings(unprotectedRef, []string{"/labs/offboard"}, "private", 0)
	stagedCS, stagedPS := createStandaloneChangesetWithPatchsetForSlice(t, bob, handlers, unprotectedRef, ref.CommitId, "staged before offboard", "/labs/offboard/x.go", "package offboard\n")
	if err := mem.Auth.RemoveAccountMember(alice, "labs", "user_bob"); err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{
		ChangesetId:               stagedCS.Id,
		ExpectedCurrentPatchsetId: stagedPS.Id,
	})
	if code := status.Code(err); code != codes.PermissionDenied && code != codes.NotFound {
		t.Fatalf("SubmitChangeset by revoked author error = %v, want PermissionDenied or NotFound", err)
	}
}

func createStandaloneChangesetWithPatchsetForSlice(t *testing.T, ctx context.Context, handlers *Handlers, sliceRef *corev1.SliceRef, baseCommitID, title, path, content string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	upload, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommitID,
		Title:          title,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseCommitID,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        path,
			BlobId:      upload.BlobId,
			ContentHash: upload.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cs, ps
}

func TestUpdateChangesetStripsNoOpEditsAndRejectsEmptySubmit(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "noop-check"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/payment/noop-check"}, "private", 0)

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	blobA, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("same\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	seedCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "seed file and empty dir",
	})
	if err != nil {
		t.Fatal(err)
	}
	seedPS, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  seedCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/noop-check/a.txt", BlobId: blobA.BlobId, ContentHash: blobA.ContentHash, Mode: 0o100644},
			{Op: "mkdir", Path: "/acme/payment/noop-check/empty"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               seedCS.Id,
		ExpectedCurrentPatchsetId: seedPS.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	ref, err = handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. All-no-op upsert + existing mkdir is rejected.
	noopCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "noop upload",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  noopCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/noop-check/a.txt", BlobId: blobA.BlobId, ContentHash: blobA.ContentHash, Mode: 0o100644},
			{Op: "mkdir", Path: "/acme/payment/noop-check/empty"},
		},
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no effective changes") {
		t.Fatalf("all-noop UpdateChangeset error = %v, want FailedPrecondition no effective changes", err)
	}

	// 2. Mixed edits strip unchanged paths and keep only effective edits.
	blobB, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("new\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	mixedPS, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  noopCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/noop-check/a.txt", BlobId: blobA.BlobId, ContentHash: blobA.ContentHash, Mode: 0o100644},
			{Op: "mkdir", Path: "/acme/payment/noop-check/empty"},
			{Op: "upsert", Path: "/acme/payment/noop-check/b.txt", BlobId: blobB.BlobId, ContentHash: blobB.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("mixed UpdateChangeset failed: %v", err)
	}
	if len(mixedPS.ChangedPaths) != 1 || mixedPS.ChangedPaths[0] != "/acme/payment/noop-check/b.txt" {
		t.Fatalf("mixed ChangedPaths = %v, want [/acme/payment/noop-check/b.txt]", mixedPS.ChangedPaths)
	}
	if len(mixedPS.FileEdits) != 1 || mixedPS.FileEdits[0].Path != "/acme/payment/noop-check/b.txt" {
		t.Fatalf("mixed FileEdits = %#v, want only b.txt", mixedPS.FileEdits)
	}

	// 3. Mode-only change with identical content hash is preserved.
	modeCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "chmod +x",
	})
	if err != nil {
		t.Fatal(err)
	}
	modePS, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  modeCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/noop-check/a.txt", BlobId: blobA.BlobId, ContentHash: blobA.ContentHash, Mode: 0o100755},
		},
	})
	if err != nil {
		t.Fatalf("mode-only UpdateChangeset failed: %v", err)
	}
	if len(modePS.ChangedPaths) != 1 || modePS.ChangedPaths[0] != "/acme/payment/noop-check/a.txt" {
		t.Fatalf("mode-only ChangedPaths = %v, want [/acme/payment/noop-check/a.txt]", modePS.ChangedPaths)
	}

	// 4. Empty patchset with no conflicts cannot be submitted.
	emptyCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "empty patchset",
	})
	if err != nil {
		t.Fatal(err)
	}
	emptyPS, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  emptyCS.Id,
		BaseCommitId: ref.CommitId,
	})
	if err != nil {
		t.Fatalf("empty UpdateChangeset failed: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               emptyCS.Id,
		ExpectedCurrentPatchsetId: emptyPS.Id,
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "no changes to submit") {
		t.Fatalf("SubmitChangeset on empty patchset error = %v, want FailedPrecondition no changes to submit", err)
	}
}
