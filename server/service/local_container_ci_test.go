package service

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
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
)

func sha256Prefixed(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func setupLocalContainerCIEnv(t *testing.T, cfgYAML, dockerfileContent string) (*memory.Stores, *Handlers, *events.Dispatcher, *runnerhub.DaemonConn, string) {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_carol", "carol")

	slice := mem.PutSlice(paymentRef, []string{"/acme/payment"}, "private")
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_dana", "writer", "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_carol", "writer", "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_bob", "contributor", "user_alice"); err != nil {
		t.Fatal(err)
	}

	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{})
	wfStore := events.WrapWorkflows(mem.Workflows, dispatcher)
	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Repository:    mem.Repository,
		Workflows:     wfStore,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{
		EmitEvent: func(ctx context.Context, ev storage.Event) error {
			_, err := mem.Events.AppendEvent(ctx, ev)
			if err == nil {
				dispatcher.Nudge()
			}
			return err
		},
		NudgeDispatcher: dispatcher.Nudge,
	})
	dispatcher.SetConsumers(engine, nil)

	stores := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: events.WrapChangesets(mem.Changesets, dispatcher),
		Repository: mem.Repository,
		Slices:     events.WrapSlices(mem.Slices, dispatcher),
		Runners:    mem.Runners,
		Workflows:  wfStore,
	}
	h := New(stores, mem.Objects, nil, Options{WorkflowEngine: engine})

	alice := authctx.WithSubjectID(ctx, "user_alice")
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "pool-ci-1",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Runners.ExposeRunner(ctx, runner.GetId(), slice.GetId(), "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(ctx, slice.GetId(), []string{runner.GetId()}); err != nil {
		t.Fatal(err)
	}
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), "inst-local-ci-1", 4)
	t.Cleanup(func() { h.Runner.hub.UnregisterDaemon(conn) })

	// Seed .gitslice/Dockerfile and v2 .gitslice/config.yaml on HEAD.
	_ = commitFileViaAlice(t, alice, h, mem, paymentRef, "/acme/payment/.gitslice/Dockerfile", dockerfileContent)
	baseCommit := commitFileViaAlice(t, alice, h, mem, paymentRef, "/acme/payment/.gitslice/config.yaml", cfgYAML)
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	drainRunnerMessages(conn)
	return mem, h, dispatcher, conn, baseCommit
}

func headContainerDigestForCheck(t *testing.T, ctx context.Context, mem *memory.Stores, commitID, account, folder, checkKey string) string {
	t.Helper()
	treeID, err := mem.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		t.Fatalf("RootTreeForCommit: %v", err)
	}
	cf, err := workflowspec.LoadFolder(ctx, TreeFiles{Repository: mem.Repository, Objects: mem.Objects}, treeID, account, folder, workflowspec.ErrNotFound)
	if err != nil || cf == nil {
		t.Fatalf("LoadFolder(%s): %v", folder, err)
	}
	for _, wf := range cf.Workflows {
		for _, chk := range wf.Checks {
			if chk.Key == checkKey && wf.Bash != nil && wf.Bash.Container != nil {
				raw, _ := json.Marshal(wf.Bash.Container)
				sum := sha256.Sum256(raw)
				return "sha256:" + hex.EncodeToString(sum[:])
			}
		}
	}
	t.Fatalf("check %q container spec not found in %s", checkKey, folder)
	return ""
}

func createPatchsetWithAttestationsForSlice(
	t *testing.T,
	ctx context.Context,
	mem *memory.Stores,
	h *Handlers,
	sliceRef *corev1.SliceRef,
	baseCommit, filePath, content, title string,
	attestations []*corev1.LocalCheckAttestation,
) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	upload, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte(content),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	edits := []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        filePath,
		BlobId:      upload.GetBlobId(),
		ContentHash: upload.GetContentHash(),
		Mode:        0o100644,
	}}

	// Compute the exact expected ResultTreeId using an isolated scratch probe on mem.Changesets
	// (no events emitted) so caller-supplied attestations with empty ResultTreeId match the tree.
	probeCS, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   baseCommit,
		Title:          "probe-tree",
	})
	if err != nil {
		t.Fatalf("probe Create: %v", err)
	}
	probePS, err := mem.Changesets.AddPatchset(ctx, probeCS.GetId(), "", &corev1.Patchset{
		Author:       "user_alice",
		BaseCommitId: baseCommit,
		FileEdits:    edits,
		ChangedPaths: []string{filePath},
	})
	if err != nil {
		t.Fatalf("probe AddPatchset: %v", err)
	}
	_ = mem.Changesets.Abandon(ctx, probeCS.GetId())

	prepared := make([]*corev1.LocalCheckAttestation, 0, len(attestations))
	for _, att := range attestations {
		cp := &corev1.LocalCheckAttestation{
			CheckKey:            att.GetCheckKey(),
			Status:              att.GetStatus(),
			ExitCode:            att.GetExitCode(),
			Summary:             att.GetSummary(),
			Log:                 att.GetLog(),
			Runtime:             att.GetRuntime(),
			DockerfileHash:      att.GetDockerfileHash(),
			ContainerSpecDigest: att.GetContainerSpecDigest(),
			ResultTreeId:        att.GetResultTreeId(),
			DurationMs:          att.GetDurationMs(),
		}
		if cp.ResultTreeId == "" {
			cp.ResultTreeId = probePS.GetResultTreeId()
		}
		prepared = append(prepared, cp)
	}

	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   baseCommit,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:       cs.GetId(),
		BaseCommitId:      baseCommit,
		LocalAttestations: prepared,
		FileEdits:         edits,
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	return cs, ps
}

func drainRunnerMessages(conn *runnerhub.DaemonConn) {
	for {
		select {
		case <-conn.Send:
		default:
			return
		}
	}
}

func assertNoRunnerDispatch(t *testing.T, conn *runnerhub.DaemonConn, desc string) {
	t.Helper()
	select {
	case msg := <-conn.Send:
		t.Fatalf("%s: expected no runner CI dispatch, got %+v", desc, msg)
	case <-time.After(30 * time.Millisecond):
	}
}

func finishAssignedRunnerRun(t *testing.T, ctx context.Context, mem *memory.Stores, h *Handlers, conn *runnerhub.DaemonConn, a *corev1.WorkflowRunAssignment) {
	t.Helper()
	exitZero := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, a.GetRunId(), int(a.GetExecutionEpoch()), "success", "", &exitZero); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged(%s): %v", a.GetRunId(), err)
	}
	finished, err := mem.Workflows.GetRun(ctx, a.GetRunId())
	if err != nil {
		t.Fatalf("GetRun(%s): %v", a.GetRunId(), err)
	}
	conn.UntrackRun(a.GetRunId())
	h.Workflow.Engine.OnRunFinalized(ctx, finished)
}

func TestLocalContainerCIDefaultReviewFlowAndApproveLocalAttestation(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	// local_ci defaults to review on v2 checks.
	cfgYAML := `version: 2
checks:
  unit:
    required: true
    runs_on: pool
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: go test ./...
`
	mem, h, dispatcher, conn, baseCommit := setupLocalContainerCIEnv(t, cfgYAML, dockerfile)
	ctx := context.Background()
	dana := authctx.WithSubjectID(ctx, "user_dana")   // trusted writer
	carol := authctx.WithSubjectID(ctx, "user_carol") // independent reviewer
	bob := authctx.WithSubjectID(ctx, "user_bob")     // contributor (untrusted for skipping CI)

	ctrDigest := headContainerDigestForCheck(t, ctx, mem, baseCommit, "acme", "/acme/payment", "payment/unit")

	// 1. Trusted writer uploads passing containerized local attestation with matching Dockerfile hash & container digest.
	cs1, ps1 := createPatchsetWithAttestationsForSlice(t, dana, mem, h, paymentRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 1\n", "local container test", []*corev1.LocalCheckAttestation{{
		CheckKey:            "payment/unit",
		Status:              "passed",
		ExitCode:            0,
		Summary:             "all tests passed locally",
		Log:                 "ok payment 0.12s\n",
		Runtime:             "container",
		DockerfileHash:      dfHash,
		ContainerSpecDigest: ctrDigest,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce cs1: %v", err)
	}

	// Verify CheckVerdict uses evidence_kind="user_attestation" with log, and ZERO WorkflowRuns were created!
	checks1, err := h.Check.ListChecks(dana, &corev1.ListChecksRequest{
		ChangesetId: cs1.GetId(),
		PatchsetId:  ps1.GetId(),
	})
	if err != nil || len(checks1.GetChecks()) != 1 {
		t.Fatalf("ListChecks(cs1) = %+v, err=%v; want 1 check", checks1, err)
	}
	v1 := checks1.GetChecks()[0]
	if v1.GetStatus() != "passed" || v1.GetActiveEvidence().GetEvidenceKind() != "user_attestation" {
		t.Fatalf("verdict1 = %+v, want passed user_attestation", v1)
	}
	logResp, err := h.Check.GetCheckEvidenceLog(dana, &corev1.GetCheckEvidenceLogRequest{
		EvidenceId: v1.GetActiveEvidence().GetId(),
	})
	if err != nil || !strings.Contains(logResp.GetContent(), "ok payment 0.12s") {
		t.Fatalf("GetCheckEvidenceLog = %+v, err=%v", logResp, err)
	}
	runs1, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:   "acme",
		ChangesetID: cs1.GetId(),
		PatchsetID:  ps1.GetId(),
		Limit:       10,
	})
	if err != nil || len(runs1) != 0 {
		t.Fatalf("local attestation must NEVER create a WorkflowRun; got %d runs (err=%v)", len(runs1), err)
	}
	assertNoRunnerDispatch(t, conn, "local attestation accepted on cs1")

	// Under default local_ci: review, author cannot submit without independent reviewer approval.
	_, err = h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	})
	wantCode(t, err, codes.FailedPrecondition, "submit with user_attestation before review")

	// Author cannot self-approve their own local CI attestation via ApproveLocalAttestation.
	_, err = h.Check.ApproveLocalAttestation(dana, &corev1.ApproveLocalAttestationRequest{
		ChangesetId: cs1.GetId(),
		PatchsetId:  ps1.GetId(),
		EvidenceId:  v1.GetActiveEvidence().GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "author self ApproveLocalAttestation")

	// Independent reviewer approves via ApproveChangeset -> submit succeeds with ZERO WorkflowRuns!
	if _, err := h.Changeset.ApproveChangeset(carol, &corev1.ApproveChangesetRequest{ChangesetId: cs1.GetId()}); err != nil {
		t.Fatalf("carol ApproveChangeset: %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	}); err != nil {
		t.Fatalf("submit after reviewer approval of local container check: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatalf("PublishPending cs1: %v", err)
	}
	ref, _ := h.Repository.GetRef(dana, &corev1.GetRefRequest{})
	baseCommit = ref.GetCommitId()

	// 2. Independent reviewer explicitly accepts local attestation via CheckService.ApproveLocalAttestation.
	cs2, ps2 := createPatchsetWithAttestationsForSlice(t, dana, mem, h, paymentRef, baseCommit, "/acme/payment/app2.go", "package payment\nconst V2 = 1\n", "explicit local attestation approval", []*corev1.LocalCheckAttestation{{
		CheckKey:            "payment/unit",
		Status:              "passed",
		ExitCode:            0,
		Summary:             "passed locally",
		Log:                 "ok payment 0.1s\n",
		Runtime:             "container",
		DockerfileHash:      dfHash,
		ContainerSpecDigest: ctrDigest,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce cs2: %v", err)
	}
	checks2, err := h.Check.ListChecks(dana, &corev1.ListChecksRequest{
		ChangesetId: cs2.GetId(),
		PatchsetId:  ps2.GetId(),
	})
	if err != nil || len(checks2.GetChecks()) != 1 || checks2.GetChecks()[0].GetActiveEvidence().GetEvidenceKind() != "user_attestation" {
		t.Fatalf("cs2 initial checks = %+v, err=%v", checks2, err)
	}
	approvedVerdict, err := h.Check.ApproveLocalAttestation(carol, &corev1.ApproveLocalAttestationRequest{
		ChangesetId: cs2.GetId(),
		PatchsetId:  ps2.GetId(),
		EvidenceId:  checks2.GetChecks()[0].GetActiveEvidence().GetId(),
	})
	if err != nil {
		t.Fatalf("ApproveLocalAttestation: %v", err)
	}
	if approvedVerdict.GetStatus() != "passed" || approvedVerdict.GetActiveEvidence().GetEvidenceKind() != "external_attestation" {
		t.Fatalf("approvedVerdict = %+v, want passed external_attestation", approvedVerdict)
	}
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	}); err != nil {
		t.Fatalf("submit after ApproveLocalAttestation: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatalf("PublishPending cs2: %v", err)
	}
	ref, _ = h.Repository.GetRef(dana, &corev1.GetRefRequest{})
	baseCommit = ref.GetCommitId()

	// 3. Rejections: host runtime, wrong Dockerfile hash, wrong container spec digest, wrong result_tree_id,
	//    sensitive CI path edit, and untrusted contributor MUST all reject local attestation and trigger runner CI.
	rejectCases := []struct {
		name  string
		actor context.Context
		file  string
		att   *corev1.LocalCheckAttestation
	}{
		{
			name:  "host_runtime_rejected",
			actor: dana,
			file:  "/acme/payment/host.go",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "host", DockerfileHash: dfHash, ContainerSpecDigest: ctrDigest,
			},
		},
		{
			name:  "mismatched_dockerfile_hash_rejected",
			actor: dana,
			file:  "/acme/payment/badhash.go",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: sha256Prefixed("FROM alpine\n"), ContainerSpecDigest: ctrDigest,
			},
		},
		{
			name:  "mismatched_container_spec_digest_rejected",
			actor: dana,
			file:  "/acme/payment/badspec.go",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: sha256Prefixed("bogus-container"),
			},
		},
		{
			name:  "mismatched_result_tree_id_rejected",
			actor: dana,
			file:  "/acme/payment/badtree.go",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: ctrDigest, ResultTreeId: "sha256:wrongtree",
			},
		},
		{
			name:  "sensitive_ci_path_rejected",
			actor: dana,
			file:  "/acme/payment/ci/build.sh",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: ctrDigest,
			},
		},
		{
			name:  "untrusted_contributor_rejected",
			actor: bob,
			file:  "/acme/payment/contrib.go",
			att: &corev1.LocalCheckAttestation{
				CheckKey: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: ctrDigest,
			},
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			cs, ps := createPatchsetWithAttestationsForSlice(t, tc.actor, mem, h, paymentRef, baseCommit, tc.file, "package payment\n", tc.name, []*corev1.LocalCheckAttestation{tc.att})
			if err := dispatcher.DrainOnce(ctx); err != nil {
				t.Fatalf("DrainOnce: %v", err)
			}
			gotMsg := waitForAssignedRunsMsg(t, conn)
			if len(gotMsg.GetRuns()) != 1 || gotMsg.GetRuns()[0].GetPatchsetId() != ps.GetId() {
				t.Fatalf("expected runner CI dispatch for %s, got %+v", tc.name, gotMsg)
			}
			conn.UntrackRun(gotMsg.GetRuns()[0].GetRunId())
			checks, err := h.Check.ListChecks(dana, &corev1.ListChecksRequest{
				ChangesetId: cs.GetId(),
				PatchsetId:  ps.GetId(),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range checks.GetChecks() {
				if c.GetActiveEvidence().GetEvidenceKind() == "user_attestation" {
					t.Fatalf("%s unexpectedly accepted user_attestation: %+v", tc.name, c)
				}
			}
		})
	}
}

func TestLocalContainerCITrustedOffAndSecretsPolicies(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	cfgYAML := `version: 2
checks:
  fast:
    required: true
    local_ci: trusted
    runs_on: pool
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo fast
  strict:
    required: true
    local_ci: off
    runs_on: pool
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo strict
  with-secret:
    required: true
    local_ci: trusted
    runs_on: pool
    secrets: [API_TOKEN]
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo secret
`
	mem, h, dispatcher, conn, baseCommit := setupLocalContainerCIEnv(t, cfgYAML, dockerfile)
	ctx := context.Background()
	alice := authctx.WithSubjectID(ctx, "user_alice")
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "API_TOKEN",
		Value:   "test-api-token",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatalf("CreateSecret(API_TOKEN): %v", err)
	}
	dana := authctx.WithSubjectID(ctx, "user_dana")

	fastDigest := headContainerDigestForCheck(t, ctx, mem, baseCommit, "acme", "/acme/payment", "payment/fast")
	strictDigest := headContainerDigestForCheck(t, ctx, mem, baseCommit, "acme", "/acme/payment", "payment/strict")
	secretDigest := headContainerDigestForCheck(t, ctx, mem, baseCommit, "acme", "/acme/payment", "payment/with-secret")

	cs, ps := createPatchsetWithAttestationsForSlice(t, dana, mem, h, paymentRef, baseCommit, "/acme/payment/p.go", "package payment\n", "trusted vs off vs secret", []*corev1.LocalCheckAttestation{
		{CheckKey: "payment/fast", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: fastDigest},
		{CheckKey: "payment/strict", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: strictDigest},
		{CheckKey: "payment/with-secret", Status: "passed", Runtime: "container", DockerfileHash: dfHash, ContainerSpecDigest: secretDigest},
	})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}

	// payment/strict (local_ci: off) and payment/with-secret (secret-bearing) MUST dispatch to runner CI;
	// payment/fast (local_ci: trusted) MUST NOT create a WorkflowRun!
	dispatched := map[string]*corev1.WorkflowRunAssignment{}
	deadline := time.After(3 * time.Second)
	for len(dispatched) < 2 {
		select {
		case msg := <-conn.Send:
			for _, a := range msg.GetAssignRuns().GetRuns() {
				dispatched[a.GetWorkflowId()] = a
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 2 runner dispatches; got %v", dispatched)
		}
	}
	if dispatched["payment/fast"] != nil {
		t.Fatalf("payment/fast (local_ci: trusted) must not be dispatched to runner")
	}
	if dispatched["payment/strict"] == nil || dispatched["payment/with-secret"] == nil {
		t.Fatalf("expected payment/strict and payment/with-secret dispatched, got %v", dispatched)
	}
	assertNoRunnerDispatch(t, conn, "no extra dispatch beyond strict and with-secret")

	// Once strict and with-secret finish on the runner, submit succeeds WITHOUT reviewer approval
	// because payment/fast has local_ci: trusted!
	finishAssignedRunnerRun(t, ctx, mem, h, conn, dispatched["payment/strict"])
	finishAssignedRunnerRun(t, ctx, mem, h, conn, dispatched["payment/with-secret"])
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	}); err != nil {
		t.Fatalf("submit with local_ci: trusted + runner strict/secret: %v", err)
	}
}

func TestIdenticalTreeReuseNeverCarriesOverLocalAttestationWhenLocalCIOffOnHead(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	cfgTrusted := `version: 2
checks:
  unit:
    required: true
    local_ci: trusted
    base_sensitive: false
    runs_on: pool
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo unit
`
	cfgOff := `version: 2
checks:
  unit:
    required: true
    local_ci: off
    base_sensitive: false
    runs_on: pool
    container:
      build:
        dockerfile: .gitslice/Dockerfile
    run: echo unit
`
	mem, h, dispatcher, conn, baseCommit := setupLocalContainerCIEnv(t, cfgTrusted, dockerfile)
	ctx := context.Background()
	alice := authctx.WithSubjectID(ctx, "user_alice")
	dana := authctx.WithSubjectID(ctx, "user_dana")

	ctrDigest := headContainerDigestForCheck(t, ctx, mem, baseCommit, "acme", "/acme/payment", "payment/unit")

	// ps1 has a valid local container attestation under local_ci: trusted.
	cs, ps1 := createPatchsetWithAttestationsForSlice(t, dana, mem, h, paymentRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 2\n", "identical tree local_ci off", []*corev1.LocalCheckAttestation{{
		CheckKey:            "payment/unit",
		Status:              "passed",
		Runtime:             "container",
		DockerfileHash:      dfHash,
		ContainerSpecDigest: ctrDigest,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoRunnerDispatch(t, conn, "ps1 local_ci: trusted")

	// Admin changes local_ci to off on HEAD.
	_ = landUpstreamBypassingCI(t, alice, mem, h, paymentRef, map[string]string{
		"/acme/payment/.gitslice/config.yaml": cfgOff,
	}, "set local_ci off")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	drainRunnerMessages(conn)

	// Push ps2 (different edit) and then ps3 reverting back to ps1's exact edit
	// so ps3 is a distinct patchset with an identical ResultTreeId to ps1.
	uploadV3, err := h.Blob.UploadBlob(dana, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 3\n"),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := h.Changeset.UpdateChangeset(dana, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
		BaseCommitId:              baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      uploadV3.GetBlobId(),
			ContentHash: uploadV3.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset ps2: %v", err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		ps2Msg := waitForAssignedRunsMsg(t, conn)
		sawPS2 := false
		for _, a := range ps2Msg.GetRuns() {
			conn.UntrackRun(a.GetRunId())
			if a.GetPatchsetId() == ps2.GetId() {
				sawPS2 = true
			}
		}
		if sawPS2 {
			break
		}
	}
	drainRunnerMessages(conn)

	uploadV2, err := h.Blob.UploadBlob(dana, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps3, err := h.Changeset.UpdateChangeset(dana, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
		BaseCommitId:              baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      uploadV2.GetBlobId(),
			ContentHash: uploadV2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset ps3: %v", err)
	}
	if ps3.GetId() == ps1.GetId() || ps3.GetResultTreeId() != ps1.GetResultTreeId() {
		t.Fatalf("expected distinct ps3 with identical ResultTreeId to ps1, got id=%s/%s tree=%s/%s", ps3.GetId(), ps1.GetId(), ps3.GetResultTreeId(), ps1.GetResultTreeId())
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Identical-tree reuse MUST NOT carry over user_attestation (especially with local_ci: off) -> runner CI MUST run!
	msg := waitForAssignedRunsMsg(t, conn)
	if len(msg.GetRuns()) != 1 || msg.GetRuns()[0].GetPatchsetId() != ps3.GetId() || msg.GetRuns()[0].GetWorkflowId() != "payment/unit" {
		t.Fatalf("expected runner CI dispatch on identical-tree ps3 under local_ci: off, got %+v", msg)
	}
}
