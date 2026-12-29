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
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/storage"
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

func TestSetSliceGitMirrorFollowSeedsFromGitImport(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	alice := subjectCtx("user_alice")

	tmp := t.TempDir()
	remote := filepath.Join(tmp, "origin.git")
	work := filepath.Join(tmp, "work")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitForFollowTest(t, tmp, "clone", remote, work)
	runGitForFollowTest(t, work, "checkout", "-B", "main")

	writeAndCommit := func(name, content, msg string) string {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitForFollowTest(t, work, "add", name)
		runGitForFollowTest(t, work, "commit", "-m", msg)
		return runGitForFollowTest(t, work, "rev-parse", "HEAD")
	}
	c1 := writeAndCommit("a.txt", "one\n", "commit one")
	c2 := writeAndCommit("b.txt", "two\n", "commit two")
	c3 := writeAndCommit("c.txt", "three\n", "commit three")
	runGitForFollowTest(t, work, "push", "-u", "origin", "main")

	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	puller := &GitMirrorPuller{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		ObjectStore: h.Repository.ObjectStore,
		CacheRoot:   filepath.Join(tmp, "cache"),
	}
	runner.SetPuller(puller.Pull)
	h.Slice.gitMirrorRunner = runner
	h.Changeset.gitMirrorRunner = runner

	// 1. Fresh slice with no git_import history starts with empty LastPushedCommit.
	freshSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "fresh"},
		IncludedPaths: []string{"/acme/fresh"},
	})
	if err != nil {
		t.Fatalf("CreateSlice fresh: %v", err)
	}
	freshMirror, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  freshSlice.GetRef(),
		Url:    remote,
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	})
	if err != nil {
		t.Fatalf("SetSliceGitMirror fresh: %v", err)
	}
	if freshMirror.GetLastPushedCommit() != "" || freshMirror.GetLastPushedNativeCommit() != "" {
		t.Fatalf("fresh slice should not seed LastPushedCommit, got %+v", freshMirror)
	}
	if _, err := h.Slice.DeleteSliceGitMirror(alice, &corev1.DeleteSliceGitMirrorRequest{Slice: freshSlice.GetRef()}); err != nil {
		t.Fatal(err)
	}

	// 2. Simulate `gs import` of c1..c3 into /acme/payment via PublishGitImportBatch.
	paymentSlice, err := mem.Slices.Resolve(ctx, paymentRef)
	if err != nil {
		t.Fatal(err)
	}
	upload := func(content string) *corev1.UploadBlobResponse {
		b := []byte(content)
		up, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
			Slice:       paymentRef,
			Data:        b,
			ContentHash: objectid.RawContentHash(b),
		})
		if err != nil {
			t.Fatal(err)
		}
		return up
	}
	upA, upB, upC := upload("one\n"), upload("two\n"), upload("three\n")
	impRec, err := mem.Repository.GetOrCreateGitImport(ctx, "user_alice", remote, "/acme/payment", paymentRef, paymentSlice.GetId(), storage.DefaultTargetRef, "deep", 3)
	if err != nil {
		t.Fatal(err)
	}
	published, err := mem.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  impRec.ID,
		SubjectID: "user_alice",
		SliceID:   paymentSlice.GetId(),
		TargetRef: storage.DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{
			{
				GitCommitID:  c1,
				Position:     1,
				Title:        "commit one",
				ChangedPaths: []string{"/acme/payment/a.txt"},
				FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/a.txt", BlobId: upA.GetBlobId(), ContentHash: upA.GetContentHash(), Mode: 0o100644}},
			},
			{
				GitCommitID:  c2,
				Position:     2,
				Title:        "commit two",
				ChangedPaths: []string{"/acme/payment/b.txt"},
				FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/b.txt", BlobId: upB.GetBlobId(), ContentHash: upB.GetContentHash(), Mode: 0o100644}},
			},
			{
				GitCommitID:  c3,
				Position:     3,
				Title:        "commit three",
				ChangedPaths: []string{"/acme/payment/c.txt"},
				FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/c.txt", BlobId: upC.GetBlobId(), ContentHash: upC.GetContentHash(), Mode: 0o100644}},
			},
		},
	})
	if err != nil {
		t.Fatalf("PublishGitImportBatch: %v", err)
	}
	nativeC3 := published[len(published)-1].NativeCommitID

	// Configure follow mirror on paymentRef: LastPushedCommit must auto-seed to c3!
	mirrorCfg, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  paymentRef,
		Url:    remote,
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	})
	if err != nil {
		t.Fatalf("SetSliceGitMirror follow: %v", err)
	}
	if mirrorCfg.GetLastPushedCommit() != c3 || mirrorCfg.GetLastPushedNativeCommit() != nativeC3 {
		t.Fatalf("seeded mirror = (commit=%q, native=%q), want (%q, %q)",
			mirrorCfg.GetLastPushedCommit(), mirrorCfg.GetLastPushedNativeCommit(), c3, nativeC3)
	}

	// Push 2 new commits (c4, c5) and drain against a cold work dir: must ingest
	// incrementally commit-by-commit rather than a SnapshotOnly squash!
	c4 := writeAndCommit("d.txt", "four\n", "commit four")
	c5 := writeAndCommit("e.txt", "five\n", "commit five")
	runGitForFollowTest(t, work, "push", "origin", "main")

	runner.Drain(ctx)
	afterDrain, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if afterDrain.GetLastError() != "" || afterDrain.GetLastPushedCommit() != c5 {
		t.Fatalf("after seeded follow drain: %+v", afterDrain)
	}

	// Verify both c4 and c5 were ingested as separate native commits in history.
	page, err := mem.Repository.ListCommitPageByPathPrefixes(ctx, storage.DefaultTargetRef, []string{"/acme/payment"}, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	commitIDs := make([]string, 0, len(page.Commits))
	for _, c := range page.Commits {
		commitIDs = append(commitIDs, c.GetId())
	}
	impByNative, err := mem.Repository.GitImportsForCommits(ctx, commitIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Commits) < 2 {
		t.Fatalf("expected at least 2 commits in history, got %d", len(page.Commits))
	}
	if got := impByNative[page.Commits[0].GetId()].GitCommitID; got != c5 {
		t.Fatalf("HEAD commit git_import SHA = %q, want %q", got, c5)
	}
	if got := impByNative[page.Commits[1].GetId()].GitCommitID; got != c4 {
		t.Fatalf("HEAD~1 commit git_import SHA = %q, want %q (expected incremental commits, not snapshot squash)", got, c4)
	}

	// Updating mirror settings on the same URL/branch preserves LastPushedCommit.
	updated, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:               paymentRef,
		Url:                 remote,
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		PollIntervalSeconds: 45,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetLastPushedCommit() != c5 {
		t.Fatalf("updating same mirror lost LastPushedCommit: got %q, want %q", updated.GetLastPushedCommit(), c5)
	}

	// 3. Remote HTTPS URL normalization seeds on matching URL (with/without .git)
	// and does NOT seed when pointing to a different remote repository.
	remoteSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "okou"},
		IncludedPaths: []string{"/acme/okou"},
	})
	if err != nil {
		t.Fatal(err)
	}
	upOkou, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Slice:       remoteSlice.GetRef(),
		Data:        []byte("okou\n"),
		ContentHash: objectid.RawContentHash([]byte("okou\n")),
	})
	if err != nil {
		t.Fatal(err)
	}
	okouImp, err := mem.Repository.GetOrCreateGitImport(ctx, "user_alice", "https://github.com/okou-ai/okou", "/acme/okou", remoteSlice.GetRef(), remoteSlice.GetId(), storage.DefaultTargetRef, "deep", 1)
	if err != nil {
		t.Fatal(err)
	}
	okouPub, err := mem.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  okouImp.ID,
		SubjectID: "user_alice",
		SliceID:   remoteSlice.GetId(),
		TargetRef: storage.DefaultTargetRef,
		Commits: []storage.GitImportCommitSpec{{
			GitCommitID:  "1111111111111111111111111111111111111111",
			Position:     1,
			Title:        "initial okou import",
			ChangedPaths: []string{"/acme/okou/README.md"},
			FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/okou/README.md", BlobId: upOkou.GetBlobId(), ContentHash: upOkou.GetContentHash(), Mode: 0o100644}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Different remote repo URL must NOT seed okou's commit SHA.
	otherMirror, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  remoteSlice.GetRef(),
		Url:    "https://github.com/okou-ai/unrelated.git",
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if otherMirror.GetLastPushedCommit() != "" {
		t.Fatalf("unrelated remote URL unexpectedly seeded commit %q", otherMirror.GetLastPushedCommit())
	}

	// Matching remote repo URL (with .git suffix & different case) DOES seed!
	okouMirror, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  remoteSlice.GetRef(),
		Url:    "https://GitHub.com/okou-ai/okou.git",
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if okouMirror.GetLastPushedCommit() != "1111111111111111111111111111111111111111" ||
		okouMirror.GetLastPushedNativeCommit() != okouPub[0].NativeCommitID {
		t.Fatalf("normalized remote URL failed to seed: %+v", okouMirror)
	}
}

func TestGitMirrorFollowerSnapshotPreservesGitsliceFolder(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	alice := subjectCtx("user_alice")

	// Seed Gitslice slice with root & nested .gitslice/** files plus a stale
	// non-.gitslice file before configuring the follow mirror.
	rootCfg := "version: 2\n"
	nestedAuto := "version: 2\non: [manual]\nruns_on: pool\nbash:\n  container:\n    image: alpine\n  run: bash scripts/codeintel.sh\n"
	scriptBody := "#!/usr/bin/env bash\necho ok\n"
	commitSliceFile(t, alice, h, mem, paymentRef, "/acme/payment/.gitslice/config.yaml", rootCfg)
	commitSliceFile(t, alice, h, mem, paymentRef, "/acme/payment/turbo/.gitslice/workflows/codeintel.yaml", nestedAuto)
	commitSliceFile(t, alice, h, mem, paymentRef, "/acme/payment/turbo/.gitslice/scripts/codeintel.sh", scriptBody)
	commitSliceFile(t, alice, h, mem, paymentRef, "/acme/payment/stale.txt", "should be removed\n")

	// Prepare a local bare Git remote without any .gitslice/ files.
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "origin.git")
	work := filepath.Join(tmp, "work")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitForFollowTest(t, tmp, "clone", remote, work)
	runGitForFollowTest(t, work, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# Upstream\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "initial upstream commit")
	c1 := runGitForFollowTest(t, work, "rev-parse", "HEAD")
	runGitForFollowTest(t, work, "push", "-u", "origin", "main")

	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	puller := &GitMirrorPuller{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		ObjectStore: h.Repository.ObjectStore,
		CacheRoot:   filepath.Join(tmp, "cache"),
	}
	runner.SetPuller(puller.Pull)
	h.Slice.gitMirrorRunner = runner
	h.Changeset.gitMirrorRunner = runner

	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  paymentRef,
		Url:    remote,
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	}); err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}

	// 1. Initial follow sync (SnapshotOnly): imports README.md, deletes stale.txt,
	// and preserves all root and nested .gitslice/** files.
	runner.Drain(ctx)
	st1, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if st1.GetLastError() != "" || st1.GetLastPushedCommit() != c1 {
		t.Fatalf("after initial follow sync: %+v", st1)
	}
	assertFile := func(commitID, path, want string) {
		t.Helper()
		resp, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: commitID, Path: path})
		if err != nil {
			t.Fatalf("ReadFile(%s) failed: %v", path, err)
		}
		if string(resp.GetData()) != want {
			t.Fatalf("ReadFile(%s) = %q, want %q", path, string(resp.GetData()), want)
		}
	}
	assertMissing := func(commitID, path string) {
		t.Helper()
		if _, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{CommitId: commitID, Path: path}); err == nil {
			t.Fatalf("expected %s to be deleted", path)
		}
	}

	commit1 := st1.GetLastPushedNativeCommit()
	assertFile(commit1, "/acme/payment/README.md", "# Upstream\n")
	assertFile(commit1, "/acme/payment/.gitslice/config.yaml", rootCfg)
	assertFile(commit1, "/acme/payment/turbo/.gitslice/workflows/codeintel.yaml", nestedAuto)
	assertFile(commit1, "/acme/payment/turbo/.gitslice/scripts/codeintel.sh", scriptBody)
	assertMissing(commit1, "/acme/payment/stale.txt")

	// 2. Re-running buildSnapshotCommitSpec against the same Git commit must see
	// noChanges == true even though Gitslice holds extra .gitslice/** files.
	paymentSlice, err := mem.Slices.Resolve(ctx, paymentRef)
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(puller.CacheRoot, ".followers", "acme", "payment.git")
	subCache := filepath.Join(puller.CacheRoot, ".followers", "acme", "payment.submodules")
	_, _, noChanges, err := puller.buildSnapshotCommitSpec(
		ctx,
		paymentSlice,
		workDir,
		subCache,
		"/acme/payment",
		gitmirror.Target{URL: remote, Branch: "main", AllowLocal: true},
		c1,
		nil,
	)
	if err != nil {
		t.Fatalf("buildSnapshotCommitSpec no-op check: %v", err)
	}
	if !noChanges {
		t.Fatal("expected noChanges=true when Git tree matches and only extra .gitslice/** files exist")
	}

	// 3. Force-push rewrite on remote (including an upstream-tracked .gitslice/
	// file): resets normal files, imports upstream's .gitslice/upstream.yaml,
	// and preserves all Gitslice-only .gitslice/** files.
	runGitForFollowTest(t, work, "checkout", "--orphan", "rewrite")
	runGitForFollowTest(t, work, "rm", "-rf", ".")
	if err := os.WriteFile(filepath.Join(work, "reborn.txt"), []byte("reborn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".gitslice", "upstream.yaml"), []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "force-push rewrite")
	cForced := runGitForFollowTest(t, work, "rev-parse", "HEAD")
	runGitForFollowTest(t, work, "push", "--force", "origin", "rewrite:main")

	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	runner.Drain(ctx)
	st2, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if st2.GetLastError() != "" || st2.GetLastPushedCommit() != cForced {
		t.Fatalf("after force-push follow sync: %+v", st2)
	}

	commit2 := st2.GetLastPushedNativeCommit()
	assertFile(commit2, "/acme/payment/reborn.txt", "reborn\n")
	assertFile(commit2, "/acme/payment/.gitslice/upstream.yaml", "version: 1\n")
	assertFile(commit2, "/acme/payment/.gitslice/config.yaml", rootCfg)
	assertFile(commit2, "/acme/payment/turbo/.gitslice/workflows/codeintel.yaml", nestedAuto)
	assertFile(commit2, "/acme/payment/turbo/.gitslice/scripts/codeintel.sh", scriptBody)
	assertMissing(commit2, "/acme/payment/README.md")
}

func TestGitMirrorFollowerAllowsGitsliceOnlySubmit(t *testing.T) {
	ctx := context.Background()
	mem, h := newSliceMemberHandlers(t)
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	alice := subjectCtx("user_alice")

	tmp := t.TempDir()
	remote := filepath.Join(tmp, "origin.git")
	work := filepath.Join(tmp, "work")
	runGitForFollowTest(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitForFollowTest(t, tmp, "clone", remote, work)
	runGitForFollowTest(t, work, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# Followed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForFollowTest(t, work, "add", ".")
	runGitForFollowTest(t, work, "commit", "-m", "initial")
	runGitForFollowTest(t, work, "push", "-u", "origin", "main")

	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	puller := &GitMirrorPuller{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		ObjectStore: h.Repository.ObjectStore,
		CacheRoot:   filepath.Join(tmp, "cache"),
	}
	runner.SetPuller(puller.Pull)
	h.Slice.gitMirrorRunner = runner
	h.Changeset.gitMirrorRunner = runner

	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:  paymentRef,
		Url:    remote,
		Branch: "main",
		Mode:   storage.GitMirrorModeFollow,
	}); err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}
	runner.Drain(ctx)

	upload := func(sliceRef *corev1.SliceRef, content string) *corev1.UploadBlobResponse {
		t.Helper()
		b := []byte(content)
		up, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
			Slice:       sliceRef,
			Data:        b,
			ContentHash: objectid.RawContentHash(b),
		})
		if err != nil {
			t.Fatalf("UploadBlob: %v", err)
		}
		return up
	}

	makeDraft := func(sliceRef *corev1.SliceRef, title string, edits []*corev1.FileEdit) *corev1.Changeset {
		t.Helper()
		refResp, err := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
			AuthoringSlice: sliceRef,
			BaseCommitId:   refResp.GetCommitId(),
			Title:          title,
		})
		if err != nil {
			t.Fatalf("CreateChangeset(%s): %v", title, err)
		}
		if len(edits) > 0 {
			if _, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
				ChangesetId:  cs.GetId(),
				BaseCommitId: refResp.GetCommitId(),
				FileEdits:    edits,
			}); err != nil {
				t.Fatalf("UpdateChangeset(%s): %v", title, err)
			}
		}
		return cs
	}

	// 1. Changeset touching ONLY root & nested .gitslice/** files submits cleanly.
	cfgYAML := "version: 2\n"
	autoYAML := "version: 2\non: [manual]\nruns_on: pool\nbash:\n  container:\n    image: alpine\n  run: echo ok\n"
	upCfg := upload(paymentRef, cfgYAML)
	upAuto := upload(paymentRef, autoYAML)
	gitsliceOnly := makeDraft(paymentRef, "Configure .gitslice workflows", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/payment/.gitslice/config.yaml", BlobId: upCfg.GetBlobId(), ContentHash: upCfg.GetContentHash(), Mode: 0o100644},
		{Op: "upsert", Path: "/acme/payment/turbo/.gitslice/workflows/codeintel.yaml", BlobId: upAuto.GetBlobId(), ContentHash: upAuto.GetContentHash(), Mode: 0o100644},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: gitsliceOnly.GetId()}); err != nil {
		t.Fatalf("expected .gitslice-only changeset to submit on follower slice, got: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatal(err)
	}
	headAfter, err := h.Repository.GetRef(alice, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatal(err)
	}
	gotAuto, err := h.Repository.ReadFile(alice, &corev1.ReadFileRequest{
		CommitId: headAfter.GetCommitId(),
		Path:     "/acme/payment/turbo/.gitslice/workflows/codeintel.yaml",
	})
	if err != nil || string(gotAuto.GetData()) != autoYAML {
		t.Fatalf("ReadFile after .gitslice-only submit = (%q, %v)", string(gotAuto.GetData()), err)
	}

	// 2. Mixed changeset (.gitslice/** + regular file) is STILL blocked.
	upCode := upload(paymentRef, "package payment\n")
	mixed := makeDraft(paymentRef, "Mixed .gitslice and code change", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/payment/.gitslice/config.yaml", BlobId: upCfg.GetBlobId(), ContentHash: upCfg.GetContentHash(), Mode: 0o100644},
		{Op: "upsert", Path: "/acme/payment/app.go", BlobId: upCode.GetBlobId(), ContentHash: upCode.GetContentHash(), Mode: 0o100644},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: mixed.GetId()}); err == nil {
		t.Fatal("expected mixed .gitslice + regular file submit to be blocked on follower slice")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "mixed changeset blocked")
	}

	// 3. Renaming a regular file into .gitslice/** is STILL blocked because OldPath is outside .gitslice/.
	moveCS := makeDraft(paymentRef, "Rename README into .gitslice", []*corev1.FileEdit{
		{Op: "rename", OldPath: "/acme/payment/README.md", Path: "/acme/payment/.gitslice/readme.md"},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: moveCS.GetId()}); err == nil {
		t.Fatal("expected move from non-.gitslice path into .gitslice to be blocked on follower slice")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "move from regular file blocked")
	}

	// 4. Empty changeset is NOT exempt from the follower submit guard.
	emptyCS := makeDraft(paymentRef, "Empty draft", nil)
	if err := h.Changeset.requireNotFollowerProtected(ctx, emptyCS); err == nil {
		t.Fatal("expected empty changeset on follower slice to remain blocked by requireNotFollowerProtected")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "empty changeset blocked")
	}

	// 5. Overlapping slice touching ONLY /acme/payment/.gitslice/** succeeds.
	overlapSlice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "overlap-gitslice"},
		IncludedPaths: []string{"/acme/payment"},
	})
	if err != nil {
		t.Fatal(err)
	}
	upOverlap := upload(overlapSlice.GetRef(), "version: 2\n# updated via overlap\n")
	overlapGitslice := makeDraft(overlapSlice.GetRef(), "Update .gitslice via overlapping slice", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/payment/.gitslice/config.yaml", BlobId: upOverlap.GetBlobId(), ContentHash: upOverlap.GetContentHash(), Mode: 0o100644},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: overlapGitslice.GetId()}); err != nil {
		t.Fatalf("expected overlapping .gitslice-only submit to succeed, got: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatal(err)
	}

	// 6. Follower slice with OpenPullRequests enabled also allows .gitslice/**-only direct submits.
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "GITHUB_TOKEN",
		Value:   "ghp_test",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice:            paymentRef,
		Url:              "https://github.com/acme/payment.git",
		Branch:           "main",
		Mode:             storage.GitMirrorModeFollow,
		TokenSecret:      "GITHUB_TOKEN",
		MirrorChangesets: true,
		OpenPullRequests: true,
	}); err != nil {
		t.Fatalf("SetSliceGitMirror open_pull_requests: %v", err)
	}
	upOpenPRCfg := upload(paymentRef, "version: 2\n# open_prs follower\n")
	openPRGitslice := makeDraft(paymentRef, "Update .gitslice on open_prs follower", []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/payment/.gitslice/config.yaml", BlobId: upOpenPRCfg.GetBlobId(), ContentHash: upOpenPRCfg.GetContentHash(), Mode: 0o100644},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: openPRGitslice.GetId()}); err != nil {
		t.Fatalf("expected .gitslice-only submit on open_pull_requests follower slice to succeed, got: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatal(err)
	}
}
