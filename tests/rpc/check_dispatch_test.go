package rpc_test

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/postgres"
)

func registerTestRunner(t *testing.T, ctx context.Context, runners corev1.RunnerServiceClient, name string) (corev1.RunnerService_ConnectClient, string) {
	t.Helper()
	stream, err := runners.Connect(ctx)
	if err != nil {
		t.Fatalf("RunnerService.Connect: %v", err)
	}
	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{
		Name:              name,
		Runtime:           "workflow",
		Version:           "0.0.1",
		ContainerRuntimes: []string{"podman"},
		AllowHostExec:     true,
		Concurrency:       4,
	}}}); err != nil {
		t.Fatalf("send RegisterRunner: %v", err)
	}
	reg, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv RunnerRegistered: %v", err)
	}
	runnerID := reg.GetRegistered().GetRunnerId()
	if runnerID == "" {
		t.Fatalf("registered message missing runner id: %#v", reg)
	}
	return stream, runnerID
}

func TestRPCFullTreeRunnerDispatchSatisfiesSubmitGate(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "ci-dispatch", 0, nil)
	submitAcmeRootChecksFile(t, ctx, clients, `
version: 2
checks:
  root-required:
    required: true
    runs_on: pool
    container:
      image: alpine
    run: "echo root"
`)

	runnerCtx, cancelRunner := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "ci-dispatch-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{
		Slice:    sliceRef,
		RunnerId: runnerID,
	}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/ci-dispatch/change.go", "package cidispatch\nconst V = 1\n", "ci dispatch")
	assign := recvAssignedRun(t, stream, changesetID, patchsetID)
	if assign.GetResultTreeId() == "" {
		t.Fatalf("WorkflowRunAssignment missing result_tree_id: %#v", assign)
	}
	if assign.GetSlice() == nil || assign.GetSlice().GetAccount() != "acme" || assign.GetSlice().GetSlice() != "ci-dispatch" {
		t.Fatalf("WorkflowRunAssignment slice context = %#v", assign)
	}
	if assign.GetRunId() == "" || assign.GetWorkflowId() != "root-required" || assign.GetCommand() != "echo root" {
		t.Fatalf("WorkflowRunAssignment = %#v, want root-required", assign)
	}

	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_RunUpdate{RunUpdate: &corev1.WorkflowRunUpdate{
		RunId:          assign.GetRunId(),
		ExecutionEpoch: assign.GetExecutionEpoch(),
		LeaseId:        assign.GetLeaseId(),
		Phase:          "completed",
		Conclusion:     "success",
		ExitCode:       0,
		LogChunk:       "root ok\n",
		Stream:         "stdout",
		ClientSeq:      1,
		Final:          true,
		Summary:        "root ok",
	}}}); err != nil {
		t.Fatalf("send WorkflowRunUpdate: %v", err)
	}
	recvWorkflowRunAck(t, stream, assign.GetRunId(), 1)
	checks := corev1.NewCheckServiceClient(conn)
	waitForCheckVerdictStatus(t, ctx, checks, changesetID, patchsetID, "root-required", "passed")

	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: patchsetID,
	}); err != nil {
		t.Fatalf("SubmitChangeset after ci pass: %v", err)
	}
	waitForSubmittedChangeset(t, ctx, clients.changeset, changesetID)
}

// TestRPCSecretsReachChecksByFolder: a check gets the secrets that apply at
// the folder of the config.yaml that defines it, with the longest path winning.
func TestRPCSecretsReachChecksByFolder(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	workflows := corev1.NewWorkflowServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "ci-secret-dispatch", 0, nil)
	submitDirectFile(t, ctx, clients, "/acme/payment/ci-secret-dispatch/.gitslice/config.yaml", `
version: 2
checks:
  nested:
    runs_on: pool
    container:
      image: alpine
    secrets: [CI_TOKEN, SHARED_TOKEN, ACCOUNT_TOKEN, DEPLOY_TOKEN]
    run: "echo nested"
`, "nested checks")
	submitAcmeRootChecksFile(t, ctx, clients, `
version: 2
checks:
  secret-required:
    required: true
    runs_on: pool
    container:
      image: alpine
    secrets: [ACCOUNT_TOKEN, DEPLOY_TOKEN]
    run: "echo secret"
    env:
      CI_TOKEN: declared
      PLAIN_ENV: plain
  child-secret-denied:
    runs_on: pool
    container:
      image: alpine
    secrets: [SHARED_TOKEN]
    run: "echo should-not-run"
`)

	runnerCtx, cancelRunner := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "ci-secret-dispatch-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{
		Slice:    sliceRef,
		RunnerId: runnerID,
	}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	// The slice call puts CI_TOKEN on the slice's folder.
	if _, err := slices.SetSliceSecret(ctx, &corev1.SetSliceSecretRequest{
		Slice: sliceRef,
		Name:  "CI_TOKEN",
		Value: "super-secret",
	}); err != nil {
		t.Fatalf("SetSliceSecret: %v", err)
	}
	list, err := slices.ListSliceSecrets(ctx, &corev1.ListSliceSecretsRequest{Slice: sliceRef})
	if err != nil {
		t.Fatalf("ListSliceSecrets: %v", err)
	}
	if len(list.Names) != 1 || list.Names[0] != "CI_TOKEN" {
		t.Fatalf("ListSliceSecrets names = %#v, want CI_TOKEN only", list.Names)
	}
	if strings.Contains(list.String(), "super-secret") {
		t.Fatal("ListSliceSecrets returned a secret value")
	}

	secrets := corev1.NewSecretServiceClient(conn)
	for _, req := range []*corev1.CreateSecretRequest{
		{Account: "acme", Name: "SHARED_TOKEN", Value: "shared-secret", Scope: &corev1.SecretScope{Paths: []string{"/acme/payment/ci-secret-dispatch", "/acme/web"}}},
		// all_slices still means the account root.
		{Account: "acme", Name: "ACCOUNT_TOKEN", Value: "account-secret", Scope: &corev1.SecretScope{AllSlices: true}},
		{Account: "acme", Name: "DEPLOY_TOKEN", Value: "deploy-root", Scope: &corev1.SecretScope{Paths: []string{"/acme"}}},
		{Account: "acme", Name: "DEPLOY_TOKEN", Value: "deploy-nested", Scope: &corev1.SecretScope{Paths: []string{"/acme/payment"}}},
	} {
		if _, err := secrets.CreateSecret(ctx, req); err != nil {
			t.Fatalf("CreateSecret %s: %v", req.Name, err)
		}
	}

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/ci-secret-dispatch/change.go", "package cisecretdispatch\nconst V = 1\n", "ci secret dispatch")
	byName := map[string]*corev1.WorkflowRunAssignment{}
	for len(byName) < 2 {
		assign := recvAssignedRun(t, stream, changesetID, patchsetID)
		byName[assign.GetWorkflowId()] = assign
	}
	root, nested := byName["secret-required"], byName["payment/ci-secret-dispatch/nested"]
	if root == nil || nested == nil || len(byName) != 2 {
		t.Fatalf("assigned runs = %v, want the root and the nested check", byName)
	}
	// The root check is defined at /acme: only account-root secrets, and its
	// own CI_TOKEN stays as declared.
	if root.Env["CI_TOKEN"] != "declared" || root.Env["PLAIN_ENV"] != "plain" || root.Env["ACCOUNT_TOKEN"] != "account-secret" || root.Env["DEPLOY_TOKEN"] != "deploy-root" {
		t.Fatalf("root check env has the wrong values: %v", root.Env)
	}
	if _, ok := root.Env["SHARED_TOKEN"]; ok {
		t.Fatal("root check got a secret of a folder below it")
	}
	rootSecretEnv := append([]string(nil), root.SecretEnv...)
	sort.Strings(rootSecretEnv)
	if got := strings.Join(rootSecretEnv, ","); got != "ACCOUNT_TOKEN,DEPLOY_TOKEN" {
		t.Fatalf("root SecretEnv = %q", got)
	}
	// The nested check gets its folder's secrets, the closest DEPLOY_TOKEN winning.
	if nested.Env["CI_TOKEN"] != "super-secret" || nested.Env["SHARED_TOKEN"] != "shared-secret" || nested.Env["ACCOUNT_TOKEN"] != "account-secret" || nested.Env["DEPLOY_TOKEN"] != "deploy-nested" {
		t.Fatalf("nested check env has the wrong values: %v", nested.Env)
	}
	nestedSecretEnv := append([]string(nil), nested.SecretEnv...)
	sort.Strings(nestedSecretEnv)
	if got := strings.Join(nestedSecretEnv, ","); got != "ACCOUNT_TOKEN,CI_TOKEN,DEPLOY_TOKEN,SHARED_TOKEN" {
		t.Fatalf("nested SecretEnv = %q, want the secret names only", got)
	}

	// A root check at /acme that declares SHARED_TOKEN (scoped only to subfolders)
	// must fail closed pre-launch rather than launching without the secret.
	waitDeniedDeadline := time.Now().Add(10 * time.Second)
	var deniedRun *corev1.WorkflowRun
	for time.Now().Before(waitDeniedDeadline) {
		listed, lerr := workflows.ListRuns(ctx, &corev1.ListRunsRequest{
			Account:     "acme",
			ChangesetId: changesetID,
			PatchsetId:  patchsetID,
			WorkflowId:  "child-secret-denied",
		})
		if lerr == nil && len(listed.GetRuns()) > 0 && listed.GetRuns()[0].GetPhase() == "completed" {
			deniedRun = listed.GetRuns()[0]
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if deniedRun == nil {
		t.Fatalf("timed out waiting for child-secret-denied to fail closed pre-launch")
	}
	if deniedRun.GetConclusion() != "infra_error" || deniedRun.GetReason() != "config_error" {
		t.Fatalf("child-secret-denied run = (conclusion=%q reason=%q err=%q), want infra_error/config_error",
			deniedRun.GetConclusion(), deniedRun.GetReason(), deniedRun.GetError())
	}
	if !strings.Contains(deniedRun.GetError(), "SHARED_TOKEN") || !strings.Contains(deniedRun.GetError(), "/acme") {
		t.Fatalf("child-secret-denied error = %q, want SHARED_TOKEN and /acme", deniedRun.GetError())
	}

	if err := stream.Send(&corev1.RunnerMessage{Payload: &corev1.RunnerMessage_RunUpdate{RunUpdate: &corev1.WorkflowRunUpdate{
		RunId:          nested.GetRunId(),
		ExecutionEpoch: nested.GetExecutionEpoch(),
		LeaseId:        nested.GetLeaseId(),
		Phase:          "completed",
		Conclusion:     "failure",
		ExitCode:       1,
		LogChunk:       "nested check failed\n",
		Stream:         "stdout",
		ClientSeq:      1,
		Final:          true,
		Summary:        "nested failed",
	}}}); err != nil {
		t.Fatalf("send WorkflowRunUpdate: %v", err)
	}
	recvWorkflowRunAck(t, stream, nested.GetRunId(), 1)
	run, err := workflows.GetRun(ctx, &corev1.GetRunRequest{RunId: nested.GetRunId()})
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.GetPhase() != "completed" || run.GetConclusion() != "failure" {
		t.Fatalf("stored run = %+v, want completed/failure", run)
	}
	logs, err := workflows.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: nested.GetRunId()})
	if err != nil {
		t.Fatalf("ListRunLogs: %v", err)
	}
	if len(logs.GetLogs()) != 1 || logs.GetLogs()[0].GetChunk() != "nested check failed\n" {
		t.Fatalf("stored logs = %+v", logs.GetLogs())
	}

	if _, err := slices.DeleteSliceSecret(ctx, &corev1.DeleteSliceSecretRequest{
		Slice: sliceRef,
		Name:  "CI_TOKEN",
	}); err != nil {
		t.Fatalf("DeleteSliceSecret: %v", err)
	}
	list, err = slices.ListSliceSecrets(ctx, &corev1.ListSliceSecretsRequest{Slice: sliceRef})
	if err != nil {
		t.Fatalf("ListSliceSecrets after delete: %v", err)
	}
	if got := strings.Join(list.Names, ","); got != "ACCOUNT_TOKEN,DEPLOY_TOKEN,DEPLOY_TOKEN,SHARED_TOKEN" {
		t.Fatalf("ListSliceSecrets after delete names = %q", got)
	}
}

func TestRPCSkippedRequiredCheckDoesNotBlockSubmit(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "ci-skipped", 0, nil)
	submitAcmeRootChecksFile(t, ctx, clients, `
version: 2
checks:
  skip-required:
    required: true
    paths: ["docs/**"]
    runs_on: pool
    container:
      image: alpine
    run: "echo docs"
`)

	changesetID, patchsetID := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/ci-skipped/change.go", "package ciskipped\nconst V = 1\n", "ci skipped")
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               changesetID,
		ExpectedCurrentPatchsetId: patchsetID,
	}); err != nil {
		t.Fatalf("SubmitChangeset with not_applicable required check: %v", err)
	}
	waitForSubmittedChangeset(t, ctx, clients.changeset, changesetID)
}

func submitAcmeRootChecksFile(t *testing.T, ctx context.Context, clients testCoreClients, content string) {
	t.Helper()
	ref, err := clients.repository.GetRef(ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := clients.blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: &corev1.SliceRef{Account: "acme", Slice: "home"}})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := clients.changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		TargetRef:      postgres.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "root checks",
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := clients.changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "mkdir", Path: "/acme/.gitslice"},
			{Op: "add", Path: "/acme/.gitslice/config.yaml", BlobId: upload.BlobId, ContentHash: upload.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clients.changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: patchset.Id,
	}); err != nil {
		t.Fatal(err)
	}
	waitForSubmittedChangeset(t, ctx, clients.changeset, cs.Id)
}

func recvAssignedRun(t *testing.T, stream corev1.RunnerService_ConnectClient, changesetID, patchsetID string) *corev1.WorkflowRunAssignment {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv AssignRuns: %v", err)
		}
		assign := msg.GetAssignRuns()
		if assign == nil {
			continue
		}
		for _, run := range assign.GetRuns() {
			if run.GetChangesetId() == changesetID && run.GetPatchsetId() == patchsetID {
				return run
			}
		}
	}
	t.Fatalf("timed out waiting for AssignRuns for %s/%s", changesetID, patchsetID)
	return nil
}

func recvWorkflowRunAck(t *testing.T, stream corev1.RunnerService_ConnectClient, runID string, seq int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			t.Fatalf("recv WorkflowRunAck: EOF")
		}
		if err != nil {
			t.Fatalf("recv WorkflowRunAck: %v", err)
		}
		ack := msg.GetRunAck()
		if ack == nil {
			continue
		}
		if ack.GetRunId() == runID && ack.GetAckedClientSeq() == seq {
			return
		}
	}
	t.Fatalf("timed out waiting for WorkflowRunAck for %s seq %d", runID, seq)
}
