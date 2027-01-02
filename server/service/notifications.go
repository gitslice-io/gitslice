package service

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

// NotificationService is an alias for the isolated notification domain service
// so service.Handlers, gRPC registration, and generated ConnectRPC adapters
// remain source-compatible while keeping notification and watch logic isolated
// from package service internals.
type NotificationService = notification.Service

func notifyChangesetApproved(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, approverSubjectID string) {
	notification.NotifyChangesetApproved(ctx, auth, store, cs, approverSubjectID)
}

func notifyChangesetChangesRequested(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, reviewerSubjectID, reviewBody string) {
	notification.NotifyChangesetChangesRequested(ctx, auth, store, cs, reviewerSubjectID, reviewBody)
}

func notifyChangesetCommented(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, commenterSubjectID, commentPath, threadID, commentBody, commentID string) {
	notification.NotifyChangesetCommented(ctx, auth, store, cs, commenterSubjectID, commentPath, threadID, commentBody, commentID)
}

func notifyChangesetCommentedRecipients(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, commenterSubjectID string, extraRecipients []string, commentPath, threadID, commentBody, commentID string) {
	notification.NotifyChangesetCommentedRecipients(ctx, auth, store, cs, commenterSubjectID, extraRecipients, commentPath, threadID, commentBody, commentID)
}

func notifyPatchsetCIApproved(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, patchset *corev1.Patchset, approverSubjectID string) {
	notification.NotifyPatchsetCIApproved(ctx, auth, store, cs, patchset, approverSubjectID)
}

func notifyChangesetSubmitted(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, submitterSubjectID string) {
	notification.NotifyChangesetSubmitted(ctx, auth, store, cs, submitterSubjectID)
}

func notifyExternalCIApprovalNeeded(ctx context.Context, auth storage.AuthStore, slices storage.SliceStore, store storage.NotificationStore, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, proposerSubjectID string) {
	notification.NotifyExternalCIApprovalNeeded(ctx, auth, slices, store, cs, slice, patchset, proposerSubjectID)
}

func notifyChangesetEscalation(ctx context.Context, auth roleAndSubjectStore, store storage.NotificationStore, cs *corev1.Changeset, actorSubjectID string, extraRecipients []string, title, body, href, dedupeKey string) {
	notification.NotifyChangesetEscalation(ctx, auth, store, cs, actorSubjectID, extraRecipients, title, body, href, dedupeKey)
}
