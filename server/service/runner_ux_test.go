package service

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
)

func TestMultiAccountRunnerDispatchAutoDiscoveryAndExposures(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	for _, org := range []string{"orgalpha", "orgbeta"} {
		if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: org}); err != nil {
			t.Fatalf("CreateOrganization(%s): %v", org, err)
		}
		homeRef := &corev1.SliceRef{Account: org, Slice: "home"}
		commitSliceFile(t, alice, h, mem, homeRef, "/"+org+"/.gitslice/workflows/ci-job.yaml", `version: 2
on: [manual]
runs_on:
  labels: [ci]
bash:
  container:
    image: alpine
  checkout: none
  run: "echo ok"
`)
	}
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(h.Workflow.Engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}

	// Register one runner under orgalpha with server-managed label "ci".
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: optionalSubject(alice), Account: "orgalpha", Name: "shared-t420", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: runner.GetId(), Labels: []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}

	// Enrolling the runner in orgbeta's account runner pool makes it visible and eligible for orgbeta.
	if _, err := h.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account: "orgbeta", RunnerId: runner.GetId(), Add: true,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}

	// Verify ListRunners(ForAccount: "orgbeta") includes the cross-account runner.
	listedBeta, err := h.Runner.ListRunners(alice, &corev1.ListRunnersRequest{ForAccount: "orgbeta"})
	if err != nil {
		t.Fatalf("ListRunners(orgbeta): %v", err)
	}
	foundBeta := false
	for _, r := range listedBeta.GetRunners() {
		if r.GetId() == runner.GetId() {
			foundBeta = true
		}
	}
	if !foundBeta {
		t.Fatalf("expected ListRunners(ForAccount=orgbeta) to include %s, got %+v", runner.GetId(), listedBeta.GetRunners())
	}

	// Queue one workflow run in orgalpha and one in orgbeta.
	trigAlpha, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "orgalpha", WorkflowId: "ci-job",
	})
	if err != nil || trigAlpha.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(orgalpha): (%+v, %v)", trigAlpha, err)
	}
	trigBeta, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "orgbeta", WorkflowId: "ci-job",
	})
	if err != nil || trigBeta.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(orgbeta): (%+v, %v)", trigBeta, err)
	}
	runAlphaID := trigAlpha.GetRun().GetId()
	runBetaID := trigBeta.GetRun().GetId()

	// Connect shared-t420 over RunnerService.Connect and verify push assignment claims
	// BOTH orgalpha and orgbeta runs via pool + account auto-discovery!
	connCtx, cancelConn := context.WithCancel(alice)
	defer cancelConn()
	// Ensure runner connects under orgalpha (matching registered runner via account).
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), "inst-shared-t420", 4)
	defer h.Runner.hub.UnregisterDaemon(conn)
	h.Runner.dispatchQueuedForRunner(connCtx, runner.GetId(), conn)

	assignedIDs := map[string]string{}
	deadline := time.After(2 * time.Second)
	for len(assignedIDs) < 2 {
		select {
		case msg := <-conn.Send:
			if ar := msg.GetAssignRuns(); ar != nil {
				for _, r := range ar.GetRuns() {
					assignedIDs[r.GetRunId()] = r.GetAccount()
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for both multi-account assignments; got %v", assignedIDs)
		}
	}
	if assignedIDs[runAlphaID] != "orgalpha" || assignedIDs[runBetaID] != "orgbeta" {
		t.Fatalf("unexpected multi-account assignments: %v (want %s->orgalpha, %s->orgbeta)", assignedIDs, runAlphaID, runBetaID)
	}
	// Disconnect shared-t420 so the next queued run remains queued for StandbyPoll to observe.
	h.Runner.hub.UnregisterDaemon(conn)

	// Queue another job in orgbeta and verify StandbyPoll sees Pending=true even
	// though the standby runner's own registered account is alice!
	trigBeta2, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "orgbeta", WorkflowId: "ci-job",
	})
	if err != nil || trigBeta2.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(orgbeta #2): (%+v, %v)", trigBeta2, err)
	}
	standbyResp, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name: "standby-shared", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("initial StandbyPoll: %v", err)
	}
	if standbyResp.GetPending() {
		t.Fatalf("unexposed standby runner should not see orgbeta pending yet")
	}
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: standbyResp.GetRunnerId(), Labels: []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels(standby-shared): %v", err)
	}
	if _, err := h.Runner.ExposeRunner(alice, &corev1.ExposeRunnerRequest{
		RunnerId: standbyResp.GetRunnerId(),
		Slice:    &corev1.SliceRef{Account: "orgbeta", Slice: "home"},
	}); err != nil {
		t.Fatalf("ExposeRunner(orgbeta/home): %v", err)
	}
	standbyResp2, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name: "standby-shared", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("exposed StandbyPoll: %v", err)
	}
	if !standbyResp2.GetPending() || standbyResp2.GetEligibleQueued() < 1 {
		t.Fatalf("expected StandbyPoll to report Pending=true (eligible>=1) for queued run %s in exposed account orgbeta, got %+v", trigBeta2.GetRun().GetId(), standbyResp2)
	}
}

func TestAccountLevelExposureAllowsForeignRunnerInAccountPoolAndListRunnersForAccount(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	bob := asUser(t, h, "user_bobby", "bobby")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "acmeorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	// Make acmeorg/home readable by bobby so bobby can expose his runner to acmeorg/home.
	homeRef := &corev1.SliceRef{Account: "acmeorg", Slice: "home"}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "acmeorg", Username: "bobby", Role: "reader",
	}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "acmeorg", Accept: true,
	}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}

	bobRunner, err := mem.Runners.RegisterRunner(bob, storage.RunnerInput{
		SubjectID: optionalSubject(bob), Account: "bobby", Name: "bob-box", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(bob): %v", err)
	}

	// Bob exposes bob-box to acmeorg/home (account-level exposure).
	if _, err := h.Runner.ExposeRunner(bob, &corev1.ExposeRunnerRequest{
		RunnerId: bobRunner.GetId(), Slice: homeRef,
	}); err != nil {
		t.Fatalf("ExposeRunner(acmeorg/home): %v", err)
	}

	// Plain ListRunners still hides bob-box from alice (preserves existing privacy invariant).
	plain, err := h.Runner.ListRunners(alice, &corev1.ListRunnersRequest{})
	if err != nil {
		t.Fatalf("ListRunners plain: %v", err)
	}
	for _, r := range plain.GetRunners() {
		if r.GetId() == bobRunner.GetId() {
			t.Fatalf("plain ListRunners should not include foreign exposed runner %s", bobRunner.GetId())
		}
	}

	// ListRunners with ForAccount="acmeorg" surfaces bob-box for org admin alice!
	forAcct, err := h.Runner.ListRunners(alice, &corev1.ListRunnersRequest{ForAccount: "acmeorg"})
	if err != nil {
		t.Fatalf("ListRunners(ForAccount=acmeorg): %v", err)
	}
	var seen *corev1.Runner
	for _, r := range forAcct.GetRunners() {
		if r.GetId() == bobRunner.GetId() {
			seen = r
		}
	}
	if seen == nil {
		t.Fatalf("expected ListRunners(ForAccount=acmeorg) to include exposed runner %s", bobRunner.GetId())
	}
	if seen.GetManageable() {
		t.Fatalf("expected foreign exposed runner Manageable=false, got true")
	}

	// Alice can now enroll bob's exposed runner in acmeorg's account runner pool.
	if _, err := h.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account: "acmeorg", RunnerId: bobRunner.GetId(), Add: true,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool(foreign exposed): %v", err)
	}
}

func TestQueuedWorkflowRunDiagnostics(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "diagorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "diagorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/diagorg/.gitslice/workflows/gpu-job.yaml", `version: 2
on: [manual]
runs_on:
  labels: [gpu]
bash:
  container:
    image: alpine
  checkout: none
  run: "echo gpu"
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(h.Workflow.Engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}

	trig, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "diagorg", WorkflowId: "gpu-job",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow: (%+v, %v)", trig, err)
	}
	runID := trig.GetRun().GetId()

	// Case 1: No runners anywhere -> actionable start hint.
	got1, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		t.Fatalf("GetRun #1: %v", err)
	}
	if !strings.Contains(got1.GetQueueReason(), "no online runner listening for account diagorg with runs_on [gpu]") {
		t.Fatalf("queue_reason #1 = %q", got1.GetQueueReason())
	}

	// Case 2: Caller has an online runner on ANOTHER account -> mentions it and suggests set-runner / expose.
	otherRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: optionalSubject(alice), Account: "alice", Name: "my-t420", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(other): %v", err)
	}
	got2, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		t.Fatalf("GetRun #2: %v", err)
	}
	if !strings.Contains(got2.GetQueueReason(), "my-t420 (alice)") || !strings.Contains(got2.GetQueueReason(), "gs account set-runner diagorg") {
		t.Fatalf("queue_reason #2 = %q", got2.GetQueueReason())
	}

	// Case 3: Online runner on diagorg without matching "gpu" label.
	orgRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: optionalSubject(alice), Account: "diagorg", Name: "cpu-box", Runtime: workflowRunnerRuntime, Version: "0.2.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(diagorg): %v", err)
	}
	got3, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		t.Fatalf("GetRun #3: %v", err)
	}
	if !strings.Contains(got3.GetQueueReason(), "online without matching label: cpu-box") {
		t.Fatalf("queue_reason #3 = %q", got3.GetQueueReason())
	}

	// Case 4: Matching runner exists on diagorg and is offline.
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: orgRunner.GetId(), Labels: []string{"gpu"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if err := mem.Runners.SetRunnerStatus(alice, orgRunner.GetId(), "offline"); err != nil {
		t.Fatalf("SetRunnerStatus(offline): %v", err)
	}
	got4, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: runID})
	if err != nil {
		t.Fatalf("GetRun #4: %v", err)
	}
	if !strings.Contains(got4.GetQueueReason(), "matching runner(s) offline: cpu-box") {
		t.Fatalf("queue_reason #4 = %q", got4.GetQueueReason())
	}

	// Case 5: Matching runner is online -> waiting for available runner (and ListRuns includes it too).
	if err := mem.Runners.SetRunnerStatus(alice, orgRunner.GetId(), "online"); err != nil {
		t.Fatalf("SetRunnerStatus(online): %v", err)
	}
	listResp, err := h.Workflow.ListRuns(alice, &corev1.ListRunsRequest{Account: "diagorg"})
	if err != nil || len(listResp.GetRuns()) != 1 {
		t.Fatalf("ListRuns = %+v, %v", listResp, err)
	}
	if !strings.Contains(listResp.GetRuns()[0].GetQueueReason(), "waiting for an available matching runner (cpu-box online)") {
		t.Fatalf("queue_reason #5 = %q", listResp.GetRuns()[0].GetQueueReason())
	}
	_ = otherRunner
}

func TestHandleWorkflowRunUpdateSuccessDoesNotPopulateErrorMessage(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")

	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "errorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "errorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/errorg/.gitslice/workflows/ok-job.yaml", `version: 2
on: [manual]
runs_on:
  labels: [ci]
bash:
  container:
    image: alpine
  checkout: none
  run: "echo ok"
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(h.Workflow.Engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: optionalSubject(alice), Account: "errorg", Name: "err-box", Runtime: workflowRunnerRuntime, Version: "0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: runner.GetId(), Labels: []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}

	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), "inst-err", 4)
	defer h.Runner.hub.UnregisterDaemon(conn)

	// 1. Succeeded run with summary="exit 0" (e.g. older runnerd) must NOT populate run.Error,
	//    while still persisting run metrics.
	trigOK, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "errorg", WorkflowId: "ok-job",
	})
	if err != nil || trigOK.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(ok): (%+v, %v)", trigOK, err)
	}
	okRunID := trigOK.GetRun().GetId()
	h.Runner.dispatchQueuedForRunner(alice, runner.GetId(), conn)
	var okAssign *corev1.WorkflowRunAssignment
	select {
	case msg := <-conn.Send:
		if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
			okAssign = ar.GetRuns()[0]
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ok assignment")
	}
	if okAssign == nil || okAssign.GetRunId() != okRunID {
		t.Fatalf("unexpected ok assignment: %+v", okAssign)
	}
	h.Runner.handleWorkflowRunUpdate(alice, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          okRunID,
		ExecutionEpoch: okAssign.GetExecutionEpoch(),
		ClientSeq:      1,
		Final:          true,
		Conclusion:     "success",
		ExitCode:       0,
		Summary:        "exit 0",
		Metrics:        &corev1.RunMetrics{SetupMs: 120, RunMs: 345},
	})

	gotOK, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: okRunID})
	if err != nil {
		t.Fatalf("GetRun(ok): %v", err)
	}
	if gotOK.GetPhase() != "completed" || gotOK.GetConclusion() != "success" {
		t.Fatalf("ok run = (phase=%q conclusion=%q), want completed/success", gotOK.GetPhase(), gotOK.GetConclusion())
	}
	if gotOK.GetError() != "" {
		t.Fatalf("succeeded run error = %q, want empty", gotOK.GetError())
	}
	if gotOK.GetMetrics() == nil || gotOK.GetMetrics().GetRunMs() != 345 || gotOK.GetMetrics().GetSetupMs() != 120 {
		t.Fatalf("succeeded run metrics = %+v, want setup_ms=120 run_ms=345", gotOK.GetMetrics())
	}

	// 2. Failed run must still preserve summary in run.Error alongside metrics.
	trigFail, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account: "errorg", WorkflowId: "ok-job",
	})
	if err != nil || trigFail.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(fail): (%+v, %v)", trigFail, err)
	}
	failRunID := trigFail.GetRun().GetId()
	h.Runner.dispatchQueuedForRunner(alice, runner.GetId(), conn)
	var failAssign *corev1.WorkflowRunAssignment
	failDeadline := time.After(2 * time.Second)
	for failAssign == nil {
		select {
		case msg := <-conn.Send:
			if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
				failAssign = ar.GetRuns()[0]
			}
		case <-failDeadline:
			t.Fatalf("timed out waiting for fail assignment")
		}
	}
	if failAssign.GetRunId() != failRunID {
		t.Fatalf("unexpected fail assignment: %+v", failAssign)
	}
	h.Runner.handleWorkflowRunUpdate(alice, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          failRunID,
		ExecutionEpoch: failAssign.GetExecutionEpoch(),
		ClientSeq:      1,
		Final:          true,
		Conclusion:     "failure",
		Reason:         "exit_1",
		ExitCode:       1,
		Summary:        "TestFoo failed",
		Metrics:        &corev1.RunMetrics{RunMs: 789},
	})

	gotFail, err := h.Workflow.GetRun(alice, &corev1.GetRunRequest{RunId: failRunID})
	if err != nil {
		t.Fatalf("GetRun(fail): %v", err)
	}
	if gotFail.GetError() != "TestFoo failed" {
		t.Fatalf("failed run error = %q, want %q", gotFail.GetError(), "TestFoo failed")
	}
	if gotFail.GetMetrics() == nil || gotFail.GetMetrics().GetRunMs() != 789 {
		t.Fatalf("failed run metrics = %+v, want run_ms=789", gotFail.GetMetrics())
	}
}
