package rpc_test

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/postgres"
	"gitslice.io/gitslice/server/storage"
)

func TestRPCCheckRunPassingResultSatisfiesSubmitGate(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	checks := corev1.NewCheckServiceClient(conn)
	workflows := corev1.NewWorkflowServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "check-run-pass", 0, []string{"unit"})
	runnerCtx, cancelRunner := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "check-run-pass-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/check-run-pass/change.go", "package checkrunpass\nconst V = 1\n", "check run pass")
	assign := recvAssignedRun(t, stream, changesetID, patchsetID)
	if assign.GetWorkflowId() != "payment/check-run-pass/unit" {
		t.Fatalf("assigned workflow = %q, want payment/check-run-pass/unit", assign.GetWorkflowId())
	}

	_, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: patchsetID,
	})
	assertSubmitBlocked(t, err, `required check "payment/check-run-pass/unit"`)

	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_RunUpdate{RunUpdate: &corev1.WorkflowRunUpdate{
		RunId:          assign.GetRunId(),
		ExecutionEpoch: assign.GetExecutionEpoch(),
		LeaseId:        assign.GetLeaseId(),
		Phase:          "completed",
		Conclusion:     "success",
		ExitCode:       0,
		LogChunk:       "unit ok\n",
		Stream:         "stdout",
		ClientSeq:      1,
		Final:          true,
		Summary:        "unit ok",
	}}}); err != nil {
		t.Fatal(err)
	}
	recvWorkflowRunAck(t, stream, assign.GetRunId(), 1)

	verdict := waitForCheckVerdictStatus(t, ctx, checks, changesetID, patchsetID, "payment/check-run-pass/unit", "passed")
	if verdict.GetActiveEvidence().GetRunId() != assign.GetRunId() {
		t.Fatalf("verdict = %+v, want run_id=%s", verdict, assign.GetRunId())
	}

	got, err := workflows.GetRun(ctx, &corev1.GetRunRequest{RunId: assign.GetRunId()})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetId() != assign.GetRunId() || got.GetChangesetId() != changesetID || got.GetPhase() != "completed" || got.GetConclusion() != "success" {
		t.Fatalf("GetRun = %+v, want completed/success", got)
	}
	logs, err := workflows.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: assign.GetRunId()})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.GetLogs()) != 1 || logs.GetLogs()[0].GetStream() != "stdout" || logs.GetLogs()[0].GetChunk() != "unit ok\n" {
		t.Fatalf("ListRunLogs = %+v, want single stdout chunk", logs.GetLogs())
	}

	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: patchsetID,
	}); err != nil {
		t.Fatal(err)
	}
	waitForSubmittedChangeset(t, ctx, clients.changeset, changesetID)
}

func TestRPCCheckRunFailedResultKeepsSubmitBlocked(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	checks := corev1.NewCheckServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "check-run-fail", 0, []string{"unit"})
	runnerCtx, cancelRunner := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "check-run-fail-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/check-run-fail/change.go", "package checkrunfail\nconst V = 1\n", "check run fail")
	assign := recvAssignedRun(t, stream, changesetID, patchsetID)
	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_RunUpdate{RunUpdate: &corev1.WorkflowRunUpdate{
		RunId:          assign.GetRunId(),
		ExecutionEpoch: assign.GetExecutionEpoch(),
		LeaseId:        assign.GetLeaseId(),
		Phase:          "completed",
		Conclusion:     "failure",
		ExitCode:       1,
		LogChunk:       "unit failed\n",
		Stream:         "stderr",
		ClientSeq:      1,
		Final:          true,
		Summary:        "unit failed",
	}}}); err != nil {
		t.Fatal(err)
	}
	recvWorkflowRunAck(t, stream, assign.GetRunId(), 1)
	waitForCheckVerdictStatus(t, ctx, checks, changesetID, patchsetID, "payment/check-run-fail/unit", "failed")

	_, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: patchsetID,
	})
	assertSubmitBlocked(t, err, `required check "payment/check-run-fail/unit" status is failed`)
	assertChangesetBlockedReason(t, ctx, clients.changeset, changesetID, `required check "payment/check-run-fail/unit" status is failed`)
}

func openRPCWorkflowStore(t *testing.T, ts *testRPCServer) storage.WorkflowV2Store {
	t.Helper()
	db, err := postgres.Open(context.Background(), databaseURLWithSearchPath(t, ts.databaseURL, ts.schema))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db.Workflows()
}

// A workflow run names the runner that ran it by the name the runner is shown by,
// and follows a rename.
func TestRPCCheckRunShowsItsDaemonByName(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	workflows := corev1.NewWorkflowServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)

	streamCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stream, runnerID := registerTestRunner(t, streamCtx, runners, "ci-runner")

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "check-run-daemon-name", 0, []string{"unit"})
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/check-run-daemon-name/change.go", "package daemonname\nconst V = 1\n", "check run daemon name")
	assign := recvAssignedRun(t, stream, changesetID, patchsetID)

	shown := func() string {
		t.Helper()
		list, err := workflows.ListRuns(ctx, &corev1.ListRunsRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
		if err != nil || len(list.GetRuns()) == 0 {
			t.Fatalf("ListRuns = %v, %v", list, err)
		}
		var matched *corev1.WorkflowRun
		for _, r := range list.GetRuns() {
			if r.GetId() == assign.GetRunId() {
				matched = r
			}
		}
		if matched == nil {
			t.Fatalf("ListRuns missing run %q: %v", assign.GetRunId(), list)
		}
		got, err := workflows.GetRun(ctx, &corev1.GetRunRequest{RunId: assign.GetRunId()})
		if err != nil || got.GetAssignedRunnerId() != runnerID || got.GetAssignedRunnerName() != matched.GetAssignedRunnerName() {
			t.Fatalf("GetRun = %+v, %v; ListRuns shows %q", got, err, matched.GetAssignedRunnerName())
		}
		return got.GetAssignedRunnerName()
	}
	if got := shown(); got != "ci-runner" {
		t.Fatalf("runner shown on the run = %q", got)
	}
	if _, err := runners.RenameRunner(ctx, &corev1.RenameRunnerRequest{RunnerId: runnerID, DisplayName: "Main CI"}); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got != "Main CI" {
		t.Fatalf("runner shown on the run after a rename = %q", got)
	}
}

func waitForCheckVerdictStatus(t *testing.T, ctx context.Context, checks corev1.CheckServiceClient, changesetID, patchsetID, checkKey, wantStatus string) *corev1.CheckVerdict {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last *corev1.ListChecksResponse
	for time.Now().Before(deadline) {
		resp, err := checks.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
		if err == nil {
			last = resp
			for _, v := range resp.GetChecks() {
				if v.GetCheckKey() == checkKey && (wantStatus == "" || v.GetStatus() == wantStatus) {
					return v
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for check %q status=%q on %s/%s; last=%+v", checkKey, wantStatus, changesetID, patchsetID, last)
	return nil
}
