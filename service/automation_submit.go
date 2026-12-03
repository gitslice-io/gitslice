package service

import (
	"context"
	"strings"

	"gitslice.io/gitslice/internal/automations"
	"gitslice.io/gitslice/internal/checks"
	"gitslice.io/gitslice/internal/gitslicecfg"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// submitExtraResult holds folder-level and trigger-level check gates computed
// outside the slice's stored SubmitRequirements.
type submitExtraResult struct {
	CheckStatuses  map[string]string
	RequiredChecks []string
}

// submitExtras checks what submit needs beyond the slice's own rules, and
// returns folder-level required checks and extra check statuses to count
// besides the stored results (design/34_triggers.md &
// design/36_multi_agent_collaboration.md):
//
//   - A change under a .gitslice folder decides what code runs with which
//     secrets (checks.yaml, automations.yaml, owners.yaml and trigger scripts), so
//     it needs an owner or admin of the account: as the author, or as an
//     approver (controller-deduped, claimed agents only).
//   - Any path covered by .gitslice/owners.yaml on the target ref's landed tree
//     needs its required owner (and human owner) approvals.
//   - Any check marked `required: true` in .gitslice/checks.yaml on the target
//     ref's landed tree whose paths match the patchset is required to pass.
//   - A required check that checks.yaml skips, or that only a trigger
//     reports and no trigger would report for this patchset, counts as
//     passed.
func (s *ChangesetService) submitExtras(ctx context.Context, cs *corev1.Changeset) (submitExtraResult, error) {
	if cs != nil && (cs.GetStatus() == "pending_publish" || cs.GetStatus() == "submitted") {
		return submitExtraResult{}, nil
	}
	headCommitID, err := s.submitHeadCommitID(ctx, cs)
	if err != nil {
		return submitExtraResult{}, grpcError(err)
	}
	if err := s.requireGitsliceApproval(ctx, cs, headCommitID); err != nil {
		return submitExtraResult{}, err
	}
	if err := s.requirePathOwnersApproval(ctx, cs, headCommitID); err != nil {
		return submitExtraResult{}, err
	}
	folderRequired, err := s.folderRequiredChecksAtCommit(ctx, cs, currentPatchset(cs), headCommitID)
	if err != nil {
		return submitExtraResult{}, grpcError(err)
	}
	mergeRequired, err := s.mergeRuleRequiredChecks(ctx, cs, currentPatchset(cs), folderRequired)
	if err != nil {
		return submitExtraResult{}, grpcError(err)
	}
	if len(mergeRequired) > 0 {
		seen := make(map[string]struct{}, len(folderRequired)+len(mergeRequired))
		for _, n := range folderRequired {
			seen[n] = struct{}{}
		}
		for _, n := range mergeRequired {
			if _, ok := seen[n]; !ok {
				seen[n] = struct{}{}
				folderRequired = append(folderRequired, n)
			}
		}
	}
	var extra map[string]string
	skipped, err := s.skippedAutomationChecks(ctx, cs, folderRequired)
	if err != nil {
		return submitExtraResult{}, err
	}
	for name := range skipped {
		if extra == nil {
			extra = map[string]string{}
		}
		if _, set := extra[name]; !set {
			extra[name] = storage.CheckStatusPass
		}
	}
	// If a check has a newer queued/running rerun attempt on the current
	// patchset, clear any stale failed result from an earlier attempt so
	// SubmitChangeset reports "has no result" and `gs submit` waits instead
	// of aborting immediately.
	if s.Checks != nil && cs != nil && strings.TrimSpace(cs.GetCurrentPatchsetId()) != "" {
		if runs, runErr := s.Checks.ListCheckRuns(ctx, cs.GetId(), cs.GetCurrentPatchsetId()); runErr == nil && len(runs) > 0 {
			latest := map[string]*corev1.CheckRun{}
			for _, run := range runs {
				name := strings.TrimSpace(run.GetCheckName())
				if name == "" {
					continue
				}
				prev := latest[name]
				if prev == nil || run.GetAttempt() > prev.GetAttempt() ||
					(run.GetAttempt() == prev.GetAttempt() && run.GetCreatedAt() > prev.GetCreatedAt()) {
					latest[name] = run
				}
			}
			for name, run := range latest {
				st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
				if st == "queued" || st == "running" {
					if extra == nil {
						extra = map[string]string{}
					}
					if _, set := extra[name]; !set {
						extra[name] = ""
					}
				}
			}
		}
	}
	return submitExtraResult{
		CheckStatuses:  extra,
		RequiredChecks: folderRequired,
	}, nil
}

// folderRequiredChecksAtCommit evaluates `.gitslice/checks.yaml` and
// `.gitslice/automations.yaml` files on the target ref's landed tree
// (headCommitID) so unapproved draft edits cannot disable folder-level
// `required: true` checks.
func (s *ChangesetService) folderRequiredChecksAtCommit(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, headCommitID string) ([]string, error) {
	if cs == nil || patchset == nil || strings.TrimSpace(headCommitID) == "" || s.Repository == nil || s.ObjectStore == nil {
		return nil, nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	if account == "" {
		return nil, nil
	}
	allPaths, err := collectPatchsetPaths(ctx, s.Repository, patchset.GetBaseCommitId(), headCommitID, patchset)
	if err != nil {
		return nil, err
	}
	if len(allPaths) == 0 {
		return nil, nil
	}
	ref := cs.GetTargetRef()
	if ref == "" {
		ref = automations.DefaultRef
	}
	return s.folderRequiredChecksForChanges(ctx, account, ref, headCommitID, allPaths, automations.ChangesFromPatchset(patchset))
}

func (s *ChangesetService) folderRequiredChecksForPaths(ctx context.Context, account, commitID string, allPaths []string) ([]string, error) {
	changes := make([]automations.Change, 0, len(allPaths))
	for _, p := range allPaths {
		changes = append(changes, automations.Change{Path: p, Kind: automations.ChangeModified})
	}
	return s.folderRequiredChecksForChanges(ctx, account, automations.DefaultRef, commitID, allPaths, changes)
}

func (s *ChangesetService) folderRequiredChecksForChanges(ctx context.Context, account, ref, commitID string, allPaths []string, changes []automations.Change) ([]string, error) {
	if strings.TrimSpace(account) == "" || strings.TrimSpace(commitID) == "" || len(allPaths) == 0 || s.Repository == nil || s.ObjectStore == nil {
		return nil, nil
	}
	rootTree, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	var resolver *gitslicecfg.Resolver[*checks.File]
	if s.dispatcher != nil {
		resolver = s.dispatcher.checkResolver(account)
	} else {
		resolver = checks.NewResolver(checkTreeReader{
			repository: s.Repository,
			objects:    s.ObjectStore,
			account:    account,
		})
	}
	checkReq, err := checks.RequiredForPaths(ctx, resolver, rootTree, logicalPathsForAccount(account, allPaths))
	if err != nil {
		return nil, err
	}
	autoReq, err := automations.RequiredForChanges(ctx, TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}, rootTree, account, ref, changes)
	if err != nil {
		return nil, err
	}
	if len(autoReq) == 0 {
		return checkReq, nil
	}
	seen := make(map[string]struct{}, len(checkReq)+len(autoReq))
	out := make([]string, 0, len(checkReq)+len(autoReq))
	for _, list := range [][]string{checkReq, autoReq} {
		for _, name := range list {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out, nil
}

// touchesGitslice reports whether a path is inside a .gitslice folder.
func touchesGitslice(p string) bool {
	return gitslicecfg.TouchesGitslice(p)
}

// skippedAutomationChecks returns the slice's or folder's required checks that
// only a trigger reports, and that no trigger would report for the current
// patchset.
func (s *ChangesetService) skippedAutomationChecks(ctx context.Context, cs *corev1.Changeset, folderRequired []string) (map[string]bool, error) {
	patchset := currentPatchset(cs)
	if patchset == nil || s.Repository == nil || s.ObjectStore == nil {
		return nil, nil
	}
	seenReq := map[string]bool{}
	var required []string
	for _, name := range folderRequired {
		name = strings.TrimSpace(name)
		if name == "" || seenReq[name] {
			continue
		}
		seenReq[name] = true
		required = append(required, name)
	}
	if len(required) == 0 {
		return nil, nil
	}
	ref := cs.GetTargetRef()
	if ref == "" {
		ref = automations.DefaultRef
	}
	head, err := s.Repository.GetRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	tree, err := s.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		return nil, err
	}
	files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	changes := automations.ChangesFromPatchset(patchset)
	// A check that has runs on this patchset has a real result, which a
	// skip must never replace.
	ran := map[string]bool{}
	if s.Checks != nil {
		runs, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId())
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			ran[run.GetCheckName()] = true
		}
	}
	out := map[string]bool{}
	for _, name := range required {
		if ran[name] {
			continue
		}
		skipped, _, err := automations.CheckSkipped(ctx, files, tree, cs.GetAuthoringSlice().GetAccount(), ref, name, changes)
		if err != nil {
			return nil, err
		}
		if skipped {
			out[name] = true
		}
	}
	return out, nil
}
