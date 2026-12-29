package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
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
	cfgCS, _ := createStandaloneChangesetWithPatchset(t, alice, handlers, ref.CommitId, "add required v2 checks",
		"/acme/payment/.gitslice/config.yaml",
		`version: 2
checks:
  github-ci:
    required: true
    paths: ["src/**"]
    container:
      image: alpine
    run: "echo gh-ci"
  unit:
    required: true
    paths: ["src/**"]
    container:
      image: alpine
    run: "echo unit"
`)
	if _, err := handlers.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cfgCS.Id}); err != nil {
		t.Fatalf("land v2 config.yaml: %v", err)
	}
	if _, err := stores.Changesets.PublishPending(context.Background(), 16); err != nil {
		t.Fatalf("publish v2 config.yaml: %v", err)
	}
	return stores, handlers
}

func recordV2TestCheckEvidence(t *testing.T, mem *memory.Stores, changesetID, patchsetID, checkKey, reportedStatus string) {
	t.Helper()
	ctx := context.Background()
	subj, err := mem.Workflows.GetValidationSubjectByPatchset(ctx, changesetID, patchsetID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(%s, %s): %v", changesetID, patchsetID, err)
	}
	evID, _ := objectid.RandomID("cev")
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID:               evID,
		SubjectID:        subj.ID,
		RequirementSetID: subj.ActiveRequirementSetID,
		CheckKey:         checkKey,
		EvidenceKind:     "external_attestation",
		ReportedStatus:   reportedStatus,
		CreatedAt:        time.Now().UTC(),
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict(%s=%s): %v", checkKey, reportedStatus, err)
	}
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

	// Mark payment/unit passing; leave payment/github-ci running.
	recordV2TestCheckEvidence(t, mem, cs.Id, ps1.Id, "payment/unit", "passed")
	recordV2TestCheckEvidence(t, mem, cs.Id, ps1.Id, "payment/github-ci", "running")

	// Non-account-admins (writer bob, slice-only admin frank) cannot override.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "writer", ctx: bob},
		{name: "slice-only admin", ctx: frank},
	} {
		_, err := h.Check.ReportCheck(tc.ctx, &corev1.ReportExternalCheckRequest{
			ChangesetId:    cs.Id,
			CheckKey:       "payment/github-ci",
			Status:         "passed",
			AdminOverride:  true,
			OverrideReason: "GH outage",
		})
		wantCode(t, err, codes.PermissionDenied, tc.name+" admin_override")
	}

	// Account admin WITHOUT admin_override=true is still refused for workflow-owned check so bypass is never accidental.
	_, err = h.Check.ReportCheck(accAdmin, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.Id,
		CheckKey:    "payment/github-ci",
		Status:      "passed",
	})
	wantCode(t, err, codes.PermissionDenied, "admin without admin_override flag")

	// Account admin WITH admin_override=true records an administrative_override preserving underlying evidence.
	if _, err := h.Check.ReportCheck(accAdmin, &corev1.ReportExternalCheckRequest{
		ChangesetId:    cs.Id,
		CheckKey:       "payment/github-ci",
		Status:         "passed",
		AdminOverride:  true,
		OverrideReason: "GitHub Actions outage",
	}); err != nil {
		t.Fatalf("account admin ReportCheck(admin_override=true): %v", err)
	}

	listedChecks, err := h.Check.ListChecks(accAdmin, &corev1.ListChecksRequest{
		ChangesetId: cs.Id,
		PatchsetId:  ps1.Id,
	})
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	var ghVerdict *corev1.CheckVerdict
	for _, chk := range listedChecks.GetChecks() {
		if chk.GetCheckKey() == "payment/github-ci" {
			ghVerdict = chk
			break
		}
	}
	if ghVerdict == nil || ghVerdict.GetOverrideEvidence() == nil || ghVerdict.GetOverrideEvidence().GetOverrideReason() != "GitHub Actions outage" {
		t.Fatalf("expected override evidence with reason, got %+v", ghVerdict)
	}
	if ghVerdict.GetActiveEvidence() == nil || ghVerdict.GetActiveEvidence().GetReportedStatus() != "running" {
		t.Fatalf("expected underlying active evidence preserved, got %+v", ghVerdict.GetActiveEvidence())
	}

	// Underlying evidence must remain preserved alongside the administrative_override evidence.
	subj1, err := mem.Workflows.GetValidationSubjectByPatchset(ctx, cs.Id, ps1.Id)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset: %v", err)
	}
	evs, err := mem.Workflows.ListCheckEvidence(ctx, subj1.ID, "payment/github-ci")
	if err != nil {
		t.Fatalf("ListCheckEvidence: %v", err)
	}
	if len(evs) < 2 {
		t.Fatalf("expected both underlying and administrative_override evidence, got %+v", evs)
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
	recordV2TestCheckEvidence(t, mem, cs.Id, ps2.Id, "payment/unit", "passed")
	_, err = h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	})
	wantCode(t, err, codes.FailedPrecondition, "ps2 should not inherit ps1 override")

	// Re-overriding on ps2 allows submit to succeed cleanly.
	if _, err := h.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId:    cs.Id,
		CheckKey:       "payment/github-ci",
		Status:         "passed",
		AdminOverride:  true,
		OverrideReason: "GitHub Actions still down",
	}); err != nil {
		t.Fatalf("owner ReportCheck(admin_override=true) on ps2: %v", err)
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
	recordV2TestCheckEvidence(t, mem, cs.Id, ps.Id, "payment/github-ci", "failed")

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

	// Once payment/unit passes, overriding payment/github-ci lands even while payment/github-ci is running.
	recordV2TestCheckEvidence(t, mem, cs.Id, ps.Id, "payment/unit", "passed")
	recordV2TestCheckEvidence(t, mem, cs.Id, ps.Id, "payment/github-ci", "running")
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
	stackPS, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  entryCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/src/stack.go",
			BlobId:      blob.BlobId,
			ContentHash: blob.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recordV2TestCheckEvidence(t, mem, entryCS.Id, stackPS.Id, "payment/unit", "passed")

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
