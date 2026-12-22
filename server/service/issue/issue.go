// Package issue implements corev1.IssueServiceServer as an isolated domain
// sub-package under server/service for slice-scoped issue tracking,
// discussions, and automatic changeset linking/closing ("Fixes #N").
package issue

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Service implements gitslice.core.v1.IssueService for slice-scoped issue
// tracking, discussions, and automatic changeset linking/closing ("Fixes #N").
// Changeset create/update syncs referenced issue links and submit auto-closes
// any open issues linked with a closing keyword.
type Service struct {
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

func (s *Service) CreateIssue(ctx context.Context, req *corev1.CreateIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	assigneeSubjectIDs := s.resolveUsernamesToSubjects(ctx, req.GetAssignees())
	storeCtx, _ := svckit.WithCapturedAttribution(ctx, s.Auth, subjectID)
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
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, iss); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return iss, nil
}

func (s *Service) GetIssue(ctx context.Context, req *corev1.GetIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetId(), req.GetSlice(), req.GetNumber(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	if err := s.resolveIssueUsers(ctx, iss); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return iss, nil
}

func (s *Service) ListIssues(ctx context.Context, req *corev1.ListIssuesRequest) (*corev1.ListIssuesResponse, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	var filter storage.ListIssuesFilter
	hasSlice := req.GetSlice() != nil && (strings.TrimSpace(req.GetSlice().GetAccount()) != "" || strings.TrimSpace(req.GetSlice().GetSlice()) != "")
	switch {
	case hasSlice:
		slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		filter.SliceID = slice.GetId()
	case strings.TrimSpace(req.GetAccount()) != "":
		sliceIDs, err := s.readableAccountSliceIDs(ctx, subjectID, req.GetAccount())
		if err != nil {
			return nil, err
		}
		if len(sliceIDs) == 0 {
			return &corev1.ListIssuesResponse{}, nil
		}
		filter.SliceIDs = sliceIDs
	default:
		return nil, status.Error(codes.InvalidArgument, "slice or account is required")
	}
	assignee := strings.TrimSpace(req.GetAssignee())
	if assignee != "" && s.Auth != nil {
		if sid, serr := s.Auth.SubjectIDForUsername(ctx, assignee); serr == nil && sid != "" {
			assignee = sid
		}
	}
	author := strings.TrimSpace(req.GetAuthor())
	if strings.EqualFold(author, "@me") {
		if subjectID == "" {
			return nil, status.Error(codes.Unauthenticated, "sign in required to filter by @me")
		}
		author = subjectID
	} else if author != "" && s.Auth != nil {
		if sid, serr := s.Auth.SubjectIDForUsername(ctx, author); serr == nil && sid != "" {
			author = sid
		}
	}
	filter.Status = req.GetStatus()
	filter.Label = req.GetLabel()
	filter.Assignee = assignee
	filter.AuthorSubjectID = author
	filter.Query = req.GetQuery()
	filter.Limit = int(req.GetLimit())
	res, err := s.Issues.ListIssues(ctx, filter)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, res.Issues...); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.ListIssuesResponse{
		Issues:      res.Issues,
		OpenCount:   res.OpenCount,
		ClosedCount: res.ClosedCount,
	}, nil
}

const maxIssueAccountSliceBatch = 200

func (s *Service) readableAccountSliceIDs(ctx context.Context, subjectID, rawAccount string) ([]string, error) {
	account, err := svckit.NormalizeSlug(rawAccount, "account")
	if err != nil {
		return nil, err
	}
	if _, err := s.Auth.AccountKind(ctx, account); err != nil {
		return nil, svckit.GRPCError(err)
	}
	p, hasPrincipal := authctx.PrincipalFrom(ctx)
	scoped := hasPrincipal && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope
	member := false
	if subjectID != "" {
		memberCtx := ctx
		if scoped {
			memberCtx = authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: subjectID})
		}
		if member, err = svckit.CanAuthorizeAccount(memberCtx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
			return nil, err
		}
	}
	visibilityMode := "public"
	switch {
	case member:
		visibilityMode = "all"
	case subjectID != "":
		visibilityMode = "visible"
	}
	if scoped && len(p.SliceIDs) == 0 {
		return nil, nil
	}
	authorizer := authz.New(s.Auth)
	var (
		ids   []string
		seen  = make(map[string]struct{})
		after = ""
	)
	for {
		batch, next, err := s.Slices.ListSorted(ctx, account, visibilityMode, subjectID, after, maxIssueAccountSliceBatch, true, "")
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		for _, sl := range batch {
			if sl == nil || strings.TrimSpace(sl.GetId()) == "" {
				continue
			}
			if scoped && (!p.AllowsSlice(sl.GetId()) || authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil) {
				continue
			}
			if _, dup := seen[sl.GetId()]; dup {
				continue
			}
			seen[sl.GetId()] = struct{}{}
			ids = append(ids, sl.GetId())
		}
		if next == "" {
			break
		}
		after = next
	}
	return ids, nil
}

func (s *Service) UpdateIssue(ctx context.Context, req *corev1.UpdateIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	isAuthor := strings.TrimSpace(iss.GetAuthorSubjectId()) == subjectID
	if !isAuthor {
		if _, rerr := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, iss.GetSlice(), authz.ActionReview); rerr != nil {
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
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, updated); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return updated, nil
}

func (s *Service) CreateIssueComment(ctx context.Context, req *corev1.CreateIssueCommentRequest) (*corev1.IssueComment, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := svckit.WithCapturedAttribution(ctx, s.Auth, subjectID)
	comment, err := s.Issues.CreateIssueComment(storeCtx, iss.GetId(), subjectID, req.GetBody())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueCommentUsers(ctx, comment); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return comment, nil
}

func (s *Service) ListIssueComments(ctx context.Context, req *corev1.ListIssueCommentsRequest) (*corev1.ListIssueCommentsResponse, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	comments, err := s.Issues.ListIssueComments(ctx, iss.GetId())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueCommentUsers(ctx, comments...); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.ListIssueCommentsResponse{Comments: comments}, nil
}

func clampIssueLeaseDuration(seconds int64) time.Duration {
	if seconds <= 0 {
		return 30 * time.Minute
	}
	if seconds < 30 {
		seconds = 30
	}
	if seconds > 24*3600 {
		seconds = 24 * 3600
	}
	return time.Duration(seconds) * time.Second
}

func (s *Service) ClaimIssue(ctx context.Context, req *corev1.ClaimIssueRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	claimed, err := s.Issues.ClaimIssue(ctx, storage.ClaimIssueInput{
		ID:             iss.GetId(),
		ActorSubjectID: subjectID,
		RunID:          strings.TrimSpace(req.GetRunId()),
		LeaseDuration:  clampIssueLeaseDuration(req.GetLeaseSeconds()),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, claimed); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return claimed, nil
}

func (s *Service) RenewIssueClaim(ctx context.Context, req *corev1.RenewIssueClaimRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	renewed, err := s.Issues.RenewIssueClaim(ctx, storage.RenewIssueClaimInput{
		ID:             iss.GetId(),
		ActorSubjectID: subjectID,
		RunID:          strings.TrimSpace(req.GetRunId()),
		LeaseDuration:  clampIssueLeaseDuration(req.GetLeaseSeconds()),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, renewed); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return renewed, nil
}

func (s *Service) ReleaseIssueClaim(ctx context.Context, req *corev1.ReleaseIssueClaimRequest) (*corev1.Issue, error) {
	if s.Issues == nil {
		return nil, status.Error(codes.Unavailable, "issues are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.loadAuthorizedIssue(ctx, subjectID, req.GetIssueId(), req.GetSlice(), req.GetNumber(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	force := req.GetForce()
	if force {
		if _, rerr := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, iss.GetSlice(), authz.ActionReview); rerr != nil {
			return nil, status.Error(codes.PermissionDenied, "only a slice maintainer or admin can force-release another subject's claim")
		}
	}
	released, err := s.Issues.ReleaseIssueClaim(ctx, storage.ReleaseIssueClaimInput{
		ID:             iss.GetId(),
		ActorSubjectID: subjectID,
		Force:          force,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveIssueUsers(ctx, released); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return released, nil
}

func (s *Service) loadAuthorizedIssue(ctx context.Context, subjectID, issueID string, sliceRef *corev1.SliceRef, number int64, action authz.Action) (*corev1.Issue, error) {
	var iss *corev1.Issue
	var err error
	if strings.TrimSpace(issueID) != "" {
		iss, err = s.Issues.GetIssue(ctx, issueID)
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, iss.GetSlice(), action); err != nil {
			return nil, err
		}
		return iss, nil
	}
	if sliceRef == nil || number <= 0 {
		return nil, status.Error(codes.InvalidArgument, "issue id or (slice, number) is required")
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, action)
	if err != nil {
		return nil, err
	}
	iss, err = s.Issues.GetIssueByNumber(ctx, slice.GetId(), number)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	return iss, nil
}

func (s *Service) resolveUsernamesToSubjects(ctx context.Context, raw []string) []string {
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

func (s *Service) resolveIssueUsers(ctx context.Context, issues ...*corev1.Issue) error {
	if len(issues) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, iss := range issues {
		if iss == nil {
			continue
		}
		subjectIDs = append(subjectIDs, iss.AuthorSubjectId, iss.ClosedBySubjectId, iss.ClaimedBySubjectId)
		subjectIDs = append(subjectIDs, iss.Assignees...)
		if iss.Attribution != nil {
			attrs = append(attrs, iss.Attribution)
		}
	}
	if s.Auth != nil {
		usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, subjectIDs...)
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
			if u := usernames[strings.TrimSpace(iss.ClaimedBySubjectId)]; u != "" {
				iss.ClaimedByUsername = u
			}
			for i, sid := range iss.Assignees {
				if u := usernames[strings.TrimSpace(sid)]; u != "" {
					iss.Assignees[i] = u
				}
			}
		}
	}
	return svckit.EnrichActorAttributions(ctx, s.Auth, s.Agents, attrs...)
}

func (s *Service) resolveIssueCommentUsers(ctx context.Context, comments ...*corev1.IssueComment) error {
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
		usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, subjectIDs...)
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
	return svckit.EnrichActorAttributions(ctx, s.Auth, s.Agents, attrs...)
}
