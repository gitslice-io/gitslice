package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type countingMissingGitBlobStore struct {
	storage.BlobStore
	calls atomic.Int32
}

func (c *countingMissingGitBlobStore) ListMissingGitBlobIDs(ctx context.Context, limit int) ([]*corev1.BlobRecord, error) {
	c.calls.Add(1)
	return c.BlobStore.ListMissingGitBlobIDs(ctx, limit)
}

func TestNewWithOptionsAndWorkersInjectActivityGate(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")

	bell, err := doorbell.New("https://doorbell.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}
	gate := activity.NewIdle(time.Minute)
	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		AllowPrivateTargets: true,
	}
	blobStore := &countingMissingGitBlobStore{BlobStore: mem.Blobs}

	h := New(Stores{
		Auth:       mem.Auth,
		Blobs:      blobStore,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
		Blames:     mem.Blames,
	}, mem.Objects, nil, Options{
		Doorbell:           bell,
		CIRunners:          []string{"runner_1"},
		OperatorSubjects:   []string{"user_alice"},
		GitMirrors:         runner,
		AgentSignupEnabled: true,
		ActivityGate:       gate,
	})

	if !h.Auth.AgentSignupEnabled || !h.Runner.onDemandRunners["runner_1"] || h.Runner.doorbell != bell {
		t.Fatalf("NewWithOptions did not wire options cleanly")
	}

	// Verify SliceService uses Options.GitMirrors directly.
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	got, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		Url:   "https://github.com/acme/payment.git",
	})
	if err != nil || got.GetBranch() != "main" {
		t.Fatalf("SetSliceGitMirror with Options.GitMirrors = (%v, %v)", got, err)
	}

	// Verify Workers respects WorkerOptions and injected gate.
	if workers := h.Workers(WorkerOptions{DisableBlameWarmer: true, GitBlobBackfill: false}); len(workers) != 0 {
		t.Fatalf("Workers(disabled) len = %d, want 0", len(workers))
	}
	if workers := h.Workers(WorkerOptions{DisableBlameWarmer: false, GitBlobBackfill: true}); len(workers) != 2 {
		t.Fatalf("Workers(all) len = %d, want 2", len(workers))
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	backfill := h.NewGitBlobBackfillWorker(nil)
	go func() {
		defer close(done)
		backfill.Run(ctx)
	}()
	time.Sleep(40 * time.Millisecond)
	if calls := blobStore.calls.Load(); calls != 0 {
		cancel()
		<-done
		t.Fatalf("backfill queried %d times while injected gate was idle, want 0", calls)
	}
	gate.Begin()()
	deadline := time.Now().Add(2 * time.Second)
	for blobStore.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if blobStore.calls.Load() == 0 {
		t.Fatal("backfill did not wake after injected gate opened")
	}
}
