package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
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

func setupLocalContainerCIEnv(t *testing.T, autoYAML, dockerfileContent string) (*memory.Stores, *Handlers, *events.Dispatcher, *runnerhub.DaemonConn, string) {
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

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree: TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
	})
	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Checks:     mem.Checks,
		Auth:       mem.Auth,
	}, events.Options{
		Automations: engine,
	})
	stores := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  events.WrapChangesets(mem.Changesets, dispatcher),
		Repository:  mem.Repository,
		Slices:      events.WrapSlices(mem.Slices, dispatcher),
		Agents:      mem.Agents,
		Checks:      events.WrapChecks(mem.Checks, dispatcher),
		Automations: mem.Automations,
	}
	h := New(stores, mem.Objects, nil, Options{AutomationEngine: engine})

	alice := authctx.WithSubjectID(ctx, "user_alice")
	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "hosted-ci-1",
		Runtime:   "bash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Agents.ExposeDaemon(ctx, daemon.GetId(), slice.GetId(), "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetCIDaemons(ctx, slice.GetId(), []string{daemon.GetId()}); err != nil {
		t.Fatal(err)
	}
	conn := h.Agent.hub.RegisterDaemon(daemon.GetId(), "inst-local-ci-1", 4)
	t.Cleanup(func() { h.Agent.hub.UnregisterDaemon(conn) })

	// Seed .gitslice/Dockerfile and .gitslice/automations.yaml on HEAD.
	_ = commitFileViaAlice(t, alice, h, mem, paymentRef, "/acme/payment/.gitslice/Dockerfile", dockerfileContent)
	baseCommit := commitFileViaAlice(t, alice, h, mem, paymentRef, "/acme/payment/.gitslice/automations.yaml", autoYAML)
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	return mem, h, dispatcher, conn, baseCommit
}

func createPatchsetWithBundled(t *testing.T, ctx context.Context, h *Handlers, baseCommit, filePath, content, title string, bundled []*corev1.BundledCheckRun) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	upload, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte(content),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	cs, err := h.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:      cs.GetId(),
		BaseCommitId:     baseCommit,
		BundledCheckRuns: bundled,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        filePath,
			BlobId:      upload.GetBlobId(),
			ContentHash: upload.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	return cs, ps
}

func TestLocalContainerCIDefaultReviewFlowAndHostedRerun(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	// No explicit build.dockerfile — auto-defaults to .gitslice/Dockerfile, and local_ci defaults to review!
	autoYAML := `version: 1
defaults:
  required: true
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: go test ./...
`
	mem, h, dispatcher, conn, baseCommit := setupLocalContainerCIEnv(t, autoYAML, dockerfile)
	ctx := context.Background()
	dana := authctx.WithSubjectID(ctx, "user_dana")   // trusted writer
	carol := authctx.WithSubjectID(ctx, "user_carol") // independent reviewer
	bob := authctx.WithSubjectID(ctx, "user_bob")     // contributor (untrusted for skipping hosted CI)

	// 1. Trusted writer uploads passing containerized run with matching .gitslice/Dockerfile hash.
	cs1, ps1 := createPatchsetWithBundled(t, dana, h, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 1\n", "local container test", []*corev1.BundledCheckRun{{
		Name:           "payment/unit",
		Status:         "passed",
		ExitCode:       0,
		Summary:        "all tests passed locally",
		Log:            "ok payment 0.12s\n",
		Runtime:        "container",
		DockerfileHash: dfHash,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce cs1: %v", err)
	}

	// Verify CheckRun was recorded as Provenance="self" with logs, and hosted CI daemon was NOT dispatched.
	runs1, err := mem.Checks.ListCheckRuns(ctx, cs1.GetId(), ps1.GetId())
	if err != nil || len(runs1) != 1 || runs1[0].GetProvenance() != "self" || runs1[0].GetStatus() != "passed" {
		t.Fatalf("runs1 = %+v, err=%v; want 1 passed self run", runs1, err)
	}
	logs1, err := mem.Checks.ListCheckRunLogs(ctx, runs1[0].GetId(), 0)
	if err != nil || len(logs1) != 1 || !strings.Contains(logs1[0].GetChunk(), "ok payment") {
		t.Fatalf("logs1 = %+v, err=%v; want uploaded log", logs1, err)
	}
	select {
	case msg := <-conn.Send:
		t.Fatalf("expected hosted CI daemon to be skipped, but received message: %+v", msg)
	default:
	}

	// Under default local_ci: review, author cannot submit without a reviewer approval or hosted CI run.
	_, err = h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	})
	wantCode(t, err, codes.FailedPrecondition, "submit with self check before review")
	if !strings.Contains(err.Error(), "user-uploaded local container result") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Independent reviewer approves -> submit now succeeds immediately with zero hosted CI runs!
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

	// 2. Reviewer requests hosted CI rerun on a user-uploaded self check -> dispatches to daemon pool!
	cs2, ps2 := createPatchsetWithBundled(t, dana, h, baseCommit, "/acme/payment/app2.go", "package payment\nconst V2 = 1\n", "rerun on hosted ci", []*corev1.BundledCheckRun{{
		Name:           "payment/unit",
		Status:         "passed",
		ExitCode:       0,
		Summary:        "passed locally",
		Log:            "ok payment 0.1s\n",
		Runtime:        "container",
		DockerfileHash: dfHash,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce cs2: %v", err)
	}
	runs2, _ := mem.Checks.ListCheckRuns(ctx, cs2.GetId(), ps2.GetId())
	if len(runs2) != 1 || runs2[0].GetProvenance() != "self" {
		t.Fatalf("cs2 initial runs = %+v, want 1 self run", runs2)
	}
	rerunResp, err := h.Check.RerunCheck(carol, &corev1.RerunCheckRequest{RunId: runs2[0].GetId()})
	if err != nil {
		t.Fatalf("RerunCheck on self run: %v", err)
	}
	if rerunResp.GetProvenance() != "ci" || rerunResp.GetAttempt() != 2 {
		t.Fatalf("rerunResp = %+v, want provenance=ci attempt=2", rerunResp)
	}
	msg := waitForRunChecksMessage(t, conn)
	if msg.GetPatchsetId() != ps2.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetRunId() != rerunResp.GetId() {
		t.Fatalf("unexpected hosted CI dispatch after rerun: %+v", msg)
	}
	// While hosted CI is queued/running, submit is blocked (even if approved).
	if _, err := h.Changeset.ApproveChangeset(carol, &corev1.ApproveChangesetRequest{ChangesetId: cs2.GetId()}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	})
	wantCode(t, err, codes.FailedPrecondition, "submit while hosted rerun in flight")
	// Hosted CI passes -> submit succeeds!
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, rerunResp.GetId(), "passed", 0, "hosted ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	}); err != nil {
		t.Fatalf("submit after hosted rerun passed: %v", err)
	}

	// 3. Rejections: host runtime, wrong Dockerfile hash, and untrusted contributor MUST all trigger hosted CI.
	rejectCases := []struct {
		name    string
		actor   context.Context
		file    string
		bundled *corev1.BundledCheckRun
	}{
		{
			name:  "host_runtime_rejected",
			actor: dana,
			file:  "/acme/payment/host.go",
			bundled: &corev1.BundledCheckRun{
				Name: "payment/unit", Status: "passed", Runtime: "host", DockerfileHash: dfHash,
			},
		},
		{
			name:  "mismatched_dockerfile_hash_rejected",
			actor: dana,
			file:  "/acme/payment/badhash.go",
			bundled: &corev1.BundledCheckRun{
				Name: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: sha256Prefixed("FROM alpine\n"),
			},
		},
		{
			name:  "untrusted_contributor_rejected",
			actor: bob,
			file:  "/acme/payment/contrib.go",
			bundled: &corev1.BundledCheckRun{
				Name: "payment/unit", Status: "passed", Runtime: "container", DockerfileHash: dfHash,
			},
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			cs, ps := createPatchsetWithBundled(t, tc.actor, h, baseCommit, tc.file, "package payment\n", tc.name, []*corev1.BundledCheckRun{tc.bundled})
			if err := dispatcher.DrainOnce(ctx); err != nil {
				t.Fatalf("DrainOnce: %v", err)
			}
			gotMsg := waitForRunChecksMessage(t, conn)
			if gotMsg.GetPatchsetId() != ps.GetId() {
				t.Fatalf("expected hosted CI dispatch for %s, got %+v", tc.name, gotMsg)
			}
			runs, _ := mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps.GetId())
			for _, r := range runs {
				if r.GetProvenance() == "self" {
					t.Fatalf("%s unexpectedly accepted self CheckRun: %+v", tc.name, r)
				}
			}
		})
	}
}

func TestLocalContainerCITrustedAndOffPolicies(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	autoYAML := `version: 1
defaults:
  required: true
automations:
  fast:
    on: [changeset.created, changeset.updated]
    local_ci: trusted
    action:
      bash:
        run: echo fast
  strict:
    on: [changeset.created, changeset.updated]
    local_ci: off
    action:
      bash:
        run: echo strict
`
	mem, h, dispatcher, conn, baseCommit := setupLocalContainerCIEnv(t, autoYAML, dockerfile)
	ctx := context.Background()
	dana := authctx.WithSubjectID(ctx, "user_dana")

	cs, ps := createPatchsetWithBundled(t, dana, h, baseCommit, "/acme/payment/p.go", "package payment\n", "trusted vs off", []*corev1.BundledCheckRun{
		{Name: "payment/fast", Status: "passed", Runtime: "container", DockerfileHash: dfHash},
		{Name: "payment/strict", Status: "passed", Runtime: "container", DockerfileHash: dfHash},
	})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}

	// Only payment/strict (local_ci: off) should be dispatched to hosted CI; payment/fast (local_ci: trusted) is skipped.
	msg := waitForRunChecksMessage(t, conn)
	if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/strict" {
		t.Fatalf("expected only payment/strict dispatched to hosted CI, got %+v", msg.GetChecks())
	}

	// Once hosted payment/strict passes, submit succeeds WITHOUT reviewer approval because payment/fast has local_ci: trusted.
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, msg.GetChecks()[0].GetRunId(), "passed", 0, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	}); err != nil {
		t.Fatalf("submit with local_ci: trusted + hosted strict: %v", err)
	}
}
