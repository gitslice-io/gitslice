package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// isTrustedLocalCIAuthor reports whether the patchset proposer holds explicit
// writer/admin trust (ActionUseSecrets) on slice — or is a claimed agent whose
// controller holds that trust. External public-slice contributors and
// slice contributors return false so their uploaded local results never skip
// hosted CI.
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
	// Claimed delegated agents inherit trust only when their controlling human
	// holds explicit ActionUseSecrets on the slice.
	if subjects, err := s.Auth.SubjectsByIDs(ctx, []string{authorID}); err == nil {
		if ctrl := strings.TrimSpace(subjects[authorID].ControllerSubjectID); ctrl != "" && ctrl != authorID {
			if ok, cerr := a.HasExplicitCapability(ctx, ctrl, slice, authz.ActionUseSecrets); cerr == nil && ok {
				return true
			}
		}
	}
	return false
}

// resolveHeadBashAutomationForCheck resolves the landed HEAD automation
// definition that owns checkName (either by automation ID or declared checks).
func (s *ChangesetService) resolveHeadBashAutomationForCheck(ctx context.Context, headTreeID, account, checkName string) (automations.Match, bool) {
	if s == nil || s.Repository == nil || s.ObjectStore == nil || headTreeID == "" || account == "" || checkName == "" {
		return automations.Match{}, false
	}
	files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	folder := automations.FolderOf(account, checkName)
	matches, _, err := automations.List(ctx, files, headTreeID, account, folder)
	if err != nil {
		return automations.Match{}, false
	}
	for _, m := range matches {
		if m.Automation.Action.Kind != automations.ActionBash || m.Automation.Action.Bash == nil {
			continue
		}
		if m.ID == checkName {
			return m, true
		}
		for _, c := range m.Automation.Checks {
			if automations.CheckID(m.ID, c) == checkName {
				return m, true
			}
		}
	}
	return automations.Match{}, false
}

// buildDockerfileLogicalPath resolves the canonical account-rooted path of a
// bash automation's build Dockerfile inside its defining folder.
func buildDockerfileLogicalPath(account, folder string, bash *automations.BashAction) string {
	if bash == nil || bash.Build == nil || strings.TrimSpace(bash.Build.Dockerfile) == "" {
		return ""
	}
	ctxDir := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(folder), "/"))
	if ctx := strings.TrimSpace(bash.Build.Context); ctx != "" && ctx != "." {
		if strings.HasPrefix(ctx, "/") {
			ctxDir = path.Clean("/" + strings.Trim(account, "/") + ctx)
		} else {
			ctxDir = path.Clean(path.Join(ctxDir, ctx))
		}
	}
	return path.Clean(path.Join(ctxDir, strings.TrimSpace(bash.Build.Dockerfile)))
}

// canAcceptBundledContainerCheck reports whether a required CI/automation check
// uploaded via BundledCheckRuns may be recorded as Provenance="self" (deferring
// hosted CI auto-dispatch). Only containerized runs from trusted authors on
// non-sensitive edits whose Dockerfile hash matches HEAD are accepted.
func (s *ChangesetService) canAcceptBundledContainerCheck(
	ctx context.Context,
	cs *corev1.Changeset,
	slice *corev1.Slice,
	patchset *corev1.Patchset,
	checkName string,
	bundled *corev1.BundledCheckRun,
) bool {
	if s == nil || cs == nil || slice == nil || patchset == nil || bundled == nil {
		return false
	}
	// 1. Container-only: reject host-mode runs or legacy clients without runtime attestation.
	if !strings.EqualFold(strings.TrimSpace(bundled.GetRuntime()), "container") {
		return false
	}
	// 2. Trusted author check: external contributors and untrusted roles must run on hosted CI.
	if !s.isTrustedLocalCIAuthor(ctx, cs, slice, patchset) {
		return false
	}
	if s.Repository == nil || s.ObjectStore == nil {
		return false
	}
	headCommitID, err := targetRefHeadCommitID(ctx, s.Repository, cs)
	if err != nil || strings.TrimSpace(headCommitID) == "" {
		return false
	}
	// 3. Patchsets modifying .gitslice/ (including .gitslice/Dockerfile and
	// automations.yaml) or sensitive CI build paths must always run on hosted CI.
	if touched, err := patchsetTouchedSensitiveCIPathAt(ctx, s.Repository, headCommitID, patchset); err != nil || touched != "" {
		return false
	}
	headTreeID, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil || strings.TrimSpace(headTreeID) == "" {
		return false
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	match, ok := s.resolveHeadBashAutomationForCheck(ctx, headTreeID, account, checkName)
	if !ok {
		return false
	}
	auto := match.Automation
	bash := auto.Action.Bash
	// 4. Only daemon-container bash checks without secrets or runs_on targets,
	// and not opted out via local_ci: off.
	if !bash.UsesDaemonContainer() || len(auto.Secrets) > 0 || bash.HasRunsOn() {
		return false
	}
	if auto.EffectiveLocalCI() == automations.LocalCIOff {
		return false
	}
	// 5. When the automation builds a Dockerfile (including auto-defaulted
	// .gitslice/Dockerfile), require an exact SHA-256 hash match against HEAD.
	if dfPath := buildDockerfileLogicalPath(account, match.Folder, bash); dfPath != "" {
		files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
		dfBytes, rerr := files.ReadFile(ctx, headTreeID, dfPath)
		if rerr != nil {
			return false
		}
		sum := sha256.Sum256(dfBytes)
		expected := "sha256:" + hex.EncodeToString(sum[:])
		if !strings.EqualFold(strings.TrimSpace(bundled.GetDockerfileHash()), expected) {
			return false
		}
	}
	return true
}

// hasQualifiedReviewerApproval reports whether patchset has at least one
// approval from a reviewer independent of the changeset author, non-mechanical
// patchset authors, and their controllers.
func (s *ChangesetService) hasQualifiedReviewerApproval(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset) (bool, error) {
	if s == nil || s.Changesets == nil || cs == nil || patchset == nil {
		return false, nil
	}
	approverIDs, err := s.Changesets.ApprovalSubjects(ctx, cs.GetId(), patchset.GetId())
	if err != nil {
		return false, err
	}
	if len(approverIDs) == 0 {
		return false, nil
	}
	excludedIDs := []string{strings.TrimSpace(cs.GetAuthor())}
	for _, ps := range cs.GetPatchsets() {
		if ps == nil || storage.IsMechanicalPatchsetKind(ps.GetKind()) {
			continue
		}
		if a := strings.TrimSpace(ps.GetAuthor()); a != "" {
			excludedIDs = append(excludedIDs, a)
		}
	}
	allIDs := make([]string, 0, len(excludedIDs)+len(approverIDs))
	allIDs = append(allIDs, excludedIDs...)
	allIDs = append(allIDs, approverIDs...)

	subjectsByID := map[string]storage.Subject{}
	if s.Auth != nil && len(allIDs) > 0 {
		if loaded, serr := s.Auth.SubjectsByIDs(ctx, allIDs); serr == nil {
			subjectsByID = loaded
		}
	}
	subjectFor := func(id string) storage.Subject {
		id = strings.TrimSpace(id)
		if subj, ok := subjectsByID[id]; ok {
			return subj
		}
		return storage.Subject{ID: id}
	}
	excluded := make([]storage.Subject, 0, len(excludedIDs))
	for _, id := range excludedIDs {
		if id != "" {
			excluded = append(excluded, subjectFor(id))
		}
	}
	approvers := make([]storage.Subject, 0, len(approverIDs))
	for _, id := range approverIDs {
		if id := strings.TrimSpace(id); id != "" {
			approvers = append(approvers, subjectFor(id))
		}
	}
	req := &corev1.SubmitRequirements{RequiredApprovals: 1}
	_, reason := storage.EvaluateSubmitRequirementsWithCode(req, excluded, approvers, nil, nil)
	return reason == "", nil
}

// enforceLocalCIPolicyOnSubmit checks any required check whose latest CheckRun
// on the current patchset is a user-uploaded local container run
// (Provenance="self", Status="passed"). Under the default local_ci: review
// policy, submit is blocked until an independent reviewer approves the
// patchset or the check passes on hosted CI.
func (s *ChangesetService) enforceLocalCIPolicyOnSubmit(
	ctx context.Context,
	cs *corev1.Changeset,
	headCommitID string,
	requiredChecks []string,
	latestRuns map[string]*corev1.CheckRun,
	extra map[string]string,
	overrideSet map[string]bool,
) (map[string]string, error) {
	if s == nil || cs == nil || len(requiredChecks) == 0 || len(latestRuns) == 0 {
		return extra, nil
	}
	patchset := currentPatchset(cs)
	if patchset == nil || s.Repository == nil || s.ObjectStore == nil || strings.TrimSpace(headCommitID) == "" {
		return extra, nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	if account == "" {
		return extra, nil
	}
	headTreeID, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil || strings.TrimSpace(headTreeID) == "" {
		return extra, nil
	}

	sortedReq := append([]string(nil), requiredChecks...)
	sort.Strings(sortedReq)

	var (
		checkedApproval bool
		hasApproval     bool
	)
	for _, name := range sortedReq {
		if overrideSet[name] {
			continue
		}
		if _, set := extra[name]; set {
			continue
		}
		run := latestRuns[name]
		if run == nil || run.GetProvenance() != "self" || strings.ToLower(strings.TrimSpace(run.GetStatus())) != "passed" {
			continue
		}
		match, ok := s.resolveHeadBashAutomationForCheck(ctx, headTreeID, account, name)
		if !ok || !match.Automation.Action.Bash.UsesDaemonContainer() {
			continue
		}
		switch match.Automation.EffectiveLocalCI() {
		case automations.LocalCITrusted:
			continue
		case automations.LocalCIOff:
			if extra == nil {
				extra = map[string]string{}
			}
			extra[name] = ""
		default: // automations.LocalCIReview
			if !checkedApproval {
				approved, aerr := s.hasQualifiedReviewerApproval(ctx, cs, patchset)
				if aerr != nil {
					return extra, grpcError(aerr)
				}
				hasApproval = approved
				checkedApproval = true
			}
			if !hasApproval {
				return extra, status.Errorf(
					codes.FailedPrecondition,
					"required check %q only has a user-uploaded local container result; get a reviewer approval to accept it, or rerun it on hosted CI",
					name,
				)
			}
		}
	}
	return extra, nil
}
