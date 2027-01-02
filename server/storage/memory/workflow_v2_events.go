package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// ---- Events & Invocations ----

func (s *WorkflowV2Store) IngestDeduplicatedEvent(_ context.Context, ev storage.WorkflowEventRecord, workflowID, sourceKind, dedupeKey string, dedupeTTL time.Duration) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	if ev.ChangedPathsJSON == "" {
		ev.ChangedPathsJSON = "[]"
	}
	if ev.RootEventID == "" {
		ev.RootEventID = ev.ID
	}
	if ev.TrustLevel == "" {
		ev.TrustLevel = "trusted"
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = now
	}
	dk := fmt.Sprintf("%s\x00%s\x00%s\x00%s", ev.AccountID, workflowID, sourceKind, dedupeKey)
	if dedupeKey != "" {
		if existing, ok := s.eventDedupes[dk]; ok {
			if existing.expiresAt.After(now) {
				return existing.eventID, true, nil
			}
			delete(s.eventDedupes, dk)
		}
	}
	s.events[ev.ID] = ev
	if dedupeKey != "" {
		s.eventDedupes[dk] = memWorkflowDedupe{eventID: ev.ID, expiresAt: now.Add(dedupeTTL)}
	}
	return ev.ID, false, nil
}

func (s *WorkflowV2Store) GetWorkflowEvent(_ context.Context, eventID string) (storage.WorkflowEventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[eventID]
	if !ok {
		return storage.WorkflowEventRecord{}, storage.ErrNotFound
	}
	return ev, nil
}

func (s *WorkflowV2Store) ClaimPendingWorkflowEvents(_ context.Context, limit int, lease time.Duration) ([]storage.WorkflowEventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	var list []storage.WorkflowEventRecord
	for _, ev := range s.events {
		if ev.FannedOutAt != nil || ev.FailedAt != nil {
			continue
		}
		if ev.LeaseUntil != nil && ev.LeaseUntil.After(now) {
			continue
		}
		list = append(list, ev)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}
		return list[i].ID < list[j].ID
	})
	if len(list) > limit {
		list = list[:limit]
	}
	until := now.Add(lease)
	for i := range list {
		list[i].LeaseUntil = &until
		s.events[list[i].ID] = list[i]
	}
	return list, nil
}

func (s *WorkflowV2Store) MarkWorkflowEventFannedOut(_ context.Context, eventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[eventID]
	if !ok {
		return storage.ErrNotFound
	}
	now := time.Now().UTC()
	ev.FannedOutAt = &now
	ev.LeaseUntil = nil
	s.events[eventID] = ev
	return nil
}

func (s *WorkflowV2Store) MarkWorkflowEventFailed(_ context.Context, eventID, errMsg string, terminal bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[eventID]
	if !ok {
		return storage.ErrNotFound
	}
	ev.Attempts++
	ev.LastError = errMsg
	ev.LeaseUntil = nil
	if terminal {
		now := time.Now().UTC()
		ev.FailedAt = &now
	}
	s.events[eventID] = ev
	return nil
}

func (s *WorkflowV2Store) CountEventsByRoot(_ context.Context, rootEventID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, ev := range s.events {
		if ev.RootEventID == rootEventID {
			count++
		}
	}
	return count, nil
}

func (s *WorkflowV2Store) CreateOrGetInvocation(_ context.Context, inv storage.WorkflowInvocationRecord) (storage.WorkflowInvocationRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inv.InvocationKey == "" {
		inv.InvocationKey = "default"
	}
	if inv.MaxAttempts <= 0 {
		inv.MaxAttempts = 1
	}
	if inv.TrustLevel == "" {
		inv.TrustLevel = "trusted"
	}
	if inv.Status == "" {
		inv.Status = "active"
	}
	uk := fmt.Sprintf("%s\x00%s\x00%s\x00%s", inv.AccountID, inv.WorkflowID, inv.EventID, inv.InvocationKey)
	if existingID, ok := s.invUnique[uk]; ok {
		return s.invocations[existingID], false, nil
	}
	now := time.Now().UTC()
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = now
	}
	inv.UpdatedAt = now
	s.invocations[inv.ID] = inv
	s.invUnique[uk] = inv.ID
	return inv, true, nil
}

func (s *WorkflowV2Store) GetInvocation(_ context.Context, invocationID string) (storage.WorkflowInvocationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[invocationID]
	if !ok {
		return storage.WorkflowInvocationRecord{}, storage.ErrNotFound
	}
	return inv, nil
}

func (s *WorkflowV2Store) GetInvocationsByIDs(_ context.Context, invocationIDs []string) (map[string]storage.WorkflowInvocationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]storage.WorkflowInvocationRecord, len(invocationIDs))
	for _, rawID := range invocationIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		if inv, ok := s.invocations[id]; ok {
			out[id] = inv
		}
	}
	return out, nil
}

func (s *WorkflowV2Store) UpdateInvocationStatus(_ context.Context, invocationID, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[invocationID]
	if !ok {
		return storage.ErrNotFound
	}
	inv.Status = status
	inv.UpdatedAt = time.Now().UTC()
	s.invocations[invocationID] = inv
	return nil
}

// ---- Idempotency Keys ----

func (s *WorkflowV2Store) GetIdempotencyKey(_ context.Context, accountID, scope, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := fmt.Sprintf("%s\x00%s\x00%s", accountID, scope, key)
	entry, ok := s.idempotency[k]
	if !ok || !entry.expiresAt.After(time.Now().UTC()) {
		delete(s.idempotency, k)
		return "", false, nil
	}
	return entry.resultRunID, true, nil
}

func (s *WorkflowV2Store) PutIdempotencyKey(_ context.Context, accountID, scope, key, resultRunID string, ttl time.Duration) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	k := fmt.Sprintf("%s\x00%s\x00%s", accountID, scope, key)
	if entry, ok := s.idempotency[k]; ok && entry.expiresAt.After(now) {
		return entry.resultRunID, false, nil
	}
	s.idempotency[k] = memIdempotencyEntry{resultRunID: resultRunID, expiresAt: now.Add(ttl)}
	return resultRunID, true, nil
}

// ---- Artifacts, Caches, Concurrency & Staged SCIP ----

func (s *WorkflowV2Store) StageArtifact(_ context.Context, art storage.WorkflowArtifactRecord, epoch int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(art.RunID, epoch); err != nil {
		return err
	}
	if art.CreatedAt.IsZero() {
		art.CreatedAt = time.Now().UTC()
	}
	art.State = "staged"
	k := fmt.Sprintf("%s\x00%d\x00%s", art.RunID, art.Attempt, art.Name)
	s.artifacts[k] = art
	return nil
}

func (s *WorkflowV2Store) ListRunArtifacts(_ context.Context, runID string, attempt int, promotedOnly bool) ([]storage.WorkflowArtifactRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowArtifactRecord
	for _, art := range s.artifacts {
		if art.RunID != runID {
			continue
		}
		if attempt > 0 && art.Attempt != attempt {
			continue
		}
		if promotedOnly && art.State != "promoted" {
			continue
		}
		out = append(out, art)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *WorkflowV2Store) GetRunArtifact(_ context.Context, runID string, attempt int, name string) (storage.WorkflowArtifactRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := fmt.Sprintf("%s\x00%d\x00%s", runID, attempt, name)
	art, ok := s.artifacts[k]
	if !ok {
		return storage.WorkflowArtifactRecord{}, storage.ErrNotFound
	}
	return art, nil
}

func (s *WorkflowV2Store) GetWorkflowCache(_ context.Context, accountID, folder, cacheKey, runtimeArch string) (storage.WorkflowCacheRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if runtimeArch == "" {
		runtimeArch = "linux/amd64"
	}
	k := fmt.Sprintf("%s\x00%s\x00%s\x00%s", accountID, folder, cacheKey, runtimeArch)
	c, ok := s.caches[k]
	if !ok || !c.ExpiresAt.After(time.Now().UTC()) {
		return storage.WorkflowCacheRecord{}, storage.ErrNotFound
	}
	return c, nil
}

func (s *WorkflowV2Store) UpsertWorkflowCache(_ context.Context, c storage.WorkflowCacheRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.RuntimeArch == "" {
		c.RuntimeArch = "linux/amd64"
	}
	c.UpdatedAt = time.Now().UTC()
	k := fmt.Sprintf("%s\x00%s\x00%s\x00%s", c.AccountID, c.Folder, c.CacheKey, c.RuntimeArch)
	s.caches[k] = c
	return nil
}

func (s *WorkflowV2Store) AcquireConcurrency(_ context.Context, namespace, scopeKey, groupName, holderInvocationID string, ttl time.Duration, pendingSeq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimPendingSeqLocked(pendingSeq); err != nil {
		return err
	}
	now := time.Now().UTC()
	k := fmt.Sprintf("%s\x00%s\x00%s", namespace, scopeKey, groupName)
	if cur, ok := s.concurrency[k]; ok && cur.expiresAt.After(now) {
		return storage.ErrConcurrencyBusy
	}
	s.concurrency[k] = memConcurrencyRes{holderInvocationID: holderInvocationID, expiresAt: now.Add(ttl)}
	return nil
}

func (s *WorkflowV2Store) ReleaseConcurrency(_ context.Context, namespace, scopeKey, groupName, holderInvocationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := fmt.Sprintf("%s\x00%s\x00%s", namespace, scopeKey, groupName)
	if cur, ok := s.concurrency[k]; ok && cur.holderInvocationID == holderInvocationID {
		delete(s.concurrency, k)
	}
	return nil
}

func (s *WorkflowV2Store) StageCodeIntel(_ context.Context, rec storage.StagedCodeIntelRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyActiveRunAccessLocked(rec.RunID, rec.ExecutionEpoch); err != nil {
		return err
	}
	rec.State = "staged"
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	s.stagedCodeInt[rec.ID] = rec
	return nil
}

// ---- Scheduler Watermarks & Fencing ----

func (s *WorkflowV2Store) FenceExpiredPendingSeqs(_ context.Context, expiredSeqs []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for _, seq := range expiredSeqs {
		if _, ok := s.alarmClaims[seq]; !ok {
			s.alarmClaims[seq] = memAlarmClaim{state: "aborted", createdAt: now}
		}
	}
	return nil
}

func (s *WorkflowV2Store) MaxSchedulerAlarmSeq(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maxSeq := s.prunedThroughSeq
	for seq := range s.alarmClaims {
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq, nil
}

func (s *WorkflowV2Store) GCAlarmClaims(_ context.Context, minActiveSeq int64, olderThan time.Time) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var maxOld int64
	for seq, c := range s.alarmClaims {
		if c.createdAt.Before(olderThan) && seq > maxOld {
			maxOld = seq
		}
	}
	cutoff := s.prunedThroughSeq
	if maxOld > 0 {
		cand := maxOld
		if minActiveSeq > 0 && minActiveSeq-1 < cand {
			cand = minActiveSeq - 1
		}
		if cand > cutoff {
			cutoff = cand
		}
	}
	if cutoff == s.prunedThroughSeq {
		return cutoff, 0, nil
	}
	s.prunedThroughSeq = cutoff
	var deleted int64
	for seq := range s.alarmClaims {
		if seq <= cutoff {
			delete(s.alarmClaims, seq)
			deleted++
		}
	}
	return cutoff, deleted, nil
}

func (s *WorkflowV2Store) NextEarliestDeadline(_ context.Context) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliest *time.Time
	consider := func(t time.Time) {
		u := t.UTC()
		if earliest == nil || u.Before(*earliest) {
			earliest = &u
		}
	}
	for _, l := range s.leases {
		if l.LeaseState == "active" {
			consider(l.LeaseExpiresAt)
		}
		if l.LeaseState == "active" && (l.DispatchState == "claimed" || l.DispatchState == "dispatched") && l.DispatchExpiresAt != nil {
			consider(*l.DispatchExpiresAt)
		}
	}
	for _, sc := range s.schedules {
		consider(sc.NextFireAt)
	}
	for _, r := range s.runs {
		if (r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting") && r.Deadline != nil {
			consider(*r.Deadline)
		}
		if r.Phase == "queued" && r.NextAttemptAt != nil {
			consider(*r.NextAttemptAt)
		}
	}
	for _, c := range s.concurrency {
		consider(c.expiresAt)
	}
	return earliest, nil
}
