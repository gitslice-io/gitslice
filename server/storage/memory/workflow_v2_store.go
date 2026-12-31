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
