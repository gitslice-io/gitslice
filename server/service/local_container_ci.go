package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type submitExtraResult struct {
	RequiredChecks []string
	CheckStatuses  map[string]string
}

func applyAdminCheckOverrides(extra *submitExtraResult, overrideChecks []string) {
	if extra == nil || len(overrideChecks) == 0 {
		return
	}
	if extra.CheckStatuses == nil {
		extra.CheckStatuses = map[string]string{}
	}
	for _, name := range overrideChecks {
		if n := strings.TrimSpace(name); n != "" {
			extra.CheckStatuses[n] = storage.CheckStatusPass
		}
	}
}

func (s *ChangesetService) isTrustedLocalCIAuthor(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset) bool {
	if s == nil || s.Auth == nil || slice == nil {
		return false
	}
	authorID := strings.TrimSpace(patchset.GetAuthor())
	if authorID == "" && cs != nil {
		authorID = strings.TrimSpace(cs.GetAuthor())
	}
	if authorID == "" {
		return false
	}
	a := authz.New(s.Auth)
	if ok, err := a.HasExplicitCapability(ctx, authorID, slice, authz.ActionUseSecrets); err == nil && ok {
		return true
	}
	if subjects, err := s.Auth.SubjectsByIDs(ctx, []string{authorID}); err == nil {
		if ctrl := strings.TrimSpace(subjects[authorID].ControllerSubjectID); ctrl != "" && ctrl != authorID {
			if ok, cerr := a.HasExplicitCapability(ctx, ctrl, slice, authz.ActionUseSecrets); cerr == nil && ok {
				return true
			}
		}
	}
	return false
}

// recordLocalAttestations validates gs ci LocalCheckAttestation proofs against
// landed HEAD workflow definitions using workflows.ValidateLocalAttestation (C8)
// and appends CheckEvidence(evidence_kind="user_attestation") WITHOUT ever creating a WorkflowRun.
func (s *ChangesetService) recordLocalAttestations(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, attestations []*corev1.LocalCheckAttestation) {
	if len(attestations) == 0 || s.Workflows == nil || s.Repository == nil || s.ObjectStore == nil || cs == nil || slice == nil || patchset == nil {
		return
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	headCommitID, err := targetRefHeadCommitID(ctx, s.Repository, cs)
	if err != nil || headCommitID == "" {
		return
	}
	headTreeID, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil || headTreeID == "" {
		return
	}
	authorTrusted := s.isTrustedLocalCIAuthor(ctx, cs, slice, patchset)
	touchedPaths, _ := collectPatchsetPaths(ctx, s.Repository, patchset.GetBaseCommitId(), headCommitID, patchset)
	files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}

	// Ensure ValidationSubject exists for this patchset.
	subjID, _ := objectid.RandomID("vsub")
	subj, err := s.Workflows.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
		ID:           subjID,
		AccountID:    account,
		SliceID:      slice.GetId(),
		SubjectKind:  "patchset",
		SubjectKey:   cs.GetId() + ":" + patchset.GetId(),
		ChangesetID:  cs.GetId(),
		PatchsetID:   patchset.GetId(),
		BaseCommitID: patchset.GetBaseCommitId(),
		ResultTreeID: patchset.GetResultTreeId(),
		Status:       "active",
	})
	if err != nil {
		return
	}

	for _, att := range attestations {
		if att == nil || strings.TrimSpace(att.GetCheckKey()) == "" {
			continue
		}
		checkKey := strings.TrimSpace(att.GetCheckKey())
		folder := folderOfWorkflowID(account, checkKey)
		cf, loadErr := workflowspec.LoadFolder(ctx, files, headTreeID, account, folder, workflowspec.ErrNotFound)
		if loadErr != nil || cf == nil {
			continue
		}
		var targetWF workflowspec.CompiledWorkflow
		var targetChk workflowspec.CompiledCheck
		found := false
		for _, wf := range cf.Workflows {
			for _, chk := range wf.Checks {
				if chk.Key == checkKey {
					targetWF = wf
					targetChk = chk
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			continue
		}

		// Compute HEAD Dockerfile hash if workflow builds a Dockerfile.
		headDFHash := ""
		if targetWF.Bash != nil && targetWF.Bash.Container != nil && targetWF.Bash.Container.Build != nil && targetWF.Bash.Container.Build.Dockerfile != "" {
			dfDir := targetWF.Folder
			if ctxDir := strings.TrimSpace(targetWF.Bash.Container.Build.Context); ctxDir != "" && ctxDir != "." {
				dfDir = path.Clean(path.Join(targetWF.Folder, ctxDir))
			}
			dfPath := path.Clean(path.Join(dfDir, targetWF.Bash.Container.Build.Dockerfile))
			if dfBytes, rerr := files.ReadFile(ctx, headTreeID, dfPath); rerr == nil {
				sum := sha256.Sum256(dfBytes)
				headDFHash = "sha256:" + hex.EncodeToString(sum[:])
			}
		}
		headContainerDigest := ""
		if targetWF.Bash != nil && targetWF.Bash.Container != nil {
			raw, _ := json.Marshal(targetWF.Bash.Container)
			sum := sha256.Sum256(raw)
			headContainerDigest = "sha256:" + hex.EncodeToString(sum[:])
		}

		if err := workflows.ValidateLocalAttestation(workflows.LocalAttestationInput{
			AuthorHasSecretAccess:  authorTrusted,
			TouchedPaths:           touchedPaths,
			PatchsetResultTreeID:   patchset.GetResultTreeId(),
			ClaimedResultTreeID:    strings.TrimSpace(att.GetResultTreeId()),
			Runtime:                strings.ToLower(strings.TrimSpace(att.GetRuntime())),
			ClaimedDockerfileHash:  strings.TrimSpace(att.GetDockerfileHash()),
			HeadDockerfileHash:     headDFHash,
			ClaimedContainerDigest: strings.TrimSpace(att.GetContainerSpecDigest()),
			HeadContainerDigest:    headContainerDigest,
			TargetWorkflow:         targetWF,
			TargetCheck:            targetChk,
		}); err != nil {
			continue
		}

		evID, _ := objectid.RandomID("cev")
		logKey := ""
		if att.GetLog() != "" && s.ObjectStore != nil {
			logKey = checkEvidenceLogObjectKey(evID)
			_ = s.ObjectStore.Put(ctx, logKey, bytes.NewReader([]byte(att.GetLog())))
		}
		proofBytes, _ := json.Marshal(map[string]any{
			"runtime":               att.GetRuntime(),
			"dockerfile_hash":       att.GetDockerfileHash(),
			"container_spec_digest": att.GetContainerSpecDigest(),
			"result_tree_id":        att.GetResultTreeId(),
			"exit_code":             att.GetExitCode(),
			"duration_ms":           att.GetDurationMs(),
		})
		reportedStatus := "failed"
		if strings.EqualFold(strings.TrimSpace(att.GetStatus()), "passed") {
			reportedStatus = "passed"
		}
		_, _ = s.Workflows.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
			ID:               evID,
			SubjectID:        subj.ID,
			RequirementSetID: subj.ActiveRequirementSetID,
			CheckKey:         checkKey,
			EvidenceKind:     "user_attestation",
			ReportedStatus:   reportedStatus,
			Summary:          strings.TrimSpace(att.GetSummary()),
			LogObjectKey:     logKey,
			LocalProofJSON:   string(proofBytes),
			ActorSubjectID:   firstNonEmptyString(patchset.GetAuthor(), cs.GetAuthor()),
			CreatedAt:        time.Now().UTC(),
		}, false)
	}
}

// submitExtras enforces .gitslice approvals, path owners, hot-file merge rules,
// and v2 CheckRequirementSet / CheckVerdict / local_ci submit eligibility (C3, C8).
func (s *ChangesetService) submitExtras(ctx context.Context, cs *corev1.Changeset, overrideChecks ...string) (submitExtraResult, error) {
	out := submitExtraResult{CheckStatuses: map[string]string{}}
	if cs == nil {
		return out, nil
	}
	patchset := currentPatchset(cs)
	if patchset == nil {
		return out, nil
	}
	headCommitID, err := s.submitHeadCommitID(ctx, cs)
	if err != nil {
		return out, err
	}
	if err := s.requireGitsliceApproval(ctx, cs, headCommitID); err != nil {
		return out, err
	}
	if err := s.requirePathOwnersApproval(ctx, cs, headCommitID); err != nil {
		return out, err
	}
	if err := s.validateAndAuthorizeSliceManifests(ctx, cs, headCommitID); err != nil {
		return out, err
	}

	overrideSet := map[string]bool{}
	for _, ov := range overrideChecks {
		if n := strings.TrimSpace(ov); n != "" {
			overrideSet[n] = true
			out.CheckStatuses[n] = storage.CheckStatusPass
		}
	}

	// Evaluate v2 ValidationSubject + CheckRequirementSet + CheckVerdicts.
	if s.Workflows != nil {
		subj, err := s.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), patchset.GetId())
		if errors.Is(err, storage.ErrNotFound) && headCommitID != "" {
			if account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount()); account != "" {
				changedPaths := collectPatchsetEditedPaths(patchset)
				if len(changedPaths) == 0 {
					changedPaths = patchset.GetChangedPaths()
				}
				if reqChecks, ferr := s.folderRequiredChecksForPaths(ctx, account, headCommitID, changedPaths); ferr == nil && len(reqChecks) > 0 {
					for _, ck := range reqChecks {
						out.RequiredChecks = append(out.RequiredChecks, ck)
						if overrideSet[ck] {
							continue
						}
						reason := fmt.Sprintf("required check %q has not completed yet", ck)
						s.recordRequirementBlock(ctx, cs, reason)
						return out, storage.NewSubmitBlockedError(storage.SubmitBlockCodeChecksMissing, reason)
					}
				}
			}
		}
		if err == nil && subj.ActiveRequirementSetID != "" {
			reqSet, reqs, rerr := s.Workflows.GetRequirementSet(ctx, subj.ActiveRequirementSetID)
			if rerr != nil {
				return out, rerr
			}
			if reqSet.EvaluationStatus != "ok" && !overrideSet["config_error"] {
				reason := fmt.Sprintf("workflow/check configuration error at policy commit %s: %s", reqSet.PolicyCommitID, reqSet.ErrorMessage)
				s.recordRequirementBlock(ctx, cs, reason)
				return out, storage.NewSubmitBlockedError(storage.SubmitBlockCodeChecksMissing, reason)
			}
			verdicts, verr := s.Workflows.ListCheckVerdicts(ctx, reqSet.ID)
			if verr != nil {
				return out, verr
			}
			vByKey := map[string]storage.CheckVerdictRecord{}
			for _, v := range verdicts {
				vByKey[v.CheckKey] = v
			}

			var approvers []string
			var authorCtrl string
			var firstPendingReason string
			for _, req := range reqs {
				if !req.Required || req.Applicability == "not_applicable" {
					continue
				}
				out.RequiredChecks = append(out.RequiredChecks, req.CheckKey)
				if overrideSet[req.CheckKey] {
					continue
				}
				v, hasVerdict := vByKey[req.CheckKey]
				if !hasVerdict {
					if firstPendingReason == "" {
						firstPendingReason = fmt.Sprintf("required check %q has not completed yet", req.CheckKey)
					}
					continue
				}
				switch v.Status {
				case "overridden", "not_applicable":
					out.CheckStatuses[req.CheckKey] = storage.CheckStatusPass
				case "passed":
					// If active evidence is local user_attestation, enforce local_ci: review|trusted|off!
					if v.ActiveEvidenceID != "" {
						if ev, eerr := s.Workflows.GetCheckEvidence(ctx, v.ActiveEvidenceID); eerr == nil && ev.EvidenceKind == "user_attestation" {
							if approvers == nil && s.Changesets != nil {
								approvers, _ = s.Changesets.ApprovalSubjects(ctx, cs.GetId(), patchset.GetId())
							}
							if authorCtrl == "" && s.Auth != nil {
								if subjs, serr := s.Auth.SubjectsByIDs(ctx, []string{cs.GetAuthor()}); serr == nil {
									authorCtrl = subjs[cs.GetAuthor()].ControllerSubjectID
								}
							}
							if eligErr := workflows.VerifyLocalCISubmitEligibility(workflowspec.LocalCIPolicy(req.LocalCI), cs.GetAuthor(), authorCtrl, approvers); eligErr != nil {
								reason := fmt.Sprintf("required check %q: %v", req.CheckKey, eligErr)
								s.recordRequirementBlock(ctx, cs, reason)
								return out, storage.NewSubmitBlockedError(storage.SubmitBlockCodeApprovalsMissing, reason)
							}
						}
					}
					out.CheckStatuses[req.CheckKey] = storage.CheckStatusPass
				case "pending", "queued", "running":
					if firstPendingReason == "" {
						firstPendingReason = fmt.Sprintf("required check %q status is %s", req.CheckKey, v.Status)
					}
				default:
					reason := fmt.Sprintf("required check %q status is %s", req.CheckKey, v.Status)
					s.recordRequirementBlock(ctx, cs, reason)
					return out, storage.NewSubmitBlockedError(storage.SubmitBlockCodeChecksMissing, reason)
				}
			}
			if firstPendingReason != "" {
				s.recordRequirementBlock(ctx, cs, firstPendingReason)
				return out, storage.NewSubmitBlockedError(storage.SubmitBlockCodeChecksMissing, firstPendingReason)
			}
		} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return out, err
		}
	}

	// Merge-rule required checks (from .gitslice/merge.yaml).
	mergeExtra, err := s.mergeRuleRequiredChecks(ctx, cs, patchset, out.RequiredChecks)
	if err != nil {
		return out, err
	}
	if len(mergeExtra) > 0 {
		seen := map[string]bool{}
		for _, k := range out.RequiredChecks {
			seen[k] = true
		}
		for _, k := range mergeExtra {
			if !seen[k] {
				seen[k] = true
				out.RequiredChecks = append(out.RequiredChecks, k)
			}
		}
		sort.Strings(out.RequiredChecks)
	}
	return out, nil
}

func (s *ChangesetService) checkStaleLocalContainerDockerfileBase(_ context.Context, _ *corev1.Changeset, _ *corev1.Patchset, _, _, _, _ string) error {
	// Stale Dockerfile detection is enforced via semantic EvidenceFingerprint & RequirementSet policy_commit_id in v2.
	return nil
}

func authorizeAndNormalizeOverrideChecks(ctx context.Context, auth storage.RoleLookupStore, subjectID, account string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" {
			return nil, status.Error(codes.InvalidArgument, "override check name must not be blank")
		}
	}
	if err := authorizeAccount(ctx, auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, status.Error(codes.PermissionDenied, "only an account owner or admin may override required checks on submit")
	}
	return uniqueNonEmptyStrings(raw...), nil
}

// folderRequiredChecksAtCommit inspects landed HEAD v2 configs for required checks covering patchset.
func (s *ChangesetService) folderRequiredChecksAtCommit(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, commitID string) ([]string, error) {
	if s == nil || s.Repository == nil || s.ObjectStore == nil || cs == nil || patchset == nil || commitID == "" {
		return nil, nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	treeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil || treeID == "" {
		return nil, err
	}
	paths := collectPatchsetEditedPaths(patchset)
	dirs := map[string]struct{}{}
	for _, p := range paths {
		for _, d := range gitslicecfg.FolderSpine(account, p) {
			dirs[d] = struct{}{}
		}
	}
	files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	seen := map[string]bool{}
	var out []string
	for d := range dirs {
		cf, loadErr := workflowspec.LoadFolder(ctx, files, treeID, account, d, workflowspec.ErrNotFound)
		if loadErr != nil || cf == nil {
			continue
		}
		for _, wf := range cf.Workflows {
			if !wf.Enabled || !workflowMatchesPaths(wf, paths) {
				continue
			}
			for _, chk := range wf.Checks {
				if chk.Required && !seen[chk.Key] {
					seen[chk.Key] = true
					out = append(out, chk.Key)
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
