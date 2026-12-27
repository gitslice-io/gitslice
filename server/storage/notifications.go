package storage

import (
	"context"
	"time"
)

const (
	NotificationKindChangesetApproved         = "changeset.approved"
	NotificationKindChangesetCIApproved       = "changeset.ci_approved"
	NotificationKindChangesetSubmitted        = "changeset.submitted"
	NotificationKindChangesetCIApprovalNeeded = "changeset.ci_approval_needed"
	NotificationKindChangesetCommented        = "changeset.commented"
	NotificationKindChangesetChangesRequested = "changeset.changes_requested"
	NotificationKindAutomationRunFailed       = "automation.run.failed"
	NotificationKindAutomationRunSucceeded    = "automation.run.succeeded"
	NotificationKindAutomationRunRecovered    = "automation.run.recovered"
)

// Notification is one persisted inbox item for a recipient subject.
type Notification struct {
	ID                 string
	RecipientSubjectID string
	Kind               string
	ActorSubjectID     string
	Title              string
	Body               string
	Href               string
	ChangesetID        string
	PatchsetID         string
	Account            string
	SliceID            string
	DedupeKey          string
	ReadAt             *time.Time
	CreatedAt          time.Time
}

// NotificationStore persists and queries user inbox notifications.
type NotificationStore interface {
	CreateNotification(ctx context.Context, n Notification) (created *Notification, inserted bool, err error)
	ListNotifications(ctx context.Context, recipientSubjectID string, unreadOnly bool, limit int) (items []Notification, unreadCount int, err error)
	MarkNotificationRead(ctx context.Context, recipientSubjectID, id string) (*Notification, error)
	MarkAllNotificationsRead(ctx context.Context, recipientSubjectID string) (int64, error)
}
