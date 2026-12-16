package gitmirror_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type fakeGitHubPRServer struct {
	mu          sync.Mutex
	nextNumber  int
	prs         map[int]*fakeGHPR
	createCalls int
	patchCalls  int
	closeCalls  int
	getCalls    int
	failNext    string
	server      *httptest.Server
}

type fakeGHPR struct {
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Head           string `json:"-"`
	Base           string `json:"-"`
}

func newFakeGitHubPRServer(t *testing.T) *fakeGitHubPRServer {
	t.Helper()
	f := &fakeGitHubPRServer{
		nextNumber: 42,
		prs:        map[int]*fakeGHPR{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp_secret_token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "bad token"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failNext != "" {
			msg := f.failNext
			f.failNext = ""
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": msg})
			return
		}
		path := r.URL.Path
		if path == "/repos/acme/app/pulls" && r.Method == http.MethodGet {
			wantHead := r.URL.Query().Get("head")
			wantBase := r.URL.Query().Get("base")
			wantState := r.URL.Query().Get("state")
			var matches []*fakeGHPR
			for _, pr := range f.prs {
				if wantHead != "" && "acme:"+pr.Head != wantHead {
					continue
				}
				if wantBase != "" && pr.Base != wantBase {
					continue
				}
				if wantState != "" && wantState != "all" && pr.State != wantState {
					continue
				}
				matches = append(matches, pr)
			}
			_ = json.NewEncoder(w).Encode(matches)
			return
		}
		if path == "/repos/acme/app/pulls" && r.Method == http.MethodPost {
			var body struct {
				Title string `json:"title"`
				Head  string `json:"head"`
				Base  string `json:"base"`
				Body  string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.createCalls++
			num := f.nextNumber
			f.nextNumber++
			pr := &fakeGHPR{
				Number:  num,
				HTMLURL: fmt.Sprintf("https://github.com/acme/app/pull/%d", num),
				State:   "open",
				Title:   body.Title,
				Body:    body.Body,
				Head:    body.Head,
				Base:    body.Base,
			}
			f.prs[num] = pr
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(pr)
			return
		}
		if rest, ok := strings.CutPrefix(path, "/repos/acme/app/pulls/"); ok {
			var num int
			_, _ = fmt.Sscanf(rest, "%d", &num)
			pr := f.prs[num]
			if pr == nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
				return
			}
			switch r.Method {
			case http.MethodGet:
				f.getCalls++
				_ = json.NewEncoder(w).Encode(pr)
				return
			case http.MethodPatch:
				var patch map[string]string
				_ = json.NewDecoder(r.Body).Decode(&patch)
				f.patchCalls++
				if v, ok := patch["title"]; ok {
					pr.Title = v
				}
				if v, ok := patch["body"]; ok {
					pr.Body = v
				}
				if v, ok := patch["state"]; ok {
					if v == "closed" {
						f.closeCalls++
					}
					pr.State = v
				}
				_ = json.NewEncoder(w).Encode(pr)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func signWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func setupPRTestRunner(t *testing.T, gh *fakeGitHubPRServer) (context.Context, *memory.Stores, *gitmirror.Runner, *corev1.Slice, *[]string) {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/app/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/app/main.go"})
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "GITHUB_TOKEN", "ghp_secret_token", []string{"/acme/app"}, "user_alice"); err != nil {
		t.Fatalf("CreateSecret GITHUB_TOKEN: %v", err)
	}
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "GH_WEBHOOK_SECRET", "whsec_test_123", []string{"/acme/app"}, "user_alice"); err != nil {
		t.Fatalf("CreateSecret GH_WEBHOOK_SECRET: %v", err)
	}
	now := time.Date(2026, 12, 3, 19, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.GetId(),
		URL:              "https://127.0.0.1/acme/app.git",
		Branch:           "main",
		TokenSecret:      "GITHUB_TOKEN",
		Mode:             storage.GitMirrorModeFollow,
		WebhookSecret:    "GH_WEBHOOK_SECRET",
		MirrorChangesets: true,
		OpenPullRequests: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatalf("PutGitMirror: %v", err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.GetId(), storage.GitMirrorPush{Seq: 1, OK: true, At: now})
	var deletedRefs []string
	runner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		GitHubAPIBaseURL:    gh.server.URL,
		PublicBaseURL:       "https://gitslice.io",
		Now:                 func() time.Time { return now },
	}
	runner.SetChangesetPusher(gitmirror.ChangesetPusherFuncs{
		Push: func(ctx context.Context, account, sliceSlug string, target gitmirror.Target, spec gitmirror.ChangesetSpec) (*gitmirror.ChangesetPushResult, error) {
			return &gitmirror.ChangesetPushResult{
				GitSHA: "deadbeef00000000000000000000000000000001",
				Ref:    spec.Ref,
			}, nil
		},
		Delete: func(ctx context.Context, account, sliceSlug string, target gitmirror.Target, ref string) error {
			deletedRefs = append(deletedRefs, ref)
			return nil
		},
	})
	return ctx, mem, runner, slice, &deletedRefs
}

func createDraftChangeset(t *testing.T, ctx context.Context, mem *memory.Stores, slice *corev1.Slice, title, desc string) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "sha256:base1",
		Title:          title,
		Description:    desc,
		TargetRef:      storage.DefaultTargetRef,
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: "sha256:base1",
		ChangedPaths: []string{"/acme/app/main.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/app/main.go", BlobId: "blob1", ContentHash: "sha256:h2", Mode: 0o100644}},
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	return cs, ps
}

func TestLandThroughGitHub_OpenUpdateWebhookMergeAndCleanup(t *testing.T) {
	gh := newFakeGitHubPRServer(t)
	ctx, mem, runner, slice, deletedRefs := setupPRTestRunner(t, gh)

	cs, ps := createDraftChangeset(t, ctx, mem, slice, "Add retry backoff", "Adds exponential backoff.")

	// 1. Draft push opens PR #42 on GitHub.
	runner.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetCreated,
		SliceID:     slice.GetId(),
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
	})
	runner.Drain(ctx)

	task, err := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("GetChangesetMirrorByChangeset: %v", err)
	}
	if task.PRNumber != 42 || task.PRState != storage.GitMirrorPRStateOpen || task.PRURL != "https://github.com/acme/app/pull/42" {
		t.Fatalf("unexpected PR metadata after open: %+v", task)
	}
	gh.mu.Lock()
	pr42 := gh.prs[42]
	if pr42 == nil || pr42.Title != "Add retry backoff" || !strings.Contains(pr42.Body, "Adds exponential backoff.") || !strings.Contains(pr42.Body, cs.GetId()) {
		gh.mu.Unlock()
		t.Fatalf("unexpected GitHub PR payload: %+v", pr42)
	}
	gh.mu.Unlock()

	// 2. Updating title/description re-syncs the PR without opening a second PR.
	newTitle := "Add bounded retry backoff"
	if _, err := mem.Changesets.UpdateInfo(ctx, cs.GetId(), &newTitle, nil); err != nil {
		t.Fatalf("UpdateInfo: %v", err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.GetId(), cs.GetId(), ps.GetId(), storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatalf("EnqueueChangesetMirror: %v", err)
	}
	runner.Drain(ctx)
	gh.mu.Lock()
	if gh.createCalls != 1 || gh.patchCalls != 1 || gh.prs[42].Title != newTitle {
		gh.mu.Unlock()
		t.Fatalf("expected 1 create and 1 patch updating title, got create=%d patch=%d title=%q", gh.createCalls, gh.patchCalls, gh.prs[42].Title)
	}
	gh.mu.Unlock()

	// 3. GitHub pull_request merged webhook records merge SHA and queues follower pull.
	mergeGitSHA := "1111111111111111111111111111111111111111"
	whBody, _ := json.Marshal(map[string]any{
		"action": "closed",
		"number": 42,
		"pull_request": map[string]any{
			"number":           42,
			"html_url":         "https://github.com/acme/app/pull/42",
			"state":            "closed",
			"merged":           true,
			"merge_commit_sha": mergeGitSHA,
			"head":             map[string]any{"ref": strings.TrimPrefix(task.Ref, "refs/heads/")},
			"base":             map[string]any{"ref": "main"},
		},
	})
	outcome, err := runner.HandleGitHubWebhook(ctx, "acme", "app", "pull_request", signWebhook("whsec_test_123", whBody), whBody)
	if err != nil {
		t.Fatalf("HandleGitHubWebhook(pull_request merged): %v", err)
	}
	if outcome.Action != "queued" {
		t.Fatalf("webhook outcome = %+v, want queued", outcome)
	}

	// 4. Follower pull ingests the merge commit and reconciles the changeset to submitted!
	runner.SetPuller(func(ctx context.Context, account, sliceSlug string, target gitmirror.Target, state gitmirror.FollowState) (*gitmirror.PullResult, error) {
		return &gitmirror.PullResult{
			Head:           mergeGitSHA,
			NativeCommitID: "sha256:ingested_merge_commit_42",
			Imported:       1,
			ImportedCommits: []gitmirror.ImportedCommit{{
				GitSHA:         mergeGitSHA,
				NativeCommitID: "sha256:ingested_merge_commit_42",
				FullMessage:    "Merge pull request #42 from acme/gitslice/cs-test",
			}},
		}, nil
	})
	if err := runner.Run(ctx, "acme", "app"); err != nil {
		t.Fatalf("runner.Run(follow): %v", err)
	}

	afterCS, err := mem.Changesets.Get(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("Changesets.Get: %v", err)
	}
	if afterCS.GetStatus() != "submitted" || afterCS.GetCommitId() != "sha256:ingested_merge_commit_42" {
		t.Fatalf("expected submitted with ingested commit, got status=%q commit=%q", afterCS.GetStatus(), afterCS.GetCommitId())
	}

	// 5. Draining deletes the mirrored branch without closing the already-merged PR.
	runner.Drain(ctx)
	if len(*deletedRefs) != 1 || (*deletedRefs)[0] != task.Ref {
		t.Fatalf("expected deleted ref %q, got %v", task.Ref, *deletedRefs)
	}
	gh.mu.Lock()
	if gh.closeCalls != 0 {
		gh.mu.Unlock()
		t.Fatalf("merged PR should not be closed, closeCalls=%d", gh.closeCalls)
	}
	gh.mu.Unlock()
}

func TestLandThroughGitHub_AbandonClosesPRAndDeletesRef(t *testing.T) {
	gh := newFakeGitHubPRServer(t)
	ctx, mem, runner, slice, deletedRefs := setupPRTestRunner(t, gh)

	cs, ps := createDraftChangeset(t, ctx, mem, slice, "Draft experiment", "")
	runner.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetCreated,
		SliceID:     slice.GetId(),
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
	})
	runner.Drain(ctx)

	if err := mem.Changesets.Abandon(ctx, cs.GetId()); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	runner.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetAbandoned,
		SliceID:     slice.GetId(),
		ChangesetID: cs.GetId(),
	})
	runner.Drain(ctx)

	gh.mu.Lock()
	if gh.closeCalls != 1 || gh.prs[42].State != "closed" {
		gh.mu.Unlock()
		t.Fatalf("expected PR #42 closed on abandon, closeCalls=%d state=%q", gh.closeCalls, gh.prs[42].State)
	}
	gh.mu.Unlock()
	if len(*deletedRefs) != 1 {
		t.Fatalf("expected draft ref deleted on abandon, got %v", *deletedRefs)
	}
	task, _ := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.GetId())
	if task.PRState != storage.GitMirrorPRStateClosed {
		t.Fatalf("expected stored PR state closed, got %q", task.PRState)
	}
}

func TestLandThroughGitHub_PollFallbackReconcilesMergedPRWithoutWebhook(t *testing.T) {
	gh := newFakeGitHubPRServer(t)
	ctx, mem, runner, slice, _ := setupPRTestRunner(t, gh)

	cs, ps := createDraftChangeset(t, ctx, mem, slice, "Poll-only merge test", "")
	runner.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetCreated,
		SliceID:     slice.GetId(),
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
	})
	runner.Drain(ctx)

	// Simulate PR #42 being merged on GitHub with no webhook delivered.
	mergeGitSHA := "2222222222222222222222222222222222222222"
	gh.mu.Lock()
	gh.prs[42].State = "closed"
	gh.prs[42].Merged = true
	gh.prs[42].MergeCommitSHA = mergeGitSHA
	gh.mu.Unlock()

	runner.SetPuller(func(ctx context.Context, account, sliceSlug string, target gitmirror.Target, state gitmirror.FollowState) (*gitmirror.PullResult, error) {
		return &gitmirror.PullResult{
			Head:           mergeGitSHA,
			NativeCommitID: "sha256:poll_ingested_42",
			Imported:       1,
			ImportedCommits: []gitmirror.ImportedCommit{{
				GitSHA:         mergeGitSHA,
				NativeCommitID: "sha256:poll_ingested_42",
				FullMessage:    "Poll-only merge test (#42)",
			}},
		}, nil
	})
	if err := runner.Run(ctx, "acme", "app"); err != nil {
		t.Fatalf("runner.Run(poll): %v", err)
	}

	afterCS, err := mem.Changesets.Get(ctx, cs.GetId())
	if err != nil {
		t.Fatalf("Changesets.Get: %v", err)
	}
	if afterCS.GetStatus() != "submitted" || afterCS.GetCommitId() != "sha256:poll_ingested_42" {
		t.Fatalf("expected submitted via poll fallback, got status=%q commit=%q", afterCS.GetStatus(), afterCS.GetCommitId())
	}
	task, _ := mem.GitMirrors.GetChangesetMirrorByChangeset(ctx, cs.GetId())
	if task.PRState != storage.GitMirrorPRStateMerged || task.PRMergeCommitSHA != mergeGitSHA {
		t.Fatalf("expected PR state merged with merge SHA, got %+v", task)
	}
}

func TestLandThroughGitHub_SquashTrailerReconcilesWithoutAPICall(t *testing.T) {
	gh := newFakeGitHubPRServer(t)
	ctx, mem, runner, slice, _ := setupPRTestRunner(t, gh)

	cs, ps := createDraftChangeset(t, ctx, mem, slice, "Squash merge test", "")
	runner.FanOut(ctx, storage.Event{
		Kind:        storage.EventChangesetCreated,
		SliceID:     slice.GetId(),
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
	})
	runner.Drain(ctx)

	squashSHA := "3333333333333333333333333333333333333333"
	runner.SetPuller(func(ctx context.Context, account, sliceSlug string, target gitmirror.Target, state gitmirror.FollowState) (*gitmirror.PullResult, error) {
		return &gitmirror.PullResult{
			Head:           squashSHA,
			NativeCommitID: "sha256:squash_ingested_42",
			Imported:       1,
			ImportedCommits: []gitmirror.ImportedCommit{{
				GitSHA:         squashSHA,
				NativeCommitID: "sha256:squash_ingested_42",
				FullMessage:    "Squash merge test (#42)\n\nGitslice-Changeset: " + cs.GetId() + "\n",
			}},
		}, nil
	})
	var notified []string
	runner.SetOnChangesetSubmitted(func(_ context.Context, changesetID string) {
		notified = append(notified, changesetID)
	})
	if err := runner.Run(ctx, "acme", "app"); err != nil {
		t.Fatalf("runner.Run: %v", err)
	}
	afterCS, _ := mem.Changesets.Get(ctx, cs.GetId())
	if afterCS.GetStatus() != "submitted" || afterCS.GetCommitId() != "sha256:squash_ingested_42" {
		t.Fatalf("expected submitted via trailer match, got status=%q commit=%q", afterCS.GetStatus(), afterCS.GetCommitId())
	}
	if len(notified) != 1 || notified[0] != cs.GetId() {
		t.Fatalf("OnChangesetSubmitted = %v, want [%s]", notified, cs.GetId())
	}
	gh.mu.Lock()
	if gh.getCalls != 0 {
		gh.mu.Unlock()
		t.Fatalf("trailer match should not need GitHub API GetPullRequest call, got %d", gh.getCalls)
	}
	gh.mu.Unlock()
}
