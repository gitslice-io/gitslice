package service

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *ChangesetService) ListReviewThreads(ctx context.Context, req *corev1.ListReviewThreadsRequest) (*corev1.ListReviewThreadsResponse, error) {
	subjectID := optionalSubject(ctx)
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	threads, err := s.Changesets.ListReviewThreads(ctx, cs.GetId(), req.GetStatus())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveReviewThreadUsers(ctx, threads...); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ListReviewThreadsResponse{Threads: threads}, nil
}

func (s *ChangesetService) CreateReviewThread(ctx context.Context, req *corev1.CreateReviewThreadRequest) (*corev1.ReviewThread, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	th, err := s.Changesets.CreateReviewThread(storeCtx, storage.CreateReviewThreadInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      req.GetPatchsetId(),
		Path:            req.GetPath(),
		Side:            req.GetSide(),
		StartLine:       req.GetStartLine(),
		EndLine:         req.GetEndLine(),
		AuthorSubjectID: subjectID,
		Body:            req.GetBody(),
		Suggestion:      req.GetSuggestion(),
		Severity:        req.GetSeverity(),
		ReproPatch:      req.GetReproPatch(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyChangesetSlice(ctx, cs, "review.updated", cs.GetId())
	if err := s.resolveReviewThreadUsers(ctx, th); err != nil {
		return nil, grpcError(err)
	}
	s.onHumanCommentMaybePauseLoop(ctx, cs, subjectID)
	notifyChangesetCommented(ctx, s.Auth, s.Notifications, cs, subjectID, th.GetPath(), th.GetId(), req.GetBody(), th.GetId())
	return th, nil
}

func (s *ChangesetService) ReplyReviewThread(ctx context.Context, req *corev1.ReplyReviewThreadRequest) (*corev1.ReviewComment, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	comment, err := s.Changesets.ReplyReviewThread(storeCtx, storage.ReplyReviewThreadInput{
		ChangesetID:     cs.GetId(),
		ThreadID:        req.GetThreadId(),
		AuthorSubjectID: subjectID,
		Body:            req.GetBody(),
		Suggestion:      req.GetSuggestion(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyChangesetSlice(ctx, cs, "review.updated", cs.GetId())
	if err := s.resolveReviewCommentUsers(ctx, comment); err != nil {
		return nil, grpcError(err)
	}
	s.onHumanCommentMaybePauseLoop(ctx, cs, subjectID)
	var threadRecipients []string
	var threadPath string
	if threads, terr := s.Changesets.ListReviewThreads(ctx, cs.GetId(), ""); terr == nil {
		targetThreadID := strings.TrimSpace(req.GetThreadId())
		for _, th := range threads {
			if th == nil || th.GetId() != targetThreadID {
				continue
			}
			threadPath = th.GetPath()
			if creator := strings.TrimSpace(th.GetCreatedBySubjectId()); creator != "" {
				threadRecipients = append(threadRecipients, creator)
			}
			for _, c := range th.GetComments() {
				if c == nil {
					continue
				}
				if author := strings.TrimSpace(c.GetAuthorSubjectId()); author != "" {
					threadRecipients = append(threadRecipients, author)
				}
			}
			break
		}
	}
	notifyChangesetCommentedRecipients(ctx, s.Auth, s.Notifications, cs, subjectID, threadRecipients, threadPath, req.GetThreadId(), req.GetBody(), comment.GetId())
	return comment, nil
}

func (s *ChangesetService) SetReviewThreadStatus(ctx context.Context, req *corev1.SetReviewThreadStatusRequest) (*corev1.ReviewThread, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	// Allow changeset authors, collaborators, or reviewers to resolve/address/reopen threads.
	isAuthor := subjectID == strings.TrimSpace(cs.GetAuthor()) || hasCollaboratorSubject(cs, subjectID)
	if !isAuthor {
		if _, rerr := s.getChangesetWithSliceAction(ctx, subjectID, cs.GetId(), authz.ActionReview); rerr != nil {
			// Also allow the thread creator to resolve/reopen their own thread.
			threads, terr := s.Changesets.ListReviewThreads(ctx, cs.GetId(), "")
			if terr != nil {
				return nil, grpcError(terr)
			}
			isCreator := false
			for _, th := range threads {
				if th.GetId() == strings.TrimSpace(req.GetThreadId()) && th.GetCreatedBySubjectId() == subjectID {
					isCreator = true
					break
				}
			}
			if !isCreator {
				return nil, status.Error(codes.PermissionDenied, "only the changeset author, thread author, or a reviewer can update a thread's status")
			}
		}
	}
	th, err := s.Changesets.SetReviewThreadStatus(ctx, cs.GetId(), req.GetThreadId(), req.GetStatus(), subjectID, req.GetAddressedInPatchsetId())
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyChangesetSlice(ctx, cs, "review.updated", cs.GetId())
	if err := s.resolveReviewThreadUsers(ctx, th); err != nil {
		return nil, grpcError(err)
	}
	s.onThreadStatusChanged(ctx, cs, subjectID, th)
	return th, nil
}

func (s *ChangesetService) SubmitChangesetReview(ctx context.Context, req *corev1.SubmitChangesetReviewRequest) (*corev1.ChangesetReview, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	verdict := strings.ToLower(strings.TrimSpace(req.GetVerdict()))
	action := authz.ActionReview
	if verdict == "commented" {
		action = authz.ActionPropose
	}
	var cs *corev1.Changeset
	if action == authz.ActionReview {
		cs, err = s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionReview)
	} else {
		cs, err = s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	}
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	rev, err := s.Changesets.SubmitChangesetReview(storeCtx, storage.SubmitReviewInput{
		ChangesetID: cs.GetId(),
		SubjectID:   subjectID,
		Verdict:     verdict,
		Body:        req.GetBody(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	s.notifyChangesetSlice(ctx, cs, "review.updated", cs.GetId())
	if err := s.resolveChangesetReviewUsers(ctx, rev); err != nil {
		return nil, grpcError(err)
	}
	s.onReviewSubmitted(ctx, cs, subjectID, rev)
	switch verdict {
	case "approved":
		notifyChangesetApproved(ctx, s.Auth, s.Notifications, cs, subjectID)
	case "changes_requested":
		notifyChangesetChangesRequested(ctx, s.Auth, s.Notifications, cs, subjectID, req.GetBody())
	case "commented":
		notifyChangesetCommented(ctx, s.Auth, s.Notifications, cs, subjectID, "", "", req.GetBody(), rev.GetId())
	}
	return rev, nil
}

func (s *ChangesetService) ListChangesetReviews(ctx context.Context, req *corev1.ListChangesetReviewsRequest) (*corev1.ListChangesetReviewsResponse, error) {
	subjectID := optionalSubject(ctx)
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	reviews, err := s.Changesets.ListChangesetReviews(ctx, cs.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveChangesetReviewUsers(ctx, reviews...); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ListChangesetReviewsResponse{Reviews: reviews}, nil
}

func (s *ChangesetService) GetChangesetReviewContext(ctx context.Context, req *corev1.GetChangesetReviewContextRequest) (*corev1.ChangesetReviewContext, error) {
	subjectID := optionalSubject(ctx)
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	threads, err := s.Changesets.ListReviewThreads(ctx, cs.GetId(), "")
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.resolveReviewThreadUsers(ctx, threads...); err != nil {
		return nil, grpcError(err)
	}

	var loopProto *corev1.ChangesetReviewLoop
	loopLastReviewedPS := ""
	if loop, lerr := s.Changesets.GetReviewLoop(ctx, cs.GetId()); lerr == nil && loop != nil {
		loopLastReviewedPS = strings.TrimSpace(loop.LastReviewedPatchsetID)
		loopProto = s.reviewLoopToProto(ctx, *loop, cs.GetWaitingOn())
	}

	fromPS := strings.TrimSpace(req.GetFromPatchsetId())
	if fromPS == "" && subjectID != "" {
		if reviews, rerr := s.Changesets.ListChangesetReviews(ctx, cs.GetId()); rerr == nil {
			for i := len(reviews) - 1; i >= 0; i-- {
				rev := reviews[i]
				if rev != nil && strings.TrimSpace(rev.GetSubjectId()) == subjectID && strings.TrimSpace(rev.GetPatchsetId()) != "" {
					fromPS = strings.TrimSpace(rev.GetPatchsetId())
					break
				}
			}
		}
	}
	if fromPS == "" {
		fromPS = loopLastReviewedPS
	}

	var openThreads []*corev1.ReviewThread
	var addressedThreads []*corev1.ReviewThread
	var resolvedSummaries []*corev1.ReviewThreadSummary
	for _, th := range threads {
		if th == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(th.GetStatus())) {
		case "resolved":
			summary := ""
			if len(th.GetComments()) > 0 {
				summary = firstLineSummary(th.GetComments()[0].GetBody(), 160)
			}
			resolvedSummaries = append(resolvedSummaries, &corev1.ReviewThreadSummary{
				Id:                 th.GetId(),
				Path:               th.GetPath(),
				Side:               th.GetSide(),
				StartLine:          th.GetStartLine(),
				EndLine:            th.GetEndLine(),
				Status:             th.GetStatus(),
				Severity:           th.GetSeverity(),
				Summary:            summary,
				ResolvedByUsername: th.GetResolvedByUsername(),
				ReopenCount:        th.GetReopenCount(),
			})
		case "addressed":
			addressedThreads = append(addressedThreads, th)
		default:
			openThreads = append(openThreads, th)
		}
	}

	return &corev1.ChangesetReviewContext{
		ChangesetId:             cs.GetId(),
		FromPatchsetId:          fromPS,
		ToPatchsetId:            cs.GetCurrentPatchsetId(),
		OpenThreads:             openThreads,
		AddressedThreads:        addressedThreads,
		ResolvedThreadSummaries: resolvedSummaries,
		ReviewLoop:              loopProto,
		WaitingOn:               cs.GetWaitingOn(),
	}, nil
}

func firstLineSummary(body string, maxLen int) string {
	s := strings.TrimSpace(body)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen] + "…"
	}
	return s
}

func (s *ChangesetService) populateReviewSummaries(ctx context.Context, changesets ...*corev1.Changeset) {
	if s == nil || s.Changesets == nil || len(changesets) == 0 {
		return
	}
	counts := s.fetchReviewSummaryCounts(ctx, changesets...)
	applyReviewSummaries(changesets, counts)
}

func (s *ChangesetService) fetchReviewSummaryCounts(ctx context.Context, changesets ...*corev1.Changeset) map[string]storage.ChangesetReviewCounts {
	if s == nil || s.Changesets == nil || len(changesets) == 0 {
		return nil
	}
	refs := make([]storage.ChangesetPatchsetRef, 0, len(changesets))
	for _, cs := range changesets {
		if cs == nil || strings.TrimSpace(cs.GetId()) == "" {
			continue
		}
		psID := strings.TrimSpace(cs.GetCurrentPatchsetId())
		if psID == "" {
			if cur := currentPatchset(cs); cur != nil {
				psID = strings.TrimSpace(cur.GetId())
			}
		}
		refs = append(refs, storage.ChangesetPatchsetRef{
			ChangesetID: cs.GetId(),
			PatchsetID:  psID,
		})
	}
	counts, err := s.Changesets.ReviewSummaryCountsByChangesets(ctx, refs)
	if err != nil || len(counts) == 0 {
		return nil
	}
	return counts
}

func applyReviewSummaries(changesets []*corev1.Changeset, counts map[string]storage.ChangesetReviewCounts) {
	if len(counts) == 0 {
		return
	}
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		if c, ok := counts[cs.GetId()]; ok {
			cs.ReviewThreadCount = c.TotalThreads
			cs.UnresolvedThreadCount = c.UnresolvedThreads
			cs.ReviewCount = c.TotalReviews
			cs.ChangesRequestedCount = c.ChangesRequested
		}
	}
}

func (s *ChangesetService) resolveReviewThreadUsers(ctx context.Context, threads ...*corev1.ReviewThread) error {
	if len(threads) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, th := range threads {
		if th == nil {
			continue
		}
		if sid := strings.TrimSpace(th.CreatedBySubjectId); sid != "" {
			subjectIDs = append(subjectIDs, sid)
		}
		if sid := strings.TrimSpace(th.ResolvedBySubjectId); sid != "" {
			subjectIDs = append(subjectIDs, sid)
		}
		for _, c := range th.Comments {
			if c == nil {
				continue
			}
			if sid := strings.TrimSpace(c.AuthorSubjectId); sid != "" {
				subjectIDs = append(subjectIDs, sid)
			}
			if c.Attribution != nil {
				attrs = append(attrs, c.Attribution)
			}
		}
	}
	if len(subjectIDs) > 0 && s.Auth != nil {
		usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, uniqueNonEmptyStrings(subjectIDs...)...)
		if err != nil {
			return err
		}
		for _, th := range threads {
			if th == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(th.CreatedBySubjectId)]; u != "" {
				th.CreatedByUsername = u
			}
			if u := usernames[strings.TrimSpace(th.ResolvedBySubjectId)]; u != "" {
				th.ResolvedByUsername = u
			}
			for _, c := range th.Comments {
				if c == nil {
					continue
				}
				if u := usernames[strings.TrimSpace(c.AuthorSubjectId)]; u != "" {
					c.AuthorUsername = u
				}
			}
		}
	}
	return enrichActorAttributions(ctx, s.Auth, s.Runners, attrs...)
}

func (s *ChangesetService) resolveReviewCommentUsers(ctx context.Context, comments ...*corev1.ReviewComment) error {
	if len(comments) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, c := range comments {
		if c == nil {
			continue
		}
		if sid := strings.TrimSpace(c.AuthorSubjectId); sid != "" {
			subjectIDs = append(subjectIDs, sid)
		}
		if c.Attribution != nil {
			attrs = append(attrs, c.Attribution)
		}
	}
	if len(subjectIDs) > 0 && s.Auth != nil {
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
	return enrichActorAttributions(ctx, s.Auth, s.Runners, attrs...)
}

func (s *ChangesetService) resolveChangesetReviewUsers(ctx context.Context, reviews ...*corev1.ChangesetReview) error {
	if len(reviews) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, rev := range reviews {
		if rev == nil {
			continue
		}
		if sid := strings.TrimSpace(rev.SubjectId); sid != "" {
			subjectIDs = append(subjectIDs, sid)
		}
		if rev.Attribution != nil {
			attrs = append(attrs, rev.Attribution)
		}
	}
	if len(subjectIDs) > 0 && s.Auth != nil {
		usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, uniqueNonEmptyStrings(subjectIDs...)...)
		if err != nil {
			return err
		}
		for _, rev := range reviews {
			if rev == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(rev.SubjectId)]; u != "" {
				rev.Username = u
			}
		}
	}
	return enrichActorAttributions(ctx, s.Auth, s.Runners, attrs...)
}
