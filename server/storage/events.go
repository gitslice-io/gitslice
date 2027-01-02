package storage

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Events recorded by Gitslice automation.
const (
	EventPush               = "push"
	EventTagCreated         = "tag.created"
	EventChangesetCreated   = "changeset.created"
	EventChangesetUpdated   = "changeset.updated"
	EventChangesetApproved  = "changeset.approved"
	EventChangesetReviewed  = "changeset.reviewed"
	EventChangesetCommented = "changeset.commented"
	EventChangesetEscalated = "changeset.escalated"
	EventChangesetSubmitted = "changeset.submitted"
	EventChangesetAbandoned = "changeset.abandoned"
	EventChangesetMirrored  = "changeset.mirrored"
	EventWorkflowCompleted  = "workflow.completed"
	EventCheckCompleted     = "check.completed"
	EventIssueCreated       = "issue.created"
	EventIssueUpdated       = "issue.updated"
	EventIssueCommented     = "issue.commented"
	EventIssueLabeled       = "issue.labeled"
	EventIssueAssigned      = "issue.assigned"
	EventIssueClosed        = "issue.closed"
	EventIssueReopened      = "issue.reopened"
	EventSchedule           = "schedule"
	EventInboundWebhook     = "webhook"
)

// Event is something that happened. It holds references; consumers read the
// current objects when they build their payloads.
type Event struct {
	ID   string
	Kind string
	// The slice the event belongs to, when the producer knows it. Otherwise
	// it is the changeset's authoring slice.
	SliceID        string
	ActorSubjectID string
	ChangesetID    string
	PatchsetID     string
	CommitID       string
	TargetRef      string
	TagName        string
	RunID          string
	CheckKey       string
	IssueID        string
	AccountID      string
	RootEventID    string
	CausalDepth    int
	TrustLevel     string
	ChangedPaths   []string
	// Data holds event details that have no object to read later, as JSON
	// (for example a reported check's name and status).
	Data      string
	CreatedAt time.Time
}

// EventEntities carries pre-loaded domain entities resolved during event
// fan-out so downstream consumers do not re-query storage.
type EventEntities struct {
	Slice        *corev1.Slice
	Changeset    *corev1.Changeset
	CheckVerdict *corev1.CheckVerdict
	WorkflowRun  *corev1.WorkflowRun
	Issue        *corev1.Issue
	IssueComment *corev1.IssueComment
}

// EventStore keeps the historical-named webhook_events event log. The table
// is consumed by triggers and Git mirrors; its name remains for compatibility.
type EventStore interface {
	// AppendEvent records an event; it gets an id and time if unset.
	AppendEvent(ctx context.Context, event Event) (*Event, error)
	// ClaimEvents leases up to limit events that are not fanned out yet, oldest
	// first; another claimer skips them until the lease ends.
	ClaimEvents(ctx context.Context, limit int, lease time.Duration) ([]Event, error)
	// CompleteEvent marks an event fanned out after its consumers have been
	// notified. It is safe to repeat after another claimer's lease expires.
	CompleteEvent(ctx context.Context, eventID string) error
	// FailEvent increments the failure counter for an event and dead-letters it
	// (setting failed_at) once attempts reaches maxAttempts so poisoned events
	// never starve batch capacity forever.
	FailEvent(ctx context.Context, eventID, errMsg string, maxAttempts int) error
	// PruneEvents deletes completed or dead-lettered events older than before.
	PruneEvents(ctx context.Context, before time.Time) error
}
