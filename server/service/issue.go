package service

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IssueService implements gitslice.core.v1.IssueService for slice-scoped issue
// tracking, discussions, and automatic changeset linking/closing ("Fixes #N").
// Changeset create/update syncs referenced issue links and submit auto-closes
// any open issues linked with a closing keyword.
type IssueService struct {
	Auth   storage.AuthStore
	Slices storage.SliceStore
	Agents storage.AgentStore
	Issues storage.IssueStore
}

var (
	issueFixesRe   = regexp.MustCompile(`(?i)\b(?:fix(?:es|ed)?|close[sd]?|resolve[sd]?)\s+#(\d+)\b`)
	issueMentionRe = regexp.MustCompile(`(?:^|[\s(])#(\d+)\b`)
)

// ParseIssueRefs extracts unique `#N` references from a changeset title and
// description, promoting any reference preceded by Fixes/Closes/Resolves to
// relation "fixes" (auto-closed when the changeset lands).
func ParseIssueRefs(title, description string) []storage.IssueRefLink {
	combined := title + "\n" + description
	byNum := make(map[int64]string)
	order := make([]int64, 0)
	add := func(numStr, rel string) {
		n, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || n <= 0 {
			return
		}
		cur, exists := byNum[n]
		if !exists {
			order = append(order, n)
			byNum[n] = rel
		} else if rel == "fixes" && cur != "fixes" {
			byNum[n] = "fixes"
		}
	}
	for _, m := range issueFixesRe.FindAllStringSubmatch(combined, -1) {
		if len(m) > 1 {
			add(m[1], "fixes")
		}
	}
	for _, m := range issueMentionRe.FindAllStringSubmatch(combined, -1) {
		if len(m) > 1 {
			add(m[1], "mentions")
		}
	}
	out := make([]storage.IssueRefLink, 0, len(order))
	for _, n := range order {
		out = append(out, storage.IssueRefLink{Number: n, Relation: byNum[n]})
	}
	return out
}

func (s *IssueService) CreateIssue(ctx context.Context, req *corev1.CreateIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	assigneeSubjectIDs := s.resolveUsernamesToSubjects(ctx, req.GetAssignees())
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	iss, err := s.Issues.CreateIssue(storeCtx, storage.CreateIssueInput{
		SliceID:         slice.GetId(),
		Slice:           slice.GetRef(),
		AuthorSubjectID: subjectID,
		Title:           req.GetTitle(),
		Body:            req.GetBody(),
		Labels:          req.GetLabels(),
		Assignees:       assigneeSubjectIDs,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveIssueUsers(ctx, iss); err != nil {
		return nil, grpcError(err)
	}
	return iss, nil
}

func (s *IssueService) GetIssue(ctx context.Context, req *corev1.GetIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := optionalSubject(ctx)
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetId(), req.GetSlice(), req.GetNumber(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	if err := s.resolveIssueUsers(ctx, iss); err != nil {
		return nil, grpcError(err)
	}
	return iss, nil
}

func (s *IssueService) ListIssues(ctx context.Context, req *corev1.ListIssuesRequest) (*corev1.ListIssuesResponse, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := optionalSubject(ctx)
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	assignee := strings.TrimSpace(req.GetAssignee())
	if assignee != "" && s.Auth != nil {
		if sid, serr := s.Auth.SubjectIDForUsername(ctx, assignee); serr == nil && sid != "" {
			assignee = sid
		}
	}
	res, err := s.Issues.ListIssues(ctx, storage.ListIssuesFilter{
		SliceID:  slice.GetId(),
		Status:   req.GetStatus(),
		Label:    req.GetLabel(),
		Assignee: assignee,
		Query:    req.GetQuery(),
		Limit:    int(req.GetLimit()),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveIssueUsers(ctx, res.Issues...); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ListIssuesResponse{
		Issues:      res.Issues,
		OpenCount:   res.OpenCount,
		ClosedCount: res.ClosedCount,
	}, nil
}

func (s *IssueService) UpdateIssue(ctx context.Context, req *corev1.UpdateIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	isAuthor := strings.TrimSpace(iss.GetAuthorSubjectId()) == subjectID
	if !isAuthor {
		if _, rerr := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, iss.GetSlice(), authz.ActionReview); rerr != nil {
			return nil, status.Error(codes.PermissionDenied, "only the issue author or a slice maintainer can update this issue")
		}
	}
	in := storage.UpdateIssueInput{
		ID:              iss.GetId(),
		Title:           req.Title,
		Body:            req.Body,
		Status:          req.Status,
		UpdateLabels:    req.GetUpdateLabels(),
		Labels:          req.GetLabels(),
		UpdateAssignees: req.GetUpdateAssignees(),
		ActorSubjectID:  subjectID,
	}
	if req.GetUpdateAssignees() {
		in.Assignees = s.resolveUsernamesToSubjects(ctx, req.GetAssignees())
	}
	updated, err := s.Issues.UpdateIssue(ctx, in)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveIssueUsers(ctx, updated); err != nil {
		return nil, grpcError(err)
	}
	return updated, nil
}

func (s *IssueService) CreateIssueComment(ctx context.Context, req *corev1.CreateIssueCommentRequest) (*corev1.IssueComment, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	comment, err := s.Issues.CreateIssueComment(storeCtx, iss.GetId(), subjectID, req.GetBody())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveIssueCommentUsers(ctx, comment); err != nil {
		return nil, grpcError(err)
	}
	return comment, nil
}

func (s *IssueService) ListIssueComments(ctx context.Context, req *corev1.ListIssueCommentsRequest) (*corev1.ListIssueCommentsResponse, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := optionalSubject(ctx)
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	comments, err := s.Issues.ListIssueComments(ctx, iss.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveIssueCommentUsers(ctx, comments...); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ListIssueCommentsResponse{Comments: comments}, nil
}

func (s *IssueService) loadAuthorizedIssue(ctx context.Context, subjectID, issueID string, sliceRef *corev1.SliceRef, number int64, action authz.Action) (*corev1.Issue, error) {
	var iss *corev1.Issue
	var err error
	if strings.TrimSpace(issueID) != "" {
		iss, err = s.Issues.GetIssue(ctx, issueID)
		if err != nil {
			return nil, grpcError(err)
		}
		if _, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, iss.GetSlice(), action); err != nil {
			return nil, err
		}
		return iss, nil
	}
	if sliceRef == nil || number <= 0 {
		return nil, status.Error(codes.InvalidArgument, "issue id or (slice, number) is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, action)
	if err != nil {
		return nil, err
	}
	iss, err = s.Issues.GetIssueByNumber(ctx, slice.GetId(), number)
	if err != nil {
		return nil, grpcError(err)
	}
	return iss, nil
}

func (s *IssueService) resolveUsernamesToSubjects(ctx context.Context, raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		v := strings.TrimPrefix(strings.TrimSpace(entry), "@")
		if v == "" {
			continue
		}
		if s.Auth != nil {
			if sid, err := s.Auth.SubjectIDForUsername(ctx, v); err == nil && sid != "" {
				v = sid
			}
		}
		out = append(out, v)
	}
	return out
}

func (s *IssueService) resolveIssueUsers(ctx context.Context, issues ...*corev1.Issue) error {
	if len(issues) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, iss := range issues {
		if iss == nil {
			continue
		}
		subjectIDs = append(subjectIDs, iss.AuthorSubjectId, iss.ClosedBySubjectId)
		subjectIDs = append(subjectIDs, iss.Assignees...)
		if iss.Attribution != nil {
			attrs = append(attrs, iss.Attribution)
		}
	}
	if s.Auth != nil {
		usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, uniqueNonEmptyStrings(subjectIDs...)...)
		if err != nil {
			return err
		}
		for _, iss := range issues {
			if iss == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(iss.AuthorSubjectId)]; u != "" {
				iss.AuthorUsername = u
			}
			if u := usernames[strings.TrimSpace(iss.ClosedBySubjectId)]; u != "" {
				iss.ClosedByUsername = u
			}
			for i, sid := range iss.Assignees {
				if u := usernames[strings.TrimSpace(sid)]; u != "" {
					iss.Assignees[i] = u
				}
			}
		}
	}
	return enrichActorAttributions(ctx, s.Auth, s.Agents, attrs...)
}

func (s *IssueService) resolveIssueCommentUsers(ctx context.Context, comments ...*corev1.IssueComment) error {
	if len(comments) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, c := range comments {
		if c == nil {
			continue
		}
		subjectIDs = append(subjectIDs, c.AuthorSubjectId)
		if c.Attribution != nil {
			attrs = append(attrs, c.Attribution)
		}
	}
	if s.Auth != nil {
		usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, uniqueNonEmptyStrings(subjectIDs...)...)
		if err != nil {
			return err
		}
		for _, c := range comments {
			if c == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(c.AuthorSubjectId)]; u != "" {
				c.AuthorUsername = u
			}
		}
	}
	return enrichActorAttributions(ctx, s.Auth, s.Agents, attrs...)
}

func (c *changesetCore) syncChangesetIssueLinks(ctx context.Context, sliceID string, cs *corev1.Changeset) {
	if c == nil || c.Issues == nil || cs == nil || strings.TrimSpace(sliceID) == "" {
		return
	}
	links := ParseIssueRefs(cs.GetTitle(), cs.GetDescription())
	_ = c.Issues.SyncChangesetIssueLinks(ctx, sliceID, cs.GetId(), links)
}

func (c *changesetCore) closeFixedIssuesOnSubmit(ctx context.Context, cs *corev1.Changeset, actorSubjectID string) {
	if c == nil || c.Issues == nil || cs == nil {
		return
	}
	_, _ = c.Issues.CloseFixedIssuesForChangeset(ctx, cs.GetId(), actorSubjectID)
}
