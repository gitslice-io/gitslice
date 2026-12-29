package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func landFilesForHotMergeTest(t *testing.T, ctx context.Context, mem *memory.Stores, handlers *Handlers, sliceRef *corev1.SliceRef, files map[string]string, title string) string {
	t.Helper()
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, ps := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, ref.CommitId, files, title)
	sub, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	})
	if err != nil {
		t.Fatalf("SubmitChangeset(%s): %v", title, err)
	}
	if sub.GetNewRefCommitId() != "" {
		return sub.GetNewRefCommitId()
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

func createDraftWithEditsForHotMergeTest(t *testing.T, ctx context.Context, handlers *Handlers, sliceRef *corev1.SliceRef, baseCommitID string, files map[string]string, title string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	var edits []*corev1.FileEdit
	for p, content := range files {
		up, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(content),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatalf("UploadBlob(%s): %v", p, err)
		}
		op := "add"
		if _, readErr := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: baseCommitID, Path: p}); readErr == nil {
			op = "update"
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          op,
			Path:        p,
			BlobId:      up.BlobId,
			ContentHash: up.ContentHash,
			Mode:        0o100644,
		})
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommitID,
		Title:          title,
	})
	if err != nil {
		t.Fatalf("CreateChangeset(%s): %v", title, err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseCommitID,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(%s): %v", title, err)
	}
	cs.CurrentPatchsetId = ps.Id
	return cs, ps
}

func TestHotFileMergeRecheckForcesCheckOnCleanTextMerge(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "hot-recheck"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/hotapp"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "hot-recheck-runner",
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
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/hotapp/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["pnpm-lock.yaml"]
      merge: recheck
      recheck: ["hotapp/lockfile-check"]
`,
		"/acme/hotapp/.gitslice/workflows/lockfile-check.yaml": `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  run: "echo verify lockfile"
`,
		"/acme/hotapp/pnpm-lock.yaml": "pkg-a: 1.0\nctx-1\nctx-2\nctx-3\npkg-b: 1.0\n",
	}, "seed hotapp with recheck rule")

	// Author creates a draft changing the bottom of pnpm-lock.yaml.
	// Because lockfile-check is manual-only, no CI run is dispatched on unmerged draft.
	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/hotapp/pnpm-lock.yaml": "pkg-a: 1.0\nctx-1\nctx-2\nctx-3\npkg-b: 2.0\n",
	}, "bump pkg-b")

	// Upstream lands a non-overlapping edit at the top of pnpm-lock.yaml (clean 3-way text merge!).
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/hotapp/pnpm-lock.yaml": "pkg-a: 2.0\nctx-1\nctx-2\nctx-3\npkg-b: 1.0\n",
	}, "bump pkg-a upstream")

	// Submit triggers merge_on_submit -> creates ps2 (submit_merge) -> MUST dispatch and require hotapp/lockfile-check!
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	})
	if err == nil || !strings.Contains(err.Error(), "hotapp/lockfile-check") {
		t.Fatalf("SubmitChangeset err = %v, want pending hotapp/lockfile-check after clean text merge", err)
	}

	dispatch := waitForAssignedRunsMsg(t, conn)
	if len(dispatch.GetRuns()) != 1 || dispatch.GetRuns()[0].GetWorkflowId() != "hotapp/lockfile-check" {
		t.Fatalf("dispatched runs = %+v, want [hotapp/lockfile-check]", dispatch.GetRuns())
	}

	// Runner reports hotapp/lockfile-check succeeded.
	assigned := dispatch.GetRuns()[0]
	handlers.Runner.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          assigned.GetRunId(),
		ExecutionEpoch: assigned.GetExecutionEpoch(),
		Conclusion:     "success",
		ExitCode:       0,
		ClientSeq:      1,
		Final:          true,
		Summary:        "lockfile valid",
	})

	// Now SubmitChangeset (still passing original ExpectedCurrentPatchsetId) succeeds!
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	}); err != nil {
		t.Fatalf("SubmitChangeset after lockfile-check passed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	got, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/hotapp/pnpm-lock.yaml"})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got.Data) != "pkg-a: 2.0\nctx-1\nctx-2\nctx-3\npkg-b: 2.0\n" {
		t.Fatalf("final pnpm-lock.yaml = %q", string(got.Data))
	}
}

func TestHotFileMergeRecheckBlocksWhenNoCheckConfigured(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "hot-recheck-none"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/nocheck"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/nocheck/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["pnpm-lock.yaml"]
      merge: recheck
`,
		"/acme/nocheck/pnpm-lock.yaml": "a: 1\nc1\nc2\nc3\nb: 1\n",
	}, "seed nocheck")

	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/nocheck/pnpm-lock.yaml": "a: 1\nc1\nc2\nc3\nb: 2\n",
	}, "edit b")
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/nocheck/pnpm-lock.yaml": "a: 2\nc1\nc2\nc3\nb: 1\n",
	}, "edit a upstream")

	_, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	})
	if err == nil || !strings.Contains(err.Error(), "uses merge: recheck, but no verification check is configured") {
		t.Fatalf("SubmitChangeset err = %v, want merge: recheck missing verification check error", err)
	}
}

func TestHotFileRegenerateWithoutRunnerRefusesCleanTextMerge(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "hot-regen-nodmn"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/regenlocal"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regenlocal/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["package-lock.json"]
      merge: regenerate
      command: "npm install --package-lock-only"
`,
		"/acme/regenlocal/package-lock.json": "a: 1\nc1\nc2\nc3\nb: 1\n",
	}, "seed regenlocal")

	// Non-overlapping edits that would normally produce a clean 3-way text merge.
	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/regenlocal/package-lock.json": "a: 1\nc1\nc2\nc3\nb: 2\n",
	}, "edit b")
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regenlocal/package-lock.json": "a: 2\nc1\nc2\nc3\nb: 1\n",
	}, "edit a upstream")

	_, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	})
	if err == nil || !strings.Contains(err.Error(), "requires regeneration via .gitslice/merge.yaml") {
		t.Fatalf("SubmitChangeset err = %v, want regeneration required error", err)
	}
}

func TestHotFileRegenerateWithRunnerCapturesAndWritesBack(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "hot-regen-ci"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/regenci"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "hot-regen-runner",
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
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regenci/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["package-lock.json"]
      merge: regenerate:regenci/regen-lockfile
      recheck: ["regenci/lockfile-check"]
`,
		"/acme/regenci/.gitslice/workflows/regen-lockfile.yaml": `version: 2
on: [manual]
runs_on: pool
capabilities: [regeneration_writeback]
bash:
  container:
    image: alpine
  run: "echo regen"
`,
		"/acme/regenci/.gitslice/workflows/lockfile-check.yaml": `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  run: "echo verify"
`,
		"/acme/regenci/package.json":      "{\"deps\": {\"a\": \"1\", \"b\": \"1\"}}\n",
		"/acme/regenci/package-lock.json": "a=1\nc1\nc2\nc3\nb=1\n",
	}, "seed regenci")

	// Author bumps dep b in package.json and package-lock.json.
	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/regenci/package.json":      "{\"deps\": {\"a\": \"1\", \"b\": \"2\"}}\n",
		"/acme/regenci/package-lock.json": "a=1\nc1\nc2\nc3\nb=2\n",
	}, "bump b")
	origPS := cs.CurrentPatchsetId

	// Upstream bumps dep a in package-lock.json (non-overlapping with b).
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/regenci/package-lock.json": "a=2\nc1\nc2\nc3\nb=1\n",
	}, "bump a upstream")

	// Submit triggers merge_on_submit -> ps2 (submit_merge) -> dispatches regen-lockfile with CapturePaths.
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: origPS,
	})
	if err == nil || (!strings.Contains(err.Error(), "regenci/regen-lockfile") && !strings.Contains(err.Error(), "regenci/lockfile-check")) {
		t.Fatalf("SubmitChangeset err = %v, want pending regen-lockfile or lockfile-check", err)
	}

	dispatch1 := waitForAssignedRunsMsg(t, conn)
	var regenAssign *corev1.WorkflowRunAssignment
	for _, spec := range dispatch1.GetRuns() {
		if spec.GetWorkflowId() == "regenci/regen-lockfile" {
			regenAssign = spec
		}
	}
	if regenAssign == nil {
		t.Fatalf("first dispatch missing regenci/regen-lockfile: %+v", dispatch1.GetRuns())
	}
	if len(regenAssign.GetCapturePaths()) != 1 || regenAssign.GetCapturePaths()[0] != "regenci/package-lock.json" {
		t.Fatalf("regenAssign.CapturePaths = %v, want [regenci/package-lock.json]", regenAssign.GetCapturePaths())
	}

	// Security check: unauthorized path writeback must be rejected by applyRegeneratedRunFiles.
	runObj, err := mem.Workflows.GetRun(ctx, regenAssign.GetRunId())
	if err != nil {
		t.Fatal(err)
	}
	if wbErr := handlers.Runner.applyRegeneratedRunFiles(ctx, runObj, []*corev1.CapturedRunFile{
		{Path: "regenci/package.json", Content: []byte("hacked\n"), Mode: 0o100644},
	}); wbErr == nil || (!errors.Is(wbErr, workflows.ErrRegenWritebackRejected) && !strings.Contains(wbErr.Error(), "unauthorized")) {
		t.Fatalf("unauthorized writeback err = %v, want ErrRegenWritebackRejected", wbErr)
	}

	// Runner completes regen-lockfile with regenerated package-lock.json.
	const regeneratedLock = "a=2\nb=2\n# regenerated\n"
	handlers.Runner.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          regenAssign.GetRunId(),
		ExecutionEpoch: regenAssign.GetExecutionEpoch(),
		Conclusion:     "success",
		ExitCode:       0,
		ClientSeq:      1,
		Final:          true,
		Summary:        "regenerated",
		CapturedFiles: []*corev1.CapturedRunFile{{
			Path:    "regenci/package-lock.json",
			Content: []byte(regeneratedLock),
			Mode:    0o100644,
		}},
	})

	// Server automatically created ps3 (submit_regenerate) and dispatched lockfile-check (NOT regen-lockfile!).
	updatedCS, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	ps3 := currentPatchset(updatedCS)
	if ps3 == nil || ps3.GetKind() != storage.SubmitRegenerateKind {
		t.Fatalf("current patchset = %+v, want kind=%s", ps3, storage.SubmitRegenerateKind)
	}

	dispatch2 := waitForAssignedRunsMsg(t, conn)
	if len(dispatch2.GetRuns()) != 1 || dispatch2.GetRuns()[0].GetPatchsetId() != ps3.GetId() || dispatch2.GetRuns()[0].GetWorkflowId() != "regenci/lockfile-check" {
		t.Fatalf("second dispatch runs = %+v, want only [regenci/lockfile-check] on %s (no regen loop)", dispatch2.GetRuns(), ps3.GetId())
	}
	if len(dispatch2.GetRuns()[0].GetCapturePaths()) != 0 {
		t.Fatalf("second dispatch unexpectedly set CapturePaths = %v", dispatch2.GetRuns()[0].GetCapturePaths())
	}

	// Complete lockfile-check on ps3.
	verifyAssign := dispatch2.GetRuns()[0]
	handlers.Runner.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          verifyAssign.GetRunId(),
		ExecutionEpoch: verifyAssign.GetExecutionEpoch(),
		Conclusion:     "success",
		ExitCode:       0,
		ClientSeq:      1,
		Final:          true,
		Summary:        "valid",
	})

	// SubmitChangeset with the ORIGINAL patchset ID resolves across ps1 -> ps2 (submit_merge) -> ps3 (submit_regenerate)!
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: origPS,
	}); err != nil {
		t.Fatalf("SubmitChangeset after regeneration + recheck: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	got, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/regenci/package-lock.json"})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got.Data) != regeneratedLock {
		t.Fatalf("landed package-lock.json = %q, want %q", string(got.Data), regeneratedLock)
	}
}

func TestHotFileRecheckOnBaseChangeTriggersRebaseForUntouchedChangeset(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "hot-base"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/web", "/acme/other"}, "private", 0)

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/web/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["package-lock.json"]
      merge: newest
      recheck_on_base_change: true
`,
		"/acme/web/package-lock.json": "v1\n",
		"/acme/web/src/app.ts":        "export const v = 1;\n",
		"/acme/other/readme.md":       "hello\n",
	}, "seed hot-base")

	// Changeset 1 edits only /acme/web/src/app.ts.
	cs1, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/web/src/app.ts": "export const v = 2;\n",
	}, "edit app.ts")

	// Unrelated landing in /acme/other/readme.md must NOT block cs1.
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/other/readme.md": "hello v2\n",
	}, "edit unrelated folder")

	if err := handlers.Changeset.checkHotBaseChanges(ctx, cs1, func() string {
		r, _ := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
		return r.CommitId
	}()); err != nil {
		t.Fatalf("unrelated folder change triggered hot base check: %v", err)
	}

	// Now land a change to the hot file /acme/web/package-lock.json.
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/web/package-lock.json": "v2\n",
	}, "bump lockfile")

	// With merge_on_submit OFF, cs1 MUST be blocked by the hot base change!
	_, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.Id,
		ExpectedCurrentPatchsetId: cs1.CurrentPatchsetId,
	})
	if err == nil || !strings.Contains(err.Error(), "hot file /acme/web/package-lock.json changed on base") {
		t.Fatalf("SubmitChangeset with merge_on_submit=off err = %v, want hot file stale error", err)
	}

	// With merge_on_submit ON, SubmitChangeset automatically rebases cs1 onto the new base and lands!
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.Id,
		ExpectedCurrentPatchsetId: cs1.CurrentPatchsetId,
	}); err != nil {
		t.Fatalf("SubmitChangeset with merge_on_submit=on after hot base change: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	gotApp, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/web/src/app.ts"})
	if err != nil || string(gotApp.Data) != "export const v = 2;\n" {
		t.Fatalf("landed app.ts = %q, err = %v", string(gotApp.Data), err)
	}
	gotLock, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/web/package-lock.json"})
	if err != nil || string(gotLock.Data) != "v2\n" {
		t.Fatalf("landed package-lock.json = %q, err = %v", string(gotLock.Data), err)
	}
}

func TestMergePolicyASTWithRecheckRunsASTMergeAndRequiresChecks(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "ast-recheck"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/astapp"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "ast-recheck-runner",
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
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	baseGo := `package astapp

import "fmt"

func Base() string {
	return fmt.Sprint("base")
}
`
	oursGo := `package astapp

import (
	"fmt"
	"strings"
)

func Base() string {
	return fmt.Sprint("base")
}

func OursFunc(s string) string {
	return strings.TrimSpace(s)
}
`
	theirsGo := `package astapp

import (
	"fmt"
	"strconv"
)

func Base() string {
	return fmt.Sprint("base")
}

func TheirsFunc(n int) string {
	return strconv.Itoa(n)
}
`

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/astapp/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["**/*.go"]
      merge: ast
      recheck: ["astapp/ast-verify"]
`,
		"/acme/astapp/.gitslice/workflows/ast-verify.yaml": `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  run: "go test ./..."
`,
		"/acme/astapp/handler.go": baseGo,
	}, "seed astapp with ast + recheck rule")

	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/astapp/handler.go": oursGo,
	}, "ours ast addition")

	// Upstream lands concurrent import + EOF function (requires AST auto-merge).
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/astapp/handler.go": theirsGo,
	}, "theirs ast addition")

	// Submit triggers merge_on_submit -> AST merges cleanly -> MUST dispatch and require astapp/ast-verify!
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	})
	if err == nil || !strings.Contains(err.Error(), "astapp/ast-verify") {
		t.Fatalf("SubmitChangeset err = %v, want pending astapp/ast-verify after AST merge", err)
	}

	dispatch := waitForAssignedRunsMsg(t, conn)
	if len(dispatch.GetRuns()) != 1 || dispatch.GetRuns()[0].GetWorkflowId() != "astapp/ast-verify" {
		t.Fatalf("dispatched runs = %+v, want [astapp/ast-verify]", dispatch.GetRuns())
	}

	astAssign := dispatch.GetRuns()[0]
	handlers.Runner.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          astAssign.GetRunId(),
		ExecutionEpoch: astAssign.GetExecutionEpoch(),
		Conclusion:     "success",
		ExitCode:       0,
		ClientSeq:      1,
		Final:          true,
		Summary:        "ast merge verified",
	})

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	}); err != nil {
		t.Fatalf("SubmitChangeset after ast-verify passed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	got, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: "/acme/astapp/handler.go"})
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, want := range []string{`"fmt"`, `"strconv"`, `"strings"`, "func OursFunc(", "func TheirsFunc("} {
		if !strings.Contains(string(got.Data), want) {
			t.Fatalf("landed AST-merged handler.go missing %q:\n%s", want, string(got.Data))
		}
	}
}

func TestMergePolicyLineRecheckOnBaseChangeSubfolderOverride(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "line-base-sub"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/svc"}, "private", 0)

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["**"]
      merge: line
      recheck_on_base_change: true
`,
		"/acme/svc/sub/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: ["**"]
      merge: ast
`,
		"/acme/svc/a.go":     "package svc\n",
		"/acme/svc/b.go":     "package svc\n",
		"/acme/svc/sub/c.go": "package sub\n",
	}, "seed svc with subfolder override")

	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc/a.go": "package svc\n// ours\n",
	}, "edit a.go")
	loadedCS, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}

	// Landing a change inside /acme/svc/sub/c.go (which overrides config.yaml without
	// recheck_on_base_change) must NOT block cs.
	headSub := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/sub/c.go": "package sub\n// theirs\n",
	}, "edit sub/c.go")
	if err := handlers.Changeset.checkHotBaseChanges(ctx, loadedCS, headSub); err != nil {
		t.Fatalf("subfolder without recheck_on_base_change triggered hot base block: %v", err)
	}

	// Landing a change to /acme/svc/b.go (governed by /acme/svc/.gitslice/config.yaml)
	// MUST block cs with stale-base error.
	headParent := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/svc/b.go": "package svc\n// theirs\n",
	}, "edit b.go")
	if err := handlers.Changeset.checkHotBaseChanges(ctx, loadedCS, headParent); err == nil || !strings.Contains(err.Error(), "hot file /acme/svc/b.go changed on base") {
		t.Fatalf("checkHotBaseChanges(parent) err = %v, want hot file /acme/svc/b.go error", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: cs.CurrentPatchsetId,
	}); err == nil || !strings.Contains(err.Error(), "hot file /acme/svc/b.go changed on base") {
		t.Fatalf("SubmitChangeset(parent) err = %v, want hot file /acme/svc/b.go error", err)
	}
}

func TestHotFileMergeLWWResolvesTextBinaryAndAddAddConflicts(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "lww-app"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/lwwapp"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	baseCommit := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/lwwapp/.gitslice/config.yaml": `version: 2
merge:
  rules:
    - paths: [".agent/**"]
      merge: lww
`,
		"/acme/lwwapp/.agent/status.json": `{"state":"idle"}` + "\n",
		"/acme/lwwapp/.agent/blob.bin":    "\x00\x01\x02",
	}, "seed lww rule")

	// Draft B is authored against baseCommit, touching overlapping text, binary, and a new add/add file.
	csB, psB := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/lwwapp/.agent/status.json": `{"state":"agent-b"}` + "\n",
		"/acme/lwwapp/.agent/blob.bin":    "\x00\x09\x09",
		"/acme/lwwapp/.agent/new.txt":     "from-agent-b\n",
	}, "agent-b update")

	// Agent A lands conflicting edits to the exact same three files first.
	landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		"/acme/lwwapp/.agent/status.json": `{"state":"agent-a"}` + "\n",
		"/acme/lwwapp/.agent/blob.bin":    "\x00\x05\x05",
		"/acme/lwwapp/.agent/new.txt":     "from-agent-a\n",
	}, "agent-a update")

	// Submitting Agent B must succeed via merge_on_submit + merge: lww with zero conflicts,
	// and Agent B (the last writer) must win on all three files.
	sub, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csB.Id,
		ExpectedCurrentPatchsetId: psB.Id,
	})
	if err != nil {
		t.Fatalf("SubmitChangeset(agent-b with merge: lww) error = %v", err)
	}
	if sub.GetNewRefCommitId() == "" {
		if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
			t.Fatalf("PublishPending: %v", err)
		}
	}
	head, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"/acme/lwwapp/.agent/status.json": `{"state":"agent-b"}` + "\n",
		"/acme/lwwapp/.agent/blob.bin":    "\x00\x09\x09",
		"/acme/lwwapp/.agent/new.txt":     "from-agent-b\n",
	} {
		read, err := handlers.Repository.ReadFile(ctx, &corev1.ReadFileRequest{CommitId: head.CommitId, Path: p})
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		if string(read.GetData()) != want {
			t.Errorf("ReadFile(%s) = %q, want %q", p, string(read.GetData()), want)
		}
	}
}
