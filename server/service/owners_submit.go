package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *ChangesetService) recordRequirementBlock(ctx context.Context, cs *corev1.Changeset, reason string) {
	if cs == nil || strings.TrimSpace(cs.GetId()) == "" || reason == "" || s.Changesets == nil {
		return
	}
	patchsetID := cs.GetCurrentPatchsetId()
	if patchsetID == "" {
		if ps := currentPatchset(cs); ps != nil {
			patchsetID = ps.GetId()
		}
	}
	_ = s.Changesets.RecordSubmitBlockedReason(ctx, cs.GetId(), patchsetID, reason)
}

func (s *ChangesetService) submitHeadCommitID(ctx context.Context, cs *corev1.Changeset) (string, error) {
	return targetRefHeadCommitID(ctx, s.Repository, cs)
}

type ownerRuleSpec struct {
	ownerSubjects    map[string]bool
	allowAnyApprover bool
	require          int
	requireHuman     int
	selfBySubject    bool
}

type ownerEvalResult struct {
	count      int
	humanCount int
	err        error
}

func (s *ChangesetService) evaluateOwnerRule(ctx context.Context, authorIDs, approverIDs []string, spec ownerRuleSpec) ownerEvalResult {
	if spec.require <= 0 && spec.requireHuman <= 0 {
		return ownerEvalResult{}
	}
	needIDs := make([]string, 0, len(spec.ownerSubjects)+len(authorIDs)+len(approverIDs))
	ownerIDs := make([]string, 0, len(spec.ownerSubjects))
	for id := range spec.ownerSubjects {
		ownerIDs = append(ownerIDs, id)
		needIDs = append(needIDs, id)
	}
	needIDs = append(needIDs, authorIDs...)
	needIDs = append(needIDs, approverIDs...)

	subjects, err := s.Auth.SubjectsByIDs(ctx, uniqueNonEmptyStrings(needIDs...))
	if err != nil {
		return ownerEvalResult{err: grpcError(err)}
	}

	resolveSubjects := func(ids []string) []storage.Subject {
		out := make([]storage.Subject, 0, len(ids))
		for _, id := range uniqueNonEmptyStrings(ids...) {
			if subj, ok := subjects[id]; ok {
				out = append(out, subj)
			} else {
				out = append(out, storage.Subject{ID: id})
			}
		}
		return out
	}

	eval := storage.EvaluateControllerApprovals(storage.ControllerApprovalInput{
		Authors:                 resolveSubjects(authorIDs),
		Approvers:               resolveSubjects(approverIDs),
		AllowedSubjects:         resolveSubjects(ownerIDs),
		AllowedSubjectIDs:       spec.ownerSubjects,
		RestrictToAllowed:       !spec.allowAnyApprover,
		CountSelfAuthorApproval: true,
		SelfOwnBySubject:        spec.selfBySubject,
	})
	return ownerEvalResult{
		count:      int(eval.ControllerCount),
		humanCount: int(eval.HumanCount),
	}
}

// requireGitsliceApproval enforces the implicit .gitslice/** ownership rule:
// changes touching any .gitslice folder require an account owner or admin
// (claimed/human, controller-deduped) as author or approver.
func (s *ChangesetService) requireGitsliceApproval(ctx context.Context, cs *corev1.Changeset, headCommitID string) error {
	patchset := currentPatchset(cs)
	if patchset == nil {
		return nil
	}
	touched, err := s.patchsetTouchedGitslicePathForSubmit(ctx, patchset, headCommitID)
	if err != nil {
		return grpcError(err)
	}
	if touched == "" {
		return nil
	}
	account := cs.GetAuthoringSlice().GetAccount()
	if segs := strings.Split(strings.TrimPrefix(strings.TrimSpace(touched), "/"), "/"); len(segs) >= 2 && segs[0] != "" {
		account = segs[0]
	}
	ownerSubjects, err := s.accountAdminSubjects(ctx, account)
	if err != nil {
		return grpcError(err)
	}
	authors, err := s.gitsliceAuthorsForChangeset(ctx, cs, patchset, headCommitID)
	if err != nil {
		return grpcError(err)
	}
	approvers, err := s.Changesets.ApprovalSubjects(ctx, cs.GetId(), patchset.GetId())
	if err != nil {
		return grpcError(err)
	}
	res := s.evaluateOwnerRule(ctx, authors, approvers, ownerRuleSpec{
		ownerSubjects: ownerSubjects,
		require:       1,
		selfBySubject: true,
	})
	if res.err != nil {
		return res.err
	}
	if res.count >= 1 {
		return nil
	}
	reason := fmt.Sprintf(".gitslice configuration path %s requires approval: an owner or admin of %s must approve this patchset", touched, account)
	adminParticipant := false
	for _, id := range append(append([]string(nil), authors...), approvers...) {
		if ownerSubjects[strings.TrimSpace(id)] {
			adminParticipant = true
			break
		}
	}
	if adminParticipant {
		reason += " (unclaimed agent self-approval does not satisfy .gitslice path protection; a human owner or admin must approve, or claim the agent first)"
	} else if len(approvers) > 0 {
		reason += fmt.Sprintf(" (existing approval is not from an owner or admin of %s)", account)
	}
	s.recordRequirementBlock(ctx, cs, reason)
	return storage.NewSubmitBlockedError(storage.SubmitBlockCodeApprovalsMissing, reason)
}

func (s *ChangesetService) patchsetTouchedGitslicePathForSubmit(ctx context.Context, patchset *corev1.Patchset, headCommitID string) (string, error) {
	return patchsetTouchedGitslicePathAt(ctx, s.Repository, headCommitID, patchset)
}

func (s *ChangesetService) accountAdminSubjects(ctx context.Context, account string) (map[string]bool, error) {
	members, err := s.Auth.ListAccountMembers(ctx, account)
	if errors.Is(err, storage.ErrNotFound) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(members))
	for _, m := range members {
		if m.Role == "owner" || m.Role == "admin" {
			out[strings.TrimSpace(m.SubjectID)] = true
		}
	}
	return out, nil
}

func (s *ChangesetService) gitsliceAuthorsForChangeset(ctx context.Context, cs *corev1.Changeset, current *corev1.Patchset, headCommitID string) ([]string, error) {
	if !storage.IsMechanicalPatchsetKind(current.GetKind()) {
		if author := strings.TrimSpace(current.GetAuthor()); author != "" {
			return []string{author}, nil
		}
		if csAuthor := strings.TrimSpace(cs.GetAuthor()); csAuthor != "" {
			return []string{csAuthor}, nil
		}
		return nil, nil
	}
	var authors []string
	for _, ps := range cs.GetPatchsets() {
		if ps == nil || storage.IsMechanicalPatchsetKind(ps.GetKind()) {
			continue
		}
		touched, err := s.patchsetTouchedGitslicePathForSubmit(ctx, ps, headCommitID)
		if err != nil {
			return nil, err
		}
		if touched != "" {
			authors = append(authors, ps.GetAuthor())
		}
	}
	authors = uniqueNonEmptyStrings(authors...)
	if len(authors) > 0 {
		return authors, nil
	}
	if csAuthor := strings.TrimSpace(cs.GetAuthor()); csAuthor != "" {
		return []string{csAuthor}, nil
	}
	return nil, nil
}

func changesetNonMechanicalAuthors(cs *corev1.Changeset) []string {
	if cs == nil {
		return nil
	}
	var raw []string
	if cs.GetAuthor() != "" {
		raw = append(raw, cs.GetAuthor())
	}
	for _, ps := range cs.GetPatchsets() {
		if ps != nil && !storage.IsMechanicalPatchsetKind(ps.GetKind()) && ps.GetAuthor() != "" {
			raw = append(raw, ps.GetAuthor())
		}
	}
	return uniqueNonEmptyStrings(raw...)
}

type matchedOwnerGroup struct {
	match owners.MatchResult
	paths []string
}

type agentReviewGroup struct {
	configPath string
	paths      []string
}

type protectedHarnessGroup struct {
	configPath       string
	ruleIndex        int
	rule             owners.Rule
	useAccountAdmins bool
	account          string
	paths            []string
}

type agentApprovalKey struct {
	configPath string
	ruleIndex  int // -1 for folder-level owners.agent_approval
}

type agentApprovalGroup struct {
	configPath string
	ruleIndex  int
	policy     owners.AgentApprovalPolicy
	paths      []string
}

type collectedOwnersGovernance struct {
	ruleOrder                    []ownerRuleKey
	rules                        map[ownerRuleKey]*matchedOwnerGroup
	agentReviewOrder             []string
	agentReviewByConfig          map[string]*agentReviewGroup
	harnessOrder                 []harnessGroupKey
	harnessGroups                map[harnessGroupKey]*protectedHarnessGroup
	agentApprovalOrder           []agentApprovalKey
	agentApprovals               map[agentApprovalKey]*agentApprovalGroup
	requireResolvedP0P1Order     []string
	requireResolvedP0P1ByConfig  map[string][]string
	blockOnChangesRequestedOrder []string
	blockOnChangesRequestedByCfg map[string][]string
	needsAgentAuthorCheck        bool
}

type ownerRuleKey struct {
	configPath string
	ruleIndex  int
}

type harnessGroupKey struct {
	configPath string
	ruleIndex  int
	account    string
}

func (s *ChangesetService) collectOwnersGovernanceAtTree(ctx context.Context, rootTree string, allPaths []string) (*collectedOwnersGovernance, error) {
	reader := newGitsliceTreeReader(s.Repository, s.ObjectStore, maxWorkflowFileBytes, "", workflowspec.ErrNotFound)
	resolver := owners.NewResolver(reader.ReadConfig)

	out := &collectedOwnersGovernance{
		rules:                        map[ownerRuleKey]*matchedOwnerGroup{},
		agentReviewByConfig:          map[string]*agentReviewGroup{},
		harnessGroups:                map[harnessGroupKey]*protectedHarnessGroup{},
		agentApprovals:               map[agentApprovalKey]*agentApprovalGroup{},
		requireResolvedP0P1ByConfig:  map[string][]string{},
		blockOnChangesRequestedByCfg: map[string][]string{},
	}

	for _, p := range allPaths {
		cfgPath, f, exists, err := resolver.Nearest(ctx, rootTree, "", p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", storage.ErrInvalid, err)
		}
		if !exists || f == nil {
			continue
		}

		var matchedRule owners.Rule
		matchedIdx := -1
		matched := false
		if !touchesGitslice(p) {
			matchedRule, matchedIdx, matched = f.MatchIndex(p)
			if matched {
				if matchedRule.RequireHumanReviewForAgents {
					out.needsAgentAuthorCheck = true
				}
				if matchedRule.Require > 0 || matchedRule.RequireHuman > 0 || matchedRule.RequireHumanReviewForAgents {
					key := ownerRuleKey{configPath: cfgPath, ruleIndex: matchedIdx}
					g, ok := out.rules[key]
					if !ok {
						g = &matchedOwnerGroup{
							match: owners.MatchResult{
								ConfigPath: cfgPath,
								RuleIndex:  matchedIdx,
								Rule:       matchedRule,
							},
						}
						out.rules[key] = g
						out.ruleOrder = append(out.ruleOrder, key)
					}
					g.paths = append(g.paths, p)
				}
			}
		}

		// Agent approval policy: per-rule overrides folder-level when set.
		var effectiveAgentPolicy *owners.AgentApprovalPolicy
		effectiveAgentRuleIdx := -1
		if matched && matchedRule.AgentApproval != nil {
			effectiveAgentPolicy = matchedRule.AgentApproval
			effectiveAgentRuleIdx = matchedIdx
		} else if f.AgentApproval != nil {
			effectiveAgentPolicy = f.AgentApproval
		}
		if effectiveAgentPolicy != nil && effectiveAgentPolicy.Require > 0 {
			aKey := agentApprovalKey{configPath: cfgPath, ruleIndex: effectiveAgentRuleIdx}
			ag, ok := out.agentApprovals[aKey]
			if !ok {
				ag = &agentApprovalGroup{
					configPath: cfgPath,
					ruleIndex:  effectiveAgentRuleIdx,
					policy:     *effectiveAgentPolicy,
				}
				out.agentApprovals[aKey] = ag
				out.agentApprovalOrder = append(out.agentApprovalOrder, aKey)
			}
			ag.paths = append(ag.paths, p)
		}

		if f.RequireResolvedP0P1 || (matched && matchedRule.RequireResolvedP0P1) {
			if _, ok := out.requireResolvedP0P1ByConfig[cfgPath]; !ok {
				out.requireResolvedP0P1Order = append(out.requireResolvedP0P1Order, cfgPath)
			}
			out.requireResolvedP0P1ByConfig[cfgPath] = append(out.requireResolvedP0P1ByConfig[cfgPath], p)
		}

		if f.BlockOnChangesRequested || (matched && matchedRule.BlockOnChangesRequested) {
			if _, ok := out.blockOnChangesRequestedByCfg[cfgPath]; !ok {
				out.blockOnChangesRequestedOrder = append(out.blockOnChangesRequestedOrder, cfgPath)
			}
			out.blockOnChangesRequestedByCfg[cfgPath] = append(out.blockOnChangesRequestedByCfg[cfgPath], p)
		}

		if f.RequireHumanReviewForAgents {
			out.needsAgentAuthorCheck = true
			ag, ok := out.agentReviewByConfig[cfgPath]
			if !ok {
				ag = &agentReviewGroup{configPath: cfgPath}
				out.agentReviewByConfig[cfgPath] = ag
				out.agentReviewOrder = append(out.agentReviewOrder, cfgPath)
			}
			ag.paths = append(ag.paths, p)
		}

		if f.IsProtectedAgentHarness(p) {
			var hKey harnessGroupKey
			useAdmins := true
			acct := accountFromCanonicalPath(p)
			if matched && !touchesGitslice(p) {
				useAdmins = false
				acct = ""
				hKey = harnessGroupKey{configPath: cfgPath, ruleIndex: matchedIdx}
			} else {
				hKey = harnessGroupKey{configPath: cfgPath, ruleIndex: -1, account: acct}
			}
			hg, ok := out.harnessGroups[hKey]
			if !ok {
				hg = &protectedHarnessGroup{
					configPath:       cfgPath,
					ruleIndex:        hKey.ruleIndex,
					rule:             matchedRule,
					useAccountAdmins: useAdmins,
					account:          acct,
				}
				out.harnessGroups[hKey] = hg
				out.harnessOrder = append(out.harnessOrder, hKey)
			}
			hg.paths = append(hg.paths, p)
		}
	}

	return out, nil
}

func (s *ChangesetService) hasAgentAuthor(ctx context.Context, authorIDs []string) (bool, error) {
	ids := uniqueNonEmptyStrings(authorIDs...)
	if len(ids) == 0 {
		return false, nil
	}
	var subjects map[string]storage.Subject
	if s.Auth != nil {
		var err error
		subjects, err = s.Auth.SubjectsByIDs(ctx, ids)
		if err != nil {
			return false, grpcError(err)
		}
	}
	for _, id := range ids {
		if subj, ok := subjects[id]; ok {
			if isAgentSubject(subj) {
				return true, nil
			}
			continue
		}
		if isAgentSubject(storage.Subject{ID: id}) {
			return true, nil
		}
	}
	return false, nil
}

func isAgentSubject(subj storage.Subject) bool {
	kind := strings.TrimSpace(subj.Kind)
	if strings.EqualFold(kind, "agent") {
		return true
	}
	if kind == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(subj.ID)), "agent_") {
		return true
	}
	return false
}

func accountFromCanonicalPath(p string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")), "/")
	if trimmed == "" {
		return ""
	}
	account, _, _ := strings.Cut(trimmed, "/")
	return strings.TrimSpace(account)
}

func (s *ChangesetService) requirePathOwnersApproval(ctx context.Context, cs *corev1.Changeset, headCommitID string) error {
	patchset := currentPatchset(cs)
	if patchset == nil {
		return nil
	}
	allPaths, err := collectPatchsetPaths(ctx, s.Repository, patchset.GetBaseCommitId(), headCommitID, patchset)
	if err != nil {
		return grpcError(err)
	}
	if len(allPaths) == 0 {
		return nil
	}
	approvers, err := s.Changesets.ApprovalSubjects(ctx, cs.GetId(), patchset.GetId())
	if err != nil {
		return grpcError(err)
	}
	reason, err := s.checkPathOwnersAtCommitWithChangeset(ctx, cs, patchset, headCommitID, allPaths, changesetNonMechanicalAuthors(cs), approvers)
	if err != nil {
		return err
	}
	if reason == "" {
		return nil
	}
	s.recordRequirementBlock(ctx, cs, reason)
	return storage.NewSubmitBlockedError(storage.SubmitBlockCodeApprovalsMissing, reason)
}

func (s *ChangesetService) requirePathOwnersForDirectOperation(ctx context.Context, baseCommitID, subjectID string, allPaths []string) error {
	if len(allPaths) == 0 {
		return nil
	}
	reason, err := s.checkPathOwnersAtCommitWithChangeset(ctx, nil, nil, baseCommitID, allPaths, []string{subjectID}, nil)
	if err != nil {
		return grpcError(err)
	}
	if reason != "" {
		return status.Error(codes.FailedPrecondition, reason+"; use a changeset")
	}
	return nil
}

func (s *ChangesetService) checkPathOwnersAtCommit(ctx context.Context, headCommitID string, allPaths, authors, approvers []string) (string, error) {
	return s.checkPathOwnersAtCommitWithChangeset(ctx, nil, nil, headCommitID, allPaths, authors, approvers)
}

func (s *ChangesetService) checkPathOwnersAtCommitWithChangeset(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, headCommitID string, allPaths, authors, approvers []string) (string, error) {
	if strings.TrimSpace(headCommitID) == "" || s.Repository == nil || s.ObjectStore == nil {
		return "", nil
	}
	rootTree, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		return "", grpcError(err)
	}
	collected, err := s.collectOwnersGovernanceAtTree(ctx, rootTree, allPaths)
	if err != nil {
		return "", err
	}
	if len(collected.ruleOrder) == 0 && len(collected.agentReviewOrder) == 0 && len(collected.harnessOrder) == 0 &&
		len(collected.agentApprovalOrder) == 0 && len(collected.requireResolvedP0P1Order) == 0 && len(collected.blockOnChangesRequestedOrder) == 0 {
		return "", nil
	}

	agentAuthor := false
	if collected.needsAgentAuthorCheck {
		agentAuthor, err = s.hasAgentAuthor(ctx, authors)
		if err != nil {
			return "", err
		}
	}

	resolvedUserCache := map[string]string{}
	resolvedGroupCache := map[string][]string{}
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
		ownerSubjects, err := s.resolveRuleOwnerSubjects(ctx, g.match.Rule.Owners, resolvedUserCache, resolvedGroupCache)
		if err != nil {
			return "", err
		}
		res := s.evaluateOwnerRule(ctx, authors, approvers, ownerRuleSpec{
			ownerSubjects: ownerSubjects,
			require:       g.match.Rule.Require,
			requireHuman:  effectiveRequireHuman,
			selfBySubject: false,
		})
		if res.err != nil {
			return "", res.err
		}
		if g.match.Rule.Require > 0 && res.count < g.match.Rule.Require {
			return formatPathOwnerBlockReason(g.paths, g.match, res.count), nil
		}
		if effectiveRequireHuman > 0 && res.humanCount < effectiveRequireHuman {
			if agentRuleTriggered {
				return formatAgentRuleHumanBlockReason(g.paths, g.match, effectiveRequireHuman, res.humanCount), nil
			}
			return formatPathOwnerHumanBlockReason(g.paths, g.match, res.humanCount), nil
		}
	}

	if agentAuthor && len(collected.agentReviewOrder) > 0 {
		res := s.evaluateOwnerRule(ctx, authors, approvers, ownerRuleSpec{
			allowAnyApprover: true,
			requireHuman:     1,
		})
		if res.err != nil {
			return "", res.err
		}
		if res.humanCount < 1 {
			first := collected.agentReviewByConfig[collected.agentReviewOrder[0]]
			return formatAgentFileHumanBlockReason(first.paths, first.configPath, res.humanCount), nil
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
				cached, err = s.accountAdminSubjects(ctx, hg.account)
				if err != nil {
					return "", grpcError(err)
				}
				adminSubjectsCache[hg.account] = cached
			}
			ownerSubjects = cached
		} else {
			ownerDesc = strings.Join(hg.rule.Owners, ", ")
			ownerSubjects, err = s.resolveRuleOwnerSubjects(ctx, hg.rule.Owners, resolvedUserCache, resolvedGroupCache)
			if err != nil {
				return "", err
			}
		}
		res := s.evaluateOwnerRule(ctx, authors, approvers, ownerRuleSpec{
			ownerSubjects: ownerSubjects,
			requireHuman:  1,
			selfBySubject: selfBySubject,
		})
		if res.err != nil {
			return "", res.err
		}
		if res.humanCount < 1 {
			return formatProtectedHarnessBlockReason(hg.paths, hg.configPath, ownerDesc, res.humanCount), nil
		}
	}

	// Agent approval policies (distinct non-author agent approvals, optionally model-family-constrained).
	for _, aKey := range collected.agentApprovalOrder {
		ag := collected.agentApprovals[aKey]
		res, authorFams, evalErr := s.evaluateAgentApprovalPolicy(ctx, cs, patchset, authors, approvers, ag.policy)
		if evalErr != nil {
			return "", evalErr
		}
		if int(res.MatchedCount) < ag.policy.Require {
			return formatAgentApprovalBlockReason(ag.paths, ag.configPath, ag.policy, authorFams, int(res.MatchedCount)), nil
		}
	}

	// Opt-in review thread & formal verdict gates (only applicable on changesets).
	if cs != nil && patchset != nil && s.Changesets != nil {
		if len(collected.requireResolvedP0P1Order) > 0 {
			openBlocking, err := s.countUnresolvedBlockingThreads(ctx, cs.GetId(), "p1")
			if err != nil {
				return "", err
			}
			if openBlocking > 0 {
				cfgPath := collected.requireResolvedP0P1Order[0]
				return fmt.Sprintf("unresolved blocking review threads for %s (%s): %d open P0/P1 thread(s) must be resolved before submit",
					formatMatchedPathList(collected.requireResolvedP0P1ByConfig[cfgPath]), cfgPath, openBlocking), nil
			}
		}
		if len(collected.blockOnChangesRequestedOrder) > 0 {
			crCount, err := s.countChangesRequestedOnPatchset(ctx, cs.GetId(), patchset.GetId())
			if err != nil {
				return "", err
			}
			if crCount > 0 {
				cfgPath := collected.blockOnChangesRequestedOrder[0]
				return fmt.Sprintf("active changes_requested review(s) block submit for %s (%s): %d reviewer(s) requested changes on the current patchset",
					formatMatchedPathList(collected.blockOnChangesRequestedByCfg[cfgPath]), cfgPath, crCount), nil
			}
		}
	}

	return "", nil
}

func (s *ChangesetService) resolveRuleOwnerSubjects(ctx context.Context, ownerRefs []string, userCache map[string]string, groupCache map[string][]string) (map[string]bool, error) {
	out := make(map[string]bool)
	for _, raw := range ownerRefs {
		ref := strings.ToLower(strings.TrimSpace(raw))
		if ref == "" {
			continue
		}
		if account, name, ok := owners.ParseGroupRef(ref); ok {
			handle := storage.FormatGroupHandle(account, name)
			memberIDs, cached := groupCache[handle]
			if !cached {
				grp, err := s.Auth.GetGroup(ctx, account, name)
				if errors.Is(err, storage.ErrNotFound) {
					groupCache[handle] = nil
					continue
				}
				if err != nil {
					return nil, grpcError(err)
				}
				memberIDs = make([]string, 0, len(grp.Members))
				for _, m := range grp.Members {
					if m.SubjectID != "" {
						memberIDs = append(memberIDs, m.SubjectID)
					}
				}
				groupCache[handle] = memberIDs
			}
			for _, id := range memberIDs {
				out[id] = true
			}
			continue
		}
		if strings.HasPrefix(ref, "@") {
			continue // malformed group ref fails closed
		}
		sid, cached := userCache[ref]
		if !cached {
			resolved, err := s.Auth.SubjectIDForUsername(ctx, ref)
			if errors.Is(err, storage.ErrNotFound) {
				userCache[ref] = ""
				continue
			}
			if err != nil {
				return nil, grpcError(err)
			}
			sid = resolved
			userCache[ref] = sid
		}
		if sid != "" {
			out[sid] = true
		}
	}
	return out, nil
}

func formatPathOwnerBlockReason(matchedPaths []string, m owners.MatchResult, count int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	return fmt.Sprintf("path owner approvals not satisfied for %s (%s): requires %d approval(s) from %s, has %d",
		pathDesc, m.ConfigPath, m.Rule.Require, strings.Join(m.Rule.Owners, ", "), count)
}

func formatPathOwnerHumanBlockReason(matchedPaths []string, m owners.MatchResult, humanCount int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	return fmt.Sprintf("path owner human approvals not satisfied for %s (%s): requires %d human approval(s) from %s, has %d",
		pathDesc, m.ConfigPath, m.Rule.RequireHuman, strings.Join(m.Rule.Owners, ", "), humanCount)
}

func formatAgentRuleHumanBlockReason(matchedPaths []string, m owners.MatchResult, required, humanCount int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	return fmt.Sprintf("path owner human approvals not satisfied for agent-authored changeset touching %s (%s: require_human_review_for_agents): requires %d human approval(s) from %s, has %d",
		pathDesc, m.ConfigPath, required, strings.Join(m.Rule.Owners, ", "), humanCount)
}

func formatAgentFileHumanBlockReason(matchedPaths []string, configPath string, humanCount int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	return fmt.Sprintf("required human approvals not satisfied for agent-authored changeset touching %s (%s: require_human_review_for_agents): requires 1 human approval, has %d",
		pathDesc, configPath, humanCount)
}

func formatProtectedHarnessBlockReason(matchedPaths []string, configPath, ownerDesc string, humanCount int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	return fmt.Sprintf("path owner human approvals not satisfied for protected agent harness path %s (%s: protect_agent_harness): requires 1 human approval from %s, has %d",
		pathDesc, configPath, ownerDesc, humanCount)
}

func formatMatchedPathList(matchedPaths []string) string {
	switch len(matchedPaths) {
	case 0:
		return "owned paths"
	case 1:
		return matchedPaths[0]
	case 2:
		return matchedPaths[0] + ", " + matchedPaths[1]
	default:
		return fmt.Sprintf("%s (+%d more)", matchedPaths[0], len(matchedPaths)-1)
	}
}

// validateOwnersConfigEdits validates any uploaded or copied .gitslice/config.yaml
// or legacy .gitslice/owners.yaml file edit on patchset creation so invalid
// owner configs cannot be staged.
func (s *ChangesetService) validateOwnersConfigEdits(ctx context.Context, baseTreeID string, edits []*corev1.FileEdit) error {
	if len(edits) == 0 {
		return nil
	}
	var blobIDs []string
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		p := strings.TrimSpace(edit.GetPath())
		if !owners.IsConfigPath(p) {
			continue
		}
		op := strings.ToLower(strings.TrimSpace(edit.GetOp()))
		if op != "delete" && op != "mkdir" && op != "copy" && op != "rename" && op != "move" && edit.GetBlobId() != "" {
			blobIDs = append(blobIDs, edit.GetBlobId())
		}
	}
	var blobs map[string]*corev1.BlobRecord
	if len(blobIDs) > 0 && s.Blobs != nil {
		var err error
		blobs, err = s.Blobs.GetByIDs(ctx, blobIDs)
		if err != nil {
			return grpcError(err)
		}
	}
	files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		p := strings.TrimSpace(edit.GetPath())
		if !owners.IsConfigPath(p) {
			continue
		}
		op := strings.ToLower(strings.TrimSpace(edit.GetOp()))
		if op == "delete" || op == "mkdir" {
			continue
		}
		var data []byte
		if op == "copy" || op == "rename" || op == "move" {
			if baseTreeID == "" || s.Repository == nil || s.ObjectStore == nil {
				continue
			}
			var err error
			data, err = files.ReadFile(ctx, baseTreeID, edit.GetOldPath())
			if errors.Is(err, workflowspec.ErrNotFound) {
				continue
			}
			if err != nil {
				return grpcError(err)
			}
		} else {
			blob := blobs[edit.GetBlobId()]
			if blob == nil || s.ObjectStore == nil {
				continue
			}
			rc, err := s.ObjectStore.Get(ctx, objectstore.BlobKey(blob.ContentHash), 0, 0)
			if err != nil {
				return grpcError(err)
			}
			data, err = io.ReadAll(io.LimitReader(rc, maxWorkflowFileBytes))
			_ = rc.Close()
			if err != nil {
				return grpcError(err)
			}
		}
		if _, _, err := owners.ParseFile(p, data); err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
	}
	return nil
}

func (s *ChangesetService) evaluateAgentApprovalPolicy(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	authorIDs []string,
	approverIDs []string,
	policy owners.AgentApprovalPolicy,
) (storage.AgentApprovalResult, []string, error) {
	needIDs := append(append([]string{}, authorIDs...), approverIDs...)
	if cs != nil {
		for _, app := range cs.GetApprovals() {
			if app != nil && strings.TrimSpace(app.GetSubjectId()) != "" {
				needIDs = append(needIDs, app.GetSubjectId())
			}
		}
	}
	needIDs = uniqueNonEmptyStrings(needIDs...)
	var subjects map[string]storage.Subject
	if s.Auth != nil && len(needIDs) > 0 {
		var err error
		subjects, err = s.Auth.SubjectsByIDs(ctx, needIDs)
		if err != nil {
			return storage.AgentApprovalResult{}, nil, grpcError(err)
		}
	}

	authorFamilySet := map[string]struct{}{}
	addAuthorFam := func(raw string) {
		if norm := model.NormalizeModelFamily(raw); norm != "" {
			authorFamilySet[norm] = struct{}{}
		}
	}
	if cs != nil {
		if attr := cs.GetAttribution(); attr != nil {
			addAuthorFam(attr.GetModelFamily())
			addAuthorFam(attr.GetModel())
		}
		for _, ps := range cs.GetPatchsets() {
			if ps == nil || storage.IsMechanicalPatchsetKind(ps.GetKind()) {
				continue
			}
			if attr := ps.GetAttribution(); attr != nil {
				addAuthorFam(attr.GetModelFamily())
				addAuthorFam(attr.GetModel())
			}
			if conv := ps.GetConversationSummary(); conv != nil {
				for _, m := range conv.GetModels() {
					addAuthorFam(m)
				}
			}
		}
	}
	for _, aid := range authorIDs {
		if subj, ok := subjects[strings.TrimSpace(aid)]; ok {
			addAuthorFam(subj.DefaultModelFamily)
			addAuthorFam(subj.DefaultModel)
		}
	}
	authorFams := make([]string, 0, len(authorFamilySet))
	for fam := range authorFamilySet {
		authorFams = append(authorFams, fam)
	}
	sort.Strings(authorFams)

	candidates := make([]storage.AgentApprovalCandidate, 0, len(approverIDs))
	seenCand := map[string]bool{}
	patchsetID := ""
	if patchset != nil {
		patchsetID = patchset.GetId()
	}
	if cs != nil && patchsetID != "" {
		for _, app := range cs.GetApprovals() {
			if app == nil || app.GetPatchsetId() != patchsetID {
				continue
			}
			sid := strings.TrimSpace(app.GetSubjectId())
			if sid == "" || seenCand[sid] {
				continue
			}
			seenCand[sid] = true
			subj, ok := subjects[sid]
			if !ok {
				subj = storage.Subject{ID: sid}
			}
			attr := app.GetAttribution()
			candidates = append(candidates, storage.AgentApprovalCandidate{
				Subject:       subj,
				Model:         attr.GetModel(),
				ModelFamily:   attr.GetModelFamily(),
				ModelAttested: attr.GetModelAttested(),
			})
		}
	}
	for _, sid := range approverIDs {
		sid = strings.TrimSpace(sid)
		if sid == "" || seenCand[sid] {
			continue
		}
		seenCand[sid] = true
		subj, ok := subjects[sid]
		if !ok {
			subj = storage.Subject{ID: sid}
		}
		candidates = append(candidates, storage.AgentApprovalCandidate{
			Subject: subj,
		})
	}

	res := storage.EvaluateAgentApprovals(storage.AgentApprovalInput{
		AuthorSubjectIDs:    authorIDs,
		AuthorModelFamilies: authorFams,
		Approvals:           candidates,
		Policy:              policy,
	})
	return res, authorFams, nil
}

func severityMeetsGate(severity, gate string) bool {
	sev := strings.ToLower(strings.TrimSpace(severity))
	switch strings.ToLower(strings.TrimSpace(gate)) {
	case "p0":
		return sev == "p0"
	case "p1", "":
		return sev == "p0" || sev == "p1"
	case "p2":
		return sev == "p0" || sev == "p1" || sev == "p2"
	case "all":
		return true
	default:
		return sev == "p0" || sev == "p1"
	}
}

func (s *ChangesetService) countUnresolvedBlockingThreads(ctx context.Context, changesetID, severityGate string) (int32, error) {
	if s.Changesets == nil {
		return 0, nil
	}
	threads, err := s.Changesets.ListReviewThreads(ctx, changesetID, "")
	if err != nil {
		return 0, grpcError(err)
	}
	var count int32
	for _, th := range threads {
		if th == nil || strings.EqualFold(th.GetStatus(), "resolved") {
			continue
		}
		if severityMeetsGate(th.GetSeverity(), severityGate) {
			count++
		}
	}
	return count, nil
}

func (s *ChangesetService) countChangesRequestedOnPatchset(ctx context.Context, changesetID, patchsetID string) (int32, error) {
	if s.Changesets == nil {
		return 0, nil
	}
	reviews, err := s.Changesets.ListChangesetReviews(ctx, changesetID)
	if err != nil {
		return 0, grpcError(err)
	}
	latest := make(map[string]string)
	for _, rev := range reviews {
		if rev == nil {
			continue
		}
		if patchsetID != "" && rev.GetPatchsetId() != patchsetID {
			continue
		}
		v := strings.ToLower(strings.TrimSpace(rev.GetVerdict()))
		if v == "approved" || v == "changes_requested" {
			latest[rev.GetSubjectId()] = v
		}
	}
	var count int32
	for _, v := range latest {
		if v == "changes_requested" {
			count++
		}
	}
	return count, nil
}

func formatAgentApprovalLabel(policy owners.AgentApprovalPolicy, authorFams []string) string {
	switch strings.ToLower(strings.TrimSpace(policy.ModelPolicy)) {
	case owners.AgentModelPolicyDifferentFamily:
		if len(authorFams) > 0 {
			return fmt.Sprintf("Agent approval (different family from %s)", strings.Join(authorFams, ", "))
		}
		return "Agent approval (different model family)"
	case owners.AgentModelPolicySameFamily:
		if len(authorFams) > 0 {
			return fmt.Sprintf("Agent approval (same family: %s)", strings.Join(authorFams, ", "))
		}
		return "Agent approval (same model family)"
	case owners.AgentModelPolicySpecificFamily:
		return fmt.Sprintf("Agent approval (%s)", strings.Join(policy.ModelFamilies, " or "))
	default:
		if len(policy.ModelFamilies) > 0 {
			return fmt.Sprintf("Agent approval (%s)", strings.Join(policy.ModelFamilies, ", "))
		}
		return "Agent approval"
	}
}

func formatAgentApprovalBlockReason(matchedPaths []string, configPath string, policy owners.AgentApprovalPolicy, authorFams []string, matchedCount int) string {
	pathDesc := formatMatchedPathList(matchedPaths)
	label := formatAgentApprovalLabel(policy, authorFams)
	attestNote := ""
	if policy.RequireTrustedAttestation {
		attestNote = " with trusted model attestation"
	}
	return fmt.Sprintf("%s not satisfied for %s (%s): requires %d distinct non-author agent approval(s)%s, has %d",
		label, pathDesc, configPath, policy.Require, attestNote, matchedCount)
}
