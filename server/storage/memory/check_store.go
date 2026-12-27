package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *CheckStore) CreateCheckRun(ctx context.Context, in storage.CheckRunInput) (*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID := strings.TrimSpace(in.ChangesetID)
	patchsetID := strings.TrimSpace(in.PatchsetID)
	checkName := strings.TrimSpace(in.CheckName)
	status, err := model.NormalizeCheckRunStatus(in.Status)
	if err != nil {
		return nil, err
	}
	if changesetID == "" || patchsetID == "" || checkName == "" {
		return nil, storage.ErrInvalid
	}
	cs := s.b.changesets[changesetID]
	if cs == nil || !changesetHasPatchsetID(cs, patchsetID) {
		return nil, storage.ErrNotFound
	}
	attempt := int32(1)
	for _, existing := range s.b.checkRuns {
		if existing.PatchsetId != patchsetID || existing.CheckName != checkName || existing.IsPreview != in.IsPreview {
			continue
		}
		if s.b.checkRunSupersededBy[existing.Id] != "" {
			continue
		}
		if existing.Attempt >= attempt {
			attempt = existing.Attempt + 1
		}
	}
	id, err := objectid.RandomID("run")
	if err != nil {
		return nil, err
	}
	provenance := strings.ToLower(strings.TrimSpace(in.Provenance))
	if provenance != "ci" {
		provenance = "self"
	}
	if strings.TrimSpace(in.AutomationRunID) != "" && strings.TrimSpace(in.DaemonID) == "" {
		provenance = "automation"
	}
	now := nowRFC()
	run := &corev1.CheckRun{
		Id:              id,
		ChangesetId:     changesetID,
		PatchsetId:      patchsetID,
		CheckName:       checkName,
		DaemonId:        strings.TrimSpace(in.DaemonID),
		Provenance:      provenance,
		Attempt:         attempt,
		Status:          status,
		Summary:         "",
		CreatedAt:       now,
		AutomationRunId: strings.TrimSpace(in.AutomationRunID),
		IsPreview:       in.IsPreview,
	}
	if status == "running" || model.IsTerminalCheckRunStatus(status) {
		run.StartedAt = now
	}
	if model.IsTerminalCheckRunStatus(status) {
		run.FinishedAt = now
		run.DurationMs = 0
	}
	s.b.checkRuns[id] = run
	for _, existing := range s.b.checkRuns {
		if existing.Id == id || existing.PatchsetId != patchsetID || existing.CheckName != checkName || existing.IsPreview != in.IsPreview {
			continue
		}
		if s.b.checkRunSupersededBy[existing.Id] == "" {
			s.b.checkRunSupersededBy[existing.Id] = id
			delete(s.b.checkRunClaims, existing.Id)
		}
	}
	return cloneCheckRun(run), nil
}

func (s *CheckStore) GetCheckRun(ctx context.Context, runID string) (*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	run := s.b.checkRuns[strings.TrimSpace(runID)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	return cloneCheckRun(run), nil
}

func (s *CheckStore) ListCheckRuns(ctx context.Context, changesetID, patchsetID string) ([]*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" && patchsetID == "" {
		return nil, storage.ErrInvalid
	}
	var out []*corev1.CheckRun
	for _, run := range s.b.checkRuns {
		if s.b.checkRunSupersededBy[run.Id] != "" {
			continue
		}
		if changesetID != "" && run.ChangesetId != changesetID {
			continue
		}
		if patchsetID != "" && run.PatchsetId != patchsetID {
			continue
		}
		out = append(out, cloneCheckRun(run))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PatchsetId != out[j].PatchsetId {
			return out[i].PatchsetId < out[j].PatchsetId
		}
		if out[i].CheckName != out[j].CheckName {
			return out[i].CheckName < out[j].CheckName
		}
		return out[i].Attempt < out[j].Attempt
	})
	return out, nil
}

func (s *CheckStore) ListCheckRunStatusesByPatchsets(_ context.Context, patchsetIDs []string) (map[string][]storage.CheckRunStatusRow, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := make(map[string]struct{}, len(patchsetIDs))
	for _, raw := range patchsetIDs {
		if id := strings.TrimSpace(raw); id != "" {
			wanted[id] = struct{}{}
		}
	}
	out := make(map[string][]storage.CheckRunStatusRow, len(wanted))
	if len(wanted) == 0 {
		return out, nil
	}
	var matched []*corev1.CheckRun
	for _, run := range s.b.checkRuns {
		if s.b.checkRunSupersededBy[run.Id] != "" || run.IsPreview {
			continue
		}
		if _, ok := wanted[run.PatchsetId]; !ok {
			continue
		}
		matched = append(matched, run)
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].PatchsetId != matched[j].PatchsetId {
			return matched[i].PatchsetId < matched[j].PatchsetId
		}
		if matched[i].CheckName != matched[j].CheckName {
			return matched[i].CheckName < matched[j].CheckName
		}
		return matched[i].Attempt < matched[j].Attempt
	})
	for _, run := range matched {
		out[run.PatchsetId] = append(out[run.PatchsetId], storage.CheckRunStatusRow{
			PatchsetID: run.PatchsetId,
			CheckName:  run.CheckName,
			Status:     run.Status,
			Provenance: run.Provenance,
		})
	}
	return out, nil
}

func (s *CheckStore) ListRunsByDaemonStatus(ctx context.Context, daemonID, status string) ([]*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	daemonID = strings.TrimSpace(daemonID)
	status, err := model.NormalizeCheckRunStatus(status)
	if err != nil {
		return nil, err
	}
	if daemonID == "" {
		return nil, storage.ErrInvalid
	}
	var out []*corev1.CheckRun
	for _, run := range s.b.checkRuns {
		if s.b.checkRunSupersededBy[run.Id] != "" {
			continue
		}
		if run.DaemonId != daemonID || run.Status != status {
			continue
		}
		out = append(out, cloneCheckRun(run))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].Id < out[j].Id
	})
	return out, nil
}

func (s *CheckStore) ListDaemonCheckRunsSince(ctx context.Context, daemonIDs []string, since time.Time, limit int) ([]*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	wanted := make(map[string]struct{}, len(daemonIDs))
	for _, raw := range daemonIDs {
		if id := strings.TrimSpace(raw); id != "" {
			wanted[id] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 20000 {
		limit = 5000
	}
	sinceUTC := since.UTC()
	nowUTC := time.Now().UTC()
	activeCutoff := nowUTC.Add(-2 * time.Hour)
	var out []*corev1.CheckRun
	for _, run := range s.b.checkRuns {
		if _, ok := wanted[run.DaemonId]; !ok {
			continue
		}
		active := run.Status == "queued" || run.Status == "running"
		if active {
			if s.b.checkRunSupersededBy[run.Id] != "" {
				continue
			}
			claim, claimed := s.b.checkRunClaims[run.Id]
			liveLease := claimed && claim.expires.After(nowUTC)
			if !liveLease {
				if ts, err := time.Parse(time.RFC3339Nano, run.CreatedAt); err == nil && ts.UTC().Before(activeCutoff) {
					continue
				}
			}
		} else {
			if ts, err := time.Parse(time.RFC3339Nano, run.CreatedAt); err == nil && ts.UTC().Before(sinceUTC) {
				continue
			}
		}
		out = append(out, cloneCheckRun(run))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].Id > out[j].Id
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *CheckStore) CancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	currentPatchsetID = strings.TrimSpace(currentPatchsetID)
	if changesetID == "" {
		return nil, storage.ErrInvalid
	}
	cs := s.b.changesets[changesetID]
	if cs == nil || (currentPatchsetID != "" && !changesetHasPatchsetID(cs, currentPatchsetID)) {
		return nil, storage.ErrNotFound
	}
	now := nowRFC()
	summary := "superseded by newer patchset"
	if currentPatchsetID == "" {
		summary = "changeset abandoned"
	}
	var out []*corev1.CheckRun
	for _, run := range s.b.checkRuns {
		if run.ChangesetId != changesetID || (currentPatchsetID != "" && run.PatchsetId == currentPatchsetID) {
			continue
		}
		if s.b.checkRunSupersededBy[run.Id] != "" {
			continue
		}
		if run.Status != "queued" && run.Status != "running" {
			continue
		}
		run.Status = "canceled"
		if run.StartedAt == "" {
			run.StartedAt = now
		}
		run.FinishedAt = now
		run.DurationMs = memoryCheckRunDurationMS(run.StartedAt, now)
		run.ExitCode = -1
		run.Summary = summary
		delete(s.b.checkRunClaims, run.Id)
		out = append(out, cloneCheckRun(run))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].Id < out[j].Id
	})
	return out, nil
}

func (s *CheckStore) UpdateCheckRunStatus(ctx context.Context, runID, status string, exitCode int32, summary string) (*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	status, err := model.NormalizeCheckRunStatus(status)
	if err != nil {
		return nil, err
	}
	run := s.b.checkRuns[strings.TrimSpace(runID)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	if model.IsTerminalCheckRunStatus(run.Status) {
		return nil, storage.ErrConflict
	}
	if run.Status == "running" && status == "queued" {
		return nil, storage.ErrConflict
	}
	if s.b.checkRunSupersededBy[run.Id] != "" && status != "canceled" {
		return nil, storage.ErrConflict
	}
	now := nowRFC()
	run.Status = status
	if status == "running" && run.StartedAt == "" {
		run.StartedAt = now
	}
	if model.IsTerminalCheckRunStatus(status) {
		if run.StartedAt == "" {
			run.StartedAt = now
		}
		run.FinishedAt = now
		run.DurationMs = memoryCheckRunDurationMS(run.StartedAt, now)
		run.ExitCode = exitCode
		run.Summary = strings.TrimSpace(summary)
	}
	if resultStatus, ok := model.TerminalCheckResultStatus(status); ok && !run.IsPreview {
		key := patchsetRequirementKey(run.ChangesetId, run.PatchsetId)
		if s.b.checkResults[key] == nil {
			s.b.checkResults[key] = map[string]string{}
		}
		s.b.checkResults[key][run.CheckName] = resultStatus
		if cs := s.b.changesets[run.ChangesetId]; cs != nil {
			s.b.clearRequirementBlockLocked(cs, run.PatchsetId)
		}
	}
	return cloneCheckRun(run), nil
}

func (s *CheckStore) SetCheckRunMetrics(ctx context.Context, runID string, metrics *corev1.RunMetrics) error {
	norm := storage.NormalizeRunMetrics(metrics)
	if norm == nil {
		return nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	run := s.b.checkRuns[strings.TrimSpace(runID)]
	if run == nil {
		return storage.ErrNotFound
	}
	run.Metrics = norm
	return nil
}

func (s *CheckStore) AppendCheckRunLog(ctx context.Context, runID string, seq int64, stream, chunk string) (bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	runID = strings.TrimSpace(runID)
	stream = strings.ToLower(strings.TrimSpace(stream))
	if runID == "" || seq <= 0 {
		return false, storage.ErrInvalid
	}
	if stream != "stdout" && stream != "stderr" {
		return false, storage.ErrInvalid
	}
	if s.b.checkRuns[runID] == nil {
		return false, storage.ErrNotFound
	}
	for _, existing := range s.b.checkRunLogs[runID] {
		if existing.Seq == seq {
			return false, nil
		}
	}
	log := &corev1.CheckRunLog{
		RunId:     runID,
		Seq:       seq,
		Stream:    stream,
		Chunk:     chunk,
		CreatedAt: nowRFC(),
	}
	s.b.checkRunLogs[runID] = append(s.b.checkRunLogs[runID], log)
	return true, nil
}

func (s *CheckStore) ListCheckRunLogs(ctx context.Context, runID string, afterSeq int64) ([]*corev1.CheckRunLog, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []*corev1.CheckRunLog
	for _, log := range s.b.checkRunLogs[strings.TrimSpace(runID)] {
		if log.Seq > afterSeq {
			out = append(out, cloneCheckRunLog(log))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

func memoryCheckRunDurationMS(startedAt, finishedAt string) int64 {
	start, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return 0
	}
	finish, err := time.Parse(time.RFC3339Nano, finishedAt)
	if err != nil || finish.Before(start) {
		return 0
	}
	return finish.Sub(start).Milliseconds()
}

func (s *CheckStore) SetCheckRunDetails(ctx context.Context, runID string, details storage.CheckRunDetails) (*corev1.CheckRun, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	run := s.b.checkRuns[strings.TrimSpace(runID)]
	if run == nil {
		return nil, storage.ErrNotFound
	}
	if model.IsTerminalCheckRunStatus(run.Status) {
		return nil, storage.ErrConflict
	}
	data, err := storage.MarshalCheckAnnotations(details.Annotations)
	if err != nil {
		return nil, err
	}
	run.DetailsUrl = details.DetailsURL
	run.Summary = details.Summary
	run.Annotations = storage.CheckAnnotationsProto(data)
	return cloneCheckRun(run), nil
}

func (s *CheckStore) AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetSecretAllowance, bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetSecretAllowance{}, false, storage.ErrInvalid
	}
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

func (s *CheckStore) GetPatchsetSecretAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetSecretAllowance, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetSecretAllowance{}, storage.ErrInvalid
	}
	allowance, ok := s.b.patchsetSecretAllowance[patchsetRequirementKey(changesetID, patchsetID)]
	if !ok {
		return storage.PatchsetSecretAllowance{}, storage.ErrNotFound
	}
	return allowance, nil
}

func (s *CheckStore) ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetCIAllowance, bool, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetCIAllowance{}, false, storage.ErrInvalid
	}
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

func (s *CheckStore) GetPatchsetCIAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetCIAllowance, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetCIAllowance{}, storage.ErrInvalid
	}
	allowance, ok := s.b.patchsetCIAllowance[patchsetRequirementKey(changesetID, patchsetID)]
	if !ok {
		return storage.PatchsetCIAllowance{}, storage.ErrNotFound
	}
	return allowance, nil
}
