package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

func TestWorkflowV2StorePostgres(t *testing.T) {
	ctx, db, _ := newPostgresTestStoreWithObjects(t)
	runWorkflowV2StoreSuite(t, ctx, db)
}

func TestMySQLWorkflowV2Store(t *testing.T) {
	ctx, db, _ := newMySQLTestDB(t)
	runWorkflowV2StoreSuite(t, ctx, db)
}

func runWorkflowV2StoreSuite(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	st := db.WorkflowsV2()

	// Seed two runners for claim/contention tests.
	for _, rid := range []string{"runner_a", "runner_b"} {
		if _, err := db.SQLDB().ExecContext(ctx,
			`insert into runners(id, subject_id, account, name, runtime, version, status, metadata_json, runner_labels_json)
			 values ($1, 'sub_1', 'acme', $1, 'runner', '1.0.0', 'online', '{}', '[]')`,
			rid,
		); err != nil {
			t.Fatalf("seed runner %s: %v", rid, err)
		}
	}

	// 1. Immutable revision + deduplicated webhook event + deduplicated invocation.
	rev := storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:rev_test_1",
		AccountID:        "acme",
		WorkflowID:       "backend/ci",
		CompiledSpecJSON: `{"id":"backend/ci"}`,
		AuthorityDigest:  "sha256:auth_1",
	}
	if err := st.PutRevision(ctx, rev); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	ev1ID, dup1, err := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_1", AccountID: "acme", Kind: "webhook",
	}, "backend/ci", "webhook", "hdr:abc123", 24*time.Hour)
	if err != nil || dup1 || ev1ID != "ev_1" {
		t.Fatalf("first event ingest: id=%q dup=%v err=%v", ev1ID, dup1, err)
	}
	ev2ID, dup2, err := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_2", AccountID: "acme", Kind: "webhook",
	}, "backend/ci", "webhook", "hdr:abc123", 24*time.Hour)
	if err != nil || !dup2 || ev2ID != "ev_1" {
		t.Fatalf("duplicate webhook must resolve to ev_1: id=%q dup=%v err=%v", ev2ID, dup2, err)
	}

	inv, created, err := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_1", AccountID: "acme", WorkflowID: "backend/ci", EventID: ev1ID,
		RevisionDigest: rev.RevisionDigest, MaxAttempts: 3,
	})
	if err != nil || !created || inv.ID != "inv_1" {
		t.Fatalf("CreateOrGetInvocation: %+v created=%v err=%v", inv, created, err)
	}
	invDup, createdDup, err := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_dup", AccountID: "acme", WorkflowID: "backend/ci", EventID: ev2ID,
		RevisionDigest: rev.RevisionDigest, MaxAttempts: 3,
	})
	if err != nil || createdDup || invDup.ID != "inv_1" {
		t.Fatalf("duplicate invocation must return inv_1: %+v created=%v err=%v", invDup, createdDup, err)
	}

	// 2. Simultaneous runner claim contention (8 racers -> exactly 1 winner) + mutually exclusive StartHostedRun.
	if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_claim_1", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: "inv_1",
		ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	// Hosted StartRun must reject execution_target='runner' (mutually exclusive transitions).
	if _, _, err := st.StartHostedRun(ctx, "run_claim_1", "lease_bad", 0, time.Minute); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("StartHostedRun must reject runner target, got %v", err)
	}

	var winners int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runnerID := "runner_a"
			if idx%2 == 1 {
				runnerID = "runner_b"
			}
			_, _, cerr := st.ClaimRunnerRun(ctx, "run_claim_1", runnerID, fmt.Sprintf("sess_%d", idx), fmt.Sprintf("lease_%d", idx), 0, 15*time.Second, 90*time.Second)
			if cerr == nil {
				atomic.AddInt32(&winners, 1)
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("expected exactly 1 simultaneous claim winner, got %d", winners)
	}
	if err := st.AckDispatch(ctx, "run_claim_1", 1); err != nil {
		t.Fatalf("AckDispatch: %v", err)
	}
	if err := st.VerifyActiveRunAccess(ctx, "run_claim_1", 1); err != nil {
		t.Fatalf("VerifyActiveRunAccess active epoch=1: %v", err)
	}
	if err := st.VerifyActiveRunAccess(ctx, "run_claim_1", 0); !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch for epoch 0, got %v", err)
	}

	// 3. Staged-until-settled SCIP: failed run discards staged SCIP, fenced success promotes it (H28).
	if err := st.StageCodeIntel(ctx, storage.StagedCodeIntelRecord{
		ID: "scip_fail", RunID: "run_claim_1", ExecutionEpoch: 1,
		SliceID: "slice_1", CommitID: "sha256:c1", ObjectKey: "obj/fail.scip",
	}); err != nil {
		t.Fatalf("StageCodeIntel: %v", err)
	}
	exitOne := 1
	promotedFail, err := st.FinishRunAndPromoteStaged(ctx, "run_claim_1", 1, "failure", "exit_nonzero", &exitOne)
	if err != nil || len(promotedFail) != 0 {
		t.Fatalf("failed run must not promote SCIP: promoted=%+v err=%v", promotedFail, err)
	}

	// Replace root run & test hosted StartRun + callback lease release/reacquire + SCIP promotion.
	if _, err := st.ReplaceRootRun(ctx, "inv_1", "run_claim_1", storage.WorkflowRunRecord{
		ID: "run_hosted_2", AccountID: "acme", WorkflowID: "backend/ci",
		ExecutionTarget: "hosted", TrustClass: "hosted",
	}, false); err != nil {
		t.Fatalf("ReplaceRootRun: %v", err)
	}
	if _, _, err := st.StartHostedRun(ctx, "run_hosted_2", "lease_h2", 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun: %v", err)
	}
	if err := st.ReleaseLeaseForCallback(ctx, "run_hosted_2", 1, time.Now().UTC().Add(5*time.Minute)); err != nil {
		t.Fatalf("ReleaseLeaseForCallback: %v", err)
	}
	// While released, ordinary active-run access must be rejected!
	if err := st.VerifyActiveRunAccess(ctx, "run_hosted_2", 1); !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("expected ErrStaleEpoch while callback lease is released, got %v", err)
	}
	// StartCallback atomically reacquires lease with epoch=2.
	cbRun, _, err := st.StartCallback(ctx, "run_hosted_2", "lease_h2_cb", 0, time.Minute)
	if err != nil || cbRun.ExecutionEpoch != 2 {
		t.Fatalf("StartCallback: run=%+v err=%v", cbRun, err)
	}
	if err := st.StageCodeIntel(ctx, storage.StagedCodeIntelRecord{
		ID: "scip_ok", RunID: "run_hosted_2", ExecutionEpoch: 2,
		SliceID: "slice_1", CommitID: "sha256:c1", ObjectKey: "obj/ok.scip",
	}); err != nil {
		t.Fatalf("StageCodeIntel ok: %v", err)
	}
	exitZero := 0
	promotedOK, err := st.FinishRunAndPromoteStaged(ctx, "run_hosted_2", 2, "success", "none", &exitZero)
	if err != nil || len(promotedOK) != 1 || promotedOK[0].ID != "scip_ok" {
		t.Fatalf("fenced success must promote SCIP: promoted=%+v err=%v", promotedOK, err)
	}

	// 4. Pipeline child step retry (preserves root current_run_id) + root replacement retires queued children (C5, H12).
	evPipeID, _, err := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_pipe", AccountID: "acme", Kind: "changeset.created",
	}, "backend/ci", "event", "", 0)
	if err != nil {
		t.Fatalf("IngestDeduplicatedEvent pipe: %v", err)
	}
	if _, _, err := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_pipe", AccountID: "acme", WorkflowID: "backend/ci", EventID: evPipeID,
		RevisionDigest: rev.RevisionDigest, MaxAttempts: 4,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation pipe: %v", err)
	}
	if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_pipe_1", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: "inv_pipe",
		Phase: "waiting", WaitingReason: "pipeline_children", ExecutionTarget: "server", TrustClass: "hosted",
	}); err != nil {
		t.Fatalf("CreateRootRun pipe: %v", err)
	}
	if err := st.CreateChildRun(ctx, "run_pipe_1", storage.WorkflowRunRecord{
		ID: "run_step_lint_1", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: "inv_pipe",
		StepKey: "lint", StepIndex: 1, ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateChildRun: %v", err)
	}
	// Retry child step -> preserves inv_pipe.current_run_id == run_pipe_1!
	retryChild, err := st.RetryChildStep(ctx, "inv_pipe", "run_pipe_1", "run_step_lint_1", storage.WorkflowRunRecord{
		ID: "run_step_lint_2", AccountID: "acme", WorkflowID: "backend/ci",
		StepKey: "lint", StepIndex: 1, ExecutionTarget: "runner", TrustClass: "pool",
	}, 2)
	if err != nil || retryChild.Attempt != 2 {
		t.Fatalf("RetryChildStep: %+v err=%v", retryChild, err)
	}
	// Root replacement must retire queued child run_step_lint_2 so it can NEVER be claimed!
	if _, err := st.ReplaceRootRun(ctx, "inv_pipe", "run_pipe_1", storage.WorkflowRunRecord{
		ID: "run_pipe_2", AccountID: "acme", WorkflowID: "backend/ci",
		ExecutionTarget: "server", TrustClass: "hosted",
	}, true); err != nil {
		t.Fatalf("ReplaceRootRun pipe: %v", err)
	}
	if _, _, err := st.ClaimRunnerRun(ctx, "run_step_lint_2", "runner_a", "s1", "l1", 0, 15*time.Second, 90*time.Second); err == nil {
		t.Fatalf("queued child of superseded root MUST NOT be claimable")
	}

	// 5. Slice grant authority_digest pinning & instant revocation cuts off active runs (C9).
	if err := st.GrantSliceBinding(ctx, storage.WorkflowSliceGrantRecord{
		AccountID: "acme", WorkflowID: "backend/ci", TargetSliceID: "slice_cross",
		TargetSliceVersion: 3, CheckoutScopeHash: "scope_abc", AuthorityDigest: "sha256:auth_1",
		DefiningFolder: "/acme/ops", ApprovedBySubjectID: "admin_1",
	}); err != nil {
		t.Fatalf("GrantSliceBinding: %v", err)
	}
	evGrantID, _, _ := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "ev_grant", AccountID: "acme", Kind: "manual",
	}, "backend/ci", "event", "", 0)
	_, _, _ = st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_grant", AccountID: "acme", WorkflowID: "backend/ci", EventID: evGrantID,
		RevisionDigest: rev.RevisionDigest, MaxAttempts: 1,
	})
	if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_grant_1", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: "inv_grant",
		ExecutionTarget: "runner", TrustClass: "self_hosted",
		TargetSliceID: "slice_cross", TargetSliceVersion: 3, CheckoutScopeHash: "scope_abc", AuthorityDigest: "sha256:auth_1",
	}); err != nil {
		t.Fatalf("CreateRootRun grant: %v", err)
	}
	if _, _, err := st.ClaimRunnerRun(ctx, "run_grant_1", "runner_a", "sg", "lg", 0, 15*time.Second, 90*time.Second); err != nil {
		t.Fatalf("ClaimRunnerRun grant: %v", err)
	}
	revoked, err := st.RevokeSliceBinding(ctx, "acme", "backend/ci", "slice_cross", 3, "scope_abc", "sha256:auth_1")
	if err != nil || len(revoked) != 1 || revoked[0] != "run_grant_1" {
		t.Fatalf("RevokeSliceBinding: revoked=%v err=%v", revoked, err)
	}
	if err := st.VerifyActiveRunAccess(ctx, "run_grant_1", 1); err == nil {
		t.Fatalf("revoked slice grant must immediately fail VerifyActiveRunAccess")
	}

	// 6. PK-fenced scheduler alarm claims + post-GC delayed writer abort (H26).
	// Fence pending_seq 10 as aborted -> writer attempting to commit with pending_seq=10 fails with ErrFenceAborted!
	if err := st.FenceExpiredPendingSeqs(ctx, []int64{10}); err != nil {
		t.Fatalf("FenceExpiredPendingSeqs: %v", err)
	}
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "deploy", "inv_1", time.Minute, 10); !errors.Is(err, storage.ErrFenceAborted) {
		t.Fatalf("expected ErrFenceAborted for fenced pending_seq=10, got %v", err)
	}
	// Advance watermark GC past pending_seq 10 (simulating 24h GC pruning row 10) -> delayed writer with seq=10 STILL aborts!
	pruned, deleted, err := st.GCAlarmClaims(ctx, 20, time.Now().UTC().Add(time.Hour))
	if err != nil || pruned < 10 || deleted < 1 {
		t.Fatalf("GCAlarmClaims: pruned=%d deleted=%d err=%v", pruned, deleted, err)
	}
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "deploy", "inv_1", time.Minute, 10); !errors.Is(err, storage.ErrFenceAborted) {
		t.Fatalf("expected ErrFenceAborted for post-GC delayed writer pending_seq=10, got %v", err)
	}
	// Fresh pending_seq=25 (> pruned_through_seq) succeeds!
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "deploy", "inv_1", time.Minute, 25); err != nil {
		t.Fatalf("AcquireConcurrency seq=25: %v", err)
	}
	// Isolated untrusted namespace does NOT collide with trusted namespace (H14)!
	if err := st.AcquireConcurrency(ctx, "untrusted:cs_99", "acme", "deploy", "inv_1", time.Minute, 26); err != nil {
		t.Fatalf("untrusted concurrency namespace must be isolated from trusted: %v", err)
	}

	// 7. ValidationSubject + immutable CheckRequirementSet + requirement-set-bound CheckVerdict + ownership + override + H16 skipped!
	subj, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
		ID: "subj_ps_1", AccountID: "acme", SliceID: "slice_1", SubjectKind: "patchset",
		SubjectKey: "ps:cs_1:ps_1", ChangesetID: "cs_1", PatchsetID: "ps_1",
		BaseCommitID: "sha256:base1", ResultTreeID: "sha256:tree1",
	})
	if err != nil {
		t.Fatalf("CreateOrGetValidationSubject: %v", err)
	}
	// Speculative batch subject coexists cleanly without colliding with patchset subject (C7).
	if _, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
		ID: "subj_batch_1", AccountID: "acme", SliceID: "slice_1", SubjectKind: "speculative_batch",
		SubjectKey: "batch:slice_1:b1:1", BatchID: "b1", BatchGeneration: 1,
		OrderedPatchsetsHash: "sha256:ord1", OrderedPatchsetsJSON: `["ps_1"]`,
		BaseCommitID: "sha256:base1", ResultTreeID: "sha256:tree_combined",
	}); err != nil {
		t.Fatalf("CreateOrGetValidationSubject batch: %v", err)
	}

	if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
		ID: "reqset_1", SubjectID: subj.ID, PolicyCommitID: "sha256:pol1", PolicyDigest: "sha256:pd1",
		EvaluationGeneration: 1, EvaluationStatus: "ok",
	}, []storage.CheckRequirementRecord{
		{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		{CheckKey: "frontend/test", ProducerWorkflowID: "frontend/ci", ProducerMode: "workflow", Required: true, Applicability: "not_applicable", ApplicabilityReason: "paths did not match"},
	}); err != nil {
		t.Fatalf("CreateRequirementSet gen 1: %v", err)
	}

	// user_attestation MUST reject run_id != "" (C8).
	if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID: "ev_bad_local", SubjectID: subj.ID, RequirementSetID: "reqset_1", CheckKey: "backend/test",
		EvidenceKind: "user_attestation", ReportedStatus: "passed", RunID: "run_hosted_2",
	}, false); !errors.Is(err, storage.ErrOwnershipMismatch) {
		t.Fatalf("user_attestation with run_id must fail ErrOwnershipMismatch, got %v", err)
	}

	// Execution-level 'skipped' NEVER satisfies an applicable required check (H16)!
	if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID: "ev_skip", SubjectID: subj.ID, RequirementSetID: "reqset_1", CheckKey: "backend/test",
		EvidenceKind: "external_attestation", ReportedStatus: "skipped",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidence skipped: %v", err)
	}
	ready, failing, _, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:pol1")
	if err != nil || ready || len(failing) != 1 || failing[0] != "backend/test" {
		t.Fatalf("execution skipped must fail required gate: ready=%v failing=%v err=%v", ready, failing, err)
	}

	// Admin override satisfies gate while preserving underlying ActiveEvidenceID (H2).
	vOvr, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID: "ev_ovr", SubjectID: subj.ID, RequirementSetID: "reqset_1", CheckKey: "backend/test",
		EvidenceKind: "administrative_override", ReportedStatus: "passed", ActorSubjectID: "admin_1", OverrideReason: "emergency",
	}, true)
	if err != nil || vOvr.ActiveEvidenceID != "ev_skip" || vOvr.OverrideEvidenceID != "ev_ovr" {
		t.Fatalf("override must preserve ActiveEvidenceID: %+v err=%v", vOvr, err)
	}
	ready, failing, pending, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:pol1")
	if err != nil || !ready || len(failing) != 0 || len(pending) != 0 {
		t.Fatalf("expected subject ready after override + not_applicable: ready=%v failing=%v pending=%v err=%v", ready, failing, pending, err)
	}

	// Policy re-evaluation into generation 2 MUST NOT inherit generation 1's verdict (C3)!
	if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
		ID: "reqset_2", SubjectID: subj.ID, PolicyCommitID: "sha256:pol2", PolicyDigest: "sha256:pd2",
		EvaluationGeneration: 2, EvaluationStatus: "ok",
	}, []storage.CheckRequirementRecord{
		{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
	}); err != nil {
		t.Fatalf("CreateRequirementSet gen 2: %v", err)
	}
	ready2, _, pending2, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 2, "sha256:pol2")
	if err != nil || ready2 || len(pending2) != 1 || pending2[0] != "backend/test" {
		t.Fatalf("generation 2 must NOT inherit gen 1 passing verdict: ready=%v pending=%v err=%v", ready2, pending2, err)
	}

	// 8. End-to-end AlarmCoordinator <-> HandleServerTick <-> real DB test (all Codex Pass 6-9 interleavings on PG/MySQL/TiDB).
	simNow := time.Now().UTC()
	coord := workflows.NewAlarmCoordinator(func() time.Time { return simNow })
	coord.SeedNextPendingSeq(100)
	// Active writer with fresh seq > pruned_through_seq commits cleanly before hold expiry.
	seqOK, _ := coord.PreArm(simNow.Add(60*time.Second), 20*time.Second)
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "ok-prearm-test", "inv_1", time.Minute, seqOK); err != nil {
		t.Fatalf("fresh pre-armed seq=%d must commit cleanly: %v", seqOK, err)
	}
	coord.Resolve(seqOK, true, simNow.Add(60*time.Second))
	// Pre-arm seqStall; stall writer past 20s hold -> tick fences seqStall as aborted AND runs GC -> delayed writer MUST abort!
	seqStall, _ := coord.PreArm(simNow.Add(60*time.Second), 20*time.Second)
	simNow = simNow.Add(30 * time.Second)
	obsGen, tickReq := coord.SnapshotForTick()
	tickResp, err := workflows.HandleServerTick(ctx, st, tickReq, true, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("HandleServerTick: %v", err)
	}
	coord.ReconcileAfterTick(obsGen, tickResp)
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "post-gc-test", "inv_1", time.Minute, seqStall); !errors.Is(err, storage.ErrFenceAborted) {
		t.Fatalf("delayed writer resuming after HandleServerTick fence+GC must abort with ErrFenceAborted, got %v", err)
	}

	// 9. Verify 71-char sha256: checkout_scope_hash/authority_digest columns, SetRunnerStatus, and SetRunFailureDetails on real SQL.
	fullScopeHash := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fullAuthDigest := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	if err := st.GrantSliceBinding(ctx, storage.WorkflowSliceGrantRecord{
		AccountID:           "acme",
		WorkflowID:          "backend/ci",
		TargetSliceID:       "sl_1",
		TargetSliceVersion:  1,
		CheckoutScopeHash:   fullScopeHash,
		AuthorityDigest:     fullAuthDigest,
		DefiningFolder:      "/acme/backend",
		ApprovedBySubjectID: "usr_admin",
	}); err != nil {
		t.Fatalf("GrantSliceBinding with 71-char sha256 digests: %v", err)
	}
	if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:                "run_scope_71",
		AccountID:         "acme",
		WorkflowID:        "backend/ci",
		InvocationID:      "inv_1",
		ParentScopeID:     "root",
		RootRunID:         "run_scope_71",
		ScopeKey:          "scope71",
		IsRoot:            true,
		Attempt:           9,
		ExecutionEpoch:    1,
		Phase:             "queued",
		WaitingReason:     "none",
		Conclusion:        "none",
		Reason:            "none",
		ExecutionTarget:   "runner",
		TrustClass:        "pool",
		CheckoutScopeHash: fullScopeHash,
		AuthorityDigest:   fullAuthDigest,
	}); err != nil {
		t.Fatalf("CreateRootRun with 71-char sha256 digests: %v", err)
	}
	if err := st.SetRunFailureDetails(ctx, "run_scope_71", 1, "boom", 500, `{"ms":12}`); err != nil {
		t.Fatalf("SetRunFailureDetails: %v", err)
	}
	regRunner, err := db.Runners().RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "usr_runner",
		Account:   "acme",
		Name:      "sql-status-runner",
		Runtime:   "workflow",
		Version:   "v0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if err := db.Runners().SetRunnerStatus(ctx, regRunner.GetId(), "online"); err != nil {
		t.Fatalf("SetRunnerStatus(online): %v", err)
	}
	if err := db.Runners().SetRunnerStatus(ctx, regRunner.GetId(), "offline"); err != nil {
		t.Fatalf("SetRunnerStatus(offline): %v", err)
	}

	// 10. Direct workflow events (manual/schedule/webhook) inserted via IngestDeduplicatedEvent
	// MUST be marked fanned_out_at so EventStore.ClaimEvents never broadcasts them to all workflows.
	if _, _, err := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID:             "wev_manual_isolated",
		AccountID:      "acme",
		Kind:           "manual",
		RootEventID:    "wev_manual_isolated",
		TrustLevel:     "trusted",
		ActorSubjectID: "usr_admin",
		PayloadJSON:    "{}",
	}, "backend/ci", "manual", "manual:wev_manual_isolated", time.Hour); err != nil {
		t.Fatalf("IngestDeduplicatedEvent(manual): %v", err)
	}
	claimedEvs, err := db.Events().ClaimEvents(ctx, 50, time.Minute)
	if err != nil {
		t.Fatalf("ClaimEvents: %v", err)
	}
	for _, ev := range claimedEvs {
		if ev.ID == "wev_manual_isolated" {
			t.Fatalf("manual workflow event must not be claimable for broadcast fan-out")
		}
	}

	// 11. MaxSchedulerAlarmSeq lets a restarted AlarmCoordinator resume strictly above persisted
	// scheduler_watermarks / scheduler_alarm_claims without hitting ErrFenceAborted.
	maxSeq, err := st.MaxSchedulerAlarmSeq(ctx)
	if err != nil || maxSeq <= 0 {
		t.Fatalf("MaxSchedulerAlarmSeq = (%d, %v), want > 0", maxSeq, err)
	}
	restarted := workflows.NewAlarmCoordinator(nil)
	restarted.SeedNextPendingSeq(maxSeq)
	freshSeq, _ := restarted.PreArm(time.Now().UTC().Add(time.Minute), 20*time.Second)
	if freshSeq <= maxSeq {
		t.Fatalf("restarted AlarmCoordinator seq=%d must exceed floor=%d", freshSeq, maxSeq)
	}
	if err := st.AcquireConcurrency(ctx, "trusted", "acme", "post-restart-seq-test", "inv_1", time.Minute, freshSeq); err != nil {
		t.Fatalf("post-restart seeded seq=%d failed AcquireConcurrency: %v", freshSeq, err)
	}

	// 12. Batch read helpers used by WorkflowService.ListRuns (invocations, outputs, child runs).
	invBatch, err := st.GetInvocationsByIDs(ctx, []string{"inv_1", "inv_1", "inv_missing", ""})
	if err != nil || len(invBatch) != 1 || invBatch["inv_1"].ID != "inv_1" {
		t.Fatalf("GetInvocationsByIDs = (%+v, %v), want 1 entry for inv_1", invBatch, err)
	}
	if emptyInv, err := st.GetInvocationsByIDs(ctx, nil); err != nil || len(emptyInv) != 0 {
		t.Fatalf("GetInvocationsByIDs(nil) = (%+v, %v), want empty", emptyInv, err)
	}
	if _, _, err := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_batch_parent", AccountID: "acme", WorkflowID: "backend/pipe", EventID: ev1ID,
		InvocationKey: "ik_batch_parent", RevisionDigest: rev.RevisionDigest, MaxAttempts: 2,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation(batch_parent): %v", err)
	}
	if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_batch_parent", AccountID: "acme", WorkflowID: "backend/pipe", InvocationID: "inv_batch_parent",
		ExecutionTarget: "hosted", TrustClass: "hosted",
	}); err != nil {
		t.Fatalf("CreateRootRun(batch_parent): %v", err)
	}
	parentStarted, _, err := st.StartHostedRun(ctx, "run_batch_parent", "lease_batch_parent", freshSeq+1, time.Minute)
	if err != nil {
		t.Fatalf("StartHostedRun(batch_parent): %v", err)
	}
	if err := st.SetRunOutput(ctx, "run_batch_parent", parentStarted.ExecutionEpoch, "k1", "v1"); err != nil {
		t.Fatalf("SetRunOutput: %v", err)
	}
	dl := time.Now().UTC().Add(time.Minute)
	if err := st.SetRunWaitingForSteps(ctx, "run_batch_parent", parentStarted.ExecutionEpoch, &dl); err != nil {
		t.Fatalf("SetRunWaitingForSteps: %v", err)
	}
	for _, step := range []struct {
		id  string
		key string
		idx int
	}{
		{id: "run_batch_child_2", key: "test", idx: 1},
		{id: "run_batch_child_1", key: "build", idx: 0},
	} {
		if err := st.CreateChildRun(ctx, "run_batch_parent", storage.WorkflowRunRecord{
			ID: step.id, AccountID: "acme", WorkflowID: "backend/pipe", InvocationID: "inv_batch_parent",
			StepKey: step.key, StepIndex: step.idx, ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateChildRun(%s): %v", step.id, err)
		}
	}
	outsByRun, err := st.ListRunOutputsByRunIDs(ctx, []string{"run_batch_parent", "run_batch_parent", "run_missing"})
	if err != nil || outsByRun["run_batch_parent"]["k1"] != "v1" || len(outsByRun) != 1 {
		t.Fatalf("ListRunOutputsByRunIDs = (%+v, %v), want run_batch_parent[k1]=v1", outsByRun, err)
	}
	childrenByParent, err := st.ListChildRunsByParentIDs(ctx, []string{"run_batch_parent", "run_missing"})
	if err != nil || len(childrenByParent["run_batch_parent"]) != 2 ||
		childrenByParent["run_batch_parent"][0].ID != "run_batch_child_1" ||
		childrenByParent["run_batch_parent"][1].ID != "run_batch_child_2" {
		t.Fatalf("ListChildRunsByParentIDs = (%+v, %v), want ordered [run_batch_child_1, run_batch_child_2]", childrenByParent, err)
	}
}
