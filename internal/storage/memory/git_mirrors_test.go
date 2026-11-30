package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
