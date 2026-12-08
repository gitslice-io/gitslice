package service

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/issue"
	"gitslice.io/gitslice/server/storage"
)

// IssueService is an alias for the isolated issue domain service so
// service.Handlers, gRPC registration, and generated ConnectRPC adapters remain
// source-compatible while keeping issue logic isolated from package service internals.
type IssueService = issue.Service

// ParseIssueRefs delegates to issue.ParseIssueRefs for changeset link extraction.
func ParseIssueRefs(title, description string) []storage.IssueRefLink {
	return issue.ParseIssueRefs(title, description)
}

func (c *changesetCore) syncChangesetIssueLinks(ctx context.Context, sliceID string, cs *corev1.Changeset) {
	if c == nil || c.Issues == nil || cs == nil || strings.TrimSpace(sliceID) == "" {
		return
	}
	links := issue.ParseIssueRefs(cs.GetTitle(), cs.GetDescription())
	_ = c.Issues.SyncChangesetIssueLinks(ctx, sliceID, cs.GetId(), links)
}

func (c *changesetCore) closeFixedIssuesOnSubmit(ctx context.Context, cs *corev1.Changeset, actorSubjectID string) {
	if c == nil || c.Issues == nil || cs == nil {
		return
	}
	_, _ = c.Issues.CloseFixedIssuesForChangeset(ctx, cs.GetId(), actorSubjectID)
}
