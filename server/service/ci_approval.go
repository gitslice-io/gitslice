package service

import (
	"context"
	"path"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

// patchsetTouchedSensitiveCIPathAt reports the first path in patchset that
// modifies .gitslice/ configuration or container image build definitions
// (Dockerfile / *.Dockerfile / ops/ci/). Approving CI on such patchsets
// requires an account admin, matching the .gitslice/ rule on secret allowances.
func patchsetTouchedSensitiveCIPathAt(ctx context.Context, repo storage.RepositoryStore, headCommitID string, patchset *corev1.Patchset) (string, error) {
	if patchset == nil {
		return "", nil
	}
	if touched, err := patchsetTouchedGitslicePathAt(ctx, repo, headCommitID, patchset); err != nil || touched != "" {
		return touched, err
	}
	for _, p := range patchset.GetChangedPaths() {
		if isSensitiveCIBuildPath(p) {
			return p, nil
		}
	}
	for _, edit := range patchset.GetFileEdits() {
		if isSensitiveCIBuildPath(edit.GetPath()) {
			return edit.GetPath(), nil
		}
	}
	return "", nil
}

func isSensitiveCIBuildPath(raw string) bool {
	cleaned := path.Clean("/" + strings.TrimSpace(raw))
	base := strings.ToLower(path.Base(cleaned))
	if base == "dockerfile" || strings.HasSuffix(base, ".dockerfile") {
		return true
	}
	if strings.Contains(cleaned, "/ci/") || strings.Contains(cleaned, "/ops/ci/") || strings.Contains(cleaned, "/ops/proto/") {
		return true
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
	actor := strings.TrimSpace(patchset.GetAuthor())
	if actor == "" {
		actor = strings.TrimSpace(cs.GetAuthor())
	}
	allowed, err := authz.New(s.Auth).AllowsPublicSliceAutoCompute(ctx, actor, cs.GetAuthor(), slice)
	if err != nil || allowed {
		return
	}
	st := &corev1.PatchsetCIApprovalStatus{
		Required:   true,
		PatchsetId: patchset.GetId(),
	}
	if s.Repository != nil {
		if headCommitID, herr := targetRefHeadCommitID(ctx, s.Repository, cs); herr == nil {
			if sensitive, serr := patchsetTouchedSensitiveCIPathAt(ctx, s.Repository, headCommitID, patchset); serr == nil && sensitive != "" {
				st.TouchesSensitiveConfig = true
				st.SensitivePath = sensitive
			}
		}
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
	cs.CiApprovalStatus = st
}
