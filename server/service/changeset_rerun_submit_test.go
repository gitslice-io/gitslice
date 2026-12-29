package service

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestSubmitChangesetTreatsQueuedRerunAsPendingNotFailing(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	authCtx := subjectCtx("user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")
	putV2CheckConfig(t, mem, "cmt_e2e_cfg", "/acme/.gitslice/config.yaml", "version: 2\nchecks:\n  e2e:\n    required: true\n    container:\n      image: alpine\n    run: \"echo e2e\"\n")
	baseCommit, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, authCtx, h, sliceRef, baseCommit.CommitId, "Test rerun submit", "/acme/app/a.go", "package app\n")

	subj, err := mem.Workflows.GetValidationSubjectByPatchset(ctx, cs.Id, ps.Id)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset: %v", err)
	}

	// Attempt 1 failed and recorded a failed check verdict.
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID:               "cev_e2e_attempt1",
		SubjectID:        subj.ID,
		RequirementSetID: subj.ActiveRequirementSetID,
		CheckKey:         "e2e",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "failed",
		CreatedAt:        time.Now().UTC(),
	}, false); err != nil {
		t.Fatal(err)
	}

	svc := h.Changeset

	// Before rerun, submit must report failed status.
	_, err = svc.SubmitChangeset(authCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	})
	if err == nil || !strings.Contains(err.Error(), `required check "e2e" status is failed`) {
		t.Fatalf("submit before rerun err = %v, want failed check error", err)
	}

	// Attempt 2 starts running, superseding the failed verdict.
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID:               "cev_e2e_attempt2",
		SubjectID:        subj.ID,
		RequirementSetID: subj.ActiveRequirementSetID,
		CheckKey:         "e2e",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "running",
		CreatedAt:        time.Now().UTC(),
	}, false); err != nil {
		t.Fatal(err)
	}

	// While attempt 2 is running, submit must report running (not failed) so gs submit waits.
	_, err = svc.SubmitChangeset(authCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	})
	if err == nil || !strings.Contains(err.Error(), `required check "e2e" status is running`) {
		t.Fatalf("submit during running rerun err = %v, want running status error", err)
	}
}
