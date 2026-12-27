package service

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// reuseIdenticalTreeChecks carries forward passing check runs (and their
// underlying check_results rows) onto patchset when:
//  1. An earlier patchset of the same changeset produced the exact same
//     cryptographic repository ResultTreeId (e.g., pure restack after parent lands), OR
//  2. The patchset is a server pushrebase (SubmitMergeKind) onto a newer head
//     whose intervening commits are strictly path-disjoint from the changeset's
//     edited paths, touched no sensitive policy/build/manifest files, had all
//     required checks passing on the prior patchset, and did not overlap any
//     carried check's `paths:` trigger or build/include inputs.
//
// Non-passing checks are never carried forward so retries and flaky failures
// still re-run.
func (s *ChangesetService) reuseIdenticalTreeChecks(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	alreadyRecorded []*corev1.BundledCheckRun,
) map[string]struct{} {
	reused := map[string]struct{}{}
	if s == nil || s.Checks == nil || cs == nil || patchset == nil {
		return reused
	}
	treeID := strings.TrimSpace(patchset.GetResultTreeId())
	if treeID == "" || len(patchset.GetConflicts()) > 0 {
		return reused
	}

	seen := map[string]bool{}
	for _, bundled := range alreadyRecorded {
		if bundled == nil {
			continue
		}
		if name := strings.TrimSpace(bundled.GetName()); name != "" {
			seen[name] = true
		}
	}
	if existingRuns, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId()); err == nil {
		for _, cr := range existingRuns {
			if cr.GetIsPreview() {
				continue
			}
			if name := strings.TrimSpace(cr.GetCheckName()); name != "" {
				seen[name] = true
				if cr.GetStatus() == "passed" {
					reused[name] = struct{}{}
				}
			}
		}
	}

	var (
		identicalSlice       *corev1.Slice
		identicalHasCIDaemon bool
		identicalHeadCommit  string
		identicalHeadTree    string
		identicalHeadLoaded  bool
		identicalRequiredSet map[string]struct{}
	)
	ensureIdenticalSelfGate := func() {
		if identicalHeadLoaded {
			return
		}
		identicalHeadLoaded = true
		if s.Slices == nil || s.Repository == nil {
			return
		}
		sl, serr := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
		if serr != nil || sl == nil {
			return
		}
		identicalSlice = sl
		identicalHasCIDaemon = s.hasCIDaemonForSlice(ctx, sl)
		if !identicalHasCIDaemon {
			return
		}
		if hc, herr := targetRefHeadCommitID(ctx, s.Repository, cs); herr == nil && strings.TrimSpace(hc) != "" {
			identicalHeadCommit = strings.TrimSpace(hc)
			if ht, terr := s.Repository.RootTreeForCommit(ctx, identicalHeadCommit); terr == nil {
				identicalHeadTree = strings.TrimSpace(ht)
			}
			if reqs, rerr := s.allRequiredChecksForPatchset(ctx, cs, sl, patchset, identicalHeadCommit); rerr == nil {
				identicalRequiredSet = make(map[string]struct{}, len(reqs))
				for _, r := range reqs {
					identicalRequiredSet[r] = struct{}{}
				}
			}
		}
	}

	matchedIdenticalTree := false
	patchsets := cs.GetPatchsets()
	for i := len(patchsets) - 1; i >= 0; i-- {
		prev := patchsets[i]
		if prev == nil || prev.GetId() == "" || prev.GetId() == patchset.GetId() {
			continue
		}
		if strings.TrimSpace(prev.GetResultTreeId()) != treeID || len(prev.GetConflicts()) > 0 {
			continue
		}
		matchedIdenticalTree = true

		runs, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), prev.GetId())
		if err != nil {
			continue
		}
		latestByName := latestCheckRunsByName(runs)
		for name, prevRun := range latestByName {
			if seen[name] {
				continue
			}
			seen[name] = true
			if prevRun.GetStatus() != "passed" {
				continue
			}
			if prevRun.GetProvenance() == "self" {
				ensureIdenticalSelfGate()
				if identicalHasCIDaemon {
					if _, isReq := identicalRequiredSet[name]; isReq {
						if !s.canCarryOverSelfCheck(ctx, cs, identicalSlice, patchset, identicalHeadCommit, identicalHeadTree, name) {
							continue
						}
						if invalidated, _, invErr := s.baseChangeInvalidatesCheck(
							ctx, cs, identicalSlice, patchset, patchset.GetBaseCommitId(), identicalHeadCommit, identicalHeadTree, name, DefaultCheckCarryoverPolicy(),
						); invErr != nil || invalidated {
							continue
						}
					}
				}
			}
			summary := reusedCheckSummary(prev.GetNumber(), prevRun.GetSummary())
			if s.recordCarriedCheckRun(ctx, cs, patchset, name, prevRun, summary) {
				reused[name] = struct{}{}
			}
		}
	}

	// Optimistic pushrebase / clean rebase carryover: when a mechanical rebase
	// (SubmitMergeKind from mergeStaleOnSubmit, or RestackKind from `gs sync`
	// / stack Restack) advances onto a newer target_ref head with strictly
	// path-disjoint upstream commits, carry over passing checks when safe.
	if isCarryoverEligiblePatchsetKind(patchset.GetKind()) && !matchedIdenticalTree {
		carried := s.carryOverPathDisjointPushrebaseChecks(ctx, cs, patchset, seen, DefaultCheckCarryoverPolicy())
		for name := range carried {
			reused[name] = struct{}{}
		}
	}
	return reused
}

func isCarryoverEligiblePatchsetKind(kind string) bool {
	return kind == storage.SubmitMergeKind || kind == storage.RestackKind
}

func (s *ChangesetService) recordCarriedCheckRun(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	checkName string,
	prevRun *corev1.CheckRun,
	summary string,
) bool {
	created, createErr := s.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      patchset.GetId(),
		CheckName:       checkName,
		DaemonID:        prevRun.GetDaemonId(),
		Provenance:      prevRun.GetProvenance(),
		Status:          "running",
		AutomationRunID: prevRun.GetAutomationRunId(),
	})
	if createErr != nil {
		slog.Warn("failed to create reused check run", "changeset_id", cs.GetId(), "patchset_id", patchset.GetId(), "check", checkName, "error", createErr)
		return false
	}
	if detailsURL := strings.TrimSpace(prevRun.GetDetailsUrl()); detailsURL != "" {
		_, _ = s.Checks.SetCheckRunDetails(ctx, created.GetId(), storage.CheckRunDetails{
			DetailsURL: detailsURL,
			Summary:    summary,
		})
	}
	if _, updateErr := s.Checks.UpdateCheckRunStatus(ctx, created.GetId(), "passed", 0, summary); updateErr != nil {
		slog.Warn("failed to complete reused check run", "run_id", created.GetId(), "changeset_id", cs.GetId(), "patchset_id", patchset.GetId(), "check", checkName, "error", updateErr)
		return false
	}
	return true
}

func (s *ChangesetService) carryOverPathDisjointPushrebaseChecks(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	alreadySeen map[string]bool,
	policy CheckCarryoverPolicy,
) map[string]struct{} {
	carried := map[string]struct{}{}
	decision, err := s.EvaluatePathDisjointCarryover(ctx, cs, patchset, policy)
	if err != nil {
		slog.Warn("path-disjoint check carryover evaluation failed; falling back to CI", "changeset_id", cs.GetId(), "patchset_id", patchset.GetId(), "error", err)
		return carried
	}
	if !decision.Allowed || decision.FromPatchset == nil {
		return carried
	}
	for _, name := range decision.CarriedChecks {
		if alreadySeen[name] {
			continue
		}
		prevRun := decision.EligibleRuns[name]
		if prevRun == nil {
			continue
		}
		meta := CheckCarryoverMetadata{
			Strategy:       carryoverStrategyPathDisjoint,
			FromPatchsetID: decision.FromPatchset.GetId(),
			FromPatchsetNo: decision.FromPatchset.GetNumber(),
			FromBaseCommit: decision.FromPatchset.GetBaseCommitId(),
			ToBaseCommit:   patchset.GetBaseCommitId(),
		}
		summary := FormatCarryoverSummary(meta, prevRun.GetSummary())
		if s.recordCarriedCheckRun(ctx, cs, patchset, name, prevRun, summary) {
			carried[name] = struct{}{}
			alreadySeen[name] = true
		}
	}
	return carried
}

// EvaluatePathDisjointCarryover evaluates whether passing check runs from the
// immediate predecessor patchset of patchset can be safely carried over onto
// patchset after a pushrebase onto a newer base commit.
func (s *ChangesetService) EvaluatePathDisjointCarryover(
	ctx context.Context,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
	policy CheckCarryoverPolicy,
) (CarryoverDecision, error) {
	decision := CarryoverDecision{
		DisqualifiedChecks: map[string]string{},
		EligibleRuns:       map[string]*corev1.CheckRun{},
	}
	if s == nil || s.Checks == nil || s.Repository == nil || s.Slices == nil || cs == nil || patchset == nil {
		decision.Reason = "carryover dependencies not configured"
		return decision, nil
	}
	if !isCarryoverEligiblePatchsetKind(patchset.GetKind()) {
		decision.Reason = fmt.Sprintf("patchset kind %q is not a mechanical rebase/pushrebase", patchset.GetKind())
		return decision, nil
	}
	if len(patchset.GetConflicts()) > 0 {
		decision.Reason = "rebased patchset has conflicts"
		return decision, nil
	}
	prev := immediatePriorPatchset(cs, patchset)
	if prev == nil {
		decision.Reason = "no prior patchset available"
		return decision, nil
	}
	decision.FromPatchset = prev
	if len(prev.GetConflicts()) > 0 || prev.GetKind() == "conflict" {
		decision.Reason = "prior patchset had conflicts"
		return decision, nil
	}
	oldBase := strings.TrimSpace(prev.GetBaseCommitId())
	newBase := strings.TrimSpace(patchset.GetBaseCommitId())
	if oldBase == "" || newBase == "" || oldBase == newBase {
		decision.Reason = "base commit did not advance cleanly"
		return decision, nil
	}
	// Fail closed if edits or touched path bases changed during rebase (e.g., a
	// 3-way text merge modified a file both sides touched).
	if !patchsetEditsAndBasesEquivalent(prev, patchset) {
		decision.Reason = "rebased edits or path bases differ from prior patchset"
		return decision, nil
	}

	slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if err != nil {
		return decision, err
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())

	// Never carry over when .gitslice/merge.yaml requires a recheck or regeneration.
	mergeEval, err := evaluateMergedPatchsetRules(ctx, s.Repository, s.ObjectStore, cs, patchset)
	if err != nil {
		return decision, err
	}
	if len(mergeEval.RecheckChecks) > 0 || len(mergeEval.RecheckRequiredPaths) > 0 || len(mergeEval.RegenerateByCheck) > 0 {
		decision.Reason = "hot-file merge.yaml rules require recheck or regeneration"
		return decision, nil
	}

	oldRootTree, err := s.Repository.RootTreeForCommit(ctx, oldBase)
	if err != nil {
		return decision, err
	}
	newRootTree, err := s.Repository.RootTreeForCommit(ctx, newBase)
	if err != nil {
		return decision, err
	}
	changedEntries, removedPaths, err := s.Repository.DiffTreeAtTree(ctx, oldRootTree, newRootTree, "/")
	if err != nil {
		return decision, err
	}
	upstreamPaths := collectDiffPaths(changedEntries, removedPaths)
	editedPaths := collectPatchsetEditedPaths(prev, patchset)
	decision.UpstreamPaths = upstreamPaths
	decision.EditedPaths = editedPaths
	if len(editedPaths) == 0 {
		decision.Reason = "changeset has no edited paths"
		return decision, nil
	}

	// 1. Check strict path disjointness between upstream changes and edited paths.
	for _, u := range upstreamPaths {
		for _, e := range editedPaths {
			if pathsOverlap(u, e) {
				decision.Reason = fmt.Sprintf("upstream path %s overlaps edited path %s", u, e)
				return decision, nil
			}
		}
	}

	// 2. Reject carryover if any upstream change touched a sensitive global/policy/build file.
	for _, u := range upstreamPaths {
		if sensitive, why := policy.IsSensitivePath(u, account); sensitive {
			decision.Reason = fmt.Sprintf("upstream change to sensitive path %s (%s)", u, why)
			return decision, nil
		}
	}

	// 3. Determine all required checks on the new head tree and verify EVERY
	// required check passed on the prior patchset.
	requiredChecks, err := s.allRequiredChecksForPatchset(ctx, cs, slice, patchset, newBase)
	if err != nil {
		return decision, err
	}
	decision.RequiredChecks = requiredChecks

	prevRuns, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), prev.GetId())
	if err != nil {
		return decision, err
	}
	latestByName := latestCheckRunsByName(prevRuns)
	hasCIDaemon := s.hasCIDaemonForSlice(ctx, slice)

	for _, reqName := range requiredChecks {
		run := latestByName[reqName]
		if run == nil {
			decision.Reason = fmt.Sprintf("required check %q has no run on previous patchset %d", reqName, prev.GetNumber())
			return decision, nil
		}
		if run.GetStatus() != "passed" {
			decision.Reason = fmt.Sprintf("required check %q did not pass on previous patchset %d (status=%s)", reqName, prev.GetNumber(), run.GetStatus())
			return decision, nil
		}
		if hasCIDaemon && run.GetProvenance() == "self" && !s.canCarryOverSelfCheck(ctx, cs, slice, patchset, newBase, newRootTree, reqName) {
			decision.Reason = fmt.Sprintf("required check %q has self provenance ineligible under check local_ci policy", reqName)
			return decision, nil
		}
	}

	// 4. Verify per-check paths triggers, defining-directory scopes, include
	// paths, and container build inputs against upstream changed paths.
	logicalUpstream := logicalPathsForAccount(account, upstreamPaths)
	var files TreeFiles
	hasFiles := s.Repository != nil && s.ObjectStore != nil
	if hasFiles {
		files = TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
	}

	requiredSet := make(map[string]struct{}, len(requiredChecks))
	for _, name := range requiredChecks {
		requiredSet[name] = struct{}{}
	}

	candidateNames := make([]string, 0, len(latestByName))
	for name, run := range latestByName {
		if run == nil || run.GetStatus() != "passed" {
			continue
		}
		if _, isReq := requiredSet[name]; isReq && hasCIDaemon && run.GetProvenance() == "self" && !s.canCarryOverSelfCheck(ctx, cs, slice, patchset, newBase, newRootTree, name) {
			decision.DisqualifiedChecks[name] = "self provenance not eligible under check local_ci policy"
			continue
		}
		candidateNames = append(candidateNames, name)
	}
	sort.Strings(candidateNames)

	for _, name := range candidateNames {
		if hasFiles && len(logicalUpstream) > 0 {
			overlap, why, checkErr := checkDefinitionOverlapsUpstream(ctx, files, account, newRootTree, name, logicalUpstream, policy.StrictRootCheckScope)
			if checkErr != nil {
				// Fail closed on any config resolution error.
				decision.DisqualifiedChecks[name] = fmt.Sprintf("failed to resolve check definition: %v", checkErr)
				continue
			}
			if overlap {
				decision.DisqualifiedChecks[name] = why
				continue
			}
		}
		decision.CarriedChecks = append(decision.CarriedChecks, name)
		decision.EligibleRuns[name] = latestByName[name]
	}

	allReqCarried := true
	for _, reqName := range requiredChecks {
		if _, ok := decision.EligibleRuns[reqName]; !ok {
			allReqCarried = false
			break
		}
	}
	decision.AllRequiredCarried = allReqCarried

	if len(decision.CarriedChecks) == 0 {
		if len(decision.DisqualifiedChecks) > 0 {
			for _, reqName := range requiredChecks {
				if why, ok := decision.DisqualifiedChecks[reqName]; ok {
					decision.Reason = fmt.Sprintf("check %q disqualified: %s", reqName, why)
					return decision, nil
				}
			}
			for name, why := range decision.DisqualifiedChecks {
				decision.Reason = fmt.Sprintf("check %q disqualified: %s", name, why)
				return decision, nil
			}
		}
		decision.Reason = "no passing checks eligible for carryover"
		return decision, nil
	}

	decision.Allowed = true
	return decision, nil
}

func (s *ChangesetService) allRequiredChecksForPatchset(
	ctx context.Context,
	cs *corev1.Changeset,
	slice *corev1.Slice,
	patchset *corev1.Patchset,
	headCommitID string,
) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, name := range cs.GetSubmitRequirements().GetRequiredChecks() {
		add(name)
	}
	for _, name := range patchset.GetSubmitRequirements().GetRequiredChecks() {
		add(name)
	}
	folderRequired, err := s.folderRequiredChecksAtCommit(ctx, cs, patchset, headCommitID)
	if err != nil {
		return nil, err
	}
	for _, name := range folderRequired {
		add(name)
	}
	sort.Strings(out)
	return out, nil
}
