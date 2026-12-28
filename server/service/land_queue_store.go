package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
)

func toStorageLandQueueEntry(e LandEntry) storage.LandQueueEntry {
	key := normalizeLandQueueKey(e.Key)
	out := storage.LandQueueEntry{
		ID:                 strings.TrimSpace(e.ID),
		Account:            key.Account,
		SliceName:          key.Slice,
		TargetRef:          key.TargetRef,
		ChangesetID:        strings.TrimSpace(e.ChangesetID),
		ExpectedPatchsetID: strings.TrimSpace(e.ExpectedCurrentPatchsetID),
		SubmittedBy:        strings.TrimSpace(e.SubmittedBy),
		State:              string(e.State),
		BatchID:            strings.TrimSpace(e.BatchID),
		CommitID:           strings.TrimSpace(e.CommitID),
		FailureReason:      strings.TrimSpace(e.FailureReason),
		LastError:          strings.TrimSpace(e.LastError),
		ValidationAttempts: e.ValidationAttempts,
		InfraAttempts:      e.InfraAttempts,
		CreatedAt:          e.EnqueuedAt.UTC(),
		UpdatedAt:          e.UpdatedAt.UTC(),
	}
	if len(e.EditedPaths) > 0 {
		out.EditedPaths = append([]string(nil), e.EditedPaths...)
	}
	if e.CompletedAt != nil && !e.CompletedAt.IsZero() {
		t := e.CompletedAt.UTC()
		out.FinishedAt = &t
	}
	return out
}

func fromStorageLandQueueEntry(e storage.LandQueueEntry) LandEntry {
	out := LandEntry{
		ID: strings.TrimSpace(e.ID),
		Key: normalizeLandQueueKey(LandQueueKey{
			Account:   e.Account,
			Slice:     e.SliceName,
			TargetRef: e.TargetRef,
		}),
		ChangesetID:               strings.TrimSpace(e.ChangesetID),
		ExpectedCurrentPatchsetID: strings.TrimSpace(e.ExpectedPatchsetID),
		EditedPaths:               normalizeLandPaths(e.EditedPaths),
		SubmittedBy:               strings.TrimSpace(e.SubmittedBy),
		State:                     LandEntryState(strings.TrimSpace(e.State)),
		BatchID:                   strings.TrimSpace(e.BatchID),
		CommitID:                  strings.TrimSpace(e.CommitID),
		FailureReason:             strings.TrimSpace(e.FailureReason),
		LastError:                 strings.TrimSpace(e.LastError),
		ValidationAttempts:        e.ValidationAttempts,
		InfraAttempts:             e.InfraAttempts,
		EnqueuedAt:                e.CreatedAt.UTC(),
		UpdatedAt:                 e.UpdatedAt.UTC(),
	}
	if e.FinishedAt != nil && !e.FinishedAt.IsZero() {
		t := e.FinishedAt.UTC()
		out.CompletedAt = &t
	}
	return out
}

func (q *LandQueue) notifyEntryChanged(ctx context.Context, e LandEntry) {
	if q == nil || q.cfg.OnEntryChanged == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q.cfg.OnEntryChanged(ctx, e)
}

func (q *LandQueue) persistEntry(e LandEntry) {
	if q.cfg.Store == nil {
		q.notifyEntryChanged(context.Background(), e)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(e)); err != nil {
		slog.Warn("land queue persist entry failed", "id", e.ID, "changeset_id", e.ChangesetID, "state", e.State, "error", err)
		return
	}
	q.notifyEntryChanged(ctx, e)
}

func (q *LandQueue) persistEntries(entries []LandEntry) {
	if len(entries) == 0 {
		return
	}
	for _, e := range entries {
		q.persistEntry(e)
	}
}

func pickFresherLandEntry(local, remote LandEntry) LandEntry {
	if local.ID == remote.ID {
		if remote.State.IsTerminal() && !local.State.IsTerminal() {
			return remote
		}
		if local.State.IsTerminal() && !remote.State.IsTerminal() {
			return local
		}
		if remote.UpdatedAt.After(local.UpdatedAt) {
			if remote.Position == 0 && !remote.State.IsTerminal() {
				remote.Position = local.Position
			}
			return remote
		}
		return local
	}
	if !remote.State.IsTerminal() && local.State.IsTerminal() {
		return remote
	}
	if !local.State.IsTerminal() && remote.State.IsTerminal() {
		return local
	}
	if remote.EnqueuedAt.After(local.EnqueuedAt) {
		return remote
	}
	if local.EnqueuedAt.After(remote.EnqueuedAt) {
		return local
	}
	if remote.UpdatedAt.After(local.UpdatedAt) {
		return remote
	}
	return local
}

// Recover loads all non-terminal entries from Store, resets any orphaned
// validating/bisecting/landing entries back to queued (respecting active lane
// leases held by other replicas), enqueues them into their lanes, and wakes
// workers. Returns the number of entries recovered into local lanes.
func (q *LandQueue) Recover(ctx context.Context) (int, error) {
	if q == nil || q.cfg.Store == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if q.isClosed() {
		return 0, ErrLandQueueClosed
	}
	entries, err := q.cfg.Store.ListActiveLandQueueEntries(ctx)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}

	// Track per-lane probe leases acquired while resetting orphaned in-flight
	// entries so we never clobber a lane actively held by another replica.
	probeHeld := make(map[LandQueueKey]string)
	probeSkipped := make(map[LandQueueKey]bool)
	releaseProbes := func() {
		if q.cfg.Coordinator == nil {
			return
		}
		for key, leaseName := range probeHeld {
			relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if relErr := q.cfg.Coordinator.ReleaseLease(relCtx, leaseName, q.leaseOwner); relErr != nil {
				slog.Warn("land queue recovery probe lease release failed", "lane", key.String(), "error", relErr)
			}
			cancel()
			delete(probeHeld, key)
		}
	}
	defer releaseProbes()

	globalRefFrozen := false
	if checker, ok := q.cfg.Store.(interface{ GlobalRefFrozen() bool }); ok {
		globalRefFrozen = checker.GlobalRefFrozen()
	}
	quarantineEntry := func(le LandEntry, reason string) {
		now := time.Now().UTC()
		le.State = LandStateErrored
		le.BatchID = ""
		le.FailureReason = reason
		le.LastError = reason
		le.UpdatedAt = now
		le.CompletedAt = &now
		if perr := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(le)); perr != nil {
			slog.Warn("land queue: failed to quarantine stale global entry",
				"entry_id", le.ID,
				"changeset_id", le.ChangesetID,
				"target_ref", le.Key.TargetRef,
				"error", perr,
			)
			return
		}
		slog.Warn("land queue: quarantined stale entry targeting frozen global ref",
			"entry_id", le.ID,
			"changeset_id", le.ChangesetID,
			"account", le.Key.Account,
			"target_ref", le.Key.TargetRef,
		)
	}

	var (
		recovered int
		wakeLanes = make(map[LandQueueKey]*landLane)
	)
	for _, se := range entries {
		if ctx.Err() != nil {
			return recovered, ctx.Err()
		}
		le := fromStorageLandQueueEntry(se)
		if le.ID == "" || le.ChangesetID == "" || le.Key.Account == "" || le.Key.Slice == "" || le.State.IsTerminal() {
			continue
		}
		if probeSkipped[le.Key] {
			continue
		}
		if globalRefFrozen && (strings.TrimSpace(le.Key.TargetRef) == "" || strings.TrimSpace(le.Key.TargetRef) == storage.DefaultTargetRef) {
			quarantineEntry(le, storage.ErrGlobalRefFrozen.Error())
			continue
		}

		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return recovered, ErrLandQueueClosed
		}
		if existing, ok := q.byChangeset[le.ChangesetID]; ok && !existing.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		q.mu.Unlock()

		if le.State != LandStateQueued {
			if q.cfg.Coordinator != nil {
				if _, alreadyHeld := probeHeld[le.Key]; !alreadyHeld {
					leaseName := storage.LandQueueLeaseName(le.Key.String())
					acquired, acqErr := q.cfg.Coordinator.TryAcquireLease(ctx, leaseName, q.leaseOwner, q.cfg.LeaseTTL)
					if acqErr != nil {
						return recovered, acqErr
					}
					if !acquired {
						// Another replica currently holds this lane's lease and is actively
						// processing it; leave its SQL state intact.
						probeSkipped[le.Key] = true
						continue
					}
					probeHeld[le.Key] = leaseName
				}
			}
			le.State = LandStateQueued
			le.BatchID = ""
			le.UpdatedAt = time.Now().UTC()
			if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(le)); err != nil {
				if errors.Is(err, storage.ErrGlobalRefFrozen) || errors.Is(err, storage.ErrAccountRefChanged) {
					quarantineEntry(le, err.Error())
					continue
				}
				return recovered, err
			}
		}

		valuesCtx := context.Background()
		if le.SubmittedBy != "" {
			valuesCtx = authctx.WithSubjectID(valuesCtx, le.SubmittedBy)
		}
		rec := &landRecord{
			entry:  le,
			done:   make(chan struct{}),
			values: valuesCtx,
		}

		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return recovered, ErrLandQueueClosed
		}
		if existing, ok := q.byChangeset[le.ChangesetID]; ok && !existing.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		lane, ok := q.lanes[le.Key]
		if !ok {
			lane = &landLane{key: le.Key, wake: make(chan struct{}, 1)}
			q.lanes[le.Key] = lane
		}
		lane.queued = append(lane.queued, rec)
		q.byChangeset[le.ChangesetID] = rec
		recomputeLandPositions(lane)
		wakeLanes[le.Key] = lane
		recovered++
		q.mu.Unlock()
	}

	// Release probe leases before launching/waking lane workers so workers can
	// immediately acquire the per-lane lease without waiting for retry backoff.
	releaseProbes()

	q.mu.Lock()
	if !q.closed {
		for key, lane := range wakeLanes {
			if q.lanes[key] != lane {
				continue
			}
			if !lane.started {
				lane.started = true
				q.wg.Add(1)
				go q.runLane(lane)
			}
			wakeLane(lane)
		}
	}
	q.mu.Unlock()
	return recovered, nil
}

// reconcileLaneFromStore checks whether any locally queued entries have already
// reached a terminal state in Store (for example, landed by another replica or
// canceled via another replica) and updates local state without re-persisting.
func (q *LandQueue) reconcileLaneFromStore(lane *landLane) {
	if q.cfg.Store == nil {
		return
	}
	q.mu.Lock()
	queued := append([]*landRecord(nil), lane.queued...)
	q.mu.Unlock()
	if len(queued) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(q.rootCtx, defaultLandStoreTimeout)
	defer cancel()
	for _, rec := range queued {
		if ctx.Err() != nil {
			return
		}
		stored, err := q.cfg.Store.GetLandQueueEntry(ctx, rec.entry.ID)
		if err != nil {
			continue
		}
		remote := fromStorageLandQueueEntry(stored)
		if !remote.State.IsTerminal() {
			continue
		}
		q.mu.Lock()
		if !rec.entry.State.IsTerminal() {
			rec.entry.CommitID = remote.CommitID
			rec.entry.FailureReason = remote.FailureReason
			rec.entry.LastError = remote.LastError
			rec.entry.ValidationAttempts = remote.ValidationAttempts
			rec.entry.InfraAttempts = remote.InfraAttempts
			q.finishRecordLocked(lane, rec, remote.State, remote.CommitID, remote.FailureReason)
			if remote.CompletedAt != nil {
				t := *remote.CompletedAt
				rec.entry.CompletedAt = &t
			}
			if !remote.UpdatedAt.IsZero() {
				rec.entry.UpdatedAt = remote.UpdatedAt
			}
		}
		q.mu.Unlock()
	}
}
