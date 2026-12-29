package gitmirror

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type recordingPRClient struct {
	ensureTargets []Target
	ensureReqs    []EnsurePRRequest
	ensureErrFor  map[string]error
	reviewCalls   []struct {
		target    Target
		number    int
		reviewers []string
	}
}

func (c *recordingPRClient) EnsurePullRequest(ctx context.Context, target Target, owner, repo string, req EnsurePRRequest) (*PullRequestInfo, error) {
	c.ensureTargets = append(c.ensureTargets, target)
	c.ensureReqs = append(c.ensureReqs, req)
	if err := c.ensureErrFor[target.Token]; err != nil {
		return nil, err
	}
	return &PullRequestInfo{
		Number: 42,
		URL:    "https://github.com/" + owner + "/" + repo + "/pull/42",
		State:  storage.GitMirrorPRStateOpen,
	}, nil
}

func (c *recordingPRClient) ClosePullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error) {
	return &PullRequestInfo{Number: number, State: storage.GitMirrorPRStateClosed}, nil
}

func (c *recordingPRClient) GetPullRequest(ctx context.Context, target Target, owner, repo string, number int) (*PullRequestInfo, error) {
	return &PullRequestInfo{Number: number, State: storage.GitMirrorPRStateOpen}, nil
}

func (c *recordingPRClient) RequestReviewers(ctx context.Context, target Target, owner, repo string, number int, reviewers []string) error {
	c.reviewCalls = append(c.reviewCalls, struct {
		target    Target
		number    int
		reviewers []string
	}{target: target, number: number, reviewers: append([]string(nil), reviewers...)})
	return nil
}

func TestFetchGitHubUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghp_valid" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		switch r.URL.Path {
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    12345,
				"login": "octocat",
				"name":  "The Octocat",
				"email": "",
			})
		case "/user/emails":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"email": "secondary@example.com", "primary": false, "verified": true},
				{"email": "octocat@example.com", "primary": true, "verified": true},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	info, err := FetchGitHubUser(context.Background(), outbound.Policy{AllowPrivate: true}, srv.URL, "github.com", "ghp_valid")
	if err != nil {
		t.Fatalf("FetchGitHubUser: %v", err)
	}
	if info.ID != 12345 || info.Login != "octocat" || info.Email != "octocat@example.com" {
		t.Fatalf("FetchGitHubUser = %+v, want id=12345 login=octocat email=octocat@example.com", info)
	}

	_, err = FetchGitHubUser(context.Background(), outbound.Policy{AllowPrivate: true}, srv.URL, "github.com", "ghp_secret_bad")
	if err == nil {
		t.Fatal("expected error for invalid token")
	}
	if strings.Contains(err.Error(), "ghp_secret_bad") {
		t.Fatalf("error leaked token: %v", err)
	}
}

func TestResolveChangesetPRIdentityModesAndHostBinding(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice", "alice@corp.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.UpsertGitHubIdentity(ctx, storage.UpsertGitHubIdentityInput{
		SubjectID:    aliceID,
		Host:         "github.com",
		GitHubUserID: 101,
		GitHubLogin:  "alice-gh",
		GitHubEmail:  "alice@corp.example",
		Token:        "ghp_alice_personal",
	}); err != nil {
		t.Fatal(err)
	}

	delegated, err := mem.Auth.CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:     aliceID,
		Username:    "claude-bot",
		DisplayName: "Claude Bot",
	})
	if err != nil {
		t.Fatal(err)
	}

	runner := &Runner{Auth: mem.Auth}
	baseTarget := Target{
		URL:      "https://github.com/acme/app.git",
		Branch:   "main",
		Username: "x-access-token",
		Token:    "ghp_mirror_bot",
	}

	humanCS := &corev1.Changeset{Id: "cs_human", Author: aliceID, Title: "Fix bug"}
	humanPS := &corev1.Patchset{Id: "ps_1", Number: 1, Author: aliceID}

	// 1. Default "author" mode: human gets their own GitHub token & verified email.
	mirror := &storage.GitMirror{
		URL:              "https://github.com/acme/app.git",
		OpenPullRequests: true,
		PRIdentity:       storage.GitMirrorPRIdentityAuthor,
	}
	got, err := runner.resolveChangesetPRIdentity(ctx, mirror, baseTarget, humanCS, humanPS)
	if err != nil {
		t.Fatalf("author mode human: %v", err)
	}
	if got.Target.Token != "ghp_alice_personal" || got.AuthorEmail != "alice@corp.example" {
		t.Fatalf("human author mode = token:%q email:%q, want alice token + verified email", got.Target.Token, got.AuthorEmail)
	}
	if len(got.RequestedReviewers) != 0 {
		t.Fatalf("human should not request reviewers: %v", got.RequestedReviewers)
	}

	// 2. Host binding: alice's github.com token MUST NOT be sent to a GHE host.
	gheMirror := &storage.GitMirror{
		URL:              "https://ghe.internal.example/acme/app.git",
		OpenPullRequests: true,
		PRIdentity:       storage.GitMirrorPRIdentityAuthor,
	}
	gheTarget := baseTarget
	gheTarget.URL = gheMirror.URL
	gotGHE, err := runner.resolveChangesetPRIdentity(ctx, gheMirror, gheTarget, humanCS, humanPS)
	if err != nil {
		t.Fatalf("ghe fallback: %v", err)
	}
	if gotGHE.Target.Token != "ghp_mirror_bot" {
		t.Fatalf("github.com token leaked to GHE host! got %q", gotGHE.Target.Token)
	}

	// 3. RequireUserIdentity blocks fallback when user has no token on that host.
	gheMirror.RequireUserIdentity = true
	_, err = runner.resolveChangesetPRIdentity(ctx, gheMirror, gheTarget, humanCS, humanPS)
	if err == nil || !strings.Contains(err.Error(), "gs auth github") {
		t.Fatalf("expected actionable RequireUserIdentity error, got %v", err)
	}

	// 4. Agent changeset in "author" mode: uses mirror bot token, adds Co-authored-by,
	//    and requests claiming human controller as GitHub reviewer (avoiding self-approval lock).
	agentCS := &corev1.Changeset{
		Id:     "cs_agent",
		Author: delegated.AgentSubjectID,
		Title:  "Refactor parser",
	}
	agentPS := &corev1.Patchset{Id: "ps_a1", Number: 1, Author: delegated.AgentSubjectID}
	gotAgent, err := runner.resolveChangesetPRIdentity(ctx, mirror, baseTarget, agentCS, agentPS)
	if err != nil {
		t.Fatalf("author mode agent: %v", err)
	}
	if gotAgent.Target.Token != "ghp_mirror_bot" {
		t.Fatalf("agent in author mode used token %q, want mirror bot token", gotAgent.Target.Token)
	}
	if len(gotAgent.RequestedReviewers) != 1 || gotAgent.RequestedReviewers[0] != "alice-gh" {
		t.Fatalf("agent RequestedReviewers = %v, want [alice-gh]", gotAgent.RequestedReviewers)
	}
	if len(gotAgent.CoAuthors) != 1 || !strings.Contains(gotAgent.CoAuthors[0], "alice@corp.example") {
		t.Fatalf("agent CoAuthors = %v, want alice verified email", gotAgent.CoAuthors)
	}

	// 5. Agent changeset in "controller" mode: uses controller's GitHub token and does NOT self-request reviewer.
	ctrlMirror := &storage.GitMirror{
		URL:              "https://github.com/acme/app.git",
		OpenPullRequests: true,
		PRIdentity:       storage.GitMirrorPRIdentityController,
	}
	gotCtrl, err := runner.resolveChangesetPRIdentity(ctx, ctrlMirror, baseTarget, agentCS, agentPS)
	if err != nil {
		t.Fatalf("controller mode agent: %v", err)
	}
	if gotCtrl.Target.Token != "ghp_alice_personal" {
		t.Fatalf("agent in controller mode used token %q, want alice token", gotCtrl.Target.Token)
	}
	if len(gotCtrl.RequestedReviewers) != 0 {
		t.Fatalf("controller mode must not self-request controller as reviewer: %v", gotCtrl.RequestedReviewers)
	}

	// 6. "mirror" mode always uses shared mirror token even for humans.
	mirrorMode := &storage.GitMirror{
		URL:              "https://github.com/acme/app.git",
		OpenPullRequests: true,
		PRIdentity:       storage.GitMirrorPRIdentityMirror,
	}
	gotMirrorMode, err := runner.resolveChangesetPRIdentity(ctx, mirrorMode, baseTarget, humanCS, humanPS)
	if err != nil {
		t.Fatalf("mirror mode human: %v", err)
	}
	if gotMirrorMode.Target.Token != "ghp_mirror_bot" {
		t.Fatalf("mirror mode used token %q, want mirror token", gotMirrorMode.Target.Token)
	}
}

func TestSyncChangesetPRRequestsControllerReviewerOnce(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	slice, err := mem.Slices.Create(ctx, "user_alice", &corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://github.com/acme/app.git",
		Branch:           "main",
		MirrorChangesets: true,
		OpenPullRequests: true,
		PRIdentity:       storage.GitMirrorPRIdentityAuthor,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mem.GitMirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_agent", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}

	prClient := &recordingPRClient{}
	runner := &Runner{
		Mirrors:  mem.GitMirrors,
		PRClient: prClient,
	}
	mirror, err := mem.GitMirrors.GetGitMirror(ctx, slice.Id)
	if err != nil {
		t.Fatal(err)
	}
	identity := resolvedChangesetIdentity{
		Target:             Target{URL: mirror.URL, Token: "ghp_mirror_bot"},
		RequestedReviewers: []string{"alice-gh"},
		AuthorNote:         "claude-bot",
		ControllerNote:     "alice",
	}
	cs := &corev1.Changeset{Id: "cs_agent", Title: "Agent fix"}
	ps := &corev1.Patchset{Id: "ps_1", Number: 1}

	// First sync (PRNumber == 0): opens PR and requests controller as reviewer.
	if _, err := runner.syncChangesetPR(ctx, mirror, identity, storage.GitMirrorChangesetTask{
		SliceID:     slice.Id,
		ChangesetID: cs.Id,
		PRNumber:    0,
	}, cs, ps, "refs/heads/gitslice/cs-agent"); err != nil {
		t.Fatalf("first syncChangesetPR: %v", err)
	}
	if len(prClient.reviewCalls) != 1 || prClient.reviewCalls[0].reviewers[0] != "alice-gh" {
		t.Fatalf("reviewCalls = %+v, want 1 call with alice-gh", prClient.reviewCalls)
	}
	if !strings.Contains(prClient.ensureReqs[0].Body, "Authored by `claude-bot` (controller: `alice`).") {
		t.Fatalf("PR body missing provenance: %q", prClient.ensureReqs[0].Body)
	}

	// Subsequent patchset update (PRNumber == 42): updates PR without re-requesting reviewer.
	if _, err := runner.syncChangesetPR(ctx, mirror, identity, storage.GitMirrorChangesetTask{
		SliceID:     slice.Id,
		ChangesetID: cs.Id,
		PRNumber:    42,
	}, cs, &corev1.Patchset{Id: "ps_2", Number: 2}, "refs/heads/gitslice/cs-agent"); err != nil {
		t.Fatalf("second syncChangesetPR: %v", err)
	}
	if len(prClient.reviewCalls) != 1 {
		t.Fatalf("expected no duplicate reviewer request on patchset update, got %d", len(prClient.reviewCalls))
	}
}

func TestChangesetPushFallsBackToMirrorTokenOnUserAuthError(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_owner", "owner")
	mem.AddAccountRole("user_owner", "acme", "owner")

	outsiderID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_outsider", "outsider@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, outsiderID, "outsider"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.UpsertGitHubIdentity(ctx, storage.UpsertGitHubIdentityInput{
		SubjectID:    outsiderID,
		Host:         "127.0.0.1",
		GitHubUserID: 202,
		GitHubLogin:  "outsider-gh",
		GitHubEmail:  "outsider@verified.example",
		Token:        "ghp_outsider_personal",
	}); err != nil {
		t.Fatal(err)
	}

	slice, err := mem.Slices.Create(ctx, "user_owner", &corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public", 0)
	if err != nil {
		t.Fatal(err)
	}
	mem.PutCommitWithFiles("sha256:base1", []storage.FileEntry{
		{Path: "/acme/app/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 5},
	}, []string{"/acme/app/main.go"})
	if _, err := mem.Slices.CreateSecret(ctx, "acme", "MIRROR_TOKEN", "ghp_mirror_bot", []string{"/acme"}, "user_owner"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://127.0.0.1/acme/app.git",
		Branch:             "main",
		TokenSecret:        "MIRROR_TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "gitslice/cs-",
		OpenPullRequests:   true,
		PRIdentity:         storage.GitMirrorPRIdentityAuthor,
		CreatedBy:          "user_owner",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})

	cs, err := mem.Changesets.Create(ctx, outsiderID, &corev1.CreateChangesetRequest{
		Title:          "External fix",
		AuthoringSlice: slice.Ref,
		BaseCommitId:   "sha256:base1",
		TargetRef:      storage.DefaultTargetRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		Author:       outsiderID,
		BaseCommitId: "sha256:base1",
		ChangedPaths: []string{"/acme/app/main.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/app/main.go", BlobId: "blob1", ContentHash: "sha256:h1v2", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Workflows.ApprovePatchsetCI(ctx, cs.Id, ps1.Id, "user_owner"); err != nil {
		t.Fatal(err)
	}

	var pushTokens []string
	var pushEmails []string
	prClient := &recordingPRClient{}
	runner := &Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Workflows:           mem.Workflows,
		Events:              mem.Events,
		Auth:                mem.Auth,
		PRClient:            prClient,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	runner.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, _, _ string, target Target, spec ChangesetSpec) (*ChangesetPushResult, error) {
			pushTokens = append(pushTokens, target.Token)
			pushEmails = append(pushEmails, spec.AuthorEmail)
			if target.Token == "ghp_outsider_personal" {
				return nil, errors.New("push changeset mirror ref: remote: Permission to acme/app.git denied to outsider-gh.\nfatal: unable to access 'https://github.com/acme/app.git/': The requested URL returned error: 403")
			}
			return &ChangesetPushResult{GitSHA: "cafebabe1234", Ref: spec.Ref}, nil
		},
		Delete: func(_ context.Context, _, _ string, _ Target, _ string) error { return nil },
	})

	// 1. User token gets 403 -> immediate fallback to slice mirror token, preserving author email,
	//    opening PR with mirror token, and emitting changeset.mirrored.
	runner.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: cs.Id, PatchsetID: ps1.Id, ActorSubjectID: "user_owner"})
	runner.Drain(ctx)
	if len(pushTokens) != 2 || pushTokens[0] != "ghp_outsider_personal" || pushTokens[1] != "ghp_mirror_bot" {
		t.Fatalf("pushTokens = %v, want [ghp_outsider_personal ghp_mirror_bot]", pushTokens)
	}
	if len(pushEmails) != 2 || pushEmails[1] != "outsider@verified.example" {
		t.Fatalf("pushEmails = %v, want preserved outsider verified email", pushEmails)
	}
	if len(prClient.ensureTargets) != 1 || prClient.ensureTargets[0].Token != "ghp_mirror_bot" {
		t.Fatalf("PR ensureTargets = %+v, want single call with mirror token", prClient.ensureTargets)
	}
	tasks, err := mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id)
	if err != nil || len(tasks) != 1 || tasks[0].Pending() || tasks[0].LastGitSHA != "cafebabe1234" {
		t.Fatalf("tasks after fallback = %+v, err=%v", tasks, err)
	}
	evts, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil || len(evts) != 1 || evts[0].Kind != storage.EventChangesetMirrored {
		t.Fatalf("events after fallback = %+v, err=%v; want 1 changeset.mirrored", evts, err)
	}

	// 2. Dedup push path: PR update fails with GitHub API HTTP 403 on user token -> falls back to mirror token.
	prClient.ensureTargets = nil
	prClient.ensureErrFor = map[string]error{
		"ghp_outsider_personal": errors.New("update GitHub pull request #42: GitHub API HTTP 403 (Resource not accessible by personal access token)"),
	}
	runner.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: cs.Id, PatchsetID: ps1.Id, ActorSubjectID: "user_owner"})
	runner.Drain(ctx)
	if len(prClient.ensureTargets) != 2 || prClient.ensureTargets[0].Token != "ghp_outsider_personal" || prClient.ensureTargets[1].Token != "ghp_mirror_bot" {
		t.Fatalf("PR dedup fallback ensureTargets = %+v, want [outsider mirror]", prClient.ensureTargets)
	}

	// 3. RequireUserIdentity=true MUST NOT fall back to the slice mirror token on 403.
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:             slice.Id,
		URL:                 "https://127.0.0.1/acme/app.git",
		Branch:              "main",
		TokenSecret:         "MIRROR_TOKEN",
		MirrorChangesets:    true,
		ChangesetRefPrefix:  "gitslice/cs-",
		OpenPullRequests:    true,
		PRIdentity:          storage.GitMirrorPRIdentityAuthor,
		RequireUserIdentity: true,
		CreatedBy:           "user_owner",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 2, OK: true, At: now})
	ps2, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		Author:       outsiderID,
		BaseCommitId: "sha256:base1",
		ChangedPaths: []string{"/acme/app/main.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/app/main.go", BlobId: "blob2", ContentHash: "sha256:h1v3", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Workflows.ApprovePatchsetCI(ctx, cs.Id, ps2.Id, "user_owner"); err != nil {
		t.Fatal(err)
	}
	pushTokens = nil
	runner.FanOut(ctx, storage.Event{Kind: storage.EventChangesetUpdated, ChangesetID: cs.Id, PatchsetID: ps2.Id, ActorSubjectID: "user_owner"})
	runner.Drain(ctx)
	if len(pushTokens) != 1 || pushTokens[0] != "ghp_outsider_personal" {
		t.Fatalf("RequireUserIdentity pushTokens = %v, want only [ghp_outsider_personal]", pushTokens)
	}
	tasks, _ = mem.GitMirrors.ListChangesetMirrors(ctx, slice.Id)
	if len(tasks) != 1 || !tasks[0].Pending() || tasks[0].Failures != 1 {
		t.Fatalf("RequireUserIdentity task = %+v, want pending with 1 failure", tasks)
	}

	// 4. Non-auth transient error (500) must NOT trigger fallback even when RequireUserIdentity=false.
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://127.0.0.1/acme/app.git",
		Branch:             "main",
		TokenSecret:        "MIRROR_TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "gitslice/cs-",
		PRIdentity:         storage.GitMirrorPRIdentityAuthor,
		CreatedBy:          "user_owner",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 3, OK: true, At: now})
	pushTokens = nil
	runner.SetChangesetPusher(ChangesetPusherFuncs{
		Push: func(_ context.Context, _, _ string, target Target, _ ChangesetSpec) (*ChangesetPushResult, error) {
			pushTokens = append(pushTokens, target.Token)
			return nil, errors.New("push changeset mirror ref: The requested URL returned error: 500")
		},
		Delete: func(_ context.Context, _, _ string, _ Target, _ string) error { return nil },
	})
	now = now.Add(5 * time.Minute)
	runner.Drain(ctx)
	if len(pushTokens) != 1 || pushTokens[0] != "ghp_outsider_personal" {
		t.Fatalf("transient 500 pushTokens = %v, want no fallback retry", pushTokens)
	}
}
