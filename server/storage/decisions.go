package storage

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	DecisionStatusPending  = "pending"
	DecisionStatusResolved = "resolved"
	DecisionStatusCanceled = "canceled"

	NotificationKindDecisionRequested = "decision.requested"
	NotificationKindDecisionResolved  = "decision.resolved"
)

type CreateDecisionInput struct {
	Account            string
	SliceID            string
	Slice              *corev1.SliceRef
	Title              string
	Question           string
	Options            []string
	IssueID            string
	ChangesetID        string
	RunID              string
	ContextLinks       []string
	RiskLevel          string
	EstimatedCost      string
	CommitToPath       string
	CreatedBySubjectID string
}

type ListDecisionsFilter struct {
	Account string
	SliceID string
	Status  string // "pending", "resolved", "canceled", or "all"
	Limit   int
}

type DecisionListResult struct {
	Decisions     []*corev1.Decision
	PendingCount  int32
	ResolvedCount int32
}

type ResolveDecisionInput struct {
	ID                string
	ChosenOption      string
	Comment           string
	Cancel            bool
	ActorSubjectID    string
	CommittedCommitID string
}

// DecisionStore persists Human-in-the-Loop (HITL) decision requests and resolutions.
type DecisionStore interface {
	CreateDecision(ctx context.Context, in CreateDecisionInput) (*corev1.Decision, error)
	GetDecision(ctx context.Context, id string) (*corev1.Decision, error)
	ListDecisions(ctx context.Context, filter ListDecisionsFilter) (DecisionListResult, error)
	ResolveDecision(ctx context.Context, in ResolveDecisionInput) (*corev1.Decision, error)
	SetDecisionCommittedCommit(ctx context.Context, id, commitID string) error
}
