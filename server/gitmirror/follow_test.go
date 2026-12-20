package gitmirror

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func runGitCmd(t *testing.T, dir string, args ...string) string {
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
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestFollowRepoLifecycleBatchingAndForceReset(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	work := filepath.Join(tmp, "work")
	followDir := filepath.Join(tmp, "follower.git")

	runGitCmd(t, tmp, "init", "--bare", "-b", "main", remote)
	env, redact := RemoteEnv(Target{URL: remote, Branch: "main", AllowLocal: true})

	// Empty remote returns empty RemoteHead cleanly.
	res, err := FollowRepo(ctx, FollowConfig{
		WorkDir:   followDir,
		Remote:    remote,
		Branch:    "main",
		RemoteEnv: env,
		Redact:    redact,
	})
	if err != nil {
		t.Fatalf("empty remote FollowRepo: %v", err)
	}
	if res.RemoteHead != "" || res.UpToDate || res.SnapshotOnly {
		t.Fatalf("empty remote result = %+v", res)
	}

	// Create commit 1 on remote main.
	runGitCmd(t, tmp, "clone", remote, work)
	runGitCmd(t, work, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "initial")
	c1 := runGitCmd(t, work, "rev-parse", "HEAD")
	runGitCmd(t, work, "push", "-u", "origin", "main")

	// Initial sync uses SnapshotOnly=true.
	res, err = FollowRepo(ctx, FollowConfig{
		WorkDir:   followDir,
		Remote:    remote,
		Branch:    "main",
		RemoteEnv: env,
		Redact:    redact,
	})
	if err != nil {
		t.Fatalf("initial FollowRepo: %v", err)
	}
	if !res.SnapshotOnly || res.ForceReset || res.RemoteHead != c1 {
		t.Fatalf("initial FollowRepo = %+v, want SnapshotOnly at %s", res, c1)
	}

	// Up-to-date poll returns immediately with UpToDate=true.
	res, err = FollowRepo(ctx, FollowConfig{
		WorkDir:    followDir,
		Remote:     remote,
		Branch:     "main",
		LastGitSHA: c1,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		t.Fatalf("up-to-date FollowRepo: %v", err)
	}
	if !res.UpToDate || res.RemoteHead != c1 || len(res.Commits) != 0 {
		t.Fatalf("up-to-date FollowRepo = %+v", res)
	}

	// Add commit 2 directly and commit 3 as a --no-ff merge of a feature branch.
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "commit two")
	c2 := runGitCmd(t, work, "rev-parse", "HEAD")

	runGitCmd(t, work, "checkout", "-b", "feat")
	if err := os.WriteFile(filepath.Join(work, "feat.txt"), []byte("feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "side branch commit")
	runGitCmd(t, work, "checkout", "main")
	runGitCmd(t, work, "merge", "--no-ff", "feat", "-m", "merge PR #42")
	c3 := runGitCmd(t, work, "rev-parse", "HEAD")
	runGitCmd(t, work, "push", "origin", "main")

	// With MaxCommits=1, first call returns [c2] + MoreRemaining=true, then [c3] + MoreRemaining=false
	// (skipping the side-branch commit thanks to --first-parent).
	batch1, err := FollowRepo(ctx, FollowConfig{
		WorkDir:    followDir,
		Remote:     remote,
		Branch:     "main",
		LastGitSHA: c1,
		MaxCommits: 1,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		t.Fatalf("batch1 FollowRepo: %v", err)
	}
	if batch1.SnapshotOnly || !batch1.MoreRemaining || batch1.RemoteHead != c2 || len(batch1.Commits) != 1 || batch1.Commits[0] != c2 {
		t.Fatalf("batch1 = %+v, want [%s] MoreRemaining=true", batch1, c2)
	}

	batch2, err := FollowRepo(ctx, FollowConfig{
		WorkDir:    followDir,
		Remote:     remote,
		Branch:     "main",
		LastGitSHA: c2,
		MaxCommits: 10,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		t.Fatalf("batch2 FollowRepo: %v", err)
	}
	if batch2.SnapshotOnly || batch2.MoreRemaining || batch2.RemoteHead != c3 || len(batch2.Commits) != 1 || batch2.Commits[0] != c3 {
		t.Fatalf("batch2 = %+v, want [%s] MoreRemaining=false", batch2, c3)
	}

	// Force-push rewritten history onto remote main -> SnapshotOnly=true, ForceReset=true.
	runGitCmd(t, work, "checkout", "--orphan", "rewritten")
	runGitCmd(t, work, "rm", "-rf", ".")
	if err := os.WriteFile(filepath.Join(work, "fresh.txt"), []byte("rewritten\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "force pushed history")
	forced := runGitCmd(t, work, "rev-parse", "HEAD")
	runGitCmd(t, work, "push", "--force", "origin", "rewritten:main")

	resetRes, err := FollowRepo(ctx, FollowConfig{
		WorkDir:    followDir,
		Remote:     remote,
		Branch:     "main",
		LastGitSHA: c3,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		t.Fatalf("force-reset FollowRepo: %v", err)
	}
	if !resetRes.SnapshotOnly || !resetRes.ForceReset || resetRes.RemoteHead != forced {
		t.Fatalf("force-reset result = %+v, want SnapshotOnly+ForceReset at %s", resetRes, forced)
	}
}

func TestFollowRepoColdWorkdirCatchupBeyondFallbackDepth(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	work := filepath.Join(tmp, "work")
	followDir := filepath.Join(tmp, "cold-follower.git")

	runGitCmd(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitCmd(t, tmp, "clone", remote, work)
	runGitCmd(t, work, "checkout", "-B", "main")

	// Build 80 linear commits; seed LastGitSHA at commit #5 so remote is 75
	// commits ahead (> followFallbackDepth = 50).
	const totalCommits = 80
	const seedIndex = 5
	shas := make([]string, 0, totalCommits)
	for i := 1; i <= totalCommits; i++ {
		name := fmt.Sprintf("f%03d.txt", i)
		if err := os.WriteFile(filepath.Join(work, name), []byte(fmt.Sprintf("v%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, work, "add", name)
		runGitCmd(t, work, "commit", "-m", fmt.Sprintf("commit %d", i))
		shas = append(shas, runGitCmd(t, work, "rev-parse", "HEAD"))
	}
	runGitCmd(t, work, "push", "-u", "origin", "main")

	env, redact := RemoteEnv(Target{URL: remote, Branch: "main", AllowLocal: true})
	lastSHA := shas[seedIndex-1]
	wantCommits := shas[seedIndex:]

	var gotCommits []string
	for batchNum := 1; ; batchNum++ {
		res, err := FollowRepo(ctx, FollowConfig{
			WorkDir:    followDir,
			Remote:     remote,
			Branch:     "main",
			LastGitSHA: lastSHA,
			MaxCommits: 30,
			RemoteEnv:  env,
			Redact:     redact,
		})
		if err != nil {
			t.Fatalf("batch %d FollowRepo: %v", batchNum, err)
		}
		if res.SnapshotOnly || res.ForceReset || res.UpToDate {
			t.Fatalf("batch %d unexpected flags: SnapshotOnly=%v ForceReset=%v UpToDate=%v",
				batchNum, res.SnapshotOnly, res.ForceReset, res.UpToDate)
		}
		if len(res.Commits) == 0 {
			t.Fatalf("batch %d returned 0 commits", batchNum)
		}
		gotCommits = append(gotCommits, res.Commits...)
		lastSHA = res.RemoteHead
		if !res.MoreRemaining {
			if batchNum != 3 {
				t.Fatalf("expected 3 paginated batches for 75 commits with MaxCommits=30, finished on batch %d", batchNum)
			}
			break
		}
		if batchNum > 5 {
			t.Fatal("too many batches")
		}
	}

	if len(gotCommits) != len(wantCommits) {
		t.Fatalf("collected %d commits, want %d", len(gotCommits), len(wantCommits))
	}
	for i := range wantCommits {
		if gotCommits[i] != wantCommits[i] {
			t.Fatalf("commit[%d] = %s, want %s", i, gotCommits[i], wantCommits[i])
		}
	}
	if lastSHA != shas[len(shas)-1] {
		t.Fatalf("final RemoteHead = %s, want %s", lastSHA, shas[len(shas)-1])
	}
}

func TestFollowRepoColdWorkdirForcePushBeyondFallbackDepth(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	work := filepath.Join(tmp, "work")
	followDir := filepath.Join(tmp, "cold-follower.git")

	runGitCmd(t, tmp, "init", "--bare", "-b", "main", remote)
	runGitCmd(t, tmp, "clone", remote, work)
	runGitCmd(t, work, "checkout", "-B", "main")

	if err := os.WriteFile(filepath.Join(work, "old.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, work, "add", ".")
	runGitCmd(t, work, "commit", "-m", "old history")
	oldSHA := runGitCmd(t, work, "rev-parse", "HEAD")
	runGitCmd(t, work, "push", "-u", "origin", "main")

	// Force-push an unrelated orphan history of 70 commits (> followFallbackDepth).
	runGitCmd(t, work, "checkout", "--orphan", "rewritten")
	runGitCmd(t, work, "rm", "-rf", ".")
	var forcedHead string
	for i := 1; i <= 70; i++ {
		name := fmt.Sprintf("r%03d.txt", i)
		if err := os.WriteFile(filepath.Join(work, name), []byte(fmt.Sprintf("rewritten %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, work, "add", name)
		runGitCmd(t, work, "commit", "-m", fmt.Sprintf("rewritten %d", i))
		forcedHead = runGitCmd(t, work, "rev-parse", "HEAD")
	}
	runGitCmd(t, work, "push", "--force", "origin", "rewritten:main")

	env, redact := RemoteEnv(Target{URL: remote, Branch: "main", AllowLocal: true})
	res, err := FollowRepo(ctx, FollowConfig{
		WorkDir:    followDir,
		Remote:     remote,
		Branch:     "main",
		LastGitSHA: oldSHA,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		t.Fatalf("force-push FollowRepo: %v", err)
	}
	if !res.SnapshotOnly || !res.ForceReset || res.RemoteHead != forcedHead || len(res.Commits) != 0 {
		t.Fatalf("force-push result = %+v, want SnapshotOnly=true ForceReset=true RemoteHead=%s", res, forcedHead)
	}
}

func signGitHubPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestValidateModePollAndWebhookSignature(t *testing.T) {
	if got, err := ValidateMode(""); err != nil || got != storage.GitMirrorModePush {
		t.Fatalf("ValidateMode(\"\") = (%q, %v)", got, err)
	}
	if got, err := ValidateMode("FOLLOW"); err != nil || got != storage.GitMirrorModeFollow {
		t.Fatalf("ValidateMode(FOLLOW) = (%q, %v)", got, err)
	}
	if _, err := ValidateMode("bidirectional"); err == nil {
		t.Fatal("expected error for invalid mode")
	}

	if got, err := ValidatePollIntervalSeconds(0); err != nil || got != 0 {
		t.Fatalf("ValidatePollIntervalSeconds(0) = (%d, %v)", got, err)
	}
	if got, err := ValidatePollIntervalSeconds(30); err != nil || got != 30 {
		t.Fatalf("ValidatePollIntervalSeconds(30) = (%d, %v)", got, err)
	}
	if _, err := ValidatePollIntervalSeconds(5); err == nil {
		t.Fatal("expected error for poll_interval_seconds < 10")
	}
	if _, err := ValidatePollIntervalSeconds(90000); err == nil {
		t.Fatal("expected error for poll_interval_seconds > 86400")
	}

	body := []byte(`{"ref":"refs/heads/main"}`)
	sig := signGitHubPayload("top-secret", body)
	if !VerifyGitHubWebhookSignature("top-secret", sig, body) {
		t.Fatal("valid signature rejected")
	}
	if VerifyGitHubWebhookSignature("top-secret", "sha256=deadbeef", body) {
		t.Fatal("invalid signature accepted")
	}
	if VerifyGitHubWebhookSignature("wrong-secret", sig, body) {
		t.Fatal("wrong secret accepted")
	}
	if VerifyGitHubWebhookSignature("", sig, body) {
		t.Fatal("empty secret accepted")
	}
}

func TestRunnerFollowPollingFanOutAndWebhook(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "GH_WEBHOOK", "whsec_123", []string{"/acme/app"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	mem.GitMirrors.Now = func() time.Time { return now }

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:             slice.Id,
		URL:                 "/tmp/followed-app.git",
		Branch:              "main",
		Mode:                storage.GitMirrorModeFollow,
		WebhookSecret:       "GH_WEBHOOK",
		PollIntervalSeconds: 30,
		MirrorChangesets:    true,
		CreatedBy:           "user_alice",
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var pullCalls int
	var pushCalls int
	var nudges int
	nextMoreRemaining := false

	r := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
		Nudge:               func() { nudges++ },
	}
	r.SetPusher(func(context.Context, string, string, Target) (*PushResult, error) {
		mu.Lock()
		pushCalls++
		mu.Unlock()
		return &PushResult{Head: "unexpected"}, nil
	}, nil)
	r.SetPuller(func(_ context.Context, _, _ string, _ Target, state FollowState) (*PullResult, error) {
		mu.Lock()
		defer mu.Unlock()
		pullCalls++
		more := nextMoreRemaining
		nextMoreRemaining = false
		return &PullResult{
			Head:           "gitsha_1",
			NativeCommitID: "native_1",
			Imported:       1,
			MoreRemaining:  more,
		}, nil
	})

	// Initial Drain pulls once (never calls push).
	r.Drain(ctx)
	if pullCalls != 1 || pushCalls != 0 {
		t.Fatalf("after initial drain: pulls=%d pushes=%d, want 1, 0", pullCalls, pushCalls)
	}

	// FanOut on EventChangesetSubmitted & EventTagCreated must NOT mark follow mirror pending.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, ChangedPaths: []string{"/acme/app/a.go"}})
	r.FanOut(ctx, storage.Event{Kind: storage.EventTagCreated, SliceID: slice.Id})
	m, _ := mem.GitMirrors.GetGitMirror(ctx, slice.Id)
	if m.Pending() {
		t.Fatal("follow mirror was marked pending by outbound landing/tag event")
	}

	// FanOut on EventChangesetCreated WITH MirrorChangesets=true MUST still enqueue draft mirror push.
	r.FanOut(ctx, storage.Event{Kind: storage.EventChangesetCreated, SliceID: slice.Id, ChangesetID: "cs_draft", PatchsetID: "ps_1"})
	tasks, _ := mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id)
	if len(tasks) != 1 || tasks[0].ChangesetID != "cs_draft" || tasks[0].Action != storage.GitMirrorChangesetActionPush {
		t.Fatalf("expected draft changeset mirror task on follow slice, got %+v", tasks)
	}

	// Drain before poll interval elapsed does NOT poll again.
	now = now.Add(15 * time.Second)
	r.Drain(ctx)
	if pullCalls != 1 {
		t.Fatalf("expected no poll before 30s interval, got %d pulls", pullCalls)
	}

	// Drain after poll interval elapsed triggers poll!
	now = now.Add(20 * time.Second)
	r.Drain(ctx)
	if pullCalls != 2 {
		t.Fatalf("expected poll after 30s interval, got %d pulls", pullCalls)
	}

	// Webhook for another branch (e.g., draft PR branch) is ignored and does not queue sync.
	otherBody := []byte(`{"ref":"refs/heads/gitslice/cs-abc"}`)
	out, err := r.HandleGitHubWebhook(ctx, "acme", "app", "push", signGitHubPayload("whsec_123", otherBody), otherBody)
	if err != nil || out.Action != "ignored" {
		t.Fatalf("other-branch webhook = (%+v, %v), want ignored", out, err)
	}
	m, _ = mem.GitMirrors.GetGitMirror(ctx, slice.Id)
	if m.Pending() {
		t.Fatal("other-branch webhook should not mark mirror pending")
	}

	// Webhook ping returns "ping" without queueing sync.
	pingBody := []byte(`{"zen":"keep it simple"}`)
	out, err = r.HandleGitHubWebhook(ctx, "acme", "app", "ping", signGitHubPayload("whsec_123", pingBody), pingBody)
	if err != nil || out.Action != "ping" {
		t.Fatalf("ping webhook = (%+v, %v), want ping", out, err)
	}

	// Webhook push on followed branch immediately queues sync and nudges.
	nudgesBefore := nudges
	mainBody := []byte(`{"ref":"refs/heads/main"}`)
	out, err = r.HandleGitHubWebhook(ctx, "acme", "app", "push", signGitHubPayload("whsec_123", mainBody), mainBody)
	if err != nil || out.Action != "queued" {
		t.Fatalf("main push webhook = (%+v, %v), want queued", out, err)
	}
	if nudges <= nudgesBefore {
		t.Fatal("expected webhook to nudge runner")
	}

	// Bad signature returns ErrWebhookUnauthorized.
	if _, err := r.HandleGitHubWebhook(ctx, "acme", "app", "push", "sha256=0000000000000000000000000000000000000000000000000000000000000000", mainBody); !errors.Is(err, ErrWebhookUnauthorized) {
		t.Fatalf("bad signature err = %v, want ErrWebhookUnauthorized", err)
	}

	// When Pull returns MoreRemaining=true, Run re-marks mirror pending and nudges immediately.
	nextMoreRemaining = true
	r.Drain(ctx)
	m, _ = mem.GitMirrors.GetGitMirror(ctx, slice.Id)
	if !m.Pending() {
		t.Fatal("expected mirror to remain pending when MoreRemaining=true")
	}
}
