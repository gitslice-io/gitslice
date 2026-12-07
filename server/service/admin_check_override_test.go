package service

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
)

func setupAdminCheckOverrideEnv(t *testing.T) (mem *memory.Stores, h *Handlers) {
	t.Helper()
	stores, handlers := newSliceMemberHandlers(t)
	stores.AddPersonalAccount("user_frank", "frank")
	stores.AddPersonalAccount("user_acc_admin", "acctadmin")
	stores.AddAccountRole("user_bob", "acme", "writer")
	stores.AddAccountRole("user_acc_admin", "acme", "admin")

	alice := subjectCtx("user_alice")
	// Frank is slice-only admin, NOT an account admin.
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "frank",
		Role:     "admin",
	}); err != nil {
		t.Fatalf("SetSliceMember frank: %v", err)
	}

	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cfgCS, _ := createStandaloneChangesetWithPatchset(t, alice, handlers, ref.CommitId, "add required automation checks",
		"/acme/payment/.gitslice/automations.yaml",
		`version: 1
automations:
  gh-ci:
    on: [changeset.mirrored]
    paths: ["src/**"]
    checks: [github-ci]
    required: true
    action:
      worker: ci.js
  unit:
    on: [changeset.created, changeset.updated]
    paths: ["src/**"]
    checks: [unit]
    required: true
    action:
      worker: unit.js
`)
	if _, err := handlers.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cfgCS.Id}); err != nil {
		t.Fatalf("land automations.yaml: %v", err)
	}
	if _, err := stores.Changesets.PublishPending(context.Background(), 16); err != nil {
		t.Fatalf("publish automations.yaml: %v", err)
	}
	return stores, handlers
}

func TestAdminOverrideReportCheckResult(t *testing.T) {
	mem, h := setupAdminCheckOverrideEnv(t)
	ctx := context.Background()
	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")
	frank := subjectCtx("user_frank")
	accAdmin := subjectCtx("user_acc_admin")

	ref, err := h.Repository.GetRef(bob, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps1 := createStandaloneChangesetWithPatchset(t, bob, h, ref.CommitId, "pay fix", "/acme/payment/src/pay.go", "package pay\nconst V = 1\n")

	// Mark payment/unit passing; leave payment/github-ci stuck running as a CheckRun.
	if _, err := mem.Changesets.ReportCheckResult(ctx, cs.Id, "automation:unit", "payment/unit", "pass"); err != nil {
		t.Fatalf("report unit pass: %v", err)
	}
	inFlightRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps1.Id,
		CheckName:   "payment/github-ci",
		Provenance:  "automation",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}

	// Non-account-admins (writer bob, slice-only admin frank) cannot override.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "writer", ctx: bob},
		{name: "slice-only admin", ctx: frank},
	} {
		_, err := h.Changeset.ReportCheckResult(tc.ctx, &corev1.ReportCheckResultRequest{
			ChangesetId:    cs.Id,
			CheckName:      "payment/github-ci",
			Status:         "pass",
			AdminOverride:  true,
			OverrideReason: "GH outage",
		})
		wantCode(t, err, codes.PermissionDenied, tc.name+" admin_override")
	}

	// Account admin WITHOUT admin_override=true is still refused so bypass is never accidental.
	_, err = h.Changeset.ReportCheckResult(accAdmin, &corev1.ReportCheckResultRequest{
		ChangesetId: cs.Id,
		CheckName:   "payment/github-ci",
		Status:      "pass",
	})
	wantCode(t, err, codes.PermissionDenied, "admin without admin_override flag")

	// Account admin WITH admin_override=true cancels the stuck in-flight CheckRun and marks payment/github-ci passing.
	if _, err := h.Changeset.ReportCheckResult(accAdmin, &corev1.ReportCheckResultRequest{
		ChangesetId:    cs.Id,
		CheckName:      "payment/github-ci",
		Status:         "pass",
		AdminOverride:  true,
		OverrideReason: "GitHub Actions outage",
	}); err != nil {
		t.Fatalf("account admin ReportCheckResult(admin_override=true): %v", err)
	}

	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].GetId() != inFlightRun.GetId() || runs[0].GetStatus() != "canceled" {
		t.Fatalf("expected stuck in-flight CheckRun to be canceled on override, got %+v", runs)
	}

	// Uploading patchset 2 clears the patchset-scoped override.
	upload2, err := h.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{
		Data:  []byte("package pay\nconst V = 2\n"),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/src/pay.go",
			BlobId:      upload2.BlobId,
			ContentHash: upload2.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.ReportCheckResult(ctx, cs.Id, "automation:unit", "payment/unit", "pass"); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "ps2 should not inherit ps1 override")

	// Re-overriding on ps2 allows submit to succeed cleanly.
	if _, err := h.Changeset.ReportCheckResult(alice, &corev1.ReportCheckResultRequest{
		ChangesetId:    cs.Id,
		CheckName:      "payment/github-ci",
		Status:         "pass",
		AdminOverride:  true,
		OverrideReason: "GitHub Actions still down",
	}); err != nil {
		t.Fatalf("owner ReportCheckResult(admin_override=true) on ps2: %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	}); err != nil {
		t.Fatalf("submit after admin check override: %v", err)
	}
}

func TestAdminOverrideChecksOnSubmitChangesetAndStack(t *testing.T) {
	mem, h := setupAdminCheckOverrideEnv(t)
	ctx := context.Background()
	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")
	frank := subjectCtx("user_frank")
	accAdmin := subjectCtx("user_acc_admin")

	ref, err := h.Repository.GetRef(bob, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchset(t, bob, h, ref.CommitId, "submit override fix", "/acme/payment/src/sub.go", "package pay\nconst S = 1\n")

	// Record payment/github-ci as failed (and leave payment/unit missing).
	if _, err := mem.Changesets.ReportCheckResult(ctx, cs.Id, "automation:gh-ci", "payment/github-ci", "fail"); err != nil {
		t.Fatal(err)
	}

	// Non-account-admins cannot use override_checks.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "writer", ctx: bob},
		{name: "slice-only admin", ctx: frank},
	} {
		_, err := h.Changeset.SubmitChangeset(tc.ctx, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: ps.Id,
			OverrideChecks:            []string{"payment/github-ci"},
			OverrideReason:            "GH outage",
		})
		wantCode(t, err, codes.PermissionDenied, tc.name+" SubmitChangeset override_checks")
	}

	// Empty check name is rejected with InvalidArgument.
	_, err = h.Changeset.SubmitChangeset(accAdmin, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		OverrideChecks:            []string{"   "},
	})
	wantCode(t, err, codes.InvalidArgument, "blank override check name")

	// Overriding ONLY payment/github-ci still blocks when payment/unit has not passed.
	_, err = h.Changeset.SubmitChangeset(accAdmin, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		OverrideChecks:            []string{"payment/github-ci"},
		OverrideReason:            "GH outage",
	})
	wantCode(t, err, codes.FailedPrecondition, "non-overridden required check payment/unit still blocks")
	if !strings.Contains(err.Error(), `payment/unit`) {
		t.Fatalf("expected payment/unit block reason, got %v", err)
	}

	// Once payment/unit passes, overriding payment/github-ci lands even if a CheckRun is running.
	if _, err := mem.Changesets.ReportCheckResult(ctx, cs.Id, "automation:unit", "payment/unit", "pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "payment/github-ci",
		Provenance:  "automation",
		Status:      "running",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(accAdmin, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
		OverrideChecks:            []string{"payment/github-ci"},
		OverrideReason:            "GitHub Actions outage",
	}); err != nil {
		t.Fatalf("account admin SubmitChangeset with override_checks: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}

	// Verify SubmitStack also enforces account admin and honors override_checks.
	ref, _ = h.Repository.GetRef(bob, &corev1.GetRefRequest{})
	stack, err := h.Stack.CreateStack(bob, &corev1.CreateStackRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   ref.CommitId,
		Title:          "stack override",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	entryCS, err := h.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "entry 1",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}
	blob, err := h.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{
		Data:  []byte("package pay\nconst Stack = 1\n"),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  entryCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/src/stack.go",
			BlobId:      blob.BlobId,
			ContentHash: blob.ContentHash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.ReportCheckResult(ctx, entryCS.Id, "automation:unit", "payment/unit", "pass"); err != nil {
		t.Fatal(err)
	}

	// Writer bob rejected on SubmitStack with override_checks.
	_, err = h.Stack.SubmitStack(bob, &corev1.SubmitStackRequest{
		StackId:        stack.Id,
		OverrideChecks: []string{"payment/github-ci"},
		OverrideReason: "GH outage",
	})
	wantCode(t, err, codes.PermissionDenied, "writer SubmitStack override_checks")

	// Owner alice succeeds on SubmitStack with override_checks.
	stackRes, err := h.Stack.SubmitStack(alice, &corev1.SubmitStackRequest{
		StackId:        stack.Id,
		OverrideChecks: []string{"payment/github-ci"},
		OverrideReason: "GitHub Actions outage",
	})
	if err != nil {
		t.Fatalf("owner SubmitStack with override_checks: %v", err)
	}
	if stackRes.GetStatus() != "submitted" {
		t.Fatalf("SubmitStack status = %q, results = %+v", stackRes.GetStatus(), stackRes.GetResults())
	}
}
