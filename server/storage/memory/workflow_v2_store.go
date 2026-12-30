package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/server/storage"
)

type memWorkflowDedupe struct {
	eventID   string
	expiresAt time.Time
}

type memIdempotencyEntry struct {
	resultRunID string
	expiresAt   time.Time
}

type memConcurrencyRes struct {
	holderInvocationID string
	expiresAt          time.Time
}

type memAlarmClaim struct {
	state     string
	createdAt time.Time
}

// WorkflowV2Store is the in-memory implementation of storage.WorkflowV2Store.
type WorkflowV2Store struct {
	b  *backend
	mu sync.Mutex

	revisions       map[string]storage.WorkflowRevisionRecord
	definitions     map[string]storage.WorkflowDefinitionRecord          // account\x00wfID
	triggers        map[string][]storage.WorkflowDefinitionTriggerRecord // account
	checks          map[string][]storage.WorkflowDefinitionCheckRecord   // account
	problems        map[string][]storage.WorkflowDefinitionProblemRecord // account
	schedules       map[string]storage.WorkflowScheduleRecord            // account\x00wfID
	inboundWebhooks map[string]storage.WorkflowInboundWebhookRecord      // account\x00wfID
	sliceGrants     map[string]storage.WorkflowSliceGrantRecord

	events         map[string]storage.WorkflowEventRecord
	eventDedupes   map[string]memWorkflowDedupe
	invocations    map[string]storage.WorkflowInvocationRecord
	invUnique      map[string]string
	idempotency    map[string]memIdempotencyEntry
	runs           map[string]storage.WorkflowRunRecord
	runScopeUnique map[string]string
	leases         map[string]storage.WorkflowLeaseRecord
	runOutputs     map[string]map[string]string
	runLogs        map[string][]storage.WorkflowRunLogRecord
	artifacts      map[string]storage.WorkflowArtifactRecord
	caches         map[string]storage.WorkflowCacheRecord
	concurrency    map[string]memConcurrencyRes
	stagedCodeInt  map[string]storage.StagedCodeIntelRecord

	prunedThroughSeq int64
	alarmClaims      map[int64]memAlarmClaim

	subjects    map[string]storage.ValidationSubjectRecord
	subjectUniq map[string]string
	reqSets     map[string]storage.CheckRequirementSetRecord
	reqsBySet   map[string][]storage.CheckRequirementRecord
	evidence    map[string]storage.CheckEvidenceRecord
	verdicts    map[string]storage.CheckVerdictRecord // reqSetID\x00checkKey
}

func newWorkflowV2Store(b *backend) *WorkflowV2Store {
	return &WorkflowV2Store{
		b:               b,
		revisions:       map[string]storage.WorkflowRevisionRecord{},
		definitions:     map[string]storage.WorkflowDefinitionRecord{},
		triggers:        map[string][]storage.WorkflowDefinitionTriggerRecord{},
		checks:          map[string][]storage.WorkflowDefinitionCheckRecord{},
		problems:        map[string][]storage.WorkflowDefinitionProblemRecord{},
		schedules:       map[string]storage.WorkflowScheduleRecord{},
		inboundWebhooks: map[string]storage.WorkflowInboundWebhookRecord{},
		sliceGrants:     map[string]storage.WorkflowSliceGrantRecord{},
		events:          map[string]storage.WorkflowEventRecord{},
		eventDedupes:    map[string]memWorkflowDedupe{},
		invocations:     map[string]storage.WorkflowInvocationRecord{},
		invUnique:       map[string]string{},
		idempotency:     map[string]memIdempotencyEntry{},
		runs:            map[string]storage.WorkflowRunRecord{},
		runScopeUnique:  map[string]string{},
		leases:          map[string]storage.WorkflowLeaseRecord{},
		runOutputs:      map[string]map[string]string{},
		runLogs:         map[string][]storage.WorkflowRunLogRecord{},
		artifacts:       map[string]storage.WorkflowArtifactRecord{},
		caches:          map[string]storage.WorkflowCacheRecord{},
		concurrency:     map[string]memConcurrencyRes{},
		stagedCodeInt:   map[string]storage.StagedCodeIntelRecord{},
		alarmClaims:     map[int64]memAlarmClaim{},
		subjects:        map[string]storage.ValidationSubjectRecord{},
		subjectUniq:     map[string]string{},
		reqSets:         map[string]storage.CheckRequirementSetRecord{},
		reqsBySet:       map[string][]storage.CheckRequirementRecord{},
		evidence:        map[string]storage.CheckEvidenceRecord{},
		verdicts:        map[string]storage.CheckVerdictRecord{},
	}
}

func wfKey(accountID, workflowID string) string { return accountID + "\x00" + workflowID }
func grantKey(accountID, workflowID, sliceID string, ver int64, scopeHash, authDigest string) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s\x00%s", accountID, workflowID, sliceID, ver, scopeHash, authDigest)
}
func verdictKey(reqSetID, checkKey string) string { return reqSetID + "\x00" + checkKey }
func runScopeKey(invID, parentScopeID, scopeKey string, attempt int) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", invID, parentScopeID, scopeKey, attempt)
}

func (s *WorkflowV2Store) claimPendingSeqLocked(pendingSeq int64) error {
	if pendingSeq <= 0 {
		return nil
	}
	if pendingSeq <= s.prunedThroughSeq {
		return storage.ErrFenceAborted
	}
	if _, exists := s.alarmClaims[pendingSeq]; exists {
		return storage.ErrFenceAborted
	}
	s.alarmClaims[pendingSeq] = memAlarmClaim{state: "committed", createdAt: time.Now().UTC()}
	return nil
}

// ---- Revisions & Catalog ----

func (s *WorkflowV2Store) PutRevision(_ context.Context, rev storage.WorkflowRevisionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.revisions[rev.RevisionDigest]; !ok {
		if rev.CreatedAt.IsZero() {
			rev.CreatedAt = time.Now().UTC()
		}
		if rev.TemplatePinsJSON == "" {
			rev.TemplatePinsJSON = "[]"
		}
		if rev.ServiceDigestsJSON == "" {
			rev.ServiceDigestsJSON = "{}"
		}
		s.revisions[rev.RevisionDigest] = rev
	}
	return nil
}

func (s *WorkflowV2Store) GetRevision(_ context.Context, revisionDigest string) (storage.WorkflowRevisionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rev, ok := s.revisions[revisionDigest]
	if !ok {
		return storage.WorkflowRevisionRecord{}, storage.ErrNotFound
	}
	return rev, nil
}

func (s *WorkflowV2Store) ReplaceAccountCatalog(_ context.Context, accountID string, snap storage.WorkflowCatalogSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for _, rev := range snap.Revisions {
		if _, ok := s.revisions[rev.RevisionDigest]; !ok {
			if rev.CreatedAt.IsZero() {
				rev.CreatedAt = now
			}
			s.revisions[rev.RevisionDigest] = rev
		}
	}
	prefix := accountID + "\x00"
	for k := range s.definitions {
		if strings.HasPrefix(k, prefix) {
			delete(s.definitions, k)
		}
	}
	for _, d := range snap.Definitions {
		d.AccountID = accountID
		if d.SourceRef == "" {
			d.SourceRef = snap.SourceRef
		}
		if d.DefinitionCommit == "" {
			d.DefinitionCommit = snap.DefinitionCommit
		}
		if d.UpdatedAt.IsZero() {
			d.UpdatedAt = now
		}
		s.definitions[wfKey(accountID, d.WorkflowID)] = d
	}
	s.triggers[accountID] = append([]storage.WorkflowDefinitionTriggerRecord(nil), snap.Triggers...)
	s.checks[accountID] = append([]storage.WorkflowDefinitionCheckRecord(nil), snap.Checks...)
	s.problems[accountID] = append([]storage.WorkflowDefinitionProblemRecord(nil), snap.Problems...)

	newScheds := map[string]bool{}
	for _, sc := range snap.Schedules {
		sc.AccountID = accountID
		k := wfKey(accountID, sc.WorkflowID)
		newScheds[k] = true
		if prev, ok := s.schedules[k]; ok {
			sc.LastFiredAt = prev.LastFiredAt
			if prev.CronExpr == sc.CronExpr && prev.Timezone == sc.Timezone {
				sc.ScheduleGen = prev.ScheduleGen
				if sc.NextFireAt.IsZero() {
					sc.NextFireAt = prev.NextFireAt
				}
			} else {
				sc.ScheduleGen = prev.ScheduleGen + 1
			}
		}
		sc.UpdatedAt = now
		s.schedules[k] = sc
	}
	for k := range s.schedules {
		if strings.HasPrefix(k, prefix) && !newScheds[k] {
			delete(s.schedules, k)
		}
	}
	for k := range s.inboundWebhooks {
		if strings.HasPrefix(k, prefix) {
			delete(s.inboundWebhooks, k)
		}
	}
	for _, wh := range snap.InboundWebhooks {
		wh.AccountID = accountID
		wh.UpdatedAt = now
		s.inboundWebhooks[wfKey(accountID, wh.WorkflowID)] = wh
	}
	return nil
}

func (s *WorkflowV2Store) GetWorkflowDefinition(_ context.Context, accountID, workflowID string) (storage.WorkflowDefinitionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.definitions[wfKey(accountID, workflowID)]
	if !ok {
		return storage.WorkflowDefinitionRecord{}, storage.ErrNotFound
	}
	return d, nil
}

func (s *WorkflowV2Store) ListWorkflowDefinitions(_ context.Context, filter storage.WorkflowCatalogFilter) ([]storage.WorkflowDefinitionRecord, []storage.WorkflowDefinitionProblemRecord, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	triggerMatch := map[string]bool{}
	if filter.EventKind != "" {
		for _, tr := range s.triggers[filter.AccountID] {
			if tr.EventKind == filter.EventKind {
				triggerMatch[tr.WorkflowID] = true
			}
		}
	}
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	var defs []storage.WorkflowDefinitionRecord
	for _, d := range s.definitions {
		if filter.AccountID != "" && d.AccountID != filter.AccountID {
			continue
		}
		if !filter.IncludeDisabled && !d.Enabled {
			continue
		}
		if filter.TargetSliceID != "" && d.TargetSliceID != filter.TargetSliceID {
			continue
		}
		if filter.ExactFolder != "" && d.Folder != filter.ExactFolder {
			continue
		}
		if filter.FolderPrefix != "" && d.Folder != filter.FolderPrefix && !strings.HasPrefix(d.Folder, strings.TrimSuffix(filter.FolderPrefix, "/")+"/") {
			continue
		}
		if filter.EventKind != "" && !triggerMatch[d.WorkflowID] {
			continue
		}
		if filter.HasSchedule != nil && d.HasSchedule != *filter.HasSchedule {
			continue
		}
		if filter.HasManual != nil && d.HasManual != *filter.HasManual {
			continue
		}
		if filter.IsCheckProducer != nil && d.IsCheckProducer != *filter.IsCheckProducer {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(d.WorkflowID+" "+d.DisplayName+" "+d.Description), q) {
			continue
		}
		defs = append(defs, d)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].WorkflowID < defs[j].WorkflowID })
	if filter.Cursor != "" {
		kept := defs[:0]
		for _, d := range defs {
			if d.WorkflowID > filter.Cursor {
				kept = append(kept, d)
			}
		}
		defs = kept
	}
	nextCursor := ""
	if filter.Limit > 0 && len(defs) > filter.Limit {
		defs = defs[:filter.Limit]
		nextCursor = defs[len(defs)-1].WorkflowID
	}
	var probs []storage.WorkflowDefinitionProblemRecord
	for _, p := range s.problems[filter.AccountID] {
		if filter.ExactFolder != "" && p.Folder != filter.ExactFolder {
			continue
		}
		if filter.FolderPrefix != "" && p.Folder != filter.FolderPrefix && !strings.HasPrefix(p.Folder, strings.TrimSuffix(filter.FolderPrefix, "/")+"/") {
			continue
		}
		probs = append(probs, p)
	}
	return defs, probs, nextCursor, nil
}

func (s *WorkflowV2Store) ListWorkflowDefinitionsByEvent(_ context.Context, accountID, eventKind string) ([]storage.WorkflowDefinitionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowDefinitionRecord
	for _, tr := range s.triggers[accountID] {
		if tr.EventKind != eventKind {
			continue
		}
		if d, ok := s.definitions[wfKey(accountID, tr.WorkflowID)]; ok && d.Enabled {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkflowID < out[j].WorkflowID })
	return out, nil
}

func (s *WorkflowV2Store) ListWorkflowChecksAtFolder(_ context.Context, accountID, folder string) ([]storage.WorkflowDefinitionCheckRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowDefinitionCheckRecord
	for _, c := range s.checks[accountID] {
		if folder == "" || c.Folder == folder || strings.HasPrefix(folder, strings.TrimSuffix(c.Folder, "/")+"/") {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CheckKey < out[j].CheckKey })
	return out, nil
}

func (s *WorkflowV2Store) GetInboundWebhook(_ context.Context, accountID, workflowID string) (storage.WorkflowInboundWebhookRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wh, ok := s.inboundWebhooks[wfKey(accountID, workflowID)]
	if !ok {
		return storage.WorkflowInboundWebhookRecord{}, storage.ErrNotFound
	}
	return wh, nil
}

func (s *WorkflowV2Store) ListDueSchedules(_ context.Context, now time.Time, limit int) ([]storage.WorkflowScheduleRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	var out []storage.WorkflowScheduleRecord
	for _, sc := range s.schedules {
		if !sc.NextFireAt.After(now) {
			out = append(out, sc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextFireAt.Equal(out[j].NextFireAt) {
			return out[i].NextFireAt.Before(out[j].NextFireAt)
		}
		return out[i].WorkflowID < out[j].WorkflowID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *WorkflowV2Store) AdvanceSchedule(_ context.Context, accountID, workflowID string, expectedGen int64, firedAt, nextFireAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := wfKey(accountID, workflowID)
	sc, ok := s.schedules[k]
	if !ok || sc.ScheduleGen != expectedGen {
		return false, nil
	}
	ft := firedAt.UTC()
	sc.LastFiredAt = &ft
	sc.NextFireAt = nextFireAt.UTC()
	sc.ScheduleGen++
	sc.UpdatedAt = time.Now().UTC()
	s.schedules[k] = sc
	return true, nil
}

// ---- Slice Grants ----

func (s *WorkflowV2Store) GrantSliceBinding(_ context.Context, g storage.WorkflowSliceGrantRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.ApprovedAt.IsZero() {
		g.ApprovedAt = time.Now().UTC()
	}
	g.RevokedAt = nil
	s.sliceGrants[grantKey(g.AccountID, g.WorkflowID, g.TargetSliceID, g.TargetSliceVersion, g.CheckoutScopeHash, g.AuthorityDigest)] = g
	return nil
}

func (s *WorkflowV2Store) HasActiveSliceBinding(_ context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.sliceGrants[grantKey(accountID, workflowID, sliceID, sliceVersion, scopeHash, authorityDigest)]
	return ok && g.RevokedAt == nil, nil
}

func (s *WorkflowV2Store) ListSliceBindings(_ context.Context, accountID, workflowID, sliceID string, includeRevoked bool) ([]storage.WorkflowSliceGrantRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.WorkflowSliceGrantRecord
	for _, g := range s.sliceGrants {
		if accountID != "" && g.AccountID != accountID {
			continue
		}
		if workflowID != "" && g.WorkflowID != workflowID {
			continue
		}
		if sliceID != "" && g.TargetSliceID != sliceID {
			continue
		}
		if !includeRevoked && g.RevokedAt != nil {
			continue
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ApprovedAt.After(out[j].ApprovedAt) })
	return out, nil
}

func (s *WorkflowV2Store) RevokeSliceBinding(_ context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := grantKey(accountID, workflowID, sliceID, sliceVersion, scopeHash, authorityDigest)
	g, ok := s.sliceGrants[k]
	if !ok || g.RevokedAt != nil {
		return nil, storage.ErrNotFound
	}
	now := time.Now().UTC()
	g.RevokedAt = &now
	s.sliceGrants[k] = g

	var affected []string
	for id, run := range s.runs {
		if run.AccountID == accountID && run.WorkflowID == workflowID &&
			run.TargetSliceID == sliceID && run.TargetSliceVersion == sliceVersion &&
			run.CheckoutScopeHash == scopeHash && run.AuthorityDigest == authorityDigest &&
			(run.Phase == "queued" || run.Phase == "running" || run.Phase == "waiting") {
			affected = append(affected, id)
			if l, lok := s.leases[id]; lok {
				l.LeaseState = "revoked"
				l.UpdatedAt = now
				s.leases[id] = l
			}
			run.Phase = "completed"
			run.WaitingReason = "none"
			run.Conclusion = "canceled"
			run.Reason = "grant_revoked"
			run.CallbackTokenHash = ""
			run.FinishedAt = &now
			run.UpdatedAt = now
			s.runs[id] = run
		}
	}
	sort.Strings(affected)
	return affected, nil
}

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
	if r.ExecutionTarget != "hosted" || r.Phase != "queued" || r.SupersededByRunID != "" {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[runID]
	if !ok || r.ExecutionEpoch != epoch || (r.Phase != "running" && r.Phase != "waiting") {
		return false, nil
	}
	now := time.Now().UTC()
	if l, lok := s.leases[runID]; lok && l.ExecutionEpoch == epoch {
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
	return true, nil
}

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
			if r.ParentRunID == expectedCurrentRunID && (r.Phase == "queued" || r.Phase == "running" || r.Phase == "waiting") {
				r.Phase = "completed"
				r.Conclusion = "canceled"
				r.Reason = "superseded"
				r.FinishedAt = &now
				r.UpdatedAt = now
				s.runs[id] = r
			}
		}
	}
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

// ---- Validation Subjects, Requirement Sets, Evidence, Verdicts & Trust Allowances ----

func (s *WorkflowV2Store) CreateOrGetValidationSubject(_ context.Context, subj storage.ValidationSubjectRecord) (storage.ValidationSubjectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	uk := fmt.Sprintf("%s\x00%s\x00%s", subj.AccountID, subj.SubjectKind, subj.SubjectKey)
	if id, ok := s.subjectUniq[uk]; ok {
		return s.subjects[id], nil
	}
	now := time.Now().UTC()
	if subj.ActiveGeneration <= 0 {
		subj.ActiveGeneration = 1
	}
	if subj.Status == "" {
		subj.Status = "active"
	}
	if subj.CreatedAt.IsZero() {
		subj.CreatedAt = now
	}
	subj.UpdatedAt = now
	s.subjects[subj.ID] = subj
	s.subjectUniq[uk] = subj.ID
	return subj, nil
}

func (s *WorkflowV2Store) GetValidationSubject(_ context.Context, subjectID string) (storage.ValidationSubjectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subj, ok := s.subjects[subjectID]
	if !ok {
		return storage.ValidationSubjectRecord{}, storage.ErrNotFound
	}
	return subj, nil
}

func (s *WorkflowV2Store) GetValidationSubjectByPatchset(_ context.Context, changesetID, patchsetID string) (storage.ValidationSubjectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, subj := range s.subjects {
		if subj.ChangesetID == changesetID && subj.PatchsetID == patchsetID && subj.SubjectKind == "patchset" {
			return subj, nil
		}
	}
	return storage.ValidationSubjectRecord{}, storage.ErrNotFound
}

func (s *WorkflowV2Store) SupersedeValidationSubjectsForChangeset(_ context.Context, changesetID, activePatchsetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for id, subj := range s.subjects {
		if subj.ChangesetID == changesetID && subj.PatchsetID != "" && subj.PatchsetID != activePatchsetID && subj.Status == "active" {
			subj.Status = "superseded"
			subj.UpdatedAt = now
			s.subjects[id] = subj
		}
	}
	return nil
}

func (s *WorkflowV2Store) CreateRequirementSet(_ context.Context, set storage.CheckRequirementSetRecord, reqs []storage.CheckRequirementRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	subj, ok := s.subjects[set.SubjectID]
	if !ok {
		return storage.ErrNotFound
	}
	now := time.Now().UTC()
	if set.CreatedAt.IsZero() {
		set.CreatedAt = now
	}
	s.reqSets[set.ID] = set
	copied := make([]storage.CheckRequirementRecord, len(reqs))
	for i, r := range reqs {
		r.RequirementSetID = set.ID
		if r.ProducerMode == "" {
			r.ProducerMode = "workflow"
		}
		if r.LocalCI == "" {
			r.LocalCI = "review"
		}
		if r.Applicability == "" {
			r.Applicability = "applicable"
		}
		copied[i] = r
	}
	s.reqsBySet[set.ID] = copied
	subj.ActiveRequirementSetID = set.ID
	subj.ActiveGeneration = set.EvaluationGeneration
	subj.UpdatedAt = now
	s.subjects[subj.ID] = subj
	return nil
}

func (s *WorkflowV2Store) GetRequirementSet(_ context.Context, requirementSetID string) (storage.CheckRequirementSetRecord, []storage.CheckRequirementRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.reqSets[requirementSetID]
	if !ok {
		return storage.CheckRequirementSetRecord{}, nil, storage.ErrNotFound
	}
	reqs := append([]storage.CheckRequirementRecord(nil), s.reqsBySet[requirementSetID]...)
	return set, reqs, nil
}

func (s *WorkflowV2Store) RecordCheckEvidenceAndVerdict(_ context.Context, ev storage.CheckEvidenceRecord, isOverride bool) (storage.CheckVerdictRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subj, ok := s.subjects[ev.SubjectID]
	if !ok {
		return storage.CheckVerdictRecord{}, storage.ErrNotFound
	}
	if subj.Status != "active" || subj.ActiveRequirementSetID != ev.RequirementSetID {
		return storage.CheckVerdictRecord{}, storage.ErrPolicyStale
	}
	switch ev.EvidenceKind {
	case "platform_execution", "runner_execution":
		if ev.ReusedFromSubjectID != "" && ev.EvidenceFingerprint != "" {
			// Verified semantic carryover from prior winning execution evidence.
		} else {
			if ev.RunID == "" || ev.ExecutionEpoch == nil {
				return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
			}
			if err := s.verifyRunEvidenceAuthLocked(ev.RunID, *ev.ExecutionEpoch, ev.ReportedStatus); err != nil {
				return storage.CheckVerdictRecord{}, err
			}
			run := s.runs[ev.RunID]
			if run.SubjectID == "" || run.SubjectID != ev.SubjectID {
				return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
			}
			for _, req := range s.reqsBySet[ev.RequirementSetID] {
				if req.CheckKey != ev.CheckKey {
					continue
				}
				if req.ProducerWorkflowID != "" && run.WorkflowID != req.ProducerWorkflowID {
					return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
				}
				if req.ProducerMode == "step" && run.StepKey != req.ProducerStepID {
					return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
				}
			}
		}
	case "user_attestation":
		if ev.RunID != "" || ev.InvocationID != "" {
			return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
		}
	case "external_attestation", "administrative_override":
	default:
		return storage.CheckVerdictRecord{}, fmt.Errorf("unknown evidence_kind %q", ev.EvidenceKind)
	}

	now := time.Now().UTC()
	if ev.AnnotationsJSON == "" {
		ev.AnnotationsJSON = "[]"
	}
	if ev.Conclusion == "" {
		ev.Conclusion = "none"
	}
	if ev.Reason == "" {
		ev.Reason = "none"
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = now
	}
	s.evidence[ev.ID] = ev

	vk := verdictKey(ev.RequirementSetID, ev.CheckKey)
	cur, exists := s.verdicts[vk]
	verdictStatus := ev.ReportedStatus
	if isOverride && ev.ReportedStatus == "passed" {
		verdictStatus = "overridden"
	}
	verdict := storage.CheckVerdictRecord{
		RequirementSetID:  ev.RequirementSetID,
		SubjectID:         ev.SubjectID,
		CheckKey:          ev.CheckKey,
		Status:            verdictStatus,
		VerdictGeneration: cur.VerdictGeneration + 1,
		UpdatedAt:         now,
	}
	if !exists {
		if isOverride {
			verdict.OverrideEvidenceID = ev.ID
		} else {
			verdict.ActiveEvidenceID = ev.ID
		}
	} else {
		if isOverride {
			verdict.ActiveEvidenceID = cur.ActiveEvidenceID
			verdict.OverrideEvidenceID = ev.ID
		} else {
			verdict.ActiveEvidenceID = ev.ID
			verdict.OverrideEvidenceID = cur.OverrideEvidenceID
		}
	}
	s.verdicts[vk] = verdict
	return verdict, nil
}

func (s *WorkflowV2Store) GetCheckEvidence(_ context.Context, evidenceID string) (storage.CheckEvidenceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.evidence[evidenceID]
	if !ok {
		return storage.CheckEvidenceRecord{}, storage.ErrNotFound
	}
	return ev, nil
}

func (s *WorkflowV2Store) ListCheckEvidence(_ context.Context, subjectID, checkKey string) ([]storage.CheckEvidenceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.CheckEvidenceRecord
	for _, ev := range s.evidence {
		if ev.SubjectID != subjectID {
			continue
		}
		if checkKey != "" && ev.CheckKey != checkKey {
			continue
		}
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *WorkflowV2Store) FindReusableEvidenceByFingerprint(_ context.Context, checkKey, fingerprint string) (storage.CheckEvidenceRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fingerprint == "" {
		return storage.CheckEvidenceRecord{}, storage.ErrNotFound
	}
	var best *storage.CheckEvidenceRecord
	for _, ev := range s.evidence {
		if ev.CheckKey == checkKey && ev.EvidenceFingerprint == fingerprint && ev.ReportedStatus == "passed" &&
			(ev.EvidenceKind == "platform_execution" || ev.EvidenceKind == "runner_execution") {
			if best == nil || ev.CreatedAt.After(best.CreatedAt) {
				cp := ev
				best = &cp
			}
		}
	}
	if best == nil {
		return storage.CheckEvidenceRecord{}, storage.ErrNotFound
	}
	return *best, nil
}

func (s *WorkflowV2Store) ListCheckVerdicts(_ context.Context, requirementSetID string) ([]storage.CheckVerdictRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.CheckVerdictRecord
	for _, v := range s.verdicts {
		if v.RequirementSetID == requirementSetID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CheckKey < out[j].CheckKey })
	return out, nil
}

func (s *WorkflowV2Store) ListCheckVerdictsByPatchsets(_ context.Context, patchsetIDs []string) (map[string][]storage.CheckVerdictSummaryRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wanted := map[string]bool{}
	for _, id := range patchsetIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			wanted[id] = true
		}
	}
	out := map[string][]storage.CheckVerdictSummaryRow{}
	for _, subj := range s.subjects {
		if subj.SubjectKind != "patchset" || !wanted[subj.PatchsetID] || subj.ActiveRequirementSetID == "" {
			continue
		}
		for _, req := range s.reqsBySet[subj.ActiveRequirementSetID] {
			v, ok := s.verdicts[verdictKey(subj.ActiveRequirementSetID, req.CheckKey)]
			status := "pending"
			evKind := ""
			if req.Applicability == "not_applicable" {
				status = "not_applicable"
			} else if ok {
				status = v.Status
				if v.OverrideEvidenceID != "" {
					status = "overridden"
					evKind = "administrative_override"
				} else if ev, eok := s.evidence[v.ActiveEvidenceID]; eok {
					evKind = ev.EvidenceKind
				}
			}
			out[subj.PatchsetID] = append(out[subj.PatchsetID], storage.CheckVerdictSummaryRow{
				PatchsetID:    subj.PatchsetID,
				CheckKey:      req.CheckKey,
				Status:        status,
				Required:      req.Required,
				Applicability: req.Applicability,
				EvidenceKind:  evKind,
			})
		}
	}
	return out, nil
}

func (s *WorkflowV2Store) EvaluateSubjectReadiness(_ context.Context, subjectID string, expectedGeneration int, expectedPolicyCommit string) (bool, []string, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subj, ok := s.subjects[subjectID]
	if !ok {
		return false, nil, nil, storage.ErrNotFound
	}
	if subj.Status != "active" || subj.ActiveGeneration != expectedGeneration || subj.ActiveRequirementSetID == "" {
		return false, nil, nil, storage.ErrPolicyStale
	}
	set, ok := s.reqSets[subj.ActiveRequirementSetID]
	if !ok {
		return false, nil, nil, storage.ErrPolicyStale
	}
	if expectedPolicyCommit != "" && set.PolicyCommitID != expectedPolicyCommit {
		return false, nil, nil, storage.ErrPolicyStale
	}
	if set.EvaluationStatus != "ok" {
		return false, []string{"config_error"}, nil, nil
	}
	var failing, pending []string
	reqs := append([]storage.CheckRequirementRecord(nil), s.reqsBySet[set.ID]...)
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].CheckKey < reqs[j].CheckKey })
	for _, req := range reqs {
		if !req.Required || req.Applicability == "not_applicable" {
			continue
		}
		v := s.verdicts[verdictKey(set.ID, req.CheckKey)]
		switch v.Status {
		case "passed", "overridden":
		case "failed", "errored", "canceled", "skipped":
			failing = append(failing, req.CheckKey)
		default:
			pending = append(pending, req.CheckKey)
		}
	}
	return len(failing) == 0 && len(pending) == 0, failing, pending, nil
}

func (s *WorkflowV2Store) AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetSecretAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetSecretAllowance{}, false, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	cs := s.b.changesets[changesetID]
	if cs == nil || !changesetHasPatchsetID(cs, patchsetID) {
		return storage.PatchsetSecretAllowance{}, false, storage.ErrNotFound
	}
	key := patchsetRequirementKey(changesetID, patchsetID)
	if existing, ok := s.b.patchsetSecretAllowance[key]; ok {
		return existing, false, nil
	}
	allowance := storage.PatchsetSecretAllowance{
		ChangesetID:        changesetID,
		PatchsetID:         patchsetID,
		AllowedBySubjectID: allowedBySubjectID,
		CreatedAt:          time.Now().UTC(),
		Attribution:        s.b.resolveAttributionLocked(ctx, allowedBySubjectID),
	}
	s.b.patchsetSecretAllowance[key] = allowance
	return allowance, true, nil
}

func (s *WorkflowV2Store) GetPatchsetSecretAllowance(_ context.Context, changesetID, patchsetID string) (storage.PatchsetSecretAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetSecretAllowance{}, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	allowance, ok := s.b.patchsetSecretAllowance[patchsetRequirementKey(changesetID, patchsetID)]
	if !ok {
		return storage.PatchsetSecretAllowance{}, storage.ErrNotFound
	}
	return allowance, nil
}

func (s *WorkflowV2Store) ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetCIAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetCIAllowance{}, false, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	cs := s.b.changesets[changesetID]
	if cs == nil || !changesetHasPatchsetID(cs, patchsetID) {
		return storage.PatchsetCIAllowance{}, false, storage.ErrNotFound
	}
	key := patchsetRequirementKey(changesetID, patchsetID)
	if existing, ok := s.b.patchsetCIAllowance[key]; ok {
		return existing, false, nil
	}
	allowance := storage.PatchsetCIAllowance{
		ChangesetID:        changesetID,
		PatchsetID:         patchsetID,
		AllowedBySubjectID: allowedBySubjectID,
		CreatedAt:          time.Now().UTC(),
		Attribution:        s.b.resolveAttributionLocked(ctx, allowedBySubjectID),
	}
	s.b.patchsetCIAllowance[key] = allowance
	return allowance, true, nil
}

func (s *WorkflowV2Store) GetPatchsetCIAllowance(_ context.Context, changesetID, patchsetID string) (storage.PatchsetCIAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetCIAllowance{}, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	allowance, ok := s.b.patchsetCIAllowance[patchsetRequirementKey(changesetID, patchsetID)]
	if !ok {
		return storage.PatchsetCIAllowance{}, storage.ErrNotFound
	}
	return allowance, nil
}
