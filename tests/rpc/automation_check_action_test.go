package rpc_test

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// TestRPCAutomationBashDaemonChecks: changeset-triggered v2 bash check
// workflows run on the slice's runner pool, finish when the runner reports
// WorkflowRunUpdate, and required checks gate submit.
func TestRPCAutomationBashDaemonChecks(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	workflowClient := corev1.NewWorkflowServiceClient(conn)
	checkClient := corev1.NewCheckServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "trig-ci", 0, nil)
	submitDirectFile(t, ctx, clients, "/acme/payment/.gitslice/config.yaml", `
version: 2
defaults:
  runs_on: pool
  container:
    image: alpine
checks:
  unit:
    required: true
    run: "echo unit"
  lint:
    required: false
    paths: ["**/*.go"]
    run: "echo lint"
`, "unified checks v2")

	runnerCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "trigger-ci-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatal(err)
	}

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/trig-ci/main.go", "package trigci\n", "trigger ci")
	assigned := map[string]*corev1.WorkflowRunAssignment{}
	deadline := time.Now().Add(20 * time.Second)
	for len(assigned) < 2 && time.Now().Before(deadline) {
		a := recvAssignedRun(t, stream, changesetID, patchsetID)
		assigned[a.GetWorkflowId()] = a
	}
	if assigned["payment/unit"] == nil || assigned["payment/lint"] == nil {
		t.Fatalf("runner got %v, want payment/unit and payment/lint", assigned)
	}

	unitRun, err := workflowClient.GetRun(ctx, &corev1.GetRunRequest{RunId: assigned["payment/unit"].GetRunId()})
	if err != nil || unitRun.GetPhase() != "running" || unitRun.GetWorkflowId() != "payment/unit" {
		t.Fatalf("workflow run = %v, %v", unitRun, err)
	}

	for i, a := range []*corev1.WorkflowRunAssignment{assigned["payment/unit"], assigned["payment/lint"]} {
		if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_RunUpdate{RunUpdate: &corev1.WorkflowRunUpdate{
			RunId:          a.GetRunId(),
			ExecutionEpoch: a.GetExecutionEpoch(),
			LeaseId:        a.GetLeaseId(),
			Phase:          "completed",
			Conclusion:     "success",
			ExitCode:       0,
			ClientSeq:      int64(i + 1),
			Final:          true,
			LogChunk:       "ok\n",
			Stream:         "stdout",
		}}}); err != nil {
			t.Fatal(err)
		}
		recvWorkflowRunAck(t, stream, a.GetRunId(), int64(i+1))
	}

	waitForCheckVerdictStatus(t, ctx, checkClient, changesetID, patchsetID, "payment/unit", "passed")
	waitForCheckVerdictStatus(t, ctx, checkClient, changesetID, patchsetID, "payment/lint", "passed")

	unitRun, err = workflowClient.GetRun(ctx, &corev1.GetRunRequest{RunId: assigned["payment/unit"].GetRunId()})
	if err != nil || unitRun.GetPhase() != "completed" || unitRun.GetConclusion() != "success" {
		t.Fatalf("workflow run after completion = %v, %v", unitRun, err)
	}
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: changesetID}); err != nil {
		t.Fatalf("submit: %v", err)
	}
}
