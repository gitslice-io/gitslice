package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestSubmitChangesetTreatsQueuedRerunAsPendingNotFailing(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")
	if _, err := mem.Slices.UpdateDefinition(ctx, "user_alice", slice.Id, slice.DefinitionHash, &corev1.SliceDefinition{
		IncludedPaths:  []string{"/acme/app"},
		RequiredChecks: []string{"acme/e2e"},
	}); err != nil {
		t.Fatal(err)
	}
	baseCommit, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   baseCommit.CommitId,
		Title:          "Test rerun submit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Blobs.Upsert(ctx, "blob_1", "sha256:h1", 3, "blobs/sha256:h1"); err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: baseCommit.CommitId,
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/app/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.go", BlobId: "blob_1", ContentHash: "sha256:h1", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attempt 1 failed and recorded a fail check_result.
	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "acme/e2e",
		Status:      "failed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.ReportCheckResult(ctx, cs.Id, ps.Id, "acme/e2e", storage.CheckStatusFail); err != nil {
		t.Fatal(err)
	}

	svc := h.Changeset
	authCtx := subjectCtx("user_alice")

	// Before rerun, submit must report "is failing".
	_, err = svc.SubmitChangeset(authCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	})
	if err == nil || !strings.Contains(err.Error(), `required check "acme/e2e" is failing`) {
		t.Fatalf("submit before rerun err = %v, want failing check error", err)
	}

	// Enqueue attempt 2 (queued rerun superseding attempt 1).
	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "acme/e2e",
		Status:      "queued",
	}); err != nil {
		t.Fatal(err)
	}

	// While attempt 2 is queued, submit must report "has no result" so gs submit waits.
	_, err = svc.SubmitChangeset(authCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	})
	if err == nil || !strings.Contains(err.Error(), `required check "acme/e2e" has no result`) {
		t.Fatalf("submit during queued rerun err = %v, want pending (has no result) error", err)
	}
}
