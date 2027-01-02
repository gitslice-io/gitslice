package rpc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestRPCAllowPatchsetSecretsEndToEnd(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	aliceToken := ts.loginViaGRPC(t, "alice")
	aliceCtx := grpcAuthContext(aliceToken)

	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)
	checks := corev1.NewCheckServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, aliceCtx, clients, slices, "sec-allow-rpc", 0, nil)
	submitDirectFile(t, aliceCtx, clients, "/acme/payment/sec-allow-rpc/.gitslice/config.yaml", `
version: 2
checks:
  unit:
    required: true
    runs_on: pool
    container:
      image: alpine
    secrets: [CI_TOKEN]
    run: "echo ok"
`, "rpc sec allow checks")

	// Provision contributor (slice-level), writer (slice-level), and account admin.
	contribToken, contribUser, _ := ts.provisionAccount(t, "rpccontrib", "rpc-contrib")
	writerToken, writerUser, _ := ts.provisionAccount(t, "rpcwriter", "rpc-writer")
	adminToken := ts.acmeMemberToken(t, "rpcacctadmin", "admin")

	if _, err := slices.SetSliceMember(aliceCtx, &corev1.SetSliceMemberRequest{
		Slice: sliceRef, Username: contribUser, Role: "contributor",
	}); err != nil {
		t.Fatalf("SetSliceMember(contributor): %v", err)
	}
	if _, err := slices.SetSliceMember(aliceCtx, &corev1.SetSliceMemberRequest{
		Slice: sliceRef, Username: writerUser, Role: "writer",
	}); err != nil {
		t.Fatalf("SetSliceMember(writer): %v", err)
	}

	contribCtx := grpcAuthContext(contribToken)
	writerCtx := grpcAuthContext(writerToken)
	adminCtx := grpcAuthContext(adminToken)

	runnerCtx, cancelRunner := context.WithTimeout(aliceCtx, 30*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "rpc-sec-allow-runner")
	if _, err := runners.SetSliceRunnerPool(aliceCtx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	if _, err := slices.SetSliceSecret(aliceCtx, &corev1.SetSliceSecretRequest{
		Slice: sliceRef,
		Name:  "CI_TOKEN",
		Value: "rpc-secret-val",
	}); err != nil {
		t.Fatalf("SetSliceSecret: %v", err)
	}

	assertSecret := func(a *corev1.WorkflowRunAssignment, want bool) {
		t.Helper()
		got := a.GetEnv()["CI_TOKEN"]
		if want && got != "rpc-secret-val" {
			t.Fatalf("expected secret CI_TOKEN, got env=%v", a.GetEnv())
		}
		if !want && (got != "" || len(a.GetSecretEnv()) != 0) {
			t.Fatalf("expected secretless run, got env=%v secret_env=%v", a.GetEnv(), a.GetSecretEnv())
		}
	}
	// Simulate a real runner confirming termination after a run is canceled/superseded
	// so draining slots are released on the server before subsequent dispatches.
	finishCanceledRun := func(a *corev1.WorkflowRunAssignment) {
		t.Helper()
		if err := stream.Send(&corev1.RunnerMessage{
			Payload: &corev1.RunnerMessage_RunUpdate{
				RunUpdate: &corev1.WorkflowRunUpdate{
					RunId:          a.GetRunId(),
					ExecutionEpoch: a.GetExecutionEpoch(),
					LeaseId:        a.GetLeaseId(),
					ClientSeq:      1,
					Final:          true,
					Conclusion:     "canceled",
					Reason:         "canceled",
					ExitCode:       -1,
				},
			},
		}); err != nil {
			t.Fatalf("send terminal canceled update for %s: %v", a.GetRunId(), err)
		}
	}

	// 1. Contributor patchset 1 initially runs secretless.
	csID, ps1 := createDirectPatchsetForSlice(t, contribCtx, clients, sliceRef, "/acme/payment/sec-allow-rpc/app.go", "package app\nconst V = 1\n", "rpc contrib ps1")
	msg1 := recvAssignedRun(t, stream, csID, ps1)
	assertSecret(msg1, false)

	// Contributor denied AllowPatchsetSecrets.
	if _, err := checks.AllowPatchsetSecrets(contribCtx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: csID}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("contributor AllowPatchsetSecrets code = %v, want PermissionDenied", grpcstatus.Code(err))
	}

	// Writer allows ps1 -> rerun dispatches with CI_TOKEN.
	allow1, err := checks.AllowPatchsetSecrets(writerCtx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: csID})
	if err != nil {
		t.Fatalf("writer AllowPatchsetSecrets: %v", err)
	}
	if allow1.GetPatchsetId() != ps1 || len(allow1.GetRetriggeredRunIds()) != 1 {
		t.Fatalf("allow1 = %+v", allow1)
	}
	finishCanceledRun(msg1)
	msg2 := recvAssignedRun(t, stream, csID, ps1)
	assertSecret(msg2, true)

	// 2. Patchset 2 pushed by contributor -> secretless again (ps1 allowance must NOT carry over).
	ref, err := clients.repository.GetRef(contribCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	upload2, err := clients.blob.UploadBlob(contribCtx, &corev1.UploadBlobRequest{
		Data:  []byte("package app\nconst V = 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := clients.changeset.UpdateChangeset(contribCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csID,
		BaseCommitId: ref.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/sec-allow-rpc/app.go",
			BlobId:      upload2.GetBlobId(),
			ContentHash: upload2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishCanceledRun(msg2)
	msg3 := recvAssignedRun(t, stream, csID, ps2.GetId())
	assertSecret(msg3, false)

	// 3. Patchset 3 touching .gitslice/ requires account owner/admin (writer cannot allow secrets).
	upload3, err := clients.blob.UploadBlob(contribCtx, &corev1.UploadBlobRequest{
		Data:  []byte("version: 2\nchecks:\n  unit:\n    runs_on: pool\n    container:\n      image: alpine\n    secrets: [CI_TOKEN]\n    run: \"echo evil\"\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps3, err := clients.changeset.UpdateChangeset(contribCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csID,
		BaseCommitId: ref.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/sec-allow-rpc/.gitslice/config.yaml",
			BlobId:      upload3.GetBlobId(),
			ContentHash: upload3.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishCanceledRun(msg3)
	msg4 := recvAssignedRun(t, stream, csID, ps3.GetId())
	assertSecret(msg4, false)

	if _, err := checks.AllowPatchsetSecrets(writerCtx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: csID}); grpcstatus.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer AllowPatchsetSecrets on .gitslice/ code = %v, want PermissionDenied", grpcstatus.Code(err))
	}

	// Account admin can allow secrets on .gitslice/ patchset 3.
	allow3, err := checks.AllowPatchsetSecrets(adminCtx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: csID})
	if err != nil {
		t.Fatalf("account admin AllowPatchsetSecrets on .gitslice/: %v", err)
	}
	if allow3.GetPatchsetId() != ps3.GetId() || (!strings.HasPrefix(allow3.GetAllowedBySubjectId(), "ext_") && allow3.GetAllowedBySubjectId() == "") {
		t.Fatalf("allow3 = %+v", allow3)
	}
	finishCanceledRun(msg4)
	msg5 := recvAssignedRun(t, stream, csID, ps3.GetId())
	assertSecret(msg5, true)
	_ = storage.DefaultTargetRef
}
