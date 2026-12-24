package service

import (
	"context"
	"path"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

// patchsetTouchedSensitiveCIPathAt reports the first path in patchset that
// modifies .gitslice/ configuration or container image build definitions
// (Dockerfile / *.Dockerfile / ci / ops/ci / ops/proto), including edit.OldPath
// and expanded directory copy/rename/delete descendants. Approving CI on such
// patchsets requires an account admin, matching the .gitslice/ rule on secret
// allowances.
func patchsetTouchedSensitiveCIPathAt(ctx context.Context, repo storage.RepositoryStore, headCommitID string, patchset *corev1.Patchset) (string, error) {
	if patchset == nil {
		return "", nil
	}
	allPaths, err := collectPatchsetPaths(ctx, repo, patchset.GetBaseCommitId(), headCommitID, patchset)
	if err != nil {
		return "", err
	}
	if touched := gitslicecfg.FirstGitslicePath(allPaths); touched != "" {
		return touched, nil
	}
	for _, p := range allPaths {
		if isSensitiveCIBuildPath(p) {
			return p, nil
		}
	}
	return "", nil
}

func isSensitiveCIBuildPath(raw string) bool {
	cleaned := strings.ToLower(path.Clean("/" + strings.TrimSpace(raw)))
	base := path.Base(cleaned)
	if base == "dockerfile" || strings.HasSuffix(base, ".dockerfile") {
		return true
	}
	for _, marker := range []string{"/ci", "/ops/ci", "/ops/proto"} {
		if strings.Contains(cleaned, marker+"/") || strings.HasSuffix(cleaned, marker) {
			return true
		}
	}
	return false
}

// populateCIApprovalStatus evaluates whether an open draft changeset's current
// patchset requires maintainer CI approval (external proposer on a public
// slice) and whether that approval has already been recorded. Must be called
// before resolveAuthors while cs.Author and patchset.Author are still subject IDs.
func (s *ChangesetService) populateCIApprovalStatus(ctx context.Context, cs *corev1.Changeset) {
	s.populateCIApprovalStatusWithSlice(ctx, cs, nil)
}

func (s *ChangesetService) populateCIApprovalStatusWithSlice(ctx context.Context, cs *corev1.Changeset, resolvedSlice *corev1.Slice) {
	if s == nil || cs == nil || cs.GetStatus() != "draft" || s.Auth == nil || s.Slices == nil {
		return
	}
	patchset := summaryCurrentPatchset(cs)
	if patchset == nil || strings.TrimSpace(patchset.GetId()) == "" {
		return
	}
	slice := resolvedSlice
	if slice == nil {
		resolved, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
		if err != nil || resolved == nil {
			return
		}
		slice = resolved
	}
	if slice.GetRef() == nil {
		return
	}
	account := slice.GetRef().GetAccount()
	actor := strings.TrimSpace(patchset.GetAuthor())
	if actor == "" {
		actor = strings.TrimSpace(cs.GetAuthor())
	}

	st := &corev1.PatchsetCIApprovalStatus{
		PatchsetId: patchset.GetId(),
	}

	var headCommitID string
	var hasHead bool
	var sensitivePath string
	if s.Repository != nil {
		if id, herr := targetRefHeadCommitID(ctx, s.Repository, cs); herr == nil {
			headCommitID = id
			hasHead = true
			if sensitive, serr := patchsetTouchedSensitiveCIPathAt(ctx, s.Repository, headCommitID, patchset); serr == nil {
				sensitivePath = sensitive
			}
		}
	}

	// 1. Public-slice external proposer compute gate.
	allowed, err := authz.New(s.Auth).AllowsPublicSliceAutoCompute(ctx, actor, cs.GetAuthor(), slice)
	if err == nil && !allowed {
		st.Required = true
		if hasHead && sensitivePath != "" {
			st.TouchesSensitiveConfig = true
			st.SensitivePath = sensitivePath
		}
		if s.Checks != nil {
			if allowance, aerr := s.Checks.GetPatchsetCIAllowance(ctx, cs.GetId(), patchset.GetId()); aerr == nil {
				st.Approved = true
				st.ApprovedBy = newSubjectDirectory(s.Auth).bestEffortUsername(ctx, allowance.AllowedBySubjectID)
				if st.ApprovedBy == "" {
					st.ApprovedBy = allowance.AllowedBySubjectID
				}
				st.ApprovedAt = formatTime(allowance.CreatedAt)
			}
		}
	}

	// 2. Patchset secret allowance gate (visible only to viewers who may view
	// secret names on this slice/account so restricted viewers learn no secret
	// inventory or existence information).
	viewer := optionalSubject(ctx)
	viewerCanSeeSecrets := false
	if viewer != "" {
		if ok, aerr := canAuthorizeAccount(ctx, s.Auth, viewer, account, authz.ActionAdmin); aerr == nil && ok {
			viewerCanSeeSecrets = true
		} else if authz.New(s.Auth).AuthorizeAllowArchived(ctx, viewer, slice, authz.ActionUseSecrets) == nil {
			viewerCanSeeSecrets = true
		}
	}
	if viewerCanSeeSecrets {
		evalCtx := authctx.WithoutAuth(ctx)
		allowsSecrets := func(subjectID string) bool {
			if subjectID == "" {
				return false
			}
			if sensitivePath == "" {
				return authz.New(s.Auth).AuthorizeAllowArchived(evalCtx, subjectID, slice, authz.ActionUseSecrets) == nil
			}
			ok, aerr := canAuthorizeAccount(evalCtx, s.Auth, subjectID, account, authz.ActionAdmin)
			return aerr == nil && ok
		}
		if !allowsSecrets(actor) {
			if sliceSecrets, serr := s.Slices.ListSliceSecrets(ctx, slice.GetId()); serr == nil && len(sliceSecrets) > 0 {
				st.SecretsApprovalRequired = true
				if sensitivePath != "" {
					st.SecretsRequireAccountAdmin = true
					st.SecretsSensitivePath = sensitivePath
				}
				if s.Checks != nil {
					if allowance, aerr := s.Checks.GetPatchsetSecretAllowance(ctx, cs.GetId(), patchset.GetId()); aerr == nil {
						if allowedBy := strings.TrimSpace(allowance.AllowedBySubjectID); allowsSecrets(allowedBy) {
							st.SecretsApproved = true
							st.SecretsApprovedBy = newSubjectDirectory(s.Auth).bestEffortUsername(ctx, allowedBy)
							if st.SecretsApprovedBy == "" {
								st.SecretsApprovedBy = allowedBy
							}
							st.SecretsApprovedAt = formatTime(allowance.CreatedAt)
						}
					}
				}
			}
		}
	}

	if st.Required || st.SecretsApprovalRequired {
		cs.CiApprovalStatus = st
	}
}
