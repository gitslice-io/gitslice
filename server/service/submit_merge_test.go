package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestAcceptedExpectedPatchsetMeansTheServersMergeOfIt(t *testing.T) {
	merged := &corev1.Changeset{
		CurrentPatchsetId: "ps2",
		Patchsets:         []*corev1.Patchset{{Id: "ps1"}, {Id: "ps2", Kind: storage.SubmitMergeKind}},
	}
	if got := acceptedExpectedPatchset(merged, "ps1"); got != "ps2" {
		t.Fatalf("expected ps1 on a server merge of it = %q, want ps2", got)
	}
	for _, expected := range []string{"", "ps2", "ps0"} {
		if got := acceptedExpectedPatchset(merged, expected); got != expected {
			t.Fatalf("expected %q = %q, want it unchanged", expected, got)
		}
	}
	// A patchset the author made is not taken for one they did not see.
	authored := &corev1.Changeset{
		CurrentPatchsetId: "ps2",
		Patchsets:         []*corev1.Patchset{{Id: "ps1"}, {Id: "ps2"}},
	}
	if got := acceptedExpectedPatchset(authored, "ps1"); got != "ps1" {
		t.Fatalf("expected ps1 on an author's ps2 = %q, want ps1 (a conflict)", got)
	}
}

func TestIsStaleBaseOnlyMatchesTheStaleBaseRefusal(t *testing.T) {
	if !isStaleBase(storage.NewSubmitBlockedError(storage.SubmitBlockCodeStalePathBase, "custom stale message")) {
		t.Fatal("typed SubmitBlockCodeStalePathBase error is not recognized")
	}
	if !isStaleBase(fmt.Errorf("%w: %s", storage.ErrConflict, storage.StaleBaseReason)) {
		t.Fatal("the stale-base refusal is not recognized")
	}
	for _, err := range []error{
		nil,
		errors.New(storage.StaleBaseReason),
		storage.NewSubmitBlockedError(storage.SubmitBlockCodeApprovalsMissing, storage.StaleBaseReason),
		fmt.Errorf("%w: required approvals not satisfied", storage.ErrConflict),
	} {
		if isStaleBase(err) {
			t.Fatalf("isStaleBase(%v) = true", err)
		}
	}
}

func TestConflictPathListShowsFiveAndCountsTheRest(t *testing.T) {
	var conflicts []*corev1.PatchsetConflict
	for i := 0; i < 7; i++ {
		conflicts = append(conflicts, &corev1.PatchsetConflict{Path: fmt.Sprintf("/a/%d", i)})
	}
	if got := conflictPathList(conflicts); got != "/a/0, /a/1, /a/2, /a/3, /a/4 and 2 more" {
		t.Fatalf("conflictPathList = %q", got)
	}
}

func setupCarryoverTestEnv(t *testing.T, slug string, initialFiles map[string]string) (*memory.Stores, *Handlers, context.Context, *corev1.SliceRef, string, func()) {
	t.Helper()
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "carryover-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Runners.ExposeRunner(ctx, runner.GetId(), slice.Id, "user_alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(ctx, slice.Id, []string{runner.GetId()}); err != nil {
		t.Fatal(err)
	}
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "inst"), 0)

	// Land initial seed files directly via a seed changeset with no required checks yet.
	seedBase := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, initialFiles, "seed "+slug)
	return mem, handlers, ctx, sliceRef, seedBase, func() {
		handlers.Runner.hub.UnregisterDaemon(conn)
	}
}

func passAllDispatchedChecks(t *testing.T, ctx context.Context, handlers *Handlers, csID, patchsetID string, summaries map[string]string) []*corev1.CheckVerdict {
	t.Helper()
	runs, _, err := handlers.Workflow.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: csID,
		PatchsetID:  patchsetID,
		Limit:       50,
	})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	exitZero := 0
	for _, run := range runs {
		fresh, gerr := handlers.Workflow.Workflows.GetRun(ctx, run.ID)
		if gerr == nil {
			run = fresh
		}
		if run.Phase == "completed" {
			continue
		}
		epoch := run.ExecutionEpoch
		if run.Phase == "queued" {
			claimed, _, cerr := handlers.Workflow.Workflows.ClaimRunnerRun(ctx, run.ID, "rnr_carryover", "rnr_carryover/inst", "wls_"+run.ID, 0, time.Minute, time.Minute)
			if cerr != nil {
				t.Fatalf("ClaimRunnerRun(%s): %v", run.WorkflowID, cerr)
			}
			epoch = claimed.ExecutionEpoch
		}
		if summary, ok := summaries[run.WorkflowID]; ok && summary != "" {
			_ = handlers.Workflow.Workflows.SetRunFailureDetails(ctx, run.ID, epoch, summary, 0, "")
		}
		if _, ferr := handlers.Workflow.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, epoch, "success", "", &exitZero); ferr != nil {
			t.Fatalf("FinishRunAndPromoteStaged(%s): %v", run.WorkflowID, ferr)
		}
		finished, gerr := handlers.Workflow.Workflows.GetRun(ctx, run.ID)
		if gerr != nil {
			t.Fatalf("GetRun(%s): %v", run.ID, gerr)
		}
		handlers.Workflow.Engine.OnRunFinalized(ctx, finished)
	}
	resp, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{
		ChangesetId: csID,
		PatchsetId:  patchsetID,
	})
	if err != nil {
		t.Fatalf("ListChecks after pass: %v", err)
	}
	return resp.GetChecks()
}

func landUpstreamBypassingCI(t *testing.T, ctx context.Context, mem *memory.Stores, handlers *Handlers, sliceRef *corev1.SliceRef, files map[string]string, title string) string {
	t.Helper()
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, ps := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, ref.CommitId, files, title)
	if _, err := mem.Changesets.SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: ps.Id,
		BypassRequirements:        true,
	}); err != nil {
		t.Fatalf("SubmitChangeset(%s): %v", title, err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending(%s): %v", title, err)
	}
	after, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	return after.CommitId
}

func syncChangesetOntoHead(t *testing.T, ctx context.Context, handlers *Handlers, cs *corev1.Changeset, newHead string) *corev1.Patchset {
	t.Helper()
	latest, err := handlers.Changeset.Changesets.Get(ctx, cs.Id)
	if err != nil {
		t.Fatalf("Get(%s): %v", cs.Id, err)
	}
	cur := currentPatchset(latest)
	ps, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:               latest.Id,
		ExpectedCurrentPatchsetId: latest.CurrentPatchsetId,
		BaseCommitId:              newHead,
		BaseKind:                  "commit",
		PatchsetKind:              "sync",
		FileEdits:                 cur.GetFileEdits(),
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(sync onto %s): %v", newHead, err)
	}
	return ps
}

func TestOptimisticPushrebasePathDisjointCarryoverLandsImmediately(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "pushrebase-ok", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 2
checks:
  unit-a:
    required: true
    base_sensitive: false
    reuse_on_rebase: true
    paths: ["svc-a/**"]
    dependency_paths: ["svc-a/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go test ./svc-a/..."
  lint-a:
    required: false
    base_sensitive: false
    reuse_on_rebase: true
    paths: ["svc-a/**"]
    dependency_paths: ["svc-a/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go vet ./svc-a/..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
		"/acme/svc-b/worker.go":  "package svcb\nfunc W() int { return 1 }\n",
	})
	defer cleanup()

	// Create draft editing /acme/svc-a/handler.go and pass CI checks on ps1.
	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "update svc-a")
	passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, map[string]string{
		"unit-a": "12 tests passed",
		"lint-a": "vet clean",
	})

	// Land an unrelated upstream commit touching /acme/svc-b/worker.go.
	newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc-b/worker.go": "package svcb\nfunc W() int { return 2 }\n",
	}, "unrelated svc-b update")

	// Drain any messages from earlier dispatches before syncing cs.
	onlineIDs := handlers.Runner.hub.OnlineDaemonIDs()
	if len(onlineIDs) != 1 {
		t.Fatalf("expected 1 runner conn, got %d", len(onlineIDs))
	}
	conn := handlers.Runner.hub.Conns(onlineIDs[0])[0]
	for {
		select {
		case <-conn.Send:
		default:
			goto drained
		}
	}
drained:

	// Rebase cs onto newHead through the public UpdateChangeset(PatchsetKind="sync") RPC.
	ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
	if ps2 == nil || ps2.BaseCommitId != newHead || ps2.Kind != storage.RestackKind {
		t.Fatalf("ps2 = %+v, want RestackKind on %s", ps2, newHead)
	}

	// Verify NO new AssignRuns was dispatched to the runner (redundant CI skipped!).
	select {
	case msg := <-conn.Send:
		if msg.GetAssignRuns() != nil {
			t.Fatalf("unexpected redundant CI dispatch after path-disjoint rebase: %+v", msg.GetAssignRuns())
		}
	case <-time.After(30 * time.Millisecond):
	}

	// Verify both passed checks were carried over onto ps2 with semantic carryover evidence.
	checksResp, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{
		ChangesetId: cs.Id,
		PatchsetId:  ps2.Id,
	})
	if err != nil {
		t.Fatalf("ListChecks(ps2): %v", err)
	}
	if len(checksResp.GetChecks()) != 2 {
		t.Fatalf("ps2 checks = %d, want 2 carried-over checks", len(checksResp.GetChecks()))
	}
	for _, chk := range checksResp.GetChecks() {
		if chk.GetStatus() != "passed" {
			t.Fatalf("carried check %s status = %q, want passed", chk.GetCheckKey(), chk.GetStatus())
		}
		if chk.GetActiveEvidence().GetReusedFromSubjectId() == "" {
			t.Fatalf("carried check %s missing ReusedFromSubjectId: %+v", chk.GetCheckKey(), chk.GetActiveEvidence())
		}
	}

	// SubmitChangeset on ps2 lands IMMEDIATELY without waiting for redundant CI!
	sub, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	})
	if err != nil {
		t.Fatalf("SubmitChangeset after path-disjoint rebase failed: %v", err)
	}
	if sub.GetStatus() != "pending_publish" && sub.GetStatus() != "submitted" {
		t.Fatalf("unexpected submit status: %+v", sub)
	}
}

func TestOptimisticPushrebaseCarryoverRefusedOnOverlappingPath(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "pushrebase-overlap", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 2
checks:
  unit-a:
    required: true
    base_sensitive: false
    reuse_on_rebase: true
    paths: ["svc-a/**"]
    dependency_paths: ["svc-a/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go test ./svc-a/..."
`,
		"/acme/svc-a/shared.txt": "line1\nline2\nline3\nline4\nline5\n",
	})
	defer cleanup()

	// cs1 edits bottom line and passes CI on ps1.
	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/shared.txt": "line1\nline2\nline3\nline4\nline5-cs1\n",
	}, "edit bottom")
	passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, nil)

	// Upstream edits top line of the SAME file (clean 3-way merge, but overlapping path!).
	landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc-a/shared.txt": "line1-upstream\nline2\nline3\nline4\nline5\n",
	}, "edit top upstream")

	// SubmitChangeset triggers merge_on_submit -> ps2 -> MUST refuse carryover and require fresh CI!
	_, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
	})
	if err == nil || !strings.Contains(err.Error(), "unit-a") {
		t.Fatalf("SubmitChangeset err = %v, want pending unit-a check after overlapping path merge", err)
	}

	refreshed, err := mem.Changesets.Get(ctx, cs.Id)
	if err != nil {
		t.Fatal(err)
	}
	checksResp, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{
		ChangesetId: cs.Id,
		PatchsetId:  refreshed.CurrentPatchsetId,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checksResp.GetChecks() {
		if c.GetStatus() == "passed" {
			t.Fatalf("overlapping path must NOT carry over passed check %s: %+v", c.GetCheckKey(), c)
		}
	}
}

func TestSemanticCarryoverRulesEnforceSensitiveAndDependencyPaths(t *testing.T) {
	baseInput := workflowspec.EvidenceFingerprintInput{
		ResultTreeID:           "sha256:tree1",
		ProducerRevisionDigest: "sha256:rev1",
		ContainerSpecDigest:    "sha256:ctr1",
		CheckoutScopeHash:      "sha256:scope1",
		RunnerTrustClass:       workflowspec.TrustClassPool,
		SecurityPolicyDigest:   string(workflowspec.EgressOffline),
	}
	fp, valid := workflowspec.ComputeEvidenceFingerprint(baseInput)
	if !valid || fp == "" {
		t.Fatal("expected valid evidence fingerprint")
	}
	prior := storage.CheckEvidenceRecord{
		ID:                  "cev_prior",
		SubjectID:           "vsub_1",
		CheckKey:            "unit-a",
		EvidenceKind:        "runner_execution",
		ReportedStatus:      "passed",
		EvidenceFingerprint: fp,
	}
	check := workflowspec.CompiledCheck{
		Key:               "unit-a",
		Required:          true,
		BaseSensitive:     false,
		ReuseOnRebase:     true,
		DependencyPaths:   []string{"acme/svc-a/**"},
		InvalidationPaths: []string{"acme/scripts/env.sh"},
	}

	// Disjoint non-sensitive upstream edit allows mechanical rebase carryover.
	if _, ok := workflows.CanCarryOverEvidence(prior, check, baseInput, true, []string{"/acme/svc-b/worker.go"}); !ok {
		t.Fatal("expected path-disjoint non-sensitive rebase to carry over")
	}

	// Sensitive CI paths always block carryover even when outside dependency_paths.
	for _, p := range []string{
		"/acme/.gitslice/config.yaml",
		"/acme/svc-b/.gitslice/config.yaml",
		"/acme/Dockerfile",
		"/acme/ci/build.sh",
		"/acme/ops/ci/deploy.sh",
		"/acme/ops/proto/gen.sh",
	} {
		if _, ok := workflows.CanCarryOverEvidence(prior, check, baseInput, true, []string{p}); ok {
			t.Fatalf("sensitive path %s must block carryover", p)
		}
	}

	// Dependency path overlap blocks carryover.
	if _, ok := workflows.CanCarryOverEvidence(prior, check, baseInput, true, []string{"/acme/svc-a/helper.go"}); ok {
		t.Fatal("dependency_paths overlap must block carryover")
	}

	// Invalidation path (e.g. build input) blocks carryover.
	if _, ok := workflows.CanCarryOverEvidence(prior, check, baseInput, true, []string{"/acme/scripts/env.sh"}); ok {
		t.Fatal("invalidation_paths overlap must block carryover")
	}

	// base_sensitive: true or reuse_on_rebase: false blocks mechanical rebase carryover.
	baseSensCheck := check
	baseSensCheck.BaseSensitive = true
	if _, ok := workflows.CanCarryOverEvidence(prior, baseSensCheck, baseInput, true, []string{"/acme/svc-b/worker.go"}); ok {
		t.Fatal("base_sensitive: true must block mechanical rebase carryover")
	}
	noReuseCheck := check
	noReuseCheck.ReuseOnRebase = false
	if _, ok := workflows.CanCarryOverEvidence(prior, noReuseCheck, baseInput, true, []string{"/acme/svc-b/worker.go"}); ok {
		t.Fatal("reuse_on_rebase: false must block mechanical rebase carryover")
	}

	// Non-execution evidence (user_attestation, external_attestation, administrative_override) NEVER carries over.
	for _, kind := range []string{"user_attestation", "external_attestation", "administrative_override"} {
		badPrior := prior
		badPrior.EvidenceKind = kind
		if _, ok := workflows.CanCarryOverEvidence(badPrior, check, baseInput, false, nil); ok {
			t.Fatalf("evidence_kind %q must never carry over", kind)
		}
	}
}

func TestOptimisticPushrebaseCarryoverRefusedWhenRequiredCheckMissingOrFailed(t *testing.T) {
	cases := []struct {
		name           string
		lintConclusion string // "" means leave queued (missing pass)
	}{
		{name: "required_check_still_queued", lintConclusion: ""},
		{name: "required_check_failed", lintConclusion: "failure"},
		{name: "required_check_errored", lintConclusion: "infra_error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "req-"+tc.name, map[string]string{
				"/acme/.gitslice/config.yaml": `version: 2
checks:
  unit-a:
    required: true
    base_sensitive: false
    reuse_on_rebase: true
    paths: ["svc-a/**"]
    dependency_paths: ["svc-a/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go test ./svc-a/..."
  lint-a:
    required: true
    base_sensitive: false
    reuse_on_rebase: true
    paths: ["svc-a/**"]
    dependency_paths: ["svc-a/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go vet ./svc-a/..."
`,
				"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
				"/acme/svc-b/worker.go":  "package svcb\nfunc W() int { return 1 }\n",
			})
			defer cleanup()

			cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
				"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
			}, "edit handler")

			runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
				ChangesetID: cs.Id,
				PatchsetID:  ps1.Id,
				Limit:       20,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, run := range runs {
				if fresh, gerr := mem.Workflows.GetRun(ctx, run.ID); gerr == nil {
					run = fresh
				}
				epoch := run.ExecutionEpoch
				switch run.WorkflowID {
				case "unit-a":
					if run.Phase == "queued" {
						claimed, _, cerr := mem.Workflows.ClaimRunnerRun(ctx, run.ID, "rnr_1", "rnr_1/inst", "wls_u", 0, time.Minute, time.Minute)
						if cerr != nil {
							t.Fatal(cerr)
						}
						epoch = claimed.ExecutionEpoch
					}
					exitZero := 0
					if _, ferr := mem.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, epoch, "success", "", &exitZero); ferr != nil {
						t.Fatal(ferr)
					}
					fin, _ := mem.Workflows.GetRun(ctx, run.ID)
					handlers.Workflow.Engine.OnRunFinalized(ctx, fin)
				case "lint-a":
					if tc.lintConclusion != "" {
						if run.Phase == "queued" {
							claimed, _, cerr := mem.Workflows.ClaimRunnerRun(ctx, run.ID, "rnr_1", "rnr_1/inst", "wls_l", 0, time.Minute, time.Minute)
							if cerr != nil {
								t.Fatal(cerr)
							}
							epoch = claimed.ExecutionEpoch
						}
						exitOne := 1
						if _, ferr := mem.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, epoch, tc.lintConclusion, "", &exitOne); ferr != nil {
							t.Fatal(ferr)
						}
						fin, _ := mem.Workflows.GetRun(ctx, run.ID)
						handlers.Workflow.Engine.OnRunFinalized(ctx, fin)
					}
				}
			}

			// Upstream lands completely unrelated non-sensitive change.
			newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
				"/acme/svc-b/worker.go": "package svcb\nfunc W() int { return 2 }\n",
			}, "unrelated update")

			ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
			if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
				ChangesetId:               cs.Id,
				ExpectedCurrentPatchsetId: ps2.Id,
			}); err == nil {
				t.Fatal("SubmitChangeset MUST block when prior required check was not passed")
			}
		})
	}
}

func TestLockMergeTargetDistributedSerializationAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	stores := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}
	podA := New(stores, mem.Objects, nil, Options{
		LeaseCoordinator: mem.Coordinator,
		NodeID:           "pod-a",
	})
	podB := New(stores, mem.Objects, nil, Options{
		LeaseCoordinator: mem.Coordinator,
		NodeID:           "pod-b",
	})

	cs := &corev1.Changeset{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
	}

	unlockA, err := podA.Changeset.lockMergeTarget(ctx, cs)
	if err != nil {
		t.Fatalf("podA lockMergeTarget: %v", err)
	}

	// While podA holds the distributed lease, a short-deadline podB acquisition must cancel cleanly
	// and release its local keylock.
	shortCtx, cancelShort := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancelShort()
	if _, err := podB.Changeset.lockMergeTarget(shortCtx, cs); !errors.Is(err, context.DeadlineExceeded) {
		unlockA()
		t.Fatalf("podB lockMergeTarget while podA held lease = %v, want DeadlineExceeded", err)
	}
	if got := podB.Changeset.changesetCore.mergeLocks.Len(); got != 0 {
		unlockA()
		t.Fatalf("podB local mergeLocks.Len() after failed acquire = %d, want 0", got)
	}

	// Concurrent podB waiter must block until podA unlocks, then acquire immediately.
	acquiredB := make(chan func(), 1)
	errB := make(chan error, 1)
	go func() {
		u, lockErr := podB.Changeset.lockMergeTarget(ctx, cs)
		if lockErr != nil {
			errB <- lockErr
			return
		}
		acquiredB <- u
	}()

	select {
	case <-acquiredB:
		unlockA()
		t.Fatal("podB acquired merge target lock while podA still held distributed lease")
	case err := <-errB:
		unlockA()
		t.Fatalf("podB lockMergeTarget error: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	unlockA()
	select {
	case unlockB := <-acquiredB:
		unlockB()
	case err := <-errB:
		t.Fatalf("podB lockMergeTarget error after podA unlock: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("podB did not acquire merge target lock after podA unlocked")
	}

	if got := podA.Changeset.changesetCore.mergeLocks.Len(); got != 0 {
		t.Fatalf("podA mergeLocks.Len() = %d, want 0", got)
	}
	if got := podB.Changeset.changesetCore.mergeLocks.Len(); got != 0 {
		t.Fatalf("podB mergeLocks.Len() = %d, want 0", got)
	}
}

func TestEffectiveMergeOnSubmitFromMergeYAML(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "billing"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/billing", "/acme/shared"}, "private", 0)

	// Slice DB flag is off; /acme/billing/.gitslice/config.yaml turns it on;
	// /acme/shared/.gitslice/config.yaml explicitly turns it off.
	head := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/billing/.gitslice/config.yaml": "version: 2\nmerge:\n  merge_on_submit: true\n",
		"/acme/billing/svc.go":                "package billing\n",
		"/acme/shared/.gitslice/config.yaml":  "version: 2\nmerge:\n  merge_on_submit: false\n",
		"/acme/shared/money.go":               "package shared\n",
	}, "seed merge_on_submit configs")

	// Touching only /acme/billing -> enabled via .gitslice/merge.yaml even though slice DB flag is false.
	got, err := handlers.Changeset.effectiveMergeOnSubmit(ctx, slice, &corev1.Changeset{
		AffectedPaths: []string{"/acme/billing/svc.go"},
	}, head)
	if err != nil || !got {
		t.Fatalf("billing-only effectiveMergeOnSubmit = (%v, %v), want (true, nil)", got, err)
	}

	// Touching both /acme/billing (true) and /acme/shared (false) -> strictest false wins!
	got, err = handlers.Changeset.effectiveMergeOnSubmit(ctx, slice, &corev1.Changeset{
		AffectedPaths: []string{"/acme/billing/svc.go", "/acme/shared/money.go"},
	}, head)
	if err != nil || got {
		t.Fatalf("multi-dir strictest-wins effectiveMergeOnSubmit = (%v, %v), want (false, nil)", got, err)
	}

	// Even when legacy slice DB flag is true, explicit false in /acme/shared/.gitslice/merge.yaml wins!
	sliceWithDBTrue, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err = handlers.Changeset.effectiveMergeOnSubmit(ctx, sliceWithDBTrue, &corev1.Changeset{
		AffectedPaths: []string{"/acme/shared/money.go"},
	}, head)
	if err != nil || got {
		t.Fatalf("explicit false overrides DB true: effectiveMergeOnSubmit = (%v, %v), want (false, nil)", got, err)
	}
}
