package notification

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// WrapWorkflowStore wraps a WorkflowV2Store so workflow run, log, and check
// verdict mutations publish live wakeups to hub.
func WrapWorkflowStore(inner storage.WorkflowV2Store, hub *WatchHub) storage.WorkflowV2Store {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchWorkflowStore{WorkflowV2Store: inner, hub: hub}
}

type watchWorkflowStore struct {
	storage.WorkflowV2Store
	hub *WatchHub
}

func (s *watchWorkflowStore) notifyRunByID(ctx context.Context, runID string) {
	if run, err := s.WorkflowV2Store.GetRun(ctx, runID); err == nil {
		s.hub.NotifyWorkflowRun(ctx, run)
	}
}

func (s *watchWorkflowStore) CreateRootRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	err := s.WorkflowV2Store.CreateRootRun(ctx, run)
	if err == nil {
		s.hub.NotifyWorkflowRun(ctx, run)
	}
	return err
}

func (s *watchWorkflowStore) CreateChildRun(ctx context.Context, parentRunID string, child storage.WorkflowRunRecord) error {
	err := s.WorkflowV2Store.CreateChildRun(ctx, parentRunID, child)
	if err == nil {
		s.hub.NotifyWorkflowRun(ctx, child)
	}
	return err
}

func (s *watchWorkflowStore) ClaimRunnerRun(ctx context.Context, runID, runnerID, sessionID, leaseID string, pendingSeq int64, dispatchTTL, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	run, lease, err := s.WorkflowV2Store.ClaimRunnerRun(ctx, runID, runnerID, sessionID, leaseID, pendingSeq, dispatchTTL, leaseTTL)
	if err == nil {
		s.notifyRunByID(ctx, runID)
	}
	return run, lease, err
}

func (s *watchWorkflowStore) StartHostedRun(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	run, lease, err := s.WorkflowV2Store.StartHostedRun(ctx, runID, leaseID, pendingSeq, leaseTTL)
	if err == nil {
		s.notifyRunByID(ctx, runID)
	}
	return run, lease, err
}

func (s *watchWorkflowStore) FinishRunAndPromoteStaged(ctx context.Context, runID string, epoch int, conclusion, reason string, exitCode *int) ([]storage.StagedCodeIntelRecord, error) {
	promoted, err := s.WorkflowV2Store.FinishRunAndPromoteStaged(ctx, runID, epoch, conclusion, reason, exitCode)
	if err == nil {
		s.notifyRunByID(ctx, runID)
	}
	return promoted, err
}

func (s *watchWorkflowStore) CancelRunTree(ctx context.Context, rootRunID, reason string) ([]string, error) {
	ids, err := s.WorkflowV2Store.CancelRunTree(ctx, rootRunID, reason)
	if err == nil {
		for _, id := range ids {
			s.notifyRunByID(ctx, id)
		}
	}
	return ids, err
}

func (s *watchWorkflowStore) CancelOpenRunsForChangesetBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]string, error) {
	ids, err := s.WorkflowV2Store.CancelOpenRunsForChangesetBeforePatchset(ctx, changesetID, currentPatchsetID)
	if err == nil {
		for _, id := range ids {
			s.notifyRunByID(ctx, id)
		}
	}
	return ids, err
}

func (s *watchWorkflowStore) SetRunDetailsURL(ctx context.Context, runID string, epoch int, detailsURL string) error {
	err := s.WorkflowV2Store.SetRunDetailsURL(ctx, runID, epoch, detailsURL)
	if err == nil {
		s.notifyRunByID(ctx, runID)
	}
	return err
}

func (s *watchWorkflowStore) AppendRunLog(ctx context.Context, runID string, epoch int, seq int64, stream, chunk string) (bool, int64, error) {
	inserted, assignedSeq, err := s.WorkflowV2Store.AppendRunLog(ctx, runID, epoch, seq, stream, chunk)
	if err == nil && inserted {
		s.hub.NotifyRunLog(ctx, runID, RunLogSignal{
			Seq:            assignedSeq,
			ExecutionEpoch: int32(epoch),
			Stream:         stream,
			Chunk:          chunk,
		})
	}
	return inserted, assignedSeq, err
}

func (s *watchWorkflowStore) RecordCheckEvidenceAndVerdict(ctx context.Context, ev storage.CheckEvidenceRecord, isOverride bool) (storage.CheckVerdictRecord, error) {
	verdict, err := s.WorkflowV2Store.RecordCheckEvidenceAndVerdict(ctx, ev, isOverride)
	if err == nil && ev.SubjectID != "" {
		if subj, serr := s.WorkflowV2Store.GetValidationSubject(ctx, ev.SubjectID); serr == nil && subj.ChangesetID != "" {
			s.hub.NotifyChangeset(ctx, subj.ChangesetID, "check.updated")
		}
	}
	return verdict, err
}

// WrapNotificationStore wraps a NotificationStore so newly inserted notifications publish live wakeups to hub.
func WrapNotificationStore(inner storage.NotificationStore, hub *WatchHub) storage.NotificationStore {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchNotificationStore{NotificationStore: inner, hub: hub}
}

type watchNotificationStore struct {
	storage.NotificationStore
	hub *WatchHub
}

func (s *watchNotificationStore) CreateNotification(ctx context.Context, n storage.Notification) (*storage.Notification, bool, error) {
	created, inserted, err := s.NotificationStore.CreateNotification(ctx, n)
	if err == nil && inserted && created != nil {
		s.hub.NotifyNotification(ctx, created.RecipientSubjectID, created.ID)
	}
	return created, inserted, err
}

// WrapChangesetStore wraps a ChangesetStore so changeset mutations publish live
// wakeups to hub while preserving optional DerivedIndexStore,
// PerRefOutboxStore, and DiffChangesetLoader interfaces implemented by inner.
func WrapChangesetStore(inner storage.ChangesetStore, hub *WatchHub) storage.ChangesetStore {
	if inner == nil || hub == nil {
		return inner
	}
	wrapped := &watchChangesetStore{ChangesetStore: inner, hub: hub}
	indexes, hasIndexes := inner.(storage.DerivedIndexStore)
	perRef, hasPerRef := inner.(storage.PerRefOutboxStore)
	diffLoader, hasDiff := inner.(storage.DiffChangesetLoader)
	switch {
	case hasIndexes && hasPerRef && hasDiff:
		return &watchChangesetStoreWithPerRefIndexesAndDiff{
			watchChangesetStoreWithPerRefIndexes: &watchChangesetStoreWithPerRefIndexes{
				watchChangesetStoreWithIndexes: &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes},
				PerRefOutboxStore:              perRef,
			},
			DiffChangesetLoader: diffLoader,
		}
	case hasIndexes && hasPerRef:
		return &watchChangesetStoreWithPerRefIndexes{
			watchChangesetStoreWithIndexes: &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes},
			PerRefOutboxStore:              perRef,
		}
	case hasIndexes && hasDiff:
		return &watchChangesetStoreWithIndexesAndDiff{
			watchChangesetStoreWithIndexes: &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes},
			DiffChangesetLoader:            diffLoader,
		}
	case hasIndexes:
		return &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes}
	case hasDiff:
		return &watchChangesetStoreWithDiff{watchChangesetStore: wrapped, DiffChangesetLoader: diffLoader}
	default:
		return wrapped
	}
}

type watchChangesetStore struct {
	storage.ChangesetStore
	hub *WatchHub
}

type watchChangesetStoreWithIndexes struct {
	*watchChangesetStore
	storage.DerivedIndexStore
}

type watchChangesetStoreWithPerRefIndexes struct {
	*watchChangesetStoreWithIndexes
	storage.PerRefOutboxStore
}

type watchChangesetStoreWithDiff struct {
	*watchChangesetStore
	storage.DiffChangesetLoader
}

type watchChangesetStoreWithIndexesAndDiff struct {
	*watchChangesetStoreWithIndexes
	storage.DiffChangesetLoader
}

type watchChangesetStoreWithPerRefIndexesAndDiff struct {
	*watchChangesetStoreWithPerRefIndexes
	storage.DiffChangesetLoader
}

func (s *watchChangesetStore) AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error) {
	added, err := s.ChangesetStore.AddPatchset(ctx, changesetID, expectedCurrentPatchsetID, patchset)
	if err == nil && added != nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return added, err
}

func (s *watchChangesetStore) Approve(ctx context.Context, changesetID, subjectID string) (*corev1.ApproveChangesetResponse, error) {
	res, err := s.ChangesetStore.Approve(ctx, changesetID, subjectID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) CreateReviewThread(ctx context.Context, in storage.CreateReviewThreadInput) (*corev1.ReviewThread, error) {
	res, err := s.ChangesetStore.CreateReviewThread(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "review.updated")
	}
	return res, err
}

func (s *watchChangesetStore) ReplyReviewThread(ctx context.Context, in storage.ReplyReviewThreadInput) (*corev1.ReviewComment, error) {
	res, err := s.ChangesetStore.ReplyReviewThread(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "review.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID, addressedInPatchsetID string) (*corev1.ReviewThread, error) {
	res, err := s.ChangesetStore.SetReviewThreadStatus(ctx, changesetID, threadID, status, actorSubjectID, addressedInPatchsetID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "review.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SubmitChangesetReview(ctx context.Context, in storage.SubmitReviewInput) (*corev1.ChangesetReview, error) {
	res, err := s.ChangesetStore.SubmitChangesetReview(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "review.updated")
	}
	return res, err
}

func (s *watchChangesetStore) UpsertReviewLoop(ctx context.Context, loop storage.ChangesetReviewLoop) (*storage.ChangesetReviewLoop, error) {
	res, err := s.ChangesetStore.UpsertReviewLoop(ctx, loop)
	if err == nil {
		s.hub.NotifyChangeset(ctx, loop.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SetChangesetTurnState(ctx context.Context, changesetID, waitingOn string, requestedReviewers []string) error {
	err := s.ChangesetStore.SetChangesetTurnState(ctx, changesetID, waitingOn, requestedReviewers)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return err
}

func (s *watchChangesetStore) Submit(ctx context.Context, changesetID, expectedCurrentPatchsetID string) (*corev1.SubmitChangesetResponse, error) {
	res, err := s.ChangesetStore.Submit(ctx, changesetID, expectedCurrentPatchsetID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SubmitChangeset(ctx context.Context, in storage.SubmitInput) (*corev1.SubmitChangesetResponse, error) {
	res, err := s.ChangesetStore.SubmitChangeset(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) PublishPending(ctx context.Context, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPending(ctx, limit)
	if published > 0 {
		s.hub.NotifyAll()
	}
	return published, err
}

func (s *watchChangesetStore) PublishPendingForRef(ctx context.Context, targetRef string, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPendingForRef(ctx, targetRef, limit)
	if published > 0 {
		s.hub.NotifyAll()
	}
	return published, err
}

func (s *watchChangesetStore) Abandon(ctx context.Context, changesetID string) error {
	err := s.ChangesetStore.Abandon(ctx, changesetID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return err
}

func (s *watchChangesetStore) MarkSubmittedFromExternal(ctx context.Context, changesetID, commitID string) (bool, error) {
	transitioned, err := s.ChangesetStore.MarkSubmittedFromExternal(ctx, changesetID, commitID)
	if err == nil && transitioned {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return transitioned, err
}
