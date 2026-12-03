package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func runGitForFollowTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Alice",
		"GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=Alice",
		"GIT_COMMITTER_EMAIL=alice@example.com",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func signFollowWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestGitMirrorFollowerEndToEndSubmitGuardAndPromote(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }

	alice := subjectCtx("user_alice")

	// Prepare a local bare Git remote with an initial commit.
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "origin.git")
	work := filepath.Join(tmp, "work")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitForFollowTest(t, tmp, "clone", remote, work)
	runGitForFollowTest(t, work, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# Followed App\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "drop.txt"), []byte("to be deleted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "initial commit from github")
	c1 := runGitForFollowTest(t, work, "rev-parse", "HEAD")
	runGitForFollowTest(t, work, "push", "-u", "origin", "main")

	// Wire runner + real GitMirrorPuller onto handlers (including changesetCore for submit guard).
	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	puller := &GitMirrorPuller{
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		ObjectStore: h.Repository.ObjectStore,
		CacheRoot:   filepath.Join(tmp, "cache"),
	}
	runner.SetPuller(puller.Pull)
	runner.SetPusher(func(context.Context, string, string, gitmirror.Target) (*gitmirror.PushResult, error) {
		return &gitmirror.PushResult{Head: c1, NativeCommitID: "promoted"}, nil
	}, nil)
	h.Slice.gitMirrorRunner = runner
	h.Changeset.gitMirrorRunner = runner

	// Create webhook secret on /acme/payment.
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "GITHUB_WEBHOOK_SECRET",
		Value:   "whsec_supersecret",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Validation checks: bad mode and bad poll interval rejected.
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice: paymentRef, Url: remote, Mode: "two-way",
	}); err == nil {
		t.Fatal("expected error for invalid mode")
	} else {
		wantCode(t, err, codes.InvalidArgument, "invalid mode")
	}
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice: paymentRef, Url: remote, Mode: "follow", PollIntervalSeconds: 2,
	}); err == nil {
		t.Fatal("expected error for too-short poll interval")
	} else {
		wantCode(t, err, codes.InvalidArgument, "short poll interval")
	}

	// Configure follower mode with webhook secret + draft changeset mirroring.
	cfg, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:               paymentRef,
		Url:                 remote,
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		WebhookSecret:       "GITHUB_WEBHOOK_SECRET",
		PollIntervalSeconds: 30,
		MirrorChangesets:    true,
	})
	if err != nil {
		t.Fatalf("SetSliceGitMirror follow: %v", err)
	}
	if cfg.GetMode() != "follow" || cfg.GetWebhookPath() != "/git/webhooks/github/acme/payment" || cfg.GetPollIntervalSeconds() != 30 {
		t.Fatalf("unexpected follow mirror proto: %+v", cfg)
	}

	// Initial Drain ingests c1 from remote into /acme/payment/*.
	runner.Drain(ctx)
	statusAfter1, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if statusAfter1.GetLastError() != "" || statusAfter1.GetLastPushedCommit() != c1 || statusAfter1.GetPending() {
		t.Fatalf("after initial follow sync: %+v", statusAfter1)
	}
	readmeResp, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: statusAfter1.GetLastPushedNativeCommit(),
		Path:     "/acme/payment/README.md",
	})
	if err != nil || string(readmeResp.GetData()) != "# Followed App\n" {
		t.Fatalf("ReadFile README.md = (%q, %v)", string(readmeResp.GetData()), err)
	}

	// Push 2 more commits to remote (modify README.md, add app.go, delete drop.txt).
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# Followed App v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "add app.go and update readme")
	if err := os.Remove(filepath.Join(work, "drop.txt")); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", "-A")
	runGitForFollowTest(t, work, "commit", "-m", "remove drop.txt")
	c3 := runGitForFollowTest(t, work, "rev-parse", "HEAD")
	runGitForFollowTest(t, work, "push", "origin", "main")

	// Deliver GitHub push webhook -> immediately queues & Drain ingests both commits incrementally!
	body := []byte(`{"ref":"refs/heads/main"}`)
	outcome, err := runner.HandleGitHubWebhook(ctx, "acme", "payment", "push", signFollowWebhook("whsec_supersecret", body), body)
	if err != nil || outcome.Action != "queued" {
		t.Fatalf("HandleGitHubWebhook = (%+v, %v)", outcome, err)
	}
	runner.Drain(ctx)

	statusAfter3, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if statusAfter3.GetLastError() != "" || statusAfter3.GetLastPushedCommit() != c3 {
		t.Fatalf("after webhook sync: %+v", statusAfter3)
	}
	appResp, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: statusAfter3.GetLastPushedNativeCommit(),
		Path:     "/acme/payment/app.go",
	})
	if err != nil || string(appResp.GetData()) != "package app\n" {
		t.Fatalf("ReadFile app.go = (%q, %v)", string(appResp.GetData()), err)
	}
	if _, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: statusAfter3.GetLastPushedNativeCommit(),
		Path:     "/acme/payment/drop.txt",
	}); err == nil {
		t.Fatal("expected drop.txt to be deleted after follow sync")
	}

	// Submit guard: creating a draft changeset succeeds, but direct SubmitChangeset is BLOCKED!
	draftData := []byte("package app // draft\n")
	up, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Slice:       paymentRef,
		Data:        draftData,
		ContentHash: objectid.RawContentHash(draftData),
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	refResp, err := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   refResp.GetCommitId(),
		Title:          "Draft PR changeset",
	})
	if err != nil {
		t.Fatalf("CreateChangeset on follower slice should succeed: %v", err)
	}
	if _, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: refResp.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      up.GetBlobId(),
			ContentHash: up.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("UpdateChangeset on follower slice should succeed: %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cs.GetId()}); err == nil {
		t.Fatal("expected SubmitChangeset to be blocked on follower slice")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "submit blocked in follow mode")
		if !strings.Contains(err.Error(), "Git follower mode") {
			t.Fatalf("unexpected error message: %v", err)
		}
	}

	// Overlapping second slice touching /acme/payment is ALSO blocked from submitting onto main.
	overlapSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "overlap"},
		IncludedPaths: []string{"/acme/payment"},
	})
	if err != nil {
		t.Fatalf("CreateSlice overlap: %v", err)
	}
	overlapCS, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: overlapSlice.GetRef(),
		BaseCommitId:   refResp.GetCommitId(),
		Title:          "Bypass attempt via overlapping slice",
	})
	if err != nil {
		t.Fatal(err)
	}
	overlapUp, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Slice:       overlapSlice.GetRef(),
		Data:        draftData,
		ContentHash: objectid.RawContentHash(draftData),
	})
	if err != nil {
		t.Fatalf("UploadBlob overlap: %v", err)
	}
	if _, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  overlapCS.GetId(),
		BaseCommitId: refResp.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      overlapUp.GetBlobId(),
			ContentHash: overlapUp.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: overlapCS.GetId()}); err == nil {
		t.Fatal("expected overlapping slice submit into follower path to be blocked")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "overlapping submit blocked")
	}

	// Force-push recovery: rewrite remote main -> sync recovers cleanly via snapshot diff.
	runGitForFollowTest(t, work, "checkout", "--orphan", "rewrite")
	runGitForFollowTest(t, work, "rm", "-rf", ".")
	if err := os.WriteFile(filepath.Join(work, "reborn.txt"), []byte("fresh start\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "force-pushed reset")
	cForced := runGitForFollowTest(t, work, "rev-parse", "HEAD")
	runGitForFollowTest(t, work, "push", "--force", "origin", "rewrite:main")

	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	runner.Drain(ctx)
	statusAfterForce, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	rebornResp, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: statusAfterForce.GetLastPushedNativeCommit(),
		Path:     "/acme/payment/reborn.txt",
	})
	if err != nil || string(rebornResp.GetData()) != "fresh start\n" {
		t.Fatalf("reborn.txt after force-push = (%q, %v)", string(rebornResp.GetData()), err)
	}
	if _, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: statusAfterForce.GetLastPushedNativeCommit(),
		Path:     "/acme/payment/app.go",
	}); err == nil {
		t.Fatal("expected old app.go removed after force-push snapshot reset")
	}

	// Promote follow -> push: LastPushedCommit is preserved and direct SubmitChangeset is now allowed!
	promoted, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  paymentRef,
		Url:    remote,
		Branch: "main",
		Mode:   storage.GitMirrorModePush,
	})
	if err != nil {
		t.Fatalf("promote to push mode: %v", err)
	}
	if promoted.GetMode() != "push" || promoted.GetLastPushedCommit() != cForced {
		t.Fatalf("promoted mirror should preserve synced commit %s, got %+v", cForced, promoted)
	}

	// Now create & submit a changeset on /acme/payment -> succeeds!
	refAfterPromote, err := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	cs2, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   refAfterPromote.GetCommitId(),
		Title:          "First native landing after promotion",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs2.GetId(),
		BaseCommitId: refAfterPromote.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      up.GetBlobId(),
			ContentHash: up.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: cs2.GetId()}); err != nil {
		t.Fatalf("SubmitChangeset after promoting to push mode failed: %v", err)
	}
}
