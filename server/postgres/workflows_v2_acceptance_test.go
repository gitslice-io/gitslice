package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

// TestWorkflowV2AcceptancePostgres runs the release-blocking Workflows & Checks v2
// DB persistence & contention acceptance matrix against PostgreSQL 16 (Row 26).
func TestWorkflowV2AcceptancePostgres(t *testing.T) {
	ctx, db, _ := newPostgresTestStoreWithObjects(t)
	runWorkflowV2AcceptanceSuite(t, ctx, db)
}

// TestWorkflowV2AcceptanceMySQL runs the identical release-blocking Workflows & Checks v2
// DB persistence & contention acceptance matrix against MySQL 8.0 and TiDB v8.5.1 (Row 26).
func TestWorkflowV2AcceptanceMySQL(t *testing.T) {
	ctx, db, _ := newMySQLTestDB(t)
	runWorkflowV2AcceptanceSuite(t, ctx, db)
}

func runWorkflowV2AcceptanceSuite(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	st := db.WorkflowsV2()

	seedRunner := func(t *testing.T, runnerID string) {
		t.Helper()
		q := db.Dialect().UpsertDoNothingSQL(
			"runners",
			[]string{"id", "subject_id", "account", "name", "runtime", "version", "status", "metadata_json", "runner_labels_json"},
			[]string{"id"},
			1,
		)
		if _, err := db.SQLDB().ExecContext(ctx, q, runnerID, "user_alice", "acme", runnerID, "runner", "1.0.0", "online", "{}", "[]"); err != nil {
			t.Fatalf("seed runner %s: %v", runnerID, err)
		}
	}
	seedRunner(t, "acc_runner_a")
	seedRunner(t, "acc_runner_b")

	seedRevision := func(t *testing.T, revDigest, wfID, authDigest string) {
		t.Helper()
		if err := st.PutRevision(ctx, storage.WorkflowRevisionRecord{
			RevisionDigest:   revDigest,
			AccountID:        "acme",
			WorkflowID:       wfID,
			CompiledSpecJSON: fmt.Sprintf(`{"id":%q}`, wfID),
			AuthorityDigest:  authDigest,
		}); err != nil {
			t.Fatalf("PutRevision(%s): %v", revDigest, err)
		}
	}

	seedEventAndInv := func(t *testing.T, prefix, wfID, revDigest, subjID, reqSetID string, maxAttempts int) (string, string) {
		t.Helper()
		evID := "ev_" + prefix
		if _, _, err := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
			ID: evID, AccountID: "acme", Kind: "changeset.created",
		}, wfID, "platform_event", "evt:"+evID, time.Hour); err != nil {
			t.Fatalf("IngestDeduplicatedEvent(%s): %v", evID, err)
		}
		invID := "inv_" + prefix
		if _, _, err := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID: invID, AccountID: "acme", WorkflowID: wfID, EventID: evID,
			InvocationKey: "key_" + prefix, RevisionDigest: revDigest,
			SubjectID: subjID, RequirementSetID: reqSetID, MaxAttempts: maxAttempts,
		}); err != nil {
			t.Fatalf("CreateOrGetInvocation(%s): %v", invID, err)
		}
		return evID, invID
	}

	clearActiveDeadlines := func(t *testing.T) {
		t.Helper()
		stmts := []string{
			`delete from workflow_execution_leases`,
			`delete from workflow_schedules`,
			`delete from concurrency_reservations`,
			`update workflow_runs set deadline = null, next_attempt_at = null where phase in ('queued', 'running', 'waiting')`,
		}
		for _, q := range stmts {
			if _, err := db.SQLDB().ExecContext(ctx, q); err != nil {
				t.Fatalf("clearActiveDeadlines(%s): %v", q, err)
			}
		}
	}

	// Row 1: Two runners claim the same run simultaneously -> exactly ONE active (run_id, execution_epoch) winner.
	t.Run("Row01_SimultaneousRunnerClaim", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r01", "backend/ci", "sha256:auth_r01")
		_, invID := seedEventAndInv(t, "r01", "backend/ci", "sha256:rev_r01", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r01", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}

		const racers = 8
		var winners int32
		var conflicts int32
		var winRunner atomic.Value
		var winLease atomic.Value
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, racers)

		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				runnerID := "acc_runner_a"
				if idx%2 == 1 {
					runnerID = "acc_runner_b"
				}
				<-start
				run, lease, err := st.ClaimRunnerRun(ctx, "run_r01", runnerID, fmt.Sprintf("sess_r01_%d", idx), fmt.Sprintf("lease_r01_%d", idx), 0, 15*time.Second, 90*time.Second)
				if err == nil {
					if run.ExecutionEpoch != 1 || lease.ExecutionEpoch != 1 || lease.LeaseState != "active" {
						errCh <- fmt.Errorf("unexpected winning claim run=%+v lease=%+v", run, lease)
						return
					}
					atomic.AddInt32(&winners, 1)
					winRunner.Store(runnerID)
					winLease.Store(lease.LeaseID)
				} else if errors.Is(err, storage.ErrConflict) {
					atomic.AddInt32(&conflicts, 1)
				} else {
					errCh <- fmt.Errorf("unexpected loser error: %v", err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if winners != 1 || conflicts != racers-1 {
			t.Fatalf("expected 1 winner and %d ErrConflict losers, got winners=%d conflicts=%d", racers-1, winners, conflicts)
		}

		got, err := st.GetRun(ctx, "run_r01")
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if got.Phase != "running" || got.ExecutionEpoch != 1 || got.AssignedRunnerID != winRunner.Load().(string) {
			t.Fatalf("unexpected persisted run state: %+v", got)
		}
		var activeLeases int
		var dbLeaseID string
		var dbEpoch int
		if err := db.SQLDB().QueryRowContext(ctx,
			`select count(*), min(lease_id), min(execution_epoch) from workflow_execution_leases where run_id = $1 and lease_state = 'active'`,
			"run_r01",
		).Scan(&activeLeases, &dbLeaseID, &dbEpoch); err != nil {
			t.Fatalf("query active leases: %v", err)
		}
		if activeLeases != 1 || dbEpoch != 1 || dbLeaseID != winLease.Load().(string) {
			t.Fatalf("expected 1 active epoch=1 lease %q, got count=%d epoch=%d id=%q", winLease.Load().(string), activeLeases, dbEpoch, dbLeaseID)
		}
	})

	// Row 2: Old runner finishes after lease reassignment or cancellation -> stale epoch / revoked lease rejected atomically.
	t.Run("Row02_StaleRunnerFinishRejectedAfterCancelAndReassignment", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r02", "backend/ci", "sha256:auth_r02")

		// Subcase A: Cancellation revokes lease; stale runner cannot log, output, or finish.
		_, invCancel := seedEventAndInv(t, "r02a", "backend/ci", "sha256:rev_r02", "", "", 2)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r02_cancel", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: invCancel,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun cancel: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r02_cancel", "acc_runner_a", "s_r02a", "l_r02a", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun cancel: %v", err)
		}
		if canceled, err := st.CancelRunTree(ctx, "run_r02_cancel", "user_canceled"); err != nil || len(canceled) != 1 {
			t.Fatalf("CancelRunTree = (%v, %v)", canceled, err)
		}
		exitZero := 0
		if err := st.VerifyActiveRunAccess(ctx, "run_r02_cancel", 1); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("VerifyActiveRunAccess after cancel = %v, want ErrStaleEpoch", err)
		}
		if _, _, err := st.AppendRunLog(ctx, "run_r02_cancel", 1, 1, "stdout", "late log"); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("AppendRunLog after cancel = %v, want ErrStaleEpoch", err)
		}
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r02_cancel", 1, "success", "", &exitZero); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("FinishRunAndPromoteStaged after cancel = %v, want ErrStaleEpoch", err)
		}
		gotCanceled, _ := st.GetRun(ctx, "run_r02_cancel")
		if gotCanceled.Conclusion != "canceled" {
			t.Fatalf("canceled run mutated to conclusion=%q", gotCanceled.Conclusion)
		}

		// Subcase B: Lease expires & invocation reassigns to Runner B via ReplaceRootRun; old Runner A rejected atomically.
		_, invReassign := seedEventAndInv(t, "r02b", "backend/ci", "sha256:rev_r02", "", "", 3)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r02_old", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: invReassign,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun old: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r02_old", "acc_runner_a", "s_old", "l_old", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun old: %v", err)
		}
		if expired, err := st.ExpireStaleLease(ctx, "run_r02_old", 1, "lease_expired"); err != nil || !expired {
			t.Fatalf("ExpireStaleLease = (%v, %v)", expired, err)
		}
		if _, err := st.ReplaceRootRun(ctx, invReassign, "run_r02_old", storage.WorkflowRunRecord{
			ID: "run_r02_new", AccountID: "acme", WorkflowID: "backend/ci",
			ExecutionTarget: "runner", TrustClass: "pool",
		}, false); err != nil {
			t.Fatalf("ReplaceRootRun: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r02_new", "acc_runner_b", "s_new", "l_new", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun new: %v", err)
		}
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r02_old", 1, "success", "", &exitZero); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("old runner finish after reassignment = %v, want ErrStaleEpoch", err)
		}
		if err := st.SetRunOutput(ctx, "run_r02_old", 1, "k", "v"); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("old runner SetRunOutput = %v, want ErrStaleEpoch", err)
		}
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r02_new", 1, "success", "", &exitZero); err != nil {
			t.Fatalf("new runner finish failed: %v", err)
		}
	})

	// Row 3: Pipeline parent succeeds after child step fails its check -> failed step check verdict remains failed.
	t.Run("Row03_PipelineParentCannotOverwriteFailedStepCheck", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r03", "backend/pipe", "sha256:auth_r03")
		subj, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r03", AccountID: "acme", SliceID: "slice_r03", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r03:ps_r03", ChangesetID: "cs_r03", PatchsetID: "ps_r03",
			BaseCommitID: "sha256:base_r03", ResultTreeID: "sha256:tree_r03",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r03", SubjectID: subj.ID, PolicyCommitID: "sha256:pol_r03", PolicyDigest: "sha256:pd_r03",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/unit", ProducerWorkflowID: "backend/pipe", ProducerMode: "step", ProducerStepID: "unit", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet: %v", err)
		}

		_, invID := seedEventAndInv(t, "r03", "backend/pipe", "sha256:rev_r03", subj.ID, "reqset_r03", 2)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r03_parent", AccountID: "acme", WorkflowID: "backend/pipe", InvocationID: invID,
			SubjectID: subj.ID, ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateRootRun parent: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r03_parent", "lease_r03_parent", 0, 5*time.Minute); err != nil {
			t.Fatalf("StartHostedRun parent: %v", err)
		}
		dl := time.Now().UTC().Add(10 * time.Minute)
		if err := st.SetRunWaitingForSteps(ctx, "run_r03_parent", 1, &dl); err != nil {
			t.Fatalf("SetRunWaitingForSteps: %v", err)
		}
		if err := st.CreateChildRun(ctx, "run_r03_parent", storage.WorkflowRunRecord{
			ID: "run_r03_step_unit", AccountID: "acme", WorkflowID: "backend/pipe", InvocationID: invID,
			SubjectID: subj.ID, StepKey: "unit", StepIndex: 0, ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateChildRun: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r03_step_unit", "acc_runner_a", "s_r03", "l_r03_step", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun step: %v", err)
		}
		exitOne := 1
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r03_step_unit", 1, "failure", "exit_nonzero", &exitOne); err != nil {
			t.Fatalf("FinishRunAndPromoteStaged step: %v", err)
		}
		stepEpoch := 1
		vFail, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r03_step_fail", SubjectID: subj.ID, RequirementSetID: "reqset_r03",
			CheckKey: "backend/unit", EvidenceKind: "runner_execution", ReportedStatus: "failed",
			Conclusion: "failure", InvocationID: invID, RunID: "run_r03_step_unit", ExecutionEpoch: &stepEpoch,
		}, false)
		if err != nil || vFail.Status != "failed" {
			t.Fatalf("step failed verdict = (%+v, %v)", vFail, err)
		}

		// Parent finishes with success (e.g. continue_on_error: true) and attempts to overwrite step-owned check.
		exitZero := 0
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r03_parent", 1, "success", "", &exitZero); err != nil {
			t.Fatalf("FinishRunAndPromoteStaged parent: %v", err)
		}
		parentEpoch := 1
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r03_parent_spoof", SubjectID: subj.ID, RequirementSetID: "reqset_r03",
			CheckKey: "backend/unit", EvidenceKind: "platform_execution", ReportedStatus: "passed",
			Conclusion: "success", InvocationID: invID, RunID: "run_r03_parent", ExecutionEpoch: &parentEpoch,
		}, false); !errors.Is(err, storage.ErrOwnershipMismatch) {
			t.Fatalf("parent overwrite of step-owned check = %v, want ErrOwnershipMismatch", err)
		}
		ready, failing, pending, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:pol_r03")
		if err != nil || ready || len(failing) != 1 || failing[0] != "backend/unit" || len(pending) != 0 {
			t.Fatalf("expected failed step check to remain failed: ready=%v failing=%v pending=%v err=%v", ready, failing, pending, err)
		}
	})

	// Row 4: Unrelated workflow attempts to report a required check -> rejected (ErrOwnershipMismatch).
	t.Run("Row04_UnrelatedWorkflowCheckReportRejected", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r04_owner", "backend/ci", "sha256:auth_r04a")
		seedRevision(t, "sha256:rev_r04_other", "frontend/ci", "sha256:auth_r04b")
		subj, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r04", AccountID: "acme", SliceID: "slice_r04", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r04:ps_r04", ChangesetID: "cs_r04", PatchsetID: "ps_r04",
			BaseCommitID: "sha256:base_r04", ResultTreeID: "sha256:tree_r04",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r04", SubjectID: subj.ID, PolicyCommitID: "sha256:pol_r04", PolicyDigest: "sha256:pd_r04",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet: %v", err)
		}

		_, invOther := seedEventAndInv(t, "r04_other", "frontend/ci", "sha256:rev_r04_other", subj.ID, "reqset_r04", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r04_other", AccountID: "acme", WorkflowID: "frontend/ci", InvocationID: invOther,
			SubjectID: subj.ID, ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateRootRun other: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r04_other", "lease_r04_other", 0, time.Minute); err != nil {
			t.Fatalf("StartHostedRun other: %v", err)
		}
		ep := 1
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r04_spoof", SubjectID: subj.ID, RequirementSetID: "reqset_r04",
			CheckKey: "backend/test", EvidenceKind: "platform_execution", ReportedStatus: "passed",
			InvocationID: invOther, RunID: "run_r04_other", ExecutionEpoch: &ep,
		}, false); !errors.Is(err, storage.ErrOwnershipMismatch) {
			t.Fatalf("unrelated workflow reporting required check = %v, want ErrOwnershipMismatch", err)
		}
		// Clean up active lease from other run.
		_, _ = st.CancelRunTree(ctx, "run_r04_other", "cleanup")

		// Authorized owner succeeds.
		_, invOwner := seedEventAndInv(t, "r04_owner", "backend/ci", "sha256:rev_r04_owner", subj.ID, "reqset_r04", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r04_owner", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: invOwner,
			SubjectID: subj.ID, ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateRootRun owner: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r04_owner", "lease_r04_owner", 0, time.Minute); err != nil {
			t.Fatalf("StartHostedRun owner: %v", err)
		}
		exitZero := 0
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r04_owner", 1, "success", "", &exitZero); err != nil {
			t.Fatalf("FinishRun owner: %v", err)
		}
		if v, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r04_ok", SubjectID: subj.ID, RequirementSetID: "reqset_r04",
			CheckKey: "backend/test", EvidenceKind: "platform_execution", ReportedStatus: "passed",
			InvocationID: invOwner, RunID: "run_r04_owner", ExecutionEpoch: &ep,
		}, false); err != nil || v.Status != "passed" {
			t.Fatalf("owner reporting check = (%+v, %v)", v, err)
		}
	})

	// Row 5: Patchset superseded during active run completion -> old subject superseded; no verdict written to newer subject; old run canceled.
	t.Run("Row05_PatchsetSupersededDuringActiveRun", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r05", "backend/ci", "sha256:auth_r05")
		subj1, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r05_ps1", AccountID: "acme", SliceID: "slice_r05", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r05:ps_1", ChangesetID: "cs_r05", PatchsetID: "ps_1",
			BaseCommitID: "sha256:base_r05", ResultTreeID: "sha256:tree_r05_1",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject ps1: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r05_ps1", SubjectID: subj1.ID, PolicyCommitID: "sha256:pol_r05", PolicyDigest: "sha256:pd_r05",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet ps1: %v", err)
		}
		_, inv1 := seedEventAndInv(t, "r05_ps1", "backend/ci", "sha256:rev_r05", subj1.ID, "reqset_r05_ps1", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r05_ps1", AccountID: "acme", WorkflowID: "backend/ci", InvocationID: inv1,
			ChangesetID: "cs_r05", PatchsetID: "ps_1", SubjectID: subj1.ID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun ps1: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r05_ps1", "acc_runner_a", "s_r05", "l_r05", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun ps1: %v", err)
		}

		// Patchset ps_2 arrives and supersedes ps_1 while run_r05_ps1 is still active.
		canceled, err := st.CancelOpenRunsForChangesetBeforePatchset(ctx, "cs_r05", "ps_2")
		if err != nil || len(canceled) != 1 || canceled[0] != "run_r05_ps1" {
			t.Fatalf("CancelOpenRunsForChangesetBeforePatchset = (%v, %v), want [run_r05_ps1]", canceled, err)
		}
		if err := st.SupersedeValidationSubjectsForChangeset(ctx, "cs_r05", "ps_2"); err != nil {
			t.Fatalf("SupersedeValidationSubjectsForChangeset: %v", err)
		}
		subj2, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r05_ps2", AccountID: "acme", SliceID: "slice_r05", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r05:ps_2", ChangesetID: "cs_r05", PatchsetID: "ps_2",
			BaseCommitID: "sha256:base_r05", ResultTreeID: "sha256:tree_r05_2",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject ps2: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r05_ps2", SubjectID: subj2.ID, PolicyCommitID: "sha256:pol_r05", PolicyDigest: "sha256:pd_r05",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet ps2: %v", err)
		}

		// Old subject is superseded; old run is canceled and rejected from finishing or reporting verdicts anywhere.
		gotSubj1, err := st.GetValidationSubject(ctx, subj1.ID)
		if err != nil || gotSubj1.Status != "superseded" {
			t.Fatalf("old subject = (%+v, %v), want status=superseded", gotSubj1, err)
		}
		gotOldRun, err := st.GetRun(ctx, "run_r05_ps1")
		if err != nil || gotOldRun.Phase != "completed" || gotOldRun.Conclusion != "canceled" || gotOldRun.Reason != "patchset_superseded" {
			t.Fatalf("old run = (%+v, %v), want canceled/patchset_superseded", gotOldRun, err)
		}
		exitZero := 0
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r05_ps1", 1, "success", "", &exitZero); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("superseded run finish = %v, want ErrStaleEpoch", err)
		}
		ep := 1
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r05_old", SubjectID: subj1.ID, RequirementSetID: "reqset_r05_ps1",
			CheckKey: "backend/test", EvidenceKind: "runner_execution", ReportedStatus: "passed",
			InvocationID: inv1, RunID: "run_r05_ps1", ExecutionEpoch: &ep,
		}, false); !errors.Is(err, storage.ErrPolicyStale) {
			t.Fatalf("verdict write to superseded subject = %v, want ErrPolicyStale", err)
		}
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r05_leak", SubjectID: subj2.ID, RequirementSetID: "reqset_r05_ps2",
			CheckKey: "backend/test", EvidenceKind: "runner_execution", ReportedStatus: "passed",
			InvocationID: inv1, RunID: "run_r05_ps1", ExecutionEpoch: &ep,
		}, false); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("superseded run verdict leak to ps2 = %v, want ErrStaleEpoch", err)
		}
		verdicts2, err := st.ListCheckVerdicts(ctx, "reqset_r05_ps2")
		if err != nil || len(verdicts2) != 0 {
			t.Fatalf("ps2 verdicts must remain empty, got (%+v, %v)", verdicts2, err)
		}
		ready2, _, pending2, err := st.EvaluateSubjectReadiness(ctx, subj2.ID, 1, "sha256:pol_r05")
		if err != nil || ready2 || len(pending2) != 1 || pending2[0] != "backend/test" {
			t.Fatalf("ps2 readiness = (ready=%v pending=%v err=%v), want pending=[backend/test]", ready2, pending2, err)
		}
	})

	// Row 6: Required workflow removed/renamed during evaluation -> snapshot retained (no bypass); gen 2 does not inherit gen 1 verdicts.
	t.Run("Row06_RequiredWorkflowRemovedOrRenamedSnapshotAndReeval", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r06_test", "backend/test", "sha256:auth_r06a")
		seedRevision(t, "sha256:rev_r06_lint2", "backend/lint-v2", "sha256:auth_r06b")

		subj, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r06", AccountID: "acme", SliceID: "slice_r06", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r06:ps_1", ChangesetID: "cs_r06", PatchsetID: "ps_1",
			BaseCommitID: "sha256:base_r06", ResultTreeID: "sha256:tree_r06",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r06_g1", SubjectID: subj.ID, PolicyCommitID: "sha256:head_v1", PolicyDigest: "sha256:pd_v1",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/test", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
			{CheckKey: "backend/lint", ProducerWorkflowID: "backend/lint", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet gen 1: %v", err)
		}

		// Catalog changes on main: backend/lint removed and renamed to backend/lint-v2.
		if err := st.ReplaceAccountCatalog(ctx, "acme", storage.WorkflowCatalogSnapshot{
			SourceRef:        "refs/heads/main",
			DefinitionCommit: "sha256:head_v2",
			Revisions: []storage.WorkflowRevisionRecord{
				{RevisionDigest: "sha256:rev_r06_test", AccountID: "acme", WorkflowID: "backend/test", CompiledSpecJSON: `{"id":"backend/test"}`, AuthorityDigest: "sha256:auth_r06a"},
				{RevisionDigest: "sha256:rev_r06_lint2", AccountID: "acme", WorkflowID: "backend/lint-v2", CompiledSpecJSON: `{"id":"backend/lint-v2"}`, AuthorityDigest: "sha256:auth_r06b"},
			},
			Definitions: []storage.WorkflowDefinitionRecord{
				{AccountID: "acme", WorkflowID: "backend/test", Name: "test", Folder: "/acme/backend", CurrentRevisionDigest: "sha256:rev_r06_test", Enabled: true, IsCheckProducer: true},
				{AccountID: "acme", WorkflowID: "backend/lint-v2", Name: "lint-v2", Folder: "/acme/backend", CurrentRevisionDigest: "sha256:rev_r06_lint2", Enabled: true, IsCheckProducer: true},
			},
		}); err != nil {
			t.Fatalf("ReplaceAccountCatalog: %v", err)
		}

		// Passing only backend/test CANNOT bypass snapshotted backend/lint requirement!
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r06_test_g1", SubjectID: subj.ID, RequirementSetID: "reqset_r06_g1",
			CheckKey: "backend/test", EvidenceKind: "external_attestation", ReportedStatus: "passed",
		}, false); err != nil {
			t.Fatalf("record backend/test g1: %v", err)
		}
		ready, failing, pending, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:head_v1")
		if err != nil || ready || len(failing) != 0 || len(pending) != 1 || pending[0] != "backend/lint" {
			t.Fatalf("gen 1 must retain removed backend/lint requirement (no submit bypass): ready=%v failing=%v pending=%v err=%v", ready, failing, pending, err)
		}
		// Satisfying backend/lint makes gen 1 ready.
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r06_lint_g1", SubjectID: subj.ID, RequirementSetID: "reqset_r06_g1",
			CheckKey: "backend/lint", EvidenceKind: "external_attestation", ReportedStatus: "passed",
		}, false); err != nil {
			t.Fatalf("record backend/lint g1: %v", err)
		}
		ready, _, _, err = st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:head_v1")
		if err != nil || !ready {
			t.Fatalf("expected gen 1 ready after both checks pass: ready=%v err=%v", ready, err)
		}

		// Explicit re-evaluation into generation 2 MUST NOT inherit generation 1 verdicts!
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r06_g2", SubjectID: subj.ID, PolicyCommitID: "sha256:head_v2", PolicyDigest: "sha256:pd_v2",
			EvaluationGeneration: 2, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/test", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
			{CheckKey: "backend/lint-v2", ProducerWorkflowID: "backend/lint-v2", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet gen 2: %v", err)
		}
		if _, _, _, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 1, "sha256:head_v1"); !errors.Is(err, storage.ErrPolicyStale) {
			t.Fatalf("stale gen 1 evaluation = %v, want ErrPolicyStale", err)
		}
		ready2, failing2, pending2, err := st.EvaluateSubjectReadiness(ctx, subj.ID, 2, "sha256:head_v2")
		if err != nil || ready2 || len(failing2) != 0 || len(pending2) != 2 || pending2[0] != "backend/lint-v2" || pending2[1] != "backend/test" {
			t.Fatalf("gen 2 must NOT inherit gen 1 verdicts: ready=%v failing=%v pending=%v err=%v", ready2, failing2, pending2, err)
		}
	})

	// Row 9: authority_digest mismatch invalidates slice grant; RevokeSliceBinding atomically revokes active leases & cancels bound runs.
	t.Run("Row09_SliceGrantAuthorityDigestAndMidRunRevocation", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r09", "ops/deploy", "sha256:auth_v1")
		if err := st.GrantSliceBinding(ctx, storage.WorkflowSliceGrantRecord{
			AccountID: "acme", WorkflowID: "ops/deploy", TargetSliceID: "slice_prod_r09",
			TargetSliceVersion: 5, CheckoutScopeHash: "scope_prod_r09", AuthorityDigest: "sha256:auth_v1",
			DefiningFolder: "/acme/ops", ApprovedBySubjectID: "user_alice",
		}); err != nil {
			t.Fatalf("GrantSliceBinding: %v", err)
		}
		okV1, err := st.HasActiveSliceBinding(ctx, "acme", "ops/deploy", "slice_prod_r09", 5, "scope_prod_r09", "sha256:auth_v1")
		if err != nil || !okV1 {
			t.Fatalf("HasActiveSliceBinding v1 = (%v, %v), want true", okV1, err)
		}
		// Template/service/secret/placement change alters authority_digest -> grant immediately invalid!
		okV2, err := st.HasActiveSliceBinding(ctx, "acme", "ops/deploy", "slice_prod_r09", 5, "scope_prod_r09", "sha256:auth_v2")
		if err != nil || okV2 {
			t.Fatalf("HasActiveSliceBinding mismatched digest = (%v, %v), want false", okV2, err)
		}

		// Run pinned to mismatched authority_digest cannot be claimed.
		_, invBad := seedEventAndInv(t, "r09_bad", "ops/deploy", "sha256:rev_r09", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r09_bad", AccountID: "acme", WorkflowID: "ops/deploy", InvocationID: invBad,
			ExecutionTarget: "runner", TrustClass: "self_hosted",
			TargetSliceID: "slice_prod_r09", TargetSliceVersion: 5, CheckoutScopeHash: "scope_prod_r09", AuthorityDigest: "sha256:auth_v2",
		}); err != nil {
			t.Fatalf("CreateRootRun bad: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r09_bad", "acc_runner_a", "s_r09b", "l_r09b", 0, 15*time.Second, 90*time.Second); !errors.Is(err, storage.ErrGrantRevoked) {
			t.Fatalf("ClaimRunnerRun with mismatched authority_digest = %v, want ErrGrantRevoked", err)
		}

		// Run pinned to granted authority_digest starts cleanly, then mid-run revocation cuts off lease & cancels run atomically.
		_, invOK := seedEventAndInv(t, "r09_ok", "ops/deploy", "sha256:rev_r09", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r09_ok", AccountID: "acme", WorkflowID: "ops/deploy", InvocationID: invOK,
			ExecutionTarget: "runner", TrustClass: "self_hosted",
			TargetSliceID: "slice_prod_r09", TargetSliceVersion: 5, CheckoutScopeHash: "scope_prod_r09", AuthorityDigest: "sha256:auth_v1",
		}); err != nil {
			t.Fatalf("CreateRootRun ok: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r09_ok", "acc_runner_a", "s_r09ok", "l_r09ok", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun ok: %v", err)
		}
		if err := st.VerifyActiveRunAccess(ctx, "run_r09_ok", 1); err != nil {
			t.Fatalf("VerifyActiveRunAccess before revoke: %v", err)
		}

		revoked, err := st.RevokeSliceBinding(ctx, "acme", "ops/deploy", "slice_prod_r09", 5, "scope_prod_r09", "sha256:auth_v1")
		if err != nil || len(revoked) != 1 || revoked[0] != "run_r09_ok" {
			t.Fatalf("RevokeSliceBinding = (%v, %v), want [run_r09_ok]", revoked, err)
		}
		gotRun, err := st.GetRun(ctx, "run_r09_ok")
		if err != nil || gotRun.Phase != "completed" || gotRun.Conclusion != "canceled" || gotRun.Reason != "grant_revoked" {
			t.Fatalf("bound run after grant revoke = (%+v, %v)", gotRun, err)
		}
		var leaseState string
		if err := db.SQLDB().QueryRowContext(ctx, `select lease_state from workflow_execution_leases where run_id = $1`, "run_r09_ok").Scan(&leaseState); err != nil || leaseState != "revoked" {
			t.Fatalf("lease_state after grant revoke = (%q, %v), want revoked", leaseState, err)
		}
		if err := st.VerifyActiveRunAccess(ctx, "run_r09_ok", 1); err == nil {
			t.Fatalf("VerifyActiveRunAccess after grant revoke must fail")
		}
		exitZero := 0
		if _, err := st.FinishRunAndPromoteStaged(ctx, "run_r09_ok", 1, "success", "", &exitZero); err == nil {
			t.Fatalf("FinishRunAndPromoteStaged after grant revoke must fail")
		}
	})

	// Row 10: Failing run's staged SCIP upload discarded before promotion; promoted ONLY on fenced FinishRun(success).
	t.Run("Row10_StagedCodeIntelDiscardedOnFailureAndPromotedOnFencedSuccess", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r10", "backend/scip", "sha256:auth_r10")
		_, invID := seedEventAndInv(t, "r10", "backend/scip", "sha256:rev_r10", "", "", 3)

		// Failing run discards staged SCIP.
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r10_fail", AccountID: "acme", WorkflowID: "backend/scip", InvocationID: invID,
			ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateRootRun fail: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r10_fail", "l_r10_fail", 0, time.Minute); err != nil {
			t.Fatalf("StartHostedRun fail: %v", err)
		}
		if err := st.StageCodeIntel(ctx, storage.StagedCodeIntelRecord{
			ID: "scip_r10_fail", RunID: "run_r10_fail", ExecutionEpoch: 1,
			SliceID: "slice_r10", CommitID: "sha256:c_r10", Indexer: "scip-go", ObjectKey: "obj/r10_fail.scip",
		}); err != nil {
			t.Fatalf("StageCodeIntel fail: %v", err)
		}
		exitOne := 1
		promoted, err := st.FinishRunAndPromoteStaged(ctx, "run_r10_fail", 1, "failure", "exit_nonzero", &exitOne)
		if err != nil || len(promoted) != 0 {
			t.Fatalf("failing run must promote 0 SCIP uploads, got (%+v, %v)", promoted, err)
		}
		var stateFail string
		if err := db.SQLDB().QueryRowContext(ctx, `select state from staged_codeintel_uploads where id = $1`, "scip_r10_fail").Scan(&stateFail); err != nil || stateFail != "discarded" {
			t.Fatalf("failed run staged SCIP state = (%q, %v), want discarded", stateFail, err)
		}

		// Succeeding run promotes staged SCIP atomically under fenced epoch.
		if _, err := st.ReplaceRootRun(ctx, invID, "run_r10_fail", storage.WorkflowRunRecord{
			ID: "run_r10_ok", AccountID: "acme", WorkflowID: "backend/scip",
			ExecutionTarget: "hosted", TrustClass: "hosted",
		}, false); err != nil {
			t.Fatalf("ReplaceRootRun ok: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r10_ok", "l_r10_ok", 0, time.Minute); err != nil {
			t.Fatalf("StartHostedRun ok: %v", err)
		}
		if err := st.StageCodeIntel(ctx, storage.StagedCodeIntelRecord{
			ID: "scip_r10_ok", RunID: "run_r10_ok", ExecutionEpoch: 1,
			SliceID: "slice_r10", CommitID: "sha256:c_r10", Indexer: "scip-go", ObjectKey: "obj/r10_ok.scip",
		}); err != nil {
			t.Fatalf("StageCodeIntel ok: %v", err)
		}
		exitZero := 0
		promotedOK, err := st.FinishRunAndPromoteStaged(ctx, "run_r10_ok", 1, "success", "", &exitZero)
		if err != nil || len(promotedOK) != 1 || promotedOK[0].ID != "scip_r10_ok" {
			t.Fatalf("fenced success must promote SCIP, got (%+v, %v)", promotedOK, err)
		}
		var stateOK string
		if err := db.SQLDB().QueryRowContext(ctx, `select state from staged_codeintel_uploads where id = $1`, "scip_r10_ok").Scan(&stateOK); err != nil || stateOK != "promoted" {
			t.Fatalf("succeeded run staged SCIP state = (%q, %v), want promoted", stateOK, err)
		}
	})

	// Row 11: Speculative land batch membership/base changes mid-validation -> prior batch invalidated; never leaks to patchset verdicts.
	t.Run("Row11_SpeculativeBatchInvalidationAndIsolation", func(t *testing.T) {
		subjPS, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r11_ps1", AccountID: "acme", SliceID: "slice_r11", SubjectKind: "patchset",
			SubjectKey: "ps:cs_r11:ps_1", ChangesetID: "cs_r11", PatchsetID: "ps_r11_1",
			BaseCommitID: "sha256:base_r11_1", ResultTreeID: "sha256:tree_r11_ps1",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject ps: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r11_ps1", SubjectID: subjPS.ID, PolicyCommitID: "sha256:base_r11_1", PolicyDigest: "sha256:pd_r11",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet ps: %v", err)
		}

		subjB1, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r11_b1", AccountID: "acme", SliceID: "slice_r11", SubjectKind: "speculative_batch",
			SubjectKey: "batch:slice_r11:b1:1", BatchID: "b1", BatchGeneration: 1,
			OrderedPatchsetsHash: "sha256:ord_ps1_ps2", OrderedPatchsetsJSON: `["ps_r11_1","ps_r11_2"]`,
			BaseCommitID: "sha256:base_r11_1", ResultTreeID: "sha256:tree_r11_b1",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject batch 1: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r11_b1", SubjectID: subjB1.ID, PolicyCommitID: "sha256:base_r11_1", PolicyDigest: "sha256:pd_r11",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet batch 1: %v", err)
		}

		// Passing verdict on speculative batch 1 MUST NOT leak to patchset subject!
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r11_b1_pass", SubjectID: subjB1.ID, RequirementSetID: "reqset_r11_b1",
			CheckKey: "backend/test", EvidenceKind: "external_attestation", ReportedStatus: "passed",
		}, false); err != nil {
			t.Fatalf("record batch 1 pass: %v", err)
		}
		readyPS, _, pendingPS, err := st.EvaluateSubjectReadiness(ctx, subjPS.ID, 1, "sha256:base_r11_1")
		if err != nil || readyPS || len(pendingPS) != 1 || pendingPS[0] != "backend/test" {
			t.Fatalf("speculative batch verdict leaked to patchset: ready=%v pending=%v err=%v", readyPS, pendingPS, err)
		}
		summaries, err := st.ListCheckVerdictsByPatchsets(ctx, []string{"ps_r11_1"})
		if err != nil || len(summaries["ps_r11_1"]) != 1 || summaries["ps_r11_1"][0].Status != "pending" {
			t.Fatalf("patchset verdict summary must remain pending, got (%+v, %v)", summaries["ps_r11_1"], err)
		}

		// Batch membership/base changes mid-validation -> invalidate batch 1 and create batch generation 2.
		if _, err := db.SQLDB().ExecContext(ctx, `update validation_subjects set status = 'superseded', updated_at = now() where id = $1`, subjB1.ID); err != nil {
			t.Fatalf("invalidate batch 1: %v", err)
		}
		subjB2, err := st.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID: "subj_r11_b2", AccountID: "acme", SliceID: "slice_r11", SubjectKind: "speculative_batch",
			SubjectKey: "batch:slice_r11:b1:2", BatchID: "b1", BatchGeneration: 2,
			OrderedPatchsetsHash: "sha256:ord_ps1_only", OrderedPatchsetsJSON: `["ps_r11_1"]`,
			BaseCommitID: "sha256:base_r11_2", ResultTreeID: "sha256:tree_r11_b2",
		})
		if err != nil {
			t.Fatalf("CreateOrGetValidationSubject batch 2: %v", err)
		}
		if err := st.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID: "reqset_r11_b2", SubjectID: subjB2.ID, PolicyCommitID: "sha256:base_r11_2", PolicyDigest: "sha256:pd_r11",
			EvaluationGeneration: 1, EvaluationStatus: "ok",
		}, []storage.CheckRequirementRecord{
			{CheckKey: "backend/test", ProducerWorkflowID: "backend/ci", ProducerMode: "workflow", Required: true, Applicability: "applicable"},
		}); err != nil {
			t.Fatalf("CreateRequirementSet batch 2: %v", err)
		}

		// Late evidence to invalidated batch 1 rejected; batch 2 starts clean with no leaked verdicts.
		if _, err := st.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID: "cev_r11_b1_late", SubjectID: subjB1.ID, RequirementSetID: "reqset_r11_b1",
			CheckKey: "backend/test", EvidenceKind: "external_attestation", ReportedStatus: "passed",
		}, false); !errors.Is(err, storage.ErrPolicyStale) {
			t.Fatalf("late evidence on invalidated batch 1 = %v, want ErrPolicyStale", err)
		}
		if _, _, _, err := st.EvaluateSubjectReadiness(ctx, subjB1.ID, 1, "sha256:base_r11_1"); !errors.Is(err, storage.ErrPolicyStale) {
			t.Fatalf("readiness on invalidated batch 1 = %v, want ErrPolicyStale", err)
		}
		readyB2, _, pendingB2, err := st.EvaluateSubjectReadiness(ctx, subjB2.ID, 1, "sha256:base_r11_2")
		if err != nil || readyB2 || len(pendingB2) != 1 || pendingB2[0] != "backend/test" {
			t.Fatalf("batch 2 must start clean: ready=%v pending=%v err=%v", readyB2, pendingB2, err)
		}
	})

	// Row 13: Duplicate webhook (hdr: / body:) or cron (cron:) delivery -> exactly ONE WorkflowInvocation.
	t.Run("Row13_DuplicateWebhookAndCronDelivery", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r13", "ops/hook", "sha256:auth_r13")

		hdrKey, err := workflows.DeriveWebhookDedupeKey("X-Delivery-ID", map[string]string{"X-Delivery-ID": "deliv-r13-1"}, []byte(`{"x":1}`), true)
		if err != nil {
			t.Fatalf("DeriveWebhookDedupeKey hdr: %v", err)
		}
		bodyKey, err := workflows.DeriveWebhookDedupeKey("", nil, []byte(`{"deploy":"v42"}`), false)
		if err != nil {
			t.Fatalf("DeriveWebhookDedupeKey body: %v", err)
		}
		cronKey := workflows.DeriveScheduleDedupeKey(7, 1760000000)

		cases := []struct {
			name       string
			sourceKind string
			eventKind  string
			dedupeKey  string
		}{
			{name: "webhook_hdr", sourceKind: "webhook", eventKind: "webhook", dedupeKey: hdrKey},
			{name: "webhook_body", sourceKind: "webhook", eventKind: "webhook", dedupeKey: bodyKey},
			{name: "cron_schedule", sourceKind: "schedule", eventKind: "schedule", dedupeKey: cronKey},
		}

		for _, tc := range cases {
			const racers = 8
			start := make(chan struct{})
			var wg sync.WaitGroup
			var freshCount int32
			var invCreated int32
			evIDs := make([]string, racers)
			invIDs := make([]string, racers)
			errCh := make(chan error, racers)

			for i := 0; i < racers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					effEvID, dup, ierr := st.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
						ID: fmt.Sprintf("ev_r13_%s_%d", tc.name, idx), AccountID: "acme", Kind: tc.eventKind,
					}, "ops/hook", tc.sourceKind, tc.dedupeKey, 24*time.Hour)
					if ierr != nil {
						errCh <- fmt.Errorf("%s ingest[%d]: %v", tc.name, idx, ierr)
						return
					}
					if !dup {
						atomic.AddInt32(&freshCount, 1)
					}
					evIDs[idx] = effEvID

					inv, created, cerr := st.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
						ID: fmt.Sprintf("inv_r13_%s_%d", tc.name, idx), AccountID: "acme",
						WorkflowID: "ops/hook", EventID: effEvID, InvocationKey: "default",
						RevisionDigest: "sha256:rev_r13", MaxAttempts: 1,
					})
					if cerr != nil {
						errCh <- fmt.Errorf("%s inv[%d]: %v", tc.name, idx, cerr)
						return
					}
					if created {
						atomic.AddInt32(&invCreated, 1)
					}
					invIDs[idx] = inv.ID
				}(i)
			}
			close(start)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatal(err)
			}
			if freshCount != 1 || invCreated != 1 {
				t.Fatalf("%s: expected 1 fresh event & 1 created invocation, got fresh=%d invCreated=%d", tc.name, freshCount, invCreated)
			}
			for i := 1; i < racers; i++ {
				if evIDs[i] != evIDs[0] {
					t.Fatalf("%s: diverged event IDs %q vs %q", tc.name, evIDs[0], evIDs[i])
				}
				if invIDs[i] != invIDs[0] {
					t.Fatalf("%s: diverged invocation IDs %q vs %q", tc.name, invIDs[0], invIDs[i])
				}
			}
		}
	})

	// Row 14: Auto flake retry, lease recovery, and manual rerun race concurrently on same invocation -> deterministic winner.
	t.Run("Row14_RetryLeaseRecoveryManualRerunRace", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r14", "backend/flaky", "sha256:auth_r14")
		_, invID := seedEventAndInv(t, "r14", "backend/flaky", "sha256:rev_r14", "", "", 3)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r14_1", AccountID: "acme", WorkflowID: "backend/flaky", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}

		competitors := []struct {
			runID         string
			isManualRerun bool
		}{
			{runID: "run_r14_auto_flake", isManualRerun: false},
			{runID: "run_r14_lease_recover", isManualRerun: false},
			{runID: "run_r14_manual_rerun", isManualRerun: true},
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var winners int32
		var conflicts int32
		var winID atomic.Value
		errCh := make(chan error, len(competitors))

		for _, c := range competitors {
			wg.Add(1)
			go func(runID string, manual bool) {
				defer wg.Done()
				<-start
				created, err := st.ReplaceRootRun(ctx, invID, "run_r14_1", storage.WorkflowRunRecord{
					ID: runID, AccountID: "acme", WorkflowID: "backend/flaky",
					ExecutionTarget: "runner", TrustClass: "pool",
				}, manual)
				if err == nil {
					atomic.AddInt32(&winners, 1)
					winID.Store(created.ID)
				} else if errors.Is(err, storage.ErrConflict) {
					atomic.AddInt32(&conflicts, 1)
				} else {
					errCh <- fmt.Errorf("competitor %s unexpected err: %v", runID, err)
				}
			}(c.runID, c.isManualRerun)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if winners != 1 || conflicts != 2 {
			t.Fatalf("expected 1 winner and 2 conflicts, got winners=%d conflicts=%d", winners, conflicts)
		}
		winner := winID.Load().(string)
		inv, err := st.GetInvocation(ctx, invID)
		if err != nil || inv.CurrentRunID != winner {
			t.Fatalf("invocation current_run_id = %q, want %q (err=%v)", inv.CurrentRunID, winner, err)
		}
		oldRun, err := st.GetRun(ctx, "run_r14_1")
		if err != nil || oldRun.SupersededByRunID != winner {
			t.Fatalf("old run superseded_by_run_id = %q, want %q (err=%v)", oldRun.SupersededByRunID, winner, err)
		}
		winRun, err := st.GetRun(ctx, winner)
		if err != nil || winRun.Attempt != 2 || winRun.RerunOf != "run_r14_1" {
			t.Fatalf("winner run unexpected: %+v err=%v", winRun, err)
		}
	})

	// Row 15: Concurrent manual reruns -> deterministic current_run_id and linear supersession chain.
	t.Run("Row15_ConcurrentManualRerunsDeterministicChain", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r15", "backend/rerun", "sha256:auth_r15")
		_, invID := seedEventAndInv(t, "r15", "backend/rerun", "sha256:rev_r15", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r15_0", AccountID: "acme", WorkflowID: "backend/rerun", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}

		// 4 concurrent workers each perform a CAS-retried manual rerun against the invocation lock.
		const totalReruns = 4
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, totalReruns)
		for i := 1; i <= totalReruns; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				for attempt := 0; attempt < 30; attempt++ {
					inv, err := st.GetInvocation(ctx, invID)
					if err != nil {
						errCh <- err
						return
					}
					nextID := fmt.Sprintf("run_r15_w%d_t%d", idx, attempt)
					_, err = st.ReplaceRootRun(ctx, invID, inv.CurrentRunID, storage.WorkflowRunRecord{
						ID: nextID, AccountID: "acme", WorkflowID: "backend/rerun",
						ExecutionTarget: "runner", TrustClass: "pool",
					}, true)
					if err == nil {
						return
					}
					if errors.Is(err, storage.ErrConflict) {
						continue
					}
					errCh <- fmt.Errorf("worker %d attempt %d err: %v", idx, attempt, err)
					return
				}
				errCh <- fmt.Errorf("worker %d exhausted retries", idx)
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		inv, err := st.GetInvocation(ctx, invID)
		if err != nil {
			t.Fatalf("GetInvocation: %v", err)
		}
		if inv.ManualReruns != totalReruns {
			t.Fatalf("manual_reruns = %d, want %d", inv.ManualReruns, totalReruns)
		}

		// Walk the supersession chain from run_r15_0 -> inv.CurrentRunID and verify linear attempts 1..5.
		curID := "run_r15_0"
		prevID := ""
		for expectedAttempt := 1; expectedAttempt <= totalReruns+1; expectedAttempt++ {
			r, err := st.GetRun(ctx, curID)
			if err != nil {
				t.Fatalf("GetRun(%s): %v", curID, err)
			}
			if r.Attempt != expectedAttempt || r.RerunOf != prevID {
				t.Fatalf("chain broken at %s: attempt=%d (want %d) rerun_of=%q (want %q)", curID, r.Attempt, expectedAttempt, r.RerunOf, prevID)
			}
			if expectedAttempt == totalReruns+1 {
				if r.SupersededByRunID != "" || curID != inv.CurrentRunID {
					t.Fatalf("chain tail mismatch: tail=%s superseded_by=%q inv.current_run_id=%q", curID, r.SupersededByRunID, inv.CurrentRunID)
				}
				break
			}
			if r.SupersededByRunID == "" {
				t.Fatalf("premature chain end at attempt %d (%s)", expectedAttempt, curID)
			}
			prevID = curID
			curID = r.SupersededByRunID
		}
	})

	// Row 16: External callback arrives after cancellation -> no state mutation; waiting callback token invalidated.
	t.Run("Row16_ExternalCallbackAfterCancellation", func(t *testing.T) {
		seedRevision(t, "sha256:rev_r16", "ops/async", "sha256:auth_r16")
		_, invID := seedEventAndInv(t, "r16", "ops/async", "sha256:rev_r16", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r16_cb", AccountID: "acme", WorkflowID: "ops/async", InvocationID: invID,
			ExecutionTarget: "hosted", TrustClass: "hosted",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}
		if _, _, err := st.StartHostedRun(ctx, "run_r16_cb", "lease_r16", 0, 5*time.Minute); err != nil {
			t.Fatalf("StartHostedRun: %v", err)
		}
		_, tokenHash := workflows.MintCallbackTokenHash([]byte("secret-r16"), "run_r16_cb", 1, "nonce-r16")
		if err := st.SetRunCallbackTokenHash(ctx, "run_r16_cb", 1, tokenHash); err != nil {
			t.Fatalf("SetRunCallbackTokenHash: %v", err)
		}
		if err := st.ReleaseLeaseForCallback(ctx, "run_r16_cb", 1, time.Now().UTC().Add(15*time.Minute)); err != nil {
			t.Fatalf("ReleaseLeaseForCallback: %v", err)
		}

		// Cancel while waiting for external callback.
		canceled, err := st.CancelRunTree(ctx, "run_r16_cb", "user_canceled")
		if err != nil || len(canceled) != 1 {
			t.Fatalf("CancelRunTree = (%v, %v)", canceled, err)
		}
		afterCancel, err := st.GetRun(ctx, "run_r16_cb")
		if err != nil {
			t.Fatalf("GetRun after cancel: %v", err)
		}
		if afterCancel.Phase != "completed" || afterCancel.Conclusion != "canceled" || afterCancel.WaitingReason != "none" || afterCancel.CallbackTokenHash != "" {
			t.Fatalf("waiting callback token must be invalidated on cancel: %+v", afterCancel)
		}

		// Late callback must be rejected with zero state mutation.
		if _, _, err := st.StartCallbackWithToken(ctx, "run_r16_cb", tokenHash, "lease_r16_late", 0, time.Minute); !errors.Is(err, storage.ErrStaleEpoch) {
			t.Fatalf("StartCallbackWithToken after cancel = %v, want ErrStaleEpoch", err)
		}
		afterLate, err := st.GetRun(ctx, "run_r16_cb")
		if err != nil {
			t.Fatalf("GetRun after late callback: %v", err)
		}
		if afterLate.Phase != "completed" || afterLate.Conclusion != "canceled" || afterLate.ExecutionEpoch != 1 {
			t.Fatalf("late callback mutated canceled run: %+v", afterLate)
		}
	})

	// Row 19: Platform idle with active lease / concurrency reservation / pending schedule -> 5-source durable deadline scan wakes accurately.
	t.Run("Row19_FiveSourceDurableDeadlineScheduler", func(t *testing.T) {
		clearActiveDeadlines(t)
		seedRevision(t, "sha256:rev_r19", "ops/sched", "sha256:auth_r19")
		_, invID := seedEventAndInv(t, "r19", "ops/sched", "sha256:rev_r19", "", "", 2)

		now := time.Now().UTC()
		t1 := now.Add(2 * time.Minute)  // Source 1: dispatch_expires_at
		t2 := now.Add(4 * time.Minute)  // Source 2: lease_expires_at
		t3 := now.Add(6 * time.Minute)  // Source 3: concurrency_reservations.expires_at
		t4 := now.Add(8 * time.Minute)  // Source 4: workflow_runs.deadline (+ next_attempt_at at +9m)
		t5 := now.Add(12 * time.Minute) // Source 5: workflow_schedules.next_fire_at

		// Seed Source 1 + 2 via claimed runner run (dispatchTTL=2m, leaseTTL=4m).
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r19_lease", AccountID: "acme", WorkflowID: "ops/sched", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun lease: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r19_lease", "acc_runner_a", "s_r19", "l_r19", 0, 2*time.Minute, 4*time.Minute); err != nil {
			t.Fatalf("ClaimRunnerRun: %v", err)
		}
		// Seed Source 3: concurrency reservation (6m).
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r19", invID, 6*time.Minute, 0); err != nil {
			t.Fatalf("AcquireConcurrency: %v", err)
		}
		// Seed Source 4: queued run with deadline (8m) and delayed retry next_attempt_at (9m).
		_, invRunDL := seedEventAndInv(t, "r19_dl", "ops/sched", "sha256:rev_r19", "", "", 1)
		t4Retry := now.Add(9 * time.Minute)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r19_dl", AccountID: "acme", WorkflowID: "ops/sched", InvocationID: invRunDL,
			ExecutionTarget: "runner", TrustClass: "pool", Deadline: &t4, NextAttemptAt: &t4Retry,
		}); err != nil {
			t.Fatalf("CreateRootRun dl: %v", err)
		}
		// Seed Source 5: pending cron schedule (12m).
		if err := st.ReplaceAccountCatalog(ctx, "acme", storage.WorkflowCatalogSnapshot{
			SourceRef:        "refs/heads/main",
			DefinitionCommit: "sha256:head_r19",
			Revisions: []storage.WorkflowRevisionRecord{
				{RevisionDigest: "sha256:rev_r19", AccountID: "acme", WorkflowID: "ops/sched", CompiledSpecJSON: `{"id":"ops/sched"}`, AuthorityDigest: "sha256:auth_r19"},
			},
			Definitions: []storage.WorkflowDefinitionRecord{
				{AccountID: "acme", WorkflowID: "ops/sched", Name: "sched", Folder: "/acme/ops", CurrentRevisionDigest: "sha256:rev_r19", Enabled: true, HasSchedule: true},
			},
			Schedules: []storage.WorkflowScheduleRecord{
				{AccountID: "acme", WorkflowID: "ops/sched", Folder: "/acme/ops", CronExpr: "*/15 * * * *", Timezone: "UTC", MissedPolicy: "skip", NextFireAt: t5},
			},
		}); err != nil {
			t.Fatalf("ReplaceAccountCatalog schedule: %v", err)
		}

		assertNear := func(label string, got *time.Time, want time.Time) {
			t.Helper()
			if got == nil {
				t.Fatalf("%s: NextEarliestDeadline = nil, want ~%s", label, want.Format(time.RFC3339))
			}
			diff := got.Sub(want)
			if diff < 0 {
				diff = -diff
			}
			if diff > 15*time.Second {
				t.Fatalf("%s: NextEarliestDeadline = %s, want ~%s (diff=%s)", label, got.Format(time.RFC3339), want.Format(time.RFC3339), diff)
			}
		}

		// Step through all 5 sources in ascending order.
		next, err := st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline #1: %v", err)
		}
		assertNear("source1(dispatch_expires_at)", next, t1)

		if err := st.AckDispatch(ctx, "run_r19_lease", 1); err != nil {
			t.Fatalf("AckDispatch: %v", err)
		}
		next, err = st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline #2: %v", err)
		}
		assertNear("source2(lease_expires_at)", next, t2)

		if _, err := st.ExpireStaleLease(ctx, "run_r19_lease", 1, "lease_expired"); err != nil {
			t.Fatalf("ExpireStaleLease: %v", err)
		}
		next, err = st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline #3: %v", err)
		}
		assertNear("source3(concurrency_reservation)", next, t3)

		if err := st.ReleaseConcurrency(ctx, "trusted", "acme", "grp_r19", invID); err != nil {
			t.Fatalf("ReleaseConcurrency: %v", err)
		}
		next, err = st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline #4: %v", err)
		}
		assertNear("source4(run_deadline)", next, t4)

		if _, err := st.CancelRunTree(ctx, "run_r19_dl", "done"); err != nil {
			t.Fatalf("CancelRunTree dl: %v", err)
		}
		next, err = st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline #5: %v", err)
		}
		assertNear("source5(workflow_schedule)", next, t5)

		// Verify a restarted AlarmCoordinator accurately reconstructs t5 via HandleServerTick.
		restarted := workflows.NewAlarmCoordinator(nil)
		obsGen, tickReq := restarted.SnapshotForTick()
		tickResp, err := workflows.HandleServerTick(ctx, st, tickReq, false, time.Time{})
		if err != nil {
			t.Fatalf("HandleServerTick after restart: %v", err)
		}
		restarted.ReconcileAfterTick(obsGen, tickResp)
		assertNear("restarted coordinator alarm", restarted.NextAlarmTime(), t5)

		clearActiveDeadlines(t)
	})

	// Row 20: Scheduler tick fires AFTER writer pre-arms alarm (PreArm) and BEFORE writer commits DB tx.
	t.Run("Row20_TickBetweenPreArmAndCommitPreservesPendingHold", func(t *testing.T) {
		clearActiveDeadlines(t)
		seedRevision(t, "sha256:rev_r20", "ops/alarm", "sha256:auth_r20")
		_, invID := seedEventAndInv(t, "r20", "ops/alarm", "sha256:rev_r20", "", "", 1)

		simNow := time.Now().UTC()
		coord := workflows.NewAlarmCoordinator(func() time.Time { return simNow })
		coord.SeedNextPendingSeq(1000)

		wakeAt := simNow.Add(60 * time.Second)
		seq, _ := coord.PreArm(wakeAt, 20*time.Second)

		// Tick fires 5s later BEFORE DB tx commits: DB scan is empty, but unexpired pending_hold prevents disarm!
		simNow = simNow.Add(5 * time.Second)
		obsGen, req1 := coord.SnapshotForTick()
		if len(req1.ExpiredSeqs) != 0 || req1.MinActiveSeq != seq {
			t.Fatalf("unexpected tick1 snapshot: %+v (want minActive=%d)", req1, seq)
		}
		resp1, err := workflows.HandleServerTick(ctx, st, req1, false, time.Time{})
		if err != nil || resp1.NextWakeAt != nil {
			t.Fatalf("tick1 before commit = (%+v, %v), want nil NextWakeAt", resp1, err)
		}
		coord.ReconcileAfterTick(obsGen, resp1)
		if !coord.IsArmed() || coord.NextAlarmTime() == nil {
			t.Fatalf("unexpired pending_hold MUST prevent alarm disarm")
		}

		// Writer now commits DB tx with pending_seq=seq and resolves the hold.
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r20", invID, 60*time.Second, seq); err != nil {
			t.Fatalf("AcquireConcurrency seq=%d: %v", seq, err)
		}
		coord.Resolve(seq, true, wakeAt)

		// Subsequent tick observes committed deadline from DB without stranding.
		obsGen2, req2 := coord.SnapshotForTick()
		resp2, err := workflows.HandleServerTick(ctx, st, req2, false, time.Time{})
		if err != nil || resp2.NextWakeAt == nil {
			t.Fatalf("tick2 after commit must observe committed deadline: resp=%+v err=%v", resp2, err)
		}
		coord.ReconcileAfterTick(obsGen2, resp2)
		if !coord.IsArmed() {
			t.Fatalf("coordinator must stay armed for committed deadline")
		}
		_ = st.ReleaseConcurrency(ctx, "trusted", "acme", "grp_r20", invID)
	})

	// Row 21: Writer commits & calls Resolve BETWEEN tick empty scan and DO reconciliation (alarm_gen guard)
	//         AND writer stalls past hold_until -> hits scheduler_alarm_claims PK abort once fenced by tick.
	t.Run("Row21_ResolveAlarmGenGuardAndStalledWriterPKAbort", func(t *testing.T) {
		clearActiveDeadlines(t)
		seedRevision(t, "sha256:rev_r21", "ops/alarm", "sha256:auth_r21")
		_, invID := seedEventAndInv(t, "r21", "ops/alarm", "sha256:rev_r21", "", "", 1)

		simNow := time.Now().UTC()
		coord := workflows.NewAlarmCoordinator(func() time.Time { return simNow })
		coord.SeedNextPendingSeq(2000)

		// Part A: Tick snapshots empty DB; BEFORE ReconcileAfterTick runs, writer PreArms, commits, and Resolves.
		obsGen, tickReq := coord.SnapshotForTick()
		tickResp, err := workflows.HandleServerTick(ctx, st, tickReq, false, time.Time{})
		if err != nil || tickResp.NextWakeAt != nil {
			t.Fatalf("stale tick scan = (%+v, %v), want nil NextWakeAt", tickResp, err)
		}

		wakeAt := simNow.Add(60 * time.Second)
		seqRace, _ := coord.PreArm(wakeAt, 20*time.Second)
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r21_race", invID, 60*time.Second, seqRace); err != nil {
			t.Fatalf("AcquireConcurrency race: %v", err)
		}
		coord.Resolve(seqRace, true, wakeAt)

		// Now stale tick attempts ReconcileAfterTick with NextWakeAt == nil: alarm_gen mismatch MUST prevent disarm!
		coord.ReconcileAfterTick(obsGen, tickResp)
		if !coord.IsArmed() || coord.NextAlarmTime() == nil || !coord.NextAlarmTime().Equal(wakeAt) {
			t.Fatalf("stale tick overwrote armed_wake_at: armed=%v next=%v want=%v", coord.IsArmed(), coord.NextAlarmTime(), wakeAt)
		}
		_ = st.ReleaseConcurrency(ctx, "trusted", "acme", "grp_r21_race", invID)

		// Part B: Writer stalls past hold_until -> tick fences seq in scheduler_alarm_claims -> stalled writer hits PK abort!
		seqStall, _ := coord.PreArm(simNow.Add(60*time.Second), 20*time.Second)
		simNow = simNow.Add(25 * time.Second) // past hold_until
		obsGen2, tickReq2 := coord.SnapshotForTick()
		if len(tickReq2.ExpiredSeqs) != 1 || tickReq2.ExpiredSeqs[0] != seqStall {
			t.Fatalf("expected expired seq %d, got %+v", seqStall, tickReq2.ExpiredSeqs)
		}
		tickResp2, err := workflows.HandleServerTick(ctx, st, tickReq2, false, time.Time{})
		if err != nil {
			t.Fatalf("HandleServerTick fence: %v", err)
		}
		coord.ReconcileAfterTick(obsGen2, tickResp2)

		// Stalled writer wakes up and tries to commit concurrency reservation OR runner claim -> ErrFenceAborted!
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r21_stall", invID, 60*time.Second, seqStall); !errors.Is(err, storage.ErrFenceAborted) {
			t.Fatalf("stalled AcquireConcurrency = %v, want ErrFenceAborted", err)
		}
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r21_stall", AccountID: "acme", WorkflowID: "ops/alarm", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun stall: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r21_stall", "acc_runner_a", "s_r21", "l_r21", seqStall, 15*time.Second, 90*time.Second); !errors.Is(err, storage.ErrFenceAborted) {
			t.Fatalf("stalled ClaimRunnerRun = %v, want ErrFenceAborted", err)
		}
	})

	// Row 22: Stalled writer resumes AFTER its aborted row in scheduler_alarm_claims is garbage-collected -> watermark check aborts unconditionally.
	t.Run("Row22_StalledWriterAbortsAfterFenceGC", func(t *testing.T) {
		clearActiveDeadlines(t)
		seedRevision(t, "sha256:rev_r22", "ops/gc", "sha256:auth_r22")
		_, invID := seedEventAndInv(t, "r22", "ops/gc", "sha256:rev_r22", "", "", 1)

		simNow := time.Now().UTC()
		coord := workflows.NewAlarmCoordinator(func() time.Time { return simNow })
		coord.SeedNextPendingSeq(3000)

		seqGC, _ := coord.PreArm(simNow.Add(60*time.Second), 20*time.Second)
		simNow = simNow.Add(30 * time.Second) // expire hold
		obsGen, tickReq := coord.SnapshotForTick()
		tickResp, err := workflows.HandleServerTick(ctx, st, tickReq, true, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("HandleServerTick with GC: %v", err)
		}
		coord.ReconcileAfterTick(obsGen, tickResp)

		// Verify the aborted row is actually deleted by GC and watermark advanced >= seqGC.
		var remaining int
		if err := db.SQLDB().QueryRowContext(ctx, `select count(*) from scheduler_alarm_claims where pending_seq = $1`, seqGC).Scan(&remaining); err != nil {
			t.Fatalf("count alarm claims: %v", err)
		}
		if remaining != 0 {
			t.Fatalf("expected GC to delete scheduler_alarm_claims row for seq=%d, still found %d", seqGC, remaining)
		}
		var prunedThrough int64
		if err := db.SQLDB().QueryRowContext(ctx, `select pruned_through_seq from scheduler_watermarks where singleton_id = 'default'`).Scan(&prunedThrough); err != nil {
			t.Fatalf("select pruned_through_seq: %v", err)
		}
		if prunedThrough < seqGC {
			t.Fatalf("pruned_through_seq = %d, want >= %d", prunedThrough, seqGC)
		}

		// Delayed stalled writer resumes AFTER GC -> watermark lock check MUST unconditionally abort!
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r22_postgc", invID, time.Minute, seqGC); !errors.Is(err, storage.ErrFenceAborted) {
			t.Fatalf("post-GC delayed writer AcquireConcurrency = %v, want ErrFenceAborted", err)
		}
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r22_postgc", AccountID: "acme", WorkflowID: "ops/gc", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r22_postgc", "acc_runner_a", "s_r22", "l_r22", seqGC, 15*time.Second, 90*time.Second); !errors.Is(err, storage.ErrFenceAborted) {
			t.Fatalf("post-GC delayed writer ClaimRunnerRun = %v, want ErrFenceAborted", err)
		}

		// Fresh writer with pending_seq > pruned_through_seq commits cleanly.
		seqFresh, _ := coord.PreArm(simNow.Add(60*time.Second), 20*time.Second)
		if err := st.AcquireConcurrency(ctx, "trusted", "acme", "grp_r22_fresh", invID, time.Minute, seqFresh); err != nil {
			t.Fatalf("fresh writer seq=%d failed: %v", seqFresh, err)
		}
		coord.Resolve(seqFresh, true, simNow.Add(60*time.Second))
		_ = st.ReleaseConcurrency(ctx, "trusted", "acme", "grp_r22_fresh", invID)
	})

	// Row 23: Platform completely idle -> NextEarliestDeadline returns nil and Doorbell disarms to ZERO idle DB queries.
	t.Run("Row23_IdlePlatformDisarmsZeroIdleQueries", func(t *testing.T) {
		clearActiveDeadlines(t)

		// Regression guard: a run claimed and canceled BEFORE AckDispatch leaves a revoked lease row with dispatch_expires_at != NULL;
		// NextEarliestDeadline MUST ignore non-active leases so the idle platform disarms cleanly!
		seedRevision(t, "sha256:rev_r23", "ops/idle", "sha256:auth_r23")
		_, invID := seedEventAndInv(t, "r23", "ops/idle", "sha256:rev_r23", "", "", 1)
		if err := st.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID: "run_r23_revoked", AccountID: "acme", WorkflowID: "ops/idle", InvocationID: invID,
			ExecutionTarget: "runner", TrustClass: "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}
		if _, _, err := st.ClaimRunnerRun(ctx, "run_r23_revoked", "acc_runner_a", "s_r23", "l_r23", 0, 15*time.Second, 90*time.Second); err != nil {
			t.Fatalf("ClaimRunnerRun: %v", err)
		}
		if _, err := st.CancelRunTree(ctx, "run_r23_revoked", "user_canceled"); err != nil {
			t.Fatalf("CancelRunTree: %v", err)
		}

		next, err := st.NextEarliestDeadline(ctx)
		if err != nil {
			t.Fatalf("NextEarliestDeadline: %v", err)
		}
		if next != nil {
			t.Fatalf("expected nil NextEarliestDeadline on idle platform, got %v", next)
		}

		coord := workflows.NewAlarmCoordinator(nil)
		obsGen, tickReq := coord.SnapshotForTick()
		tickResp, err := workflows.HandleServerTick(ctx, st, tickReq, false, time.Time{})
		if err != nil || tickResp.NextWakeAt != nil {
			t.Fatalf("HandleServerTick on idle platform = (%+v, %v), want nil NextWakeAt", tickResp, err)
		}
		coord.ReconcileAfterTick(obsGen, tickResp)
		if coord.IsArmed() || coord.NextAlarmTime() != nil {
			t.Fatalf("Doorbell alarm coordinator must disarm when idle: armed=%v next=%v", coord.IsArmed(), coord.NextAlarmTime())
		}
	})

	// Row 25: Untrusted fork CI cache confidentiality tiers (confidential=FALSE AND share_with_untrusted_read=TRUE only).
	t.Run("Row25_CacheConfidentialityTiersAndUntrustedWriteDeny", func(t *testing.T) {
		exp := time.Now().UTC().Add(24 * time.Hour)
		tiers := []storage.WorkflowCacheRecord{
			{
				AccountID: "acme", Folder: "/acme/oss", CacheKey: "secret-build", RuntimeArch: "linux/amd64",
				SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SizeBytes: 1024,
				Confidential: true, ShareWithUntrustedRead: false, ExpiresAt: exp,
			},
			{
				AccountID: "acme", Folder: "/acme/oss", CacheKey: "trusted-private", RuntimeArch: "linux/amd64",
				SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SizeBytes: 2048,
				Confidential: false, ShareWithUntrustedRead: false, ExpiresAt: exp,
			},
			{
				AccountID: "acme", Folder: "/acme/oss", CacheKey: "public-shared", RuntimeArch: "linux/amd64",
				SHA256: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", SizeBytes: 4096,
				Confidential: false, ShareWithUntrustedRead: true, ExpiresAt: exp,
			},
		}
		for _, c := range tiers {
			if err := st.UpsertWorkflowCache(ctx, c); err != nil {
				t.Fatalf("UpsertWorkflowCache(%s): %v", c.CacheKey, err)
			}
		}

		var untrustedReadable []string
		for _, c := range tiers {
			got, err := st.GetWorkflowCache(ctx, c.AccountID, c.Folder, c.CacheKey, c.RuntimeArch)
			if err != nil {
				t.Fatalf("GetWorkflowCache(%s): %v", c.CacheKey, err)
			}
			if got.Confidential != c.Confidential || got.ShareWithUntrustedRead != c.ShareWithUntrustedRead || got.SHA256 != c.SHA256 {
				t.Fatalf("cache %s mismatch: got=%+v want=%+v", c.CacheKey, got, c)
			}
			// Untrusted read visibility gate: strictly confidential==false && share_with_untrusted_read==true.
			if !got.Confidential && got.ShareWithUntrustedRead {
				untrustedReadable = append(untrustedReadable, got.CacheKey)
			}
		}
		sort.Strings(untrustedReadable)
		if len(untrustedReadable) != 1 || untrustedReadable[0] != "public-shared" {
			t.Fatalf("untrusted readable caches = %v, want [public-shared]", untrustedReadable)
		}

		// Capability token ceiling strips OpWriteCache for untrusted fork CI runs.
		tok, err := workflows.MintRunToken([]byte("cache-secret"), workflows.RunTokenClaims{
			RunID: "run_untrusted_cache", AccountID: "acme", ExecutionEpoch: 1,
			TrustLevel: "untrusted",
			AllowedOps: []workflows.CapabilityOp{workflows.OpReadCache, workflows.OpWriteCache},
		})
		if err != nil {
			t.Fatalf("MintRunToken: %v", err)
		}
		if _, err := workflows.VerifyRunToken([]byte("cache-secret"), tok, time.Now().UTC(), workflows.OpWriteCache, ""); !errors.Is(err, workflows.ErrCapabilityDeny) {
			t.Fatalf("untrusted run token OpWriteCache = %v, want ErrCapabilityDeny", err)
		}
		if _, err := workflows.VerifyRunToken([]byte("cache-secret"), tok, time.Now().UTC(), workflows.OpReadCache, ""); err != nil {
			t.Fatalf("untrusted run token OpReadCache should be allowed: %v", err)
		}
	})
}
