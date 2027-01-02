package notification

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNotificationSettingsRPCsAndDeliveryFiltering(t *testing.T) {
	store := memory.New()
	svc := &Service{
		Notifications: store.Notifications,
		Auth:          store.Auth,
	}

	aliceCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID: "user_alice",
	})

	// 1. Default settings suppress routine agent comments/reviews (escalations_only)
	//    while delivering escalations and human activity.
	got, err := svc.GetNotificationSettings(aliceCtx, &corev1.GetNotificationSettingsRequest{})
	if err != nil {
		t.Fatalf("GetNotificationSettings: %v", err)
	}
	if got.GetAgentComments() != storage.NotifyModeEscalationsOnly || got.GetAgentReviews() != storage.NotifyModeEscalationsOnly {
		t.Fatalf("expected default agent modes escalations_only, got comments=%q reviews=%q", got.GetAgentComments(), got.GetAgentReviews())
	}
	if !got.GetEscalations() || got.GetHumanComments() != storage.NotifyModeAll || got.GetHumanReviews() != storage.NotifyModeAll {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	// 2. Delivery rules under defaults.
	defPrefs := storage.DefaultNotificationPreferences("user_alice")
	if ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetCommented, true, false) {
		t.Fatal("routine agent comment should be suppressed by default")
	}
	if !ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetCommented, true, true) {
		t.Fatal("agent comment mentioning recipient should bypass escalations_only")
	}
	if ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetApproved, true, false) {
		t.Fatal("routine agent approval should be suppressed by default")
	}
	if ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetChangesRequested, true, false) {
		t.Fatal("routine agent changes_requested should be suppressed by default")
	}
	if !ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetEscalation, true, false) {
		t.Fatal("escalation notification must be delivered by default")
	}
	if !ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetCommented, false, false) {
		t.Fatal("human comment must be delivered by default")
	}
	if !ShouldDeliverToRecipient(defPrefs, storage.NotificationKindChangesetApproved, false, false) {
		t.Fatal("human approval must be delivered by default")
	}

	// 3. Update settings to receive all agent reviews and mute agent comments.
	updated, err := svc.UpdateNotificationSettings(aliceCtx, &corev1.UpdateNotificationSettingsRequest{
		Settings: &corev1.NotificationSettings{
			Escalations:        true,
			AgentComments:      storage.NotifyModeMuted,
			AgentReviews:       storage.NotifyModeAll,
			HumanComments:      storage.NotifyModeMentionsOnly,
			HumanReviews:       storage.NotifyModeAll,
			WorkflowFailures:   storage.NotifyModeMuted,
			ChangesetSubmitted: false,
		},
	})
	if err != nil {
		t.Fatalf("UpdateNotificationSettings: %v", err)
	}
	if updated.GetAgentComments() != storage.NotifyModeMuted || updated.GetAgentReviews() != storage.NotifyModeAll || updated.GetChangesetSubmitted() {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	// Verify persistence via GetNotificationSettings.
	reloaded, err := svc.GetNotificationSettings(aliceCtx, &corev1.GetNotificationSettingsRequest{})
	if err != nil {
		t.Fatalf("GetNotificationSettings after update: %v", err)
	}
	if reloaded.GetAgentComments() != storage.NotifyModeMuted || reloaded.GetAgentReviews() != storage.NotifyModeAll || reloaded.GetHumanComments() != storage.NotifyModeMentionsOnly {
		t.Fatalf("reloaded settings mismatch: %+v", reloaded)
	}

	// Muted agent comments block even @mentions.
	persisted, err := store.Notifications.GetNotificationPreferences(aliceCtx, "user_alice")
	if err != nil {
		t.Fatalf("store.GetNotificationPreferences: %v", err)
	}
	if ShouldDeliverToRecipient(persisted, storage.NotificationKindChangesetCommented, true, true) {
		t.Fatal("muted agent_comments should suppress even @mentions")
	}
	if !ShouldDeliverToRecipient(persisted, storage.NotificationKindChangesetApproved, true, false) {
		t.Fatal("agent_reviews=all should deliver agent approvals")
	}
	if ShouldDeliverToRecipient(persisted, storage.NotificationKindWorkflowRunFailed, true, false) {
		t.Fatal("workflow_failures=muted should suppress workflow failure notifications")
	}

	// 4. Reject invalid mode values.
	if _, err := svc.UpdateNotificationSettings(aliceCtx, &corev1.UpdateNotificationSettingsRequest{
		Settings: &corev1.NotificationSettings{
			AgentComments: "bogus",
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for bogus mode, got %v", err)
	}
}

func TestExtractMentionedUsernames(t *testing.T) {
	got := ExtractMentionedUsernames("Hey @Alice and @neon-fixer, skip email a@b.com and group @acme/reviewers and dup @alice!")
	if len(got) != 2 || got[0] != "alice" || got[1] != "neon-fixer" {
		t.Fatalf("ExtractMentionedUsernames = %v, want [alice neon-fixer]", got)
	}
}
