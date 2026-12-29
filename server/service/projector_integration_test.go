package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func putAndCommitProjectorFiles(t *testing.T, mem *memory.Stores, sliceRef *corev1.SliceRef, files map[string]string, deletes []string, msg string) string {
	t.Helper()
	ctx := context.Background()
	var edits []*corev1.FileEdit
	for p, body := range files {
		data := []byte(body)
		hash := objectid.RawContentHash(data)
		blobID := objectid.BlobID(data)
		key := objectstore.BlobKey(hash)
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatalf("put object %s: %v", p, err)
		}
		if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
			t.Fatalf("upsert blob %s: %v", p, err)
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        p,
			BlobId:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
		})
	}
	for _, p := range deletes {
		edits = append(edits, &corev1.FileEdit{Op: "delete", Path: p})
	}
	head, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := mem.Changesets.Create(ctx, "alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          msg,
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "alice",
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	if _, err := mem.Changesets.Submit(ctx, cs.GetId(), ps.GetId()); err != nil {
		t.Fatalf("Submit changeset: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	after, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	return after.GetCommitId()
}

func TestProjectorFrameworkSliceManifestsAndAutomationTriggersEndToEnd(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}

	// Land BOTH a slice manifest and v2 scheduled/webhook workflow files BEFORE
	// the projector runner has ever run (simulating pre-existing files / missed events).
	nightlyYAML := `version: 2
on:
  schedule:
    cron: "0 9 * * *"
    timezone: UTC
runs_on: pool
bash:
  container:
    image: alpine
  run: echo nightly
`
	hookYAML := `version: 2
on:
  webhook:
    secret: HOOK_SECRET
runs_on: pool
bash:
  container:
    image: alpine
  run: echo hook
`
	sliceYAML := `version: 1
description: Billing service slice
paths:
  - /acme/billing
`
	c1 := putAndCommitProjectorFiles(t, mem, homeRef, map[string]string{
		"/acme/.gitslice/slices/billing.yaml":            sliceYAML,
		"/acme/billing/.gitslice/workflows/nightly.yaml": nightlyYAML,
		"/acme/billing/.gitslice/workflows/hook.yaml":    hookYAML,
	}, nil, "seed slice manifest and workflow triggers")

	// Seed a stale orphaned schedule & webhook for a deleted folder before the
	// projector has ever run, to verify FullReconcile prunes pre-existing orphans.
	if err := mem.Workflows.ReplaceAccountCatalog(ctx, "acme", storage.WorkflowCatalogSnapshot{
		SourceRef:        storage.DefaultTargetRef,
		DefinitionCommit: "old_commit",
		Schedules: []storage.WorkflowScheduleRecord{{
			AccountID:  "acme",
			Folder:     "/acme/deleted-svc",
			WorkflowID: "deleted-svc/stale",
			CronExpr:   "0 9 * * *",
			Timezone:   "UTC",
			NextFireAt: time.Now().UTC().Add(-time.Hour),
		}},
		InboundWebhooks: []storage.WorkflowInboundWebhookRecord{{
			AccountID:  "acme",
			Folder:     "/acme/deleted-svc",
			WorkflowID: "deleted-svc/stale-hook",
			SecretName: "OLD_SECRET",
		}},
	}); err != nil {
		t.Fatalf("seed stale catalog: %v", err)
	}

	wfEngine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:       mem.Auth,
		Workflows:  mem.Workflows,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Projectors: mem.Projectors,
		Objects:    mem.Objects,
	}, WorkflowEngineOptions{})
	sliceProj := &SliceManifestProjector{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	}

	runner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(sliceProj)
	runner.Register(wfEngine.NewWorkflowProjector())

	// 1. First sweep automatically backfills both projectors from head tree and
	// prunes the stale orphaned folder from SQL.
	stats, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	if stats.FullReconciles != 2 || stats.CheckpointsMoved != 2 {
		t.Fatalf("expected 2 full reconciles, got %+v", stats)
	}

	// Verify slice manifest was projected into SliceStore.
	sl, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "billing"})
	if err != nil {
		t.Fatalf("Resolve billing slice: %v", err)
	}
	if sl.GetDescription() != "Billing service slice" {
		t.Fatalf("billing description = %q, want %q", sl.GetDescription(), "Billing service slice")
	}

	// Verify orphaned triggers were pruned and active triggers were projected.
	if _, err := mem.Workflows.GetInboundWebhook(ctx, "acme", "deleted-svc/stale-hook"); err == nil {
		t.Fatal("expected stale orphaned webhook to be pruned during full reconcile")
	}
	wh, err := mem.Workflows.GetInboundWebhook(ctx, "acme", "billing/hook")
	if err != nil || wh.SecretName != "HOOK_SECRET" {
		t.Fatalf("GetInboundWebhook = (%+v, %v), want HOOK_SECRET", wh, err)
	}
	due, err := mem.Workflows.ListDueSchedules(ctx, time.Now().UTC().Add(48*time.Hour), 10)
	if err != nil || len(due) != 1 || due[0].WorkflowID != "billing/nightly" {
		t.Fatalf("ListDueSchedules = (%+v, %v), want only billing/nightly", due, err)
	}

	// Verify both durable checkpoints point to c1.
	cps, err := mem.Projectors.ListProjectorCheckpoints(ctx, "")
	if err != nil || len(cps) != 2 {
		t.Fatalf("ListProjectorCheckpoints = (%+v, %v), want 2", cps, err)
	}
	for _, cp := range cps {
		if cp.LastCommitID != c1 || cp.LastError != "" {
			t.Fatalf("unexpected checkpoint: %+v (want commit %s)", cp, c1)
		}
	}

	// 2. Delete workflow files -> incremental pass clears webhook & schedule cleanly.
	c2 := putAndCommitProjectorFiles(t, mem, homeRef, nil, []string{
		"/acme/billing/.gitslice/workflows/nightly.yaml",
		"/acme/billing/.gitslice/workflows/hook.yaml",
	}, "remove workflow files")
	stats, err = runner.RunRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("delete RunRef: %v", err)
	}
	if stats.IncrementalRuns != 1 || stats.CheckpointsMoved != 2 {
		t.Fatalf("expected 1 incremental run (workflows_v2) and 2 checkpoints moved, got %+v", stats)
	}
	if _, err := mem.Workflows.GetInboundWebhook(ctx, "acme", "billing/hook"); err == nil {
		t.Fatal("expected inbound webhook to be deleted after removing workflow files")
	}
	due, err = mem.Workflows.ListDueSchedules(ctx, time.Now().UTC().Add(96*time.Hour), 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("expected 0 schedules after removing workflow files, got %+v err=%v", due, err)
	}
	cp, err := mem.Projectors.GetProjectorCheckpoint(ctx, WorkflowProjectorName, storage.DefaultTargetRef)
	if err != nil || cp.LastCommitID != c2 {
		t.Fatalf("workflow checkpoint = %+v err=%v, want %s", cp, err, c2)
	}
}

type noWalkRepo struct {
	storage.RepositoryStore
	t *testing.T
}

func (r *noWalkRepo) WalkTreeAtTree(context.Context, string, string, string, func(storage.TreeEntry) (bool, error)) error {
	r.t.Fatalf("unexpected WalkTreeAtTree during SliceManifestProjector full scan")
	return nil
}

func TestSliceManifestProjectorFullScanSkipsWalkTree(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}

	putAndCommitProjectorFiles(t, mem, homeRef, map[string]string{
		"/acme/.gitslice/slices/api.yaml": "version: 1\ndescription: API service\npaths:\n  - /acme/api\n",
		"/acme/api/main.go":               "package main\n",
	}, nil, "seed api slice manifest")

	sliceProj := &SliceManifestProjector{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	}

	runner := projector.NewRunner(projector.Config{
		Repo:        &noWalkRepo{RepositoryStore: mem.Repository, t: t},
		Checkpoints: mem.Projectors,
	})
	runner.Register(sliceProj)

	stats, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.FullReconciles != 1 || stats.CheckpointsMoved != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	sl, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "api"})
	if err != nil || sl.GetDescription() != "API service" {
		t.Fatalf("Resolve api slice = (%+v, %v), want API service", sl, err)
	}

	// Verify account-scoped ScanTree returns the exact manifest path without walking.
	head, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	rootTreeID, err := mem.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		t.Fatalf("RootTreeForCommit: %v", err)
	}
	scanned, err := sliceProj.ScanTree(ctx, &noWalkRepo{RepositoryStore: mem.Repository, t: t}, rootTreeID, "acme")
	if err != nil || len(scanned) != 1 || scanned[0] != "/acme/.gitslice/slices/api.yaml" {
		t.Fatalf("scoped ScanTree = (%v, %v), want [/acme/.gitslice/slices/api.yaml]", scanned, err)
	}
}

func TestWorkflowProjectorLongProblemKeyAndOwnerRefIsolation(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}

	// Seed a deeply nested folder with a legacy invalid v1 automations config so
	// its raw folder+file path exceeds 64 chars (verifying ProblemKey hashing fits VARCHAR(64)),
	// alongside a valid v2 workflow and a basic v1 merge_on_submit config (0 problems).
	putAndCommitProjectorFiles(t, mem, homeRef, map[string]string{
		"/acme/very-long-service-name-exceeding-limit/.gitslice/config.yaml": "version: 1\nautomations:\n  ci: {}\n",
		"/acme/basic-v1-app/.gitslice/config.yaml":                           "version: 1\nmerge:\n  merge_on_submit: true\n",
		"/acme/modern/.gitslice/workflows/deploy.yaml": `version: 2
on: [manual]
runs_on: pool
bash:
  container:
    image: alpine
  run: echo deploy
`,
	}, nil, "seed long problem key and basic v1")

	wfEngine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:       mem.Auth,
		Workflows:  mem.Workflows,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Projectors: mem.Projectors,
		Objects:    mem.Objects,
	}, WorkflowEngineOptions{})

	runner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(wfEngine.NewWorkflowProjector())

	if _, err := runner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	defs, probs, _, err := mem.Workflows.ListWorkflowDefinitions(ctx, storage.WorkflowCatalogFilter{
		AccountID:       "acme",
		IncludeDisabled: true,
	})
	if err != nil {
		t.Fatalf("ListWorkflowDefinitions: %v", err)
	}
	if len(defs) != 1 || defs[0].WorkflowID != "modern/deploy" {
		t.Fatalf("expected 1 projected workflow modern/deploy, got %+v", defs)
	}
	if len(probs) != 1 {
		t.Fatalf("expected exactly 1 problem (for legacy automations, NOT for basic-v1-app), got %+v", probs)
	}
	if len(probs[0].ProblemKey) == 0 || len(probs[0].ProblemKey) > 64 {
		t.Fatalf("ProblemKey length %d out of VARCHAR(64) bounds: %q", len(probs[0].ProblemKey), probs[0].ProblemKey)
	}

	// Verify refs/global/main projection skips an account whose authoritative ref
	// is refs/accounts/acme/main, never clobbering its catalog.
	if _, _, err := mem.Repository.EnsureAccountRef(ctx, "acme"); err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	proj := wfEngine.NewWorkflowProjector()
	head, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	rootTreeID, err := mem.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		t.Fatalf("RootTreeForCommit: %v", err)
	}
	// Passing empty ChangedPaths under Full=true on refs/global/main would wipe acme
	// if ownerRef guard were missing.
	if err := proj.Project(ctx, projector.ProjectRequest{
		Ref:          storage.DefaultTargetRef,
		CommitID:     head.GetCommitId(),
		RootTreeID:   rootTreeID,
		Full:         true,
		ChangedPaths: []string{"/acme/modern/.gitslice/workflows/deploy.yaml"},
	}); err != nil {
		t.Fatalf("Project(global) after per-account cutover: %v", err)
	}
	defsAfter, _, _, err := mem.Workflows.ListWorkflowDefinitions(ctx, storage.WorkflowCatalogFilter{
		AccountID:       "acme",
		IncludeDisabled: true,
	})
	if err != nil || len(defsAfter) != 1 || defsAfter[0].WorkflowID != "modern/deploy" {
		t.Fatalf("refs/global/main clobbered per-account catalog: defs=%+v err=%v", defsAfter, err)
	}
}
