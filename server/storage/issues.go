package storage

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type CreateIssueInput struct {
	SliceID         string
	Slice           *corev1.SliceRef
	AuthorSubjectID string
	Title           string
	Body            string
	Labels          []string
	Assignees       []string
}

type ListIssuesFilter struct {
	SliceID         string
	SliceIDs        []string
	Status          string // "open", "closed", or "all"
	Label           string
	Assignee        string
	AuthorSubjectID string
	Query           string
	Limit           int
}

type UpdateIssueInput struct {
	ID                string
	Title             *string
	Body              *string
	Status            *string
	UpdateLabels      bool
	Labels            []string
	UpdateAssignees   bool
	Assignees         []string
	ActorSubjectID    string
	ClosedByChangeset string
}

type ClaimIssueInput struct {
	ID             string
	ActorSubjectID string
	RunID          string
	LeaseDuration  time.Duration
}

type RenewIssueClaimInput struct {
	ID             string
	ActorSubjectID string
	RunID          string
	LeaseDuration  time.Duration
}

type ReleaseIssueClaimInput struct {
	ID             string
	ActorSubjectID string
	Force          bool
}

type IssueListResult struct {
	Issues      []*corev1.Issue
	OpenCount   int32
	ClosedCount int32
}

type IssueRefLink struct {
	Number   int64
	Relation string // "fixes" or "mentions"
}

// IssueStore persists slice-scoped issues, discussions, and changeset links.
type IssueStore interface {
	CreateIssue(ctx context.Context, in CreateIssueInput) (*corev1.Issue, error)
	GetIssue(ctx context.Context, id string) (*corev1.Issue, error)
	GetIssueByNumber(ctx context.Context, sliceID string, number int64) (*corev1.Issue, error)
	ListIssues(ctx context.Context, filter ListIssuesFilter) (IssueListResult, error)
	UpdateIssue(ctx context.Context, in UpdateIssueInput) (*corev1.Issue, error)
	ClaimIssue(ctx context.Context, in ClaimIssueInput) (*corev1.Issue, error)
	RenewIssueClaim(ctx context.Context, in RenewIssueClaimInput) (*corev1.Issue, error)
	ReleaseIssueClaim(ctx context.Context, in ReleaseIssueClaimInput) (*corev1.Issue, error)
	CreateIssueComment(ctx context.Context, issueID, authorSubjectID, body string) (*corev1.IssueComment, error)
	ListIssueComments(ctx context.Context, issueID string) ([]*corev1.IssueComment, error)
	SyncChangesetIssueLinks(ctx context.Context, sliceID, changesetID string, links []IssueRefLink) error
	ListLinkedIssuesForChangeset(ctx context.Context, changesetID string) ([]*corev1.ChangesetLinkedIssue, error)
	CloseFixedIssuesForChangeset(ctx context.Context, changesetID, actorSubjectID string) ([]*corev1.Issue, error)
}
