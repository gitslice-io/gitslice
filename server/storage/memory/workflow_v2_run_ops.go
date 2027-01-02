package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func (s *WorkflowV2Store) SetRunDeadline(_ context.Context, runID string, epoch int, deadline *time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return err
	}
	r := s.runs[runID]
	if deadline != nil {
		dl := deadline.UTC()
		r.Deadline = &dl
	} else {
		r.Deadline = nil
	}
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) SetRunWaitingForSteps(_ context.Context, runID string, epoch int, deadline *time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	if r.ExecutionEpoch != epoch {
		return storage.ErrStaleEpoch
	}
	r.Phase = "waiting"
	r.WaitingReason = "steps"
	r.Deadline = deadline
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) ReleaseLeaseForCallback(_ context.Context, runID string, epoch int, deadline time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return err
	}
	now := time.Now().UTC()
	dl := deadline.UTC()
	r := s.runs[runID]
	r.Phase = "waiting"
	r.WaitingReason = "external_callback"
	r.Deadline = &dl
	r.UpdatedAt = now
	s.runs[runID] = r

	l := s.leases[runID]
	l.LeaseState = "released"
	l.UpdatedAt = now
	s.leases[runID] = l
	return nil
}

func (s *WorkflowV2Store) SetRunCallbackTokenHash(_ context.Context, runID string, epoch int, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	if r.ExecutionEpoch != epoch {
		return storage.ErrStaleEpoch
	}
	r.CallbackTokenHash = tokenHash
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) StartCallback(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	return s.StartCallbackWithToken(ctx, runID, "", leaseID, pendingSeq, leaseTTL)
}

func (s *WorkflowV2Store) StartCallbackWithToken(_ context.Context, runID, callbackTokenHash, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimPendingSeqLocked(pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	r, ok := s.runs[runID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrNotFound
	}
	if r.Phase != "waiting" || r.WaitingReason != "external_callback" || r.SupersededByRunID != "" {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	if r.Deadline != nil && !r.Deadline.After(time.Now().UTC()) {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	if r.CallbackTokenHash != "" && r.CallbackTokenHash != callbackTokenHash {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrUnauthorized
	}
	if err := s.verifyActiveAttemptLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := s.verifyActiveGrantLocked(r); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	l, ok := s.leases[runID]
	if !ok || l.LeaseState != "released" {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	now := time.Now().UTC()
	r.Phase = "running"
	r.WaitingReason = "none"
	r.ExecutionEpoch++
	r.CallbackTokenHash = "" // single-use consumed atomically!
	r.UpdatedAt = now
	s.runs[runID] = r

	l.ExecutionEpoch = r.ExecutionEpoch
	l.LeaseID = leaseID
	l.LeaseState = "active"
	l.LeaseExpiresAt = now.Add(leaseTTL)
	l.UpdatedAt = now
	s.leases[runID] = l
	return r, l, nil
}

func (s *WorkflowV2Store) VerifyActiveRunAccess(_ context.Context, runID string, epoch int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.verifyActiveRunAccessLocked(runID, epoch)
}

func (s *WorkflowV2Store) ReplaceRootRun(_ context.Context, invocationID, expectedCurrentRunID string, nextRun storage.WorkflowRunRecord, isManualRerun bool) (storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[invocationID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.ErrNotFound
	}
	if inv.CurrentRunID != expectedCurrentRunID {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	if !isManualRerun && inv.AttemptsUsed >= inv.MaxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}
	oldRoot, ok := s.runs[expectedCurrentRunID]
	if !ok {
		return storage.WorkflowRunRecord{}, storage.ErrNotFound
	}
	now := time.Now().UTC()
	for id, r := range s.runs {
		if id == expectedCurrentRunID || r.ParentRunID == expectedCurrentRunID {
			if l, lok := s.leases[id]; lok {
				l.LeaseState = "revoked"
				l.UpdatedAt = now
				s.leases[id] = l
			}
			if r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting" {
				r.Phase = "completed"
				r.WaitingReason = "none"
				r.Conclusion = "canceled"
				r.Reason = "superseded"
				r.FinishedAt = &now
				r.UpdatedAt = now
				s.runs[id] = r
			}
		}
	}
	oldRoot = s.runs[expectedCurrentRunID]
	nextRun.InvocationID = invocationID
	nextRun.IsRoot = true
	nextRun.ParentRunID = ""
	nextRun.ParentScopeID = invocationID
	nextRun.RootRunID = nextRun.ID
	nextRun.ScopeKey = "root"
	nextRun.Attempt = oldRoot.Attempt + 1
	nextRun.RerunOf = expectedCurrentRunID
	nextRun = normalizeNewRun(nextRun)
	sk := runScopeKey(nextRun.InvocationID, nextRun.ParentScopeID, nextRun.ScopeKey, nextRun.Attempt)
	if _, dup := s.runScopeUnique[sk]; dup {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	s.runs[nextRun.ID] = nextRun
	s.runScopeUnique[sk] = nextRun.ID
	oldRoot.SupersededByRunID = nextRun.ID
	oldRoot.UpdatedAt = now
	s.runs[expectedCurrentRunID] = oldRoot
	inv.CurrentRunID = nextRun.ID
	if isManualRerun {
		inv.ManualReruns++
	} else {
		inv.AttemptsUsed++
	}
	inv.UpdatedAt = now
	s.invocations[invocationID] = inv
	return nextRun, nil
}

func (s *WorkflowV2Store) RetryChildStep(_ context.Context, invocationID, parentRunID, oldChildRunID string, nextChild storage.WorkflowRunRecord, stepMaxAttempts int) (storage.WorkflowRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[invocationID]
	if !ok || inv.CurrentRunID != parentRunID {
		return storage.WorkflowRunRecord{}, storage.ErrStaleEpoch
	}
	if inv.AttemptsUsed >= inv.MaxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}
	parent, ok := s.runs[parentRunID]
	if !ok || parent.Phase != "waiting" {
		return storage.WorkflowRunRecord{}, storage.ErrStaleEpoch
	}
	oldChild, ok := s.runs[oldChildRunID]
	if !ok || oldChild.ParentRunID != parentRunID {
		return storage.WorkflowRunRecord{}, storage.ErrNotFound
	}
	if oldChild.SupersededByRunID != "" {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	if stepMaxAttempts > 0 && oldChild.Attempt >= stepMaxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}
	now := time.Now().UTC()
	if l, lok := s.leases[oldChildRunID]; lok {
		l.LeaseState = "revoked"
		l.UpdatedAt = now
		s.leases[oldChildRunID] = l
	}
	if oldChild.Phase == "queued" || oldChild.Phase == "running" || oldChild.Phase == "waiting" {
		oldChild.Phase = "completed"
		oldChild.WaitingReason = "none"
		oldChild.Conclusion = "canceled"
		oldChild.Reason = "superseded"
		oldChild.FinishedAt = &now
	}
	nextChild.InvocationID = invocationID
	nextChild.IsRoot = false
	nextChild.ParentRunID = parentRunID
	nextChild.ParentScopeID = parentRunID
	nextChild.RootRunID = parent.RootRunID
	if nextChild.StepKey == "" {
		nextChild.StepKey = oldChild.StepKey
	}
	nextChild.ScopeKey = "step:" + nextChild.StepKey
	nextChild.Attempt = oldChild.Attempt + 1
	nextChild.RerunOf = oldChildRunID
	nextChild = normalizeNewRun(nextChild)
	sk := runScopeKey(nextChild.InvocationID, nextChild.ParentScopeID, nextChild.ScopeKey, nextChild.Attempt)
	if _, dup := s.runScopeUnique[sk]; dup {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	s.runs[nextChild.ID] = nextChild
	s.runScopeUnique[sk] = nextChild.ID
	oldChild.SupersededByRunID = nextChild.ID
	oldChild.UpdatedAt = now
	s.runs[oldChildRunID] = oldChild
	inv.AttemptsUsed++
	inv.UpdatedAt = now
	s.invocations[invocationID] = inv
	return nextChild, nil
}

func (s *WorkflowV2Store) CancelRunTree(_ context.Context, rootRunID, reason string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == "" {
		reason = "user_canceled"
	}
	now := time.Now().UTC()
	var ids []string
	for id, r := range s.runs {
		if (id == rootRunID || r.ParentRunID == rootRunID) && (r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting") {
			ids = append(ids, id)
			if l, lok := s.leases[id]; lok {
				l.LeaseState = "revoked"
				l.UpdatedAt = now
				s.leases[id] = l
			}
			r.Phase = "completed"
			r.WaitingReason = "none"
			r.Conclusion = "canceled"
			r.Reason = reason
			r.CallbackTokenHash = ""
			r.FinishedAt = &now
			r.UpdatedAt = now
			s.runs[id] = r
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *WorkflowV2Store) CancelOpenRunsForChangesetBeforePatchset(_ context.Context, changesetID, currentPatchsetID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var ids []string
	for id, r := range s.runs {
		if r.ChangesetID == changesetID && r.PatchsetID != "" && r.PatchsetID != currentPatchsetID &&
			(r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting") {
			ids = append(ids, id)
			if l, lok := s.leases[id]; lok {
				l.LeaseState = "revoked"
				l.UpdatedAt = now
				s.leases[id] = l
			}
			r.Phase = "completed"
			r.WaitingReason = "none"
			r.Conclusion = "canceled"
			r.Reason = "patchset_superseded"
			r.CallbackTokenHash = ""
			r.FinishedAt = &now
			r.UpdatedAt = now
			s.runs[id] = r
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *WorkflowV2Store) FinishRunAndPromoteStaged(_ context.Context, runID string, epoch int, conclusion, reason string, exitCode *int) ([]storage.StagedCodeIntelRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return nil, err
	}
	if reason == "" {
		reason = "none"
	}
	now := time.Now().UTC()
	r := s.runs[runID]
	r.Phase = "completed"
	r.WaitingReason = "none"
	r.Conclusion = conclusion
	r.Reason = reason
	r.ExitCode = exitCode
	r.FinishedAt = &now
	r.UpdatedAt = now
	s.runs[runID] = r

	l := s.leases[runID]
	l.LeaseState = "released"
	l.UpdatedAt = now
	s.leases[runID] = l

	var promoted []storage.StagedCodeIntelRecord
	if conclusion == "success" {
		for k, art := range s.artifacts {
			if art.RunID == runID && art.State == "staged" {
				art.State = "promoted"
				s.artifacts[k] = art
			}
		}
		for k, sc := range s.stagedCodeInt {
			if sc.RunID == runID && sc.ExecutionEpoch == epoch && sc.State == "staged" {
				sc.State = "promoted"
				s.stagedCodeInt[k] = sc
				promoted = append(promoted, sc)
			}
		}
	} else {
		for k, sc := range s.stagedCodeInt {
			if sc.RunID == runID && sc.State == "staged" {
				sc.State = "discarded"
				s.stagedCodeInt[k] = sc
			}
		}
	}
	return promoted, nil
}

func (s *WorkflowV2Store) SetRunFailureDetails(_ context.Context, runID string, epoch int, errMsg string, responseStatus int, metricsJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	if epoch > 0 && r.ExecutionEpoch != epoch {
		return storage.ErrStaleEpoch
	}
	if errMsg != "" {
		r.ErrorMessage = errMsg
	}
	if responseStatus != 0 {
		r.ResponseStatus = responseStatus
	}
	if metricsJSON != "" {
		r.MetricsJSON = metricsJSON
	}
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) SetRunQueueReason(_ context.Context, runID, queueReason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return storage.ErrNotFound
	}
	r.QueueReason = queueReason
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) SetRunDetailsURL(_ context.Context, runID string, epoch int, detailsURL string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return err
	}
	r := s.runs[runID]
	r.DetailsURL = detailsURL
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) GetRunState(_ context.Context, runID string, epoch int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return "", err
	}
	return s.runs[runID].StateJSON, nil
}

func (s *WorkflowV2Store) SetRunState(_ context.Context, runID string, epoch int, stateJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return err
	}
	r := s.runs[runID]
	r.StateJSON = stateJSON
	r.UpdatedAt = time.Now().UTC()
	s.runs[runID] = r
	return nil
}

func (s *WorkflowV2Store) SetRunOutput(_ context.Context, runID string, epoch int, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return err
	}
	if s.runOutputs[runID] == nil {
		s.runOutputs[runID] = map[string]string{}
	}
	s.runOutputs[runID][key] = value
	return nil
}

func (s *WorkflowV2Store) ListRunOutputs(_ context.Context, runID string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.runOutputs[runID]))
	for k, v := range s.runOutputs[runID] {
		out[k] = v
	}
	return out, nil
}

func (s *WorkflowV2Store) ListRunOutputsByRunIDs(_ context.Context, runIDs []string) (map[string]map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]string, len(runIDs))
	for _, rawID := range runIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		src := s.runOutputs[id]
		if len(src) == 0 {
			continue
		}
		cp := make(map[string]string, len(src))
		for k, v := range src {
			cp[k] = v
		}
		out[id] = cp
	}
	return out, nil
}

func (s *WorkflowV2Store) AppendRunLog(_ context.Context, runID string, epoch int, seq int64, stream, chunk string) (bool, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(runID, epoch); err != nil {
		return false, 0, err
	}
	if stream == "" {
		stream = "stdout"
	}
	logs := s.runLogs[runID]
	if seq <= 0 {
		var maxSeq int64
		for _, l := range logs {
			if l.Seq > maxSeq {
				maxSeq = l.Seq
			}
		}
		seq = maxSeq + 1
	} else {
		for _, l := range logs {
			if l.Seq == seq {
				return false, seq, nil
			}
		}
	}
	s.runLogs[runID] = append(logs, storage.WorkflowRunLogRecord{
		RunID:          runID,
		Seq:            seq,
		ExecutionEpoch: epoch,
		Stream:         stream,
		Chunk:          chunk,
		CreatedAt:      time.Now().UTC(),
	})
	return true, seq, nil
}

func (s *WorkflowV2Store) ListRunLogs(_ context.Context, runID string, afterSeq int64, limit int) ([]storage.WorkflowRunLogRecord, int64, int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok {
		return nil, 0, 0, false, storage.ErrNotFound
	}
	var out []storage.WorkflowRunLogRecord
	for _, l := range s.runLogs[runID] {
		if l.Seq > afterSeq {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	hasMore := false
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		hasMore = true
	}
	return out, r.MinRetainedSeq, r.LogArchivedSeq, hasMore, nil
}
