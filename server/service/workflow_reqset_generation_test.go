package service

import (
	"context"
	"encoding/json"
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

// TestWorkflowRequirementSetUsesTemplateExplicitCheckAcrossGenerations verifies
// that a uses: template workflow with producer_mode=explicit records the same
// expanded ProducerRevisionDigest on CheckRequirementRecord and WorkflowInvocationRecord,
// projects explicit ReportCheck verdicts cleanly across unrelated main-head
// generation advances, carries over passed evidence when template content is
// unchanged, and invalidates cleanly when the template script changes.
func TestWorkflowRequirementSetUsesTemplateExplicitCheckAcrossGenerations(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "reqset-tpl-secret")
	mem.AddAccountRole("user_alice", "acme", "owner")

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/templates/github-actions-ci.yaml": `version: 2
kind: template
description: Wait for GitHub Actions checks
inputs:
  check_name:
    type: string
    required: true
  poll_interval_seconds:
    type: string
    default: "15"
runs_on: hosted
worker:
  entry: index.js
`,
		"/acme/payment/templates/index.js": "export default { async onEvent() { return 'v1'; } };\n",
		"/acme/payment/.gitslice/workflows/github-ci.yaml": `version: 2
on:
  changeset.mirrored:
    mirror_required: true
    paths: ["**/*.go"]
checks:
  github-ci:
    required: true
    from: explicit
uses: //acme/payment/templates/github-actions-ci
with:
  check_name: github-ci
`,
		"/acme/payment/app.go":         "package payment\nconst V = 1\n",
		"/acme/payment/docs/readme.md": "v1\n",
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
		Title:          "uses template explicit check regression",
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
	entities := storage.EventEntities{Changeset: cs, Slice: sliceObj}

	// 1. changeset.updated evaluates requirements (payment/github-ci is required, not yet launched).
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_tpl_1",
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
		t.Fatalf("GetValidationSubjectByPatchset: %v", err)
	}
	_, reqs1, err := mem.Workflows.GetRequirementSet(aliceCtx, subj1.ActiveRequirementSetID)
	if err != nil || len(reqs1) != 1 {
		t.Fatalf("GetRequirementSet(gen1) = (%+v, %v), want 1 requirement", reqs1, err)
	}

	// 2. changeset.mirrored launches payment/github-ci on the same RequirementSet.
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_tpl_2",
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
	runs, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%+v, %v), want 1 run", runs, err)
	}
	ghRun := runs[0]
	if ghRun.TemplateID != "//acme/payment/templates/github-actions-ci" {
		t.Fatalf("ghRun.TemplateID = %q, want //acme/payment/templates/github-actions-ci", ghRun.TemplateID)
	}
	var gotInputs map[string]string
	if err := json.Unmarshal([]byte(ghRun.InputsJSON), &gotInputs); err != nil {
		t.Fatalf("unmarshal ghRun.InputsJSON (%q): %v", ghRun.InputsJSON, err)
	}
	if gotInputs["check_name"] != "github-ci" || gotInputs["poll_interval_seconds"] != "15" {
		t.Fatalf("merged template inputs = %+v, want check_name=github-ci and poll_interval_seconds=15", gotInputs)
	}
	ghInv, err := mem.Workflows.GetInvocation(aliceCtx, ghRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation: %v", err)
	}
	if ghInv.RevisionDigest != reqs1[0].ProducerRevisionDigest {
		t.Fatalf("uses: template revision digest mismatch: inv=%q req=%q", ghInv.RevisionDigest, reqs1[0].ProducerRevisionDigest)
	}

	// Start the hosted run while on the initial generation.
	started, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         ghRun.ID,
		DispatcherKey: "reqset-tpl-secret",
	})
	if err != nil {
		t.Fatalf("StartRun(github-ci): %v", err)
	}

	// 3. An unrelated commit lands on main while payment/github-ci is in flight,
	// advancing PolicyCommitID and creating the next RequirementSet generation.
	unrelatedHead := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/docs/readme.md": "v2 unrelated main commit\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, unrelatedHead)
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_tpl_3",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       unrelatedHead,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(unrelated head): %v", err)
	}
	subj2, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(gen2): %v", err)
	}
	if subj2.ActiveGeneration != subj1.ActiveGeneration+1 {
		t.Fatalf("expected generation bump on new PolicyCommitID: got %d, want %d", subj2.ActiveGeneration, subj1.ActiveGeneration+1)
	}
	_, reqs2, err := mem.Workflows.GetRequirementSet(aliceCtx, subj2.ActiveRequirementSetID)
	if err != nil || len(reqs2) != 1 {
		t.Fatalf("GetRequirementSet(gen2) = (%+v, %v)", reqs2, err)
	}
	if reqs2[0].ProducerRevisionDigest != ghInv.RevisionDigest {
		t.Fatalf("unrelated main commit churned uses: ProducerRevisionDigest: gen2=%q inv=%q", reqs2[0].ProducerRevisionDigest, ghInv.RevisionDigest)
	}

	// In-flight run reports explicit check passed and finishes -> MUST land on active Gen 2!
	if _, err := handlers.WorkflowRun.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken: started.GetRunToken(),
		CheckKey: "github-ci",
		Status:   "passed",
		Summary:  "6/6 GitHub Actions jobs passed",
	}); err != nil {
		t.Fatalf("ReportCheck(github-ci) across generation advance: %v", err)
	}
	if _, err := handlers.WorkflowRun.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   started.GetRunToken(),
		Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun(github-ci): %v", err)
	}

	checks2, err := handlers.Check.ListChecks(aliceCtx, &corev1.ListChecksRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  psID,
	})
	if err != nil {
		t.Fatalf("ListChecks(gen2): %v", err)
	}
	if len(checks2.GetChecks()) != 1 || checks2.GetChecks()[0].GetStatus() != "passed" {
		t.Fatalf("checks after explicit ReportCheck on gen2 = %+v, want payment/github-ci=passed", checks2.GetChecks())
	}
	ready, failing, pending, err := mem.Workflows.EvaluateSubjectReadiness(aliceCtx, subj2.ID, subj2.ActiveGeneration, unrelatedHead)
	if err != nil || !ready || len(failing) != 0 || len(pending) != 0 {
		t.Fatalf("EvaluateSubjectReadiness(gen2) = (ready=%v, failing=%v, pending=%v, err=%v), want ready=true", ready, failing, pending, err)
	}

	// 4. Another unrelated main commit advances to Gen 3 -> prior passed evidence
	// from Gen 2 MUST carry over automatically because expanded ProducerRevisionDigest matches!
	unrelatedHead2 := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/docs/readme.md": "v3 unrelated main commit\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, unrelatedHead2)
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_tpl_4",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       unrelatedHead2,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(unrelated head 2): %v", err)
	}
	subj3, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(gen3): %v", err)
	}
	ready3, failing3, pending3, err := mem.Workflows.EvaluateSubjectReadiness(aliceCtx, subj3.ID, subj3.ActiveGeneration, unrelatedHead2)
	if err != nil || !ready3 || len(failing3) != 0 || len(pending3) != 0 {
		t.Fatalf("EvaluateSubjectReadiness(gen3 carryover) = (ready=%v, failing=%v, pending=%v, err=%v), want ready=true", ready3, failing3, pending3, err)
	}

	// 5. Modifying the template script on main MUST change ProducerRevisionDigest,
	// invalidate the old verdict, and refuse to project the stale Gen-1 run onto Gen 4.
	tplChangedHead := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/templates/index.js": "export default { async onEvent() { return 'v2-changed'; } };\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, tplChangedHead)
	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_tpl_5",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceID,
		ChangesetID:    cs.GetId(),
		PatchsetID:     psID,
		CommitID:       tplChangedHead,
		TargetRef:      storage.DefaultTargetRef,
	}, entities, nil); err != nil {
		t.Fatalf("FanOut(template changed): %v", err)
	}
	subj4, err := mem.Workflows.GetValidationSubjectByPatchset(aliceCtx, cs.GetId(), psID)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(gen4): %v", err)
	}
	if got := engine.resolveCheckTargetRequirementSetID(aliceCtx, ghRun, ghInv, "payment/github-ci"); got != ghInv.RequirementSetID {
		t.Fatalf("stale run after template script change resolved to %q, must stay pinned to %q", got, ghInv.RequirementSetID)
	}
	ready4, _, pending4, err := mem.Workflows.EvaluateSubjectReadiness(aliceCtx, subj4.ID, subj4.ActiveGeneration, tplChangedHead)
	if err != nil || ready4 || len(pending4) != 1 || pending4[0] != "payment/github-ci" {
		t.Fatalf("EvaluateSubjectReadiness(gen4 after template change) = (ready=%v, pending=%v, err=%v), want ready=false pending=[payment/github-ci]", ready4, pending4, err)
	}
}

func TestBuildWorkflowInvocationKeyFitsVARCHAR128(t *testing.T) {
	subj := "vsub_8a3ee3b9c36327c052adedbe56f54163"
	rset := "rset_b26604e84d99dc0958b02f4c0cd8b3c8"
	longWF := "workers/workflow-dispatch/test-exec"
	k := buildWorkflowInvocationKey("gitslice", longWF, "wev_1234567890abcdef1234567890abcdef", subj, rset, false)
	if len(k) > 128 {
		t.Fatalf("invocation_key len = %d > 128: %q", len(k), k)
	}
	if k != "subj:"+subj+":rset:"+rset {
		t.Fatalf("unexpected invocation_key = %q", k)
	}
	// Preview / non-subject events also stay <= 128 chars.
	previewKey := buildWorkflowInvocationKey("gitslice", longWF, "wev_1234567890abcdef1234567890abcdef", subj, rset, true)
	if len(previewKey) > 128 || previewKey != "ev:wev_1234567890abcdef1234567890abcdef:subj:"+subj {
		t.Fatalf("unexpected preview invocation_key (len=%d): %q", len(previewKey), previewKey)
	}
	// Very long synthetic IDs still stay <= 128 via deterministic sha256 fallback.
	huge := buildWorkflowInvocationKey("gitslice", longWF, "wev_"+string(make([]byte, 100)), "vsub_"+string(make([]byte, 100)), "rset_"+string(make([]byte, 100)), false)
	if len(huge) > 128 {
		t.Fatalf("huge invocation_key len = %d > 128: %q", len(huge), huge)
	}
}
