package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NotificationService implements gitslice.core.v1.NotificationService, unifying
// persisted activity notifications with live actionable items (pending agent
// claims and organization invitations).
type NotificationService struct {
	Auth          storage.AuthStore
	Changesets    storage.ChangesetStore
	Slices        storage.SliceStore
	Checks        storage.CheckStore
	Automations   storage.AutomationStore
	Notifications storage.NotificationStore
	AuthService   *AuthService
	AutomationSvc *AutomationService

	watch *watchHub
}

func (s *NotificationService) ListNotifications(ctx context.Context, req *corev1.ListNotificationsRequest) (*corev1.ListNotificationsResponse, error) {
	subjectID, err := requireSubject(ctx)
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
			return nil, grpcError(err)
		}
	}

	dir := newSubjectDirectory(s.Auth)
	out := make([]*corev1.Notification, 0, len(items))
	for _, n := range items {
		out = append(out, notificationProto(ctx, dir, n))
	}

	var pendingClaims []*corev1.PendingClaim
	var pendingInvitations []*corev1.AccountInvitation
	if req.GetIncludeActionItems() && s.AuthService != nil {
		if claimsResp, cerr := s.AuthService.ListPendingClaims(ctx, &corev1.ListPendingClaimsRequest{}); cerr == nil && claimsResp != nil {
			pendingClaims = claimsResp.GetClaims()
		}
		if invResp, ierr := s.AuthService.ListMyInvitations(ctx, &corev1.ListMyInvitationsRequest{}); ierr == nil && invResp != nil {
			pendingInvitations = invResp.GetInvitations()
		}
	}

	return &corev1.ListNotificationsResponse{
		Notifications:      out,
		UnreadCount:        int32(unreadCount),
		PendingClaims:      pendingClaims,
		PendingInvitations: pendingInvitations,
		ActionableCount:    int32(unreadCount + len(pendingClaims) + len(pendingInvitations)),
	}, nil
}

func (s *NotificationService) MarkNotificationRead(ctx context.Context, req *corev1.MarkNotificationReadRequest) (*corev1.Notification, error) {
	subjectID, err := requireSubject(ctx)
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
		return nil, grpcError(err)
	}
	return notificationProto(ctx, newSubjectDirectory(s.Auth), *n), nil
}

func (s *NotificationService) MarkAllNotificationsRead(ctx context.Context, _ *corev1.MarkAllNotificationsReadRequest) (*corev1.MarkAllNotificationsReadResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if s.Notifications == nil {
		return &corev1.MarkAllNotificationsReadResponse{}, nil
	}
	updated, err := s.Notifications.MarkAllNotificationsRead(ctx, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.MarkAllNotificationsReadResponse{UpdatedCount: updated}, nil
}

func notificationProto(ctx context.Context, dir subjectDirectory, n storage.Notification) *corev1.Notification {
	actorUsername := ""
	if n.ActorSubjectID != "" {
		actorUsername = dir.bestEffortUsername(ctx, n.ActorSubjectID)
	}
	p := &corev1.Notification{
		Id:             n.ID,
		Kind:           n.Kind,
		ActorSubjectId: n.ActorSubjectID,
		ActorUsername:  actorUsername,
		Title:          n.Title,
		Body:           n.Body,
		Href:           n.Href,
		ChangesetId:    n.ChangesetID,
		PatchsetId:     n.PatchsetID,
		Account:        n.Account,
		SliceId:        n.SliceID,
		Read:           n.ReadAt != nil,
		CreatedAt:      n.CreatedAt.UTC().Format(time.RFC3339),
	}
	if n.ReadAt != nil {
		p.ReadAt = n.ReadAt.UTC().Format(time.RFC3339)
	}
	return p
}

// expandNotificationRecipients returns deduplicated subject IDs for primaries
// plus any human controller owning a claimed agent in primaries, excluding
// actorSubjectID so users never notify themselves.
func expandNotificationRecipients(ctx context.Context, auth roleAndSubjectStore, primaries []string, actorSubjectID string) []string {
	actorSubjectID = strings.TrimSpace(actorSubjectID)
	seen := map[string]struct{}{}
	out := make([]string, 0, len(primaries)*2)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == actorSubjectID {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	var clean []string
	for _, id := range primaries {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		clean = append(clean, id)
		add(id)
	}
	if auth != nil && len(clean) > 0 {
		if subjects, err := auth.SubjectsByIDs(ctx, clean); err == nil {
			for _, id := range clean {
				if subj, ok := subjects[id]; ok && strings.TrimSpace(subj.ControllerSubjectID) != "" {
					add(subj.ControllerSubjectID)
				}
			}
		}
	}
	return out
}

func changesetShortLabel(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	if cs.GetNumber() > 0 {
		return fmt.Sprintf("#%d", cs.GetNumber())
	}
	return model.ShortChangesetID(cs.GetId())
}

func changesetHref(cs *corev1.Changeset) string {
	if cs == nil || strings.TrimSpace(cs.GetId()) == "" {
		return ""
	}
	return "/cs/" + model.ShortChangesetID(cs.GetId())
}

func actorDisplayName(ctx context.Context, auth roleAndSubjectStore, subjectID string) string {
	name := newSubjectDirectory(auth).bestEffortUsername(ctx, subjectID)
	if name == "" {
		return strings.TrimSpace(subjectID)
	}
	return name
}

func deliverNotifications(ctx context.Context, store storage.NotificationStore, recipients []string, tmpl storage.Notification) {
	if store == nil || len(recipients) == 0 {
		return
	}
	for _, recipient := range recipients {
		n := tmpl
		n.RecipientSubjectID = recipient
		if _, _, err := store.CreateNotification(ctx, n); err != nil {
			slog.WarnContext(ctx, "failed to create notification", "recipient", recipient, "kind", n.Kind, "error", err)
		}
	}
}

func notifyChangesetApproved(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, approverSubjectID string) {
	if store == nil || cs == nil {
		return
	}
	recipients := expandNotificationRecipients(ctx, auth, []string{cs.GetAuthor()}, approverSubjectID)
	if len(recipients) == 0 {
		return
	}
	approver := actorDisplayName(ctx, auth, approverSubjectID)
	label := changesetShortLabel(cs)
	title := fmt.Sprintf("%s approved %s", approver, label)
	body := strings.TrimSpace(cs.GetTitle())
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetApproved,
		ActorSubjectID: approverSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("approved:%s:%s:%s", cs.GetId(), cs.GetCurrentPatchsetId(), approverSubjectID),
	})
}

func notifyChangesetChangesRequested(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, reviewerSubjectID, reviewBody string) {
	if store == nil || cs == nil {
		return
	}
	recipients := expandNotificationRecipients(ctx, auth, []string{cs.GetAuthor()}, reviewerSubjectID)
	if len(recipients) == 0 {
		return
	}
	reviewer := actorDisplayName(ctx, auth, reviewerSubjectID)
	label := changesetShortLabel(cs)
	title := fmt.Sprintf("%s requested changes on %s", reviewer, label)
	body := strings.TrimSpace(reviewBody)
	if body == "" {
		body = strings.TrimSpace(cs.GetTitle())
	}
	if len(body) > 240 {
		body = body[:240] + "…"
	}
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetChangesRequested,
		ActorSubjectID: reviewerSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("changes_requested:%s:%s:%s", cs.GetId(), cs.GetCurrentPatchsetId(), reviewerSubjectID),
	})
}

func notifyChangesetCommented(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, commenterSubjectID, commentPath, commentBody, commentID string) {
	if store == nil || cs == nil {
		return
	}
	recipients := expandNotificationRecipients(ctx, auth, []string{cs.GetAuthor()}, commenterSubjectID)
	if len(recipients) == 0 {
		return
	}
	commenter := actorDisplayName(ctx, auth, commenterSubjectID)
	label := changesetShortLabel(cs)
	title := fmt.Sprintf("%s commented on %s", commenter, label)
	if strings.TrimSpace(commentPath) != "" {
		title = fmt.Sprintf("%s commented on %s (%s)", commenter, label, strings.TrimSpace(commentPath))
	}
	body := strings.TrimSpace(commentBody)
	if len(body) > 240 {
		body = body[:240] + "…"
	}
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCommented,
		ActorSubjectID: commenterSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("comment:%s:%s", cs.GetId(), commentID),
	})
}

func notifyPatchsetCIApproved(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, patchset *corev1.Patchset, approverSubjectID string) {
	if store == nil || cs == nil || patchset == nil {
		return
	}
	recipients := expandNotificationRecipients(ctx, auth, []string{cs.GetAuthor(), patchset.GetAuthor()}, approverSubjectID)
	if len(recipients) == 0 {
		return
	}
	approver := actorDisplayName(ctx, auth, approverSubjectID)
	label := changesetShortLabel(cs)
	title := fmt.Sprintf("%s approved CI on %s", approver, label)
	body := strings.TrimSpace(cs.GetTitle())
	if patchset.GetNumber() > 0 && body != "" {
		body = fmt.Sprintf("Patchset %d — %s", patchset.GetNumber(), body)
	}
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCIApproved,
		ActorSubjectID: approverSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     patchset.GetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("ci_approved:%s:%s", cs.GetId(), patchset.GetId()),
	})
}

func notifyChangesetSubmitted(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, submitterSubjectID string) {
	if store == nil || cs == nil {
		return
	}
	recipients := expandNotificationRecipients(ctx, auth, []string{cs.GetAuthor()}, submitterSubjectID)
	if len(recipients) == 0 {
		return
	}
	submitter := actorDisplayName(ctx, auth, submitterSubjectID)
	label := changesetShortLabel(cs)
	title := fmt.Sprintf("%s landed %s", submitter, label)
	body := strings.TrimSpace(cs.GetTitle())
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetSubmitted,
		ActorSubjectID: submitterSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     cs.GetCurrentPatchsetId(),
		Account:        cs.GetAuthoringSlice().GetAccount(),
		DedupeKey:      fmt.Sprintf("submitted:%s", cs.GetId()),
	})
}

const maxCIApprovalNeedRecipients = 25

// notifyExternalCIApprovalNeeded alerts slice/account reviewers when an
// external contributor uploads a patchset on a public slice whose CI is paused.
func notifyExternalCIApprovalNeeded(ctx context.Context, auth storage.AuthStore, slices storage.SliceStore, store storage.NotificationStore, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, proposerSubjectID string) {
	if store == nil || auth == nil || cs == nil || slice == nil || patchset == nil {
		return
	}
	allowed, err := authz.New(auth).AllowsPublicSliceAutoCompute(ctx, proposerSubjectID, cs.GetAuthor(), slice)
	if err != nil || allowed {
		return
	}
	var reviewers []string
	if account := strings.TrimSpace(slice.GetRef().GetAccount()); account != "" {
		if members, merr := auth.ListAccountMembers(ctx, account); merr == nil {
			for _, m := range members {
				switch strings.ToLower(strings.TrimSpace(m.Role)) {
				case "owner", "admin", "writer":
					reviewers = append(reviewers, m.SubjectID)
				}
			}
		}
	}
	if slices != nil {
		if sm, merr := slices.ListMembers(ctx, slice.GetId()); merr == nil {
			for _, m := range sm {
				switch strings.ToLower(strings.TrimSpace(m.Role)) {
				case "admin", "writer":
					reviewers = append(reviewers, m.SubjectID)
				}
			}
		}
	}
	recipients := expandNotificationRecipients(ctx, auth, reviewers, proposerSubjectID)
	if len(recipients) == 0 {
		return
	}
	if len(recipients) > maxCIApprovalNeedRecipients {
		recipients = recipients[:maxCIApprovalNeedRecipients]
	}
	proposer := actorDisplayName(ctx, auth, proposerSubjectID)
	label := changesetShortLabel(cs)
	sliceLabel := fmt.Sprintf("%s/%s", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	title := fmt.Sprintf("CI approval needed on %s (%s)", label, sliceLabel)
	body := fmt.Sprintf("%s proposed %s", proposer, strings.TrimSpace(cs.GetTitle()))
	deliverNotifications(ctx, store, recipients, storage.Notification{
		Kind:           storage.NotificationKindChangesetCIApprovalNeeded,
		ActorSubjectID: proposerSubjectID,
		Title:          title,
		Body:           body,
		Href:           changesetHref(cs),
		ChangesetID:    cs.GetId(),
		PatchsetID:     patchset.GetId(),
		Account:        slice.GetRef().GetAccount(),
		SliceID:        slice.GetId(),
		DedupeKey:      fmt.Sprintf("ci_needed:%s:%s", cs.GetId(), patchset.GetId()),
	})
}
