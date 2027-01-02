package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// ---- Runs, Claims, Fencing & Logs ----

func normalizeNewRun(run storage.WorkflowRunRecord) storage.WorkflowRunRecord {
	now := time.Now().UTC()
	if run.Attempt <= 0 {
		run.Attempt = 1
	}
	if run.Phase == "" {
		run.Phase = "queued"
	}
	if run.WaitingReason == "" {
		run.WaitingReason = "none"
	}
	if run.Conclusion == "" {
		run.Conclusion = "none"
	}
	if run.Reason == "" {
		run.Reason = "none"
	}
	if run.MetricsJSON == "" {
		run.MetricsJSON = "{}"
	}
	if run.InputsJSON == "" {
		run.InputsJSON = "{}"
	}
	if run.CheckoutPrefixesJSON == "" {
		run.CheckoutPrefixesJSON = "[]"
	}
	if run.MinRetainedSeq <= 0 {
		run.MinRetainedSeq = 1
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
	run.UpdatedAt = now
	return run
}

func (s *WorkflowV2Store) CreateRootRun(_ context.Context, run storage.WorkflowRunRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[run.InvocationID]
	if !ok {
		return storage.ErrNotFound
	}
	run.IsRoot = true
	run.ParentRunID = ""
	run.ParentScopeID = run.InvocationID
	run.RootRunID = run.ID
	run.ScopeKey = "root"
	run = normalizeNewRun(run)
	sk := runScopeKey(run.InvocationID, run.ParentScopeID, run.ScopeKey, run.Attempt)
	if _, dup := s.runScopeUnique[sk]; dup {
		return storage.ErrConflict
	}
	s.runs[run.ID] = run
	s.runScopeUnique[sk] = run.ID
	inv.CurrentRunID = run.ID
	inv.AttemptsUsed++
	inv.UpdatedAt = run.UpdatedAt
	s.invocations[inv.ID] = inv
	return nil
}

func (s *WorkflowV2Store) CreateChildRun(_ context.Context, parentRunID string, child storage.WorkflowRunRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[child.InvocationID]
	if !ok || inv.CurrentRunID != parentRunID {
		return storage.ErrStaleEpoch
	}
	parent, ok := s.runs[parentRunID]
	if !ok || parent.Phase != "waiting" {
		return storage.ErrStaleEpoch
	}
	child.IsRoot = false
	child.ParentRunID = parentRunID
	child.ParentScopeID = parentRunID
	child.RootRunID = parent.RootRunID
	child.ScopeKey = "step:" + child.StepKey
	child = normalizeNewRun(child)
	sk := runScopeKey(child.InvocationID, child.ParentScopeID, child.ScopeKey, child.Attempt)
	if _, dup := s.runScopeUnique[sk]; dup {
		return storage.ErrConflict
	}
	s.runs[child.ID] = child
	s.runScopeUnique[sk] = child.ID
	return nil
}

func (s *WorkflowV2Store) GetRun(_ context.Context, runID string) (storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.ErrNotFound
	}
	return r, nil
}

func (s *WorkflowV2Store) ListRuns(_ context.Context, filter storage.WorkflowRunFilter) ([]storage.WorkflowRunRecord, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if filter.AccountID != "" && r.AccountID != filter.AccountID {
			continue
		}
		if filter.WorkflowID != "" && r.WorkflowID != filter.WorkflowID {
			continue
		}
		if filter.ChangesetID != "" && r.ChangesetID != filter.ChangesetID {
			continue
		}
		if filter.PatchsetID != "" && r.PatchsetID != filter.PatchsetID {
			continue
		}
		if filter.SubjectID != "" && r.SubjectID != filter.SubjectID {
			continue
		}
		if filter.ParentRunID != "" && r.ParentRunID != filter.ParentRunID {
			continue
		}
		if filter.Folder != "" && r.Folder != filter.Folder {
			continue
		}
		if filter.EventKind != "" && r.EventKind != filter.EventKind {
			continue
		}
		if filter.Phase != "" && r.Phase != filter.Phase {
			continue
		}
		if filter.Conclusion != "" && r.Conclusion != filter.Conclusion {
			continue
		}
		if !filter.IncludeSteps && filter.ParentRunID == "" && !r.IsRoot {
			continue
		}
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.After(list[j].CreatedAt)
		}
		return list[i].ID > list[j].ID
	})
	if filter.Cursor != "" {
		kept := list[:0]
		found := false
		for _, r := range list {
			if found {
				kept = append(kept, r)
				continue
			}
			if r.ID == filter.Cursor {
				found = true
			}
		}
		list = kept
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	nextCursor := ""
	if len(list) > limit {
		list = list[:limit]
		nextCursor = list[len(list)-1].ID
	}
	return list, nextCursor, nil
}

func (s *WorkflowV2Store) ListChildRuns(_ context.Context, parentRunID string) ([]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if r.ParentRunID == parentRunID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StepIndex != out[j].StepIndex {
			return out[i].StepIndex < out[j].StepIndex
		}
		return out[i].Attempt < out[j].Attempt
	})
	return out, nil
}

func (s *WorkflowV2Store) ListChildRunsByParentIDs(_ context.Context, parentRunIDs []string) (map[string][]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := make(map[string]struct{}, len(parentRunIDs))
	for _, rawID := range parentRunIDs {
		id := strings.TrimSpace(rawID)
		if id != "" {
			wanted[id] = struct{}{}
		}
	}
	out := make(map[string][]storage.WorkflowRunRecord, len(wanted))
	if len(wanted) == 0 {
		return out, nil
	}
	for _, r := range s.runs {
		if _, ok := wanted[r.ParentRunID]; ok {
			out[r.ParentRunID] = append(out[r.ParentRunID], r)
		}
	}
	for parentID, children := range out {
		sort.Slice(children, func(i, j int) bool {
			if children[i].StepIndex != children[j].StepIndex {
				return children[i].StepIndex < children[j].StepIndex
			}
			return children[i].Attempt < children[j].Attempt
		})
		out[parentID] = children
	}
	return out, nil
}

func (s *WorkflowV2Store) ListRunnerRunsSince(_ context.Context, runnerIDs []string, since time.Time, limit int) ([]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := map[string]bool{}
	for _, id := range runnerIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			wanted[id] = true
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	var out []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if !wanted[r.AssignedRunnerID] {
			continue
		}
		if r.SupersededByRunID != "" && (r.Phase == "queued" || r.Phase == "running") {
			continue
		}
		if r.Phase != "queued" && r.Phase != "running" && r.CreatedAt.Before(since) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) ListClaimableRunnerRuns(_ context.Context, limit int) ([]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var out []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if r.ExecutionTarget != "runner" || r.Phase != "queued" || r.SupersededByRunID != "" {
			continue
		}
		if r.NextAttemptAt != nil && r.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) CountEligibleQueuedRuns(_ context.Context, runnerID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	count := 0
	for _, r := range s.runs {
		if r.ExecutionTarget != "runner" || r.Phase != "queued" || r.SupersededByRunID != "" {
			continue
		}
		if r.NextAttemptAt != nil && r.NextAttemptAt.After(now) {
			continue
		}
		if r.AssignedRunnerID == "" || r.AssignedRunnerID == runnerID {
			count++
		}
	}
	return count, nil
}

func (s *WorkflowV2Store) ListHostedDispatchableRuns(_ context.Context, limit int) ([]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var out []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if r.ExecutionTarget != "hosted" || r.Phase != "queued" || r.SupersededByRunID != "" {
			continue
		}
		if r.NextAttemptAt != nil && r.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) verifyActiveAttemptLocked(r storage.WorkflowRunRecord) error {
	inv, ok := s.invocations[r.InvocationID]
	if !ok {
		return storage.ErrStaleEpoch
	}
	if r.IsRoot {
		if inv.CurrentRunID != r.ID {
			return storage.ErrStaleEpoch
		}
		return nil
	}
	if r.ParentRunID == "" || inv.CurrentRunID != r.ParentRunID {
		return storage.ErrStaleEpoch
	}
	parent, ok := s.runs[r.ParentRunID]
	if !ok || parent.Phase != "waiting" {
		return storage.ErrStaleEpoch
	}
	return nil
}

func (s *WorkflowV2Store) verifyActiveGrantLocked(r storage.WorkflowRunRecord) error {
	if r.TargetSliceID == "" || r.AuthorityDigest == "" {
		return nil
	}
	g, ok := s.sliceGrants[grantKey(r.AccountID, r.WorkflowID, r.TargetSliceID, r.TargetSliceVersion, r.CheckoutScopeHash, r.AuthorityDigest)]
	if !ok || g.RevokedAt != nil {
		return storage.ErrGrantRevoked
	}
	return nil
}

func (s *WorkflowV2Store) verifyActiveRunAccessLocked(runID string, epoch int) error {
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	if r.ExecutionEpoch != epoch || (r.Phase != "running" && r.Phase != "waiting") || r.SupersededByRunID != "" {
		return storage.ErrStaleEpoch
	}
	if err := s.verifyActiveAttemptLocked(r); err != nil {
		return err
	}
	l, ok := s.leases[runID]
	if !ok || l.ExecutionEpoch != epoch || l.LeaseState != "active" || !l.LeaseExpiresAt.After(time.Now().UTC()) {
		return storage.ErrStaleEpoch
	}
	return s.verifyActiveGrantLocked(r)
}

func (s *WorkflowV2Store) verifyRunEvidenceAuthLocked(runID string, epoch int, reportedStatus string) error {
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err == nil {
		return nil
	}
	if reportedStatus == "running" {
		return storage.ErrStaleEpoch
	}
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	if r.ExecutionEpoch != epoch || r.Phase != "completed" || r.SupersededByRunID != "" {
		return storage.ErrStaleEpoch
	}
	if r.Conclusion == "canceled" && reportedStatus != "canceled" {
		return storage.ErrStaleEpoch
	}
	if reportedStatus == "passed" && r.Conclusion != "success" {
		return storage.ErrStaleEpoch
	}
	if err := s.verifyActiveAttemptLocked(r); err != nil {
		return err
	}
	return s.verifyActiveGrantLocked(r)
}

func (s *WorkflowV2Store) ClaimRunnerRun(_ context.Context, runID, runnerID, sessionID, leaseID string, pendingSeq int64, dispatchTTL, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimPendingSeqLocked(pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	r, ok := s.runs[runID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrNotFound
	}
	if r.ExecutionTarget != "runner" || r.Phase != "queued" || r.SupersededByRunID != "" {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}
	if err := s.verifyActiveAttemptLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := s.verifyActiveGrantLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	now := time.Now().UTC()
	r.Phase = "running"
	r.ExecutionEpoch++
	r.AssignedRunnerID = runnerID
	r.StartedAt = &now
	if r.Deadline != nil {
		dl := r.Deadline.UTC()
		if !r.CreatedAt.IsZero() {
			if origDur := dl.Sub(r.CreatedAt.UTC()); origDur > 0 {
				if shifted := now.Add(origDur); shifted.After(dl) {
					dl = shifted
				}
			}
		}
		r.Deadline = &dl
	}
	r.UpdatedAt = now
	s.runs[runID] = r

	dispExp := now.Add(dispatchTTL)
	lease := storage.WorkflowLeaseRecord{
		RunID:             runID,
		ExecutionEpoch:    r.ExecutionEpoch,
		LeaseID:           leaseID,
		RunnerID:          runnerID,
		RunnerSessionID:   sessionID,
		DispatchState:     "claimed",
		DispatchExpiresAt: &dispExp,
		LeaseState:        "active",
		LeaseExpiresAt:    now.Add(leaseTTL),
		UpdatedAt:         now,
	}
	s.leases[runID] = lease
	return r, lease, nil
}

func (s *WorkflowV2Store) StartHostedRun(_ context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimPendingSeqLocked(pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	r, ok := s.runs[runID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrNotFound
	}
	if (r.ExecutionTarget != "hosted" && r.ExecutionTarget != "server") || r.Phase != "queued" || r.SupersededByRunID != "" {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}
	if err := s.verifyActiveAttemptLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := s.verifyActiveGrantLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	now := time.Now().UTC()
	r.Phase = "running"
	r.ExecutionEpoch++
	r.StartedAt = &now
	if r.Deadline != nil {
		dl := r.Deadline.UTC()
		if !r.CreatedAt.IsZero() {
			if origDur := dl.Sub(r.CreatedAt.UTC()); origDur > 0 {
				if shifted := now.Add(origDur); shifted.After(dl) {
					dl = shifted
				}
			}
		}
		r.Deadline = &dl
	}
	r.UpdatedAt = now
	s.runs[runID] = r

	lease := storage.WorkflowLeaseRecord{
		RunID:          runID,
		ExecutionEpoch: r.ExecutionEpoch,
		LeaseID:        leaseID,
		DispatchState:  "acked",
		LeaseState:     "active",
		LeaseExpiresAt: now.Add(leaseTTL),
		UpdatedAt:      now,
	}
	s.leases[runID] = lease
	return r, lease, nil
}

func (s *WorkflowV2Store) AckDispatch(_ context.Context, runID string, epoch int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[runID]
	if !ok || l.ExecutionEpoch != epoch || l.LeaseState != "active" {
		return storage.ErrStaleEpoch
	}
	l.DispatchState = "acked"
	l.DispatchExpiresAt = nil
	l.UpdatedAt = time.Now().UTC()
	s.leases[runID] = l
	return nil
}

func (s *WorkflowV2Store) RenewLease(_ context.Context, runID string, epoch int, leaseTTL time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[runID]
	if !ok || l.ExecutionEpoch != epoch || l.LeaseState != "active" {
		return storage.ErrStaleEpoch
	}
	now := time.Now().UTC()
	l.LeaseExpiresAt = now.Add(leaseTTL)
	l.UpdatedAt = now
	s.leases[runID] = l
	return nil
}

func (s *WorkflowV2Store) ListActiveRunnerLeases(_ context.Context, runnerID, sessionID string) ([]storage.WorkflowLeaseRecord, error) {
	runnerID = strings.TrimSpace(runnerID)
	if runnerID == "" {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowLeaseRecord
	for _, l := range s.leases {
		if l.LeaseState != "active" || l.RunnerID != runnerID {
			continue
		}
		if sessionID != "" && l.RunnerSessionID != sessionID {
			continue
		}
		r, ok := s.runs[l.RunID]
		if !ok || r.ExecutionEpoch != l.ExecutionEpoch || (r.Phase != "running" && r.Phase != "waiting") {
			continue
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LeaseExpiresAt.Equal(out[j].LeaseExpiresAt) {
			return out[i].LeaseExpiresAt.Before(out[j].LeaseExpiresAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return out, nil
}

func (s *WorkflowV2Store) ListExpiredLeases(_ context.Context, now time.Time, limit int) ([]storage.WorkflowLeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowLeaseRecord
	for _, l := range s.leases {
		if l.LeaseState == "active" && !l.LeaseExpiresAt.After(now) {
			out = append(out, l)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) ListExpiredDispatches(_ context.Context, now time.Time, limit int) ([]storage.WorkflowLeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowLeaseRecord
	for _, l := range s.leases {
		if l.LeaseState == "active" && (l.DispatchState == "claimed" || l.DispatchState == "dispatched") &&
			l.DispatchExpiresAt != nil && !l.DispatchExpiresAt.After(now) {
			out = append(out, l)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) ListExpiredRunDeadlines(_ context.Context, now time.Time, limit int) ([]storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowRunRecord
	for _, r := range s.runs {
		if (r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting") && r.Deadline != nil && !r.Deadline.After(now) {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) ExpireStaleLease(_ context.Context, runID string, epoch int, reason string) (bool, error) {
	return s.expireLeaseLocked(runID, epoch, reason, time.Time{}), nil
}

func (s *WorkflowV2Store) ExpireLeaseIfStale(_ context.Context, runID string, epoch int, reason string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return s.expireLeaseLocked(runID, epoch, reason, now.UTC()), nil
}

func (s *WorkflowV2Store) expireLeaseLocked(runID string, epoch int, reason string, checkNow time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok || r.ExecutionEpoch != epoch || (r.Phase != "running" && r.Phase != "waiting") {
		return false
	}
	l, lok := s.leases[runID]
	if lok && l.ExecutionEpoch == epoch {
		if l.LeaseState != "active" {
			return false
		}
		if !checkNow.IsZero() {
			switch reason {
			case "lease_expired":
				if l.LeaseExpiresAt.UTC().After(checkNow) {
					return false
				}
			case "dispatch_timeout":
				if (l.DispatchState != "claimed" && l.DispatchState != "dispatched") ||
					l.DispatchExpiresAt == nil || l.DispatchExpiresAt.UTC().After(checkNow) {
					return false
				}
			}
		}
	} else if !checkNow.IsZero() {
		return false
	}
	now := time.Now().UTC()
	if lok && l.ExecutionEpoch == epoch {
		l.LeaseState = "expired"
		l.UpdatedAt = now
		s.leases[runID] = l
	}
	r.Phase = "completed"
	r.WaitingReason = "none"
	r.Conclusion = "timed_out"
	if reason == "lease_expired" || reason == "dispatch_timeout" {
		r.Conclusion = "infra_error"
	}
	r.Reason = reason
	r.FinishedAt = &now
	r.UpdatedAt = now
	s.runs[runID] = r
	return true
}
