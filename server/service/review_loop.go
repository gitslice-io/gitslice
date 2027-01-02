package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	reviewLoopStatusActive    = "active"
	reviewLoopStatusPaused    = "paused"
	reviewLoopStatusConverged = "converged"
	reviewLoopStatusEscalated = "escalated"
	reviewLoopStatusStopped   = "stopped"

	defaultReviewLoopMaxRounds    = 5
	maxReviewLoopMaxRounds        = 30
	defaultReviewLoopSeverityGate = "p1"
	reviewLoopDisagreementReopens = 2
)

func normalizeReviewLoopSeverityGate(raw string) (string, error) {
	g := strings.ToLower(strings.TrimSpace(raw))
	if g == "" {
		return defaultReviewLoopSeverityGate, nil
	}
	switch g {
	case "p0", "p1", "p2", "all":
		return g, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "severity_gate must be p0, p1, p2, or all (got %q)", raw)
	}
}

func (s *ChangesetService) StartReviewLoop(ctx context.Context, req *corev1.StartReviewLoopRequest) (*corev1.ChangesetReviewLoop, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(cs.GetStatus()), "draft") {
		return nil, status.Error(codes.FailedPrecondition, "review loops can only be started on draft changesets")
	}
	maxRounds := req.GetMaxRounds()
	if maxRounds <= 0 {
		maxRounds = defaultReviewLoopMaxRounds
	}
	if maxRounds > maxReviewLoopMaxRounds {
		maxRounds = maxReviewLoopMaxRounds
	}
	gate, err := normalizeReviewLoopSeverityGate(req.GetSeverityGate())
	if err != nil {
		return nil, err
	}
	reviewers := uniqueNonEmptyStrings(req.GetReviewerWorkflowIds()...)
	loop, err := s.Changesets.UpsertReviewLoop(ctx, storage.ChangesetReviewLoop{
		ChangesetID:            cs.GetId(),
		Status:                 reviewLoopStatusActive,
		Round:                  0,
		MaxRounds:              maxRounds,
		SeverityGate:           gate,
		LastReviewedPatchsetID: "",
		AuthorWorkflowID:       strings.TrimSpace(req.GetAuthorWorkflowId()),
		ReviewerWorkflowIDs:    reviewers,
		EscalationReason:       "",
		StartedBySubjectID:     subjectID,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "reviewer", reviewers)
	s.notifyChangesetSlice(ctx, cs, "changeset.updated", cs.GetId())
	return s.reviewLoopToProto(ctx, *loop, "reviewer"), nil
}

func (s *ChangesetService) PauseReviewLoop(ctx context.Context, req *corev1.PauseReviewLoopRequest) (*corev1.ChangesetReviewLoop, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		reason = "human_takeover"
	}
	loop.Status = reviewLoopStatusPaused
	loop.EscalationReason = reason
	updated, err := s.Changesets.UpsertReviewLoop(ctx, *loop)
	if err != nil {
		return nil, grpcError(err)
	}
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)
	s.notifyChangesetSlice(ctx, cs, "changeset.updated", cs.GetId())
	return s.reviewLoopToProto(ctx, *updated, "human"), nil
}

func (s *ChangesetService) ResumeReviewLoop(ctx context.Context, req *corev1.ResumeReviewLoopRequest) (*corev1.ChangesetReviewLoop, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.GetChangesetId(), authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(cs.GetStatus()), "draft") {
		return nil, status.Error(codes.FailedPrecondition, "review loops can only be resumed on draft changesets")
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	addRounds := req.GetAddRounds()
	if addRounds < 0 {
		return nil, status.Error(codes.InvalidArgument, "add_rounds must not be negative")
	}
	if addRounds > 0 {
		loop.MaxRounds += addRounds
		if loop.MaxRounds > maxReviewLoopMaxRounds {
			loop.MaxRounds = maxReviewLoopMaxRounds
		}
	} else if loop.Round >= loop.MaxRounds {
		loop.MaxRounds = loop.Round + 3
		if loop.MaxRounds > maxReviewLoopMaxRounds {
			loop.MaxRounds = maxReviewLoopMaxRounds
		}
	}
	loop.Status = reviewLoopStatusActive
	loop.EscalationReason = ""
	updated, err := s.Changesets.UpsertReviewLoop(ctx, *loop)
	if err != nil {
		return nil, grpcError(err)
	}
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "reviewer", nil)
	s.notifyChangesetSlice(ctx, cs, "changeset.updated", cs.GetId())
	return s.reviewLoopToProto(ctx, *updated, "reviewer"), nil
}

func (s *ChangesetService) GetReviewLoop(ctx context.Context, req *corev1.GetReviewLoopRequest) (*corev1.ChangesetReviewLoop, error) {
	subjectID := optionalSubject(ctx)
	cs, err := s.getChangesetForAction(ctx, subjectID, req.GetChangesetId(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil {
		return nil, grpcError(err)
	}
	return s.reviewLoopToProto(ctx, *loop, cs.GetWaitingOn()), nil
}

func (s *ChangesetService) populateReviewLoop(ctx context.Context, cs *corev1.Changeset) {
	if s == nil || s.Changesets == nil || cs == nil || strings.TrimSpace(cs.GetId()) == "" {
		return
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil || loop == nil {
		return
	}
	cs.ReviewLoop = s.reviewLoopToProto(ctx, *loop, cs.GetWaitingOn())
}

func (s *ChangesetService) reviewLoopToProto(ctx context.Context, loop storage.ChangesetReviewLoop, waitingOn string) *corev1.ChangesetReviewLoop {
	startedByUsername := ""
	if s != nil && s.Auth != nil && strings.TrimSpace(loop.StartedBySubjectID) != "" {
		startedByUsername = newSubjectDirectory(s.Auth).bestEffortUsername(ctx, loop.StartedBySubjectID)
	}
	return &corev1.ChangesetReviewLoop{
		ChangesetId:            loop.ChangesetID,
		Status:                 loop.Status,
		Round:                  loop.Round,
		MaxRounds:              loop.MaxRounds,
		SeverityGate:           loop.SeverityGate,
		LastReviewedPatchsetId: loop.LastReviewedPatchsetID,
		AuthorWorkflowId:       loop.AuthorWorkflowID,
		ReviewerWorkflowIds:    slices.Clone(loop.ReviewerWorkflowIDs),
		EscalationReason:       loop.EscalationReason,
		StartedBySubjectId:     loop.StartedBySubjectID,
		StartedByUsername:      startedByUsername,
		CreatedAt:              loop.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:              loop.UpdatedAt.UTC().Format(time.RFC3339),
		WaitingOn:              strings.TrimSpace(waitingOn),
	}
}

func (s *ChangesetService) isHumanSubject(ctx context.Context, subjectID string) bool {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" || s.Auth == nil {
		return false
	}
	subjects, err := s.Auth.SubjectsByIDs(ctx, []string{subjectID})
	if err != nil {
		return false
	}
	subj, ok := subjects[subjectID]
	return ok && strings.EqualFold(strings.TrimSpace(subj.Kind), "user")
}

// onHumanCommentMaybePauseLoop pauses an active autonomous review loop when a
// human user jumps into the discussion so agents never overwrite or fight human edits.
func (s *ChangesetService) onHumanCommentMaybePauseLoop(ctx context.Context, cs *corev1.Changeset, actorSubjectID string) {
	if s == nil || s.Changesets == nil || cs == nil {
		return
	}
	if !s.isHumanSubject(ctx, actorSubjectID) {
		return
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil || loop == nil || loop.Status != reviewLoopStatusActive {
		return
	}
	loop.Status = reviewLoopStatusPaused
	loop.EscalationReason = "human_takeover"
	_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)
}

// onThreadStatusChanged enforces the disagreement circuit-breaker: if a thread
// is reopened at least twice during an active review loop, escalate to the human.
func (s *ChangesetService) onThreadStatusChanged(ctx context.Context, cs *corev1.Changeset, actorSubjectID string, th *corev1.ReviewThread) {
	if s == nil || s.Changesets == nil || cs == nil || th == nil {
		return
	}
	if th.GetStatus() != "open" || th.GetReopenCount() < reviewLoopDisagreementReopens {
		return
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil || loop == nil || loop.Status != reviewLoopStatusActive {
		return
	}
	loop.Status = reviewLoopStatusEscalated
	loop.EscalationReason = "disagreement"
	_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)

	label := notification.ChangesetShortLabel(cs)
	title := fmt.Sprintf("Agent disagreement on %s — human decision needed", label)
	body := fmt.Sprintf("Thread on %s was reopened %d times during round %d/%d.", firstNonEmptyString(th.GetPath(), "discussion"), th.GetReopenCount(), loop.Round, loop.MaxRounds)
	href := notification.ChangesetCommentHref(cs, th.GetPath(), th.GetId())
	notifyChangesetEscalation(ctx, s.Auth, s.Notifications, cs, actorSubjectID, []string{loop.StartedBySubjectID},
		title, body, href, fmt.Sprintf("escalation:disagreement:%s:%s:%d", cs.GetId(), th.GetId(), th.GetReopenCount()))
}

// onReviewSubmitted updates turn-taking state and drives the autonomous review
// loop state machine (convergence, next round, or round-cap escalation).
func (s *ChangesetService) onReviewSubmitted(ctx context.Context, cs *corev1.Changeset, reviewerSubjectID string, rev *corev1.ChangesetReview) {
	if s == nil || s.Changesets == nil || cs == nil || rev == nil {
		return
	}
	verdict := strings.ToLower(strings.TrimSpace(rev.GetVerdict()))
	if verdict != "approved" && verdict != "changes_requested" {
		return
	}

	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			// Even without an active loop, maintain waiting_on turn state cleanly.
			if verdict == "changes_requested" {
				_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "author", nil)
			} else if verdict == "approved" {
				_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)
			}
		}
		return
	}
	if loop.Status != reviewLoopStatusActive {
		return
	}

	loop.LastReviewedPatchsetID = rev.GetPatchsetId()
	label := notification.ChangesetShortLabel(cs)

	switch verdict {
	case "approved":
		openBlocking, berr := s.countUnresolvedBlockingThreads(ctx, cs.GetId(), loop.SeverityGate)
		if berr == nil && openBlocking == 0 {
			// Ensure any configured agent_approval or changes_requested gates are also satisfied
			// (e.g. a same-family approval must not prematurely converge a different_family gate).
			if !s.agentApprovalGatesSatisfied(ctx, cs.GetId()) {
				_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
				_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "reviewer", nil)
				return
			}
			loop.Status = reviewLoopStatusConverged
			loop.EscalationReason = "converged"
			_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
			_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)
			title := fmt.Sprintf("Agent review converged on %s — ready for sign-off", label)
			body := fmt.Sprintf("Approved after %d round(s) with 0 open blocking threads. %s", max(loop.Round, 1), strings.TrimSpace(cs.GetTitle()))
			notifyChangesetEscalation(ctx, s.Auth, s.Notifications, cs, reviewerSubjectID, []string{loop.StartedBySubjectID},
				title, body, notification.ChangesetHref(cs), fmt.Sprintf("escalation:converged:%s:%s", cs.GetId(), rev.GetPatchsetId()))
			return
		}
		// Approved verdict but blocking threads remain open: wait on author to close them.
		_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
		_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "author", nil)

	case "changes_requested":
		loop.Round++
		if loop.Round >= loop.MaxRounds {
			loop.Status = reviewLoopStatusEscalated
			loop.EscalationReason = "max_rounds"
			_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
			_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "human", nil)
			title := fmt.Sprintf("Review loop reached round cap (%d/%d) on %s", loop.Round, loop.MaxRounds, label)
			body := firstLineSummary(rev.GetBody(), 200)
			if body == "" {
				body = fmt.Sprintf("Paused after %d review rounds — click +3 Rounds or take over.", loop.Round)
			}
			notifyChangesetEscalation(ctx, s.Auth, s.Notifications, cs, reviewerSubjectID, []string{loop.StartedBySubjectID},
				title, body, notification.ChangesetHref(cs), fmt.Sprintf("escalation:max_rounds:%s:%d", cs.GetId(), loop.Round))
			return
		}
		_, _ = s.Changesets.UpsertReviewLoop(ctx, *loop)
		_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "author", nil)
	}
}

// onPatchsetPushed updates turn-taking state back to "reviewer" when a new
// patchset is uploaded during an active review loop.
func (s *ChangesetService) onPatchsetPushed(ctx context.Context, cs *corev1.Changeset) {
	if s == nil || s.Changesets == nil || cs == nil {
		return
	}
	loop, err := s.Changesets.GetReviewLoop(ctx, cs.GetId())
	if err != nil || loop == nil || loop.Status != reviewLoopStatusActive {
		return
	}
	_ = s.Changesets.SetChangesetTurnState(ctx, cs.GetId(), "reviewer", nil)
}

func (s *ChangesetService) agentApprovalGatesSatisfied(ctx context.Context, changesetID string) bool {
	if s == nil || s.Changesets == nil || strings.TrimSpace(changesetID) == "" {
		return true
	}
	fresh, err := s.Changesets.Get(ctx, changesetID)
	if err != nil || fresh == nil {
		return true
	}
	s.populateApprovalStatus(ctx, fresh)
	as := fresh.GetApprovalStatus()
	if as == nil {
		return true
	}
	for _, r := range as.GetRequirements() {
		if r == nil || r.GetSatisfied() {
			continue
		}
		switch r.GetKind() {
		case "agent_approval", "changes_requested":
			return false
		}
	}
	return true
}
