package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// TestWorkflowRequirementSetReusedAcrossUpdatedMirroredAndAllowSecrets is a
// regression test for the generation-orphaning bug where changeset.mirrored and
// AllowPatchsetSecrets bumped ActiveGeneration onto a new CheckRequirementSet
// while existing invocations remained pinned to the older RequirementSetID,
// leaving completed workflow verdicts invisible to CheckService / Land Queue.
func TestWorkflowRequirementSetReusedAcrossUpdatedMirroredAndAllowSecrets(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "reqset-gen-secret")
	mem.AddAccountRole("user_alice", "acme", "owner")

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": `version: 2
defaults:
  runs_on: pool
  container:
    image: golang:1.24
checks:
  unit:
    paths: ["**/*.go"]
    run: "go test ./..."
`,
		"/acme/payment/.gitslice/workflows/mirror-ci.yaml": `version: 2
on:
  changeset.mirrored:
    mirror_required: true
    paths: ["**/*.go"]
checks:
  mirror-ci:
    required: true
    from: explicit
runs_on: hosted
worker:
  entry: .gitslice/mirror.js
`,
		"/acme/payment/.gitslice/mirror.js": "export default { async onEvent() {} };\n",
		"/acme/payment/app.go":              "package payment\nconst V = 1\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, baseCommit)

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	sliceObj, err := handlers.Slice.ResolveSlice(aliceCtx, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatalf("ResolveSlice: %v", err)
	}
	sliceID := sliceObj.GetId()
	cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "gen stability regression",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	blobResp, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	psID := ps.GetId()
	cs, err = handlers.Changeset.GetChangeset(aliceCtx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	entities := storage.EventEntities{
		Changeset: cs,
		Slice:     sliceObj,
	}

	// 1. changeset.updated creates Gen 1 and enqueues payment/unit.
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_gen_1",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(changeset.updated): %v", err)
	}

	subj1, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset after updated: %v", err)
	}
	if subj1.ActiveGeneration <= 0 || subj1.ActiveRequirementSetID == "" {
		t.Fatalf("after changeset.updated: gen=%d rset=%q, want positive gen and non-empty rset", subj1.ActiveGeneration, subj1.ActiveRequirementSetID)
	}
	initGen := subj1.ActiveGeneration

	// 2. changeset.mirrored arrives with identical policy -> MUST reuse Gen 1 and enqueue payment/mirror-ci.
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_gen_2",
		Kind:           storage.EventChangesetMirrored,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(changeset.mirrored): %v", err)
	}

	subj2, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset after mirrored: %v", err)
	}
	if subj2.ActiveGeneration != initGen || subj2.ActiveRequirementSetID != subj1.ActiveRequirementSetID {
		t.Fatalf("changeset.mirrored spuriously bumped generation: gen=%d rset=%q, want gen=%d rset=%q",
			subj2.ActiveGeneration, subj2.ActiveRequirementSetID, initGen, subj1.ActiveRequirementSetID)
	}

	// 3. AllowPatchsetSecrets + its emitted changeset.updated -> MUST still reuse Gen 1.
	if _, err := handlers.Check.AllowPatchsetSecrets(aliceCtx, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  psID,
	}); err != nil {
		t.Fatalf("AllowPatchsetSecrets: %v", err)
	}
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_gen_3",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(post allow-secrets updated): %v", err)
	}

	subj3, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset after allow-secrets: %v", err)
	}
	if subj3.ActiveGeneration != initGen || subj3.ActiveRequirementSetID != subj1.ActiveRequirementSetID {
		t.Fatalf("allow-secrets spuriously bumped generation: gen=%d rset=%q, want gen=%d rset=%q",
			subj3.ActiveGeneration, subj3.ActiveRequirementSetID, initGen, subj1.ActiveRequirementSetID)
	}

	// Locate both runs: payment/unit (runner, producer_mode=workflow) and payment/mirror-ci (hosted, producer_mode=explicit).
	runs, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		Limit:       20,
	})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	var unitRun, mirrorRun *storage.WorkflowRunRecord
	for i := range runs {
		switch runs[i].WorkflowID {
		case "payment/unit":
			unitRun = &runs[i]
		case "payment/mirror-ci":
			mirrorRun = &runs[i]
		}
	}
	if unitRun == nil || mirrorRun == nil {
		t.Fatalf("expected both payment/unit and payment/mirror-ci runs, got %+v", runs)
	}

	// Complete payment/unit via runner claim + FinishRunAndPromoteStaged + OnRunFinalized.
	claimedUnit, _, err := mem.Workflows.ClaimRunnerRun(aliceCtx, unitRun.ID, "runner_1", "sess_1", "lease_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun(unit): %v", err)
	}
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(aliceCtx, claimedUnit.ID, claimedUnit.ExecutionEpoch, "success", "", nil); err != nil {
		t.Fatalf("FinishRun(unit): %v", err)
	}
	doneUnit, err := mem.Workflows.GetRun(aliceCtx, unitRun.ID)
	if err != nil {
		t.Fatalf("GetRun(unit): %v", err)
	}
	engine.OnRunFinalized(aliceCtx, doneUnit)

	// Complete payment/mirror-ci via StartRun + explicit ReportCheck + FinishRun.
	started, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         mirrorRun.ID,
		DispatcherKey: "reqset-gen-secret",
	})
	if err != nil {
		t.Fatalf("StartRun(mirror-ci): %v", err)
	}
	if _, err := handlers.WorkflowRun.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken: started.GetRunToken(),
		CheckKey: "mirror-ci",
		Status:   "passed",
		Summary:  "all mirror jobs passed",
	}); err != nil {
		t.Fatalf("ReportCheck(mirror-ci): %v", err)
	}
	if _, err := handlers.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   started.GetRunToken(),
		Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun(mirror-ci): %v", err)
	}

	// Both required checks MUST be passed on the active RequirementSet and the subject MUST be ready.
	checksResp, err := handlers.Check.ListChecks(aliceCtx, &corev1.ListChecksRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  psID,
	})
	if err != nil {
		t.Fatalf("ListChecks: %v", err)
	}
	if int(checksResp.GetEvaluationGeneration()) != initGen {
		t.Fatalf("ListChecks evaluation_generation = %d, want %d", checksResp.GetEvaluationGeneration(), initGen)
	}
	statuses := map[string]string{}
	for _, chk := range checksResp.GetChecks() {
		statuses[chk.GetCheckKey()] = chk.GetStatus()
	}
	if statuses["payment/unit"] != "passed" || statuses["payment/mirror-ci"] != "passed" {
		t.Fatalf("check statuses = %+v, want both passed", statuses)
	}
	ready, failing, pending, err := mem.Workflows.EvaluateSubjectReadiness(aliceCtx, subj3.ID, subj3.ActiveGeneration, baseCommit)
	if err != nil || !ready || len(failing) != 0 || len(pending) != 0 {
		t.Fatalf("EvaluateSubjectReadiness = (ready=%v, failing=%v, pending=%v, err=%v), want ready=true", ready, failing, pending, err)
	}

	// 4. Advance main with a changed workflow definition for payment/unit (while payment/mirror-ci is unchanged).
	newHead := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": `version: 2
defaults:
  runs_on: pool
  container:
    image: golang:1.24
checks:
  unit:
    paths: ["**/*.go"]
    run: "go test -race ./..."
`,
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, newHead)
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_gen_4",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       newHead,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(after policy change): %v", err)
	}
	subj4, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset after policy change: %v", err)
	}
	if subj4.ActiveGeneration != initGen+1 || subj4.ActiveRequirementSetID == subj1.ActiveRequirementSetID {
		t.Fatalf("policy change should advance to gen %d: gen=%d rset=%q (prev=%q)", initGen+1, subj4.ActiveGeneration, subj4.ActiveRequirementSetID, subj1.ActiveRequirementSetID)
	}

	// A stale Gen-1 invocation for payment/unit (whose revision changed) MUST NOT target Gen 2,
	// whereas payment/mirror-ci (whose revision digest is unchanged) MAY still resolve to Gen 2.
	oldUnitInv, err := mem.Workflows.GetInvocation(aliceCtx, unitRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(oldUnit): %v", err)
	}
	if got := engine.resolveCheckTargetRequirementSetID(aliceCtx, *unitRun, oldUnitInv, "payment/unit"); got != subj1.ActiveRequirementSetID {
		t.Fatalf("changed workflow Gen-1 run resolved to %q, must stay pinned to Gen-1 %q", got, subj1.ActiveRequirementSetID)
	}
	oldMirrorInv, err := mem.Workflows.GetInvocation(aliceCtx, mirrorRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(oldMirror): %v", err)
	}
	if got := engine.resolveCheckTargetRequirementSetID(aliceCtx, *mirrorRun, oldMirrorInv, "payment/mirror-ci"); got != subj4.ActiveRequirementSetID {
		t.Fatalf("unchanged workflow Gen-1 run resolved to %q, want active Gen-2 %q", got, subj4.ActiveRequirementSetID)
	}

	// And enqueueWorkflow MUST have created a brand-new Gen-2 invocation for payment/unit (not reused Gen 1's).
	runsAfter, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		Limit:       20,
	})
	if err != nil {
		t.Fatalf("ListRuns after policy change: %v", err)
	}
	foundGen2Unit := false
	for _, r := range runsAfter {
		if r.WorkflowID == "payment/unit" && r.ID != unitRun.ID {
			inv, ierr := mem.Workflows.GetInvocation(aliceCtx, r.InvocationID)
			if ierr == nil && inv.RequirementSetID == subj4.ActiveRequirementSetID {
				foundGen2Unit = true
				break
			}
		}
	}
	if !foundGen2Unit {
		t.Fatalf("expected new payment/unit invocation bound to Gen-2 %q after policy change; runs=%+v", subj4.ActiveRequirementSetID, runsAfter)
	}
}
