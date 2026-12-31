package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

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
