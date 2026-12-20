package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestGitMirrorChangesetSettingsAndQueue(t *testing.T) {
	ctx := context.Background()
	mem := New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	// Enqueue before mirror exists is a safe no-op.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatalf("enqueue without mirror: %v", err)
	}
	if tasks, err := mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id); err != nil || len(tasks) != 0 {
		t.Fatalf("tasks without mirror = %+v, %v", tasks, err)
	}

	// Validation errors.
	for _, tc := range []struct {
		sliceID, csID, action string
	}{
		{"", "cs_1", "push"},
		{slice.Id, "", "push"},
		{slice.Id, "cs_1", "invalid"},
	} {
		if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, tc.sliceID, tc.csID, "ps_1", tc.action); !errors.Is(err, storage.ErrInvalid) {
			t.Errorf("EnqueueChangesetMirror(%q, %q, %q) = %v, want ErrInvalid", tc.sliceID, tc.csID, tc.action, err)
		}
	}

	// PutGitMirror persists MirrorChangesets and ChangesetRefPrefix.
	m, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://github.com/acme/app.git",
		TokenSecret:        "GH_TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "ci/cs-",
		CreatedBy:          "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !m.MirrorChangesets || m.ChangesetRefPrefix != "ci/cs-" || m.EffectiveChangesetRefPrefix() != "ci/cs-" {
		t.Fatalf("PutGitMirror settings = %+v", m)
	}

	// Enqueue push and claim it.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	claimed, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed[0].Account != "acme" || claimed[0].Slice != "app" || claimed[0].ChangesetID != "cs_1" ||
		claimed[0].PatchsetID != "ps_1" || claimed[0].Action != "push" || claimed[0].PendingSeq != 1 || !claimed[0].Pending() {
		t.Fatalf("claimed task = %+v", claimed[0])
	}

	// Leased task cannot be claimed twice.
	if again, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("leased task claimed twice: %+v, %v", again, err)
	}

	// Release lease makes it immediately claimable again without recording failure.
	if err := mem.GitMirrors.ReleaseChangesetMirrorLease(ctx, slice.Id, "cs_1"); err != nil {
		t.Fatal(err)
	}
	claimed, err = mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Failures != 0 {
		t.Fatalf("reclaim after release = %+v, %v", claimed, err)
	}

	// Concurrent re-enqueue while leased bumps PendingSeq; finishing seq 1 keeps it pending.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "ps_2", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.FinishChangesetMirror(ctx, slice.Id, "cs_1", claimed[0].PendingSeq, true, "deadbeef", "ps_1", "refs/heads/ci/cs-cs_1", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	listed, err := mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list = %+v, %v", listed, err)
	}
	if !listed[0].Pending() || listed[0].PendingSeq != 2 || listed[0].PushedSeq != 1 ||
		listed[0].PatchsetID != "ps_2" || listed[0].LastGitSHA != "deadbeef" ||
		listed[0].LastPatchsetID != "ps_1" || listed[0].Ref != "refs/heads/ci/cs-cs_1" {
		t.Fatalf("after concurrent enqueue + finish seq 1: %+v", listed[0])
	}

	// Claim seq 2 and fail with backoff.
	claimed, err = mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].PendingSeq != 2 {
		t.Fatalf("claim seq 2 = %+v, %v", claimed, err)
	}
	if err := mem.GitMirrors.FinishChangesetMirror(ctx, slice.Id, "cs_1", claimed[0].PendingSeq, false, "", "", "refs/heads/ci/cs-cs_1", "remote rejected", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if duringBackoff, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute); err != nil || len(duringBackoff) != 0 {
		t.Fatalf("claimed during backoff: %+v, %v", duringBackoff, err)
	}

	// Advancing clock past backoff makes it claimable again; succeeding clears error and pending.
	now = now.Add(61 * time.Minute)
	claimed, err = mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Failures != 1 || claimed[0].LastError != "remote rejected" {
		t.Fatalf("claim after backoff = %+v, %v", claimed, err)
	}
	if err := mem.GitMirrors.FinishChangesetMirror(ctx, slice.Id, "cs_1", claimed[0].PendingSeq, true, "cafebabe", "ps_2", "refs/heads/ci/cs-cs_1", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	listed, err = mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id)
	if err != nil || len(listed) != 1 || listed[0].Pending() || listed[0].Failures != 0 || listed[0].LastError != "" || listed[0].LastGitSHA != "cafebabe" {
		t.Fatalf("after success: %+v, %v", listed, err)
	}

	// Enqueue delete overrides action and makes task pending again.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "", storage.GitMirrorChangesetActionDelete); err != nil {
		t.Fatal(err)
	}
	claimed, err = mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 5*time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Action != storage.GitMirrorChangesetActionDelete {
		t.Fatalf("delete claim = %+v, %v", claimed, err)
	}

	// DeleteGitMirror cascades removal of changeset tasks.
	if err := mem.GitMirrors.DeleteGitMirror(ctx, slice.Id); err != nil {
		t.Fatal(err)
	}
	if listed, err := mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id); err != nil || len(listed) != 0 {
		t.Fatalf("after DeleteGitMirror, tasks = %+v, %v", listed, err)
	}
}

func TestGitMirrorChangesetRenewLeaseAndResetPending(t *testing.T) {
	ctx := context.Background()
	mem := New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://github.com/acme/app.git",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}

	// Claim a task with a 2m lease, advance 90s, renew for 2m, then verify it
	// stays leased past the original 2m deadline.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_lease", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	claimed, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 2*time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("initial claim = %+v, %v", claimed, err)
	}
	now = now.Add(90 * time.Second)
	if err := mem.GitMirrors.RenewChangesetMirrorLease(ctx, slice.Id, "cs_lease", 2*time.Minute); err != nil {
		t.Fatalf("RenewChangesetMirrorLease: %v", err)
	}
	now = now.Add(60 * time.Second) // t+150s: past original 2m, within renewed 2m (t+210s)
	if again, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 2*time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("claimed before renewed lease expired: %+v, %v", again, err)
	}

	// Renewing an already-finished (unleased) task must NOT resurrect a lease.
	if err := mem.GitMirrors.FinishChangesetMirror(ctx, slice.Id, "cs_lease", claimed[0].PendingSeq, true, "deadbeef", "ps_1", "refs/heads/gitslice/cs-cs_lease", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.RenewChangesetMirrorLease(ctx, slice.Id, "cs_lease", 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, "cs_lease")
	if err != nil || !got.LeaseUntil.IsZero() {
		t.Fatalf("renew resurrected lease on finished task: %+v, err=%v", got, err)
	}

	// ResetPendingChangesetMirrors clears backoff, failures, and stale leases
	// on pending tasks while leaving completed tasks non-pending.
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_backoff", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_stale", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	due, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 10*time.Minute)
	if err != nil || len(due) != 2 {
		t.Fatalf("claim two tasks = %+v, %v", due, err)
	}
	// Put cs_backoff into 1h backoff; leave cs_stale leased.
	if err := mem.GitMirrors.FinishChangesetMirror(ctx, slice.Id, "cs_backoff", 1, false, "", "", "", "boom", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if none, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 2*time.Minute); err != nil || len(none) != 0 {
		t.Fatalf("expected 0 due before reset, got %+v, %v", none, err)
	}

	if err := mem.GitMirrors.ResetPendingChangesetMirrors(ctx, slice.Id); err != nil {
		t.Fatalf("ResetPendingChangesetMirrors: %v", err)
	}
	reclaimed, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, 2*time.Minute)
	if err != nil || len(reclaimed) != 2 {
		t.Fatalf("expected 2 due after reset, got %+v, %v", reclaimed, err)
	}
	for _, task := range reclaimed {
		if task.Failures != 0 {
			t.Errorf("task %s failures = %d, want 0", task.ChangesetID, task.Failures)
		}
	}
	doneTask, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, "cs_lease")
	if err != nil || doneTask.Pending() {
		t.Fatalf("completed task should remain non-pending: %+v, err=%v", doneTask, err)
	}
}

func TestPutGitMirrorSeedAndPreserveLastPushedCommit(t *testing.T) {
	ctx := context.Background()
	mem := New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "seeded"}, []string{"/acme/seeded"}, "private")

	// Creating a mirror with a seeded LastPushedCommit persists it.
	m, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://github.com/acme/seeded.git",
		Branch:           "main",
		Mode:             storage.GitMirrorModeFollow,
		CreatedBy:        "user_alice",
		LastPushedCommit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		LastPushedNative: "commit_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.LastPushedCommit != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || m.LastPushedNative != "commit_1" {
		t.Fatalf("seeded PutGitMirror = %+v", m)
	}

	// Updating same URL/branch without a seed preserves existing LastPushedCommit.
	updated, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:             slice.Id,
		URL:                 "https://github.com/acme/seeded.git",
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		PollIntervalSeconds: 30,
		CreatedBy:           "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastPushedCommit != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || updated.LastPushedNative != "commit_1" {
		t.Fatalf("same-target update lost LastPushedCommit: %+v", updated)
	}

	// Changing URL without a seed clears LastPushedCommit.
	repointed, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:   slice.Id,
		URL:       "https://github.com/acme/other.git",
		Branch:    "main",
		Mode:      storage.GitMirrorModeFollow,
		CreatedBy: "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if repointed.LastPushedCommit != "" || repointed.LastPushedNative != "" {
		t.Fatalf("repointed without seed retained commit: %+v", repointed)
	}

	// Updating same URL when LastPushedCommit is empty allows seeding.
	reseeded, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://github.com/acme/other.git",
		Branch:           "main",
		Mode:             storage.GitMirrorModeFollow,
		CreatedBy:        "user_alice",
		LastPushedCommit: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		LastPushedNative: "commit_2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if reseeded.LastPushedCommit != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" || reseeded.LastPushedNative != "commit_2" {
		t.Fatalf("reseeded empty mirror = %+v", reseeded)
	}
}
