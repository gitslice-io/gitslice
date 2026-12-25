package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func (q *LandQueue) runLane(lane *landLane) {
	defer q.wg.Done()
	defer q.cancelRemainingOnShutdown(lane)

	for {
		if q.isClosed() {
			return
		}
		if q.queuedCount(lane) == 0 {
			var idle <-chan time.Time
			var idleTimer *time.Timer
			if q.cfg.LaneIdleTimeout > 0 {
				idleTimer = time.NewTimer(q.cfg.LaneIdleTimeout)
				idle = idleTimer.C
			}
			select {
			case <-q.closingCh:
				stopTimer(idleTimer)
				return
			case <-q.rootCtx.Done():
				stopTimer(idleTimer)
				return
			case <-lane.wake:
				stopTimer(idleTimer)
			case <-idle:
				if q.tryReapLane(lane) {
					return
				}
				continue
			}
		}
		if q.cfg.BatchWindow > 0 && q.queuedCount(lane) < q.cfg.MaxBatchSize {
			if !q.sleep(q.cfg.BatchWindow) {
				return
			}
		}
		delay, wakeable := q.runLaneBatchWithLease(lane)
		if q.isClosed() {
			return // cancelRemainingOnShutdown cleans up in-memory state
		}
		if delay > 0 {
			if wakeable {
				if !q.sleepOrWake(lane, delay) {
					return
				}
			} else if !q.sleep(delay) {
				return
			}
		}
	}
}

func (q *LandQueue) runLaneBatchWithLease(lane *landLane) (time.Duration, bool) {
	if q.cfg.Coordinator != nil {
		leaseName := storage.LandQueueLeaseName(lane.key.String())
		acquired, err := q.cfg.Coordinator.TryAcquireLease(q.rootCtx, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
		if err != nil {
			if !q.isClosed() {
				slog.Warn("land queue lane lease acquire failed", "lane", lane.key.String(), "owner", q.leaseOwner, "error", err)
			}
			return q.cfg.LeaseRetryBackoff, false
		}
		if !acquired {
			return q.cfg.LeaseRetryBackoff, false
		}
		stopRenew := storage.KeepLeaseAlive(q.rootCtx, q.cfg.Coordinator, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
		defer func() {
			stopRenew()
			relCtx, relCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer relCancel()
			if relErr := q.cfg.Coordinator.ReleaseLease(relCtx, leaseName, q.leaseOwner); relErr != nil {
				slog.Warn("land queue lane lease release failed", "lane", lane.key.String(), "owner", q.leaseOwner, "error", relErr)
			}
		}()
	}

	if q.cfg.Store != nil {
		q.reconcileLaneFromStore(lane)
	}

	batch := q.nextCompatibleBatch(lane)
	if len(batch) == 0 {
		return 0, false
	}
	err := q.processBatch(lane, batch, false)
	if q.isClosed() {
		return 0, false
	}
	var waitErr *landWaitError
	if errors.As(err, &waitErr) {
		return q.requeueActiveAfterWait(lane, waitErr.reason), true
	}
	var infra *landInfraError
	if errors.As(err, &infra) {
		return q.requeueActiveAfterInfraError(lane, infra.err), false
	}
	q.clearActive(lane)
	return 0, false
}

func (q *LandQueue) requeueWaitingRecord(lane *landLane, rec *landRecord, reason string) {
	q.mu.Lock()
	if rec == nil || rec.entry.State.IsTerminal() {
		q.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	rec.entry.State = LandStateQueued
	rec.entry.BatchID = ""
	rec.entry.FailureReason = strings.TrimSpace(reason)
	rec.entry.UpdatedAt = now
	lane.active = removeLandRecord(lane.active, rec)
	lane.queued = append(lane.queued, rec)
	recomputeLandPositions(lane)
	snap := q.snapshotLocked(rec)
	q.mu.Unlock()
	q.persistEntry(snap)
}

func (q *LandQueue) requeueActiveAfterWait(lane *landLane, reason string) time.Duration {
	q.mu.Lock()
	now := time.Now().UTC()
	trimmedReason := strings.TrimSpace(reason)
	var (
		requeue []*landRecord
		toSave  []LandEntry
	)
	snapshot := append([]*landRecord(nil), lane.active...)
	for _, r := range snapshot {
		if r.entry.State.IsTerminal() {
			continue
		}
		r.entry.State = LandStateQueued
		r.entry.BatchID = ""
		r.entry.FailureReason = trimmedReason
		r.entry.UpdatedAt = now
		requeue = append(requeue, r)
		toSave = append(toSave, q.snapshotLocked(r))
	}
	lane.active = nil
	lane.validating = nil
	lane.queued = append(requeue, lane.queued...)
	recomputeLandPositions(lane)
	q.mu.Unlock()

	q.persistEntries(toSave)
	if len(requeue) == 0 {
		return 0
	}
	delay := q.cfg.PendingChecksBackoff
	if delay <= 0 {
		delay = defaultLandPendingChecksBackoff
	}
	return delay
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// sleep waits d or until the queue closes; it reports false on close.
func (q *LandQueue) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-q.closingCh:
		return false
	case <-q.rootCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// sleepOrWake waits d, until the lane is woken by new work, or until the queue
// closes; it reports false on close.
func (q *LandQueue) sleepOrWake(lane *landLane, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-q.closingCh:
		return false
	case <-q.rootCtx.Done():
		return false
	case <-lane.wake:
		return true
	case <-timer.C:
		return true
	}
}

func (q *LandQueue) queuedCount(lane *landLane) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(lane.queued)
}

// tryReapLane removes an idle lane so its worker can exit.
func (q *LandQueue) tryReapLane(lane *landLane) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(lane.queued) > 0 || len(lane.active) > 0 || q.lanes[lane.key] != lane {
		return false
	}
	delete(q.lanes, lane.key)
	return true
}

func (q *LandQueue) cancelRemainingOnShutdown(lane *landLane) {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Intentionally do NOT persist LandStateCanceled to Store on shutdown:
	// unlanded entries stay active in SQL so a surviving replica or restarted
	// server recovers and lands them cleanly across deploys/restarts.
	for _, r := range append(append([]*landRecord(nil), lane.active...), lane.queued...) {
		if !r.entry.State.IsTerminal() {
			q.finishRecordLocked(lane, r, LandStateCanceled, "", "land queue closed")
		}
	}
	lane.active = nil
	lane.queued = nil
	lane.validating = nil
}

// clearActive ends a batch. Every member should be terminal by now; any that
// is not goes back to the head of the queue rather than being orphaned.
func (q *LandQueue) clearActive(lane *landLane) {
	q.mu.Lock()
	now := time.Now().UTC()
	var (
		leftover []*landRecord
		toSave   []LandEntry
	)
	for _, r := range lane.active {
		if !r.entry.State.IsTerminal() {
			r.entry.State = LandStateQueued
			r.entry.BatchID = ""
			r.entry.UpdatedAt = now
			leftover = append(leftover, r)
			toSave = append(toSave, q.snapshotLocked(r))
		}
	}
	lane.active = nil
	lane.validating = nil
	if len(leftover) > 0 {
		lane.queued = append(leftover, lane.queued...)
		recomputeLandPositions(lane)
	}
	q.mu.Unlock()
	q.persistEntries(toSave)
}

// requeueActiveAfterInfraError puts every non-terminal active entry back at
// the head of the queue in order (never blaming them), ends entries that ran
// out of infrastructure retries as LandStateErrored, and returns the backoff.
func (q *LandQueue) requeueActiveAfterInfraError(lane *landLane, cause error) time.Duration {
	q.mu.Lock()
	msg := "infrastructure error"
	if cause != nil {
		msg = cause.Error()
	}
	now := time.Now().UTC()
	maxAttempts := 0
	var (
		requeue []*landRecord
		toSave  []LandEntry
	)
	snapshot := append([]*landRecord(nil), lane.active...)
	for _, r := range snapshot {
		if r.entry.State.IsTerminal() {
			continue
		}
		r.entry.InfraAttempts++
		r.entry.LastError = msg
		if r.entry.InfraAttempts > q.cfg.MaxInfraRetries {
			q.finishRecordLocked(lane, r, LandStateErrored, "",
				fmt.Sprintf("land infrastructure kept failing after %d attempts (changeset not blamed; enqueue again): %s", r.entry.InfraAttempts, msg))
			toSave = append(toSave, q.snapshotLocked(r))
			continue
		}
		r.entry.State = LandStateQueued
		r.entry.BatchID = ""
		r.entry.UpdatedAt = now
		if r.entry.InfraAttempts > maxAttempts {
			maxAttempts = r.entry.InfraAttempts
		}
		requeue = append(requeue, r)
		toSave = append(toSave, q.snapshotLocked(r))
	}
	lane.active = nil
	lane.validating = nil
	lane.queued = append(requeue, lane.queued...)
	recomputeLandPositions(lane)
	q.mu.Unlock()

	q.persistEntries(toSave)
	if len(requeue) == 0 {
		return 0
	}
	slog.Warn("land queue requeued batch after infrastructure error", "lane", lane.key.String(), "entries", len(requeue), "attempt", maxAttempts, "error", msg)
	delay := q.cfg.InfraRetryBackoff
	for i := 1; i < maxAttempts && delay < q.cfg.InfraRetryMaxBackoff; i++ {
		delay *= 2
	}
	if delay > q.cfg.InfraRetryMaxBackoff {
		delay = q.cfg.InfraRetryMaxBackoff
	}
	return delay
}

// nextCompatibleBatch takes up to MaxBatchSize mutually path-disjoint
// entries off the queue. The oldest entry always comes first so conflicting
// entries never starve; entries with unknown edited paths run alone.
func (q *LandQueue) nextCompatibleBatch(lane *landLane) []*landRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Drain any stale wakeup signal under q.mu so sleepOrWake only returns early
	// for work enqueued after this batch is selected.
	select {
	case <-lane.wake:
	default:
	}
	if len(lane.queued) == 0 || q.closed {
		return nil
	}
	var (
		selected  []*landRecord
		remaining []*landRecord
		usedPaths []string
		soloHead  bool
	)
	for _, rec := range lane.queued {
		if rec.entry.State.IsTerminal() {
			continue
		}
		if len(selected) == 0 {
			selected = append(selected, rec)
			if len(rec.entry.EditedPaths) == 0 {
				soloHead = true
			} else {
				usedPaths = append(usedPaths, rec.entry.EditedPaths...)
			}
			continue
		}
		if soloHead || len(selected) >= q.cfg.MaxBatchSize || len(rec.entry.EditedPaths) == 0 || anyPathOverlaps(usedPaths, rec.entry.EditedPaths) {
			remaining = append(remaining, rec)
			continue
		}
		selected = append(selected, rec)
		usedPaths = append(usedPaths, rec.entry.EditedPaths...)
	}
	lane.queued = remaining
	lane.active = append([]*landRecord(nil), selected...)
	recomputeLandPositions(lane)
	return selected
}
