package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

func TestWorkflowEngineAutoRetryRootInfraErrorAndRecover(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	h.Workflow.Engine.opts.RetryBaseBackoff = 40 * time.Millisecond
	h.Workflow.Engine.opts.RetryMaxBackoff = 200 * time.Millisecond

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  e2e-mysql:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo ok"
`)
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "retry repro", "/acme/payment/app.go", "package payment\n")
	runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%d, %v), want 1 run", len(runs), err)
	}
	run1 := runs[0]
	invBefore, err := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation: %v", err)
	}
	if invBefore.AttemptsUsed != 1 || invBefore.MaxAttempts != 2 {
		t.Fatalf("initial invocation attempts = %d/%d, want 1/2", invBefore.AttemptsUsed, invBefore.MaxAttempts)
	}

	// Register an online pool runner to observe delayed auto-retry dispatch.
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "retry-pool-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "p1"), 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	claimed1, _, err := mem.Workflows.ClaimRunnerRun(ctx, run1.ID, runner.GetId(), "rnr_1/inst", "wls_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun(attempt 1): %v", err)
	}
	_ = mem.Workflows.SetRunFailureDetails(ctx, run1.ID, claimed1.ExecutionEpoch, "manifest HTTP 502: error code: 502", 0, "")
	exitNeg := -1
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, run1.ID, claimed1.ExecutionEpoch, "infra_error", "checkout_error", &exitNeg); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged(attempt 1): %v", err)
	}
	fin1, err := mem.Workflows.GetRun(ctx, run1.ID)
	if err != nil {
		t.Fatalf("GetRun(attempt 1): %v", err)
	}
	h.Workflow.Engine.OnRunFinalized(ctx, fin1)

	// Duplicate OnRunFinalized for superseded attempt 1 must be an idempotent no-op.
	h.Workflow.Engine.OnRunFinalized(ctx, fin1)

	invAfter1, err := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(after attempt 1): %v", err)
	}
	if invAfter1.AttemptsUsed != 2 {
		t.Fatalf("inv.AttemptsUsed after retryable infra_error = %d, want 2", invAfter1.AttemptsUsed)
	}
	if invAfter1.Status != "active" {
		t.Fatalf("inv.Status after retryable infra_error = %q, want active", invAfter1.Status)
	}
	if invAfter1.CurrentRunID == "" || invAfter1.CurrentRunID == run1.ID {
		t.Fatalf("inv.CurrentRunID = %q, want new attempt 2 run ID (not %q)", invAfter1.CurrentRunID, run1.ID)
	}
	run2, err := mem.Workflows.GetRun(ctx, invAfter1.CurrentRunID)
	if err != nil {
		t.Fatalf("GetRun(attempt 2): %v", err)
	}
	if run2.Attempt != 2 || run2.RerunOf != run1.ID || run2.Phase != "queued" {
		t.Fatalf("attempt 2 = (attempt=%d rerun_of=%q phase=%q), want (2, %q, queued)", run2.Attempt, run2.RerunOf, run2.Phase, run1.ID)
	}
	if run2.NextAttemptAt == nil || !run2.NextAttemptAt.After(run2.CreatedAt) {
		t.Fatalf("attempt 2 NextAttemptAt = %v (created=%v), want bounded future backoff", run2.NextAttemptAt, run2.CreatedAt)
	}

	// While NextAttemptAt is still in the future, attempt 2 must NOT be claimable or dispatched early.
	if claimable, cerr := mem.Workflows.ListClaimableRunnerRuns(ctx, 10); cerr != nil || len(claimable) != 0 {
		t.Fatalf("ListClaimableRunnerRuns before backoff = (%d, %v), want 0", len(claimable), cerr)
	}
	_ = h.Workflow.Engine.DispatchRun(ctx, run2)
	select {
	case msg := <-conn.Send:
		t.Fatalf("attempt 2 dispatched before NextAttemptAt elapsed: %+v", msg)
	default:
	}

	// Land queue validator must keep waiting while attempt 2 is queued instead of evicting prematurely.
	validator := &ServiceBatchValidator{Changesets: h.Changeset, Checks: h.Check}
	res1, err := validator.ValidateBatch(ctx, LandQueueKey{Account: "acme", Slice: "payment", TargetRef: storage.DefaultTargetRef}, []LandEntry{{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: ps.Id,
		WaitForChecks:             true,
		EditedPaths:               []string{"/acme/payment/app.go"},
	}})
	if err != nil {
		t.Fatalf("ValidateBatch(while retrying): %v", err)
	}
	if res1.Passed || !res1.PendingChecks {
		t.Fatalf("ValidateBatch while attempt 2 queued = %+v, want PendingChecks=true (no premature eviction)", res1)
	}

	// After the bounded backoff elapses, attempt 2 is automatically dispatched to the online runner.
	var assignedRun2 *corev1.WorkflowRunAssignment
	select {
	case msg := <-conn.Send:
		if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
			assignedRun2 = ar.GetRuns()[0]
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for auto-retry attempt 2 (%s) to dispatch after backoff", run2.ID)
	}
	if assignedRun2 == nil || assignedRun2.GetRunId() != run2.ID {
		t.Fatalf("assigned retry = %+v, want run %s", assignedRun2, run2.ID)
	}

	// Attempt 2 passes -> invocation finalizes as success and ValidateBatch passes.
	exitZero := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, run2.ID, int(assignedRun2.GetExecutionEpoch()), "success", "", &exitZero); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged(attempt 2): %v", err)
	}
	fin2, err := mem.Workflows.GetRun(ctx, run2.ID)
	if err != nil {
		t.Fatalf("GetRun(attempt 2): %v", err)
	}
	h.Workflow.Engine.OnRunFinalized(ctx, fin2)

	invAfter2, err := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(after attempt 2): %v", err)
	}
	if invAfter2.Status != "success" {
		t.Fatalf("inv.Status after attempt 2 pass = %q, want success", invAfter2.Status)
	}
	res2, err := validator.ValidateBatch(ctx, LandQueueKey{Account: "acme", Slice: "payment", TargetRef: storage.DefaultTargetRef}, []LandEntry{{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: ps.Id,
		WaitForChecks:             true,
		EditedPaths:               []string{"/acme/payment/app.go"},
	}})
	if err != nil {
		t.Fatalf("ValidateBatch(after attempt 2 pass): %v", err)
	}
	if !res2.Passed {
		t.Fatalf("ValidateBatch after attempt 2 pass = %+v, want Passed=true", res2)
	}
}

func TestWorkflowEngineAutoRetryExhaustedFinalizesAndFailsFast(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	h.Workflow.Engine.opts.RetryBaseBackoff = -1 // immediate for deterministic synchronous exhaustion test

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  e2e-mysql:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo ok"
`)
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "retry exhaust", "/acme/payment/app.go", "package payment\n")
	runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{ChangesetID: cs.Id, PatchsetID: ps.Id, Limit: 10})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%d, %v), want 1", len(runs), err)
	}

	// Attempt 1 fails with retryable infra_error -> schedules attempt 2.
	run1 := runs[0]
	c1, _, err := mem.Workflows.ClaimRunnerRun(ctx, run1.ID, "rnr_1", "rnr_1/i", "wls_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	exitNeg := -1
	_, err = mem.Workflows.FinishRunAndPromoteStaged(ctx, run1.ID, c1.ExecutionEpoch, "infra_error", "checkout_error", &exitNeg)
	if err != nil {
		t.Fatal(err)
	}
	fin1, _ := mem.Workflows.GetRun(ctx, run1.ID)
	h.Workflow.Engine.OnRunFinalized(ctx, fin1)

	inv1, _ := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
	if inv1.AttemptsUsed != 2 || inv1.CurrentRunID == run1.ID || inv1.Status != "active" {
		t.Fatalf("after attempt 1: inv = %+v, want attempts=2 active new current_run_id", inv1)
	}

	// Attempt 2 ALSO fails with infra_error -> retry budget exhausted -> finalizes invocation & check verdict.
	run2ID := inv1.CurrentRunID
	c2, _, err := mem.Workflows.ClaimRunnerRun(ctx, run2ID, "rnr_1", "rnr_1/i", "wls_2", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mem.Workflows.FinishRunAndPromoteStaged(ctx, run2ID, c2.ExecutionEpoch, "infra_error", "checkout_error", &exitNeg)
	if err != nil {
		t.Fatal(err)
	}
	fin2, _ := mem.Workflows.GetRun(ctx, run2ID)
	h.Workflow.Engine.OnRunFinalized(ctx, fin2)

	inv2, _ := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
	if inv2.AttemptsUsed != 2 || inv2.CurrentRunID != run2ID || inv2.Status != "infra_error" {
		t.Fatalf("after exhausted attempt 2: inv = %+v, want attempts=2 current=%s status=infra_error", inv2, run2ID)
	}

	validator := &ServiceBatchValidator{Changesets: h.Changeset, Checks: h.Check}
	res, err := validator.ValidateBatch(ctx, LandQueueKey{Account: "acme", Slice: "payment", TargetRef: storage.DefaultTargetRef}, []LandEntry{{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: ps.Id,
		WaitForChecks:             true,
		EditedPaths:               []string{"/acme/payment/app.go"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.PendingChecks || !strings.Contains(res.FailureReason, `required check "payment/e2e-mysql" status is errored`) {
		t.Fatalf("ValidateBatch after exhausted retries = %+v, want immediate errored failure", res)
	}
}

func TestWorkflowEngineAutoRetryPolicyAndNonRetryableGuards(t *testing.T) {
	cases := []struct {
		name       string
		policy     workflowspec.RetrySpec
		conclusion string
		reason     string
		wantRetry  bool
	}{
		{
			name:       "infra_checkout_error_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "checkout_error",
			wantRetry:  true,
		},
		{
			name:       "infra_lease_expired_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "lease_expired",
			wantRetry:  true,
		},
		{
			name:       "ordinary_test_failure_not_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 3, On: []string{"infra", "timeout", "network"}},
			conclusion: "failure",
			reason:     "exit_code",
			wantRetry:  false,
		},
		{
			name:       "config_error_not_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "config_error",
			wantRetry:  false,
		},
		{
			name:       "hosted_unavailable_not_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "hosted_unavailable",
			wantRetry:  false,
		},
		{
			name:       "assignment_error_not_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "assignment_error",
			wantRetry:  false,
		},
		{
			name:       "invalid_working_dir_not_retried",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "invalid_working_dir",
			wantRetry:  false,
		},
		{
			name:       "timeout_not_retried_under_infra_only",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			conclusion: "timed_out",
			reason:     "deadline_exceeded",
			wantRetry:  false,
		},
		{
			name:       "timeout_retried_under_timeout_policy",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"timeout"}},
			conclusion: "timed_out",
			reason:     "deadline_exceeded",
			wantRetry:  true,
		},
		{
			name:       "network_policy_retries_checkout_error",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"network"}},
			conclusion: "infra_error",
			reason:     "checkout_error",
			wantRetry:  true,
		},
		{
			name:       "network_policy_skips_temp_dir_error",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"network"}},
			conclusion: "infra_error",
			reason:     "temp_dir_error",
			wantRetry:  false,
		},
		{
			name:       "max_attempts_one_never_retries",
			policy:     workflowspec.RetrySpec{MaxAttempts: 1, On: []string{"infra"}},
			conclusion: "infra_error",
			reason:     "checkout_error",
			wantRetry:  false,
		},
		{
			name:       "empty_on_defaults_to_infra",
			policy:     workflowspec.RetrySpec{MaxAttempts: 2},
			conclusion: "infra_error",
			reason:     "checkout_error",
			wantRetry:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldAutoRetryRun(tc.policy, storage.WorkflowRunRecord{
				Conclusion: tc.conclusion,
				Reason:     tc.reason,
			})
			if got != tc.wantRetry {
				t.Fatalf("shouldAutoRetryRun(%+v, %s/%s) = %v, want %v", tc.policy, tc.conclusion, tc.reason, got, tc.wantRetry)
			}
		})
	}

	// Superseded patchset must NOT trigger an automatic retry for an obsolete attempt.
	t.Run("superseded_patchset_not_retried", func(t *testing.T) {
		ctx := subjectCtx("user_alice")
		mem, h := newSliceMemberHandlers(t)
		h.Workflow.Engine.opts.RetryBaseBackoff = -1
		sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
		baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  unit:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo ok"
`)
		cs, ps1 := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "supersede retry", "/acme/payment/app.go", "package payment\nconst V = 1\n")
		runs1, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{ChangesetID: cs.Id, PatchsetID: ps1.Id, Limit: 10})
		if err != nil || len(runs1) != 1 {
			t.Fatalf("ListRuns(ps1) = (%d, %v), want 1", len(runs1), err)
		}
		run1 := runs1[0]
		c1, _, err := mem.Workflows.ClaimRunnerRun(ctx, run1.ID, "rnr_1", "rnr_1/i", "wls_1", 0, time.Minute, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		exitNeg := -1
		if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, run1.ID, c1.ExecutionEpoch, "infra_error", "checkout_error", &exitNeg); err != nil {
			t.Fatal(err)
		}
		fin1, _ := mem.Workflows.GetRun(ctx, run1.ID)
		// Push patchset 2 before OnRunFinalized runs, superseding ps1.
		blob2, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("package payment\nconst V = 2\n"), Slice: sliceRef})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
			ChangesetId:  cs.Id,
			BaseCommitId: baseCommit,
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/acme/payment/app.go",
				BlobId:      blob2.GetBlobId(),
				ContentHash: blob2.GetContentHash(),
				Mode:        0o100644,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		h.Workflow.Engine.OnRunFinalized(ctx, fin1)

		inv1, _ := mem.Workflows.GetInvocation(ctx, run1.InvocationID)
		if inv1.AttemptsUsed != 1 || inv1.CurrentRunID != run1.ID {
			t.Fatalf("superseded patchset should not auto-retry: inv = %+v", inv1)
		}
	})
}

func TestWorkflowEngineAutoRetryPipelineChildStep(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	h.Workflow.Engine.opts.RetryBaseBackoff = -1

	wf := workflowspec.CompiledWorkflow{
		ID:           "payment/pipe",
		Account:      "acme",
		Folder:       "/acme/payment",
		ExecutorKind: workflowspec.ExecutorSteps,
		Retry:        workflowspec.RetrySpec{MaxAttempts: 3, On: []string{"infra"}},
		Steps: []workflowspec.CompiledStep{
			{
				ID:           "build",
				ExecutorKind: workflowspec.ExecutorBash,
				RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
				Bash:         &workflowspec.BashSpec{Run: "echo build"},
				Retry:        workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			},
			{
				ID:           "test",
				ExecutorKind: workflowspec.ExecutorBash,
				RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
				Bash:         &workflowspec.BashSpec{Run: "echo test"},
				Retry:        workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
			},
		},
	}
	specJSON, err := json.Marshal(wf)
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:rev_pipe_retry",
		AccountID:        "acme",
		WorkflowID:       wf.ID,
		CompiledSpecJSON: string(specJSON),
	}); err != nil {
		t.Fatal(err)
	}
	inv, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_pipe_retry",
		AccountID:      "acme",
		WorkflowID:     wf.ID,
		EventID:        "wev_pipe_retry",
		RevisionDigest: "sha256:rev_pipe_retry",
		MaxAttempts:    3,
	})
	if err != nil {
		t.Fatal(err)
	}
	dl := time.Now().UTC().Add(10 * time.Minute)
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_pipe_parent",
		AccountID:       "acme",
		WorkflowID:      wf.ID,
		InvocationID:    inv.ID,
		Attempt:         1,
		ExecutionEpoch:  1,
		Folder:          "/acme/payment",
		Action:          "steps",
		EventID:         "wev_pipe_retry",
		Phase:           "queued",
		ExecutionTarget: "hosted",
		TrustClass:      string(workflowspec.TrustClassHosted),
		Deadline:        &dl,
	}); err != nil {
		t.Fatal(err)
	}
	startedParent, _, err := mem.Workflows.StartHostedRun(ctx, "wrun_pipe_parent", "wls_pipe_parent", 0, 5*time.Minute)
	if err != nil {
		t.Fatalf("StartHostedRun(parent): %v", err)
	}
	if err := mem.Workflows.SetRunWaitingForSteps(ctx, startedParent.ID, startedParent.ExecutionEpoch, &dl); err != nil {
		t.Fatalf("SetRunWaitingForSteps: %v", err)
	}
	parent, _ := mem.Workflows.GetRun(ctx, startedParent.ID)
	inv, _ = mem.Workflows.GetInvocation(ctx, inv.ID)
	if err := h.Workflow.Engine.launchPipelineStep(ctx, parent, inv, wf, 0); err != nil {
		t.Fatalf("launchPipelineStep(0): %v", err)
	}
	children, err := mem.Workflows.ListChildRuns(ctx, parent.ID)
	if err != nil || len(children) != 1 || children[0].StepKey != "build" {
		t.Fatalf("expected initial build child step, got err=%v children=%+v", err, children)
	}
	build1 := children[0]

	// Step 1 ("build") attempt 1 fails with retryable infra_error/checkout_error.
	c1, _, err := mem.Workflows.ClaimRunnerRun(ctx, build1.ID, "rnr_1", "rnr_1/i", "wls_b1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	exitNeg := -1
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, build1.ID, c1.ExecutionEpoch, "infra_error", "checkout_error", &exitNeg); err != nil {
		t.Fatal(err)
	}
	finBuild1, _ := mem.Workflows.GetRun(ctx, build1.ID)
	h.Workflow.Engine.OnRunFinalized(ctx, finBuild1)

	// Parent pipeline must remain waiting (NOT failed!) and build attempt 2 must be queued via RetryChildStep.
	parentAfter, _ := mem.Workflows.GetRun(ctx, parent.ID)
	if parentAfter.Phase != "waiting" {
		t.Fatalf("parent phase after retryable child infra_error = %q, want waiting", parentAfter.Phase)
	}
	invAfter, _ := mem.Workflows.GetInvocation(ctx, parent.InvocationID)
	if invAfter.CurrentRunID != parent.ID || invAfter.AttemptsUsed != 2 {
		t.Fatalf("invocation after child step retry = (current=%q attempts=%d), want (%q, 2)", invAfter.CurrentRunID, invAfter.AttemptsUsed, parent.ID)
	}
	children, _ = mem.Workflows.ListChildRuns(ctx, parent.ID)
	if len(children) != 2 || children[1].StepKey != "build" || children[1].Attempt != 2 || children[1].RerunOf != build1.ID {
		t.Fatalf("children after build retry = %+v, want build attempt 2", children)
	}
	build2 := children[1]

	// Build attempt 2 succeeds -> advances to step 2 ("test").
	c2, _, err := mem.Workflows.ClaimRunnerRun(ctx, build2.ID, "rnr_1", "rnr_1/i", "wls_b2", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	exitZero := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, build2.ID, c2.ExecutionEpoch, "success", "", &exitZero); err != nil {
		t.Fatal(err)
	}
	finBuild2, _ := mem.Workflows.GetRun(ctx, build2.ID)
	h.Workflow.Engine.OnRunFinalized(ctx, finBuild2)

	children, _ = mem.Workflows.ListChildRuns(ctx, parent.ID)
	if len(children) != 3 || children[2].StepKey != "test" {
		t.Fatalf("children after build attempt 2 pass = %+v, want test step queued", children)
	}
	test1 := children[2]

	// Test step succeeds -> parent pipeline MUST finish as "success" (not poisoned by superseded build1!).
	c3, _, err := mem.Workflows.ClaimRunnerRun(ctx, test1.ID, "rnr_1", "rnr_1/i", "wls_t1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, test1.ID, c3.ExecutionEpoch, "success", "", &exitZero); err != nil {
		t.Fatal(err)
	}
	finTest1, _ := mem.Workflows.GetRun(ctx, test1.ID)
	h.Workflow.Engine.OnRunFinalized(ctx, finTest1)

	parentFinal, _ := mem.Workflows.GetRun(ctx, parent.ID)
	if parentFinal.Phase != "completed" || parentFinal.Conclusion != "success" {
		t.Fatalf("parent final = (phase=%q conclusion=%q), want (completed, success)", parentFinal.Phase, parentFinal.Conclusion)
	}
	invFinal, _ := mem.Workflows.GetInvocation(ctx, parent.InvocationID)
	if invFinal.Status != "success" {
		t.Fatalf("inv final status = %q, want success", invFinal.Status)
	}
}

func TestWorkflowEngineHandleSchedulerTickDispatchesDueDelayedRetry(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)

	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "tick-retry-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "p1"), 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	specJSON, _ := json.Marshal(workflowspec.CompiledWorkflow{
		ID:           "payment/check",
		Account:      "acme",
		Folder:       "/acme/payment",
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
		Bash:         &workflowspec.BashSpec{Run: "echo ok"},
		Retry:        workflowspec.RetrySpec{MaxAttempts: 2, On: []string{"infra"}},
	})
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:rev_tick_retry",
		AccountID:        "acme",
		WorkflowID:       "payment/check",
		CompiledSpecJSON: string(specJSON),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_tick_retry",
		AccountID:      "acme",
		WorkflowID:     "payment/check",
		EventID:        "wev_tick_retry",
		RevisionDigest: "sha256:rev_tick_retry",
		MaxAttempts:    2,
	}); err != nil {
		t.Fatal(err)
	}

	pastDue := time.Now().UTC().Add(-time.Second)
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_tick_retry_2",
		AccountID:       "acme",
		WorkflowID:      "payment/check",
		InvocationID:    "winv_tick_retry",
		Attempt:         2,
		ExecutionEpoch:  1,
		Folder:          "/acme/payment",
		Action:          "bash",
		EventID:         "wev_tick_retry",
		Phase:           "queued",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
		NextAttemptAt:   &pastDue,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.Workflow.Engine.HandleSchedulerTick(ctx, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick: %v", err)
	}

	select {
	case msg := <-conn.Send:
		ar := msg.GetAssignRuns()
		if ar == nil || len(ar.GetRuns()) != 1 || ar.GetRuns()[0].GetRunId() != "wrun_tick_retry_2" {
			t.Fatalf("unexpected assignment from HandleSchedulerTick: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for HandleSchedulerTick to dispatch due delayed retry")
	}
}

func TestWorkflowEngineRetryBackoffBounded(t *testing.T) {
	e := &WorkflowEngine{}
	want := []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for i, w := range want {
		if got := e.retryBackoff(i + 1); got != w {
			t.Fatalf("retryBackoff(%d) = %s, want %s", i+1, got, w)
		}
	}
}
