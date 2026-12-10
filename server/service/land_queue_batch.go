package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// processBatch validates a speculative batch and lands it in order on pass;
// on a real failure it isolates the culprit(s) by binary search while landing
// the healthy entries. It returns a *landInfraError to abort on an
// infrastructure error (the caller requeues every active entry).
func (q *LandQueue) processBatch(lane *landLane, batch []*landRecord, bisecting bool) error {
	active := q.filterActive(batch)
	if len(active) == 0 || q.rootCtx.Err() != nil {
		return nil
	}

	batchID, snapshots, valCtx, cancelVal := q.beginValidation(lane, active, bisecting)
	res, err := q.validator.ValidateBatch(valCtx, lane.key, snapshots)
	timedOut := errors.Is(valCtx.Err(), context.DeadlineExceeded)
	cancelVal()
	q.endValidation(lane)
	if q.rootCtx.Err() != nil {
		return nil
	}

	// Entries canceled while the validator ran are dropped.
	stillActive := q.filterActive(active)
	if len(stillActive) == 0 {
		return nil
	}
	if err != nil || timedOut {
		if err == nil {
			err = fmt.Errorf("batch validation timed out after %s", q.cfg.ValidationTimeout)
		}
		return &landInfraError{err: fmt.Errorf("validate batch: %w", err)}
	}

	if res.Passed {
		if len(stillActive) < len(active) {
			// Never land a combination that was not the one validated.
			return q.processBatch(lane, stillActive, bisecting)
		}
		return q.landValidatedBatch(lane, batchID, stillActive)
	}

	reason := strings.TrimSpace(res.FailureReason)
	if reason == "" {
		reason = "speculative batch validation failed"
	}
	if len(stillActive) == 1 {
		q.evictRecord(lane, stillActive[0], reason)
		return nil
	}
	if culpritID := strings.TrimSpace(res.FailedChangesetID); culpritID != "" {
		if idx := findRecordByChangeset(stillActive, culpritID); idx >= 0 {
			culprit := stillActive[idx]
			rest := make([]*landRecord, 0, len(stillActive)-1)
			rest = append(rest, stillActive[:idx]...)
			rest = append(rest, stillActive[idx+1:]...)
			q.evictRecord(lane, culprit, reason)
			return q.processBatch(lane, rest, true)
		}
	}

	// Binary-search bisection: land the healthy left half first, then
	// validate the right half against the updated head.
	q.markState(stillActive, LandStateBisecting)
	mid := len(stillActive) / 2
	left := append([]*landRecord(nil), stillActive[:mid]...)
	right := append([]*landRecord(nil), stillActive[mid:]...)
	if err := q.processBatch(lane, left, true); err != nil {
		return err
	}
	return q.processBatch(lane, right, true)
}

func (q *LandQueue) landValidatedBatch(lane *landLane, batchID string, batch []*landRecord) error {
	for _, rec := range batch {
		if q.rootCtx.Err() != nil {
			return nil
		}
		q.mu.Lock()
		if rec.entry.State.IsTerminal() {
			q.mu.Unlock()
			continue
		}
		rec.entry.State = LandStateLanding
		rec.entry.BatchID = batchID
		rec.entry.UpdatedAt = time.Now().UTC()
		snap := q.snapshotLocked(rec)
		landCtx := context.Context(q.rootCtx)
		if rec.values != nil {
			landCtx = landValuesContext{Context: q.rootCtx, values: rec.values}
		}
		q.mu.Unlock()

		commitID, err := q.lander.LandEntry(landCtx, lane.key, snap)
		if err != nil {
			if q.rootCtx.Err() != nil {
				return nil
			}
			if isRetryableLandError(err) {
				return &landInfraError{err: fmt.Errorf("land %s: %w", rec.entry.ChangesetID, err)}
			}
			// The entry itself cannot land: evict it, then re-validate the
			// rest of the batch on the new head before landing it.
			q.evictRecord(lane, rec, err.Error())
			rest := q.filterActive(batch)
			if len(rest) == 0 {
				return nil
			}
			return q.processBatch(lane, rest, true)
		}
		q.mu.Lock()
		if !rec.entry.State.IsTerminal() {
			rec.entry.InfraAttempts = 0
			q.finishRecordLocked(lane, rec, LandStateLanded, commitID, "")
		}
		q.mu.Unlock()
	}
	return nil
}

// landValuesContext has the lifetime of the queue and the values (the
// authenticated principal) of the Enqueue request.
type landValuesContext struct {
	context.Context
	values context.Context
}

func (c landValuesContext) Value(key any) any { return c.values.Value(key) }

// isRetryableLandError reports whether a lander error is a transient
// infrastructure error rather than something wrong with the changeset.
func isRetryableLandError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLandRetryable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal, codes.Aborted:
			return true
		}
	}
	return false
}

func (q *LandQueue) beginValidation(lane *landLane, active []*landRecord, bisecting bool) (string, []LandEntry, context.Context, context.CancelFunc) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lane.batchSeq++
	batchID := fmt.Sprintf("%s#b%d", lane.key.String(), lane.batchSeq)
	state := LandStateValidating
	if bisecting {
		state = LandStateBisecting
	}
	now := time.Now().UTC()
	snaps := make([]LandEntry, 0, len(active))
	for _, rec := range active {
		if rec.entry.State.IsTerminal() {
			continue
		}
		rec.entry.State = state
		rec.entry.BatchID = batchID
		rec.entry.Position = 0
		rec.entry.ValidationAttempts++
		rec.entry.UpdatedAt = now
		snaps = append(snaps, q.snapshotLocked(rec))
	}
	lane.validating = append([]*landRecord(nil), active...)
	valCtx, cancel := context.WithTimeout(q.rootCtx, q.cfg.ValidationTimeout)
	lane.cancelCur = cancel
	return batchID, snaps, valCtx, cancel
}

func (q *LandQueue) endValidation(lane *landLane) {
	q.mu.Lock()
	lane.cancelCur = nil
	lane.validating = nil
	q.mu.Unlock()
}

func (q *LandQueue) markState(records []*landRecord, state LandEntryState) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now().UTC()
	for _, rec := range records {
		if !rec.entry.State.IsTerminal() {
			rec.entry.State = state
			rec.entry.UpdatedAt = now
		}
	}
}

func (q *LandQueue) evictRecord(lane *landLane, rec *landRecord, reason string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finishRecordLocked(lane, rec, LandStateEvicted, "", reason)
}

func (q *LandQueue) filterActive(records []*landRecord) []*landRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*landRecord, 0, len(records))
	for _, r := range records {
		if r != nil && !r.entry.State.IsTerminal() {
			out = append(out, r)
		}
	}
	return out
}

// finishRecordLocked moves rec to a terminal state, removes it from the
// lane, wakes Wait callers, and retains it (bounded) for Status and List.
func (q *LandQueue) finishRecordLocked(lane *landLane, rec *landRecord, state LandEntryState, commitID, reason string) {
	if rec.entry.State.IsTerminal() {
		return
	}
	now := time.Now().UTC()
	rec.entry.State = state
	rec.entry.Position = 0
	rec.entry.CommitID = strings.TrimSpace(commitID)
	rec.entry.FailureReason = strings.TrimSpace(reason)
	rec.entry.UpdatedAt = now
	completed := now
	rec.entry.CompletedAt = &completed
	rec.values = nil
	close(rec.done)
	if lane != nil {
		lane.queued = removeLandRecord(lane.queued, rec)
		lane.active = removeLandRecord(lane.active, rec)
		recomputeLandPositions(lane)
	}
	q.terminal = append(q.terminal, rec)
	if over := len(q.terminal) - q.cfg.MaxRetainedTerminal; over > 0 {
		for _, old := range q.terminal[:over] {
			if q.byChangeset[old.entry.ChangesetID] == old {
				delete(q.byChangeset, old.entry.ChangesetID)
			}
		}
		q.terminal = append(q.terminal[:0], q.terminal[over:]...)
	}
}

func recomputeLandPositions(lane *landLane) {
	for i, r := range lane.queued {
		r.entry.Position = i + 1
	}
}

func (q *LandQueue) snapshotLocked(rec *landRecord) LandEntry {
	cp := rec.entry
	if len(rec.entry.EditedPaths) > 0 {
		cp.EditedPaths = append([]string(nil), rec.entry.EditedPaths...)
	}
	if rec.entry.CompletedAt != nil {
		t := *rec.entry.CompletedAt
		cp.CompletedAt = &t
	}
	return cp
}

func removeLandRecord(list []*landRecord, target *landRecord) []*landRecord {
	out := list[:0]
	for _, r := range list {
		if r != target {
			out = append(out, r)
		}
	}
	return out
}

func findRecordByChangeset(list []*landRecord, changesetID string) int {
	for i, r := range list {
		if r != nil && r.entry.ChangesetID == changesetID {
			return i
		}
	}
	return -1
}

func normalizeLandPaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	sort.Strings(out)
	return out
}

func anyPathOverlaps(a, b []string) bool {
	for _, pa := range a {
		for _, pb := range b {
			if pathsOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}
