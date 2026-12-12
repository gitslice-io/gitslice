// Package decision implements corev1.DecisionServiceServer for first-class
// Human-in-the-Loop (HITL) decision requests, resolution notifications, and
// optional repository decision record commits.
package decision

import (
	"context"
	"fmt"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CommitDecisionFileFunc optionally commits a resolved decision record into the
// repository at commitToPath and returns the landed commit ID.
type CommitDecisionFileFunc func(ctx context.Context, sliceRef *corev1.SliceRef, filePath string, content []byte, message string) (string, error)

// Service implements gitslice.core.v1.DecisionService.
type Service struct {
	Auth               storage.AuthStore
	Slices             storage.SliceStore
	Agents             storage.AgentStore
	Decisions          storage.DecisionStore
	Notifications      storage.NotificationStore
	CommitDecisionFile CommitDecisionFileFunc
}

func (s *Service) CreateDecision(ctx context.Context, req *corev1.CreateDecisionRequest) (*corev1.Decision, error) {
	if s.Decisions == nil {
		return nil, status.Error(codes.Unavailable, "decisions are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	var sliceID string
	var sliceRef *corev1.SliceRef
	if req.GetSlice() != nil {
		sl, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionPropose)
		if err != nil {
			return nil, err
		}
		sliceID = sl.GetId()
		sliceRef = sl.GetRef()
		account = sl.GetRef().GetAccount()
	} else {
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "account or slice is required")
		}
		if err := svckit.AuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionPropose); err != nil {
			return nil, err
		}
	}
	storeCtx, _ := svckit.WithCapturedAttribution(ctx, s.Auth, subjectID)
	d, err := s.Decisions.CreateDecision(storeCtx, storage.CreateDecisionInput{
		Account:            account,
		SliceID:            sliceID,
		Slice:              sliceRef,
		Title:              req.GetTitle(),
		Question:           req.GetQuestion(),
		Options:            req.GetOptions(),
		IssueID:            req.GetIssueId(),
		ChangesetID:        req.GetChangesetId(),
		RunID:              req.GetRunId(),
		ContextLinks:       req.GetContextLinks(),
		RiskLevel:          req.GetRiskLevel(),
		EstimatedCost:      req.GetEstimatedCost(),
		CommitToPath:       req.GetCommitToPath(),
		CreatedBySubjectID: subjectID,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveDecisionUsers(ctx, d); err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyDecisionRequested(ctx, d, sliceID, subjectID)
	return d, nil
}

func (s *Service) GetDecision(ctx context.Context, req *corev1.GetDecisionRequest) (*corev1.Decision, error) {
	if s.Decisions == nil {
		return nil, status.Error(codes.Unavailable, "decisions are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.loadAuthorizedDecision(ctx, subjectID, req.GetId(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	if err := s.resolveDecisionUsers(ctx, d); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return d, nil
}

func (s *Service) ListDecisions(ctx context.Context, req *corev1.ListDecisionsRequest) (*corev1.ListDecisionsResponse, error) {
	if s.Decisions == nil {
		return nil, status.Error(codes.Unavailable, "decisions are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	filter := storage.ListDecisionsFilter{
		Status: req.GetStatus(),
		Limit:  int(req.GetLimit()),
	}
	if req.GetSlice() != nil {
		sl, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		filter.SliceID = sl.GetId()
		filter.Account = sl.GetRef().GetAccount()
	} else {
		account := strings.TrimSpace(req.GetAccount())
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "account or slice is required")
		}
		if err := svckit.AuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
			return nil, err
		}
		filter.Account = account
	}
	res, err := s.Decisions.ListDecisions(ctx, filter)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveDecisionUsers(ctx, res.Decisions...); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.ListDecisionsResponse{
		Decisions:     res.Decisions,
		PendingCount:  res.PendingCount,
		ResolvedCount: res.ResolvedCount,
	}, nil
}

func (s *Service) ResolveDecision(ctx context.Context, req *corev1.ResolveDecisionRequest) (*corev1.Decision, error) {
	if s.Decisions == nil {
		return nil, status.Error(codes.Unavailable, "decisions are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	existing, err := s.loadAuthorizedDecision(ctx, subjectID, req.GetId(), authz.ActionReview)
	if err != nil {
		return nil, err
	}
	chosen := strings.TrimSpace(req.GetChosenOption())
	if !req.GetCancel() {
		if chosen == "" {
			return nil, status.Error(codes.InvalidArgument, "chosen_option is required unless cancel is true")
		}
		if len(existing.GetOptions()) > 0 {
			matched := ""
			for _, opt := range existing.GetOptions() {
				if strings.EqualFold(strings.TrimSpace(opt), chosen) {
					matched = opt
					break
				}
			}
			if matched == "" {
				return nil, status.Errorf(codes.InvalidArgument, "chosen_option %q is not in allowed options [%s]", chosen, strings.Join(existing.GetOptions(), ", "))
			}
			chosen = matched
		}
	}

	resolved, err := s.Decisions.ResolveDecision(ctx, storage.ResolveDecisionInput{
		ID:             existing.GetId(),
		ChosenOption:   chosen,
		Comment:        req.GetComment(),
		Cancel:         req.GetCancel(),
		ActorSubjectID: subjectID,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveDecisionUsers(ctx, resolved); err != nil {
		return nil, svckit.GRPCError(err)
	}

	// Optionally commit the signed Markdown decision record into the repository.
	if !req.GetCancel() && strings.TrimSpace(resolved.GetCommitToPath()) != "" && resolved.GetSlice() != nil && s.CommitDecisionFile != nil {
		recordBytes := renderDecisionMarkdown(resolved)
		msg := fmt.Sprintf("decision(%s): %s -> %s", resolved.GetId(), resolved.GetTitle(), resolved.GetChosenOption())
		if commitID, cerr := s.CommitDecisionFile(ctx, resolved.GetSlice(), resolved.GetCommitToPath(), recordBytes, msg); cerr == nil && commitID != "" {
			resolved.CommittedCommitId = commitID
			_ = s.Decisions.SetDecisionCommittedCommit(ctx, resolved.GetId(), commitID)
		}
	}

	s.notifyDecisionResolved(ctx, resolved, subjectID)
	return resolved, nil
}

func (s *Service) loadAuthorizedDecision(ctx context.Context, subjectID, id string, action authz.Action) (*corev1.Decision, error) {
	if strings.TrimSpace(id) == "" {
		return nil, status.Error(codes.InvalidArgument, "decision id is required")
	}
	d, err := s.Decisions.GetDecision(ctx, id)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if d.GetSlice() != nil {
		if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, d.GetSlice(), action); err != nil {
			return nil, err
		}
		return d, nil
	}
	if err := svckit.AuthorizeAccount(ctx, s.Auth, subjectID, d.GetAccount(), action); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Service) resolveDecisionUsers(ctx context.Context, decisions ...*corev1.Decision) error {
	if len(decisions) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, d := range decisions {
		if d == nil {
			continue
		}
		subjectIDs = append(subjectIDs, d.CreatedBySubjectId, d.ResolvedBySubjectId)
		if d.Attribution != nil {
			attrs = append(attrs, d.Attribution)
		}
	}
	if s.Auth != nil {
		usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, subjectIDs...)
		if err != nil {
			return err
		}
		for _, d := range decisions {
			if d == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(d.CreatedBySubjectId)]; u != "" {
				d.CreatedByUsername = u
			}
			if u := usernames[strings.TrimSpace(d.ResolvedBySubjectId)]; u != "" {
				d.ResolvedByUsername = u
			}
		}
	}
	return svckit.EnrichActorAttributions(ctx, s.Auth, s.Agents, attrs...)
}

func (s *Service) notifyDecisionRequested(ctx context.Context, d *corev1.Decision, sliceID, actorSubjectID string) {
	if s.Notifications == nil || s.Auth == nil || d == nil {
		return
	}
	members, err := s.Auth.ListAccountMembers(ctx, d.GetAccount())
	if err != nil {
		return
	}
	href := fmt.Sprintf("/accounts/%s/factory", d.GetAccount())
	for _, m := range members {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "owner" && role != "admin" && role != "writer" {
			continue
		}
		if m.SubjectID == "" || m.SubjectID == actorSubjectID {
			continue
		}
		_, _, _ = s.Notifications.CreateNotification(ctx, storage.Notification{
			RecipientSubjectID: m.SubjectID,
			Kind:               storage.NotificationKindDecisionRequested,
			ActorSubjectID:     actorSubjectID,
			Title:              "Decision needed: " + d.GetTitle(),
			Body:               d.GetQuestion(),
			Href:               href,
			ChangesetID:        d.GetChangesetId(),
			Account:            d.GetAccount(),
			SliceID:            sliceID,
			DedupeKey:          "decision.req:" + d.GetId() + ":" + m.SubjectID,
		})
	}
}

func (s *Service) notifyDecisionResolved(ctx context.Context, d *corev1.Decision, actorSubjectID string) {
	if s.Notifications == nil || d == nil || strings.TrimSpace(d.GetCreatedBySubjectId()) == "" {
		return
	}
	title := fmt.Sprintf("Decision resolved (%s): %s", d.GetChosenOption(), d.GetTitle())
	if d.GetStatus() == storage.DecisionStatusCanceled {
		title = "Decision canceled: " + d.GetTitle()
	}
	_, _, _ = s.Notifications.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: d.GetCreatedBySubjectId(),
		Kind:               storage.NotificationKindDecisionResolved,
		ActorSubjectID:     actorSubjectID,
		Title:              title,
		Body:               d.GetResolutionComment(),
		Href:               fmt.Sprintf("/accounts/%s/factory", d.GetAccount()),
		ChangesetID:        d.GetChangesetId(),
		Account:            d.GetAccount(),
		DedupeKey:          "decision.res:" + d.GetId(),
	})
}

func renderDecisionMarkdown(d *corev1.Decision) []byte {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString(fmt.Sprintf("decision_id: %q\n", d.GetId()))
	b.WriteString(fmt.Sprintf("status: %q\n", d.GetStatus()))
	b.WriteString(fmt.Sprintf("chosen_option: %q\n", d.GetChosenOption()))
	if d.GetRiskLevel() != "" {
		b.WriteString(fmt.Sprintf("risk_level: %q\n", d.GetRiskLevel()))
	}
	if d.GetEstimatedCost() != "" {
		b.WriteString(fmt.Sprintf("estimated_cost: %q\n", d.GetEstimatedCost()))
	}
	resolvedBy := d.GetResolvedByUsername()
	if resolvedBy == "" {
		resolvedBy = d.GetResolvedBySubjectId()
	}
	b.WriteString(fmt.Sprintf("resolved_by: %q\n", resolvedBy))
	b.WriteString(fmt.Sprintf("resolved_at: %q\n", d.GetResolvedAt()))
	b.WriteString("---\n\n")
	b.WriteString("# " + d.GetTitle() + "\n\n")
	b.WriteString("## Question\n\n" + d.GetQuestion() + "\n\n")
	b.WriteString("## Resolution\n\n")
	b.WriteString(fmt.Sprintf("- **Chosen option:** %s\n", d.GetChosenOption()))
	b.WriteString(fmt.Sprintf("- **Resolved by:** %s\n", resolvedBy))
	if d.GetResolutionComment() != "" {
		b.WriteString("\n" + d.GetResolutionComment() + "\n")
	}
	return []byte(b.String())
}
