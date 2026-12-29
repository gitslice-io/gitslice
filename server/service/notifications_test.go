package service

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestNotificationCenterLifecycleAndUnifiedInbox(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_outsider", "outsider")
	mem.AddPersonalAccount("user_bob", "bob")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "docs"}
	mem.PutSlice(sliceRef, []string{"/acme/docs"}, "public")

	stores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Notifications: mem.Notifications,
	}
	h := New(stores, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	outsider := subjectCtx("user_outsider")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "org-beta"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/docs/README.md", "hello\n")

	// 1. Outsider proposes a draft on public slice -> owner Alice receives changeset.ci_approval_needed
	// (in addition to her own changeset.submitted notification from seeding README.md).
	outCS, _ := createStandaloneChangesetWithPatchsetForSlice(t, outsider, h, sliceRef, headCommit, "docs: fix typo", "/acme/docs/README.md", "fixed\n")

	aliceInbox, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{IncludeActionItems: true})
	if err != nil {
		t.Fatalf("alice ListNotifications: %v", err)
	}
	if aliceInbox.GetUnreadCount() != 2 || len(aliceInbox.GetNotifications()) != 2 {
		t.Fatalf("expected 2 unread notifications for alice (seed submitted + ci_approval_needed), got unread=%d items=%+v", aliceInbox.GetUnreadCount(), aliceInbox.GetNotifications())
	}
	n0 := aliceInbox.GetNotifications()[0]
	if n0.GetKind() != storage.NotificationKindChangesetCIApprovalNeeded || n0.GetActorUsername() != "outsider" || !strings.Contains(n0.GetHref(), "/cs/") {
		t.Fatalf("unexpected ci_approval_needed notification: %+v", n0)
	}
	n1 := aliceInbox.GetNotifications()[1]
	if n1.GetKind() != storage.NotificationKindChangesetSubmitted || n1.GetActorUsername() != "alice" {
		t.Fatalf("expected alice self-landed notification for seed commit, got: %+v", n1)
	}

	// 2. Alice approves CI on outsider's patchset -> outsider receives changeset.ci_approved.
	if _, err := h.Check.ApprovePatchsetCI(alice, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("ApprovePatchsetCI: %v", err)
	}

	// 3. Alice approves outsider's changeset -> outsider receives changeset.approved.
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("ApproveChangeset: %v", err)
	}

	// 4. Alice lands outsider's changeset -> both outsider and Alice receive changeset.submitted.
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}

	// Alice now has seed submitted, ci_approval_needed, and outsider's changeset.submitted.
	aliceAfterLand, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{})
	if err != nil {
		t.Fatalf("alice ListNotifications after land: %v", err)
	}
	foundOutCSLand := false
	for _, item := range aliceAfterLand.GetNotifications() {
		if item.GetKind() == storage.NotificationKindChangesetSubmitted && item.GetChangesetId() == outCS.GetId() {
			foundOutCSLand = true
		}
	}
	if !foundOutCSLand {
		t.Fatalf("expected submitter alice to receive changeset.submitted for %s, got %+v", outCS.GetId(), aliceAfterLand.GetNotifications())
	}

	// 5. Alice invites outsider to org-beta so unified inbox also surfaces pending_invitations.
	if _, err := mem.Auth.UpsertAccountInvitation(ctx, "org-beta", "user_outsider", "writer", "user_alice"); err != nil {
		t.Fatalf("UpsertAccountInvitation: %v", err)
	}

	outInbox, err := h.Notification.ListNotifications(outsider, &corev1.ListNotificationsRequest{IncludeActionItems: true})
	if err != nil {
		t.Fatalf("outsider ListNotifications: %v", err)
	}
	if outInbox.GetUnreadCount() != 3 || len(outInbox.GetNotifications()) != 3 {
		t.Fatalf("expected 3 unread notifications for outsider, got unread=%d items=%+v", outInbox.GetUnreadCount(), outInbox.GetNotifications())
	}
	if len(outInbox.GetPendingInvitations()) != 1 {
		t.Fatalf("expected 1 pending invitation in unified inbox, got %+v", outInbox.GetPendingInvitations())
	}
	if outInbox.GetActionableCount() != 4 {
		t.Fatalf("expected actionable_count=4 (3 unread + 1 invite), got %d", outInbox.GetActionableCount())
	}
	kinds := map[string]bool{}
	for _, item := range outInbox.GetNotifications() {
		kinds[item.GetKind()] = true
	}
	for _, want := range []string{
		storage.NotificationKindChangesetCIApproved,
		storage.NotificationKindChangesetApproved,
		storage.NotificationKindChangesetSubmitted,
	} {
		if !kinds[want] {
			t.Fatalf("missing notification kind %q in %+v", want, outInbox.GetNotifications())
		}
	}

	// 6. Mark single notification read.
	firstID := outInbox.GetNotifications()[0].GetId()
	marked, err := h.Notification.MarkNotificationRead(outsider, &corev1.MarkNotificationReadRequest{Id: firstID})
	if err != nil || !marked.GetRead() || marked.GetReadAt() == "" {
		t.Fatalf("MarkNotificationRead = (%+v, %v)", marked, err)
	}

	// 7. Mark all read clears remaining unread notifications, while pending invitation remains in actionable_count.
	markAllResp, err := h.Notification.MarkAllNotificationsRead(outsider, &corev1.MarkAllNotificationsReadRequest{})
	if err != nil {
		t.Fatalf("MarkAllNotificationsRead: %v", err)
	}
	if markAllResp.GetUpdatedCount() != 2 {
		t.Fatalf("MarkAllNotificationsRead updated = %d, want 2", markAllResp.GetUpdatedCount())
	}
	afterAll, err := h.Notification.ListNotifications(outsider, &corev1.ListNotificationsRequest{IncludeActionItems: true})
	if err != nil {
		t.Fatalf("ListNotifications after mark all: %v", err)
	}
	if afterAll.GetUnreadCount() != 0 || afterAll.GetActionableCount() != 1 {
		t.Fatalf("expected unread=0 actionable=1 after mark all, got unread=%d actionable=%d", afterAll.GetUnreadCount(), afterAll.GetActionableCount())
	}
}

func TestLandingNotificationsAcrossAllSubmitPaths(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	stores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Issues:        mem.Issues,
		Notifications: mem.Notifications,
	}
	h := New(stores, mem.Objects, nil, Options{
		LandQueue: LandQueueConfig{MaxBatchSize: 4, BatchWindow: -1},
	})
	t.Cleanup(func() { _ = h.Close(ctx) })

	alice := subjectCtx("user_alice")
	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/README.md", "v0\n")

	// 1. Direct self-submit via ChangesetService.SubmitChangeset.
	selfCS, _ := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "self direct land", "/acme/app/a.txt", "a\n")
	res1, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: selfCS.GetId()})
	if err != nil {
		t.Fatalf("SubmitChangeset(self): %v", err)
	}
	if cid := strings.TrimSpace(res1.GetNewRefCommitId()); cid != "" {
		headCommit = cid
	} else if cid := strings.TrimSpace(res1.GetCommitId()); cid != "" {
		headCommit = cid
	}

	// 2. Self-submit via LandQueue.
	queueCS, queuePS := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "self land queue", "/acme/app/b.txt", "b\n")
	if _, err := h.LandQueue.Submit(alice, queueCS.GetId(), queuePS.GetId()); err != nil {
		t.Fatalf("LandQueue.Submit: %v", err)
	}
	entry, err := h.LandQueue.Wait(alice, queueCS.GetId())
	if err != nil || entry.State != LandStateLanded {
		t.Fatalf("LandQueue.Wait = (%+v, %v), want landed", entry, err)
	}
	if strings.TrimSpace(entry.CommitID) != "" {
		headCommit = entry.CommitID
	}

	// 3. Self-submit via ChangesetStackService.SubmitStack (also verifies Fixes #N issue auto-close).
	iss, err := h.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
		Slice: sliceRef,
		Title: "Close on stack submit",
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	stack, err := h.Stack.CreateStack(alice, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   headCommit,
		Title:          "Test stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	stackCS, err := h.Stack.AddStackEntry(alice, &corev1.AddStackEntryRequest{
		StackId:     stack.GetId(),
		Title:       "stack entry fixes issue",
		Description: "Fixes #1",
	})
	if err != nil {
		t.Fatalf("AddStackEntry: %v", err)
	}
	_, _ = uploadSliceFileEdit(t, alice, h, sliceRef, stackCS.GetId(), headCommit, "/acme/app/c.txt", "c\n")
	stackRes, err := h.Stack.SubmitStack(alice, &corev1.SubmitStackRequest{StackId: stack.GetId()})
	if err != nil || stackRes.GetStatus() != "submitted" {
		t.Fatalf("SubmitStack = (%+v, %v), want submitted", stackRes, err)
	}
	if cid := strings.TrimSpace(stackRes.GetResults()[0].GetCommitId()); cid != "" {
		headCommit = cid
	}
	gotIss, err := h.Issue.GetIssue(alice, &corev1.GetIssueRequest{Slice: sliceRef, Number: iss.GetNumber()})
	if err != nil || gotIss.GetStatus() != "closed" {
		t.Fatalf("expected stack submit to close fixed issue #1, got status=%q err=%v", gotIss.GetStatus(), err)
	}

	// 4. External merge via ChangesetService.NotifyExternalSubmitted (wired to gitmirror.Runner).
	extCS, _ := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "external pr merge", "/acme/app/d.txt", "d\n")
	transitioned, err := mem.Changesets.MarkSubmittedFromExternal(ctx, extCS.GetId(), headCommit)
	if err != nil || !transitioned {
		t.Fatalf("MarkSubmittedFromExternal = (%v, %v), want (true, nil)", transitioned, err)
	}
	h.Changeset.NotifyExternalSubmitted(ctx, extCS.GetId())

	// Verify seed + all 4 landing paths produced changeset.submitted bell notifications for Alice.
	inbox, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{Limit: 20})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	if inbox.GetUnreadCount() != 5 || len(inbox.GetNotifications()) != 5 {
		t.Fatalf("expected 5 landing notifications for alice across seed + 4 paths (slice=%s), got unread=%d items=%+v", slice.GetId(), inbox.GetUnreadCount(), inbox.GetNotifications())
	}
	byCS := map[string]*corev1.Notification{}
	for _, n := range inbox.GetNotifications() {
		if n.GetKind() != storage.NotificationKindChangesetSubmitted {
			t.Fatalf("unexpected notification kind: %+v", n)
		}
		byCS[n.GetChangesetId()] = n
	}
	for _, id := range []string{selfCS.GetId(), queueCS.GetId(), stackCS.GetId(), extCS.GetId()} {
		if byCS[id] == nil {
			t.Fatalf("missing changeset.submitted notification for changeset %s in %+v", id, inbox.GetNotifications())
		}
	}
	if !strings.HasSuffix(byCS[extCS.GetId()].GetTitle(), " landed") || strings.HasPrefix(byCS[extCS.GetId()].GetTitle(), " ") {
		t.Fatalf("unexpected external landing notification title: %q", byCS[extCS.GetId()].GetTitle())
	}
}

func uploadSliceFileEdit(t *testing.T, ctx context.Context, h *Handlers, sliceRef *corev1.SliceRef, csID, baseCommitID, path, content string) (*corev1.Patchset, string) {
	t.Helper()
	blobResp, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Slice: sliceRef,
		Data:  []byte(content),
	})
	if err != nil {
		t.Fatalf("UploadBlob(%s): %v", path, err)
	}
	ps, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csID,
		BaseCommitId: baseCommitID,
		FileEdits: []*corev1.FileEdit{{
			Path:        path,
			Op:          "upsert",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(%s): %v", path, err)
	}
	return ps, blobResp.GetBlobId()
}
