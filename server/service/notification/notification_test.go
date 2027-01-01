package notification

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type stubActionItems struct {
	claims      []*corev1.PendingClaim
	invitations []*corev1.AccountInvitation
}

func (s stubActionItems) ListPendingClaims(context.Context, *corev1.ListPendingClaimsRequest) (*corev1.ListPendingClaimsResponse, error) {
	return &corev1.ListPendingClaimsResponse{Claims: s.claims}, nil
}

func (s stubActionItems) ListMyInvitations(context.Context, *corev1.ListMyInvitationsRequest) (*corev1.ListMyInvitationsResponse, error) {
	return &corev1.ListMyInvitationsResponse{Invitations: s.invitations}, nil
}

type noopWatchStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s noopWatchStream) Context() context.Context      { return s.ctx }
func (s noopWatchStream) Send(*corev1.WatchEvent) error { return nil }

func TestServiceAuthAndDisabledGuards(t *testing.T) {
	ctx := context.Background()
	svc := &Service{}

	if _, err := svc.ListNotifications(ctx, &corev1.ListNotificationsRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated ListNotifications = %v, want Unauthenticated", err)
	}
	if _, err := svc.MarkNotificationRead(ctx, &corev1.MarkNotificationReadRequest{Id: "n1"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated MarkNotificationRead = %v, want Unauthenticated", err)
	}
	if _, err := svc.MarkAllNotificationsRead(ctx, &corev1.MarkAllNotificationsReadRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated MarkAllNotificationsRead = %v, want Unauthenticated", err)
	}
	if err := svc.WatchEvents(&corev1.WatchEventsRequest{IncludeInbox: true}, noopWatchStream{ctx: ctx}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated WatchEvents = %v, want Unauthenticated", err)
	}

	authed := authctx.WithSubjectID(ctx, "user_alice")
	if _, err := svc.MarkNotificationRead(authed, &corev1.MarkNotificationReadRequest{Id: "n1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("disabled MarkNotificationRead = %v, want Unavailable", err)
	}
	allResp, err := svc.MarkAllNotificationsRead(authed, &corev1.MarkAllNotificationsReadRequest{})
	if err != nil || allResp.GetUpdatedCount() != 0 {
		t.Fatalf("disabled MarkAllNotificationsRead = (%+v, %v), want (0, nil)", allResp, err)
	}
	if err := svc.WatchEvents(&corev1.WatchEventsRequest{IncludeInbox: true}, noopWatchStream{ctx: authed}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("nil WatchHub WatchEvents = %v, want FailedPrecondition", err)
	}

	mem := memory.New()
	svcWithStore := &Service{Auth: mem.Auth, Notifications: mem.Notifications}
	if _, err := svcWithStore.MarkNotificationRead(authed, &corev1.MarkNotificationReadRequest{Id: "   "}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty id MarkNotificationRead = %v, want InvalidArgument", err)
	}
}

func TestListNotificationsActionItemsAndReadLifecycle(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")

	svc := &Service{
		Auth:          mem.Auth,
		Notifications: mem.Notifications,
		ActionItems: stubActionItems{
			claims:      []*corev1.PendingClaim{{AgentSubjectId: "agent_1"}},
			invitations: []*corev1.AccountInvitation{{Account: "acme"}},
		},
	}

	for i, key := range []string{"k1", "k2"} {
		if _, _, err := mem.Notifications.CreateNotification(ctx, storage.Notification{
			RecipientSubjectID: "user_alice",
			Kind:               storage.NotificationKindChangesetApproved,
			ActorSubjectID:     "user_bob",
			Title:              "bob approved #" + string(rune('1'+i)),
			DedupeKey:          key,
		}); err != nil {
			t.Fatalf("CreateNotification: %v", err)
		}
	}

	alice := authctx.WithSubjectID(ctx, "user_alice")
	resp, err := svc.ListNotifications(alice, &corev1.ListNotificationsRequest{IncludeActionItems: true})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	if resp.GetUnreadCount() != 2 || len(resp.GetNotifications()) != 2 {
		t.Fatalf("expected 2 unread notifications, got unread=%d len=%d", resp.GetUnreadCount(), len(resp.GetNotifications()))
	}
	if resp.GetActionableCount() != 4 {
		t.Fatalf("ActionableCount = %d, want 4", resp.GetActionableCount())
	}
	if resp.GetNotifications()[0].GetActorUsername() != "bob" {
		t.Fatalf("ActorUsername = %q, want bob", resp.GetNotifications()[0].GetActorUsername())
	}

	// Without IncludeActionItems, actionable count reflects only unread notifications.
	noAction, err := svc.ListNotifications(alice, &corev1.ListNotificationsRequest{Limit: 1})
	if err != nil {
		t.Fatalf("ListNotifications limit=1: %v", err)
	}
	if len(noAction.GetNotifications()) != 1 || noAction.GetActionableCount() != 2 {
		t.Fatalf("expected len=1 actionable=2, got len=%d actionable=%d", len(noAction.GetNotifications()), noAction.GetActionableCount())
	}

	firstID := resp.GetNotifications()[0].GetId()
	marked, err := svc.MarkNotificationRead(alice, &corev1.MarkNotificationReadRequest{Id: firstID})
	if err != nil || !marked.GetRead() || marked.GetReadAt() == "" {
		t.Fatalf("MarkNotificationRead = (%+v, %v)", marked, err)
	}

	unreadOnly, err := svc.ListNotifications(alice, &corev1.ListNotificationsRequest{UnreadOnly: true})
	if err != nil || len(unreadOnly.GetNotifications()) != 1 {
		t.Fatalf("UnreadOnly = (%d, %v), want (1, nil)", len(unreadOnly.GetNotifications()), err)
	}

	allResp, err := svc.MarkAllNotificationsRead(alice, &corev1.MarkAllNotificationsReadRequest{})
	if err != nil || allResp.GetUpdatedCount() != 1 {
		t.Fatalf("MarkAllNotificationsRead = (%+v, %v), want (1, nil)", allResp, err)
	}
}

func TestExpandRecipientsIncludesControllerAndExcludesActor(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_human", "human")
	mem.AddPersonalAccount("user_reviewer", "reviewer")
	agent, err := mem.Auth.CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:     "user_human",
		Username:    "botuser",
		DisplayName: "Bot",
	})
	if err != nil {
		t.Fatalf("CreateDelegatedAgent: %v", err)
	}
	agentID := agent.AgentSubjectID

	got := ExpandRecipients(ctx, mem.Auth, []string{" " + agentID + " ", agentID, ""}, "user_reviewer")
	if len(got) != 2 || got[0] != agentID || got[1] != "user_human" {
		t.Fatalf("ExpandRecipients = %v, want [%s user_human]", got, agentID)
	}

	// If the human controller is the actor, exclude the controller while still notifying the agent.
	gotByController := ExpandRecipients(ctx, mem.Auth, []string{agentID}, "user_human")
	if len(gotByController) != 1 || gotByController[0] != agentID {
		t.Fatalf("ExpandRecipients(actor=controller) = %v, want [%s]", gotByController, agentID)
	}
}

func TestDeliveryHelpersAndTruncation(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_author", "author")
	mem.AddPersonalAccount("user_patch", "patcher")
	mem.AddPersonalAccount("user_rev", "reviewer")
	mem.AddAccountRole("user_author", "acme", "owner")

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "public")
	cs := &corev1.Changeset{
		Id:                "cs_abcdef123456",
		Number:            42,
		Author:            "user_author",
		Title:             "Fix docs",
		CurrentPatchsetId: "ps_1",
		AuthoringSlice:    slice.GetRef(),
	}
	ps := &corev1.Patchset{Id: "ps_1", Number: 2, Author: "user_patch"}

	if got := ChangesetShortLabel(cs); got != "#42" {
		t.Fatalf("ChangesetShortLabel = %q, want #42", got)
	}
	if got := ChangesetHref(cs); !strings.HasPrefix(got, "/cs/") {
		t.Fatalf("ChangesetHref = %q, want /cs/...", got)
	}

	if got := ChangesetCommentHref(cs, "/acme/docs/README.md", "thr_42"); got != "/cs/abcdef1234?file=%2Facme%2Fdocs%2FREADME.md&thread=thr_42" {
		t.Fatalf("ChangesetCommentHref(inline) = %q", got)
	}
	if got := ChangesetCommentHref(cs, "/acme/docs/README.md", ""); got != "/cs/abcdef1234?file=%2Facme%2Fdocs%2FREADME.md" {
		t.Fatalf("ChangesetCommentHref(inline no thread) = %q", got)
	}
	if got := ChangesetCommentHref(cs, "", "thr_gen"); got != "/cs/abcdef1234?tab=discussion&thread=thr_gen" {
		t.Fatalf("ChangesetCommentHref(general thread) = %q", got)
	}
	if got := ChangesetCommentHref(cs, "", ""); got != "/cs/abcdef1234?tab=discussion" {
		t.Fatalf("ChangesetCommentHref(general review) = %q", got)
	}
	if got := ChangesetCommentHref(nil, "/acme/docs/README.md", "thr_42"); got != "" {
		t.Fatalf("ChangesetCommentHref(nil) = %q, want empty", got)
	}

	NotifyChangesetApproved(ctx, mem.Auth, mem.Notifications, cs, "user_rev")
	longBody := strings.Repeat("x", 300)
	NotifyChangesetChangesRequested(ctx, mem.Auth, mem.Notifications, cs, "user_rev", longBody)
	NotifyChangesetCommented(ctx, mem.Auth, mem.Notifications, cs, "user_rev", "README.md", "thr_1", longBody, "c_1")
	NotifyPatchsetCIApproved(ctx, mem.Auth, mem.Notifications, cs, ps, "user_rev")
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, cs, "user_rev")

	items, unread, err := mem.Notifications.ListNotifications(ctx, "user_author", false, 20)
	if err != nil {
		t.Fatalf("ListNotifications author: %v", err)
	}
	if unread != 5 || len(items) != 5 {
		t.Fatalf("expected 5 notifications for author, got unread=%d len=%d", unread, len(items))
	}
	for _, n := range items {
		if n.Kind == storage.NotificationKindChangesetChangesRequested || n.Kind == storage.NotificationKindChangesetCommented {
			if !strings.HasSuffix(n.Body, "…") || len([]rune(n.Body)) > 241 {
				t.Fatalf("expected truncated body for %s, got len=%d body=%q", n.Kind, len(n.Body), n.Body)
			}
		}
		if n.Kind == storage.NotificationKindChangesetCommented {
			if !strings.Contains(n.Title, "(README.md)") {
				t.Fatalf("expected path in comment title, got %q", n.Title)
			}
			if want := "/cs/abcdef1234?file=README.md&thread=thr_1"; n.Href != want {
				t.Fatalf("comment notification Href = %q, want %q", n.Href, want)
			}
		}
		if n.Kind == storage.NotificationKindChangesetCIApproved && !strings.Contains(n.Body, "Patchset 2") {
			t.Fatalf("expected patchset number in CI approved body, got %q", n.Body)
		}
	}

	patchItems, _, err := mem.Notifications.ListNotifications(ctx, "user_patch", false, 10)
	if err != nil || len(patchItems) != 1 || patchItems[0].Kind != storage.NotificationKindChangesetCIApproved {
		t.Fatalf("expected 1 ci_approved notification for patchset author, got %+v (%v)", patchItems, err)
	}

	// External contributor triggers CI approval needed for account owner, whereas owner does not.
	mem.AddPersonalAccount("user_outsider", "outsider")
	extCS := &corev1.Changeset{
		Id:                "cs_external1",
		Number:            43,
		Author:            "user_outsider",
		Title:             "External PR",
		CurrentPatchsetId: "ps_ext",
		AuthoringSlice:    slice.GetRef(),
	}
	extPS := &corev1.Patchset{Id: "ps_ext", Number: 1, Author: "user_outsider"}
	NotifyExternalCIApprovalNeeded(ctx, mem.Auth, mem.Slices, mem.Notifications, extCS, slice, extPS, "user_outsider")
	NotifyExternalCIApprovalNeeded(ctx, mem.Auth, mem.Slices, mem.Notifications, cs, slice, ps, "user_author")

	afterItems, _, err := mem.Notifications.ListNotifications(ctx, "user_author", false, 20)
	if err != nil {
		t.Fatalf("ListNotifications after external: %v", err)
	}
	ciNeeded := 0
	for _, n := range afterItems {
		if n.Kind == storage.NotificationKindChangesetCIApprovalNeeded {
			ciNeeded++
		}
	}
	if ciNeeded != 1 {
		t.Fatalf("expected exactly 1 ci_approval_needed notification, got %d", ciNeeded)
	}
}

func TestNotifyChangesetSubmittedIncludesSelfControllerAndExternalMerge(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_human", "human")
	mem.AddAccountRole("user_human", "acme", "owner")

	delegated, err := mem.Auth.CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
		ActorID:     "user_human",
		Username:    "botuser",
		DisplayName: "Bot User",
	})
	if err != nil {
		t.Fatalf("CreateDelegatedAgent: %v", err)
	}
	enrolled, err := mem.Auth.EnrollAgent(ctx, storage.EnrollAgentInput{
		ActorID:     "user_human",
		Account:     "acme",
		Name:        "ci-bot",
		DisplayName: "CI Bot",
		Role:        "writer",
	})
	if err != nil {
		t.Fatalf("EnrollAccountAgent: %v", err)
	}

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "private")
	makeCS := func(id string, num int64, author, title string) *corev1.Changeset {
		return &corev1.Changeset{
			Id:                id,
			Number:            num,
			Author:            author,
			Title:             title,
			CurrentPatchsetId: "ps_" + id,
			AuthoringSlice:    slice.GetRef(),
		}
	}

	// 1. Human lands their own changeset -> human still gets a landing notification.
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, makeCS("cs_self", 10, "user_human", "Self change"), "user_human")

	// 2. Human controller lands delegated agent's changeset -> both agent and human receive 1 deduplicated notification.
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, makeCS("cs_ctrl", 11, delegated.AgentSubjectID, "Agent change"), "user_human")

	// 3. Delegated agent lands its own changeset -> both agent and human controller receive a notification.
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, makeCS("cs_agent", 12, delegated.AgentSubjectID, "Bot self land"), delegated.AgentSubjectID)

	// 4. Enrolled account agent (no personal account) lands changeset -> title uses DisplayName instead of raw subject ID.
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, makeCS("cs_enrolled", 13, enrolled.AgentSubjectID, "Enrolled change"), enrolled.AgentSubjectID)

	// 5. External GitHub PR merge (empty submitter) -> author and controller receive clean "#14 landed" title.
	NotifyChangesetSubmitted(ctx, mem.Auth, mem.Notifications, makeCS("cs_ext", 14, delegated.AgentSubjectID, "External PR"), "")

	humanItems, humanUnread, err := mem.Notifications.ListNotifications(ctx, "user_human", false, 20)
	if err != nil {
		t.Fatalf("ListNotifications human: %v", err)
	}
	if humanUnread != 5 || len(humanItems) != 5 {
		t.Fatalf("expected 5 landing notifications for human, got unread=%d items=%+v", humanUnread, humanItems)
	}
	titlesByCS := map[string]string{}
	for _, n := range humanItems {
		if n.Kind != storage.NotificationKindChangesetSubmitted {
			t.Fatalf("unexpected kind %q in %+v", n.Kind, n)
		}
		titlesByCS[n.ChangesetID] = n.Title
	}
	wantTitles := map[string]string{
		"cs_self":     "human landed #10",
		"cs_ctrl":     "human landed #11",
		"cs_agent":    "botuser landed #12",
		"cs_enrolled": "CI Bot landed #13",
		"cs_ext":      "#14 landed",
	}
	for csID, wantTitle := range wantTitles {
		if got := titlesByCS[csID]; got != wantTitle {
			t.Fatalf("human title for %s = %q, want %q", csID, got, wantTitle)
		}
	}

	agentItems, agentUnread, err := mem.Notifications.ListNotifications(ctx, delegated.AgentSubjectID, false, 20)
	if err != nil {
		t.Fatalf("ListNotifications delegated agent: %v", err)
	}
	if agentUnread != 3 || len(agentItems) != 3 {
		t.Fatalf("expected 3 landing notifications for delegated agent, got unread=%d items=%+v", agentUnread, agentItems)
	}
}
