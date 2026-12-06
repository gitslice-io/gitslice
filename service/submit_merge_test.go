package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
	if _, err := mem.Slices.SetCIDaemons(ctx, slice.Id, []string{"daemon-1"}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Agents.ExposeDaemon(ctx, "daemon-1", slice.Id, "test"); err != nil {
		t.Fatal(err)
	}
	conn := handlers.Agent.hub.RegisterDaemon("daemon-1", "daemon-1/inst", 0)

	// Land initial seed files directly via a seed changeset with no required checks yet.
	seedBase := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, initialFiles, "seed "+slug)
	return mem, handlers, ctx, sliceRef, seedBase, func() {
		handlers.Agent.hub.UnregisterDaemon(conn)
	}
}

func passAllDispatchedChecks(t *testing.T, ctx context.Context, handlers *Handlers, csID, patchsetID string, summaries map[string]string) []*corev1.CheckRun {
	t.Helper()
	runs, err := handlers.Check.Checks.ListCheckRuns(ctx, csID, patchsetID)
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	for _, run := range runs {
		if run.GetStatus() == "passed" {
			continue
		}
		summary := "ok"
		if s, ok := summaries[run.GetCheckName()]; ok {
			summary = s
		}
		if _, err := handlers.Check.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "passed", 0, summary); err != nil {
			t.Fatalf("UpdateCheckRunStatus(%s): %v", run.GetCheckName(), err)
		}
	}
	updated, err := handlers.Check.Checks.ListCheckRuns(ctx, csID, patchsetID)
	if err != nil {
		t.Fatalf("ListCheckRuns after pass: %v", err)
	}
	return updated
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
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
  lint-a:
    on: [changeset.created, changeset.updated]
    required: false
    paths: ["svc-a/**"]
    action:
      bash:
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
	conns := handlers.Agent.hub.Conns("daemon-1")
	if len(conns) != 1 {
		t.Fatalf("expected 1 daemon conn, got %d", len(conns))
	}
	conn := conns[0]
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

	// Verify NO new RunChecks was dispatched to the daemon (redundant CI skipped!).
	select {
	case msg := <-conn.Send:
		if msg.GetRunChecks() != nil {
			t.Fatalf("unexpected redundant CI dispatch after path-disjoint rebase: %+v", msg.GetRunChecks())
		}
	case <-time.After(30 * time.Millisecond):
	}

	// Verify both passed checks were carried over onto ps2 with structured metadata.
	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps2.Id)
	if err != nil {
		t.Fatalf("ListCheckRuns(ps2): %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("ps2 check runs = %d, want 2 carried-over runs", len(runs))
	}
	for _, run := range runs {
		if run.GetStatus() != "passed" {
			t.Fatalf("carried check %s status = %q, want passed", run.GetCheckName(), run.GetStatus())
		}
		meta, ok := ParseCarryoverMetadata(run.GetSummary())
		if !ok {
			t.Fatalf("check %s summary missing carryover metadata: %q", run.GetCheckName(), run.GetSummary())
		}
		if meta.Strategy != carryoverStrategyPathDisjoint || meta.FromPatchsetID != ps1.Id || meta.FromPatchsetNo != ps1.Number {
			t.Fatalf("unexpected carryover metadata on %s: %+v", run.GetCheckName(), meta)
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
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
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
	runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, refreshed.CurrentPatchsetId)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.GetStatus() == "passed" {
			t.Fatalf("overlapping path must NOT carry over passed check %s: %+v", r.GetCheckName(), r)
		}
	}
}

func TestOptimisticPushrebaseCarryoverRefusedOnSensitiveFiles(t *testing.T) {
	sensitiveCases := []struct {
		name string
		path string
		body string
	}{
		{name: "gitslice_automations", path: "/acme/.gitslice/automations.yaml", body: "version: 1\nautomations:\n  unit-a:\n    on: [changeset.created, changeset.updated]\n    required: true\n    paths: [\"svc-a/**\"]\n    action:\n      bash:\n        image: alpine\n        run: \"echo v2\"\n"},
		{name: "gitslice_owners", path: "/acme/.gitslice/owners.yaml", body: "version: 1\nowners: []\n"},
		{name: "go_mod", path: "/acme/go.mod", body: "module example.com/acme\ngo 1.24\n"},
		{name: "go_sum", path: "/acme/go.sum", body: "example.com/dep v1.0.0 h1:abc\n"},
		{name: "dockerfile", path: "/acme/Dockerfile", body: "FROM alpine:3.20\n"},
		{name: "lowercase_dockerfile", path: "/acme/dockerfile", body: "FROM alpine:3.20\n"},
		{name: "containerfile", path: "/acme/Containerfile", body: "FROM alpine:3.20\n"},
		{name: "vendor_file", path: "/acme/vendor/dep/a.go", body: "package dep\n"},
		{name: "golangci", path: "/acme/.golangci.yml", body: "run:\n  timeout: 5m\n"},
		{name: "ci_script", path: "/acme/ci/build.sh", body: "#!/bin/sh\necho build\n"},
		{name: "makefile", path: "/acme/Makefile", body: "test:\n\tgo test ./...\n"},
		{name: "lowercase_makefile", path: "/acme/makefile", body: "test:\n\tgo test ./...\n"},
		{name: "package_json", path: "/acme/package.json", body: "{\"name\":\"acme\",\"version\":\"1.0.1\"}\n"},
		{name: "pnpm_lock", path: "/acme/pnpm-lock.yaml", body: "lockfileVersion: '9.0'\n"},
		{name: "github_workflow", path: "/acme/.github/workflows/ci.yml", body: "name: ci\n"},
		{name: "nested_go_mod", path: "/acme/svc-b/go.mod", body: "module example.com/acme/svcb\ngo 1.24\n"},
	}

	for _, tc := range sensitiveCases {
		t.Run(tc.name, func(t *testing.T) {
			mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "sens-"+tc.name, map[string]string{
				"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
`,
				"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
			})
			defer cleanup()

			cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
				"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
			}, "edit svc-a")
			passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, nil)

			// Land sensitive upstream file (completely disjoint from /acme/svc-a/handler.go).
			newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
				tc.path: tc.body,
			}, "modify sensitive "+tc.name)

			ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)

			// Verify EvaluatePathDisjointCarryover explicitly refuses carryover.
			refreshed, err := mem.Changesets.Get(ctx, cs.Id)
			if err != nil {
				t.Fatal(err)
			}
			decision, err := handlers.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
			if err != nil {
				t.Fatalf("EvaluatePathDisjointCarryover: %v", err)
			}
			if decision.Allowed {
				t.Fatalf("carryover MUST be refused when sensitive path %s changed; got %+v", tc.path, decision)
			}

			// Verify unit-a was NOT carried over as passed on ps2, and SubmitChangeset blocks!
			runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps2.Id)
			if err != nil {
				t.Fatal(err)
			}
			for _, run := range runs {
				if run.GetStatus() == "passed" {
					t.Fatalf("sensitive path %s must NOT carry over passed run: %+v", tc.path, run)
				}
			}
			if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
				ChangesetId:               cs.Id,
				ExpectedCurrentPatchsetId: ps2.Id,
			}); err == nil {
				t.Fatalf("SubmitChangeset MUST block when sensitive path %s changed and fresh CI has not passed", tc.path)
			}
		})
	}
}

func TestOptimisticPushrebaseCarryoverRefusedWhenCheckPathsTriggerOverlaps(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "trigger-overlap", map[string]string{
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
		"/acme/svc-a/helper.go":  "package svca\nfunc H() int { return 1 }\n",
	})
	defer cleanup()

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "edit handler")
	passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, nil)

	// Upstream edits a DIFFERENT file inside svc-a/ (path-disjoint from handler.go,
	// non-sensitive, BUT overlaps unit-a's `paths: ["svc-a/**"]` trigger!).
	newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc-a/helper.go": "package svca\nfunc H() int { return 2 }\n",
	}, "edit helper in same trigger scope")

	ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
	refreshed, _ := mem.Changesets.Get(ctx, cs.Id)
	decision, err := handlers.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if decision.Allowed || decision.AllRequiredCarried {
		t.Fatalf("carryover MUST be refused when check paths trigger overlaps upstream commit: %+v", decision)
	}
	if _, ok := decision.DisqualifiedChecks["unit-a"]; !ok {
		t.Fatalf("expected unit-a to be disqualified, got %+v", decision.DisqualifiedChecks)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	}); err == nil {
		t.Fatal("SubmitChangeset MUST block when required check trigger overlapped upstream change")
	}
}

func TestOptimisticPushrebaseCarryoverRefusedWhenSubfolderCheckScopeOverlaps(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "subfolder-overlap", map[string]string{
		"/acme/svc-a/.gitslice/automations.yaml": `version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        image: alpine
        run: "go test ./..."
`,
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
		"/acme/svc-a/helper.go":  "package svca\nfunc H() int { return 1 }\n",
	})
	defer cleanup()

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "edit handler")
	passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, nil)

	// Upstream edits another file under svc-a/ (matches implicit definingDir scope of svc-a/unit).
	newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc-a/helper.go": "package svca\nfunc H() int { return 2 }\n",
	}, "edit helper in subfolder")

	ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
	refreshed, _ := mem.Changesets.Get(ctx, cs.Id)
	decision, err := handlers.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if decision.Allowed {
		t.Fatalf("subfolder check without paths: MUST NOT carry over when file inside definingDir changed: %+v", decision)
	}
}

func TestOptimisticPushrebaseCarryoverRefusedWhenUnfilteredCheckBuildInputChanges(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "build-input", map[string]string{
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  root-unit:
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        build:
          dockerfile: docker/test.df
          inputs: ["scripts/env.sh"]
        run: "go test ./..."
`,
		"/acme/docker/test.df":   "FROM golang:1.24\n",
		"/acme/scripts/env.sh":   "export FOO=1\n",
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 1 }\n",
	})
	defer cleanup()

	cs, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-a/handler.go": "package svca\nfunc V() int { return 2 }\n",
	}, "edit handler")
	passAllDispatchedChecks(t, ctx, handlers, cs.Id, ps1.Id, nil)

	// Upstream edits a build input referenced by root-unit (non-sensitive filename, disjoint path!).
	newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/scripts/env.sh": "export FOO=2\n",
	}, "update build input script")

	ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
	refreshed, _ := mem.Changesets.Get(ctx, cs.Id)
	decision, err := handlers.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if decision.Allowed {
		t.Fatalf("unfiltered root check MUST NOT carry over when build input changed: %+v", decision)
	}
	if why, ok := decision.DisqualifiedChecks["root-unit"]; !ok || !strings.Contains(why, "build input") {
		t.Fatalf("expected root-unit disqualified for build input, got %+v", decision.DisqualifiedChecks)
	}
}

func TestOptimisticPushrebaseCarryoverRefusedWhenRequiredCheckMissingOrFailed(t *testing.T) {
	cases := []struct {
		name        string
		lintStatus  string // "" means leave queued (missing pass)
		wantBlocked bool
	}{
		{name: "required_check_still_queued", lintStatus: "", wantBlocked: true},
		{name: "required_check_failed", lintStatus: "failed", wantBlocked: true},
		{name: "required_check_errored", lintStatus: "errored", wantBlocked: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "req-"+tc.name, map[string]string{
				"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
        image: alpine
        run: "go test ./svc-a/..."
  lint-a:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-a/**"]
    action:
      bash:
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

			runs, err := mem.Checks.ListCheckRuns(ctx, cs.Id, ps1.Id)
			if err != nil {
				t.Fatal(err)
			}
			for _, run := range runs {
				switch run.GetCheckName() {
				case "unit-a":
					if _, err := mem.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "passed", 0, "ok"); err != nil {
						t.Fatal(err)
					}
				case "lint-a":
					if tc.lintStatus != "" {
						if _, err := mem.Checks.UpdateCheckRunStatus(ctx, run.GetId(), tc.lintStatus, 1, "lint error"); err != nil {
							t.Fatal(err)
						}
					}
				}
			}

			// Upstream lands completely unrelated non-sensitive change.
			newHead := landUpstreamBypassingCI(t, ctx, mem, handlers, sliceRef, map[string]string{
				"/acme/svc-b/worker.go": "package svcb\nfunc W() int { return 2 }\n",
			}, "unrelated update")

			ps2 := syncChangesetOntoHead(t, ctx, handlers, cs, newHead)
			refreshed, _ := mem.Changesets.Get(ctx, cs.Id)
			decision, err := handlers.Changeset.EvaluatePathDisjointCarryover(ctx, refreshed, ps2, DefaultCheckCarryoverPolicy())
			if err != nil {
				t.Fatal(err)
			}
			if decision.Allowed {
				t.Fatalf("carryover MUST be refused when required check lint-a had status %q: %+v", tc.lintStatus, decision)
			}
			if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
				ChangesetId:               cs.Id,
				ExpectedCurrentPatchsetId: ps2.Id,
			}); err == nil {
				t.Fatal("SubmitChangeset MUST block when prior required check was not passed")
			}
		})
	}
}

func TestCarryoverPolicyAllowlistAndMetadataRoundTrip(t *testing.T) {
	policy := DefaultCheckCarryoverPolicy()
	policy.AllowedUpstreamGlobs = []string{"docs/**"}

	if sens, _ := policy.IsSensitivePath("/acme/docs/guide.md", "acme"); sens {
		t.Fatal("expected /acme/docs/guide.md to be allowed under docs/** allowlist")
	}
	if sens, _ := policy.IsSensitivePath("/acme/svc-b/worker.go", "acme"); !sens {
		t.Fatal("expected /acme/svc-b/worker.go to be blocked outside docs/** allowlist")
	}
	if sens, _ := policy.IsSensitivePath("/acme/docs/.gitslice/automations.yaml", "acme"); !sens {
		t.Fatal("expected .gitslice path to ALWAYS be blocked even inside docs/** allowlist")
	}

	meta := CheckCarryoverMetadata{
		Strategy:       carryoverStrategyPathDisjoint,
		FromPatchsetID: "ps_123",
		FromPatchsetNo: 3,
		FromBaseCommit: "sha256:11112222333344445555",
		ToBaseCommit:   "sha256:aaaabbbbccccddddeeee",
	}
	summary := FormatCarryoverSummary(meta, "42 tests passed")
	parsed, ok := ParseCarryoverMetadata(summary)
	if !ok {
		t.Fatalf("ParseCarryoverMetadata failed for %q", summary)
	}
	if parsed.Strategy != meta.Strategy || parsed.FromPatchsetID != meta.FromPatchsetID || parsed.FromPatchsetNo != 3 ||
		parsed.FromBaseCommit != "111122223333" || parsed.ToBaseCommit != "aaaabbbbcccc" {
		t.Fatalf("parsed metadata = %+v, want match for %+v", parsed, meta)
	}
	if _, ok := ParseCarryoverMetadata("plain check summary"); ok {
		t.Fatal("expected plain summary not to parse as carryover metadata")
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
		Agents:     mem.Agents,
		Checks:     mem.Checks,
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

	// Slice DB flag is off; /acme/billing/.gitslice/merge.yaml turns it on;
	// /acme/shared/.gitslice/merge.yaml explicitly turns it off.
	head := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/billing/.gitslice/merge.yaml": "version: 1\nmerge_on_submit: true\n",
		"/acme/billing/svc.go":               "package billing\n",
		"/acme/shared/.gitslice/merge.yaml":  "version: 1\nmerge_on_submit: false\n",
		"/acme/shared/money.go":              "package shared\n",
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
