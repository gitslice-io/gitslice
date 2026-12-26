package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// Enqueue submits an async non-blocking land intent for a changeset. The
// request is trusted as given; see ServiceLandQueue for the authorized API.
func (q *LandQueue) Enqueue(ctx context.Context, req LandRequest) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return LandEntry{}, ctx.Err()
	}
	csID := strings.TrimSpace(req.ChangesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	key := normalizeLandQueueKey(LandQueueKey{
		Account:   req.Account,
		Slice:     req.Slice,
		TargetRef: req.TargetRef,
	})
	if key.Account == "" || key.Slice == "" {
		return LandEntry{}, fmt.Errorf("%w: account and slice are required", storage.ErrInvalid)
	}
	expectedPatchset := strings.TrimSpace(req.ExpectedCurrentPatchsetID)
	edited := normalizeLandPaths(req.EditedPaths)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	if existing, ok := q.byChangeset[csID]; ok && !existing.entry.State.IsTerminal() {
		if existing.entry.Key == key &&
			(expectedPatchset == "" || existing.entry.ExpectedCurrentPatchsetID == expectedPatchset) {
			snap := q.snapshotLocked(existing)
			q.mu.Unlock()
			return snap, nil
		}
		q.mu.Unlock()
		return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
	}
	q.mu.Unlock()

	if q.cfg.Store != nil {
		stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
		if err == nil && !storage.IsTerminalLandQueueState(stored.State) {
			se := fromStorageLandQueueEntry(stored)
			if se.Key == key && (expectedPatchset == "" || se.ExpectedCurrentPatchsetID == expectedPatchset) {
				return se, nil
			}
			return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return LandEntry{}, err
		}
	}

	now := time.Now().UTC()
	rec := &landRecord{
		entry: LandEntry{
			ID:                        fmt.Sprintf("land-%s-%d", q.instanceID, q.idSeq.Add(1)),
			Key:                       key,
			ChangesetID:               csID,
			ExpectedCurrentPatchsetID: expectedPatchset,
			EditedPaths:               edited,
			SubmittedBy:               strings.TrimSpace(req.SubmittedBy),
			State:                     LandStateQueued,
			EnqueuedAt:                now,
			UpdatedAt:                 now,
			AutoMerge:                 req.AutoMerge,
			WaitForChecks:             req.WaitForChecks,
			OverrideChecks:            append([]string(nil), req.OverrideChecks...),
			OverrideReason:            strings.TrimSpace(req.OverrideReason),
		},
		done:   make(chan struct{}),
		values: context.WithoutCancel(ctx),
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	if existing, ok := q.byChangeset[csID]; ok && !existing.entry.State.IsTerminal() {
		if existing.entry.Key == key &&
			(expectedPatchset == "" || existing.entry.ExpectedCurrentPatchsetID == expectedPatchset) {
			snap := q.snapshotLocked(existing)
			q.mu.Unlock()
			return snap, nil
		}
		q.mu.Unlock()
		return LandEntry{}, fmt.Errorf("%w: changeset %s is already active in land queue", storage.ErrConflict, csID)
	}
	q.byChangeset[csID] = rec
	initialSnap := q.snapshotLocked(rec)
	if q.cfg.Store == nil {
		lane, _ := q.ensureLaneLocked(key)
		lane.queued = append(lane.queued, rec)
		recomputeLandPositions(lane)
		snap := q.snapshotLocked(rec)
		wakeLane(lane)
		q.mu.Unlock()
		q.notifyEntryChanged(ctx, snap)
		return snap, nil
	}
	q.mu.Unlock()

	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(initialSnap)); err != nil {
		q.mu.Lock()
		if q.byChangeset[csID] == rec {
			delete(q.byChangeset, csID)
		}
		q.mu.Unlock()
		return LandEntry{}, err
	}

	q.mu.Lock()
	if rec.entry.State.IsTerminal() {
		snap := q.snapshotLocked(rec)
		q.mu.Unlock()
		q.notifyEntryChanged(ctx, snap)
		return snap, nil
	}
	if q.closed {
		if q.byChangeset[csID] == rec {
			delete(q.byChangeset, csID)
		}
		q.mu.Unlock()
		return LandEntry{}, ErrLandQueueClosed
	}
	lane, _ := q.ensureLaneLocked(key)
	lane.queued = append(lane.queued, rec)
	recomputeLandPositions(lane)
	snap := q.snapshotLocked(rec)
	wakeLane(lane)
	q.mu.Unlock()
	q.notifyEntryChanged(ctx, snap)
	return snap, nil
}

// Cancel cancels a queued, validating, or bisecting entry. A canceled entry
// is never landed. Entries already landing cannot be canceled.
func (q *LandQueue) Cancel(changesetID string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.CancelContext(ctx, changesetID)
}

// CancelContext cancels a queued, validating, or bisecting entry using ctx for
// durable store updates.
func (q *LandQueue) CancelContext(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	rec, ok := q.byChangeset[csID]
	if ok {
		if rec.entry.State.IsTerminal() {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, ErrLandEntryTerminal
		}
		if rec.entry.State == LandStateLanding {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, ErrLandEntryLanding
		}
		lane := q.lanes[rec.entry.Key]
		q.finishRecordLocked(lane, rec, LandStateCanceled, "", "canceled by caller")
		// If every entry inside the running validation is now canceled, stop it.
		if lane != nil && lane.cancelCur != nil && len(lane.validating) > 0 {
			anyActive := false
			for _, r := range lane.validating {
				if !r.entry.State.IsTerminal() {
					anyActive = true
					break
				}
			}
			if !anyActive {
				lane.cancelCur()
			}
		}
		snap := q.snapshotLocked(rec)
		q.mu.Unlock()
		q.persistEntry(snap)
		return snap, nil
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return LandEntry{}, storage.ErrNotFound
	}
	stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
	if err != nil {
		return LandEntry{}, err
	}
	se := fromStorageLandQueueEntry(stored)
	if se.State.IsTerminal() {
		return se, ErrLandEntryTerminal
	}
	if se.State == LandStateLanding {
		return se, ErrLandEntryLanding
	}
	now := time.Now().UTC()
	se.State = LandStateCanceled
	se.Position = 0
	se.FailureReason = "canceled by caller"
	se.UpdatedAt = now
	completed := now
	se.CompletedAt = &completed
	if err := q.cfg.Store.UpsertLandQueueEntry(ctx, toStorageLandQueueEntry(se)); err != nil {
		return LandEntry{}, err
	}
	q.notifyEntryChanged(ctx, se)
	return se, nil
}

// Status returns a snapshot of changesetID's latest land entry.
func (q *LandQueue) Status(changesetID string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.StatusContext(ctx, changesetID)
}

// StatusContext returns a snapshot of changesetID's latest land entry, reading
// from Store when configured so any replica returns cluster-wide state.
func (q *LandQueue) StatusContext(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return LandEntry{}, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	q.mu.Lock()
	var (
		local    LandEntry
		hasLocal bool
	)
	if rec, ok := q.byChangeset[csID]; ok {
		local = q.snapshotLocked(rec)
		hasLocal = true
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		if !hasLocal {
			return LandEntry{}, storage.ErrNotFound
		}
		return local, nil
	}
	stored, err := q.cfg.Store.GetLatestLandQueueEntryByChangeset(ctx, csID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			if hasLocal {
				return local, nil
			}
			return LandEntry{}, storage.ErrNotFound
		}
		if hasLocal {
			slog.Warn("land queue store status read failed; using in-memory snapshot", "changeset_id", csID, "error", err)
			return local, nil
		}
		return LandEntry{}, err
	}
	remote := fromStorageLandQueueEntry(stored)
	if !hasLocal {
		return remote, nil
	}
	return pickFresherLandEntry(local, remote), nil
}

// Get returns a snapshot of a land entry by entry ID.
func (q *LandQueue) Get(id string) (LandEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.GetContext(ctx, id)
}

// GetContext returns a snapshot of a land entry by entry ID, reading from
// Store when configured.
func (q *LandQueue) GetContext(ctx context.Context, id string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return LandEntry{}, fmt.Errorf("%w: id is required", storage.ErrInvalid)
	}
	var (
		local    LandEntry
		hasLocal bool
	)
	q.mu.Lock()
	for _, rec := range q.byChangeset {
		if rec.entry.ID == id {
			local = q.snapshotLocked(rec)
			hasLocal = true
			break
		}
	}
	if !hasLocal {
		for _, rec := range q.terminal {
			if rec.entry.ID == id {
				local = q.snapshotLocked(rec)
				hasLocal = true
				break
			}
		}
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		if !hasLocal {
			return LandEntry{}, storage.ErrNotFound
		}
		return local, nil
	}
	stored, err := q.cfg.Store.GetLandQueueEntry(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			if hasLocal {
				return local, nil
			}
			return LandEntry{}, storage.ErrNotFound
		}
		if hasLocal {
			slog.Warn("land queue store get failed; using in-memory snapshot", "id", id, "error", err)
			return local, nil
		}
		return LandEntry{}, err
	}
	remote := fromStorageLandQueueEntry(stored)
	if !hasLocal {
		return remote, nil
	}
	return pickFresherLandEntry(local, remote), nil
}

func (q *LandQueue) listLocalLocked(key LandQueueKey, includeTerminal bool) []LandEntry {
	all := key.isZero()
	nkey := normalizeLandQueueKey(key)

	var lanes []*landLane
	if all {
		keys := make([]LandQueueKey, 0, len(q.lanes))
		for k := range q.lanes {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, k := range keys {
			lanes = append(lanes, q.lanes[k])
		}
	} else if lane, ok := q.lanes[nkey]; ok {
		lanes = []*landLane{lane}
	}
	var out []LandEntry
	for _, lane := range lanes {
		for _, r := range lane.active {
			if !r.entry.State.IsTerminal() {
				out = append(out, q.snapshotLocked(r))
			}
		}
		for _, r := range lane.queued {
			out = append(out, q.snapshotLocked(r))
		}
	}
	if includeTerminal {
		for _, r := range q.terminal {
			if all || r.entry.Key == nkey {
				out = append(out, q.snapshotLocked(r))
			}
		}
	}
	return out
}

// List returns entries for key (or all lanes when key is zero): in-flight
// entries first, then queued ones in order, then (optionally) retained
// terminal entries, oldest first.
func (q *LandQueue) List(key LandQueueKey, includeTerminal bool) []LandEntry {
	ctx, cancel := context.WithTimeout(context.Background(), defaultLandStoreTimeout)
	defer cancel()
	return q.ListContext(ctx, key, includeTerminal)
}

// ListContext returns entries for key (or all lanes when key is zero), merging
// Store state when configured so any replica returns cluster-wide entries.
func (q *LandQueue) ListContext(ctx context.Context, key LandQueueKey, includeTerminal bool) []LandEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	local := q.listLocalLocked(key, includeTerminal)
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return local
	}
	var account, sliceName, targetRef string
	if !key.isZero() {
		nkey := normalizeLandQueueKey(key)
		account = nkey.Account
		sliceName = nkey.Slice
		targetRef = nkey.TargetRef
	}
	limit := 0
	if includeTerminal {
		limit = q.cfg.MaxRetainedTerminal
	}
	stored, err := q.cfg.Store.ListLandQueueEntries(ctx, account, sliceName, targetRef, includeTerminal, limit)
	if err != nil {
		slog.Warn("land queue store list failed; using in-memory snapshot", "lane", key.String(), "error", err)
		return local
	}
	merged := make(map[string]LandEntry, len(stored)+len(local))
	for _, se := range stored {
		le := fromStorageLandQueueEntry(se)
		merged[le.ID] = le
	}
	for _, le := range local {
		if existing, ok := merged[le.ID]; ok {
			merged[le.ID] = pickFresherLandEntry(le, existing)
		} else {
			merged[le.ID] = le
		}
	}
	var active, queued, terminal []LandEntry
	for _, e := range merged {
		if e.State.IsTerminal() {
			if includeTerminal {
				terminal = append(terminal, e)
			}
			continue
		}
		if e.State == LandStateQueued {
			queued = append(queued, e)
		} else {
			active = append(active, e)
		}
	}
	sortEntries := func(list []LandEntry) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Key.String() != list[j].Key.String() {
				return list[i].Key.String() < list[j].Key.String()
			}
			if !list[i].EnqueuedAt.Equal(list[j].EnqueuedAt) {
				return list[i].EnqueuedAt.Before(list[j].EnqueuedAt)
			}
			return list[i].ID < list[j].ID
		})
	}
	sortEntries(active)
	sortEntries(queued)
	sort.Slice(terminal, func(i, j int) bool {
		if !terminal[i].EnqueuedAt.Equal(terminal[j].EnqueuedAt) {
			return terminal[i].EnqueuedAt.Before(terminal[j].EnqueuedAt)
		}
		return terminal[i].ID < terminal[j].ID
	})
	lanePos := make(map[LandQueueKey]int)
	for i := range queued {
		lanePos[queued[i].Key]++
		if queued[i].Position == 0 {
			queued[i].Position = lanePos[queued[i].Key]
		}
	}
	out := make([]LandEntry, 0, len(active)+len(queued)+len(terminal))
	out = append(out, active...)
	out = append(out, queued...)
	out = append(out, terminal...)
	return out
}

// Wait blocks until changesetID reaches a terminal state or ctx is canceled.
func (q *LandQueue) Wait(ctx context.Context, changesetID string) (LandEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	csID := strings.TrimSpace(changesetID)
	q.mu.Lock()
	rec, ok := q.byChangeset[csID]
	if ok {
		if rec.entry.State.IsTerminal() {
			snap := q.snapshotLocked(rec)
			q.mu.Unlock()
			return snap, nil
		}
		done := rec.done
		q.mu.Unlock()
		if q.cfg.Store == nil {
			select {
			case <-done:
				q.mu.Lock()
				defer q.mu.Unlock()
				return q.snapshotLocked(rec), nil
			case <-ctx.Done():
				return LandEntry{}, ctx.Err()
			}
		}
		ticker := time.NewTicker(defaultLandWaitPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				q.mu.Lock()
				snap := q.snapshotLocked(rec)
				q.mu.Unlock()
				return snap, nil
			case <-ctx.Done():
				return LandEntry{}, ctx.Err()
			case <-ticker.C:
				if st, err := q.StatusContext(ctx, csID); err == nil && st.State.IsTerminal() {
					return st, nil
				}
			}
		}
	}
	q.mu.Unlock()

	if q.cfg.Store == nil {
		return LandEntry{}, storage.ErrNotFound
	}
	st, err := q.StatusContext(ctx, csID)
	if err != nil {
		return LandEntry{}, err
	}
	if st.State.IsTerminal() {
		return st, nil
	}
	ticker := time.NewTicker(defaultLandWaitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return LandEntry{}, ctx.Err()
		case <-ticker.C:
			st, err := q.StatusContext(ctx, csID)
			if err != nil {
				return LandEntry{}, err
			}
			if st.State.IsTerminal() {
				return st, nil
			}
		}
	}
}
