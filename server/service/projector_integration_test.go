package service

import (
	"bytes"
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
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

	// Land BOTH a slice manifest and a scheduled/webhook automations.yaml BEFORE
	// the projector runner has ever run (simulating pre-existing files / missed events).
	automationsYAML := `version: 1
automations:
  nightly:
    on: [schedule]
    schedule:
      cron: "0 9 * * *"
      timezone: UTC
    action:
      bash:
        runs_on: [dev]
        run: echo nightly
  hook:
    on: [webhook]
    webhook:
      secret: HOOK_SECRET
    action:
      bash:
        runs_on: [dev]
        run: echo hook
`
	sliceYAML := `version: 1
description: Billing service slice
paths:
  - /acme/billing
`
	c1 := putAndCommitProjectorFiles(t, mem, homeRef, map[string]string{
		"/acme/.gitslice/slices/billing.yaml":      sliceYAML,
		"/acme/billing/.gitslice/automations.yaml": automationsYAML,
	}, nil, "seed slice manifest and automation triggers")

	// Seed a stale orphaned schedule & webhook for a deleted folder before the
	// projector has ever run, to verify FullReconcile prunes pre-existing orphans.
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme/deleted-svc", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme/deleted-svc",
		AutomationID: "deleted-svc/stale",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   time.Now().UTC().Add(-time.Hour),
	}}); err != nil {
		t.Fatalf("seed stale schedule: %v", err)
	}
	if err := mem.Automations.SyncFolderInboundWebhooks(ctx, "acme", "/acme/deleted-svc", []storage.InboundWebhook{{
		Account:      "acme",
		Folder:       "/acme/deleted-svc",
		AutomationID: "deleted-svc/stale-hook",
		SecretName:   "OLD_SECRET",
	}}); err != nil {
		t.Fatalf("seed stale webhook: %v", err)
	}

	autoEngine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Repository:  mem.Repository,
		Automations: mem.Automations,
	}, automations.Options{
		Tree: TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
	})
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
	runner.Register(autoEngine.NewTriggerProjector())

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
	if _, err := mem.Automations.GetInboundWebhook(ctx, "acme", "deleted-svc/stale-hook"); err == nil {
		t.Fatal("expected stale orphaned webhook to be pruned during full reconcile")
	}
	wh, err := mem.Automations.GetInboundWebhook(ctx, "acme", "billing/hook")
	if err != nil || wh == nil || wh.SecretName != "HOOK_SECRET" {
		t.Fatalf("GetInboundWebhook = (%+v, %v), want HOOK_SECRET", wh, err)
	}
	due, err := mem.Automations.ClaimDueSchedules(ctx, time.Now().UTC().Add(48*time.Hour), 10, nil)
	if err != nil || len(due) != 1 || due[0].AutomationID != "billing/nightly" {
		t.Fatalf("ClaimDueSchedules = (%+v, %v), want only billing/nightly", due, err)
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

	// 2. Delete automations.yaml -> incremental pass clears webhook & schedule cleanly.
	c2 := putAndCommitProjectorFiles(t, mem, homeRef, nil, []string{"/acme/billing/.gitslice/automations.yaml"}, "remove automations.yaml")
	stats, err = runner.RunRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("delete RunRef: %v", err)
	}
	if stats.IncrementalRuns != 1 || stats.CheckpointsMoved != 2 {
		t.Fatalf("expected 1 incremental run (automation_triggers) and 2 checkpoints moved, got %+v", stats)
	}
	if _, err := mem.Automations.GetInboundWebhook(ctx, "acme", "billing/hook"); err == nil {
		t.Fatal("expected inbound webhook to be deleted after removing automations.yaml")
	}
	due, err = mem.Automations.ClaimDueSchedules(ctx, time.Now().UTC().Add(96*time.Hour), 10, nil)
	if err != nil || len(due) != 0 {
		t.Fatalf("expected 0 schedules after removing automations.yaml, got %+v err=%v", due, err)
	}
	cp, err := mem.Projectors.GetProjectorCheckpoint(ctx, automations.TriggerProjectorName, storage.DefaultTargetRef)
	if err != nil || cp.LastCommitID != c2 {
		t.Fatalf("trigger checkpoint = %+v err=%v, want %s", cp, err, c2)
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
