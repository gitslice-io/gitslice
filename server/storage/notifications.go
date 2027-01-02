package storage

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	NotificationKindChangesetApproved         = "changeset.approved"
	NotificationKindChangesetCIApproved       = "changeset.ci_approved"
	NotificationKindChangesetSubmitted        = "changeset.submitted"
	NotificationKindChangesetCIApprovalNeeded = "changeset.ci_approval_needed"
	NotificationKindChangesetCommented        = "changeset.commented"
	NotificationKindChangesetChangesRequested = "changeset.changes_requested"
	NotificationKindChangesetEscalation       = "changeset.escalation"
	NotificationKindWorkflowRunFailed         = "workflow.run.failed"
	NotificationKindWorkflowRunSucceeded      = "workflow.run.succeeded"
	NotificationKindWorkflowRunRecovered      = "workflow.run.recovered"
)

const (
	NotifyModeEscalationsOnly = "escalations_only"
	NotifyModeMentionsOnly    = "mentions_only"
	NotifyModeAll             = "all"
	NotifyModeMuted           = "muted"
)

// NotificationPreferences configures per-user inbox delivery filtering.
type NotificationPreferences struct {
	SubjectID          string
	AgentComments      string // escalations_only (default) | mentions_only | all | muted
	AgentReviews       string // escalations_only (default) | all | muted
	HumanComments      string // all (default) | mentions_only | muted
	HumanReviews       string // all (default) | muted
	Escalations        bool   // default true
	WorkflowFailures   string // all (default) | muted
	ChangesetSubmitted bool   // default true
	UpdatedAt          time.Time
}

// DefaultNotificationPreferences returns the default quiet-agent preference set.
func DefaultNotificationPreferences(subjectID string) NotificationPreferences {
	return NotificationPreferences{
		SubjectID:          strings.TrimSpace(subjectID),
		AgentComments:      NotifyModeEscalationsOnly,
		AgentReviews:       NotifyModeEscalationsOnly,
		HumanComments:      NotifyModeAll,
		HumanReviews:       NotifyModeAll,
		Escalations:        true,
		WorkflowFailures:   NotifyModeAll,
		ChangesetSubmitted: true,
	}
}

// NormalizeAndValidateNotificationPreferences fills missing values from defaults
// and validates allowed modes.
func NormalizeAndValidateNotificationPreferences(in NotificationPreferences) (NotificationPreferences, error) {
	out := DefaultNotificationPreferences(in.SubjectID)
	out.Escalations = in.Escalations
	out.ChangesetSubmitted = in.ChangesetSubmitted
	out.UpdatedAt = in.UpdatedAt

	if v := strings.ToLower(strings.TrimSpace(in.AgentComments)); v != "" {
		switch v {
		case NotifyModeEscalationsOnly, NotifyModeMentionsOnly, NotifyModeAll, NotifyModeMuted:
			out.AgentComments = v
		default:
			return NotificationPreferences{}, fmt.Errorf("%w: invalid agent_comments mode %q", ErrInvalid, in.AgentComments)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(in.AgentReviews)); v != "" {
		switch v {
		case NotifyModeEscalationsOnly, NotifyModeAll, NotifyModeMuted:
			out.AgentReviews = v
		default:
			return NotificationPreferences{}, fmt.Errorf("%w: invalid agent_reviews mode %q", ErrInvalid, in.AgentReviews)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(in.HumanComments)); v != "" {
		switch v {
		case NotifyModeAll, NotifyModeMentionsOnly, NotifyModeMuted:
			out.HumanComments = v
		default:
			return NotificationPreferences{}, fmt.Errorf("%w: invalid human_comments mode %q", ErrInvalid, in.HumanComments)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(in.HumanReviews)); v != "" {
		switch v {
		case NotifyModeAll, NotifyModeMuted:
			out.HumanReviews = v
		default:
			return NotificationPreferences{}, fmt.Errorf("%w: invalid human_reviews mode %q", ErrInvalid, in.HumanReviews)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(in.WorkflowFailures)); v != "" {
		switch v {
		case NotifyModeAll, NotifyModeMuted:
			out.WorkflowFailures = v
		default:
			return NotificationPreferences{}, fmt.Errorf("%w: invalid workflow_failures mode %q", ErrInvalid, in.WorkflowFailures)
		}
	}
	return out, nil
}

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

// NotificationStore persists and queries user inbox notifications and delivery settings.
type NotificationStore interface {
	CreateNotification(ctx context.Context, n Notification) (created *Notification, inserted bool, err error)
	ListNotifications(ctx context.Context, recipientSubjectID string, unreadOnly bool, limit int) (items []Notification, unreadCount int, err error)
	MarkNotificationRead(ctx context.Context, recipientSubjectID, id string) (*Notification, error)
	MarkAllNotificationsRead(ctx context.Context, recipientSubjectID string) (int64, error)
	GetNotificationPreferences(ctx context.Context, subjectID string) (NotificationPreferences, error)
	GetNotificationPreferencesByIDs(ctx context.Context, subjectIDs []string) (map[string]NotificationPreferences, error)
	UpsertNotificationPreferences(ctx context.Context, prefs NotificationPreferences) (NotificationPreferences, error)
}
