package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
)

type fakeMirrorPush struct {
	targets []gitcompat.MirrorTarget
	err     error
}

func (f *fakeMirrorPush) push(ctx context.Context, account, slice string, target gitcompat.MirrorTarget) (*gitcompat.MirrorResult, error) {
	f.targets = append(f.targets, target)
	if f.err != nil {
		return nil, f.err
	}
	return &gitcompat.MirrorResult{Head: "abc123", NativeCommitID: "sha256:n1", Exported: 1}, nil
}

func newGitMirrorHandlers(t *testing.T) (*Handlers, *gitmirror.Runner, *fakeMirrorPush, *time.Time) {
	t.Helper()
	mem, h := newSliceMemberHandlers(t)
	mem.AddAccountRole("user_bob", "acme", "writer")
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	fake := &fakeMirrorPush{}
	mirrors := &gitmirror.Runner{Mirrors: mem.GitMirrors, Slices: mem.Slices, AllowPrivateTargets: true, Now: func() time.Time { return now }}
	mirrors.SetPusher(GitMirrorPusher(fake.push), nil)
	h.Slice.gitMirrorRunner = mirrors
	h.Notification.Mirrors = mem.GitMirrors
	if _, err := h.Secret.CreateSecret(subjectCtx("user_alice"), &corev1.CreateSecretRequest{
		Account: "acme", Name: "GITHUB_MIRROR_TOKEN", Value: "ghp_token",
		Scope: &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatal(err)
	}
	return h, mirrors, fake, &now
}

func TestGitMirrorSettingIsForOwners(t *testing.T) {
	h, _, _, _ := newGitMirrorHandlers(t)
	alice, bob := subjectCtx("user_alice"), subjectCtx("user_bob")

	_, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	wantCode(t, err, codes.NotFound, "no mirror yet")
	req := &corev1.SetSliceGitMirrorRequest{
		Slice:              paymentRef,
		Url:                "https://github.com/acme/payment.git",
		TokenSecret:        "GITHUB_MIRROR_TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "refs/heads/ci/cs-",
	}
	_, err = h.Slice.SetSliceGitMirror(bob, req)
	wantCode(t, err, codes.PermissionDenied, "a writer setting a mirror")

	got, err := h.Slice.SetSliceGitMirror(alice, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetBranch() != "main" || got.GetRoot() != "/acme/payment" || !got.GetPending() || got.GetTokenSecret() != "GITHUB_MIRROR_TOKEN" ||
		!got.GetMirrorChangesets() || got.GetChangesetRefPrefix() != "ci/cs-" {
		t.Fatalf("SetSliceGitMirror = %v", got)
	}
	fetched, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil {
		t.Fatal(err)
	}
	if !fetched.GetMirrorChangesets() || fetched.GetChangesetRefPrefix() != "ci/cs-" {
		t.Fatalf("GetSliceGitMirror = %v", fetched)
	}
	_, err = h.Slice.GetSliceGitMirror(bob, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	wantCode(t, err, codes.PermissionDenied, "a writer reading the mirror")

	for label, bad := range map[string]*corev1.SetSliceGitMirrorRequest{
		"an ssh URL":                 {Slice: paymentRef, Url: "git@github.com:acme/payment.git"},
		"credentials in a URL":       {Slice: paymentRef, Url: "https://user:pw@github.com/acme/payment.git"},
		"a bad branch":               {Slice: paymentRef, Url: "https://github.com/a/b.git", Branch: "../main"},
		"a bad user name":            {Slice: paymentRef, Url: "https://github.com/a/b.git", Username: "a:b"},
		"a bad secret name":          {Slice: paymentRef, Url: "https://github.com/a/b.git", TokenSecret: "lower"},
		"a bad changeset ref prefix": {Slice: paymentRef, Url: "https://github.com/a/b.git", ChangesetRefPrefix: "bad/../prefix"},
	} {
		_, err = h.Slice.SetSliceGitMirror(alice, bad)
		wantCode(t, err, codes.InvalidArgument, label)
	}
	_, err = h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{Slice: paymentRef, Url: "https://github.com/a/b.git", TokenSecret: "MISSING"})
	wantCode(t, err, codes.FailedPrecondition, "a secret the slice cannot see")

	if _, err = h.Slice.DeleteSliceGitMirror(alice, &corev1.DeleteSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	_, err = h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	wantCode(t, err, codes.NotFound, "after removal")
}

func TestGitMirrorPushesQueuedWorkAndBacksOff(t *testing.T) {
	h, mirrors, fake, now := newGitMirrorHandlers(t)
	ctx := context.Background()
	alice := subjectCtx("user_alice")
	// A local path: private targets are allowed here (tests).
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{Slice: paymentRef, Url: "/tmp/mirror.git", TokenSecret: "GITHUB_MIRROR_TOKEN", Username: "bot"}); err != nil {
		t.Fatal(err)
	}
	mirrors.Drain(ctx)
	if len(fake.targets) != 1 || fake.targets[0].Token != "ghp_token" || fake.targets[0].Username != "bot" || fake.targets[0].URL != "/tmp/mirror.git" {
		t.Fatalf("pushes = %+v", fake.targets)
	}
	got, _ := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if got.GetPending() || got.GetLastPushedCommit() != "abc123" || got.GetLastPushedNativeCommit() != "sha256:n1" || got.GetLastError() != "" {
		t.Fatalf("after a good push: %v", got)
	}
	// Nothing pending: no push.
	mirrors.Drain(ctx)
	if len(fake.targets) != 1 {
		t.Fatalf("pushed %d times with nothing pending", len(fake.targets))
	}

	// A landing elsewhere does not mark it; one in the slice does.
	mirrors.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, TargetRef: storage.DefaultTargetRef, ChangedPaths: []string{"/acme/docs/a.md"}})
	mirrors.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, TargetRef: "refs/global/other", ChangedPaths: []string{"/acme/payment/a.go"}})
	if got, _ = h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef}); got.GetPending() {
		t.Fatal("a landing outside the slice (or on another ref) marked the mirror")
	}
	mirrors.FanOut(ctx, storage.Event{Kind: storage.EventChangesetSubmitted, TargetRef: storage.DefaultTargetRef, ChangedPaths: []string{"/acme/payment/a.go"}})
	if got, _ = h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef}); !got.GetPending() {
		t.Fatal("a landing in the slice did not mark the mirror")
	}

	// A failure is recorded, redacted by the pusher, and retried after the
	// backoff only.
	fake.err = errors.New("push mirror branch: rejected")
	mirrors.Drain(ctx)
	got, _ = h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if !got.GetPending() || got.GetFailures() != 1 || !strings.Contains(got.GetLastError(), "rejected") || got.GetNextAttemptAt() == "" {
		t.Fatalf("after a failure: %v", got)
	}
	mirrors.Drain(ctx)
	if len(fake.targets) != 2 {
		t.Fatalf("retried before the backoff: %d pushes", len(fake.targets))
	}
	*now = now.Add(2 * time.Minute)
	fake.err = nil
	mirrors.Drain(ctx)
	if len(fake.targets) != 3 {
		t.Fatalf("not retried after the backoff: %d pushes", len(fake.targets))
	}

	// A tag of the slice marks it; "push now" skips the wait.
	mirrors.FanOut(ctx, storage.Event{Kind: storage.EventTagCreated, SliceID: mustSliceID(t, h, paymentRef)})
	if got, _ = h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef}); !got.GetPending() {
		t.Fatal("a tag did not mark the mirror")
	}
	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatal(err)
	}
	mirrors.Drain(ctx)
	if len(fake.targets) != 4 {
		t.Fatalf("push now: %d pushes", len(fake.targets))
	}
}

func TestGitMirrorRefusesPrivateHostsWhenNotAllowed(t *testing.T) {
	h, mirrors, fake, _ := newGitMirrorHandlers(t)
	alice := subjectCtx("user_alice")
	mirrors.AllowPrivateTargets = false
	for _, url := range []string{"http://github.com/a/b.git", "https://127.0.0.1/a.git", "https://169.254.169.254/a.git", "/tmp/a.git"} {
		_, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{Slice: paymentRef, Url: url})
		wantCode(t, err, codes.InvalidArgument, url)
	}
	// A host whose name resolves to a private address fails at push time.
	mirrors.AllowPrivateTargets = true
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{Slice: paymentRef, Url: "https://localhost/a.git"}); err != nil {
		t.Fatal(err)
	}
	mirrors.AllowPrivateTargets = false
	mirrors.Drain(context.Background())
	got, _ := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if len(fake.targets) != 0 || got.GetLastError() == "" {
		t.Fatalf("pushed to a private host: %d pushes, error %q", len(fake.targets), got.GetLastError())
	}
}

func mustSliceID(t *testing.T, h *Handlers, ref *corev1.SliceRef) string {
	t.Helper()
	slice, err := h.Slice.Slices.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return slice.GetId()
}

func TestChangesetMirroredEndToEndDispatchesAndReportsCheck(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "mirrororg"}); err != nil {
		t.Fatal(err)
	}
	mirrorRef := &corev1.SliceRef{Account: "mirrororg", Slice: "payment"}
	slice, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           mirrorRef,
		IncludedPaths: []string{"/mirrororg/payment"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatal(err)
	}
	commitSliceFile(t, alice, h, mem, mirrorRef, "/mirrororg/payment/app.go", "package payment\n")
	commitSliceFile(t, alice, h, mem, mirrorRef, "/mirrororg/payment/.gitslice/ci.js", "export default async function() {}\n")
	commitSliceFile(t, alice, h, mem, mirrorRef, "/mirrororg/payment/.gitslice/workflows/gh-ci.yaml", `version: 2
on: [changeset.mirrored]
paths: ["**/*.go"]
checks:
  external-ci:
    from: explicit
worker:
  entry: ./ci.js
`)

	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	dispatchSecret := "test-dispatch-secret"
	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:       mem.Auth,
		Changesets: mem.Changesets,
		Slices:     mem.Slices,
		Repository: mem.Repository,
		Workflows:  mem.Workflows,
		Projectors: mem.Projectors,
		Objects:    mem.Objects,
	}, WorkflowEngineOptions{
		DispatchURL:    dispatchSrv.URL,
		DispatchSecret: dispatchSecret,
	})
	h.WorkflowRun.Engine = engine
	h.Workflow.Engine = engine
	h.Check.Engine = engine

	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	mem.GitMirrors.Now = func() time.Time { return now }
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:          slice.Id,
		URL:              "https://127.0.0.1/mirrororg/payment.git",
		Branch:           "main",
		MirrorChangesets: true,
		CreatedBy:        "user_alice",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: now})

	var pushedSpec gitcompat.ChangesetMirrorSpec
	mirrors := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	mirrors.SetChangesetPusher(GitMirrorChangesetPusher(
		func(_ context.Context, account, sliceSlug string, target gitcompat.MirrorTarget, spec gitcompat.ChangesetMirrorSpec) (*gitcompat.ChangesetMirrorResult, error) {
			pushedSpec = spec
			return &gitcompat.ChangesetMirrorResult{GitSHA: "cafebabe0123456789", Ref: spec.Ref, Subdir: "mirrororg/payment"}, nil
		},
		func(_ context.Context, account, sliceSlug string, target gitcompat.MirrorTarget, ref string) error {
			return nil
		},
	))

	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{
		Workflows: engine,
		Mirrors:   mirrors,
	})

	// Create a draft changeset with a patchset modifying app.go.
	refHead, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: mirrorRef,
		BaseCommitId:   refHead.CommitId,
		Title:          "Run mirrored GH Actions",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: refHead.CommitId,
		Author:       "user_alice",
		ChangedPaths: []string{"/mirrororg/payment/app.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/mirrororg/payment/app.go", BlobId: "b_new", ContentHash: "sha256:new", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Emit changeset.updated -> first DrainOnce enqueues & pushes changeset ref and emits changeset.mirrored.
	if _, err := mem.Events.AppendEvent(ctx, storage.Event{
		Kind:        storage.EventChangesetUpdated,
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce 1: %v", err)
	}
	wantRef := "refs/heads/gitslice/cs-" + storage.ShortChangesetID(cs.Id)
	if pushedSpec.Ref != wantRef {
		t.Fatalf("pushedSpec = %+v, want ref %s", pushedSpec, wantRef)
	}

	// Second DrainOnce fans out the emitted changeset.mirrored event to the workflow engine.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce 2: %v", err)
	}
	runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:  "mirrororg",
		WorkflowID: "payment/gh-ci",
		Limit:      10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = %+v, err=%v", runs, err)
	}
	run := runs[0]
	wfEv, err := mem.Workflows.GetWorkflowEvent(ctx, run.EventID)
	if err != nil {
		t.Fatalf("GetWorkflowEvent: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(wfEv.PayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	mirrorObj, ok := payload["mirror"].(map[string]any)
	if !ok || mirrorObj["git_sha"] != "cafebabe0123456789" || mirrorObj["ref"] != wantRef || mirrorObj["owner"] != "mirrororg" || mirrorObj["repo"] != "payment" {
		t.Fatalf("payload.mirror = %+v (full: %s)", mirrorObj, wfEv.PayloadJSON)
	}

	// Start the run and verify it can report its owned check on the changeset's patchset.
	started, err := h.WorkflowRun.StartRun(ctx, &corev1.StartWorkflowRunRequest{
		RunId:         run.ID,
		DispatcherKey: dispatchSecret,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	verdict, err := h.WorkflowRun.ReportCheck(ctx, &corev1.ReportWorkflowCheckRequest{
		RunToken: started.GetRunToken(),
		CheckKey: "external-ci",
		Status:   "passed",
		Summary:  "GitHub Actions passed",
	})
	if err != nil {
		t.Fatalf("ReportCheck: %v", err)
	}
	if verdict.GetCheckKey() != "payment/external-ci" || verdict.GetStatus() != "passed" || verdict.GetChangesetId() != cs.Id || verdict.GetPatchsetId() != ps.Id {
		t.Fatalf("reported check verdict = %+v", verdict)
	}
}

func TestSliceGitMirrorOpenPullRequestsRPCAndChangesetHydration(t *testing.T) {
	h, mirrors, _, _ := newGitMirrorHandlers(t)
	ctx := subjectCtx("user_alice")
	sliceRef := paymentRef

	// open_pull_requests requires token_secret.
	_, err := h.Slice.SetSliceGitMirror(ctx, &corev1.SetSliceGitMirrorRequest{
		Slice:            sliceRef,
		Url:              "https://github.com/acme/payment.git",
		Mode:             "follow",
		OpenPullRequests: true,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument without token_secret, got %v", err)
	}

	// Setting open_pull_requests with a token auto-enables mirror_changesets.
	saved, err := h.Slice.SetSliceGitMirror(ctx, &corev1.SetSliceGitMirrorRequest{
		Slice:            sliceRef,
		Url:              "https://github.com/acme/payment.git",
		Mode:             "follow",
		TokenSecret:      "GITHUB_MIRROR_TOKEN",
		OpenPullRequests: true,
	})
	if err != nil {
		t.Fatalf("SetSliceGitMirror(open_pull_requests): %v", err)
	}
	if !saved.GetOpenPullRequests() || !saved.GetMirrorChangesets() {
		t.Fatalf("expected open_pull_requests=true and mirror_changesets=true, got %+v", saved)
	}

	// Wire runner on Changeset service too so GetChangeset / ListChangesets / SubmitChangeset see PR metadata.
	h.Changeset.gitMirrorRunner = mirrors
	slice, err := h.Slice.Slices.Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatal(err)
	}
	refHead, err := h.Slice.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := h.Changeset.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   refHead.CommitId,
		Title:          "Land via GitHub PR",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := h.Changeset.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: refHead.CommitId,
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits:    []*corev1.FileEdit{{Op: "update", Path: "/acme/payment/a.go", BlobId: "b1", ContentHash: "sha256:h1", Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mirrors.Mirrors.EnqueueChangesetMirror(ctx, slice.Id, cs.Id, ps.Id, storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mirrors.Mirrors.FinishChangesetMirror(ctx, slice.Id, cs.Id, 1, true, "abcdef123456", ps.Id, "refs/heads/gitslice/cs-1", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := mirrors.Mirrors.SetChangesetMirrorPR(ctx, slice.Id, cs.Id, storage.GitMirrorChangesetPR{
		Number: 77,
		URL:    "https://github.com/acme/payment/pull/77",
		State:  storage.GitMirrorPRStateOpen,
	}); err != nil {
		t.Fatal(err)
	}

	gotCS, err := h.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	if gotCS.GetExternalPr().GetNumber() != 77 || gotCS.GetExternalPr().GetUrl() != "https://github.com/acme/payment/pull/77" || gotCS.GetExternalPr().GetState() != "open" {
		t.Fatalf("unexpected GetChangeset.ExternalPr: %+v", gotCS.GetExternalPr())
	}

	listed, err := h.Changeset.ListChangesets(ctx, &corev1.ListChangesetsRequest{AuthoringSlice: sliceRef})
	if err != nil {
		t.Fatalf("ListChangesets: %v", err)
	}
	foundPR := false
	for _, item := range listed.GetChangesets() {
		if item.GetId() == cs.Id && item.GetExternalPr().GetNumber() == 77 {
			foundPR = true
		}
	}
	if !foundPR {
		t.Fatalf("ListChangesets did not hydrate ExternalPr for %s", cs.Id)
	}

	// Direct submit in Land-through-GitHub follower mode returns the PR URL.
	_, err = h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "https://github.com/acme/payment/pull/77") {
		t.Fatalf("expected FailedPrecondition with PR URL, got %v", err)
	}
}

func TestPushSliceGitMirrorResetsPendingChangesetMirrors(t *testing.T) {
	h, mirrors, _, _ := newGitMirrorHandlers(t)
	ctx := subjectCtx("user_alice")

	if _, err := h.Slice.SetSliceGitMirror(ctx, &corev1.SetSliceGitMirrorRequest{
		Slice:            paymentRef,
		Url:              "https://github.com/acme/payment.git",
		MirrorChangesets: true,
	}); err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}
	slice, err := h.Slice.Slices.Resolve(ctx, paymentRef)
	if err != nil {
		t.Fatal(err)
	}

	// Create two stuck pending changeset mirror tasks: one in 1h backoff and
	// one with a stale active lease.
	if err := mirrors.Mirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_backoff", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	if err := mirrors.Mirrors.EnqueueChangesetMirror(ctx, slice.Id, "cs_leased", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
		t.Fatal(err)
	}
	claimed, err := mirrors.Mirrors.ClaimDueChangesetMirrors(ctx, 10, 30*time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("initial claim = %+v, %v", claimed, err)
	}
	if err := mirrors.Mirrors.FinishChangesetMirror(ctx, slice.Id, "cs_backoff", 1, false, "", "", "", "remote error", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if due, err := mirrors.Mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("expected 0 claimable before PushSliceGitMirror, got %+v, %v", due, err)
	}

	// Manual push (`gs slice mirror push`) must reset both pending tasks so
	// they become immediately claimable.
	if _, err := h.Slice.PushSliceGitMirror(ctx, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef}); err != nil {
		t.Fatalf("PushSliceGitMirror: %v", err)
	}
	reclaimed, err := mirrors.Mirrors.ClaimDueChangesetMirrors(ctx, 10, time.Minute)
	if err != nil || len(reclaimed) != 2 {
		t.Fatalf("expected 2 claimable after PushSliceGitMirror, got %+v, %v", reclaimed, err)
	}
	for _, task := range reclaimed {
		if task.Failures != 0 {
			t.Errorf("task %s failures = %d, want 0", task.ChangesetID, task.Failures)
		}
	}
}

func TestReconcileSliceGitMirror(t *testing.T) {
	h, r, _, _ := newGitMirrorHandlers(t)
	ctx := subjectCtx("user_alice")
	if _, err := h.Slice.SetSliceGitMirror(ctx, &corev1.SetSliceGitMirrorRequest{Slice: paymentRef, Url: "/tmp/mirror.git", TokenSecret: "GITHUB_MIRROR_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	r.Drain(ctx)
	calls := 0
	var lastMode string
	r.ReconcilePush = func(_ context.Context, in gitmirror.Reconciliation) (*corev1.ReconcileSliceGitMirrorResponse, error) {
		calls++
		lastMode = in.Mode
		if in.Target.Token != "ghp_token" || in.LastPush != "abc123" {
			t.Fatal("lost mirror settings")
		}
		if err := in.BeforePush(); err != nil {
			return nil, err
		}
		if in.PreviewID == "" {
			return &corev1.ReconcileSliceGitMirrorResponse{
				State:              gitmirror.ReconcileStateDiverged,
				TreesMatch:         true,
				PreviewId:          "snapshot",
				OverwritePreviewId: "overwrite-snapshot",
			}, nil
		}
		if in.Mode == gitmirror.ReconcileModeOverwrite && in.PreviewID == "overwrite-snapshot" {
			return &corev1.ReconcileSliceGitMirrorResponse{MarkerCommit: "sync-commit"}, nil
		}
		if in.PreviewID != "snapshot" {
			return nil, errors.New("remote error ghp_token")
		}
		return &corev1.ReconcileSliceGitMirrorResponse{MarkerCommit: "marker"}, nil
	}
	req := &corev1.ReconcileSliceGitMirrorRequest{Slice: paymentRef}
	_, err := h.Slice.ReconcileSliceGitMirror(subjectCtx("user_bob"), req)
	wantCode(t, err, codes.PermissionDenied, "writer")
	req.Apply = true
	_, err = h.Slice.ReconcileSliceGitMirror(ctx, req)
	wantCode(t, err, codes.InvalidArgument, "apply without preview")
	req.Apply = false
	req.PreviewId = "snapshot"
	_, err = h.Slice.ReconcileSliceGitMirror(ctx, req)
	wantCode(t, err, codes.InvalidArgument, "preview with apply token")
	req.PreviewId = ""
	req.Mode = "bogus"
	_, err = h.Slice.ReconcileSliceGitMirror(ctx, req)
	wantCode(t, err, codes.InvalidArgument, "invalid mode")
	req.Mode = gitmirror.ReconcileModeOverwrite
	_, err = h.Slice.ReconcileSliceGitMirror(ctx, req)
	wantCode(t, err, codes.InvalidArgument, "overwrite without apply")
	req.Mode = ""
	if calls != 0 {
		t.Fatal("invalid requests reached Git")
	}
	preview, err := h.Slice.ReconcileSliceGitMirror(ctx, req)
	if err != nil || preview.PreviewId != "snapshot" {
		t.Fatalf("preview: %v %v", preview, err)
	}
	pending := func() bool {
		m, err := h.Slice.GetSliceGitMirror(ctx, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
		if err != nil {
			t.Fatal(err)
		}
		return m.GetPending()
	}
	if pending() {
		t.Fatal("preview queued a push")
	}
	req.Apply = true
	req.PreviewId = "unknown"
	_, err = h.Slice.ReconcileSliceGitMirror(ctx, req)
	wantCode(t, err, codes.Unavailable, "unexpected Git failure")
	if strings.Contains(err.Error(), "ghp_token") || pending() {
		t.Fatal("leaked Git output or queued failed request")
	}
	req.PreviewId = preview.PreviewId
	applied, err := h.Slice.ReconcileSliceGitMirror(ctx, req)
	if err != nil || applied.MarkerCommit != "marker" || !pending() || lastMode != gitmirror.ReconcileModeMarker {
		t.Fatalf("apply: %v %v mode=%q", applied, err, lastMode)
	}
	// Overwrite mode applies with explicit mode="overwrite".
	r.Drain(ctx)
	req.Mode = gitmirror.ReconcileModeOverwrite
	req.PreviewId = "overwrite-snapshot"
	overwritten, err := h.Slice.ReconcileSliceGitMirror(ctx, req)
	if err != nil || overwritten.MarkerCommit != "sync-commit" || !pending() || lastMode != gitmirror.ReconcileModeOverwrite {
		t.Fatalf("overwrite apply: %v %v mode=%q", overwritten, err, lastMode)
	}
}

func TestReconcileBlocksFollowAndActiveMirrors(t *testing.T) {
	_, r, _, now := newGitMirrorHandlers(t)
	reached := 0
	r.ReconcilePush = func(context.Context, gitmirror.Reconciliation) (*corev1.ReconcileSliceGitMirrorResponse, error) {
		reached++
		return &corev1.ReconcileSliceGitMirrorResponse{State: gitmirror.ReconcileStateNoPriorPush}, nil
	}
	m := &storage.GitMirror{Mode: storage.GitMirrorModeFollow, LastPushedCommit: "abc123", LastError: gitmirror.ErrDiverged.Error()}
	ctx := context.Background()
	slice, err := r.Slices.Resolve(ctx, paymentRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, slice, m, "", ""); !errors.Is(err, gitmirror.ErrReconcileUnsafe) || gitMirrorProto(m, slice).Diverged {
		t.Fatalf("follow mirror: %v", err)
	}
	m.Mode = storage.GitMirrorModePush
	m.LeaseUntil = now.Add(time.Minute)
	if _, err := r.Reconcile(ctx, slice, m, "", ""); !errors.Is(err, gitmirror.ErrReconcileBusy) || !gitMirrorProto(m, slice).Diverged {
		t.Fatalf("sync in progress: %v", err)
	}
	if reached != 0 {
		t.Fatalf("ineligible mirrors reached Git %d times", reached)
	}
	// Push mirrors without a prior push can now be compared cleanly.
	m.LeaseUntil = time.Time{}
	m.LastPushedCommit = ""
	resp, err := r.Reconcile(ctx, slice, m, "", "")
	if err != nil || resp.GetState() != gitmirror.ReconcileStateNoPriorPush || reached != 1 {
		t.Fatalf("no prior push compare: %+v %v reached=%d", resp, err, reached)
	}
}

func TestSetSliceGitMirrorPausedAndDismissAlert(t *testing.T) {
	h, r, fake, _ := newGitMirrorHandlers(t)
	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")

	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice: paymentRef,
		Url:   "https://127.0.0.1/acme/payment.git",
	}); err != nil {
		t.Fatal(err)
	}
	fake.err = gitmirror.ErrDiverged
	r.Drain(alice)

	// Alert is visible in Notifications.
	listAlerts := func() []*corev1.MirrorAlert {
		t.Helper()
		resp, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{IncludeActionItems: true})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetMirrorAlerts()
	}
	if alerts := listAlerts(); len(alerts) != 1 || alerts[0].GetReason() != "diverged" || !alerts[0].GetCanCompare() {
		t.Fatalf("expected diverged alert, got %+v", alerts)
	}

	// Non-admin cannot dismiss or pause.
	_, err := h.Slice.DismissSliceGitMirrorAlert(bob, &corev1.DismissSliceGitMirrorAlertRequest{Slice: paymentRef})
	wantCode(t, err, codes.PermissionDenied, "writer dismiss")
	_, err = h.Slice.SetSliceGitMirrorPaused(bob, &corev1.SetSliceGitMirrorPausedRequest{Slice: paymentRef, Paused: true})
	wantCode(t, err, codes.PermissionDenied, "writer pause")

	// Dismissing hides the alert while keeping error visible on the mirror.
	dismissed, err := h.Slice.DismissSliceGitMirrorAlert(alice, &corev1.DismissSliceGitMirrorAlertRequest{Slice: paymentRef})
	if err != nil || !dismissed.GetAlertDismissed() || dismissed.GetLastError() == "" {
		t.Fatalf("dismissed mirror = %+v, err = %v", dismissed, err)
	}
	if alerts := listAlerts(); len(alerts) != 0 {
		t.Fatalf("expected alert hidden after dismiss, got %+v", alerts)
	}

	// A different failure category re-surfaces the alert automatically.
	fake.err = errors.New("Authentication failed for private remote")
	if err := r.Run(alice, "acme", "payment"); err == nil {
		t.Fatal("expected auth failure")
	}
	if alerts := listAlerts(); len(alerts) != 1 || alerts[0].GetReason() != "authentication" {
		t.Fatalf("expected new auth alert to re-surface, got %+v", alerts)
	}

	// Pausing stops background pushes, blocks PushSliceGitMirror, and clears inbox alerts.
	paused, err := h.Slice.SetSliceGitMirrorPaused(alice, &corev1.SetSliceGitMirrorPausedRequest{Slice: paymentRef, Paused: true})
	if err != nil || !paused.GetPaused() {
		t.Fatalf("pause mirror = %+v, err = %v", paused, err)
	}
	if alerts := listAlerts(); len(alerts) != 0 {
		t.Fatalf("expected paused mirror alert cleared, got %+v", alerts)
	}
	_, err = h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{Slice: paymentRef})
	wantCode(t, err, codes.FailedPrecondition, "push while paused")

	pushesBefore := len(fake.targets)
	r.Drain(alice)
	if len(fake.targets) != pushesBefore {
		t.Fatalf("paused mirror was pushed during Drain")
	}

	// Resuming unpauses and queues an immediate push.
	fake.err = nil
	resumed, err := h.Slice.SetSliceGitMirrorPaused(alice, &corev1.SetSliceGitMirrorPausedRequest{Slice: paymentRef, Paused: false})
	if err != nil || resumed.GetPaused() || !resumed.GetPending() {
		t.Fatalf("resume mirror = %+v, err = %v", resumed, err)
	}
	r.Drain(alice)
	if len(fake.targets) != pushesBefore+1 {
		t.Fatalf("resumed mirror did not push: before=%d after=%d", pushesBefore, len(fake.targets))
	}
	after, err := h.Slice.GetSliceGitMirror(alice, &corev1.GetSliceGitMirrorRequest{Slice: paymentRef})
	if err != nil || after.GetLastError() != "" || after.GetAlertDismissed() {
		t.Fatalf("after recovery: %+v, err=%v", after, err)
	}
}
