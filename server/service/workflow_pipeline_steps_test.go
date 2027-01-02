package service

import (
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
)

func TestMultiStepPreDeployPipelineRoutesPoolThenProdVMAndGatesOnFailure(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "pipeorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "pipeorg", Slice: "home"}

	commitSliceFile(t, alice, h, mem, homeRef, "/pipeorg/.gitslice/config.yaml", `version: 2
services:
  postgres:
    image: postgres:16
    env:
      POSTGRES_HOST_AUTH_METHOD: trust
    ready: "pg_isready -U postgres -h 127.0.0.1"
`)
	commitSliceFile(t, alice, h, mem, homeRef, "/pipeorg/.gitslice/workflows/deploy-server.yaml", `version: 2
on:
  manual:
    roles: [admin, writer]
egress: direct
timeout: 45m
steps:
  - id: e2e-postgres
    runs_on: pool
    egress: offline
    timeout: 15m
    bash:
      checkout: folder
      container:
        image: golang:1.24
        services: [postgres]
      run: "go test ./postgres"
  - id: deploy
    runs_on:
      self_hosted: [prod-vm]
      host_exec: true
    egress: direct
    timeout: 10m
    bash:
      checkout: folder
      run: "sudo /opt/gitslice/bin/activate.sh"
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(h.Workflow.Engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}

	// Connect pool runner (t420, no host_exec, in account pool) and deploy runner (prod-vm, host_exec, NOT in pool).
	poolConn := openReconnectRunnerStream(t, alice, h, &corev1.RegisterRunner{
		Name:               "t420-pool",
		Runtime:            workflowRunnerRuntime,
		Version:            "0.5.6",
		InstanceId:         "inst-pool-1",
		Concurrency:        2,
		AllowHostExec:      false,
		ActiveRunsReported: true,
		Metadata: &corev1.RunnerMetadata{
			Os:            "linux",
			Arch:          "amd64",
			AllowHostExec: false,
			Concurrency:   2,
		},
	})
	defer poolConn.close(t)
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: poolConn.runnerID,
		Labels:   []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels(pool): %v", err)
	}
	if _, err := h.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account:  "pipeorg",
		RunnerId: poolConn.runnerID,
		Add:      true,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}

	prodConn := openReconnectRunnerStream(t, alice, h, &corev1.RegisterRunner{
		Name:               "prod-vm",
		Runtime:            workflowRunnerRuntime,
		Version:            "0.5.6",
		InstanceId:         "inst-prod-1",
		Concurrency:        1,
		AllowHostExec:      true,
		ActiveRunsReported: true,
		Metadata: &corev1.RunnerMetadata{
			Os:            "linux",
			Arch:          "amd64",
			AllowHostExec: true,
			Concurrency:   1,
		},
	})
	defer prodConn.close(t)
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: prodConn.runnerID,
		Labels:   []string{"prod-vm"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels(prod-vm): %v", err)
	}
	if _, err := h.Runner.ExposeRunner(alice, &corev1.ExposeRunnerRequest{
		RunnerId: prodConn.runnerID,
		Slice:    homeRef,
	}); err != nil {
		t.Fatalf("ExposeRunner(prod-vm): %v", err)
	}

	finishStep := func(conn *reconnectTestStream, a *corev1.WorkflowRunAssignment, conclusion string, exitCode int32) {
		t.Helper()
		conn.stream.in <- &corev1.RunnerMessage{
			Payload: &corev1.RunnerMessage_RunUpdate{
				RunUpdate: &corev1.WorkflowRunUpdate{
					RunId:          a.GetRunId(),
					ExecutionEpoch: a.GetExecutionEpoch(),
					LeaseId:        a.GetLeaseId(),
					ClientSeq:      1,
					Final:          true,
					Conclusion:     conclusion,
					ExitCode:       exitCode,
				},
			},
		}
		waitForRunAck(t, conn.stream, a.GetRunId(), 1)
	}

	waitRootCompleted := func(rootID, wantConclusion string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			r, err := mem.Workflows.GetRun(alice, rootID)
			if err == nil && r.Phase == "completed" {
				if r.Conclusion != wantConclusion {
					t.Fatalf("root run %s conclusion = %q, want %q (reason=%q)", rootID, r.Conclusion, wantConclusion, r.Reason)
				}
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		r, _ := mem.Workflows.GetRun(alice, rootID)
		t.Fatalf("timed out waiting for root run %s to complete with %q; got %+v", rootID, wantConclusion, r)
	}

	// 1. E2E failure must gate deployment: step 1 runs on pool runner, fails, and prod-vm NEVER receives step 2.
	trigFail, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "pipeorg",
		WorkflowId: "deploy-server",
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow(fail case): %v", err)
	}
	step1Fail := waitForAssignedRuns(t, poolConn.stream, 1)[0]
	assertNoAssignedRuns(t, prodConn.stream, 100*time.Millisecond)
	if !strings.Contains(step1Fail.GetCommand(), "go test ./postgres") || step1Fail.GetHostExec() || step1Fail.GetEgress() != "offline" || step1Fail.GetNetwork() {
		t.Fatalf("unexpected step1 assignment: cmd=%q host_exec=%v egress=%q network=%v", step1Fail.GetCommand(), step1Fail.GetHostExec(), step1Fail.GetEgress(), step1Fail.GetNetwork())
	}
	if len(step1Fail.GetServices()) != 1 || step1Fail.GetServices()[0].GetName() != "postgres" {
		t.Fatalf("step1 services = %+v, want [postgres]", step1Fail.GetServices())
	}

	finishStep(poolConn, step1Fail, "failure", 1)
	waitRootCompleted(trigFail.GetRun().GetId(), "failure")
	assertNoAssignedRuns(t, prodConn.stream, 150*time.Millisecond)

	// 2. E2E success advances to step 2 on prod-vm with host_exec=true and egress=direct.
	trigPass, err := h.Workflow.TriggerWorkflow(alice, &corev1.TriggerWorkflowRequest{
		Account:    "pipeorg",
		WorkflowId: "deploy-server",
	})
	if err != nil {
		t.Fatalf("TriggerWorkflow(pass case): %v", err)
	}
	step1Pass := waitForAssignedRuns(t, poolConn.stream, 1)[0]
	assertNoAssignedRuns(t, prodConn.stream, 100*time.Millisecond)
	finishStep(poolConn, step1Pass, "success", 0)

	step2Deploy := waitForAssignedRuns(t, prodConn.stream, 1)[0]
	assertNoAssignedRuns(t, poolConn.stream, 100*time.Millisecond)
	if !strings.Contains(step2Deploy.GetCommand(), "activate.sh") || !step2Deploy.GetHostExec() || step2Deploy.GetEgress() != "direct" || !step2Deploy.GetNetwork() {
		t.Fatalf("unexpected step2 deploy assignment: cmd=%q host_exec=%v egress=%q network=%v", step2Deploy.GetCommand(), step2Deploy.GetHostExec(), step2Deploy.GetEgress(), step2Deploy.GetNetwork())
	}
	if len(step2Deploy.GetServices()) != 0 {
		t.Fatalf("step2 deploy should not attach postgres service: %+v", step2Deploy.GetServices())
	}

	finishStep(prodConn, step2Deploy, "success", 0)
	waitRootCompleted(trigPass.GetRun().GetId(), "success")
}
