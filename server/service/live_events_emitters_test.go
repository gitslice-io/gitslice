package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func newLiveEmitterTestEnv(t *testing.T, opts Options) (*memory.Stores, *Handlers, *corev1.SliceRef) {
	t.Helper()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddAccountRole("user_bob", "acme", "writer")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Issues:        mem.Issues,
		Releases:      mem.Releases,
		Notifications: mem.Notifications,
	}, mem.Objects, nil, opts)
	t.Cleanup(func() {
		_ = h.Close(context.Background())
	})
	return mem, h, sliceRef
}

func waitWatchSignal(t *testing.T, ch <-chan notification.WatchSignal, desc string, match func(notification.WatchSignal) bool) notification.WatchSignal {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case sig := <-ch:
			if match(sig) {
				return sig
			}
		case <-deadline:
			t.Fatalf("timed out waiting for WatchHub signal: %s", desc)
		}
	}
}

func assertNoWatchSignal(t *testing.T, ch <-chan notification.WatchSignal, desc string, wait time.Duration) {
	t.Helper()
	select {
	case sig := <-ch:
		t.Fatalf("unexpected WatchHub signal for %s: %+v", desc, sig)
	case <-time.After(wait):
	}
}

func drainWatchSignals(ch <-chan notification.WatchSignal) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestLiveEventsEmitters_ChangesetsReviewsAndLandQueue(t *testing.T) {
	mem, h, sliceRef := newLiveEmitterTestEnv(t, Options{
		LandQueue: LandQueueConfig{
			BatchWindow: 500 * time.Millisecond,
		},
	})
	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")

	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/README.md", "v1\n")

	// Create an open issue so submit auto-close emission is verified too.
	iss, err := h.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
		Slice: sliceRef,
		Title: "Fix readme",
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	sliceCh, cancelSlice := h.watch.Subscribe("slice:acme/app")
	defer cancelSlice()

	// 1. CreateChangeset emits slice changeset.updated.
	cs, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   headCommit,
		Title:          "feat: update readme (Fixes #1)",
		Description:    "Fixes #1",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CreateChangeset", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs.GetId()
	})

	csCh, cancelCS := h.watch.Subscribe("cs:" + cs.GetId())
	defer cancelCS()

	// 2. UpdateChangeset (add patchset) emits on both slice and cs topics.
	upload, err := h.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{Data: []byte("v2\n"), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	ps, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{{
			Path:        "/acme/app/README.md",
			Op:          "upsert",
			BlobId:      upload.GetBlobId(),
			ContentHash: upload.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "UpdateChangeset slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "UpdateChangeset cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	// 3. UpdateChangesetInfo emits on both slice and cs topics.
	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	newTitle := "feat: refined readme (Fixes #1)"
	if _, err := h.Changeset.UpdateChangesetInfo(alice, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.GetId(),
		Title:       &newTitle,
	}); err != nil {
		t.Fatalf("UpdateChangesetInfo: %v", err)
	}
	waitWatchSignal(t, sliceCh, "UpdateChangesetInfo slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "UpdateChangesetInfo cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	// 4. Reviews: CreateReviewThread, ReplyReviewThread, SetReviewThreadStatus, SubmitChangesetReview.
	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	th, err := h.Changeset.CreateReviewThread(bob, &corev1.CreateReviewThreadRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/README.md",
		Side:        "new",
		StartLine:   1,
		EndLine:     1,
		Body:        "looks good",
	})
	if err != nil {
		t.Fatalf("CreateReviewThread: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CreateReviewThread slice", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "CreateReviewThread cs", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated"
	})

	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	if _, err := h.Changeset.ReplyReviewThread(alice, &corev1.ReplyReviewThreadRequest{
		ChangesetId: cs.GetId(),
		ThreadId:    th.GetId(),
		Body:        "thanks!",
	}); err != nil {
		t.Fatalf("ReplyReviewThread: %v", err)
	}
	waitWatchSignal(t, sliceCh, "ReplyReviewThread slice", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "ReplyReviewThread cs", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated"
	})

	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	if _, err := h.Changeset.SetReviewThreadStatus(alice, &corev1.SetReviewThreadStatusRequest{
		ChangesetId: cs.GetId(),
		ThreadId:    th.GetId(),
		Status:      "resolved",
	}); err != nil {
		t.Fatalf("SetReviewThreadStatus: %v", err)
	}
	waitWatchSignal(t, sliceCh, "SetReviewThreadStatus slice", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "SetReviewThreadStatus cs", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated"
	})

	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	rev, err := h.Changeset.SubmitChangesetReview(bob, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.GetId(),
		Verdict:     "approved",
		Body:        "ship it",
	})
	if err != nil {
		t.Fatalf("SubmitChangesetReview: %v", err)
	}
	if rev.GetId() == "" {
		t.Fatal("expected review id")
	}
	waitWatchSignal(t, sliceCh, "SubmitChangesetReview slice", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "SubmitChangesetReview cs", func(s notification.WatchSignal) bool {
		return s.Kind == "review.updated"
	})

	// 5. ApproveChangeset emits on slice and cs topics.
	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{
		ChangesetId: cs.GetId(),
	}); err != nil {
		t.Fatalf("ApproveChangeset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "ApproveChangeset slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs.GetId()
	})
	waitWatchSignal(t, csCh, "ApproveChangeset cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	// 6. SubmitChangeset emits changeset.updated AND auto-closes linked issue #1 -> issue.updated.
	drainWatchSignals(sliceCh)
	drainWatchSignals(csCh)
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	}); err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}
	var gotCS, gotIssue bool
	deadline := time.After(2 * time.Second)
	for !(gotCS && gotIssue) {
		select {
		case sig := <-sliceCh:
			if sig.Kind == "changeset.updated" && sig.EntityID == cs.GetId() {
				gotCS = true
			}
			if sig.Kind == "issue.updated" && sig.EntityID == "1" {
				gotIssue = true
			}
		case <-deadline:
			t.Fatalf("SubmitChangeset slice signals incomplete: gotCS=%v gotIssue=%v (issue #%d)", gotCS, gotIssue, iss.GetNumber())
		}
	}
	waitWatchSignal(t, csCh, "SubmitChangeset cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	// 7. AbandonChangeset emits on slice and cs topics.
	ref, err := mem.Repository.GetRef(alice, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs2, _ := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, ref.GetCommitId(), "feat: abandon me", "/acme/app/b.txt", "b\n")
	cs2Ch, cancelCS2 := h.watch.Subscribe("cs:" + cs2.GetId())
	defer cancelCS2()
	drainWatchSignals(sliceCh)
	drainWatchSignals(cs2Ch)
	if _, err := h.Changeset.AbandonChangeset(alice, &corev1.AbandonChangesetRequest{
		ChangesetId: cs2.GetId(),
	}); err != nil {
		t.Fatalf("AbandonChangeset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "AbandonChangeset slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs2.GetId()
	})
	waitWatchSignal(t, cs2Ch, "AbandonChangeset cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	// 8. LandQueue enqueue + cancel emits changeset.updated on slice and cs topics.
	cs3, ps3 := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, ref.GetCommitId(), "feat: land queue", "/acme/app/c.txt", "c\n")
	cs3Ch, cancelCS3 := h.watch.Subscribe("cs:" + cs3.GetId())
	defer cancelCS3()
	drainWatchSignals(sliceCh)
	drainWatchSignals(cs3Ch)
	if _, err := h.Changeset.EnqueueLand(alice, &corev1.EnqueueLandRequest{
		ChangesetId:               cs3.GetId(),
		ExpectedCurrentPatchsetId: ps3.GetId(),
	}); err != nil {
		t.Fatalf("EnqueueLand: %v", err)
	}
	waitWatchSignal(t, sliceCh, "EnqueueLand slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs3.GetId()
	})
	waitWatchSignal(t, cs3Ch, "EnqueueLand cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})

	drainWatchSignals(sliceCh)
	drainWatchSignals(cs3Ch)
	if _, err := h.Changeset.CancelLand(alice, &corev1.CancelLandRequest{
		ChangesetId: cs3.GetId(),
	}); err != nil {
		t.Fatalf("CancelLand: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CancelLand slice", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated" && s.EntityID == cs3.GetId()
	})
	waitWatchSignal(t, cs3Ch, "CancelLand cs", func(s notification.WatchSignal) bool {
		return s.Kind == "changeset.updated"
	})
}

func TestLiveEventsEmitters_Issues(t *testing.T) {
	_, h, sliceRef := newLiveEmitterTestEnv(t, Options{})
	alice := subjectCtx("user_alice")

	sliceCh, cancel := h.watch.Subscribe("slice:acme/app")
	defer cancel()

	// CreateIssue
	iss, err := h.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
		Slice: sliceRef,
		Title: "Live issue",
		Body:  "initial body",
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CreateIssue", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})

	// UpdateIssue
	newTitle := "Live issue updated"
	newStatus := "closed"
	if _, err := h.Issue.UpdateIssue(alice, &corev1.UpdateIssueRequest{
		Id:           iss.GetId(),
		Title:        &newTitle,
		Status:       &newStatus,
		UpdateLabels: true,
		Labels:       []string{"bug"},
	}); err != nil {
		t.Fatalf("UpdateIssue: %v", err)
	}
	waitWatchSignal(t, sliceCh, "UpdateIssue", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})

	// CreateIssueComment
	if _, err := h.Issue.CreateIssueComment(alice, &corev1.CreateIssueCommentRequest{
		IssueId: iss.GetId(),
		Body:    "comment body",
	}); err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CreateIssueComment", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})

	// Claim / Renew / Release
	reopen := "open"
	if _, err := h.Issue.UpdateIssue(alice, &corev1.UpdateIssueRequest{
		Id:     iss.GetId(),
		Status: &reopen,
	}); err != nil {
		t.Fatalf("reopen issue: %v", err)
	}
	drainWatchSignals(sliceCh)

	if _, err := h.Issue.ClaimIssue(alice, &corev1.ClaimIssueRequest{IssueId: iss.GetId()}); err != nil {
		t.Fatalf("ClaimIssue: %v", err)
	}
	waitWatchSignal(t, sliceCh, "ClaimIssue", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})

	if _, err := h.Issue.RenewIssueClaim(alice, &corev1.RenewIssueClaimRequest{IssueId: iss.GetId()}); err != nil {
		t.Fatalf("RenewIssueClaim: %v", err)
	}
	waitWatchSignal(t, sliceCh, "RenewIssueClaim", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})

	if _, err := h.Issue.ReleaseIssueClaim(alice, &corev1.ReleaseIssueClaimRequest{IssueId: iss.GetId()}); err != nil {
		t.Fatalf("ReleaseIssueClaim: %v", err)
	}
	waitWatchSignal(t, sliceCh, "ReleaseIssueClaim", func(s notification.WatchSignal) bool {
		return s.Kind == "issue.updated" && s.EntityID == "1"
	})
}

func TestLiveEventsEmitters_Releases(t *testing.T) {
	mem, h, sliceRef := newLiveEmitterTestEnv(t, Options{})
	alice := subjectCtx("user_alice")
	commitID := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/main.go", "package main\n")

	sliceCh, cancel := h.watch.Subscribe("slice:acme/app")
	defer cancel()

	// CreateRelease
	rel, err := h.Release.CreateRelease(alice, &corev1.CreateReleaseRequest{
		Slice:    sliceRef,
		TagName:  "v1.0.0",
		CommitId: commitID,
		Title:    "v1.0.0",
	})
	if err != nil {
		t.Fatalf("CreateRelease: %v", err)
	}
	waitWatchSignal(t, sliceCh, "CreateRelease", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})

	// UpdateRelease
	title := "v1.0.0 updated"
	if _, err := h.Release.UpdateRelease(alice, &corev1.UpdateReleaseRequest{
		Id:    rel.GetId(),
		Title: &title,
	}); err != nil {
		t.Fatalf("UpdateRelease: %v", err)
	}
	waitWatchSignal(t, sliceCh, "UpdateRelease", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})

	// UploadReleaseAsset (RPC)
	asset, err := h.Release.UploadReleaseAsset(alice, &corev1.UploadReleaseAssetRequest{
		ReleaseId:   rel.GetId(),
		Name:        "app.tar.gz",
		ContentType: "application/gzip",
		Data:        []byte("tarball-bytes"),
	})
	if err != nil {
		t.Fatalf("UploadReleaseAsset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "UploadReleaseAsset", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})

	// ServeAssetHTTP PUT upload
	req := httptest.NewRequest(http.MethodPut, "/v1/releases/"+rel.GetId()+"/assets/checksums.txt", bytes.NewBufferString("abc  app.tar.gz\n")).WithContext(alice)
	rec := httptest.NewRecorder()
	h.Release.ServeAssetHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("ServeAssetHTTP PUT = %d: %s", rec.Code, rec.Body.String())
	}
	waitWatchSignal(t, sliceCh, "ServeAssetHTTP PUT", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})

	// DeleteReleaseAsset
	if _, err := h.Release.DeleteReleaseAsset(alice, &corev1.DeleteReleaseAssetRequest{
		ReleaseId: rel.GetId(),
		AssetId:   asset.GetId(),
	}); err != nil {
		t.Fatalf("DeleteReleaseAsset: %v", err)
	}
	waitWatchSignal(t, sliceCh, "DeleteReleaseAsset", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})

	// DeleteRelease
	if _, err := h.Release.DeleteRelease(alice, &corev1.DeleteReleaseRequest{
		Id: rel.GetId(),
	}); err != nil {
		t.Fatalf("DeleteRelease: %v", err)
	}
	waitWatchSignal(t, sliceCh, "DeleteRelease", func(s notification.WatchSignal) bool {
		return s.Kind == "release.updated" && s.EntityID == rel.GetId()
	})
}

func TestLiveEventsEmitters_GitMirrors(t *testing.T) {
	now := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")
	mem.GitMirrors.Now = func() time.Time { return now }

	fakePush := &fakeMirrorPush{}
	mirrors := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return now },
	}
	mirrors.SetPusher(GitMirrorPusher(fakePush.push), nil)

	h := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, mem.Objects, nil, Options{
		GitMirrors: mirrors,
	})
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	alice := subjectCtx("user_alice")
	sliceCh, cancel := h.watch.Subscribe("slice:acme/app")
	defer cancel()

	// SetSliceGitMirror
	if _, err := h.Slice.SetSliceGitMirror(alice, &corev1.SetSliceGitMirrorRequest{
		Slice: sliceRef,
		Url:   "https://127.0.0.1/acme/app.git",
	}); err != nil {
		t.Fatalf("SetSliceGitMirror: %v", err)
	}
	waitWatchSignal(t, sliceCh, "SetSliceGitMirror", func(s notification.WatchSignal) bool {
		return s.Kind == "mirror.updated"
	})

	// PushSliceGitMirror
	if _, err := h.Slice.PushSliceGitMirror(alice, &corev1.PushSliceGitMirrorRequest{
		Slice: sliceRef,
	}); err != nil {
		t.Fatalf("PushSliceGitMirror: %v", err)
	}
	waitWatchSignal(t, sliceCh, "PushSliceGitMirror", func(s notification.WatchSignal) bool {
		return s.Kind == "mirror.updated"
	})

	// Runner.Run push success -> FinishGitMirror -> OnMirrorUpdated -> mirror.updated.
	if err := mirrors.Run(alice, "acme", "app"); err != nil {
		t.Fatalf("mirrors.Run(ok): %v", err)
	}
	waitWatchSignal(t, sliceCh, "mirrors.Run ok", func(s notification.WatchSignal) bool {
		return s.Kind == "mirror.updated"
	})

	// Runner.Run push failure -> FinishGitMirror -> OnMirrorUpdated -> mirror.updated.
	fakePush.err = errors.New("remote rejected")
	if err := mirrors.Run(alice, "acme", "app"); err == nil {
		t.Fatal("expected mirrors.Run failure")
	}
	waitWatchSignal(t, sliceCh, "mirrors.Run err", func(s notification.WatchSignal) bool {
		return s.Kind == "mirror.updated"
	})
	fakePush.err = nil

	// A live action item is delivered once per affected mirror, independent of
	// the activity read cursor. Transient failures do not create a badge.
	mem.AddAccountRole("user_admin", "acme", "admin")
	mem.AddAccountRole("user_writer", "acme", "writer")
	user, cancelUser := h.watch.Subscribe("subj:user_alice")
	defer cancelUser()
	admin, cancelAdmin := h.watch.Subscribe("subj:user_admin")
	defer cancelAdmin()
	writer, cancelWriter := h.watch.Subscribe("subj:user_writer")
	defer cancelWriter()
	check := func(subject string, include bool, reason string) {
		t.Helper()
		got, err := h.Notification.ListNotifications(subjectCtx(subject), &corev1.ListNotificationsRequest{IncludeActionItems: include})
		if err != nil {
			t.Fatal(err)
		}
		if reason == "" {
			if len(got.MirrorAlerts) != 0 || got.ActionableCount != 0 {
				t.Fatalf("unexpected alert for %s: %v", subject, got)
			}
			return
		}
		if len(got.MirrorAlerts) != 1 || got.ActionableCount != 1 || got.UnreadCount != 0 {
			t.Fatalf("expected one action: %v", got)
		}
		alert := got.MirrorAlerts[0]
		if alert.GetSlice().GetAccount() != "acme" || alert.GetSlice().GetSlice() != "app" || alert.Reason != reason || alert.CanCompare != (reason == "diverged") {
			t.Fatalf("alert: %v", alert)
		}
	}
	generic := func(sig notification.WatchSignal) bool {
		return sig.Kind == "notification.updated" && sig.EntityID == ""
	}
	check("user_alice", true, "")
	fakePush.err = gitmirror.ErrDiverged
	for i := 0; i < 2; i++ {
		if err := mirrors.Run(alice, "acme", "app"); err == nil {
			t.Fatal("expected divergence")
		}
		check("user_alice", true, "diverged")
	}
	waitWatchSignal(t, user, "owner inbox", generic)
	waitWatchSignal(t, admin, "admin inbox", generic)
	select {
	case <-user:
		t.Fatal("repeated failure woke owner again")
	default:
	}
	select {
	case <-writer:
		t.Fatal("writer woke for owner-only alert")
	default:
	}
	check("user_admin", true, "diverged")
	check("user_writer", true, "")
	check("user_alice", false, "")
	scoped := authctx.WithPrincipal(context.Background(), authctx.Principal{SubjectID: "user_alice", KeyID: "scoped", HasSliceScope: true, SliceIDs: []string{"unrelated"}})
	if got, err := h.Notification.ListNotifications(scoped, &corev1.ListNotificationsRequest{IncludeActionItems: true}); err != nil || len(got.MirrorAlerts) > 0 {
		t.Fatalf("scoped key received account alerts: %v %v", got, err)
	}
	mem.AddAccountRole("user_admin", "acme", "writer")
	check("user_admin", true, "")
	fakePush.err = nil
	if err := mirrors.Run(alice, "acme", "app"); err != nil {
		t.Fatal(err)
	}
	waitWatchSignal(t, user, "recovery", generic)
	check("user_alice", true, "")
	fakePush.err = errors.New("Authentication failed for private remote")
	if err := mirrors.Run(alice, "acme", "app"); err == nil {
		t.Fatal("expected authentication failure")
	}
	check("user_alice", true, "authentication")
	if _, err := h.Slice.DeleteSliceGitMirror(alice, &corev1.DeleteSliceGitMirrorRequest{Slice: sliceRef}); err != nil {
		t.Fatal(err)
	}
	check("user_alice", true, "")

	// Verify gitcompat.MirrorTarget import stays used cleanly via fakeMirrorPush.
	if len(fakePush.targets) == 0 || fakePush.targets[0].URL == "" {
		t.Fatalf("expected mirror push target recorded, got %+v", fakePush.targets)
	}
	_ = gitcompat.MirrorTarget{}

	// DeleteSliceGitMirror
	if _, err := h.Slice.DeleteSliceGitMirror(alice, &corev1.DeleteSliceGitMirrorRequest{
		Slice: sliceRef,
	}); err != nil {
		t.Fatalf("DeleteSliceGitMirror: %v", err)
	}
	waitWatchSignal(t, sliceCh, "DeleteSliceGitMirror", func(s notification.WatchSignal) bool {
		return s.Kind == "mirror.updated"
	})
}

func TestLiveEventsEmitters_Runners(t *testing.T) {
	_, h, sliceRef := newLiveEmitterTestEnv(t, Options{})
	alice := subjectCtx("user_alice")

	aliceRunnersCh, cancelAlice := h.watch.Subscribe("runners:alice")
	defer cancelAlice()
	acmeRunnersCh, cancelAcme := h.watch.Subscribe("runners:acme")
	defer cancelAcme()

	// 1. StandbyPoll registers runner -> emits runner.updated.
	cacheUsed1 := int64(100)
	poll1, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "t420",
		Runtime: workflowRunnerRuntime,
		Version: "v0.1.0",
		Metadata: &corev1.RunnerMetadata{
			Os:                  "linux",
			Arch:                "amd64",
			Concurrency:         4,
			CheckCacheUsedBytes: &cacheUsed1,
		},
	})
	if err != nil {
		t.Fatalf("StandbyPoll(1): %v", err)
	}
	runnerID := poll1.GetRunnerId()
	waitWatchSignal(t, aliceRunnersCh, "StandbyPoll first register", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	// 2. Identical immediate StandbyPoll is throttled (no noisy flood).
	if _, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "t420",
		Runtime: workflowRunnerRuntime,
		Version: "v0.1.0",
		Metadata: &corev1.RunnerMetadata{
			Os:                  "linux",
			Arch:                "amd64",
			Concurrency:         4,
			CheckCacheUsedBytes: &cacheUsed1,
		},
	}); err != nil {
		t.Fatalf("StandbyPoll(2): %v", err)
	}
	assertNoWatchSignal(t, aliceRunnersCh, "unchanged StandbyPoll throttle", 80*time.Millisecond)

	// 3. StandbyPoll with cache usage change emits immediately!
	cacheUsed2 := int64(512)
	if _, err := h.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "t420",
		Runtime: workflowRunnerRuntime,
		Version: "v0.1.0",
		Metadata: &corev1.RunnerMetadata{
			Os:                  "linux",
			Arch:                "amd64",
			Concurrency:         4,
			CheckCacheUsedBytes: &cacheUsed2,
		},
	}); err != nil {
		t.Fatalf("StandbyPoll(3): %v", err)
	}
	waitWatchSignal(t, aliceRunnersCh, "StandbyPoll metadata change", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	// 4. SetRunnerLabels emits runner.updated.
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: runnerID,
		Labels:   []string{"deploy", "gpu"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	waitWatchSignal(t, aliceRunnersCh, "SetRunnerLabels", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	// 5. RenameRunner emits runner.updated.
	if _, err := h.Runner.RenameRunner(alice, &corev1.RenameRunnerRequest{
		RunnerId:    runnerID,
		DisplayName: "T420 Build Box",
	}); err != nil {
		t.Fatalf("RenameRunner: %v", err)
	}
	waitWatchSignal(t, aliceRunnersCh, "RenameRunner", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	// 6. ExposeRunner + SetAccountRunnerPool fan out to acme too.
	if _, err := h.Runner.ExposeRunner(alice, &corev1.ExposeRunnerRequest{
		RunnerId: runnerID,
		Slice:    sliceRef,
	}); err != nil {
		t.Fatalf("ExposeRunner: %v", err)
	}
	waitWatchSignal(t, aliceRunnersCh, "ExposeRunner alice", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})
	waitWatchSignal(t, acmeRunnersCh, "ExposeRunner acme", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	if _, err := h.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account:  "acme",
		RunnerId: runnerID,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}
	waitWatchSignal(t, acmeRunnersCh, "SetAccountRunnerPool acme", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})

	// 7. UnexposeRunner emits runner.updated.
	drainWatchSignals(aliceRunnersCh)
	if _, err := h.Runner.UnexposeRunner(alice, &corev1.UnexposeRunnerRequest{
		RunnerId: runnerID,
		Slice:    sliceRef,
	}); err != nil {
		t.Fatalf("UnexposeRunner: %v", err)
	}
	waitWatchSignal(t, aliceRunnersCh, "UnexposeRunner", func(s notification.WatchSignal) bool {
		return s.Kind == "runner.updated" && s.EntityID == runnerID
	})
}

func TestLiveEventsEmitters_WorkflowsAndRunLogs(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Runners:    mem.Runners,
		Objects:    mem.Objects,
	}, WorkflowEngineOptions{
		DispatchSecret:  "disp-secret-key",
		TokenKey:        []byte("0123456789abcdef0123456789abcdef"),
		CallbackBaseURL: "https://api.example.test",
	})

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
	}, mem.Objects, nil, Options{
		WorkflowEngine: engine,
	})
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	alice := subjectCtx("user_alice")
	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/README.md", "hi\n")

	acctWfCh, cancelAcctWf := h.watch.Subscribe("acctwf:acme")
	defer cancelAcctWf()

	// Seed a hosted bash workflow run so StartRun / AppendRunLog / FinishRun exercise live emitters.
	wf := workflowspec.CompiledWorkflow{
		ID:           "app/deploy",
		Account:      "acme",
		Folder:       "/acme/app",
		LocalName:    "deploy",
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassHosted},
		Bash:         &workflowspec.BashSpec{Run: "echo hello"},
		Enabled:      true,
	}
	specJSON, err := json.Marshal(wf)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	const revDigest = "sha256:live_deploy_rev"
	if err := mem.Workflows.PutRevision(alice, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        "acme",
		WorkflowID:       wf.ID,
		CompiledSpecJSON: string(specJSON),
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	if _, _, err := mem.Workflows.IngestDeduplicatedEvent(alice, storage.WorkflowEventRecord{
		ID:          "wev_live_1",
		AccountID:   "acme",
		Kind:        "manual",
		RootEventID: "wev_live_1",
		TrustLevel:  "trusted",
		CommitID:    headCommit,
		PayloadJSON: "{}",
		CreatedAt:   time.Now().UTC(),
	}, wf.ID, "manual", "manual:live_1", time.Hour); err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	inv, _, err := mem.Workflows.CreateOrGetInvocation(alice, storage.WorkflowInvocationRecord{
		ID:             "winv_live_1",
		AccountID:      "acme",
		WorkflowID:     wf.ID,
		EventID:        "wev_live_1",
		InvocationKey:  "inv:live_1",
		RevisionDigest: revDigest,
		AttemptsUsed:   1,
		MaxAttempts:    1,
		TrustLevel:     "trusted",
		Status:         "active",
	})
	if err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	const runID = "wrun_live_1"
	if err := h.Workflow.Workflows.CreateRootRun(alice, storage.WorkflowRunRecord{
		ID:                 runID,
		AccountID:          "acme",
		WorkflowID:         wf.ID,
		InvocationID:       inv.ID,
		ParentScopeID:      "root",
		RootRunID:          runID,
		ScopeKey:           "root",
		IsRoot:             true,
		Attempt:            1,
		ExecutionEpoch:     1,
		Folder:             "/acme/app",
		Action:             "bash",
		EventID:            "wev_live_1",
		EventKind:          "manual",
		DefinitionCommitID: headCommit,
		CommitID:           headCommit,
		Phase:              "queued",
		Conclusion:         "none",
		ExecutionTarget:    "hosted",
		TrustClass:         string(workflowspec.TrustClassHosted),
		CreatedAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}

	runCh, cancelRun := h.watch.Subscribe("wrun:" + runID)
	defer cancelRun()
	runLogCh, cancelRunLog := h.watch.Subscribe("runlog:" + runID)
	defer cancelRunLog()

	// 1. StartRun emits run.updated on wrun:<runID> and account.workflows.updated on acctwf:acme.
	drainWatchSignals(acctWfCh)
	drainWatchSignals(runCh)
	startResp, err := h.WorkflowRun.StartRun(alice, &corev1.StartWorkflowRunRequest{
		DispatcherKey: "disp-secret-key",
		RunId:         runID,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	waitWatchSignal(t, runCh, "StartRun wrun", func(s notification.WatchSignal) bool {
		return s.Kind == "run.updated" && s.RunID == runID
	})
	waitWatchSignal(t, acctWfCh, "StartRun acctwf", func(s notification.WatchSignal) bool {
		return s.Kind == "account.workflows.updated" && s.RunID == runID
	})

	// 2. AppendRunLog emits run.log on runlog:<runID> with seq and chunk.
	if _, err := h.WorkflowRun.AppendRunLog(alice, &corev1.AppendWorkflowRunLogRequest{
		RunToken: startResp.GetRunToken(),
		Lines: []*corev1.WorkflowRunLogLine{
			{Stream: "stdout", Text: "building image...\n"},
		},
	}); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
	logSig := waitWatchSignal(t, runLogCh, "AppendRunLog run.log", func(s notification.WatchSignal) bool {
		return s.Kind == "run.log" && s.RunID == runID && s.Chunk == "building image...\n"
	})
	if logSig.LogSeq <= 0 {
		t.Fatalf("expected positive log seq, got %d", logSig.LogSeq)
	}

	// 3. FinishRun emits run.updated and account.workflows.updated.
	drainWatchSignals(acctWfCh)
	drainWatchSignals(runCh)
	if _, err := h.WorkflowRun.FinishRun(alice, &corev1.FinishWorkflowRunRequest{
		RunToken:   startResp.GetRunToken(),
		Conclusion: "success",
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	waitWatchSignal(t, runCh, "FinishRun wrun", func(s notification.WatchSignal) bool {
		return s.Kind == "run.updated" && s.RunID == runID
	})
	waitWatchSignal(t, acctWfCh, "FinishRun acctwf", func(s notification.WatchSignal) bool {
		return s.Kind == "account.workflows.updated" && s.RunID == runID
	})

	// 4. Runner WorkflowRunUpdate log append and finalization emit run.log and run.updated.
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "feat: runner log", "/acme/app/README.md", "v2\n")
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "alice",
		Name:      "log-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	runnerRun := seedWatchWorkflowRun(t, alice, h.Workflow.Workflows, "live_runner_log", "acme", "/acme/app", "app/test", cs.GetId(), ps.GetId(), "queued")
	claimed, _, err := h.Workflow.Workflows.ClaimRunnerRun(alice, runnerRun.ID, runner.GetId(), storage.InstanceKey(runner.GetId(), "inst-log"), "wls_live_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}
	runnerLogCh, cancelRunnerLog := h.watch.Subscribe("runlog:" + runnerRun.ID)
	defer cancelRunnerLog()
	csRunCh, cancelCSRun := h.watch.Subscribe("cs:" + cs.GetId())
	defer cancelCSRun()

	conn := &runnerhub.DaemonConn{
		DaemonID: runner.GetId(),
		Instance: storage.InstanceKey(runner.GetId(), "inst-log"),
		Send:     make(chan *corev1.ServerMessage, 8),
		Done:     make(chan struct{}),
	}
	h.Runner.handleWorkflowRunUpdate(alice, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          runnerRun.ID,
		ExecutionEpoch: int32(claimed.ExecutionEpoch),
		ClientSeq:      1,
		Stream:         "stdout",
		LogChunk:       "PASS ok ./app\n",
	})
	waitWatchSignal(t, runnerLogCh, "runner run log", func(s notification.WatchSignal) bool {
		return s.Kind == "run.log" && s.RunID == runnerRun.ID && s.LogSeq == 1 && s.Chunk == "PASS ok ./app\n"
	})

	drainWatchSignals(csRunCh)
	h.Runner.handleWorkflowRunUpdate(alice, runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          runnerRun.ID,
		ExecutionEpoch: int32(claimed.ExecutionEpoch),
		ClientSeq:      2,
		Conclusion:     "success",
		ExitCode:       0,
		Final:          true,
	})
	waitWatchSignal(t, csRunCh, "runner run finalized on cs", func(s notification.WatchSignal) bool {
		return s.Kind == "run.updated" && s.RunID == runnerRun.ID
	})
}
