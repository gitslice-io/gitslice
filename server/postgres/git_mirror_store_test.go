package postgres

import (
	"errors"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

var (
	_ storage.GitMirrorStore          = (*GitMirrorStore)(nil)
	_ storage.GitMirrorChangesetStore = (*GitMirrorStore)(nil)
)

func TestGitMirrorStore(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	slice, err := store.Slices().Create(ctx, "user_alice", &corev1.SliceRef{Account: "acme", Slice: "mirrored"}, []string{"/acme/mirrored"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	mirrors := store.GitMirrors()
	if _, err := mirrors.GetGitMirror(ctx, slice.Id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing mirror: %v", err)
	}
	m, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://github.com/acme/payment.git",
		TokenSecret:        "TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "ci/cs-",
		CreatedBy:          "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Account != "acme" || m.Slice != "mirrored" || m.Branch != "main" || !m.Pending() || !m.MirrorChangesets || m.ChangesetRefPrefix != "ci/cs-" {
		t.Fatalf("put = %+v", m)
	}

	claimed, err := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if again, _ := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute); len(again) != 0 {
		t.Fatal("a leased mirror was claimed twice")
	}
	seq := claimed[0].PendingSeq
	// Something lands during the push: it stays pending afterwards.
	if err := mirrors.MarkGitMirrorsPending(ctx, []string{slice.Id}, false); err != nil {
		t.Fatal(err)
	}
	if err := mirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: seq, OK: true, Commit: "abc", Native: "sha256:n"}); err != nil {
		t.Fatal(err)
	}
	m, _ = mirrors.GetGitMirror(ctx, slice.Id)
	if !m.Pending() || m.LastPushedCommit != "abc" || m.LastPushedNative != "sha256:n" || m.LastPushedAt.IsZero() || !m.LeaseUntil.IsZero() {
		t.Fatalf("after a push with more pending: %+v", m)
	}

	// A failure backs off.
	claimed, _ = mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute)
	if len(claimed) != 1 {
		t.Fatal("pending mirror not claimed")
	}
	if err := mirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: claimed[0].PendingSeq, Error: "rejected", NextAttemptAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if again, _ := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute); len(again) != 0 {
		t.Fatal("claimed during backoff")
	}
	m, _ = mirrors.GetGitMirror(ctx, slice.Id)
	if m.Failures != 1 || m.LastError != "rejected" || m.LastPushedCommit != "abc" {
		t.Fatalf("after a failure: %+v", m)
	}
	if failed, err := mirrors.ListFailedPushMirrors(ctx, "user_alice"); err != nil || len(failed) != 1 || failed[0].SliceID != slice.Id {
		t.Fatalf("admin failed mirrors = %+v, %v", failed, err)
	}
	if failed, err := mirrors.ListFailedPushMirrors(ctx, "user_bob"); err != nil || len(failed) != 0 {
		t.Fatalf("writer failed mirrors = %+v, %v", failed, err)
	}
	// "Push now" clears the backoff.
	if err := mirrors.MarkGitMirrorsPending(ctx, []string{slice.Id}, true); err != nil {
		t.Fatal(err)
	}
	if again, _ := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute); len(again) != 1 {
		t.Fatal("push now did not make it due")
	}
	if err := mirrors.ReleaseGitMirrorLease(ctx, slice.Id); err != nil {
		t.Fatal(err)
	}
	// Dismissing the alert persists the dismissed reason until reset.
	m, err = mirrors.DismissGitMirrorAlert(ctx, slice.Id, "sync_failed")
	if err != nil || m.AlertDismissedReason != "sync_failed" || m.AlertDismissedAt.IsZero() {
		t.Fatalf("DismissGitMirrorAlert = %+v, %v", m, err)
	}
	// Pausing stops claiming and excludes from failed push alerts.
	m, err = mirrors.SetGitMirrorPaused(ctx, slice.Id, true)
	if err != nil || !m.Paused {
		t.Fatalf("SetGitMirrorPaused(true) = %+v, %v", m, err)
	}
	if failed, err := mirrors.ListFailedPushMirrors(ctx, "user_alice"); err != nil || len(failed) != 0 {
		t.Fatalf("paused mirror in ListFailedPushMirrors = %+v, %v", failed, err)
	}
	if again, _ := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute); len(again) != 0 {
		t.Fatal("paused mirror was claimed")
	}
	// Resuming unpauses, clears dismissal, and makes the mirror due.
	m, err = mirrors.SetGitMirrorPaused(ctx, slice.Id, false)
	if err != nil || m.Paused || m.AlertDismissedReason != "" || !m.Pending() {
		t.Fatalf("SetGitMirrorPaused(false) = %+v, %v", m, err)
	}
	if again, _ := mirrors.ClaimDueGitMirrors(ctx, 10, time.Minute); len(again) != 1 {
		t.Fatal("resumed mirror did not become due")
	}
	list, err := mirrors.ListGitMirrors(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := mirrors.DeleteGitMirror(ctx, slice.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := mirrors.GetGitMirror(ctx, slice.Id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestGitMirrorChangesetStore(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	slice, err := store.Slices().Create(ctx, "user_alice", &corev1.SliceRef{Account: "acme", Slice: "drafts"}, []string{"/acme/drafts"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	mirrors := store.GitMirrors()
	if _, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://github.com/acme/drafts.git",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "ci/cs-",
		CreatedBy:          "user_alice",
	}); err != nil {
		t.Fatal(err)
	}

	if err := mirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	claimed, err := mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed[0].Account != "acme" || claimed[0].Slice != "drafts" || claimed[0].ChangesetID != "cs_1" || claimed[0].PatchsetID != "ps_1" || claimed[0].Action != "push" {
		t.Fatalf("claimed = %+v", claimed[0])
	}
	if again, err := mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("leased task claimed twice: %+v, %v", again, err)
	}
	if err := mirrors.ReleaseChangesetMirrorLease(ctx, slice.Id, "cs_1"); err != nil {
		t.Fatal(err)
	}
	claimed, err = mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("reclaim after release = %+v, %v", claimed, err)
	}
	// Concurrent re-enqueue while leased keeps task pending after finishing seq 1.
	if err := mirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "ps_2", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mirrors.FinishChangesetMirror(ctx, slice.Id, "cs_1", claimed[0].PendingSeq, true, "deadbeef", "ps_1", "refs/heads/ci/cs-cs_1", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	listed, err := mirrors.ListChangesetMirrors(ctx, slice.Id)
	if err != nil || len(listed) != 1 || !listed[0].Pending() || listed[0].LastGitSHA != "deadbeef" || listed[0].LastPatchsetID != "ps_1" || listed[0].Ref != "refs/heads/ci/cs-cs_1" {
		t.Fatalf("list after finish seq 1 = %+v, %v", listed, err)
	}
	// Claim seq 2 and fail with backoff.
	claimed, err = mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim seq 2 = %+v, %v", claimed, err)
	}
	if err := mirrors.FinishChangesetMirror(ctx, slice.Id, "cs_1", claimed[0].PendingSeq, false, "", "", "refs/heads/ci/cs-cs_1", "push failed", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if duringBackoff, err := mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute); err != nil || len(duringBackoff) != 0 {
		t.Fatalf("claimed during backoff: %+v, %v", duringBackoff, err)
	}
	// Enqueue delete clears backoff and switches action.
	if err := mirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_1", "", storage.GitMirrorChangesetActionDelete); err != nil {
		t.Fatal(err)
	}
	claimed, err = mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Action != storage.GitMirrorChangesetActionDelete {
		t.Fatalf("claim delete = %+v, %v", claimed, err)
	}
	// RenewChangesetMirrorLease extends an active lease.
	if err := mirrors.RenewChangesetMirrorLease(ctx, slice.Id, "cs_1", 5*time.Minute); err != nil {
		t.Fatalf("RenewChangesetMirrorLease: %v", err)
	}
	if again, err := mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("claimed after renew: %+v, %v", again, err)
	}
	// ResetPendingChangesetMirrors clears stale lease and backoff on pending tasks.
	if err := mirrors.ResetPendingChangesetMirrors(ctx, slice.Id); err != nil {
		t.Fatalf("ResetPendingChangesetMirrors: %v", err)
	}
	claimed, err = mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Failures != 0 {
		t.Fatalf("claim after ResetPendingChangesetMirrors = %+v, %v", claimed, err)
	}
	// Deleting the mirror cascades removal of git_mirror_changeset_refs rows.
	if err := mirrors.DeleteGitMirror(ctx, slice.Id); err != nil {
		t.Fatal(err)
	}
	if listed, err := mirrors.ListChangesetMirrors(ctx, slice.Id); err != nil || len(listed) != 0 {
		t.Fatalf("after DeleteGitMirror cascade: %+v, %v", listed, err)
	}
}

func TestGitMirrorFollowModePersistenceAndPromotion(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	slice, err := store.Slices().Create(ctx, "user_alice", &corev1.SliceRef{Account: "acme", Slice: "followed"}, []string{"/acme/followed"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	mirrors := store.GitMirrors()

	m, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:             slice.Id,
		URL:                 "https://github.com/acme/followed.git",
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		TokenSecret:         "GH_TOKEN",
		WebhookSecret:       "GH_WEBHOOK",
		PollIntervalSeconds: 45,
		MirrorChangesets:    true,
		CreatedBy:           "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsFollow() || m.WebhookSecret != "GH_WEBHOOK" || m.PollIntervalSeconds != 45 || !m.MirrorChangesets {
		t.Fatalf("put follow mirror = %+v", m)
	}

	if err := mirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{
		Seq:    m.PendingSeq,
		OK:     true,
		Commit: "gitsha_synced",
		Native: "sha256:native1",
	}); err != nil {
		t.Fatal(err)
	}

	// Promoting follow -> push on the same URL/branch preserves LastPushedCommit for seamless handoff.
	promoted, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:     slice.Id,
		URL:         "https://github.com/acme/followed.git",
		Branch:      "main",
		Mode:        storage.GitMirrorModePush,
		TokenSecret: "GH_TOKEN",
		CreatedBy:   "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.IsFollow() || promoted.LastPushedCommit != "gitsha_synced" || promoted.LastPushedNative != "sha256:native1" {
		t.Fatalf("promoted mirror lost synced commit: %+v", promoted)
	}

	// Changing URL or branch resets LastPushedCommit so a new repo starts clean.
	repointed, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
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
		t.Fatalf("repointed mirror retained stale commit: %+v", repointed)
	}

	// Seeding an empty mirror (or creating a mirror with a seed) persists LastPushedCommit.
	seeded, err := mirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://github.com/acme/other.git",
		Branch:           "main",
		Mode:             storage.GitMirrorModeFollow,
		CreatedBy:        "user_alice",
		LastPushedCommit: "gitsha_seeded",
		LastPushedNative: "sha256:native_seeded",
	})
	if err != nil {
		t.Fatal(err)
	}
	if seeded.LastPushedCommit != "gitsha_seeded" || seeded.LastPushedNative != "sha256:native_seeded" {
		t.Fatalf("seeded mirror = %+v", seeded)
	}
}
