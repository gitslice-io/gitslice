package notification

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// WrapCheckStore wraps a CheckStore so check run mutations publish live wakeups
// to hub while preserving optional storage.BatchCheckRunSummaryStore.
func WrapCheckStore(inner storage.CheckStore, hub *WatchHub) storage.CheckStore {
	if inner == nil || hub == nil {
		return inner
	}
	wrapped := &watchCheckStore{CheckStore: inner, hub: hub}
	if batch, ok := inner.(storage.BatchCheckRunSummaryStore); ok {
		return &watchCheckStoreWithBatchSummary{watchCheckStore: wrapped, BatchCheckRunSummaryStore: batch}
	}
	return wrapped
}

type watchCheckStore struct {
	storage.CheckStore
	hub *WatchHub
}

type watchCheckStoreWithBatchSummary struct {
	*watchCheckStore
	storage.BatchCheckRunSummaryStore
}

func (s *watchCheckStore) CreateCheckRun(ctx context.Context, in storage.CheckRunInput) (*corev1.CheckRun, error) {
	run, err := s.CheckStore.CreateCheckRun(ctx, in)
	if err == nil && run != nil {
		s.hub.NotifyChangeset(ctx, run.GetChangesetId(), "check.updated")
	}
	return run, err
}

func (s *watchCheckStore) UpdateCheckRunStatus(ctx context.Context, runID, st string, exitCode int32, summary string) (*corev1.CheckRun, error) {
	run, err := s.CheckStore.UpdateCheckRunStatus(ctx, runID, st, exitCode, summary)
	if err == nil && run != nil {
		s.hub.NotifyChangeset(ctx, run.GetChangesetId(), "check.updated")
	}
	return run, err
}

func (s *watchCheckStore) CancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]*corev1.CheckRun, error) {
	runs, err := s.CheckStore.CancelOpenCheckRunsBeforePatchset(ctx, changesetID, currentPatchsetID)
	if err == nil && len(runs) > 0 {
		s.hub.NotifyChangeset(ctx, changesetID, "check.updated")
	}
	return runs, err
}

func (s *watchCheckStore) AppendCheckRunLog(ctx context.Context, runID string, seq int64, stream, chunk string) (bool, error) {
	inserted, err := s.CheckStore.AppendCheckRunLog(ctx, runID, seq, stream, chunk)
	if err == nil && inserted {
		s.hub.NotifyRunLogWithSource(ctx, runID, RunLogSignal{
			SourceRunID: runID,
			SourceKind:  "check",
			Offset:      seq,
			Stream:      stream,
			Chunk:       chunk,
		})
	}
	return inserted, err
}

// WrapAutomationStore wraps an AutomationStore so automation run mutations publish live wakeups to hub.
func WrapAutomationStore(inner storage.AutomationStore, hub *WatchHub) storage.AutomationStore {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchAutomationStore{AutomationStore: inner, hub: hub}
}

type watchAutomationStore struct {
	storage.AutomationStore
	hub *WatchHub
}

func (s *watchAutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	created, err := s.AutomationStore.CreateAutomationRuns(ctx, runs)
	if err == nil {
		for _, run := range created {
			s.hub.NotifyAutomationRun(ctx, run)
		}
	}
	return created, err
}

func (s *watchAutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.ClaimAutomationRun(ctx, id, lease)
	if err == nil && run != nil {
		s.hub.NotifyAutomationRun(ctx, *run)
	}
	return run, err
}

func (s *watchAutomationStore) ClaimAutomationRunForRunner(ctx context.Context, id string, lease time.Duration, daemonID string) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.ClaimAutomationRunForRunner(ctx, id, lease, daemonID)
	if err == nil && run != nil {
		s.hub.NotifyAutomationRun(ctx, *run)
	}
	return run, err
}

func (s *watchAutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, update storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.UpdateAutomationRun(ctx, id, from, update)
	if err == nil && run != nil {
		s.hub.NotifyAutomationRun(ctx, *run)
	}
	return run, err
}

func (s *watchAutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	err := s.AutomationStore.SetAutomationRunDetailsURL(ctx, id, url)
	if err == nil {
		if run, gerr := s.AutomationStore.GetAutomationRun(ctx, id); gerr == nil && run != nil {
			s.hub.NotifyAutomationRun(ctx, *run)
		}
	}
	return err
}

func (s *watchAutomationStore) AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error) {
	seq, err := s.AutomationStore.AppendAutomationRunLog(ctx, id, stream, chunk)
	if err == nil {
		s.hub.NotifyRunLogWithSource(ctx, id, RunLogSignal{
			SourceRunID: id,
			SourceKind:  "automation",
			Offset:      seq,
			Stream:      stream,
			Chunk:       chunk,
		})
	}
	return seq, err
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

func (s *watchChangesetStore) SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID string) (*corev1.ReviewThread, error) {
	res, err := s.ChangesetStore.SetReviewThreadStatus(ctx, changesetID, threadID, status, actorSubjectID)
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

func (s *watchChangesetStore) ReportCheckResult(ctx context.Context, changesetID, subjectID, checkName, st string) (*corev1.ReportCheckResultResponse, error) {
	res, err := s.ChangesetStore.ReportCheckResult(ctx, changesetID, subjectID, checkName, st)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "check.updated")
	}
	return res, err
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
