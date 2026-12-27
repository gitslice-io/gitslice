package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

// AutomationStore keeps trigger runs in memory (design/34_triggers.md).
type AutomationStore struct {
	mu          sync.Mutex
	events      *EventStore
	objects     objectstore.Store
	runs        map[string]*storage.AutomationRun
	logs        map[string][]storage.AutomationRunLog
	artifacts   map[string]storage.AutomationArtifact
	caches      map[string]storage.AutomationCache
	schedules   map[string]storage.AutomationSchedule
	webhooks    map[string]storage.InboundWebhook
	definitions map[string]storage.AutomationDefinitionRecord
	problems    map[string]storage.AutomationDefinitionProblem
	sliceGrants map[string]storage.AutomationSliceGrant
}

// SetObjectStore configures object storage for cleaning up unreferenced
// expired automation artifact and cache payloads during PruneAutomationRuns.
func (s *AutomationStore) SetObjectStore(objects objectstore.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects = objects
}

func NewAutomationStore() *AutomationStore {
	return &AutomationStore{
		runs:        map[string]*storage.AutomationRun{},
		logs:        map[string][]storage.AutomationRunLog{},
		artifacts:   map[string]storage.AutomationArtifact{},
		caches:      map[string]storage.AutomationCache{},
		schedules:   map[string]storage.AutomationSchedule{},
		webhooks:    map[string]storage.InboundWebhook{},
		definitions: map[string]storage.AutomationDefinitionRecord{},
		problems:    map[string]storage.AutomationDefinitionProblem{},
		sliceGrants: map[string]storage.AutomationSliceGrant{},
	}
}

func copyRun(run *storage.AutomationRun) storage.AutomationRun {
	out := *run
	out.State = append([]byte(nil), run.State...)
	out.CheckoutPrefixes = append([]string(nil), run.CheckoutPrefixes...)
	if len(run.Outputs) > 0 {
		out.Outputs = make(map[string]string, len(run.Outputs))
		for k, v := range run.Outputs {
			out.Outputs[k] = v
		}
	}
	out.Metrics = storage.NormalizeRunMetrics(run.Metrics)
	return out
}

func (s *AutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.AutomationRun
	for _, run := range runs {
		duplicate := false
		for _, existing := range s.runs {
			if existing.Account == run.Account && existing.AutomationID == run.AutomationID && existing.EventID == run.EventID {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if run.ID == "" {
			id, err := objectid.RandomID("arun")
			if err != nil {
				return nil, err
			}
			run.ID = id
		}
		if run.Status == "" {
			run.Status = storage.AutomationRunQueued
		}
		if run.MaxAttempts < 1 {
			run.MaxAttempts = 1
		}
		now := time.Now().UTC()
		run.CreatedAt, run.UpdatedAt, run.NextAttemptAt = now, now, now
		run.StartedAt, run.LeaseUntil, run.Deadline = time.Time{}, time.Time{}, time.Time{}
		if storage.AutomationRunFinal(run.Status) {
			run.FinishedAt = now
		} else {
			run.FinishedAt = time.Time{}
		}
		stored := run
		s.runs[run.ID] = &stored
		out = append(out, copyRun(&stored))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AutomationID < out[j].AutomationID })
	return out, nil
}

func (s *AutomationStore) GetAutomationRun(ctx context.Context, id string) (*storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	out := copyRun(run)
	return &out, nil
}

func (s *AutomationStore) list(match func(*storage.AutomationRun) bool) []storage.AutomationRun {
	var out []storage.AutomationRun
	for _, run := range s.runs {
		if match(run) {
			out = append(out, copyRun(run))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *AutomationStore) ListAutomationRuns(ctx context.Context, f storage.AutomationRunFilter) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.ParentRunID != "" {
		out := s.list(func(r *storage.AutomationRun) bool {
			return r.ParentRunID == f.ParentRunID
		})
		sort.Slice(out, func(i, j int) bool {
			if out[i].StepIndex != out[j].StepIndex {
				return out[i].StepIndex < out[j].StepIndex
			}
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		})
		limit := f.Limit
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}
	folder := strings.TrimRight(strings.TrimSpace(f.Folder), "/")
	eventKind := strings.TrimSpace(f.EventKind)
	statusFilter := strings.TrimSpace(f.Status)
	beforeID := strings.TrimSpace(f.BeforeID)
	out := s.list(func(r *storage.AutomationRun) bool {
		if r.ParentRunID != "" {
			return false
		}
		if f.Account != "" && r.Account != f.Account {
			return false
		}
		if f.AutomationID != "" && r.AutomationID != f.AutomationID {
			return false
		}
		if f.ChangesetID != "" && r.ChangesetID != f.ChangesetID {
			return false
		}
		if folder != "" && strings.TrimRight(r.Folder, "/") != folder {
			return false
		}
		if len(f.FolderPrefixes) > 0 {
			matched := false
			for _, prefix := range f.FolderPrefixes {
				if folderMatchesPrefix(r.Folder, prefix) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		if eventKind != "" && r.EventKind != eventKind {
			return false
		}
		if statusFilter != "" && r.Status != statusFilter {
			return false
		}
		if !f.BeforeCreatedAt.IsZero() {
			if r.CreatedAt.After(f.BeforeCreatedAt) {
				return false
			}
			if r.CreatedAt.Equal(f.BeforeCreatedAt) && r.ID >= beforeID {
				return false
			}
		}
		return true
	})
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *AutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	return s.ClaimAutomationRunForRunner(ctx, id, lease, "")
}

func (s *AutomationStore) ClaimAutomationRunForRunner(ctx context.Context, id string, lease time.Duration, daemonID string) (*storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	if run.Status != storage.AutomationRunQueued {
		return nil, storage.ErrConflict
	}
	now := time.Now().UTC()
	if strings.TrimSpace(run.TargetSliceID) != "" {
		var reason string
		requiresGrant, serr := memRunSpecRequiresSliceGrant(run.Spec)
		if serr != nil {
			reason = fmt.Sprintf("slice binding claim denied: %v", serr)
		} else if requiresGrant {
			reason = s.verifySliceGrantLocked(run)
		}
		if reason != "" {
			run.Status = storage.AutomationRunErrored
			run.Error = reason
			run.LeaseUntil = time.Time{}
			run.FinishedAt = now
			run.UpdatedAt = now
			return nil, fmt.Errorf("%w: %s", storage.ErrUnauthorized, reason)
		}
	}
	run.Status = storage.AutomationRunRunning
	run.Attempt++
	run.LeaseUntil = now.Add(lease)
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	}
	if d := strings.TrimSpace(daemonID); d != "" {
		run.RunnerDaemonID = d
	}
	run.Error = ""
	run.UpdatedAt = now
	out := copyRun(run)
	return &out, nil
}

func (s *AutomationStore) ExtendAutomationRunLease(ctx context.Context, id string, lease time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil || run.Status != storage.AutomationRunRunning {
		return storage.ErrConflict
	}
	run.LeaseUntil = time.Now().UTC().Add(lease)
	return nil
}

func (s *AutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, u storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	allowed := false
	for _, status := range from {
		if run.Status == status {
			allowed = true
		}
	}
	if !allowed {
		return nil, storage.ErrConflict
	}
	now := time.Now().UTC()
	run.Status = u.Status
	run.Error = u.Error
	if u.ResponseStatus != 0 {
		run.ResponseStatus = u.ResponseStatus
	}
	if !u.NextAttemptAt.IsZero() {
		run.NextAttemptAt = u.NextAttemptAt
	}
	if !u.Deadline.IsZero() {
		run.Deadline = u.Deadline
	}
	if u.Status != storage.AutomationRunRunning {
		run.LeaseUntil = time.Time{}
	} else if !u.LeaseUntil.IsZero() {
		run.LeaseUntil = u.LeaseUntil
	}
	if storage.AutomationRunFinal(u.Status) {
		run.FinishedAt = now
	} else {
		run.FinishedAt = time.Time{}
	}
	if norm := storage.NormalizeRunMetrics(u.Metrics); norm != nil {
		run.Metrics = norm
	}
	if d := strings.TrimSpace(u.RunnerDaemonID); d != "" {
		run.RunnerDaemonID = d
	}
	run.UpdatedAt = now
	out := copyRun(run)
	return &out, nil
}

func (s *AutomationStore) ClaimDueAutomationRuns(ctx context.Context, limit int, hold time.Duration) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	due := s.list(func(r *storage.AutomationRun) bool {
		return r.Status == storage.AutomationRunQueued && r.RunsOn == "" && !r.NextAttemptAt.After(now)
	})
	if len(due) > limit {
		due = due[:limit]
	}
	for i := range due {
		run := s.runs[due[i].ID]
		run.NextAttemptAt = now.Add(hold)
		due[i] = copyRun(run)
	}
	return due, nil
}

func (s *AutomationStore) ExpiredAutomationRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	out := s.list(func(r *storage.AutomationRun) bool {
		return (r.Status == storage.AutomationRunRunning && r.LeaseUntil.Before(now)) ||
			(r.Status == storage.AutomationRunWaiting && !r.Deadline.IsZero() && r.Deadline.Before(now))
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *AutomationStore) WaitingPipelineRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	out := s.list(func(r *storage.AutomationRun) bool {
		return r.Status == storage.AutomationRunWaiting &&
			r.Action == "steps" &&
			(r.Deadline.IsZero() || !r.Deadline.Before(now))
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *AutomationStore) OpenAutomationRuns(ctx context.Context, account, triggerID, changesetID string) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list(func(r *storage.AutomationRun) bool {
		return r.Account == account && r.AutomationID == triggerID && (changesetID == "" || r.ChangesetID == changesetID) && !storage.AutomationRunFinal(r.Status)
	}), nil
}

func (s *AutomationStore) OpenAutomationRunsInGroup(ctx context.Context, account, group string) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if group == "" {
		return nil, nil
	}
	return s.list(func(r *storage.AutomationRun) bool {
		return r.Account == account && r.ConcurrencyGroup == group && !storage.AutomationRunFinal(r.Status)
	}), nil
}

func (s *AutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil || storage.AutomationRunFinal(run.Status) {
		return storage.ErrConflict
	}
	run.DetailsURL = url
	run.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *AutomationStore) SetAutomationRunOutput(ctx context.Context, id, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil || storage.AutomationRunFinal(run.Status) {
		return storage.ErrConflict
	}
	if run.Outputs == nil {
		run.Outputs = map[string]string{}
	}
	run.Outputs[key] = value
	run.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *AutomationStore) DeleteAutomationRunOutput(ctx context.Context, id, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil || storage.AutomationRunFinal(run.Status) {
		return storage.ErrConflict
	}
	if run.Outputs != nil {
		delete(run.Outputs, key)
	}
	run.UpdatedAt = time.Now().UTC()
	return nil
}

func (s *AutomationStore) CountActiveAutomationRuns(ctx context.Context, account string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.list(func(r *storage.AutomationRun) bool {
		return r.Account == account && (r.Status == storage.AutomationRunRunning || r.Status == storage.AutomationRunWaiting)
	})), nil
}

func (s *AutomationStore) CountActiveAutomationRunsByAction(ctx context.Context, account, action string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.list(func(r *storage.AutomationRun) bool {
		return r.Account == account && r.Action == action && (r.Status == storage.AutomationRunRunning || r.Status == storage.AutomationRunWaiting)
	})), nil
}

func (s *AutomationStore) SetAutomationRunState(ctx context.Context, id string, state []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.runs[strings.TrimSpace(id)]
	if run == nil || storage.AutomationRunFinal(run.Status) {
		return storage.ErrConflict
	}
	run.State = append([]byte(nil), state...)
	return nil
}

func (s *AutomationStore) AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	if s.runs[id] == nil {
		return 0, storage.ErrNotFound
	}
	seq := int64(len(s.logs[id]) + 1)
	s.logs[id] = append(s.logs[id], storage.AutomationRunLog{RunID: id, Seq: seq, Stream: stream, Chunk: chunk, CreatedAt: time.Now().UTC()})
	return seq, nil
}

func (s *AutomationStore) ListAutomationRunLogs(ctx context.Context, id string, afterSeq int64, limit int) ([]storage.AutomationRunLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.AutomationRunLog
	for _, log := range s.logs[strings.TrimSpace(id)] {
		if log.Seq > afterSeq && (limit <= 0 || len(out) < limit) {
			out = append(out, log)
		}
	}
	return out, nil
}

// HasAutomationFiles is always true in memory, so events are always resolved.
func (s *AutomationStore) HasAutomationFiles(ctx context.Context) (bool, error) {
	return true, nil
}

func (s *AutomationStore) PruneAutomationRuns(ctx context.Context, before time.Time) error {
	type cacheCandidate struct {
		account string
		sha256  string
	}

	s.mu.Lock()
	now := time.Now().UTC()
	for id, run := range s.runs {
		if storage.AutomationRunFinal(run.Status) && run.FinishedAt.Before(before) {
			delete(s.runs, id)
			delete(s.logs, id)
		}
	}

	var expiredArtifactSHAs []string
	seenArtifactSHAs := map[string]struct{}{}
	for k, art := range s.artifacts {
		if !art.ExpiresAt.IsZero() && art.ExpiresAt.Before(now) {
			if sha := strings.TrimSpace(art.SHA256); sha != "" {
				if _, dup := seenArtifactSHAs[sha]; !dup {
					seenArtifactSHAs[sha] = struct{}{}
					expiredArtifactSHAs = append(expiredArtifactSHAs, sha)
				}
			}
			delete(s.artifacts, k)
		}
	}

	var expiredCaches []cacheCandidate
	seenCaches := map[cacheCandidate]struct{}{}
	for k, c := range s.caches {
		if !c.ExpiresAt.IsZero() && c.ExpiresAt.Before(now) {
			acct := strings.TrimSpace(c.Account)
			sha := strings.TrimSpace(c.SHA256)
			if acct != "" && sha != "" {
				cand := cacheCandidate{account: acct, sha256: sha}
				if _, dup := seenCaches[cand]; !dup {
					seenCaches[cand] = struct{}{}
					expiredCaches = append(expiredCaches, cand)
				}
			}
			delete(s.caches, k)
		}
	}

	objects := s.objects
	var keysToDelete []string
	if objects != nil && (len(expiredArtifactSHAs) > 0 || len(expiredCaches) > 0) {
		liveArtifactSHAs := make(map[string]struct{}, len(s.artifacts))
		for _, art := range s.artifacts {
			if sha := strings.TrimSpace(art.SHA256); sha != "" {
				liveArtifactSHAs[sha] = struct{}{}
			}
		}
		for _, sha := range expiredArtifactSHAs {
			if _, live := liveArtifactSHAs[sha]; !live {
				keysToDelete = append(keysToDelete, storage.AutomationArtifactObjectKey(sha))
			}
		}

		liveCaches := make(map[cacheCandidate]struct{}, len(s.caches))
		for _, c := range s.caches {
			acct := strings.TrimSpace(c.Account)
			sha := strings.TrimSpace(c.SHA256)
			if acct != "" && sha != "" {
				liveCaches[cacheCandidate{account: acct, sha256: sha}] = struct{}{}
			}
		}
		for _, cand := range expiredCaches {
			if _, live := liveCaches[cand]; !live {
				keysToDelete = append(keysToDelete, storage.AutomationCacheObjectKey(cand.account, cand.sha256))
			}
		}
	}
	s.mu.Unlock()

	deleteMemoryAutomationObjectKeys(ctx, objects, keysToDelete)
	return nil
}

func deleteMemoryAutomationObjectKeys(ctx context.Context, objects objectstore.Store, keys []string) {
	if objects == nil || len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	if batchDeleter, ok := objects.(storage.ObjectBatchDeleter); ok {
		for start := 0; start < len(keys); start += storage.DefaultObjectGCBatchDeleteLimit {
			if ctx.Err() != nil {
				return
			}
			end := start + storage.DefaultObjectGCBatchDeleteLimit
			if end > len(keys) {
				end = len(keys)
			}
			chunk := keys[start:end]
			if err := batchDeleter.DeleteBatch(ctx, chunk); err != nil {
				for _, key := range chunk {
					if ctx.Err() != nil {
						return
					}
					_ = objects.Delete(ctx, key)
				}
			}
		}
		return
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		_ = objects.Delete(ctx, key)
	}
}

func (s *AutomationStore) PutAutomationArtifact(ctx context.Context, artifact storage.AutomationArtifact) (*storage.AutomationArtifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if artifact.ID == "" {
		id, err := objectid.RandomID("art")
		if err != nil {
			return nil, err
		}
		artifact.ID = id
	}
	artifact.CreatedAt = now
	if artifact.ExpiresAt.IsZero() {
		artifact.ExpiresAt = now.Add(30 * 24 * time.Hour)
	}
	if s.artifacts == nil {
		s.artifacts = map[string]storage.AutomationArtifact{}
	}
	key := artifact.RootRunID + "\x00" + artifact.Name
	s.artifacts[key] = artifact
	out := artifact
	return &out, nil
}

func (s *AutomationStore) GetAutomationArtifact(ctx context.Context, rootRunID, name string) (*storage.AutomationArtifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	art, ok := s.artifacts[strings.TrimSpace(rootRunID)+"\x00"+strings.TrimSpace(name)]
	if !ok || (!art.ExpiresAt.IsZero() && !art.ExpiresAt.After(time.Now().UTC())) {
		return nil, storage.ErrNotFound
	}
	out := art
	return &out, nil
}

func (s *AutomationStore) ListAutomationArtifacts(ctx context.Context, rootRunID string) ([]storage.AutomationArtifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	prefix := strings.TrimSpace(rootRunID) + "\x00"
	var out []storage.AutomationArtifact
	for k, art := range s.artifacts {
		if strings.HasPrefix(k, prefix) && (art.ExpiresAt.IsZero() || art.ExpiresAt.After(now)) {
			out = append(out, art)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *AutomationStore) PutAutomationCache(ctx context.Context, cache storage.AutomationCache) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	cache.UpdatedAt = now
	if cache.ExpiresAt.IsZero() {
		cache.ExpiresAt = now.Add(14 * 24 * time.Hour)
	}
	if s.caches == nil {
		s.caches = map[string]storage.AutomationCache{}
	}
	s.caches[cache.Account+"\x00"+cache.Folder+"\x00"+cache.Key] = cache
	return nil
}

func (s *AutomationStore) LookupAutomationCache(ctx context.Context, account, folder, key string, restoreKeys []string) (*storage.AutomationCache, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if key != "" {
		if c, ok := s.caches[account+"\x00"+folder+"\x00"+key]; ok && (c.ExpiresAt.IsZero() || c.ExpiresAt.After(now)) {
			out := c
			return &out, true, nil
		}
	}
	for _, prefix := range restoreKeys {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		var best *storage.AutomationCache
		for _, c := range s.caches {
			if c.Account != account || c.Folder != folder {
				continue
			}
			if !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(now) {
				continue
			}
			if !strings.HasPrefix(c.Key, prefix) {
				continue
			}
			if best == nil || c.UpdatedAt.After(best.UpdatedAt) {
				cp := c
				best = &cp
			}
		}
		if best != nil {
			return best, false, nil
		}
	}
	return nil, false, storage.ErrNotFound
}

func (s *AutomationStore) ListQueuedRunnerRuns(ctx context.Context, account, runsOn string, limit int) ([]storage.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	runsOn = strings.TrimSpace(runsOn)
	out := s.list(func(r *storage.AutomationRun) bool {
		if r.Account != account || r.Status != storage.AutomationRunQueued || r.RunsOn == "" {
			return false
		}
		if runsOn != "" && r.RunsOn != runsOn {
			return false
		}
		return true
	})
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *AutomationStore) SyncFolderSchedules(ctx context.Context, account, folder string, schedules []storage.AutomationSchedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	folder = strings.TrimSpace(folder)
	if account == "" || folder == "" {
		return nil
	}
	if s.schedules == nil {
		s.schedules = map[string]storage.AutomationSchedule{}
	}
	now := time.Now().UTC()
	keep := map[string]bool{}
	for _, sc := range schedules {
		id := strings.TrimSpace(sc.AutomationID)
		if id == "" {
			continue
		}
		key := account + "\x00" + id
		keep[key] = true
		tz := strings.TrimSpace(sc.Timezone)
		if tz == "" {
			tz = "UTC"
		}
		sc.Account = account
		sc.Folder = folder
		sc.AutomationID = id
		sc.Timezone = tz
		sc.NextFireAt = sc.NextFireAt.UTC().Truncate(time.Microsecond)
		sc.UpdatedAt = now
		if prev, ok := s.schedules[key]; ok {
			if prev.CronExpr == sc.CronExpr && prev.Timezone == tz && !prev.NextFireAt.IsZero() {
				sc.NextFireAt = prev.NextFireAt
				sc.LastFiredAt = prev.LastFiredAt
				sc.ScheduleGen = prev.ScheduleGen
				if sc.ScheduleGen <= 0 {
					sc.ScheduleGen = 1
				}
			} else {
				prevGen := prev.ScheduleGen
				if prevGen <= 0 {
					prevGen = 1
				}
				sc.ScheduleGen = prevGen + 1
			}
		} else {
			sc.ScheduleGen = 1
		}
		s.schedules[key] = sc
	}
	for k, prev := range s.schedules {
		if prev.Account == account && prev.Folder == folder && !keep[k] {
			delete(s.schedules, k)
		}
	}
	return nil
}

func (s *AutomationStore) ClaimDueSchedules(ctx context.Context, now time.Time, limit int, nextFireFn func(storage.AutomationSchedule) (time.Time, error)) ([]storage.AutomationSchedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	now = now.UTC().Truncate(time.Microsecond)
	var due []storage.AutomationSchedule
	for _, sc := range s.schedules {
		if !sc.NextFireAt.After(now) {
			if sc.ScheduleGen <= 0 {
				sc.ScheduleGen = 1
			}
			due = append(due, sc)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if !due[i].NextFireAt.Equal(due[j].NextFireAt) {
			return due[i].NextFireAt.Before(due[j].NextFireAt)
		}
		return due[i].AutomationID < due[j].AutomationID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	for i := range due {
		key := due[i].Account + "\x00" + due[i].AutomationID
		nextFire := now.Add(15 * time.Minute).UTC().Truncate(time.Microsecond)
		if nextFireFn != nil {
			if computed, err := nextFireFn(due[i]); err == nil && computed.After(now) {
				nextFire = computed.UTC().Truncate(time.Microsecond)
			}
		}
		updated := due[i]
		updated.LastFiredAt = now
		updated.NextFireAt = nextFire
		updated.UpdatedAt = now
		s.schedules[key] = updated
		due[i].LastFiredAt = now
	}
	return due, nil
}

func (s *AutomationStore) ClaimDueSchedulesWithEvents(
	ctx context.Context,
	now time.Time,
	limit int,
	nextFireFn func(storage.AutomationSchedule) (time.Time, error),
	buildEventFn func(ctx context.Context, sc storage.AutomationSchedule) (*storage.Event, error),
) ([]storage.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	now = now.UTC().Truncate(time.Microsecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []storage.AutomationSchedule
	for _, sc := range s.schedules {
		if !sc.NextFireAt.After(now) {
			if sc.ScheduleGen <= 0 {
				sc.ScheduleGen = 1
			}
			due = append(due, sc)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if !due[i].NextFireAt.Equal(due[j].NextFireAt) {
			return due[i].NextFireAt.Before(due[j].NextFireAt)
		}
		return due[i].AutomationID < due[j].AutomationID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	var emitted []storage.Event
	for _, sc := range due {
		if buildEventFn == nil {
			continue
		}
		ev, err := buildEventFn(ctx, sc)
		if err != nil || ev == nil {
			continue
		}
		if ev.ID == "" {
			ev.ID = storage.ScheduleFireEventID(sc.Account, sc.AutomationID, sc.ScheduleGen, sc.CronExpr, sc.Timezone, sc.NextFireAt)
		}
		key := sc.Account + "\x00" + sc.AutomationID
		cur, ok := s.schedules[key]
		if !ok || !cur.NextFireAt.Equal(sc.NextFireAt) || (cur.ScheduleGen != sc.ScheduleGen && !(cur.ScheduleGen == 0 && sc.ScheduleGen == 1)) {
			continue
		}
		nextFire := now.Add(15 * time.Minute).UTC().Truncate(time.Microsecond)
		if nextFireFn != nil {
			if computed, cerr := nextFireFn(sc); cerr == nil && computed.After(now) {
				nextFire = computed.UTC().Truncate(time.Microsecond)
			}
		}
		if s.events != nil {
			insertedEv, inserted, err := s.events.appendEventIdempotent(ctx, *ev)
			if err != nil {
				return nil, err
			}
			if inserted && insertedEv != nil {
				emitted = append(emitted, *insertedEv)
			}
		} else {
			emitted = append(emitted, *ev)
		}
		updated := sc
		updated.LastFiredAt = now
		updated.NextFireAt = nextFire
		updated.UpdatedAt = now
		s.schedules[key] = updated
	}
	return emitted, nil
}

func (s *AutomationStore) SyncFolderInboundWebhooks(ctx context.Context, account, folder string, webhooks []storage.InboundWebhook) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	folder = strings.TrimSpace(folder)
	if account == "" || folder == "" {
		return nil
	}
	if s.webhooks == nil {
		s.webhooks = map[string]storage.InboundWebhook{}
	}
	now := time.Now().UTC()
	keep := map[string]bool{}
	for _, wh := range webhooks {
		id := strings.TrimSpace(wh.AutomationID)
		if id == "" {
			continue
		}
		key := account + "\x00" + id
		keep[key] = true
		wh.Account = account
		wh.Folder = folder
		wh.AutomationID = id
		wh.UpdatedAt = now
		s.webhooks[key] = wh
	}
	for k, prev := range s.webhooks {
		if prev.Account == account && prev.Folder == folder && !keep[k] {
			delete(s.webhooks, k)
		}
	}
	return nil
}

func (s *AutomationStore) GetInboundWebhook(ctx context.Context, account, automationID string) (*storage.InboundWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wh, ok := s.webhooks[strings.TrimSpace(account)+"\x00"+strings.TrimSpace(automationID)]
	if !ok {
		return nil, storage.ErrNotFound
	}
	out := wh
	return &out, nil
}

func (s *AutomationStore) ListTriggerFolders(_ context.Context, account string) ([]storage.TriggerFolder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	seen := map[string]storage.TriggerFolder{}
	for _, sc := range s.schedules {
		if account != "" && sc.Account != account {
			continue
		}
		seen[sc.Account+"\x00"+sc.Folder] = storage.TriggerFolder{Account: sc.Account, Folder: sc.Folder}
	}
	for _, wh := range s.webhooks {
		if account != "" && wh.Account != account {
			continue
		}
		seen[wh.Account+"\x00"+wh.Folder] = storage.TriggerFolder{Account: wh.Account, Folder: wh.Folder}
	}
	for _, def := range s.definitions {
		if account != "" && def.Account != account {
			continue
		}
		seen[def.Account+"\x00"+def.Folder] = storage.TriggerFolder{Account: def.Account, Folder: def.Folder}
	}
	for _, prob := range s.problems {
		if account != "" && prob.Account != account {
			continue
		}
		seen[prob.Account+"\x00"+prob.Folder] = storage.TriggerFolder{Account: prob.Account, Folder: prob.Folder}
	}
	out := make([]storage.TriggerFolder, 0, len(seen))
	for _, tf := range seen {
		out = append(out, tf)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Account != out[j].Account {
			return out[i].Account < out[j].Account
		}
		return out[i].Folder < out[j].Folder
	})
	return out, nil
}
