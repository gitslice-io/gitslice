package service

import (
	"context"
	"strconv"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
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

func (c *changesetCore) populateLinkedIssues(ctx context.Context, subjectID string, cs *corev1.Changeset) {
	if c == nil || c.Issues == nil || cs == nil || strings.TrimSpace(cs.GetId()) == "" {
		return
	}
	links, err := c.Issues.ListLinkedIssuesForChangeset(ctx, cs.GetId())
	if err != nil || len(links) == 0 {
		cs.LinkedIssues = nil
		return
	}
	authoringAccount := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	authoringSlice := strings.TrimSpace(cs.GetAuthoringSlice().GetSlice())
	allowedCrossSlice := make(map[string]bool)
	filtered := make([]*corev1.ChangesetLinkedIssue, 0, len(links))
	for _, link := range links {
		if link == nil {
			continue
		}
		linkAccount := strings.TrimSpace(link.GetSlice().GetAccount())
		linkSlice := strings.TrimSpace(link.GetSlice().GetSlice())
		if linkAccount != authoringAccount || linkSlice != authoringSlice {
			if c.Auth != nil && c.Slices != nil && link.GetSlice() != nil {
				key := linkAccount + "/" + linkSlice
				allowed, seen := allowedCrossSlice[key]
				if !seen {
					_, authErr := resolveAuthorizedSlice(ctx, c.Auth, c.Slices, subjectID, link.GetSlice(), authz.ActionRead)
					allowed = authErr == nil
					allowedCrossSlice[key] = allowed
				}
				if !allowed {
					continue
				}
			}
		}
		filtered = append(filtered, link)
	}
	cs.LinkedIssues = filtered
}

func (c *changesetCore) closeFixedIssuesOnSubmit(ctx context.Context, cs *corev1.Changeset, actorSubjectID string) {
	if c == nil || c.Issues == nil || cs == nil {
		return
	}
	closed, err := c.Issues.CloseFixedIssuesForChangeset(ctx, cs.GetId(), actorSubjectID)
	if err != nil || c.watch == nil {
		return
	}
	for _, iss := range closed {
		if iss == nil || iss.GetSlice() == nil {
			continue
		}
		entityID := strings.TrimSpace(iss.GetId())
		if iss.GetNumber() > 0 {
			entityID = strconv.FormatInt(iss.GetNumber(), 10)
		}
		c.watch.NotifySlice(ctx, iss.GetSlice().GetAccount(), iss.GetSlice().GetSlice(), "issue.updated", entityID)
	}
}
