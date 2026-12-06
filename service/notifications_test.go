package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
	}
	h := New(stores, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	outsider := subjectCtx("user_outsider")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "org-beta"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/docs/README.md", "hello\n")

	// 1. Outsider proposes a draft on public slice -> owner Alice receives changeset.ci_approval_needed.
	outCS, _ := createStandaloneChangesetWithPatchsetForSlice(t, outsider, h, sliceRef, headCommit, "docs: fix typo", "/acme/docs/README.md", "fixed\n")

	aliceInbox, err := h.Notification.ListNotifications(alice, &corev1.ListNotificationsRequest{IncludeActionItems: true})
	if err != nil {
		t.Fatalf("alice ListNotifications: %v", err)
	}
	if aliceInbox.GetUnreadCount() != 1 || len(aliceInbox.GetNotifications()) != 1 {
		t.Fatalf("expected 1 unread notification for alice, got unread=%d items=%+v", aliceInbox.GetUnreadCount(), aliceInbox.GetNotifications())
	}
	n0 := aliceInbox.GetNotifications()[0]
	if n0.GetKind() != storage.NotificationKindChangesetCIApprovalNeeded || n0.GetActorUsername() != "outsider" || !strings.Contains(n0.GetHref(), "/cs/") {
		t.Fatalf("unexpected ci_approval_needed notification: %+v", n0)
	}

	// 2. Alice approves CI on outsider's patchset -> outsider receives changeset.ci_approved.
	if _, err := h.Check.ApprovePatchsetCI(alice, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("ApprovePatchsetCI: %v", err)
	}

	// 3. Alice approves outsider's changeset -> outsider receives changeset.approved.
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("ApproveChangeset: %v", err)
	}

	// 4. Alice lands outsider's changeset -> outsider receives changeset.submitted.
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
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
