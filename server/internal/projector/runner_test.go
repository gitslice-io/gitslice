package projector

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type recordingProjector struct {
	name    string
	version int
	suffix  string
	fail    error
	calls   []ProjectRequest
}

func (p *recordingProjector) Name() string               { return p.name }
func (p *recordingProjector) Version() int               { return p.version }
func (p *recordingProjector) MatchPath(path string) bool { return strings.HasSuffix(path, p.suffix) }
func (p *recordingProjector) Project(_ context.Context, req ProjectRequest) error {
	p.calls = append(p.calls, req)
	return p.fail
}

func commitEdits(t *testing.T, mem *memory.Stores, sliceRef *corev1.SliceRef, edits []*corev1.FileEdit, msg string) string {
	t.Helper()
	ctx := context.Background()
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

func TestRunnerLifecycleFullIncrementalDeleteRetryAndVersionBump(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	if _, err := mem.Slices.Create(ctx, "alice", sliceRef, []string{"/acme/app"}, "private", 0); err != nil {
		t.Fatalf("Create slice: %v", err)
	}

	// Land commit 1 with an automations.yaml file before the projector has ever run.
	c1 := commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/.gitslice/automations.yaml", ContentHash: "sha256:h1", Mode: 0o100644},
		{Op: "upsert", Path: "/acme/app/README.md", ContentHash: "sha256:h2", Mode: 0o100644},
	}, "seed config")

	proj := &recordingProjector{name: "test_triggers", version: 1, suffix: "/.gitslice/automations.yaml"}
	runner := NewRunner(Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(proj)

	// 1. First run has no checkpoint -> automatic full reconcile catches pre-existing files.
	stats, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	if stats.FullReconciles != 1 || stats.CheckpointsMoved != 1 || len(proj.calls) != 1 {
		t.Fatalf("unexpected first run stats=%+v calls=%+v", stats, proj.calls)
	}
	if !proj.calls[0].Full || proj.calls[0].CommitID != c1 || len(proj.calls[0].ChangedPaths) != 1 || proj.calls[0].ChangedPaths[0] != "/acme/app/.gitslice/automations.yaml" {
		t.Fatalf("unexpected first call: %+v", proj.calls[0])
	}

	// 2. Second run on same head -> unchanged skip (0 calls).
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if stats.UnchangedSkipped != 1 || len(proj.calls) != 1 {
		t.Fatalf("expected unchanged skip: stats=%+v calls=%d", stats, len(proj.calls))
	}

	// 3. Unrelated file commit -> incremental diff sees 0 matching paths, advances watermark without invoking Project.
	c2 := commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/README.md", ContentHash: "sha256:h2b", Mode: 0o100644},
	}, "edit readme")
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("unrelated commit RunOnce: %v", err)
	}
	if stats.CheckpointsMoved != 1 || stats.ProjectorsRun != 0 || len(proj.calls) != 1 {
		t.Fatalf("expected watermark advance without project call: stats=%+v calls=%d", stats, len(proj.calls))
	}
	cp, err := mem.Projectors.GetProjectorCheckpoint(ctx, proj.name, storage.DefaultTargetRef)
	if err != nil || cp.LastCommitID != c2 {
		t.Fatalf("checkpoint = %+v err=%v, want commit %s", cp, err, c2)
	}

	// 4. Transient error on matching change -> LastError recorded, LastCommitID NOT advanced, retry succeeds!
	c3 := commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/.gitslice/automations.yaml", ContentHash: "sha256:h3", Mode: 0o100644},
	}, "update automations")
	proj.fail = errors.New("transient db hiccup")
	if _, err := runner.RunOnce(ctx); err == nil {
		t.Fatal("expected transient error from RunOnce")
	}
	cp, err = mem.Projectors.GetProjectorCheckpoint(ctx, proj.name, storage.DefaultTargetRef)
	if err != nil || cp.LastCommitID != c2 || !strings.Contains(cp.LastError, "transient db hiccup") {
		t.Fatalf("checkpoint after failure = %+v err=%v, want LastCommitID=%s with LastError", cp, err, c2)
	}

	proj.fail = nil
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("retry RunOnce: %v", err)
	}
	if stats.IncrementalRuns != 1 || len(proj.calls) != 3 || proj.calls[2].CommitID != c3 || proj.calls[2].Full {
		t.Fatalf("unexpected retry stats=%+v lastCall=%+v", stats, proj.calls[len(proj.calls)-1])
	}
	cp, err = mem.Projectors.GetProjectorCheckpoint(ctx, proj.name, storage.DefaultTargetRef)
	if err != nil || cp.LastCommitID != c3 || cp.LastError != "" {
		t.Fatalf("checkpoint after retry = %+v err=%v, want LastCommitID=%s empty LastError", cp, err, c3)
	}

	// 5. Deleting the matching file (or its parent dir) delivers it in RemovedPaths.
	c4 := commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "delete", Path: "/acme/app/.gitslice/automations.yaml"},
	}, "delete automations")
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("delete RunOnce: %v", err)
	}
	last := proj.calls[len(proj.calls)-1]
	if last.CommitID != c4 || len(last.RemovedPaths) != 1 || last.RemovedPaths[0] != "/acme/app/.gitslice/automations.yaml" {
		t.Fatalf("expected RemovedPaths on delete: %+v", last)
	}

	// 6. Schema version bump triggers automatic full reconcile.
	proj.version = 2
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("version bump RunOnce: %v", err)
	}
	if stats.FullReconciles != 1 {
		t.Fatalf("expected FullReconciles=1 on schema bump, got %+v", stats)
	}
	cp, err = mem.Projectors.GetProjectorCheckpoint(ctx, proj.name, storage.DefaultTargetRef)
	if err != nil || cp.SchemaVersion != 2 {
		t.Fatalf("checkpoint after version bump = %+v err=%v", cp, err)
	}

	// 7. Explicit Reconcile forces a full pass even when checkpoint is current.
	stats, err = runner.Reconcile(ctx, proj.name, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if stats.FullReconciles != 1 {
		t.Fatalf("expected FullReconciles=1 on Reconcile, got %+v", stats)
	}
}

func TestRunnerRunRefIncrementalDefersFullReconcile(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	if _, err := mem.Slices.Create(ctx, "alice", sliceRef, []string{"/acme/app"}, "private", 0); err != nil {
		t.Fatalf("Create slice: %v", err)
	}

	commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/.gitslice/automations.yaml", ContentHash: "sha256:h1", Mode: 0o100644},
	}, "seed config")

	proj := &recordingProjector{name: "test_triggers", version: 1, suffix: "/.gitslice/automations.yaml"}
	runner := NewRunner(Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(proj)

	// Cold start: RunRefIncremental defers the full scan rather than blocking inline.
	stats, err := runner.RunRefIncremental(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("cold RunRefIncremental: %v", err)
	}
	if stats.FullDeferred != 1 || stats.FullReconciles != 0 || len(proj.calls) != 0 {
		t.Fatalf("expected full reconcile deferred, got stats=%+v calls=%d", stats, len(proj.calls))
	}

	// Background RunOnce performs the full reconcile and records the checkpoint.
	stats, err = runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.FullReconciles != 1 || len(proj.calls) != 1 {
		t.Fatalf("expected 1 full reconcile, got stats=%+v calls=%d", stats, len(proj.calls))
	}

	// Subsequent commit IS projected incrementally by RunRefIncremental.
	c2 := commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/.gitslice/automations.yaml", ContentHash: "sha256:h2", Mode: 0o100644},
	}, "update config")
	stats, err = runner.RunRefIncremental(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("warm RunRefIncremental: %v", err)
	}
	if stats.IncrementalRuns != 1 || stats.FullDeferred != 0 || len(proj.calls) != 2 || proj.calls[1].CommitID != c2 {
		t.Fatalf("expected incremental run on c2, got stats=%+v calls=%+v", stats, proj.calls)
	}

	// Schema version bump: RunRefIncremental defers the new full reconcile again.
	proj.version = 2
	stats, err = runner.RunRefIncremental(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("version bump RunRefIncremental: %v", err)
	}
	if stats.FullDeferred != 1 || stats.FullReconciles != 0 || len(proj.calls) != 2 {
		t.Fatalf("expected version-bump full reconcile deferred, got stats=%+v calls=%d", stats, len(proj.calls))
	}
}

type blockingProjector struct {
	name    string
	started chan struct{}
	release chan struct{}
	calls   int
}

func (p *blockingProjector) Name() string               { return p.name }
func (p *blockingProjector) Version() int               { return 1 }
func (p *blockingProjector) MatchPath(path string) bool { return strings.HasSuffix(path, ".yaml") }
func (p *blockingProjector) Project(_ context.Context, _ ProjectRequest) error {
	p.calls++
	if p.calls == 1 {
		close(p.started)
		<-p.release
	}
	return nil
}

func TestRunnerSerializesSameOwnerConcurrentRuns(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	if _, err := mem.Slices.Create(ctx, "alice", sliceRef, []string{"/acme/app"}, "private", 0); err != nil {
		t.Fatalf("Create slice: %v", err)
	}
	commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/config.yaml", ContentHash: "sha256:h1", Mode: 0o100644},
	}, "seed")

	bp := &blockingProjector{
		name:    "blocking",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	runner := NewRunner(Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
		Coordinator: mem.Coordinator,
		Owner:       "node-1",
	})
	runner.Register(bp)

	done := make(chan error, 1)
	go func() {
		_, err := runner.RunRef(ctx, storage.DefaultTargetRef)
		done <- err
	}()
	<-bp.started

	// Concurrent non-forced call in the same replica must skip immediately rather
	// than overlapping or releasing the same-owner distributed lease.
	stats, err := runner.RunRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("concurrent RunRef: %v", err)
	}
	if stats.RefsScanned != 0 || bp.calls != 1 {
		t.Fatalf("expected concurrent RunRef to skip, got stats=%+v calls=%d", stats, bp.calls)
	}

	close(bp.release)
	if err := <-done; err != nil {
		t.Fatalf("first RunRef: %v", err)
	}
}

type fastScanProjector struct {
	recordingProjector
	scanCalls int
	scanPaths []string
}

func (p *fastScanProjector) ScanTree(_ context.Context, _ storage.RepositoryStore, _, _ string) ([]string, error) {
	p.scanCalls++
	return p.scanPaths, nil
}

func TestRunnerUsesFastFullScanAndSharedConcurrentWalk(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	if _, err := mem.Slices.Create(ctx, "alice", sliceRef, []string{"/acme/app"}, "private", 0); err != nil {
		t.Fatalf("Create slice: %v", err)
	}
	commitEdits(t, mem, sliceRef, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/.gitslice/automations.yaml", ContentHash: "sha256:h1", Mode: 0o100644},
		{Op: "upsert", Path: "/acme/app/sub/deep/rules.txt", ContentHash: "sha256:h2", Mode: 0o100644},
		{Op: "upsert", Path: "/acme/app/top.txt", ContentHash: "sha256:h3", Mode: 0o100644},
	}, "seed multi-depth")

	fast := &fastScanProjector{
		recordingProjector: recordingProjector{name: "fast_manifests", version: 1, suffix: ".yaml"},
		scanPaths:          []string{"/acme/.gitslice/slices/app.yaml"},
	}
	walk1 := &recordingProjector{name: "walk_auto", version: 1, suffix: "/.gitslice/automations.yaml"}
	walk2 := &recordingProjector{name: "walk_txt", version: 1, suffix: ".txt"}

	runner := NewRunner(Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(fast)
	runner.Register(walk1)
	runner.Register(walk2)

	stats, err := runner.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.FullReconciles != 3 || fast.scanCalls != 1 {
		t.Fatalf("unexpected stats=%+v scanCalls=%d", stats, fast.scanCalls)
	}
	if len(walk1.calls) != 1 || len(walk1.calls[0].ChangedPaths) != 1 || walk1.calls[0].ChangedPaths[0] != "/acme/app/.gitslice/automations.yaml" {
		t.Fatalf("walk1 calls = %+v", walk1.calls)
	}
	if len(walk2.calls) != 1 || len(walk2.calls[0].ChangedPaths) != 2 ||
		walk2.calls[0].ChangedPaths[0] != "/acme/app/sub/deep/rules.txt" ||
		walk2.calls[0].ChangedPaths[1] != "/acme/app/top.txt" {
		t.Fatalf("walk2 calls = %+v", walk2.calls)
	}
}
