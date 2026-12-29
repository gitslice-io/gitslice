package rpc_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/postgres"
)

// TestRPCCIDaemonRunsUnbundledInSliceChecks checks that a slice's CI runner
// runs in-slice checks for patchsets created without local container
// attestations, and does not re-run checks the author already attested locally.
func TestRPCCIDaemonRunsUnbundledInSliceChecks(t *testing.T) {
	t.Parallel()
	ts := startRPCServer(t)
	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	slices := corev1.NewSliceServiceClient(conn)
	runners := corev1.NewRunnerServiceClient(conn)

	sliceRef := createSubmitRequirementSlice(t, ctx, clients, slices, "ci-inslice", 0, nil)
	submitSliceChecksFile(t, ctx, clients, sliceRef, "/acme/payment/ci-inslice", `
version: 2
checks:
  unit:
    local_ci: trusted
    runs_on: pool
    container:
      image: alpine
    run: "echo unit"
`)

	runnerCtx, cancelRunner := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRunner()
	stream, runnerID := registerTestRunner(t, runnerCtx, runners, "ci-inslice-runner")
	if _, err := runners.SetSliceRunnerPool(ctx, &corev1.SetSliceRunnerPoolRequest{Slice: sliceRef, RunnerId: runnerID}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}

	// No local attestation: the CI runner runs the in-slice check.
	ref, err := clients.repository.GetRef(ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	upload1, err := clients.blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("package inslice\nconst One = 1\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	firstCS, err := clients.changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      postgres.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "unbundled change",
	})
	if err != nil {
		t.Fatal(err)
	}
	firstPS, err := clients.changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  firstCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/acme/payment/ci-inslice/one.go", BlobId: upload1.BlobId, ContentHash: upload1.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := recvAssignedRun(t, stream, firstCS.Id, firstPS.Id)
	if !strings.HasSuffix(first.GetWorkflowId(), "unit") || first.GetCommand() != "echo unit" {
		t.Fatalf("AssignRuns for an unbundled patchset = %#v, want the in-slice unit check", first)
	}
	checkKey := first.GetWorkflowId()

	// Valid local container attestation matching exact result_tree_id and container_spec_digest:
	// nothing is dispatched for that patchset.
	rawContainer, _ := json.Marshal(&workflowspec.ContainerSpec{Image: "alpine"})
	cSum := sha256.Sum256(rawContainer)
	containerDigest := "sha256:" + hex.EncodeToString(cSum[:])

	bundledCS, err := clients.changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      postgres.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "attested change",
	})
	if err != nil {
		t.Fatal(err)
	}
	bundledPS, err := clients.changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  bundledCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/acme/payment/ci-inslice/one.go", BlobId: upload1.BlobId, ContentHash: upload1.ContentHash, Mode: 0o100644},
		},
		LocalAttestations: []*corev1.LocalCheckAttestation{{
			CheckKey:            checkKey,
			Status:              "passed",
			Summary:             "ran locally",
			Runtime:             "container",
			ContainerSpecDigest: containerDigest,
			ResultTreeId:        firstPS.GetResultTreeId(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	thirdCS, thirdPS := createDirectPatchsetForSlice(t, ctx, clients, sliceRef, "/acme/payment/ci-inslice/three.go", "package inslice\nconst Three = 3\n", "another unbundled change")
	next := recvAnyAssignedRun(t, stream)
	if next.GetChangesetId() == bundledCS.Id && next.GetPatchsetId() == bundledPS.Id {
		t.Fatalf("the CI runner re-ran a check the author attested locally: %#v", next)
	}
	if next.GetChangesetId() != thirdCS || next.GetPatchsetId() != thirdPS {
		t.Fatalf("next AssignRuns = %s/%s, want %s/%s", next.GetChangesetId(), next.GetPatchsetId(), thirdCS, thirdPS)
	}
}

func submitSliceChecksFile(t *testing.T, ctx context.Context, clients testCoreClients, sliceRef *corev1.SliceRef, dir, content string) {
	t.Helper()
	ref, err := clients.repository.GetRef(ctx, &corev1.GetRefRequest{RefName: postgres.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := clients.blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := clients.changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      postgres.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "slice checks",
	})
	if err != nil {
		t.Fatal(err)
	}
	patchset, err := clients.changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "mkdir", Path: dir + "/.gitslice"},
			{Op: "add", Path: dir + "/.gitslice/config.yaml", BlobId: upload.BlobId, ContentHash: upload.ContentHash, Mode: 0o100644},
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

func recvAnyAssignedRun(t *testing.T, stream corev1.RunnerService_ConnectClient) *corev1.WorkflowRunAssignment {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv AssignRuns: %v", err)
		}
		if assign := msg.GetAssignRuns(); assign != nil && len(assign.GetRuns()) > 0 {
			return assign.GetRuns()[0]
		}
	}
	t.Fatal("timed out waiting for AssignRuns")
	return nil
}
