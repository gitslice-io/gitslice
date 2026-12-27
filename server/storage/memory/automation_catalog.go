package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func copyDefinitionRecord(rec storage.AutomationDefinitionRecord) storage.AutomationDefinitionRecord {
	out := rec
	out.RunsOn = append([]string(nil), rec.RunsOn...)
	out.Paths = append([]string(nil), rec.Paths...)
	out.Refs = append([]string(nil), rec.Refs...)
	out.Triggers = append([]string(nil), rec.Triggers...)
	if len(rec.Checks) > 0 {
		out.Checks = append([]storage.AutomationDefinitionCheck(nil), rec.Checks...)
	}
	return out
}

func (s *AutomationStore) ReplaceFolderAutomationProjection(ctx context.Context, proj storage.FolderAutomationProjection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := strings.TrimSpace(proj.Account)
	folder := strings.TrimRight(strings.TrimSpace(proj.Folder), "/")
	if account == "" || folder == "" {
		return nil
	}
	if s.definitions == nil {
		s.definitions = map[string]storage.AutomationDefinitionRecord{}
	}
	if s.problems == nil {
		s.problems = map[string]storage.AutomationDefinitionProblem{}
	}
	if s.schedules == nil {
		s.schedules = map[string]storage.AutomationSchedule{}
	}
	if s.webhooks == nil {
		s.webhooks = map[string]storage.InboundWebhook{}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Replace definitions for (account, folder).
	for k, prev := range s.definitions {
		if prev.Account == account && prev.Folder == folder {
			delete(s.definitions, k)
		}
	}
	for _, def := range proj.Definitions {
		id := strings.TrimSpace(def.AutomationID)
		if id == "" {
			continue
		}
		cp := copyDefinitionRecord(def)
		cp.Account = account
		cp.Folder = folder
		cp.AutomationID = id
		if cp.SourceOrigin == "" {
			cp.SourceOrigin = "automations"
		}
		sort.Strings(cp.Triggers)
		sort.Slice(cp.Checks, func(i, j int) bool {
			return cp.Checks[i].CheckName < cp.Checks[j].CheckName
		})
		cp.UpdatedAt = now
		s.definitions[account+"\x00"+id] = cp
	}

	// 2. Replace problems for (account, folder).
	for k, prev := range s.problems {
		if prev.Account == account && prev.Folder == folder {
			delete(s.problems, k)
		}
	}
	for _, prob := range proj.Problems {
		msg := strings.TrimSpace(prob.Message)
		if msg == "" {
			continue
		}
		key := strings.TrimSpace(prob.ProblemKey)
		if key == "" {
			key = storage.AutomationProblemKey(folder, prob.ConfigFile, prob.Name, msg)
		}
		prob.Account = account
		prob.Folder = folder
		prob.ProblemKey = key
		prob.Message = msg
		prob.UpdatedAt = now
		s.problems[account+"\x00"+key] = prob
	}

	// 3. Reconcile schedules without clobbering unchanged next_fire_at / schedule_gen.
	keepSched := map[string]bool{}
	for _, sc := range proj.Schedules {
		id := strings.TrimSpace(sc.AutomationID)
		if id == "" {
			continue
		}
		key := account + "\x00" + id
		keepSched[key] = true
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
		if prev.Account == account && prev.Folder == folder && !keepSched[k] {
			delete(s.schedules, k)
		}
	}

	// 4. Reconcile inbound webhooks.
	keepWH := map[string]bool{}
	for _, wh := range proj.Webhooks {
		id := strings.TrimSpace(wh.AutomationID)
		if id == "" {
			continue
		}
		key := account + "\x00" + id
		keepWH[key] = true
		wh.Account = account
		wh.Folder = folder
		wh.AutomationID = id
		wh.UpdatedAt = now
		s.webhooks[key] = wh
	}
	for k, prev := range s.webhooks {
		if prev.Account == account && prev.Folder == folder && !keepWH[k] {
			delete(s.webhooks, k)
		}
	}
	return nil
}

func folderMatchesPrefix(folder, prefix string) bool {
	folder = strings.TrimRight(strings.TrimSpace(folder), "/")
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return true
	}
	return folder == prefix || strings.HasPrefix(folder, prefix+"/")
}

func (s *AutomationStore) ListAutomationDefinitions(_ context.Context, filter storage.AutomationDefinitionFilter) ([]storage.AutomationDefinitionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return nil, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	folder := strings.TrimRight(strings.TrimSpace(filter.Folder), "/")
	prefix := strings.TrimRight(strings.TrimSpace(filter.FolderPrefix), "/")
	sliceID := strings.TrimSpace(filter.TargetSliceID)
	sliceHandle := strings.ToLower(strings.TrimSpace(filter.TargetSliceHandle))
	trigger := strings.TrimSpace(filter.Trigger)
	query := strings.ToLower(strings.TrimSpace(filter.Query))
	after := strings.TrimSpace(filter.AfterAutomationID)

	var out []storage.AutomationDefinitionRecord
	for _, rec := range s.definitions {
		if rec.Account != account {
			continue
		}
		if !filter.IncludeDisabled && !rec.Enabled {
			continue
		}
		if folder != "" && rec.Folder != folder {
			continue
		}
		if prefix != "" && !folderMatchesPrefix(rec.Folder, prefix) {
			continue
		}
		switch {
		case sliceID != "" && sliceHandle != "":
			if rec.TargetSliceID != sliceID && strings.ToLower(rec.TargetSliceHandle) != sliceHandle {
				continue
			}
		case sliceID != "":
			if rec.TargetSliceID != sliceID {
				continue
			}
		case sliceHandle != "":
			if strings.ToLower(rec.TargetSliceHandle) != sliceHandle {
				continue
			}
		}
		if len(filter.TargetSliceIDs) > 0 {
			matchedSlice := false
			for _, id := range filter.TargetSliceIDs {
				if strings.TrimSpace(id) != "" && rec.TargetSliceID == strings.TrimSpace(id) {
					matchedSlice = true
					break
				}
			}
			if !matchedSlice {
				continue
			}
		}
		if trigger != "" {
			matched := false
			for _, ev := range rec.Triggers {
				if ev == trigger {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if filter.HasSchedule != nil && rec.HasSchedule != *filter.HasSchedule {
			continue
		}
		if filter.HasManual != nil && rec.HasManual != *filter.HasManual {
			continue
		}
		if filter.IsCheck != nil && rec.IsCheckProducer != *filter.IsCheck {
			continue
		}
		if query != "" {
			if !strings.Contains(strings.ToLower(rec.AutomationID), query) &&
				!strings.Contains(strings.ToLower(rec.DisplayName), query) &&
				!strings.Contains(strings.ToLower(rec.Description), query) &&
				!strings.Contains(strings.ToLower(rec.Folder), query) {
				continue
			}
		}
		if after != "" && rec.AutomationID <= after {
			continue
		}
		cp := copyDefinitionRecord(rec)
		if sc, ok := s.schedules[account+"\x00"+rec.AutomationID]; ok {
			cp.NextFireAt = sc.NextFireAt
			cp.LastFiredAt = sc.LastFiredAt
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AutomationID < out[j].AutomationID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *AutomationStore) ListAutomationDefinitionProblems(_ context.Context, account, folder, folderPrefix string) ([]storage.AutomationDefinitionProblem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, nil
	}
	folder = strings.TrimRight(strings.TrimSpace(folder), "/")
	folderPrefix = strings.TrimRight(strings.TrimSpace(folderPrefix), "/")
	var out []storage.AutomationDefinitionProblem
	for _, p := range s.problems {
		if p.Account != account {
			continue
		}
		if folder != "" && p.Folder != folder {
			continue
		}
		if folderPrefix != "" && !folderMatchesPrefix(p.Folder, folderPrefix) {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Folder != out[j].Folder {
			return out[i].Folder < out[j].Folder
		}
		if out[i].ConfigFile != out[j].ConfigFile {
			return out[i].ConfigFile < out[j].ConfigFile
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ProblemKey < out[j].ProblemKey
	})
	return out, nil
}

func (s *AutomationStore) LatestAutomationRunSummaries(_ context.Context, account string, automationIDs []string) (map[string]storage.AutomationRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account = strings.TrimSpace(account)
	if account == "" || len(automationIDs) == 0 {
		return nil, nil
	}
	want := make(map[string]struct{}, len(automationIDs))
	for _, id := range automationIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	best := make(map[string]storage.AutomationRunSummary, len(want))
	for _, run := range s.runs {
		if run.Account != account || run.ParentRunID != "" {
			continue
		}
		if _, ok := want[run.AutomationID]; !ok {
			continue
		}
		cur, exists := best[run.AutomationID]
		if !exists || run.CreatedAt.After(cur.CreatedAt) || (run.CreatedAt.Equal(cur.CreatedAt) && run.ID > cur.ID) {
			best[run.AutomationID] = storage.AutomationRunSummary{
				ID:              run.ID,
				Account:         run.Account,
				AutomationID:    run.AutomationID,
				Folder:          run.Folder,
				Action:          run.Action,
				EventKind:       run.EventKind,
				Status:          run.Status,
				ChangesetID:     run.ChangesetID,
				CommitID:        run.CommitID,
				TriggeredBy:     run.TriggeredBy,
				TriggeredByKind: run.TriggeredByKind,
				Error:           run.Error,
				CreatedAt:       run.CreatedAt,
				StartedAt:       run.StartedAt,
				FinishedAt:      run.FinishedAt,
				IsPreview:       run.IsPreview,
			}
		}
	}
	return best, nil
}
