package gitmirror

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestRunnerReleasesLeaseOnPanicAndArchivedSlice(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID: slice.Id,
		URL:     "http://127.0.0.1/acme/app.git",
		Branch:  "main",
	}); err != nil {
		t.Fatalf("PutGitMirror: %v", err)
	}
	claimed, err := mem.GitMirrors.ClaimDueGitMirrors(ctx, 10, 30*time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimDueGitMirrors: %v (%d)", err, len(claimed))
	}

	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		AllowPrivateTargets: true,
	}
	r.SetPusher(func(context.Context, string, string, Target) (*PushResult, error) {
		panic("boom")
	}, nil)

	func() {
		defer func() { _ = recover() }()
		_ = r.Run(ctx, "acme", "app")
	}()

	// Lease must be released immediately so another worker can claim it without waiting 30m.
	reclaimed, err := mem.GitMirrors.ClaimDueGitMirrors(ctx, 10, 30*time.Minute)
	if err != nil || len(reclaimed) != 1 {
		t.Fatalf("ClaimDueGitMirrors after panic = %d (%v), want 1 (lease released)", len(reclaimed), err)
	}

	// ReleaseLeaseByRef must also clear an active lease.
	r.ReleaseLeaseByRef(ctx, "acme", "app")
	reclaimed2, err := mem.GitMirrors.ClaimDueGitMirrors(ctx, 10, 30*time.Minute)
	if err != nil || len(reclaimed2) != 1 {
		t.Fatalf("ClaimDueGitMirrors after ReleaseLeaseByRef = %d (%v), want 1", len(reclaimed2), err)
	}
}
