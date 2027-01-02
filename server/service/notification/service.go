// Package notification implements corev1.NotificationServiceServer, notification
// recipient expansion and delivery helpers, and the live watch hub / store
// wrappers / streaming watch sessions.
package notification

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ActionItemProvider fetches live actionable items (pending agent claims and
// organization invitations) for the unified notification inbox.
type ActionItemProvider interface {
	ListPendingClaims(ctx context.Context, req *corev1.ListPendingClaimsRequest) (*corev1.ListPendingClaimsResponse, error)
	ListMyInvitations(ctx context.Context, req *corev1.ListMyInvitationsRequest) (*corev1.ListMyInvitationsResponse, error)
}

// WorkflowFolderReadAuthorizer authorizes reading non-changeset workflow
// runs in an account folder. When nil, watch authorization falls back to
// account-level read authorization.
type WorkflowFolderReadAuthorizer func(ctx context.Context, subjectID, account, folder string) error

// AccountRunnersProvider fetches authorized, enriched runner records for an
// account so WatchEvents can populate WatchEvent.runner without extra client
// round-trips. When nil, watch sessions fall back to Runners.ListRunnersForAccounts.
type AccountRunnersProvider func(ctx context.Context, subjectID, account string) ([]*corev1.Runner, error)

// Service implements gitslice.core.v1.NotificationService, unifying persisted
// activity notifications with live actionable items (pending agent claims and
// organization invitations) and real-time event streaming.
type Service struct {
	Mirrors                     storage.GitMirrorStore
	Auth                        storage.AuthStore
	Changesets                  storage.ChangesetStore
	Slices                      storage.SliceStore
	Workflows                   storage.WorkflowV2Store
	Notifications               storage.NotificationStore
	Runners                     storage.RunnerStore
	DomainEvents                storage.DomainEventStore
	ActionItems                 ActionItemProvider
	AuthorizeWorkflowFolderRead WorkflowFolderReadAuthorizer
	ListAccountRunners          AccountRunnersProvider
	WorkflowRunProto            func(context.Context, storage.WorkflowRunRecord) *corev1.WorkflowRun
	Watch                       *WatchHub
}

var _ corev1.NotificationServiceServer = (*Service)(nil)

func (s *Service) ListNotifications(ctx context.Context, req *corev1.ListNotificationsRequest) (*corev1.ListNotificationsResponse, error) {
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var (
		items       []storage.Notification
		unreadCount int
	)
	if s.Notifications != nil {
		items, unreadCount, err = s.Notifications.ListNotifications(ctx, subjectID, req.GetUnreadOnly(), limit)
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
	}

	dir := svckit.NewSubjectDirectory(s.Auth)
	out := make([]*corev1.Notification, 0, len(items))
	for _, n := range items {
		out = append(out, ToProto(ctx, dir, n))
	}

	var pendingClaims []*corev1.PendingClaim
	var pendingInvitations []*corev1.AccountInvitation
	if req.GetIncludeActionItems() && s.ActionItems != nil {
		if claimsResp, cerr := s.ActionItems.ListPendingClaims(ctx, &corev1.ListPendingClaimsRequest{}); cerr == nil && claimsResp != nil {
			pendingClaims = claimsResp.GetClaims()
		}
		if invResp, ierr := s.ActionItems.ListMyInvitations(ctx, &corev1.ListMyInvitationsRequest{}); ierr == nil && invResp != nil {
			pendingInvitations = invResp.GetInvitations()
		}
	}

	// Mirror alerts are live action items. Reading activity cannot clear a failing mirror,
	// and removing access, deleting the mirror or a successful push removes the item.
	var alerts []*corev1.MirrorAlert
	if req.GetIncludeActionItems() && s.Mirrors != nil && !svckit.HasRestrictedKey(ctx, subjectID) {
		mirrors, err := s.Mirrors.ListFailedPushMirrors(ctx, subjectID)
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		for _, m := range mirrors {
			if m.Paused {
				continue
			}
			reason := gitmirror.PushAlertReason(m.LastError, m.Failures)
			if reason == "" || m.AlertDismissedReason == reason {
				continue
			}
			alerts = append(alerts, &corev1.MirrorAlert{
				Slice:      &corev1.SliceRef{Account: m.Account, Slice: m.Slice},
				Reason:     reason,
				CanCompare: reason == "diverged",
			})
		}
	}
	return &corev1.ListNotificationsResponse{
		MirrorAlerts:       alerts,
		Notifications:      out,
		UnreadCount:        int32(unreadCount),
		PendingClaims:      pendingClaims,
		PendingInvitations: pendingInvitations,
		ActionableCount:    int32(unreadCount + len(pendingClaims) + len(pendingInvitations) + len(alerts)),
	}, nil
}

func (s *Service) MarkNotificationRead(ctx context.Context, req *corev1.MarkNotificationReadRequest) (*corev1.Notification, error) {
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Notifications == nil {
		return nil, status.Error(codes.Unavailable, "notifications are not enabled on this server")
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	n, err := s.Notifications.MarkNotificationRead(ctx, subjectID, id)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if s.Watch != nil {
		s.Watch.NotifyNotificationKind(ctx, subjectID, n.ID, "notification.updated")
	}
	return ToProto(ctx, svckit.NewSubjectDirectory(s.Auth), *n), nil
}

func (s *Service) MarkAllNotificationsRead(ctx context.Context, _ *corev1.MarkAllNotificationsReadRequest) (*corev1.MarkAllNotificationsReadResponse, error) {
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Notifications == nil {
		return &corev1.MarkAllNotificationsReadResponse{}, nil
	}
	updated, err := s.Notifications.MarkAllNotificationsRead(ctx, subjectID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if updated > 0 && s.Watch != nil {
		s.Watch.NotifyNotificationKind(ctx, subjectID, "", "notification.updated")
	}
	return &corev1.MarkAllNotificationsReadResponse{UpdatedCount: updated}, nil
}

func notificationSettingsToProto(p storage.NotificationPreferences) *corev1.NotificationSettings {
	return &corev1.NotificationSettings{
		AgentComments:      p.AgentComments,
		AgentReviews:       p.AgentReviews,
		HumanComments:      p.HumanComments,
		HumanReviews:       p.HumanReviews,
		Escalations:        p.Escalations,
		WorkflowFailures:   p.WorkflowFailures,
		ChangesetSubmitted: p.ChangesetSubmitted,
	}
}

func (s *Service) GetNotificationSettings(ctx context.Context, _ *corev1.GetNotificationSettingsRequest) (*corev1.NotificationSettings, error) {
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Notifications == nil {
		return notificationSettingsToProto(storage.DefaultNotificationPreferences(subjectID)), nil
	}
	prefs, err := s.Notifications.GetNotificationPreferences(ctx, subjectID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	return notificationSettingsToProto(prefs), nil
}

func (s *Service) UpdateNotificationSettings(ctx context.Context, req *corev1.UpdateNotificationSettingsRequest) (*corev1.NotificationSettings, error) {
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Notifications == nil {
		return nil, status.Error(codes.Unavailable, "notifications are not enabled on this server")
	}
	in := req.GetSettings()
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "settings is required")
	}
	updated, err := s.Notifications.UpsertNotificationPreferences(ctx, storage.NotificationPreferences{
		SubjectID:          subjectID,
		AgentComments:      in.GetAgentComments(),
		AgentReviews:       in.GetAgentReviews(),
		HumanComments:      in.GetHumanComments(),
		HumanReviews:       in.GetHumanReviews(),
		Escalations:        in.GetEscalations(),
		WorkflowFailures:   in.GetWorkflowFailures(),
		ChangesetSubmitted: in.GetChangesetSubmitted(),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	return notificationSettingsToProto(updated), nil
}
