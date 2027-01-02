package service

import (
	"context"
	"fmt"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// populateApprovalStatus evaluates all approval gates for an open changeset's
// current patchset using the same rules enforced at submit time:
// 1. Slice required_approvals (controller-deduped non-author approvals)
// 2. Slice required_human_approvals (distinct human non-author approvals)
// 3. .gitslice/** account owner/admin approval rule
// 4. Path owner rules (.gitslice/owners.yaml / CODEOWNERS) at target head
//
// Must be called while cs.Author, patchset.Author, and approval.SubjectId still
// carry raw subject IDs (before resolveAuthors rewrites them to usernames).
func (s *ChangesetService) populateApprovalStatus(ctx context.Context, cs *corev1.Changeset) {
	s.populateApprovalStatusWithSlice(ctx, cs, nil)
}

func (s *ChangesetService) populateApprovalStatusWithSlice(ctx context.Context, cs *corev1.Changeset, resolvedSlice *corev1.Slice) {
	if cs == nil {
		return
	}
	status := strings.ToLower(strings.TrimSpace(cs.GetStatus()))
	if status == "submitted" || status == "abandoned" {
		return
	}
	patchset := summaryCurrentPatchset(cs)
	if patchset == nil {
		return
	}

	req := cs.GetSubmitRequirements()
	slice := resolvedSlice
	if slice == nil && s.Slices != nil && cs.GetAuthoringSlice() != nil {
		if resolved, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice()); err == nil && resolved != nil {
			slice = resolved
		}
	}
	if slice != nil && slice.Definition != nil {
		req = &corev1.SubmitRequirements{
			RequiredApprovals:      slice.Definition.RequiredApprovals,
			RequiredHumanApprovals: slice.Definition.RequiredHumanApprovals,
			Approvers:              slice.Definition.Approvers,
		}
	}

	approverIDs := approvalSubjectIDsForPatchset(cs, patchset.GetId())
	authorIDs := changesetNonMechanicalAuthors(cs)

	var requirements []*corev1.ApprovalRequirement

	// 1 & 2. Slice approval and human-approval gates.
	if req != nil && (req.GetRequiredApprovals() > 0 || req.GetRequiredHumanApprovals() > 0) {
		approversGroup := strings.TrimSpace(req.GetApprovers())
		var allowedIDs map[string]bool
		if approversGroup != "" && s.Auth != nil {
			if resolved, err := s.resolveRuleOwnerSubjects(ctx, []string{approversGroup}, map[string]string{}, map[string][]string{}); err == nil {
				allowedIDs = resolved
			}
		}
		eval := s.evaluateSliceApprovals(ctx, authorIDs, approverIDs, approversGroup, allowedIDs)
		if req.GetRequiredApprovals() > 0 {
			label := "Approvals"
			detail := "Distinct non-author approvals required"
			if approversGroup != "" {
				label = fmt.Sprintf("Approvals from %s", approversGroup)
				detail = fmt.Sprintf("Distinct non-author approvals from %s", approversGroup)
			}
			requirements = append(requirements, &corev1.ApprovalRequirement{
				Kind:      "slice_approvals",
				Satisfied: eval.ControllerCount >= req.GetRequiredApprovals(),
				Required:  req.GetRequiredApprovals(),
				Current:   eval.ControllerCount,
				Label:     label,
				Detail:    detail,
			})
		}
		if req.GetRequiredHumanApprovals() > 0 {
			label := "Human approvals"
			detail := "Distinct human non-author approvals required"
			if approversGroup != "" {
				label = fmt.Sprintf("Human approvals from %s", approversGroup)
				detail = fmt.Sprintf("Distinct human non-author approvals from %s", approversGroup)
			}
			requirements = append(requirements, &corev1.ApprovalRequirement{
				Kind:      "slice_human_approvals",
				Satisfied: eval.HumanCount >= req.GetRequiredHumanApprovals(),
				Required:  req.GetRequiredHumanApprovals(),
				Current:   eval.HumanCount,
				Label:     label,
				Detail:    detail,
			})
		}
	}

	// 3 & 4. Tree-based ownership gates (.gitslice/** and path owners) and
	// effective folder-level required checks (.gitslice/checks.yaml & automations.yaml).
	if s.Repository != nil && s.Auth != nil {
		if headCommitID, err := s.submitHeadCommitID(ctx, cs); err == nil && strings.TrimSpace(headCommitID) != "" {
			if reqItem := s.evaluateGitsliceConfigRequirement(ctx, cs, patchset, headCommitID, approverIDs); reqItem != nil {
				requirements = append(requirements, reqItem)
			}
			ownerReqs := s.evaluatePathOwnerRequirements(ctx, cs, patchset, headCommitID, authorIDs, approverIDs)
			requirements = append(requirements, ownerReqs...)
			if folderRequired, err := s.folderRequiredChecksAtCommit(ctx, cs, patchset, headCommitID); err == nil && len(folderRequired) > 0 {
				if cs.SubmitRequirements == nil {
					cs.SubmitRequirements = &corev1.SubmitRequirements{}
				}
				cs.SubmitRequirements.RequiredChecks = append([]string(nil), folderRequired...)
				if patchset.SubmitRequirements == nil {
					patchset.SubmitRequirements = &corev1.SubmitRequirements{}
				}
				patchset.SubmitRequirements.RequiredChecks = append([]string(nil), folderRequired...)
			}
		}
	}

	allSatisfied := true
	for _, item := range requirements {
		if !item.GetSatisfied() {
			allSatisfied = false
			break
		}
	}
	cs.ApprovalStatus = &corev1.ApprovalStatus{
		Satisfied:    allSatisfied,
		Requirements: requirements,
	}
}

func approvalSubjectIDsForPatchset(cs *corev1.Changeset, patchsetID string) []string {
	var ids []string
	for _, app := range cs.GetApprovals() {
		if app == nil || app.GetPatchsetId() != patchsetID {
			continue
		}
		if sid := strings.TrimSpace(app.GetSubjectId()); sid != "" {
			ids = append(ids, sid)
		}
	}
	return uniqueNonEmptyStrings(ids...)
}

func (s *ChangesetService) evaluateSliceApprovals(
	ctx context.Context,
	authorIDs []string,
	approverIDs []string,
	approversGroup string,
	allowedIDs map[string]bool,
) storage.ControllerApprovalResult {
	var subjects map[string]storage.Subject
	if s.Auth != nil {
		allIDs := uniqueNonEmptyStrings(append(append([]string{}, authorIDs...), approverIDs...)...)
		if resolved, err := s.Auth.SubjectsByIDs(ctx, allIDs); err == nil {
			subjects = resolved
		}
	}
	resolve := func(ids []string) []storage.Subject {
		out := make([]storage.Subject, 0, len(ids))
		for _, id := range uniqueNonEmptyStrings(ids...) {
			if subj, ok := subjects[id]; ok {
				out = append(out, subj)
			} else {
				out = append(out, storage.Subject{ID: id, ControllerSubjectID: id})
			}
		}
		return out
	}
	return storage.EvaluateControllerApprovals(storage.ControllerApprovalInput{
		Authors:           resolve(authorIDs),
		Approvers:         resolve(approverIDs),
		AllowedSubjectIDs: allowedIDs,
		RestrictToAllowed: approversGroup != "",
	})
}

func (s *ChangesetService) evaluateGitsliceConfigRequirement(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	headCommitID string,
	approverIDs []string,
) *corev1.ApprovalRequirement {
	touched, err := s.patchsetTouchedGitslicePathForSubmit(ctx, patchset, headCommitID)
	if err != nil || touched == "" {
		return nil
	}
	account := cs.GetAuthoringSlice().GetAccount()
	ownerSubjects, err := s.accountAdminSubjects(ctx, account)
	if err != nil {
		return nil
	}
	authors, err := s.gitsliceAuthorsForChangeset(ctx, cs, patchset, headCommitID)
	if err != nil {
		return nil
	}
	res := s.evaluateOwnerRule(ctx, authors, approverIDs, ownerRuleSpec{
		ownerSubjects: ownerSubjects,
		require:       1,
		selfBySubject: true,
	})
	if res.err != nil {
		return nil
	}
	return &corev1.ApprovalRequirement{
		Kind:      "gitslice_config",
		Satisfied: res.count >= 1,
		Required:  1,
		Current:   int32(res.count),
		Label:     "Config owner approval",
		Detail:    fmt.Sprintf("%s requires an owner or admin of %s", touched, account),
	}
}

func (s *ChangesetService) evaluatePathOwnerRequirements(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	headCommitID string,
	authorIDs []string,
	approverIDs []string,
) []*corev1.ApprovalRequirement {
	if s.ObjectStore == nil {
		return nil
	}
	allPaths, err := collectPatchsetPaths(ctx, s.Repository, patchset.GetBaseCommitId(), headCommitID, patchset)
	if err != nil || len(allPaths) == 0 {
		return nil
	}
	rootTree, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		return nil
	}
	collected, err := s.collectOwnersGovernanceAtTree(ctx, rootTree, allPaths)
	if err != nil {
		return nil
	}
	if len(collected.ruleOrder) == 0 && len(collected.agentReviewOrder) == 0 && len(collected.harnessOrder) == 0 &&
		len(collected.agentApprovalOrder) == 0 && len(collected.requireResolvedP0P1Order) == 0 && len(collected.blockOnChangesRequestedOrder) == 0 {
		return nil
	}

	agentAuthor := false
	if collected.needsAgentAuthorCheck {
		if isAgent, checkErr := s.hasAgentAuthor(ctx, authorIDs); checkErr == nil {
			agentAuthor = isAgent
		}
	}

	resolvedUserCache := map[string]string{}
	resolvedGroupCache := map[string][]string{}
	out := make([]*corev1.ApprovalRequirement, 0, len(collected.ruleOrder)+len(collected.agentReviewOrder)+len(collected.harnessOrder)+len(collected.agentApprovalOrder)+2)
	for _, key := range collected.ruleOrder {
		g := collected.rules[key]
		effectiveRequireHuman := g.match.Rule.RequireHuman
		agentRuleTriggered := false
		if g.match.Rule.RequireHumanReviewForAgents && agentAuthor && effectiveRequireHuman < 1 {
			effectiveRequireHuman = 1
			agentRuleTriggered = true
		}
		if g.match.Rule.Require <= 0 && effectiveRequireHuman <= 0 {
			continue
		}
		ownerSubjects, resolveErr := s.resolveRuleOwnerSubjects(ctx, g.match.Rule.Owners, resolvedUserCache, resolvedGroupCache)
		if resolveErr != nil {
			continue
		}
		res := s.evaluateOwnerRule(ctx, authorIDs, approverIDs, ownerRuleSpec{
			ownerSubjects: ownerSubjects,
			require:       g.match.Rule.Require,
			requireHuman:  effectiveRequireHuman,
			selfBySubject: false,
		})
		if res.err != nil {
			continue
		}
		if g.match.Rule.Require > 0 {
			out = append(out, &corev1.ApprovalRequirement{
				Kind:      "path_owners",
				Satisfied: res.count >= g.match.Rule.Require,
				Required:  int32(g.match.Rule.Require),
				Current:   int32(res.count),
				Label:     fmt.Sprintf("Path owners (%s)", strings.Join(g.match.Rule.Owners, ", ")),
				Detail:    summarizeMatchedPaths(g.paths),
			})
		}
		if effectiveRequireHuman > 0 {
			kind := "path_owners_human"
			label := fmt.Sprintf("Human path owners (%s)", strings.Join(g.match.Rule.Owners, ", "))
			if agentRuleTriggered {
				kind = "agent_human_review"
				label = fmt.Sprintf("Human review for agent changeset (%s)", strings.Join(g.match.Rule.Owners, ", "))
			}
			out = append(out, &corev1.ApprovalRequirement{
				Kind:      kind,
				Satisfied: res.humanCount >= effectiveRequireHuman,
				Required:  int32(effectiveRequireHuman),
				Current:   int32(res.humanCount),
				Label:     label,
				Detail:    summarizeMatchedPaths(g.paths),
			})
		}
	}

	if agentAuthor && len(collected.agentReviewOrder) > 0 {
		res := s.evaluateOwnerRule(ctx, authorIDs, approverIDs, ownerRuleSpec{
			allowAnyApprover: true,
			requireHuman:     1,
		})
		if res.err == nil {
			for _, cfgPath := range collected.agentReviewOrder {
				ag := collected.agentReviewByConfig[cfgPath]
				out = append(out, &corev1.ApprovalRequirement{
					Kind:      "agent_human_review",
					Satisfied: res.humanCount >= 1,
					Required:  1,
					Current:   int32(res.humanCount),
					Label:     "Human review for agent changeset",
					Detail:    fmt.Sprintf("%s (%s)", summarizeMatchedPaths(ag.paths), cfgPath),
				})
			}
		}
	}

	adminSubjectsCache := map[string]map[string]bool{}
	for _, key := range collected.harnessOrder {
		hg := collected.harnessGroups[key]
		var ownerSubjects map[string]bool
		var ownerDesc string
		selfBySubject := false
		if hg.useAccountAdmins {
			selfBySubject = true
			ownerDesc = fmt.Sprintf("account owners/admins of %s", hg.account)
			cached, ok := adminSubjectsCache[hg.account]
			if !ok {
				admins, adminErr := s.accountAdminSubjects(ctx, hg.account)
				if adminErr != nil {
					continue
				}
				cached = admins
				adminSubjectsCache[hg.account] = cached
			}
			ownerSubjects = cached
		} else {
			ownerDesc = strings.Join(hg.rule.Owners, ", ")
			resolved, resolveErr := s.resolveRuleOwnerSubjects(ctx, hg.rule.Owners, resolvedUserCache, resolvedGroupCache)
			if resolveErr != nil {
				continue
			}
			ownerSubjects = resolved
		}
		res := s.evaluateOwnerRule(ctx, authorIDs, approverIDs, ownerRuleSpec{
			ownerSubjects: ownerSubjects,
			requireHuman:  1,
			selfBySubject: selfBySubject,
		})
		if res.err != nil {
			continue
		}
		out = append(out, &corev1.ApprovalRequirement{
			Kind:      "agent_harness_human",
			Satisfied: res.humanCount >= 1,
			Required:  1,
			Current:   int32(res.humanCount),
			Label:     fmt.Sprintf("Protected agent harness (%s)", ownerDesc),
			Detail:    fmt.Sprintf("%s (%s)", summarizeMatchedPaths(hg.paths), hg.configPath),
		})
	}

	for _, aKey := range collected.agentApprovalOrder {
		ag := collected.agentApprovals[aKey]
		res, authorFams, evalErr := s.evaluateAgentApprovalPolicy(ctx, cs, patchset, authorIDs, approverIDs, ag.policy)
		if evalErr != nil {
			continue
		}
		out = append(out, &corev1.ApprovalRequirement{
			Kind:      "agent_approval",
			Satisfied: int(res.MatchedCount) >= ag.policy.Require,
			Required:  int32(ag.policy.Require),
			Current:   res.MatchedCount,
			Label:     formatAgentApprovalLabel(ag.policy, authorFams),
			Detail:    fmt.Sprintf("%s (%s)", summarizeMatchedPaths(ag.paths), ag.configPath),
		})
	}

	if cs != nil && patchset != nil && s.Changesets != nil {
		if len(collected.requireResolvedP0P1Order) > 0 {
			if openBlocking, err := s.countUnresolvedBlockingThreads(ctx, cs.GetId(), "p1"); err == nil {
				cfgPath := collected.requireResolvedP0P1Order[0]
				out = append(out, &corev1.ApprovalRequirement{
					Kind:      "resolved_p0_p1",
					Satisfied: openBlocking == 0,
					Required:  0,
					Current:   openBlocking,
					Label:     "Resolved P0/P1 review threads",
					Detail:    fmt.Sprintf("%s (%s)", summarizeMatchedPaths(collected.requireResolvedP0P1ByConfig[cfgPath]), cfgPath),
				})
			}
		}
		if len(collected.blockOnChangesRequestedOrder) > 0 {
			if crCount, err := s.countChangesRequestedOnPatchset(ctx, cs.GetId(), patchset.GetId()); err == nil {
				cfgPath := collected.blockOnChangesRequestedOrder[0]
				out = append(out, &corev1.ApprovalRequirement{
					Kind:      "changes_requested",
					Satisfied: crCount == 0,
					Required:  0,
					Current:   crCount,
					Label:     "No active changes requested",
					Detail:    fmt.Sprintf("%s (%s)", summarizeMatchedPaths(collected.blockOnChangesRequestedByCfg[cfgPath]), cfgPath),
				})
			}
		}
	}

	return out
}

func summarizeMatchedPaths(paths []string) string {
	switch len(paths) {
	case 0:
		return "owned paths"
	case 1:
		return paths[0]
	case 2:
		return paths[0] + ", " + paths[1]
	default:
		return fmt.Sprintf("%s (+%d more)", paths[0], len(paths)-1)
	}
}
