package storage

import (
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/owners"
)

// ControllerApprovalInput describes the authors, candidate approvers, and
// optional ownership/group constraints for controller-deduplicated approval
// evaluation.
type ControllerApprovalInput struct {
	Authors                 []Subject
	Approvers               []Subject
	AllowedSubjects         []Subject
	AllowedSubjectIDs       map[string]bool
	RestrictToAllowed       bool
	CountSelfAuthorApproval bool
	SelfOwnBySubject        bool
}

// ControllerApprovalResult reports distinct controller approvals and distinct
// human ("user") approvals satisfied under ControllerApprovalInput.
type ControllerApprovalResult struct {
	ControllerCount int32
	HumanCount      int32
}

// EvaluateControllerApprovals evaluates controller-deduplicated approvals and
// human approvals across slice submit requirements, .gitslice rules, and path
// owner rules. Unclaimed agents (empty ControllerSubjectID) never count as
// owners or approvers.
func EvaluateControllerApprovals(in ControllerApprovalInput) ControllerApprovalResult {
	excludedIDs := make(map[string]struct{}, len(in.Authors))
	excludedControllers := make(map[string]struct{}, len(in.Authors))
	ownerControllers := make(map[string]bool, len(in.AllowedSubjects))
	if in.CountSelfAuthorApproval && !in.SelfOwnBySubject {
		for _, owner := range in.AllowedSubjects {
			ctrl := strings.TrimSpace(owner.ControllerSubjectID)
			if ctrl == "" {
				continue
			}
			ownerControllers[ctrl] = true
		}
	}

	seenAuthors := make(map[string]struct{}, len(in.Authors))
	allAuthorsClaimed := false
	allAuthorsOwn := false
	allAuthorsHuman := false
	for _, author := range in.Authors {
		id := strings.TrimSpace(author.ID)
		ctrl := strings.TrimSpace(author.ControllerSubjectID)
		if id != "" {
			excludedIDs[id] = struct{}{}
		}
		if ctrl != "" {
			excludedControllers[ctrl] = struct{}{}
		}
		if id == "" && ctrl == "" {
			continue
		}
		key := id
		if key == "" {
			key = "ctrl:" + ctrl
		}
		if _, dup := seenAuthors[key]; dup {
			continue
		}
		if len(seenAuthors) == 0 {
			allAuthorsClaimed = true
			allAuthorsOwn = true
			allAuthorsHuman = true
		}
		seenAuthors[key] = struct{}{}
		if !strings.EqualFold(strings.TrimSpace(author.Kind), "user") {
			allAuthorsHuman = false
		}
		if ctrl == "" {
			allAuthorsClaimed = false
			allAuthorsOwn = false
			allAuthorsHuman = false
			continue
		}
		if in.CountSelfAuthorApproval {
			if in.SelfOwnBySubject {
				if !in.AllowedSubjectIDs[id] {
					allAuthorsOwn = false
				}
			} else if !ownerControllers[ctrl] {
				allAuthorsOwn = false
			}
		}
	}

	candidates := in.Approvers
	if in.RestrictToAllowed {
		candidates = FilterApproversByMembership(candidates, in.AllowedSubjectIDs)
	}
	eligible := filterEligibleApprovers(candidates, excludedIDs, excludedControllers)
	res := ControllerApprovalResult{
		ControllerCount: DistinctControllerApprovalCount(eligible),
		HumanCount:      DistinctHumanApprovalCount(eligible),
	}
	if in.CountSelfAuthorApproval {
		// Under ownership rules, a human owner may explicitly approve a
		// changeset authored by their own agent (different subject ID, same
		// controller) to satisfy require_human, without double-counting either
		// ControllerCount or any human who directly authored the changeset.
		// Under SelfOwnBySubject rules (such as .gitslice/** admin approval),
		// an explicit human approval from an allowed subject also satisfies
		// that controller's approval when a non-allowed agent under the same
		// controller authored the changeset — while sibling agents still do not
		// count and the controller is never double-counted.
		countedControllers := make(map[string]struct{}, len(eligible)+len(excludedControllers))
		for _, a := range eligible {
			if ctrl := strings.TrimSpace(a.ControllerSubjectID); ctrl != "" {
				countedControllers[ctrl] = struct{}{}
			}
		}
		seenHumans := make(map[string]struct{}, len(eligible)+len(candidates))
		for _, a := range eligible {
			if strings.EqualFold(strings.TrimSpace(a.Kind), "user") {
				if id := strings.TrimSpace(a.ID); id != "" {
					seenHumans[id] = struct{}{}
				}
			}
		}
		for _, a := range candidates {
			id := strings.TrimSpace(a.ID)
			ctrl := strings.TrimSpace(a.ControllerSubjectID)
			if id == "" || ctrl == "" || !strings.EqualFold(strings.TrimSpace(a.Kind), "user") {
				continue
			}
			if _, isDirectAuthor := excludedIDs[id]; isDirectAuthor {
				continue
			}
			seenHumans[id] = struct{}{}
			if in.SelfOwnBySubject {
				countedControllers[ctrl] = struct{}{}
			}
		}
		if allAuthorsClaimed && allAuthorsOwn {
			for ctrl := range excludedControllers {
				countedControllers[ctrl] = struct{}{}
			}
			if allAuthorsHuman {
				for _, author := range in.Authors {
					if id := strings.TrimSpace(author.ID); id != "" && strings.EqualFold(strings.TrimSpace(author.Kind), "user") {
						seenHumans[id] = struct{}{}
					}
				}
			}
		}
		res.ControllerCount = int32(len(countedControllers))
		res.HumanCount = int32(len(seenHumans))
	}
	return res
}

func filterEligibleApprovers(approvers []Subject, excludedIDs, excludedControllers map[string]struct{}) []Subject {
	out := make([]Subject, 0, len(approvers))
	for _, approver := range approvers {
		id := strings.TrimSpace(approver.ID)
		ctrl := strings.TrimSpace(approver.ControllerSubjectID)
		if id == "" || ctrl == "" {
			continue
		}
		if _, skip := excludedIDs[id]; skip {
			continue
		}
		if _, skip := excludedControllers[ctrl]; skip {
			continue
		}
		out = append(out, Subject{
			ID:                  id,
			Kind:                strings.TrimSpace(approver.Kind),
			ControllerSubjectID: ctrl,
			DisplayName:         approver.DisplayName,
			DefaultModel:        approver.DefaultModel,
			DefaultModelFamily:  approver.DefaultModelFamily,
		})
	}
	return out
}

// AgentApprovalCandidate represents one approval on the current patchset with
// its resolved subject and captured model attribution.
type AgentApprovalCandidate struct {
	Subject       Subject
	Model         string
	ModelFamily   string
	ModelAttested bool
}

// AgentApprovalInput describes the changeset's authors, author model families,
// candidate approvals on the current patchset, and the AgentApprovalPolicy to
// evaluate.
type AgentApprovalInput struct {
	AuthorSubjectIDs    []string
	AuthorModelFamilies []string
	Approvals           []AgentApprovalCandidate
	Policy              owners.AgentApprovalPolicy
}

// AgentApprovalResult reports distinct non-author agent approvals matching the
// configured model-family and attestation policy.
type AgentApprovalResult struct {
	MatchedCount    int32
	MatchedSubjects []Subject
	MatchedFamilies []string
}

// EvaluateAgentApprovals counts distinct non-author agent subjects whose
// approval satisfies Policy. Unlike human/owner approval rules, distinct agents
// owned by the same human controller count independently so two collaborating
// agents (e.g. a Google Neon builder and an OpenAI GPT reviewer) can satisfy
// cross-model review gates, while direct self-approval by any changeset author
// is always excluded.
func EvaluateAgentApprovals(in AgentApprovalInput) AgentApprovalResult {
	excludedAuthors := make(map[string]struct{}, len(in.AuthorSubjectIDs))
	for _, id := range in.AuthorSubjectIDs {
		if id = strings.TrimSpace(id); id != "" {
			excludedAuthors[id] = struct{}{}
		}
	}
	authorFamilies := make(map[string]struct{}, len(in.AuthorModelFamilies))
	for _, fam := range in.AuthorModelFamilies {
		if norm := model.NormalizeModelFamily(fam); norm != "" {
			authorFamilies[norm] = struct{}{}
		}
	}
	policy := strings.ToLower(strings.TrimSpace(in.Policy.ModelPolicy))
	if policy == "" {
		policy = owners.AgentModelPolicyAny
	}
	allowedFamilies := make(map[string]struct{}, len(in.Policy.ModelFamilies))
	for _, fam := range in.Policy.ModelFamilies {
		if norm := model.NormalizeModelFamily(fam); norm != "" {
			allowedFamilies[norm] = struct{}{}
		}
	}

	seenSubjects := make(map[string]struct{}, len(in.Approvals))
	seenFamilies := make(map[string]struct{}, len(in.Approvals))
	var res AgentApprovalResult

	for _, cand := range in.Approvals {
		id := strings.TrimSpace(cand.Subject.ID)
		if id == "" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(cand.Subject.Kind), "agent") {
			continue
		}
		if _, isAuthor := excludedAuthors[id]; isAuthor {
			continue
		}
		if _, dup := seenSubjects[id]; dup {
			continue
		}

		attested := cand.ModelAttested
		fam := model.NormalizeModelFamily(cand.ModelFamily)
		if fam == "" {
			fam = model.NormalizeModelFamily(cand.Model)
		}
		if fam == "" {
			fam = model.NormalizeModelFamily(cand.Subject.DefaultModelFamily)
			if fam == "" {
				fam = model.NormalizeModelFamily(cand.Subject.DefaultModel)
			}
			if fam != "" {
				attested = true
			}
		}

		if in.Policy.RequireTrustedAttestation && !attested {
			continue
		}

		matched := false
		switch policy {
		case owners.AgentModelPolicyAny:
			if len(allowedFamilies) == 0 {
				matched = true
			} else if fam != "" {
				_, matched = allowedFamilies[fam]
			}
		case owners.AgentModelPolicySameFamily:
			if fam != "" {
				if len(authorFamilies) == 0 {
					matched = true
				} else {
					_, matched = authorFamilies[fam]
				}
				if matched && len(allowedFamilies) > 0 {
					_, matched = allowedFamilies[fam]
				}
			}
		case owners.AgentModelPolicyDifferentFamily:
			if fam != "" {
				_, sameAsAuthor := authorFamilies[fam]
				matched = !sameAsAuthor
				if matched && len(allowedFamilies) > 0 {
					_, matched = allowedFamilies[fam]
				}
			}
		case owners.AgentModelPolicySpecificFamily:
			if fam != "" {
				_, matched = allowedFamilies[fam]
			}
		}
		if !matched {
			continue
		}

		seenSubjects[id] = struct{}{}
		res.MatchedSubjects = append(res.MatchedSubjects, cand.Subject)
		if fam != "" {
			seenFamilies[fam] = struct{}{}
		}
	}

	res.MatchedCount = int32(len(res.MatchedSubjects))
	if len(seenFamilies) > 0 {
		res.MatchedFamilies = make([]string, 0, len(seenFamilies))
		for fam := range seenFamilies {
			res.MatchedFamilies = append(res.MatchedFamilies, fam)
		}
		sort.Strings(res.MatchedFamilies)
	}
	return res
}
