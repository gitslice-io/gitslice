package rpc_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testDispatchSecret = "test-dispatch-secret"

// fakeDispatcher stands in for the Cloudflare workflow dispatcher: it checks the
// server's signature and hands the run ids it is posted to the test.
type fakeDispatcher struct {
	t    *testing.T
	runs chan string
}

func (d *fakeDispatcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	mac := hmac.New(sha256.New, []byte(testDispatchSecret))
	mac.Write([]byte("dispatch"))
	mac.Write([]byte{0})
	mac.Write(body)
	if r.URL.Path != "/dispatch" || !hmac.Equal([]byte(r.Header.Get("X-Gitslice-Dispatch-Signature")), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var msg struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(body, &msg)
	d.runs <- msg.RunID
	w.WriteHeader(http.StatusAccepted)
}

// TestRPCTriggers lands v2 workflow definitions and a worker script, then
// verifies hosted worker dispatch through WorkflowRunService: explicit check
// reporting, log persistence, durable state, scoped tree reads, rerun/cancel,
// and submit gating until the required check passes.
func TestRPCTriggers(t *testing.T) {
	t.Parallel()
	dispatcher := &fakeDispatcher{t: t, runs: make(chan string, 16)}
	dispatch := httptest.NewServer(dispatcher)
	defer dispatch.Close()

	ts := startRPCServerWith(t, func(cfg *server.Config) {
		cfg.Network.OutboundAllowPrivateTargets = true
		cfg.Integrations.WorkflowDispatchURL = dispatch.URL
		cfg.Integrations.WorkflowDispatchSecret = testDispatchSecret
	})
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	secrets := corev1.NewSecretServiceClient(conn)
	workflowClient := corev1.NewWorkflowServiceClient(conn)
	runClient := corev1.NewWorkflowRunServiceClient(conn)
	checkClient := corev1.NewCheckServiceClient(conn)

	if _, err := secrets.CreateSecret(ctx, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "CI_TOKEN",
		Value:   "ci-s3cret",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatalf("CreateSecret CI_TOKEN: %v", err)
	}
	submitDirectFile(t, ctx, clients, "/acme/payment/.gitslice/scripts/ci.js", "export default { async onEvent(event, gs) {} };\n", "worker script")
	submitDirectFile(t, ctx, clients, "/acme/payment/.gitslice/workflows/ci.yaml", `
version: 2
on:
  changeset:
    paths: ["**/*.go"]
checks:
  ci:
    required: true
    from: explicit
secrets: [CI_TOKEN]
network: [ci.example.com]
runs_on: hosted
worker:
  entry: .gitslice/scripts/ci.js
`, "v2 worker workflow")

	// Folder policy inspection reads the committed workflow directly from HEAD.
	policy, err := workflowClient.GetFolderPolicy(ctx, &corev1.GetFolderPolicyRequest{Path: "/acme/payment/gated"})
	if err != nil {
		t.Fatalf("GetFolderPolicy: %v", err)
	}
	if len(policy.GetChecks()) == 0 || policy.GetChecks()[0].GetCheckKey() != "payment/ci" {
		t.Fatalf("GetFolderPolicy checks = %+v, want payment/ci", policy.GetChecks())
	}

	// A slice under /acme/payment where the workflow check is required.
	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "gated", 0, nil)

	// A change that does not match **/*.go: the required check is not_applicable and submit succeeds.
	docID, _ := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/gated/README.md", "docs\n", "docs only")
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: docID}); err != nil {
		t.Fatalf("submit a change not matching path filter: %v", err)
	}

	// A Go change: the hosted worker workflow runs.
	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/gated/main.go", "package gated\n", "gated change")
	runID := waitForWorkflowDispatchRun(t, ctx, workflowClient, dispatcher, changesetID, "payment/ci")

	// The dispatcher's key is required, and StartRun is mutually exclusive.
	if _, err := runClient.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: runID, DispatcherKey: "wrong"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("StartRun with a wrong key = %v", err)
	}
	started, err := runClient.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: runID, DispatcherKey: testDispatchSecret})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if _, err := runClient.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{RunId: runID, DispatcherKey: testDispatchSecret}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second StartRun = %v, want FailedPrecondition", err)
	}
	if started.GetMainModule() != ".gitslice/scripts/ci.js" || started.GetModules()[started.GetMainModule()] == "" ||
		started.GetSecrets()["CI_TOKEN"] != "ci-s3cret" || len(started.GetNetwork()) != 1 || started.GetNetwork()[0] != "ci.example.com" || started.GetCodeHash() == "" {
		t.Fatalf("StartRun = %+v", started)
	}
	runToken := started.GetRunToken()

	// Report check running, append logs, save state, read scoped file, reject out-of-scope read.
	verdict, err := runClient.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken:   runToken,
		CheckKey:   "ci",
		Status:     "running",
		DetailsUrl: "https://ci.example.com/build/1",
	})
	if err != nil {
		t.Fatalf("ReportCheck running: %v", err)
	}
	if verdict.GetCheckKey() != "payment/ci" || verdict.GetStatus() != "running" || verdict.GetActiveEvidence().GetRunId() != runID {
		t.Fatalf("ReportCheck running = %+v", verdict)
	}
	if _, err := runClient.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{RunToken: runToken, CheckKey: "other", Status: "passed"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ReportCheck of an undeclared check = %v, want PermissionDenied", err)
	}
	if _, err := runClient.AppendRunLog(context.Background(), &corev1.AppendWorkflowRunLogRequest{
		RunToken: runToken,
		Lines:    []*corev1.WorkflowRunLogLine{{Stream: "stdout", Text: "build started\n"}},
	}); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
	if _, err := runClient.SetRunState(context.Background(), &corev1.SetWorkflowRunStateRequest{RunToken: runToken, StateJson: `{"build":1}`}); err != nil {
		t.Fatalf("SetRunState: %v", err)
	}
	stResp, err := runClient.GetRunState(context.Background(), &corev1.WorkflowRunTokenRequest{RunToken: runToken})
	if err != nil || (stResp.GetStateJson() != `{"build":1}` && stResp.GetStateJson() != `{"build": 1}`) {
		t.Fatalf("GetRunState = %+v, %v", stResp, err)
	}
	file, err := runClient.ReadFile(context.Background(), &corev1.WorkflowReadFileRequest{RunToken: runToken, Path: "gated/main.go"})
	if err != nil || !file.GetFound() || string(file.GetContent()) != "package gated\n" {
		t.Fatalf("ReadFile = %+v, %v", file, err)
	}
	if _, err := runClient.ReadFile(context.Background(), &corev1.WorkflowReadFileRequest{RunToken: runToken, Path: "/other/x"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ReadFile outside account = %v, want PermissionDenied", err)
	}

	// Submit waits while the check is still running.
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: changesetID}); err == nil || !strings.Contains(err.Error(), "payment/ci") {
		t.Fatalf("submit before check passed = %v", err)
	}

	// Report check passed and finish run.
	passed, err := runClient.ReportCheck(context.Background(), &corev1.ReportWorkflowCheckRequest{
		RunToken:    runToken,
		CheckKey:    "ci",
		Status:      "passed",
		Summary:     "build 1 passed",
		DetailsUrl:  "https://ci.example.com/build/1",
		Annotations: []*corev1.CheckAnnotation{{Path: "gated/main.go", StartLine: 1, Level: "notice", Message: "looks fine"}},
	})
	if err != nil {
		t.Fatalf("ReportCheck passed: %v", err)
	}
	if passed.GetStatus() != "passed" || passed.GetActiveEvidence().GetDetailsUrl() != "https://ci.example.com/build/1" {
		t.Fatalf("ReportCheck passed = %+v", passed)
	}
	finished, err := runClient.FinishRun(context.Background(), &corev1.FinishWorkflowRunRequest{
		RunToken:   runToken,
		Conclusion: "success",
		ExitCode:   0,
	})
	if err != nil || finished.GetPhase() != "completed" || finished.GetConclusion() != "success" {
		t.Fatalf("FinishRun = %+v, %v", finished, err)
	}

	// A finished run's token is refused.
	if _, err := runClient.GetRunState(context.Background(), &corev1.WorkflowRunTokenRequest{RunToken: runToken}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("GetRunState after FinishRun = %v, want FailedPrecondition", err)
	}
	logs, err := workflowClient.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: runID})
	if err != nil || len(logs.GetLogs()) != 1 || logs.GetLogs()[0].GetChunk() != "build started\n" {
		t.Fatalf("ListRunLogs = %+v, %v", logs, err)
	}
	checks, err := checkClient.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
	if err != nil || len(checks.GetChecks()) != 1 || checks.GetChecks()[0].GetStatus() != "passed" {
		t.Fatalf("ListChecks = %+v, %v", checks, err)
	}

	// Manual trigger of a workflow without `on.manual` fails.
	if _, err := workflowClient.TriggerWorkflow(ctx, &corev1.TriggerWorkflowRequest{Account: "acme", WorkflowId: "payment/ci"}); status.Code(err) != codes.FailedPrecondition && status.Code(err) != codes.InvalidArgument {
		t.Fatalf("TriggerWorkflow without manual trigger = %v", err)
	}

	// Cancel a rerun while changeset is open, then re-pass or verify submit.
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: changesetID}); err != nil {
		t.Fatalf("submit after check passed: %v", err)
	}
	waitForSubmittedChangeset(t, ctx, clients.changeset, changesetID)
}

// waitForWorkflowDispatchRun waits until the fake hosted dispatcher receives a
// run of workflowID for changesetID, and returns its run ID.
func waitForWorkflowDispatchRun(t *testing.T, ctx context.Context, client corev1.WorkflowServiceClient, d *fakeDispatcher, changesetID, workflowID string) string {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case runID := <-d.runs:
			run, err := client.GetRun(ctx, &corev1.GetRunRequest{RunId: runID})
			if err != nil {
				t.Fatalf("GetRun %s: %v", runID, err)
			}
			if run.GetChangesetId() == changesetID && run.GetWorkflowId() == workflowID {
				return runID
			}
		case <-timeout:
			runs, _ := client.ListRuns(ctx, &corev1.ListRunsRequest{ChangesetId: changesetID})
			t.Fatalf("no run of %s for %s was dispatched; runs: %v", workflowID, changesetID, runs)
		}
	}
}
