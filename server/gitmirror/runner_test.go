package gitmirror

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestRunnerFanOutDrainAndBackoff(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	ctx := context.Background()
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "MIRROR_TOK", "tok_123", []string{"/acme/payment"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	var pushes []Target
	var pushErr error
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	r.SetPusher(func(_ context.Context, _, _ string, target Target) (*PushResult, error) {
		pushes = append(pushes, target)
		if pushErr != nil {
			return nil, pushErr
		}
		return &PushResult{Head: "abc123", NativeCommitID: "sha256:n1", Exported: 1}, nil
	}, nil)

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID: slice.Id, URL: "/tmp/mirror.git", Branch: "main", Username: "bot", TokenSecret: "MIRROR_TOK", CreatedBy: "user_alice",
	}); err != nil {
		t.Fatal(err)
	}

	r.Drain(ctx)
	if len(pushes) != 1 || pushes[0].Token != "tok_123" || pushes[0].URL != "/tmp/mirror.git" {
		t.Fatalf("pushes = %+v", pushes)
	}

	// Non-matching events do not mark pending; matching ones do.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, TargetRef: storage.DefaultTargetRef, ChangedPaths: []string{"/acme/other/a.go"}})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, slice.Id); m.Pending() {
		t.Fatal("unrelated path marked mirror pending")
	}
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, TargetRef: storage.DefaultTargetRef, ChangedPaths: []string{"/acme/payment/a.go"}})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, slice.Id); !m.Pending() {
		t.Fatal("matching path did not mark mirror pending")
	}

	// Failure backs off until NextAttemptAt.
	pushErr = errors.New("rejected")
	r.Drain(ctx)
	m, _ := mem.GitMirrors.GetGitMirror(ctx, slice.Id)
	if !m.Pending() || m.Failures != 1 || !strings.Contains(m.LastError, "rejected") {
		t.Fatalf("after failure: %+v", m)
	}
	r.Drain(ctx)
	if len(pushes) != 2 {
		t.Fatalf("retried before backoff: %d pushes", len(pushes))
	}
	now = now.Add(2 * time.Minute)
	pushErr = nil
	r.Drain(ctx)
	if len(pushes) != 3 {
		t.Fatalf("not retried after backoff: %d pushes", len(pushes))
	}

	// Tag event marks pending.
	r.FanOut(ctx, storage.Event{Kind: storage.EventTagCreated, SliceID: slice.Id})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, slice.Id); !m.Pending() {
		t.Fatal("tag event did not mark mirror pending")
	}
}

func TestRunnerFanOutPerAccountRefs(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "beta")
	acmeSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	betaSlice := mem.PutSlice(&corev1.SliceRef{Account: "beta", Slice: "app"}, []string{"/beta/app"}, "private")
	ctx := context.Background()

	// Migrate acme to its per-account ref while beta remains on refs/global/main.
	acmeRef, _, err := mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef(acme): %v", err)
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	r.SetPusher(func(_ context.Context, _, _ string, _ Target) (*PushResult, error) {
		return &PushResult{Head: "abc123", NativeCommitID: "sha256:n1", Exported: 1}, nil
	}, nil)

	for _, s := range []*corev1.Slice{acmeSlice, betaSlice} {
		if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
			SliceID: s.Id, URL: "/tmp/" + s.Id + ".git", Branch: "main", CreatedBy: "user_alice",
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Clear initial pending state.
	r.Drain(ctx)

	// Landing on acme's per-account ref marks acme's mirror pending, NOT beta's.
	r.FanOut(ctx, storage.Event{
		Kind:         storage.EventChangesetSubmitted,
		TargetRef:    acmeRef,
		ChangedPaths: []string{"/acme/payment/handler.go"},
	})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, acmeSlice.Id); !m.Pending() {
		t.Fatalf("per-account ref landing did not mark %s mirror pending", acmeRef)
	}
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, betaSlice.Id); m.Pending() {
		t.Fatal("acme per-account ref landing marked unrelated beta mirror pending")
	}
	r.Drain(ctx)

	// Empty ChangedPaths on acme's per-account ref only marks acme's mirrors.
	r.FanOut(ctx, storage.Event{
		Kind:      storage.EventChangesetSubmitted,
		TargetRef: acmeRef,
	})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, acmeSlice.Id); !m.Pending() {
		t.Fatal("empty-paths per-account ref landing did not mark acme mirror pending")
	}
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, betaSlice.Id); m.Pending() {
		t.Fatal("empty-paths acme landing marked unrelated beta mirror pending")
	}
	r.Drain(ctx)

	// A stale refs/global/main event touching /acme/payment is ignored once acme
	// is authoritative on refs/accounts/acme/main, while beta on global still fires.
	r.FanOut(ctx, storage.Event{
		Kind:         storage.EventChangesetSubmitted,
		TargetRef:    storage.DefaultTargetRef,
		ChangedPaths: []string{"/acme/payment/handler.go", "/beta/app/main.go"},
	})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, acmeSlice.Id); m.Pending() {
		t.Fatal("stale refs/global/main event marked migrated acme mirror pending")
	}
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, betaSlice.Id); !m.Pending() {
		t.Fatal("refs/global/main event did not mark non-migrated beta mirror pending")
	}
	r.Drain(ctx)

	// Unsupported target refs are still ignored.
	r.FanOut(ctx, storage.Event{
		Kind:         storage.EventChangesetSubmitted,
		TargetRef:    "refs/heads/feature",
		ChangedPaths: []string{"/acme/payment/handler.go"},
	})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, acmeSlice.Id); m.Pending() {
		t.Fatal("unsupported ref marked mirror pending")
	}
}

func TestRunnerValidationAndPrivateHosts(t *testing.T) {
	r := &Runner{AllowPrivateTargets: false}
	for _, raw := range []string{"http://github.com/a/b.git", "https://127.0.0.1/a.git", "/tmp/a.git"} {
		if _, err := r.ValidateURL(raw); err == nil {
			t.Errorf("ValidateURL(%q) succeeded with private targets disallowed", raw)
		}
	}
	r.AllowPrivateTargets = true
	if got, err := r.ValidateURL("/tmp/a.git"); err != nil || got != "/tmp/a.git" {
		t.Fatalf("ValidateURL(/tmp/a.git) = (%q, %v)", got, err)
	}

	if got, err := ValidateBranch(""); err != nil || got != "main" {
		t.Fatalf("ValidateBranch(\"\") = (%q, %v)", got, err)
	}
	for _, bad := range []string{"../main", "-bad", "/lead", "trail/", "a.lock"} {
		if _, err := ValidateBranch(bad); err == nil {
			t.Errorf("ValidateBranch(%q) succeeded", bad)
		}
	}
	for _, bad := range []string{"a:b", "a@b", "a/b", "a b"} {
		if _, err := ValidateUsername(bad); err == nil {
			t.Errorf("ValidateUsername(%q) succeeded", bad)
		}
	}
}

func TestValidateChangesetRefPrefix(t *testing.T) {
	for raw, want := range map[string]string{
		"":                         "",
		"   ":                      "",
		"gitslice/cs-":             "gitslice/cs-",
		"refs/heads/gitslice/cs-":  "gitslice/cs-",
		"  refs/heads/ci/draft_  ": "ci/draft_",
		"cs-":                      "cs-",
		"team/my.cs-":              "team/my.cs-",
		strings.Repeat("a", 64):    strings.Repeat("a", 64),
	} {
		got, err := ValidateChangesetRefPrefix(raw)
		if err != nil || got != want {
			t.Errorf("ValidateChangesetRefPrefix(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}

	for _, bad := range []string{
		"refs/heads/",
		"/gitslice/cs-",
		"gitslice/cs/",
		"refs/heads//cs-",
		"gitslice//cs-",
		"gitslice/../cs-",
		"gitslice/cs -",
		"gitslice/\tcs-",
		"gitslice/\ncs-",
		"gitslice/\x00cs-",
		"gitslice/\x7fcs-",
		"gitslice/~cs-",
		"gitslice/^cs-",
		"gitslice/:cs-",
		"gitslice/?cs-",
		"gitslice/*cs-",
		"gitslice/[cs-",
		`gitslice/\cs-`,
		"gitslice/@{cs-",
		"-gitslice/cs-",
		".gitslice/cs-",
		"gitslice/.cs-",
		strings.Repeat("a", 65),
	} {
		if got, err := ValidateChangesetRefPrefix(bad); err == nil {
			t.Errorf("ValidateChangesetRefPrefix(%q) = %q, want error", bad, got)
		}
	}
}

func TestRunnerChangesetMirrorPushEmitDeleteAndSkipWhenDisabled(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sliceEnabled := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	sliceDisabled := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "billing"}, []string{"/acme/billing"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/a.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
		{Path: "/acme/billing/b.go", ContentHash: "sha256:h2", Mode: 0o100644, Size: 5},
	}, []string{"/acme/payment/a.go", "/acme/billing/b.go"})

	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            sliceEnabled.Id,
		URL:                "https://127.0.0.1/acme/payment.git",
		Branch:             "main",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "ci/cs-",
		CreatedBy:          "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          sliceDisabled.Id,
		URL:              "https://127.0.0.1/acme/billing.git",
		Branch:           "main",
		MirrorChangesets: false,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	// Mark initial main mirror pushes completed so Drain focuses on changeset tasks.
	_ = mem.GitMirrors.FinishGitMirror(ctx, sliceEnabled.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})
	_ = mem.GitMirrors.FinishGitMirror(ctx, sliceDisabled.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})

	// Create changesets on both slices.
	csEnabled, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "Fix payment bug",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := mem.Changesets.AddPatchset(ctx, csEnabled.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "blob1", ContentHash: "sha256:h1v2", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	csDisabled, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "billing"},
		BaseCommitId:   "sha256:base1",
		Title:          "Disabled mirror changeset",
	})
	if err != nil {
		t.Fatal(err)
	}
	psDisabled, err := mem.Changesets.AddPatchset(ctx, csDisabled.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/billing/b.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/billing/b.go", BlobId: "blob2", ContentHash: "sha256:h2v2", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var pushedSpecs []ChangesetSpec
	var deletedRefs []string
	var pushErr error
	nudged := 0
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Nudge:               func() { nudged++ },
		Now:                 func() time.Time { return now },
	}
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, account, slice string, target Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			pushedSpecs = append(pushedSpecs, spec)
			if pushErr != nil {
				return nil, pushErr
			}
			return &ChangesetPushResult{GitSHA: "deadbeef1234567890", Ref: spec.Ref, Subdir: "acme/payment"}, nil
		},
		Delete: func(_ context.Context, account, slice string, target Target, ref string) error {
			deletedRefs = append(deletedRefs, ref)
			return nil
		},
	})

	// Disabled slice does not enqueue anything.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: csDisabled.Id, PatchsetID: psDisabled.Id})
	if tasks, _ := mem.GitMirrors.ListChangesetMirrors(ctx, sliceDisabled.Id); len(tasks) != 0 {
		t.Fatalf("disabled mirror enqueued tasks: %+v", tasks)
	}

	// Enabled slice enqueues push on EventChangesetUpdated.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: csEnabled.Id, PatchsetID: ps1.Id})
	tasks, err := mem.GitMirrors.ListChangesetMirrors(ctx, sliceEnabled.Id)
	if err != nil || len(tasks) != 1 || tasks[0].Action != storage.GitMirrorChangesetActionPush {
		t.Fatalf("tasks after updated = %+v, err=%v", tasks, err)
	}

	// Simulate transient push error -> backs off.
	pushErr = errors.New("temporary remote failure")
	r.Drain(ctx)
	if len(pushedSpecs) != 1 {
		t.Fatalf("pushedSpecs = %d, want 1", len(pushedSpecs))
	}
	tasks, _ = mem.GitMirrors.ListChangesetMirrors(ctx, sliceEnabled.Id)
	if !tasks[0].Pending() || tasks[0].Failures != 1 || !strings.Contains(tasks[0].LastError, "temporary remote failure") {
		t.Fatalf("task after failure = %+v", tasks[0])
	}
	// Drain before backoff does not retry.
	r.Drain(ctx)
	if len(pushedSpecs) != 1 {
		t.Fatalf("retried before backoff: %d", len(pushedSpecs))
	}

	// Advance past backoff and succeed.
	now = now.Add(2 * time.Minute)
	pushErr = nil
	r.Drain(ctx)
	if len(pushedSpecs) != 2 {
		t.Fatalf("pushedSpecs after retry = %d, want 2", len(pushedSpecs))
	}
	wantRef := "refs/heads/ci/cs-" + storage.ShortChangesetID(csEnabled.Id)
	if pushedSpecs[1].Ref != wantRef || pushedSpecs[1].ResultTreeID != ps1.ResultTreeId || pushedSpecs[1].PatchsetNumber != 1 {
		t.Fatalf("pushedSpecs[1] = %+v, want ref %s", pushedSpecs[1], wantRef)
	}
	tasks, _ = mem.GitMirrors.ListChangesetMirrors(ctx, sliceEnabled.Id)
	if tasks[0].Pending() || tasks[0].LastGitSHA != "deadbeef1234567890" || tasks[0].LastPatchsetID != ps1.Id || tasks[0].Ref != wantRef {
		t.Fatalf("task after success = %+v", tasks[0])
	}
	if nudged == 0 {
		t.Fatal("expected Nudge after emitting changeset.mirrored")
	}

	// Verify changeset.mirrored event was appended to EventStore with JSON payload.
	evts, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(evts) != 1 || evts[0].Kind != storage.EventChangesetMirrored {
		t.Fatalf("events = %+v, want 1 changeset.mirrored event", evts)
	}
	ev := evts[0]
	if ev.SliceID != sliceEnabled.Id || ev.ChangesetID != csEnabled.Id || ev.PatchsetID != ps1.Id || ev.CommitID != "sha256:base1" || ev.TargetRef != storage.DefaultTargetRef {
		t.Fatalf("event fields = %+v", ev)
	}
	if len(ev.ChangedPaths) != 1 || ev.ChangedPaths[0] != "/acme/payment/a.go" {
		t.Fatalf("event ChangedPaths = %+v", ev.ChangedPaths)
	}
	var data map[string]string
	if err := json.Unmarshal([]byte(ev.Data), &data); err != nil {
		t.Fatalf("unmarshal event.Data: %v (%q)", err, ev.Data)
	}
	if data["git_sha"] != "deadbeef1234567890" || data["ref"] != wantRef || data["remote_url"] != "https://127.0.0.1/acme/payment.git" ||
		data["branch"] != "main" || data["owner"] != "acme" || data["repo"] != "payment" {
		t.Fatalf("event.Data = %+v", data)
	}

	// Re-enqueuing the exact same already-mirrored patchset (e.g. changeset.created
	// followed immediately by changeset.updated for ps1) must not push again or
	// emit a duplicate changeset.mirrored event.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: csEnabled.Id, PatchsetID: ps1.Id})
	r.Drain(ctx)
	if len(pushedSpecs) != 2 {
		t.Fatalf("duplicate event triggered redundant push: pushedSpecs = %d, want 2", len(pushedSpecs))
	}
	if dupEvts, err := mem.Events.ClaimEvents(ctx, 10, time.Minute); err != nil || len(dupEvts) != 0 {
		t.Fatalf("duplicate event emitted changeset.mirrored: %+v, err=%v", dupEvts, err)
	}
	tasks, _ = mem.GitMirrors.ListChangesetMirrors(ctx, sliceEnabled.Id)
	if tasks[0].Pending() {
		t.Fatalf("deduplicated task stayed pending: %+v", tasks[0])
	}

	// Submit enqueues delete AND marks main mirror pending.
	r.FanOut(ctx, storage.Event{
		Kind:         storage.EventChangesetSubmitted,
		ChangesetID:  csEnabled.Id,
		PatchsetID:   ps1.Id,
		TargetRef:    storage.DefaultTargetRef,
		ChangedPaths: []string{"/acme/payment/a.go"},
	})
	if m, _ := mem.GitMirrors.GetGitMirror(ctx, sliceEnabled.Id); !m.Pending() {
		t.Fatal("submit did not mark main mirror pending")
	}
	r.Drain(ctx)
	if len(deletedRefs) != 1 || deletedRefs[0] != wantRef {
		t.Fatalf("deletedRefs after submit = %+v, want [%s]", deletedRefs, wantRef)
	}

	// Abandon also enqueues delete; and a queued push for an already-abandoned
	// changeset switches cleanly to delete.
	csAbandon, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "Abandoned changeset",
	})
	if err != nil {
		t.Fatal(err)
	}
	psAbandon, err := mem.Changesets.AddPatchset(ctx, csAbandon.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "blob3", ContentHash: "sha256:h1v3", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enqueue a push, then abandon before Drain runs -> must switch to delete!
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: csAbandon.Id, PatchsetID: psAbandon.Id})
	if err := mem.Changesets.Abandon(ctx, csAbandon.Id); err != nil {
		t.Fatal(err)
	}
	r.Drain(ctx)
	wantAbandonRef := "refs/heads/ci/cs-" + storage.ShortChangesetID(csAbandon.Id)
	if len(pushedSpecs) != 2 {
		t.Fatalf("should not push already-abandoned changeset, got %d pushes", len(pushedSpecs))
	}
	if len(deletedRefs) != 2 || deletedRefs[1] != wantAbandonRef {
		t.Fatalf("deletedRefs after abandoned-during-queue = %+v, want second %s", deletedRefs, wantAbandonRef)
	}

	// Direct EventChangesetAbandoned also enqueues delete.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetAbandoned, ChangesetID: csAbandon.Id})
	r.Drain(ctx)
	if len(deletedRefs) != 3 || deletedRefs[2] != wantAbandonRef {
		t.Fatalf("deletedRefs after EventChangesetAbandoned = %+v", deletedRefs)
	}
}

func TestRunnerChangesetMirrorGracefulCancelReleasesLease(t *testing.T) {
	baseCtx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/a.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/payment/a.go"})
	if _, err := mem.GitMirrors.PutGitMirror(baseCtx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://127.0.0.1/acme/payment.git",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}

	makeCS := func(title string) (string, string) {
		cs, err := mem.Changesets.Create(baseCtx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			BaseCommitId:   "sha256:base1",
			Title:          title,
		})
		if err != nil {
			t.Fatal(err)
		}
		ps, err := mem.Changesets.AddPatchset(baseCtx, cs.Id, "", &corev1.Patchset{
			BaseCommitId: "sha256:base1",
			Author:       "user_alice",
			ChangedPaths: []string{"/acme/payment/a.go"},
			FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return cs.Id, ps.Id
	}
	cs1, ps1 := makeCS("first")
	cs2, ps2 := makeCS("second")

	if err := mem.GitMirrors.EnqueueChangesetMirror(baseCtx, slice.Id, cs1, ps1, storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(baseCtx, slice.Id, cs2, ps2, storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}

	drainCtx, cancel := context.WithCancel(baseCtx)
	var sawCanceled bool
	pushCalls := 0
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		AllowPrivateTargets: true,
	}
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(pushCtx context.Context, _, _ string, _ Target, _ ChangesetSpec) (*ChangesetPushResult, error) {
			pushCalls++
			// Simulate server graceful shutdown (SIGTERM) mid-push.
			cancel()
			<-pushCtx.Done()
			sawCanceled = errors.Is(pushCtx.Err(), context.Canceled)
			return nil, pushCtx.Err()
		},
	})

	r.DrainChangesets(drainCtx)

	if !sawCanceled {
		t.Fatal("PushChangeset did not observe parent context cancellation")
	}
	if pushCalls != 1 {
		t.Fatalf("pushCalls = %d, want 1 (second claimed task should skip after cancel)", pushCalls)
	}

	// Both tasks must have their leases released immediately with 0 failures and
	// no error/backoff recorded, so a restarted server claims them right away.
	tasks, err := mem.GitMirrors.ListChangesetMirrors(baseCtx, slice.Id)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("ListChangesetMirrors = %+v, %v", tasks, err)
	}
	for _, task := range tasks {
		if !task.Pending() || task.Failures != 0 || task.LastError != "" || !task.LeaseUntil.IsZero() {
			t.Errorf("task %s after graceful cancel = %+v, want pending with 0 failures, no error, and cleared lease", task.ChangesetID, task)
		}
	}
	reclaimed, err := mem.GitMirrors.ClaimDueChangesetMirrors(baseCtx, 10, time.Minute)
	if err != nil || len(reclaimed) != 2 {
		t.Fatalf("ClaimDueChangesetMirrors after graceful cancel = %d (%v), want 2", len(reclaimed), err)
	}
}

type renewTrackingMirrorStore struct {
	storage.GitMirrorStore
	renewed chan struct{}
}

func (s *renewTrackingMirrorStore) RenewChangesetMirrorLease(ctx context.Context, sliceID, changesetID string, lease time.Duration) error {
	err := s.GitMirrorStore.RenewChangesetMirrorLease(ctx, sliceID, changesetID, lease)
	select {
	case s.renewed <- struct{}{}:
	default:
	}
	return err
}

func TestRunnerChangesetMirrorLeaseRenewal(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/a.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/payment/a.go"})
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://127.0.0.1/acme/payment.git",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "slow push",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, cs.Id, ps.Id, storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}

	trackedMirrors := &renewTrackingMirrorStore{
		GitMirrorStore: mem.GitMirrors,
		renewed:        make(chan struct{}, 16),
	}
	r := &Runner{
		Mirrors:             trackedMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		AllowPrivateTargets: true,
		changesetLease:      500 * time.Millisecond,
		changesetLeaseRenew: 20 * time.Millisecond,
	}
	var claimedMidPush int
	var initialLease, renewedLease time.Time
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, _, _ string, _ Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			before, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.Id)
			if err != nil {
				return nil, err
			}
			initialLease = before.LeaseUntil
			// Wait deterministically for at least 2 renewals instead of a brittle wall-clock race.
			for range 2 {
				select {
				case <-trackedMirrors.renewed:
				case <-time.After(2 * time.Second):
					return nil, errors.New("timed out waiting for lease renewal")
				}
			}
			after, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.Id)
			if err != nil {
				return nil, err
			}
			renewedLease = after.LeaseUntil
			due, err := mem.GitMirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
			if err != nil {
				return nil, err
			}
			claimedMidPush = len(due)
			return &ChangesetPushResult{GitSHA: "abc123", Ref: spec.Ref}, nil
		},
	})

	r.DrainChangesets(ctx)
	if !renewedLease.After(initialLease) {
		t.Fatalf("lease was not extended: initial=%v renewed=%v", initialLease, renewedLease)
	}
	if claimedMidPush != 0 {
		t.Fatalf("task was double-claimed mid-push (%d); lease renewal did not extend lease", claimedMidPush)
	}
	// After DrainChangesets finishes, renewer must be stopped and lease cleared.
	got, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.Id)
	if err != nil || got.Pending() || !got.LeaseUntil.IsZero() {
		t.Fatalf("after push completion: got=%+v, err=%v", got, err)
	}
}

func TestRunnerChangesetMirrorReNudgesOnConcurrentEnqueueAndFullBatch(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/payment/a.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/payment/a.go"})
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://127.0.0.1/acme/payment.git",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "sha256:base1",
		Title:          "rapid modify",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, cs.Id, ps1.Id, storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}

	nudged := 0
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		AllowPrivateTargets: true,
		// Events intentionally nil so only finishOK's pending check can nudge.
		Nudge: func() { nudged++ },
	}
	var ps2ID string
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, _, _ string, _ Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			if spec.PatchsetID == ps1.Id && ps2ID == "" {
				ps2, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
					BaseCommitId: "sha256:base1",
					Author:       "user_alice",
					ChangedPaths: []string{"/acme/payment/a.go"},
					FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b2", ContentHash: "sha256:h2", Mode: 0o100644}},
				})
				if err != nil {
					return nil, err
				}
				ps2ID = ps2.Id
				if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, cs.Id, ps2.Id, storage.GitMirrorChangesetActionPush); err != nil {
					return nil, err
				}
			}
			return &ChangesetPushResult{GitSHA: "sha-" + spec.PatchsetID, Ref: spec.Ref}, nil
		},
	})

	// First drain pushes ps1 while ps2 is concurrently enqueued -> must Nudge!
	r.DrainChangesets(ctx)
	if nudged != 1 {
		t.Fatalf("nudged after concurrent re-enqueue = %d, want 1", nudged)
	}
	// Second drain pushes ps2 and clears Pending().
	r.DrainChangesets(ctx)
	got, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.Id)
	if err != nil || got.Pending() || got.LastPatchsetID != ps2ID {
		t.Fatalf("after second drain: got=%+v, err=%v", got, err)
	}

	// Full batch (>= mirrorClaimBatch) must also Nudge so remaining tasks drain
	// immediately instead of waiting for the fallback poll interval.
	nudged = 0
	for i := 0; i < mirrorClaimBatch+1; i++ {
		item, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			BaseCommitId:   "sha256:base1",
			Title:          "batch item",
		})
		if err != nil {
			t.Fatal(err)
		}
		p, err := mem.Changesets.AddPatchset(ctx, item.Id, "", &corev1.Patchset{
			BaseCommitId: "sha256:base1",
			Author:       "user_alice",
			ChangedPaths: []string{"/acme/payment/a.go"},
			FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, item.Id, p.Id, storage.GitMirrorChangesetActionPush); err != nil {
			t.Fatal(err)
		}
	}
	r.DrainChangesets(ctx)
	if nudged == 0 {
		t.Fatal("expected Nudge when DrainChangesets hit mirrorClaimBatch limit")
	}
}

func TestRunnerChangesetMirrorCoversNarrowAndUmbrellaSlices(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sliceParent := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "src"}, []string{"/acme/src"}, "public")
	sliceNarrow := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "cli"}, []string{"/acme/src/cli"}, "public")
	_ = mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "home"}, []string{"/acme"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/src/cli/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/src/cli/main.go"})

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            sliceParent.Id,
		URL:                "https://127.0.0.1/acme/src.git",
		Branch:             "main",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "ci/cs-",
		CreatedBy:          "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          sliceNarrow.Id,
		URL:              "https://127.0.0.1/acme/cli.git",
		Branch:           "main",
		MirrorChangesets: false,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, sliceParent.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})
	_ = mem.GitMirrors.FinishGitMirror(ctx, sliceNarrow.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})

	// Create a changeset in the narrow cli slice (which has MirrorChangesets=false)
	// touching /acme/src/cli/main.go (covered by sliceParent which has MirrorChangesets=true).
	csNarrow, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "cli"},
		BaseCommitId:   "sha256:base1",
		Title:          "Edit CLI in narrow slice",
	})
	if err != nil {
		t.Fatal(err)
	}
	psNarrow, err := mem.Changesets.AddPatchset(ctx, csNarrow.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/src/cli/main.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/src/cli/main.go", BlobId: "b1", ContentHash: "sha256:h2", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var pushedSlices []string
	var deletedSlices []string
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, account, slice string, _ Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			pushedSlices = append(pushedSlices, account+"/"+slice)
			return &ChangesetPushResult{GitSHA: "cafebabe1234", Ref: spec.Ref, Subdir: "acme/src"}, nil
		},
		Delete: func(_ context.Context, account, slice string, _ Target, _ string) error {
			deletedSlices = append(deletedSlices, account+"/"+slice)
			return nil
		},
	})

	r.FanOut(ctx, storage.Event{
		Kind:         storage.EventChangesetUpdated,
		SliceID:      sliceNarrow.Id,
		ChangesetID:  csNarrow.Id,
		PatchsetID:   psNarrow.Id,
		ChangedPaths: []string{"/acme/src/cli/main.go"},
	})
	r.Drain(ctx)

	if len(pushedSlices) != 1 || pushedSlices[0] != "acme/src" {
		t.Fatalf("pushedSlices = %+v, want [acme/src]", pushedSlices)
	}
	evts, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil || len(evts) != 1 || evts[0].Kind != storage.EventChangesetMirrored || evts[0].SliceID != sliceParent.Id {
		t.Fatalf("events = %+v (err=%v), want 1 changeset.mirrored for parent slice", evts, err)
	}

	// Abandoning the narrow changeset deletes the draft ref on the covering parent mirror.
	r.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetAbandoned,
		SliceID:     sliceNarrow.Id,
		ChangesetID: csNarrow.Id,
	})
	r.Drain(ctx)
	if len(deletedSlices) != 1 || deletedSlices[0] != "acme/src" {
		t.Fatalf("deletedSlices = %+v, want [acme/src]", deletedSlices)
	}
}

func TestChangesetMirrorPrivateUmbrellaScopedKeyMirrorsCoveringPublicSlice(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sliceHome := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "home"}, []string{"/acme"}, "private")
	slicePublic := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "src"}, []string{"/acme/src"}, "public")
	ctx := context.Background()
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "MIRROR_TOK", "tok_123", []string{"/acme/src"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/src/cli/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/src/cli/main.go"})
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slicePublic.Id,
		Account:          "acme",
		Slice:            "src",
		URL:              "https://127.0.0.1/acme/src.git",
		Branch:           "main",
		TokenSecret:      "MIRROR_TOK",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slicePublic.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
		BaseCommitId:   "sha256:base1",
		Title:          "Loop automation edit spanning home and public src",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/loops/report.md", "/acme/src/cli/main.go"},
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/loops/report.md", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644},
			{Op: "upsert", Path: "/acme/src/cli/main.go", BlobId: "b2", ContentHash: "sha256:h2", Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var pushedSlices []string
	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	r.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, account, slice string, _ Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			pushedSlices = append(pushedSlices, account+"/"+slice)
			return &ChangesetPushResult{GitSHA: "deadbeef1234", Ref: spec.Ref, Subdir: "acme/src"}, nil
		},
	})

	// Simulate an ephemeral agent API key scoped only to acme/home being present
	// on ctx (e.g., if FanOut were called from a request context).
	homeScopedCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_agent_home_only",
		HasSliceScope: true,
		SliceIDs:      []string{sliceHome.Id},
		MaxRole:       "writer",
	})
	r.FanOut(homeScopedCtx, storage.Event{
		Kind:           storage.EventChangesetUpdated,
		SliceID:        sliceHome.Id,
		ChangesetID:    cs.Id,
		PatchsetID:     ps.Id,
		ActorSubjectID: "user_alice",
		ChangedPaths:   []string{"/acme/loops/report.md", "/acme/src/cli/main.go"},
	})
	r.Drain(ctx)

	if len(pushedSlices) != 1 || pushedSlices[0] != "acme/src" {
		t.Fatalf("pushedSlices = %+v, want [acme/src]", pushedSlices)
	}
	evts, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil || len(evts) != 1 || evts[0].Kind != storage.EventChangesetMirrored || evts[0].SliceID != slicePublic.Id {
		t.Fatalf("events = %+v (err=%v), want 1 changeset.mirrored for public covering slice", evts, err)
	}
}
