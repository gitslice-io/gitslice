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

func setupMultiFolderLocalCIEnv(t *testing.T, seedFiles map[string]string) (*memory.Stores, *Handlers, *events.Dispatcher, *runnerhub.DaemonConn, *corev1.Slice, *corev1.SliceRef, string) {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddPersonalAccount("user_carol", "carol")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment-multi"}
	slice := mem.PutSlice(sliceRef, []string{"/acme/payment", "/acme/other", "/acme/shared"}, "private")
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_dana", "writer", "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_carol", "writer", "user_alice"); err != nil {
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

	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "hosted-ci-multi",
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
	conn := h.Agent.hub.RegisterDaemon(daemon.GetId(), "inst-multi-1", 8)
	t.Cleanup(func() { h.Agent.hub.UnregisterDaemon(conn) })

	alice := authctx.WithSubjectID(ctx, "user_alice")
	baseCommit := landUpstreamBypassingCI(t, alice, mem, h, sliceRef, seedFiles, "seed multi-folder env")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	drainDaemonMessages(conn)
	return mem, h, dispatcher, conn, slice, sliceRef, baseCommit
}

func drainDaemonMessages(conn *runnerhub.DaemonConn) {
	for {
		select {
		case <-conn.Send:
		default:
			return
		}
	}
}

func assertNoDaemonDispatch(t *testing.T, conn *runnerhub.DaemonConn, desc string) {
	t.Helper()
	select {
	case msg := <-conn.Send:
		t.Fatalf("%s: expected no hosted CI dispatch, got %+v", desc, msg)
	default:
	}
}

func createPatchsetWithBundledForSlice(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, baseCommit, filePath, content, title string, bundled []*corev1.BundledCheckRun) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	upload, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte(content),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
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

func TestLocalContainerCIStaleBaseRespectsCheckConfig(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	autoYAML := `version: 1
defaults:
  required: true
  local_ci: trusted
automations:
  unit:
    on: [changeset.created, changeset.updated]
    paths: ["src/**"]
    action:
      bash:
        build:
          dockerfile: .gitslice/Dockerfile
          inputs: ["deps.txt"]
        run: go test ./src/...
`
	mergeYAML := `version: 1
rules:
  - paths: ["hot.lock"]
    merge: newest
    recheck_on_base_change: true
`
	cases := []struct {
		name          string
		upstreamPath  string
		upstreamBody  string
		wantHostedRun bool
	}{
		{
			name:          "disjoint_upstream_accepts_local_ci",
			upstreamPath:  "/acme/other/readme.md",
			upstreamBody:  "updated docs\n",
			wantHostedRun: false,
		},
		{
			name:          "check_paths_overlap_forces_hosted_ci",
			upstreamPath:  "/acme/payment/src/helper.go",
			upstreamBody:  "package src\nconst H = 2\n",
			wantHostedRun: true,
		},
		{
			name:          "build_input_overlap_forces_hosted_ci",
			upstreamPath:  "/acme/payment/deps.txt",
			upstreamBody:  "dep=2\n",
			wantHostedRun: true,
		},
		{
			name:          "merge_yaml_recheck_on_base_change_forces_hosted_ci",
			upstreamPath:  "/acme/payment/hot.lock",
			upstreamBody:  "lock=2\n",
			wantHostedRun: true,
		},
		{
			name:          "sensitive_path_change_forces_hosted_ci",
			upstreamPath:  "/acme/other/go.mod",
			upstreamBody:  "module example.com/other\n",
			wantHostedRun: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem, h, dispatcher, conn, _, sliceRef, oldBase := setupMultiFolderLocalCIEnv(t, map[string]string{
				"/acme/payment/.gitslice/Dockerfile":       dockerfile,
				"/acme/payment/.gitslice/automations.yaml": autoYAML,
				"/acme/payment/.gitslice/merge.yaml":       mergeYAML,
				"/acme/payment/deps.txt":                   "dep=1\n",
				"/acme/payment/hot.lock":                   "lock=1\n",
				"/acme/payment/src/app.go":                 "package src\nconst V = 1\n",
				"/acme/payment/src/helper.go":              "package src\nconst H = 1\n",
				"/acme/other/readme.md":                    "initial\n",
			})
			ctx := context.Background()
			alice := authctx.WithSubjectID(ctx, "user_alice")
			dana := authctx.WithSubjectID(ctx, "user_dana")

			// Advance HEAD while author's workspace is still on oldBase.
			_ = landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
				tc.upstreamPath: tc.upstreamBody,
			}, "upstream "+tc.name)
			if err := dispatcher.DrainOnce(ctx); err != nil {
				t.Fatalf("DrainOnce upstream: %v", err)
			}
			drainDaemonMessages(conn)

			// Author uploads local container CI result computed on oldBase.
			cs, ps := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, oldBase, "/acme/payment/src/app.go", "package src\nconst V = 2\n", tc.name, []*corev1.BundledCheckRun{{
				Name:           "payment/unit",
				Status:         "passed",
				Runtime:        "container",
				DockerfileHash: dfHash,
			}})
			if err := dispatcher.DrainOnce(ctx); err != nil {
				t.Fatalf("DrainOnce cs: %v", err)
			}

			runs, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps.GetId())
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantHostedRun {
				msg := waitForRunChecksMessage(t, conn)
				if msg.GetPatchsetId() != ps.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/unit" {
					t.Fatalf("expected hosted CI dispatch for payment/unit, got %+v", msg)
				}
				for _, r := range runs {
					if r.GetProvenance() == "self" {
						t.Fatalf("%s unexpectedly accepted stale self run: %+v", tc.name, r)
					}
				}
			} else {
				assertNoDaemonDispatch(t, conn, tc.name)
				if len(runs) != 1 || runs[0].GetProvenance() != "self" || runs[0].GetStatus() != "passed" {
					t.Fatalf("runs = %+v, want 1 passed self run", runs)
				}
			}
		})
	}
}

func TestLocalContainerCICarryoverOnBaseChangeRespectsCheckConfig(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)

	t.Run("trusted_carries_over_on_disjoint_base_move_and_reruns_on_overlap", func(t *testing.T) {
		autoYAML := `version: 1
defaults:
  required: true
automations:
  fast:
    on: [changeset.created, changeset.updated]
    local_ci: trusted
    paths: ["src/**"]
    action:
      bash:
        run: echo fast
  strict:
    on: [changeset.created, changeset.updated]
    local_ci: off
    paths: ["src/**"]
    action:
      bash:
        run: echo strict
  shared:
    on: [changeset.created, changeset.updated]
    local_ci: trusted
    paths: ["src/**", "/shared/**"]
    action:
      bash:
        run: echo shared
`
		mem, h, dispatcher, conn, _, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
			"/acme/payment/.gitslice/Dockerfile":       dockerfile,
			"/acme/payment/.gitslice/automations.yaml": autoYAML,
			"/acme/payment/src/app.go":                 "package src\nconst V = 1\n",
			"/acme/other/note.txt":                     "v1\n",
			"/acme/shared/lib.go":                      "package shared\nconst S = 1\n",
		})
		ctx := context.Background()
		alice := authctx.WithSubjectID(ctx, "user_alice")
		dana := authctx.WithSubjectID(ctx, "user_dana")

		cs, _ := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, baseCommit, "/acme/payment/src/app.go", "package src\nconst V = 2\n", "mixed checks", []*corev1.BundledCheckRun{
			{Name: "payment/fast", Status: "passed", Runtime: "container", DockerfileHash: dfHash},
			{Name: "payment/strict", Status: "passed", Runtime: "container", DockerfileHash: dfHash},
			{Name: "payment/shared", Status: "passed", Runtime: "container", DockerfileHash: dfHash},
		})
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatalf("DrainOnce ps1: %v", err)
		}
		// Only payment/strict (local_ci: off) dispatches to hosted CI.
		msg := waitForRunChecksMessage(t, conn)
		if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/strict" {
			t.Fatalf("expected only payment/strict dispatched on ps1, got %+v", msg.GetChecks())
		}
		if _, err := mem.Checks.UpdateCheckRunStatus(ctx, msg.GetChecks()[0].GetRunId(), "passed", 0, "hosted strict ok"); err != nil {
			t.Fatal(err)
		}

		// 1. Disjoint upstream commit (/acme/other/note.txt) -> gs sync (ps2) MUST carry over ALL THREE checks (self + ci + self) with ZERO hosted CI reruns!
		headDisjoint := landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
			"/acme/other/note.txt": "v2\n",
		}, "disjoint update")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		ps2 := syncChangesetOntoHead(t, dana, h, cs, headDisjoint)
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatalf("DrainOnce ps2: %v", err)
		}
		assertNoDaemonDispatch(t, conn, "disjoint base move should carry over self and ci checks")

		runs2, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps2.GetId())
		if err != nil {
			t.Fatal(err)
		}
		byName2 := latestCheckRunsByName(runs2)
		for name, wantProv := range map[string]string{"payment/fast": "self", "payment/strict": "ci", "payment/shared": "self"} {
			r := byName2[name]
			if r == nil || r.GetStatus() != "passed" || r.GetProvenance() != wantProv {
				t.Fatalf("ps2 %s = %+v, want status=passed provenance=%s", name, r, wantProv)
			}
			if _, ok := ParseCarryoverMetadata(r.GetSummary()); !ok {
				t.Fatalf("ps2 %s summary %q missing carryover metadata", name, r.GetSummary())
			}
		}

		// 2. Upstream commit touching /acme/shared/lib.go -> overlaps ONLY payment/shared's paths!
		// On ps3, payment/fast (self) and payment/strict (ci) MUST still carry over, while ONLY payment/shared reruns on hosted CI!
		headShared := landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
			"/acme/shared/lib.go": "package shared\nconst S = 2\n",
		}, "shared lib update")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		ps3 := syncChangesetOntoHead(t, dana, h, cs, headShared)
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatalf("DrainOnce ps3: %v", err)
		}
		msg3 := waitForRunChecksMessage(t, conn)
		if msg3.GetPatchsetId() != ps3.GetId() || len(msg3.GetChecks()) != 1 || msg3.GetChecks()[0].GetName() != "payment/shared" {
			t.Fatalf("expected ONLY payment/shared dispatched on ps3, got %+v", msg3)
		}
		assertNoDaemonDispatch(t, conn, "no extra checks dispatched on ps3")

		// Once hosted payment/shared passes on ps3, submit succeeds!
		if _, err := mem.Checks.UpdateCheckRunStatus(ctx, msg3.GetChecks()[0].GetRunId(), "passed", 0, "hosted shared ok"); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: ps3.GetId(),
		}); err != nil {
			t.Fatalf("submit ps3 after hosted payment/shared passed: %v", err)
		}
	})

	t.Run("review_policy_carries_over_on_disjoint_base_move_and_still_requires_approval", func(t *testing.T) {
		autoYAML := `version: 1
defaults:
  required: true
  local_ci: review
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: echo unit
`
		mem, h, dispatcher, conn, _, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
			"/acme/payment/.gitslice/Dockerfile":       dockerfile,
			"/acme/payment/.gitslice/automations.yaml": autoYAML,
			"/acme/payment/app.go":                     "package payment\nconst V = 1\n",
			"/acme/other/note.txt":                     "v1\n",
		})
		ctx := context.Background()
		alice := authctx.WithSubjectID(ctx, "user_alice")
		dana := authctx.WithSubjectID(ctx, "user_dana")
		carol := authctx.WithSubjectID(ctx, "user_carol")

		cs, _ := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 2\n", "review carryover", []*corev1.BundledCheckRun{{
			Name:           "payment/unit",
			Status:         "passed",
			Runtime:        "container",
			DockerfileHash: dfHash,
		}})
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		assertNoDaemonDispatch(t, conn, "ps1 local_ci: review")

		headDisjoint := landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
			"/acme/other/note.txt": "v2\n",
		}, "disjoint update")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		ps2 := syncChangesetOntoHead(t, dana, h, cs, headDisjoint)
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		assertNoDaemonDispatch(t, conn, "ps2 disjoint local_ci: review should carry over")

		// Carried-over self run still enforces local_ci: review -> blocks without reviewer approval!
		_, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: ps2.GetId(),
		})
		wantCode(t, err, codes.FailedPrecondition, "submit carried-over self check before reviewer approval")

		// Independent reviewer approves -> submit succeeds without hosted CI!
		if _, err := h.Changeset.ApproveChangeset(carol, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: ps2.GetId(),
		}); err != nil {
			t.Fatalf("submit after reviewer approval on carried-over ps2: %v", err)
		}
	})

	t.Run("merge_yaml_recheck_on_base_change_forces_hosted_ci_on_merge_on_submit", func(t *testing.T) {
		autoYAML := `version: 1
defaults:
  required: true
  local_ci: trusted
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: echo unit
`
		mergeYAML := `version: 1
rules:
  - paths: ["hot.lock"]
    merge: newest
    recheck_on_base_change: true
`
		mem, h, dispatcher, conn, slice, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
			"/acme/payment/.gitslice/Dockerfile":       dockerfile,
			"/acme/payment/.gitslice/automations.yaml": autoYAML,
			"/acme/payment/.gitslice/merge.yaml":       mergeYAML,
			"/acme/payment/hot.lock":                   "v1\n",
			"/acme/payment/app.go":                     "package payment\nconst V = 1\n",
		})
		ctx := context.Background()
		alice := authctx.WithSubjectID(ctx, "user_alice")
		dana := authctx.WithSubjectID(ctx, "user_dana")

		if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
			t.Fatal(err)
		}

		cs, ps1 := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 2\n", "hot lock recheck", []*corev1.BundledCheckRun{{
			Name:           "payment/unit",
			Status:         "passed",
			Runtime:        "container",
			DockerfileHash: dfHash,
		}})
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		assertNoDaemonDispatch(t, conn, "ps1 local_ci: trusted")

		// Upstream changes hot.lock (governed by merge.yaml recheck_on_base_change: true).
		_ = landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
			"/acme/payment/hot.lock": "v2\n",
		}, "bump hot.lock")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		// Submit triggers merge_on_submit -> creates ps2 -> refuses carryover -> dispatches hosted CI!
		_, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: ps1.GetId(),
		})
		if err == nil {
			t.Fatal("expected SubmitChangeset to rebase and wait for hosted CI after hot.lock base change")
		}
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		refreshed, err := mem.Changesets.Get(ctx, cs.GetId())
		if err != nil {
			t.Fatal(err)
		}
		ps2 := currentPatchset(refreshed)
		if ps2.GetId() == ps1.GetId() {
			t.Fatalf("expected merge_on_submit to create ps2, still at %s", ps1.GetId())
		}
		msg := waitForRunChecksMessage(t, conn)
		if msg.GetPatchsetId() != ps2.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/unit" {
			t.Fatalf("expected hosted CI dispatch on ps2 after hot.lock base change, got %+v", msg)
		}
		if _, err := mem.Checks.UpdateCheckRunStatus(ctx, msg.GetChecks()[0].GetRunId(), "passed", 0, "hosted ok"); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: ps2.GetId(),
		}); err != nil {
			t.Fatalf("submit after hosted CI passed on ps2: %v", err)
		}
	})

	t.Run("local_ci_off_refuses_self_carryover_on_disjoint_base_move", func(t *testing.T) {
		autoYAML := `version: 1
defaults:
  required: true
automations:
  strict:
    on: [changeset.created, changeset.updated]
    local_ci: off
    action:
      bash:
        run: echo strict
`
		mem, h, dispatcher, conn, _, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
			"/acme/payment/.gitslice/Dockerfile":       dockerfile,
			"/acme/payment/.gitslice/automations.yaml": autoYAML,
			"/acme/payment/app.go":                     "package payment\nconst V = 1\n",
			"/acme/other/note.txt":                     "v1\n",
		})
		ctx := context.Background()
		alice := authctx.WithSubjectID(ctx, "user_alice")
		dana := authctx.WithSubjectID(ctx, "user_dana")

		cs, ps1 := createDraftWithEditsForHotMergeTest(t, dana, h, sliceRef, baseCommit, map[string]string{
			"/acme/payment/app.go": "package payment\nconst V = 2\n",
		}, "legacy self under local_ci off")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		// Simulate a pre-existing self check run on ps1 (e.g., recorded before a CI daemon was attached).
		selfRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
			ChangesetID: cs.GetId(),
			PatchsetID:  ps1.GetId(),
			CheckName:   "payment/strict",
			Provenance:  "self",
			Status:      "running",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mem.Checks.UpdateCheckRunStatus(ctx, selfRun.GetId(), "passed", 0, "local ok"); err != nil {
			t.Fatal(err)
		}

		headDisjoint := landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
			"/acme/other/note.txt": "v2\n",
		}, "disjoint update")
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		drainDaemonMessages(conn)

		ps2 := syncChangesetOntoHead(t, dana, h, cs, headDisjoint)
		if err := dispatcher.DrainOnce(ctx); err != nil {
			t.Fatal(err)
		}
		refreshed, _ := mem.Changesets.Get(ctx, cs.GetId())
		decision, err := h.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
		if err != nil {
			t.Fatal(err)
		}
		if decision.Allowed {
			t.Fatalf("local_ci: off MUST refuse self carryover even on disjoint base move: %+v", decision)
		}
		msg := waitForRunChecksMessage(t, conn)
		if msg.GetPatchsetId() != ps2.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/strict" {
			t.Fatalf("expected hosted CI dispatch for local_ci: off check on ps2, got %+v", msg)
		}
	})
}

func TestLocalContainerCIDockerfileBaseChangeForcesRebaseAndHostedCI(t *testing.T) {
	const dfV1 = "FROM golang:1.24\n"
	const dfV2 = "FROM golang:1.24.1\n"
	autoYAML := `version: 1
defaults:
  required: true
  local_ci: trusted
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: echo unit
`
	mem, h, dispatcher, conn, slice, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
		"/acme/payment/.gitslice/Dockerfile":       dfV1,
		"/acme/payment/.gitslice/automations.yaml": autoYAML,
		"/acme/payment/app.go":                     "package payment\nconst V = 1\n",
	})
	ctx := context.Background()
	alice := authctx.WithSubjectID(ctx, "user_alice")
	dana := authctx.WithSubjectID(ctx, "user_dana")

	cs, ps1 := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 2\n", "dockerfile change test", []*corev1.BundledCheckRun{{
		Name:           "payment/unit",
		Status:         "passed",
		Runtime:        "container",
		DockerfileHash: sha256Prefixed(dfV1),
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoDaemonDispatch(t, conn, "ps1 matches dfV1")

	// Upstream updates .gitslice/Dockerfile on main.
	_ = landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
		"/acme/payment/.gitslice/Dockerfile": dfV2,
	}, "upgrade Dockerfile")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	drainDaemonMessages(conn)

	// With merge_on_submit OFF, SubmitChangeset blocks as stale base because the Dockerfile changed!
	_, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	})
	if err == nil || !strings.Contains(err.Error(), "container Dockerfile /acme/payment/.gitslice/Dockerfile") {
		t.Fatalf("SubmitChangeset err = %v, want stale container Dockerfile error", err)
	}

	// With merge_on_submit ON, SubmitChangeset rebases onto dfV2, refuses carryover, and dispatches hosted CI!
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	_, err = h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	})
	if err == nil {
		t.Fatal("expected merge_on_submit to wait for hosted CI after Dockerfile base change")
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	refreshed, _ := mem.Changesets.Get(ctx, cs.GetId())
	ps2 := currentPatchset(refreshed)
	if ps2.GetId() == ps1.GetId() {
		t.Fatal("expected merge_on_submit to create ps2")
	}
	msg := waitForRunChecksMessage(t, conn)
	if msg.GetPatchsetId() != ps2.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/unit" {
		t.Fatalf("expected hosted CI dispatch on ps2 after Dockerfile change, got %+v", msg)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, msg.GetChecks()[0].GetRunId(), "passed", 0, "hosted ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	}); err != nil {
		t.Fatalf("submit after hosted CI passed on ps2: %v", err)
	}
}

func TestIdenticalTreeReuseRespectsLocalCIOffOnHead(t *testing.T) {
	const dockerfile = "FROM golang:1.24\n"
	dfHash := sha256Prefixed(dockerfile)
	autoTrusted := `version: 1
defaults:
  required: true
  local_ci: trusted
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: echo unit
`
	autoOff := `version: 1
defaults:
  required: true
  local_ci: off
automations:
  unit:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: echo unit
`
	mem, h, dispatcher, conn, _, sliceRef, baseCommit := setupMultiFolderLocalCIEnv(t, map[string]string{
		"/acme/payment/.gitslice/Dockerfile":       dockerfile,
		"/acme/payment/.gitslice/automations.yaml": autoTrusted,
		"/acme/payment/app.go":                     "package payment\nconst V = 1\n",
	})
	ctx := context.Background()
	alice := authctx.WithSubjectID(ctx, "user_alice")
	dana := authctx.WithSubjectID(ctx, "user_dana")

	// ps1 has a valid local container run under local_ci: trusted.
	cs, ps1 := createPatchsetWithBundledForSlice(t, dana, h, sliceRef, baseCommit, "/acme/payment/app.go", "package payment\nconst V = 2\n", "identical tree local_ci off", []*corev1.BundledCheckRun{{
		Name:           "payment/unit",
		Status:         "passed",
		Runtime:        "container",
		DockerfileHash: dfHash,
	}})
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoDaemonDispatch(t, conn, "ps1 local_ci: trusted")

	// Admin changes local_ci to off on HEAD.
	_ = landUpstreamBypassingCI(t, alice, mem, h, sliceRef, map[string]string{
		"/acme/payment/.gitslice/automations.yaml": autoOff,
	}, "set local_ci off")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatal(err)
	}
	drainDaemonMessages(conn)

	// Push ps2 (different edit) and then ps3 reverting back to ps1's exact edit
	// so ps3 is a distinct patchset with an identical ResultTreeId to ps1.
	uploadV3, err := h.Blob.UploadBlob(dana, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 3\n"),
		Slice: sliceRef,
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
	drainDaemonMessages(conn)

	uploadV2, err := h.Blob.UploadBlob(dana, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: sliceRef,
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
	// Identical-tree reuse MUST NOT carry over self now that HEAD has local_ci: off -> hosted CI MUST run!
	msg := waitForRunChecksMessage(t, conn)
	if msg.GetPatchsetId() != ps3.GetId() || len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetName() != "payment/unit" {
		t.Fatalf("expected hosted CI dispatch on identical-tree ps3 under local_ci: off, got %+v", msg)
	}
}
