package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxExternalCheckLogBytes = 4 << 20

// CheckService implements gitslice.core.v1.CheckService (all 6 RPCs):
// check verdicts, immutable evidence logs, external/override reporting,
// local CI attestation approval, and patchset CI/secrets trust authorization.
type CheckService struct {
	Auth          storage.AuthStore
	Changesets    storage.ChangesetStore
	Slices        storage.SliceStore
	Repository    storage.RepositoryStore
	Workflows     storage.WorkflowV2Store
	Notifications storage.NotificationStore
	Runners       storage.RunnerStore
	Objects       ObjectStore
	Engine        *WorkflowEngine
	watch         *notification.WatchHub
}

var _ corev1.CheckServiceServer = (*CheckService)(nil)

func checkEvidenceLogObjectKey(evidenceID string) string {
	return "check-evidence-logs/" + strings.TrimSpace(evidenceID)
}

func (s *CheckService) ready() error {
	if s == nil || s.Workflows == nil {
		return status.Error(codes.Unavailable, "check service is not configured")
	}
	return nil
}

func (s *CheckService) authorizedChangeset(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, *corev1.Slice, error) {
	if s.Changesets == nil || s.Slices == nil {
		return nil, nil, status.Error(codes.Unavailable, "changeset store is unavailable")
	}
	cs, err := s.Changesets.Get(ctx, strings.TrimSpace(changesetID))
	if err != nil {
		return nil, nil, grpcError(err)
	}
	slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if errors.Is(err, storage.ErrNotFound) && action == authz.ActionRead {
		slice, err = s.Slices.ResolveRetired(ctx, cs.GetAuthoringSlice())
	}
	if err != nil {
		return nil, nil, grpcError(err)
	}
	if err := authorize(ctx, s.Auth, subjectID, slice, action); err != nil {
		return nil, nil, err
	}
	return cs, slice, nil
}

// ListChecks returns the snapshotted CheckRequirementSet and current CheckVerdicts
// for a changeset patchset or ValidationSubject.
func (s *CheckService) ListChecks(ctx context.Context, req *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID := optionalSubject(ctx)
	var (
		subj  storage.ValidationSubjectRecord
		slice *corev1.Slice
		err   error
	)
	if sid := strings.TrimSpace(req.GetSubjectId()); sid != "" {
		subj, err = s.Workflows.GetValidationSubject(ctx, sid)
		if err != nil {
			return nil, grpcError(err)
		}
		if subj.ChangesetID != "" {
			_, slice, err = s.authorizedChangeset(ctx, subjectID, subj.ChangesetID, authz.ActionRead)
			if err != nil {
				return nil, err
			}
		} else if err := authorizeAccount(ctx, s.Auth, subjectID, subj.AccountID, authz.ActionRead); err != nil {
			return nil, err
		}
	} else {
		csID := strings.TrimSpace(req.GetChangesetId())
		if csID == "" {
			return nil, status.Error(codes.InvalidArgument, "changeset_id or subject_id is required")
		}
		var cs *corev1.Changeset
		cs, slice, err = s.authorizedChangeset(ctx, subjectID, csID, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		psID := strings.TrimSpace(req.GetPatchsetId())
		if psID == "" {
			psID = cs.GetCurrentPatchsetId()
		}
		subj, err = s.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), psID)
		if errors.Is(err, storage.ErrNotFound) {
			return &corev1.ListChecksResponse{
				SubjectKind:      "patchset",
				EvaluationStatus: "ok",
			}, nil
		}
		if err != nil {
			return nil, grpcError(err)
		}
	}

	canOverride := false
	canApproveCI := false
	canAllowSecrets := false
	if subjectID != "" && s.Auth != nil {
		if ok, _ := canAuthorizeAccount(ctx, s.Auth, subjectID, subj.AccountID, authz.ActionAdmin); ok {
			canOverride = true
			canApproveCI = true
			canAllowSecrets = true
		} else if slice != nil && authz.New(s.Auth).AuthorizeAllowArchived(ctx, subjectID, slice, authz.ActionUseSecrets) == nil {
			canApproveCI = true
			canAllowSecrets = true
		}
	}

	out := &corev1.ListChecksResponse{
		SubjectId:       subj.ID,
		SubjectKind:     subj.SubjectKind,
		CanApproveCi:    canApproveCI,
		CanAllowSecrets: canAllowSecrets,
		CanOverride:     canOverride,
	}
	if subj.ActiveRequirementSetID == "" {
		out.EvaluationStatus = "ok"
		return out, nil
	}

	reqSet, reqs, err := s.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID)
	if err != nil {
		return nil, grpcError(err)
	}
	verdicts, err := s.Workflows.ListCheckVerdicts(ctx, reqSet.ID)
	if err != nil {
		return nil, grpcError(err)
	}
	verdictByKey := make(map[string]storage.CheckVerdictRecord, len(verdicts))
	for _, v := range verdicts {
		verdictByKey[v.CheckKey] = v
	}

	out.RequirementSetId = reqSet.ID
	out.PolicyCommitId = reqSet.PolicyCommitID
	out.EvaluationGeneration = int64(reqSet.EvaluationGeneration)
	out.EvaluationStatus = reqSet.EvaluationStatus
	out.ErrorMessage = reqSet.ErrorMessage

	for _, r := range reqs {
		var vPtr *storage.CheckVerdictRecord
		var activeEv, overrideEv *storage.CheckEvidenceRecord
		if v, ok := verdictByKey[r.CheckKey]; ok {
			vc := v
			vPtr = &vc
			if v.ActiveEvidenceID != "" {
				if ev, eerr := s.Workflows.GetCheckEvidence(ctx, v.ActiveEvidenceID); eerr == nil {
					activeEv = &ev
				}
			}
			if v.OverrideEvidenceID != "" {
				if ev, eerr := s.Workflows.GetCheckEvidence(ctx, v.OverrideEvidenceID); eerr == nil {
					overrideEv = &ev
				}
			}
		}
		history, _ := s.Workflows.ListCheckEvidence(ctx, subj.ID, r.CheckKey)
		canApproveAttest := canApproveCI && activeEv != nil && activeEv.EvidenceKind == "user_attestation" && r.LocalCI == "review"
		out.Checks = append(out.Checks, checkVerdictToProto(subj, r, vPtr, activeEv, overrideEv, len(history), canOverride, canApproveAttest))
	}
	return out, nil
}

// GetCheckEvidenceLog returns log text attached to a CheckEvidence row.
func (s *CheckService) GetCheckEvidenceLog(ctx context.Context, req *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID := optionalSubject(ctx)
	evID := strings.TrimSpace(req.GetEvidenceId())
	if evID == "" {
		return nil, status.Error(codes.InvalidArgument, "evidence_id is required")
	}
	ev, err := s.Workflows.GetCheckEvidence(ctx, evID)
	if err != nil {
		return nil, grpcError(err)
	}
	subj, err := s.Workflows.GetValidationSubject(ctx, ev.SubjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	if subj.ChangesetID != "" {
		if _, _, err := s.authorizedChangeset(ctx, subjectID, subj.ChangesetID, authz.ActionRead); err != nil {
			return nil, err
		}
	} else if err := authorizeAccount(ctx, s.Auth, subjectID, subj.AccountID, authz.ActionRead); err != nil {
		return nil, err
	}
	if strings.TrimSpace(ev.LogObjectKey) == "" || s.Objects == nil {
		return &corev1.GetCheckEvidenceLogResponse{EvidenceId: ev.ID}, nil
	}
	rc, err := s.Objects.Get(ctx, ev.LogObjectKey, 0, 0)
	if err != nil {
		return nil, grpcError(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxExternalCheckLogBytes+1))
	if err != nil {
		return nil, grpcError(err)
	}
	total := int64(len(data))
	offset := req.GetOffset()
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	sliceData := data[offset:]
	truncated := false
	if lim := int64(req.GetLimitBytes()); lim > 0 && int64(len(sliceData)) > lim {
		sliceData = sliceData[:lim]
		truncated = true
	}
	return &corev1.GetCheckEvidenceLogResponse{
		EvidenceId: ev.ID,
		Content:    string(sliceData),
		TotalBytes: total,
		Truncated:  truncated,
	}, nil
}

// ReportCheck records external_attestation (for external checks) or
// administrative_override (account admins only, preserving failed underlying evidence).
func (s *CheckService) ReportCheck(ctx context.Context, req *corev1.ReportExternalCheckRequest) (*corev1.CheckVerdict, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	csID := strings.TrimSpace(req.GetChangesetId())
	checkKey := strings.TrimSpace(req.GetCheckKey())
	if csID == "" || checkKey == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id and check_key are required")
	}
	action := authz.ActionWrite
	if req.GetAdminOverride() {
		action = authz.ActionAdmin
	}
	cs, slice, err := s.authorizedChangeset(ctx, subjectID, csID, action)
	if err != nil {
		return nil, err
	}
	account := slice.GetRef().GetAccount()
	if req.GetAdminOverride() {
		if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
			return nil, status.Error(codes.PermissionDenied, "administrative check override requires account owner/admin")
		}
	}

	psID := strings.TrimSpace(req.GetPatchsetId())
	if psID == "" {
		psID = cs.GetCurrentPatchsetId()
	}
	subj, err := s.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), psID)
	if errors.Is(err, storage.ErrNotFound) {
		newSubjID, _ := objectid.RandomID("vsub")
		subj, err = s.Workflows.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
			ID:          newSubjID,
			AccountID:   account,
			SliceID:     slice.GetId(),
			SubjectKind: "patchset",
			SubjectKey:  cs.GetId() + ":" + psID,
			ChangesetID: cs.GetId(),
			PatchsetID:  psID,
			Status:      "active",
		})
	}
	if err != nil {
		return nil, grpcError(err)
	}
	reqSetID := subj.ActiveRequirementSetID
	var matchedReq storage.CheckRequirementRecord
	if reqSetID != "" {
		_, reqs, rerr := s.Workflows.GetRequirementSet(ctx, reqSetID)
		if rerr == nil {
			for _, r := range reqs {
				if r.CheckKey == checkKey {
					matchedReq = r
					break
				}
			}
		}
	} else {
		// Create minimal external requirement set if none exists yet.
		reqSetID, _ = objectid.RandomID("rset")
		matchedReq = storage.CheckRequirementRecord{
			RequirementSetID: reqSetID,
			CheckKey:         checkKey,
			ProducerMode:     "external",
			Applicability:    "applicable",
		}
		if cerr := s.Workflows.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
			ID:                   reqSetID,
			SubjectID:            subj.ID,
			PolicyCommitID:       cs.GetBaseCommitId(),
			PolicyDigest:         "external",
			EvaluationGeneration: subj.ActiveGeneration + 1,
			EvaluationStatus:     "ok",
		}, []storage.CheckRequirementRecord{matchedReq}); cerr != nil {
			return nil, grpcError(cerr)
		}
	}

	// Single authorized producer guard: external callers cannot spoof platform-owned checks without admin_override!
	if !req.GetAdminOverride() && matchedReq.ProducerMode != "" && matchedReq.ProducerMode != "external" {
		return nil, status.Errorf(codes.PermissionDenied, "check %q is owned by workflow %s (%s); external attestation is forbidden", checkKey, matchedReq.ProducerWorkflowID, matchedReq.ProducerMode)
	}

	reportedStatus := strings.ToLower(strings.TrimSpace(req.GetStatus()))
	if req.GetAdminOverride() {
		reportedStatus = "passed"
	}
	switch reportedStatus {
	case "running", "passed", "failed", "skipped":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "invalid check status %q", reportedStatus)
	}

	evID, _ := objectid.RandomID("cev")
	logKey := ""
	if logText := req.GetLog(); logText != "" && s.Objects != nil {
		if len(logText) > maxExternalCheckLogBytes {
			return nil, status.Error(codes.InvalidArgument, "check log exceeds 4 MiB limit")
		}
		logKey = checkEvidenceLogObjectKey(evID)
		_ = s.Objects.Put(ctx, logKey, bytes.NewReader([]byte(logText)))
	}
	annsJSON := ""
	if len(req.GetAnnotations()) > 0 {
		if raw, merr := json.Marshal(req.GetAnnotations()); merr == nil {
			annsJSON = string(raw)
		}
	}
	evKind := "external_attestation"
	if req.GetAdminOverride() {
		evKind = "administrative_override"
	}
	ev := storage.CheckEvidenceRecord{
		ID:               evID,
		SubjectID:        subj.ID,
		RequirementSetID: reqSetID,
		CheckKey:         checkKey,
		EvidenceKind:     evKind,
		ReportedStatus:   reportedStatus,
		Summary:          strings.TrimSpace(req.GetSummary()),
		DetailsURL:       strings.TrimSpace(req.GetDetailsUrl()),
		AnnotationsJSON:  annsJSON,
		LogObjectKey:     logKey,
		ActorSubjectID:   subjectID,
		OverrideReason:   strings.TrimSpace(req.GetOverrideReason()),
		CreatedAt:        time.Now().UTC(),
	}
	verdict, err := s.Workflows.RecordCheckEvidenceAndVerdict(ctx, ev, req.GetAdminOverride())
	if err != nil {
		return nil, grpcError(err)
	}
	if s.watch != nil {
		s.watch.NotifyChangeset(ctx, cs.GetId(), "check.updated")
	}
	if req.GetAdminOverride() {
		var activeEv *storage.CheckEvidenceRecord
		if verdict.ActiveEvidenceID != "" {
			if got, gerr := s.Workflows.GetCheckEvidence(ctx, verdict.ActiveEvidenceID); gerr == nil {
				activeEv = &got
			}
		}
		hist, _ := s.Workflows.ListCheckEvidence(ctx, subj.ID, checkKey)
		return checkVerdictToProto(subj, matchedReq, &verdict, activeEv, &ev, len(hist), true, false), nil
	}
	return checkVerdictToProto(subj, matchedReq, &verdict, &ev, nil, 1, false, false), nil
}

// ApproveLocalAttestation records explicit independent reviewer acceptance of a
// local gs ci user_attestation when folder policy is local_ci: review (C8).
func (s *CheckService) ApproveLocalAttestation(ctx context.Context, req *corev1.ApproveLocalAttestationRequest) (*corev1.CheckVerdict, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, slice, err := s.authorizedChangeset(ctx, subjectID, req.GetChangesetId(), authz.ActionUseSecrets)
	if err != nil {
		return nil, err
	}
	psID := strings.TrimSpace(req.GetPatchsetId())
	if psID == "" {
		psID = cs.GetCurrentPatchsetId()
	}
	// Reviewer must be independent of the patchset author and their controller.
	if subjectID == cs.GetAuthor() {
		return nil, status.Error(codes.PermissionDenied, "independent reviewer approval required: author cannot approve their own local CI attestation")
	}
	if s.Auth != nil {
		if subjs, serr := s.Auth.SubjectsByIDs(ctx, []string{cs.GetAuthor()}); serr == nil {
			if ctrl := strings.TrimSpace(subjs[cs.GetAuthor()].ControllerSubjectID); ctrl != "" && ctrl == subjectID {
				return nil, status.Error(codes.PermissionDenied, "independent reviewer approval required: agent controller cannot self-approve local CI attestation")
			}
		}
	}
	_ = slice

	subj, err := s.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), psID)
	if err != nil {
		return nil, grpcError(err)
	}
	ev, err := s.Workflows.GetCheckEvidence(ctx, strings.TrimSpace(req.GetEvidenceId()))
	if err != nil {
		return nil, grpcError(err)
	}
	if ev.SubjectID != subj.ID || ev.EvidenceKind != "user_attestation" || ev.ReportedStatus != "passed" {
		return nil, status.Error(codes.FailedPrecondition, "evidence is not a passing local user_attestation for this patchset")
	}
	// Record reviewer approval as an administrative/reviewer attestation preserving the original proof link.
	newID, _ := objectid.RandomID("cev")
	proofSum := sha256.Sum256([]byte(ev.ID + ":" + subjectID))
	approvedEv := storage.CheckEvidenceRecord{
		ID:               newID,
		SubjectID:        subj.ID,
		RequirementSetID: subj.ActiveRequirementSetID,
		CheckKey:         ev.CheckKey,
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "passed",
		Summary:          "Local CI attestation approved by reviewer",
		LocalProofJSON:   ev.LocalProofJSON,
		ActorSubjectID:   subjectID,
		Reason:           "local_attestation_approved:" + hex.EncodeToString(proofSum[:8]),
		CreatedAt:        time.Now().UTC(),
	}
	verdict, err := s.Workflows.RecordCheckEvidenceAndVerdict(ctx, approvedEv, false)
	if err != nil {
		return nil, grpcError(err)
	}
	if s.watch != nil {
		s.watch.NotifyChangeset(ctx, cs.GetId(), "check.updated")
	}
	var matchedReq storage.CheckRequirementRecord
	if _, reqs, rerr := s.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID); rerr == nil {
		for _, r := range reqs {
			if r.CheckKey == ev.CheckKey {
				matchedReq = r
				break
			}
		}
	}
	return checkVerdictToProto(subj, matchedReq, &verdict, &approvedEv, nil, 2, false, false), nil
}

// AllowPatchsetSecrets authorizes folder/account secrets for CI workflows on a
// patchset and re-evaluates/retriggers waiting workflows.
func (s *CheckService) AllowPatchsetSecrets(ctx context.Context, req *corev1.AllowPatchsetSecretsRequest) (*corev1.AllowPatchsetSecretsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, slice, err := s.authorizedChangeset(ctx, subjectID, req.GetChangesetId(), authz.ActionUseSecrets)
	if err != nil {
		return nil, err
	}
	psID := strings.TrimSpace(req.GetPatchsetId())
	if psID == "" {
		psID = cs.GetCurrentPatchsetId()
	}
	var ps *corev1.Patchset
	for _, candidate := range cs.GetPatchsets() {
		if candidate != nil && candidate.GetId() == psID {
			ps = candidate
			break
		}
	}
	if ps != nil && s.Repository != nil {
		if head, herr := targetRefHeadCommitID(ctx, s.Repository, cs); herr == nil && head != "" {
			if touched, serr := patchsetTouchedSensitiveCIPathAt(ctx, s.Repository, head, ps); serr == nil && touched != "" {
				if err := authorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
					return nil, status.Errorf(codes.PermissionDenied, "patchset touches sensitive CI path %s; account admin required to allow secrets", touched)
				}
			}
		}
	}

	ctx, capturedAttr := withCapturedAttribution(ctx, s.Auth, subjectID)
	allowance, created, err := s.Workflows.AllowPatchsetSecrets(ctx, cs.GetId(), psID, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	// Allowing secrets on a public-slice external contributor patchset implicitly authorizes CI too.
	_, _, _ = s.Workflows.ApprovePatchsetCI(ctx, cs.GetId(), psID, subjectID)

	var retriggeredIDs []string
	if created && s.Engine != nil && ps != nil {
		// Re-run any existing workflows that ran secretless on this patchset, and evaluate pending checks.
		existingRuns, _, _ := s.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
			ChangesetID: cs.GetId(),
			PatchsetID:  psID,
			Limit:       50,
		})
		if len(existingRuns) > 0 {
			for _, r := range existingRuns {
				if !r.IsRoot {
					continue
				}
				inv, ierr := s.Workflows.GetInvocation(ctx, r.InvocationID)
				if ierr != nil || inv.TrustLevel == "trusted" {
					continue
				}
				now := time.Now().UTC()
				var execTimeout time.Duration
				if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
					var wf workflowspec.CompiledWorkflow
					if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) == nil {
						execTimeout = workflowRunExecutionTimeout(wf, r.StepKey)
					}
				}
				deadline := queuedRunDeadline(now, execTimeout)
				nextRun := r
				nextRun.ID, _ = objectid.RandomID("wrun")
				nextRun.RootRunID = nextRun.ID
				nextRun.Attempt = r.Attempt + 1
				nextRun.ExecutionEpoch = 1
				nextRun.Phase = "queued"
				nextRun.Conclusion = "none"
				nextRun.Reason = ""
				nextRun.ErrorMessage = ""
				nextRun.AssignedRunnerID = ""
				nextRun.Deadline = &deadline
				nextRun.StartedAt = nil
				nextRun.FinishedAt = nil
				nextRun.CreatedAt = now
				if replaced, rerr := s.Workflows.ReplaceRootRun(ctx, r.InvocationID, r.ID, nextRun, true); rerr == nil {
					if r.Phase != "completed" {
						s.Engine.notifyRunCanceled(ctx, r.AccountID, r.ID, "secrets_allowed")
					}
					_ = s.Engine.DispatchRun(ctx, replaced)
					retriggeredIDs = append(retriggeredIDs, replaced.ID)
				}
			}
		} else {
			evID, _ := objectid.RandomID("wev")
			wfEv := storage.WorkflowEventRecord{
				ID:             evID,
				AccountID:      slice.GetRef().GetAccount(),
				Kind:           storage.EventChangesetUpdated,
				RootEventID:    evID,
				TrustLevel:     "trusted",
				ActorSubjectID: subjectID,
				ChangesetID:    cs.GetId(),
				PatchsetID:     ps.GetId(),
				SliceID:        slice.GetId(),
				PayloadJSON:    "{}",
				CreatedAt:      time.Now().UTC(),
			}
			if effID, _, ierr := s.Workflows.IngestDeduplicatedEvent(ctx, wfEv, "", "allow_secrets", "allow_secrets:"+cs.GetId()+":"+ps.GetId(), 24*time.Hour); ierr == nil {
				wfEv.ID = effID
				_ = s.Engine.EvaluateValidationSubject(ctx, cs, slice, ps, wfEv)
				if runs, _, lerr := s.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{ChangesetID: cs.GetId(), PatchsetID: ps.GetId(), Limit: 50}); lerr == nil {
					for _, r := range runs {
						retriggeredIDs = append(retriggeredIDs, r.ID)
					}
				}
			}
		}
	}
	if s.watch != nil {
		s.watch.NotifyChangeset(ctx, cs.GetId(), "changeset.updated")
	}
	attrProto := allowance.Attribution.ToProto()
	if attrProto == nil {
		attrProto = capturedAttr.ToProto()
	}
	_ = enrichActorAttributions(ctx, s.Auth, s.Runners, attrProto)
	return &corev1.AllowPatchsetSecretsResponse{
		ChangesetId:        cs.GetId(),
		PatchsetId:         psID,
		AllowedBySubjectId: allowance.AllowedBySubjectID,
		AllowedAt:          formatTime(allowance.CreatedAt),
		RetriggeredRunIds:  retriggeredIDs,
		Attribution:        attrProto,
	}, nil
}

// ApprovePatchsetCI authorizes secretless CI workflows for an external contributor's
// patchset on a public slice and queues applicable workflows immediately.
func (s *CheckService) ApprovePatchsetCI(ctx context.Context, req *corev1.ApprovePatchsetCIRequest) (*corev1.ApprovePatchsetCIResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, slice, err := s.authorizedChangeset(ctx, subjectID, req.GetChangesetId(), authz.ActionUseSecrets)
	if err != nil {
		return nil, err
	}
	psID := strings.TrimSpace(req.GetPatchsetId())
	if psID == "" {
		psID = cs.GetCurrentPatchsetId()
	}
	var ps *corev1.Patchset
	for _, candidate := range cs.GetPatchsets() {
		if candidate != nil && candidate.GetId() == psID {
			ps = candidate
			break
		}
	}
	if ps != nil && s.Repository != nil {
		if head, herr := targetRefHeadCommitID(ctx, s.Repository, cs); herr == nil && head != "" {
			if touched, serr := patchsetTouchedSensitiveCIPathAt(ctx, s.Repository, head, ps); serr == nil && touched != "" {
				if err := authorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
					return nil, status.Errorf(codes.PermissionDenied, "patchset touches sensitive CI path %s; account admin required to approve CI", touched)
				}
			}
		}
	}

	ctx, capturedAttr := withCapturedAttribution(ctx, s.Auth, subjectID)
	allowance, created, err := s.Workflows.ApprovePatchsetCI(ctx, cs.GetId(), psID, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}

	var queuedIDs []string
	if created && s.Engine != nil && ps != nil {
		evID, _ := objectid.RandomID("wev")
		wfEv := storage.WorkflowEventRecord{
			ID:             evID,
			AccountID:      slice.GetRef().GetAccount(),
			Kind:           storage.EventChangesetUpdated,
			RootEventID:    evID,
			TrustLevel:     "secretless",
			ActorSubjectID: subjectID,
			ChangesetID:    cs.GetId(),
			PatchsetID:     ps.GetId(),
			SliceID:        slice.GetId(),
			PayloadJSON:    "{}",
			CreatedAt:      time.Now().UTC(),
		}
		if effID, _, ierr := s.Workflows.IngestDeduplicatedEvent(ctx, wfEv, "", "ci_approve", "ci_approve:"+cs.GetId()+":"+ps.GetId(), 24*time.Hour); ierr == nil {
			wfEv.ID = effID
			_ = s.Engine.EvaluateValidationSubject(ctx, cs, slice, ps, wfEv)
			if runs, _, lerr := s.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{ChangesetID: cs.GetId(), PatchsetID: ps.GetId(), Limit: 50}); lerr == nil {
				for _, r := range runs {
					queuedIDs = append(queuedIDs, r.ID)
				}
			}
		}
	}
	if created && ps != nil && s.Notifications != nil {
		notifyPatchsetCIApproved(ctx, s.Auth, s.Notifications, cs, ps, subjectID)
	}
	if s.watch != nil {
		s.watch.NotifyChangeset(ctx, cs.GetId(), "changeset.updated")
	}
	attrProto := allowance.Attribution.ToProto()
	if attrProto == nil {
		attrProto = capturedAttr.ToProto()
	}
	_ = enrichActorAttributions(ctx, s.Auth, s.Runners, attrProto)
	return &corev1.ApprovePatchsetCIResponse{
		ChangesetId:        cs.GetId(),
		PatchsetId:         psID,
		AllowedBySubjectId: allowance.AllowedBySubjectID,
		AllowedAt:          formatTime(allowance.CreatedAt),
		QueuedRunIds:       queuedIDs,
		Attribution:        attrProto,
		Created:            created,
	}, nil
}
