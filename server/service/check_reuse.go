package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const (
	carryoverStrategyPathDisjoint = "path_disjoint_pushrebase"
	carryoverSummaryPrefix        = "carried over passing result from patchset "
)

// CheckCarryoverPolicy controls when passing checks from a previous patchset
// may be safely carried over onto a server-rebased (pushrebase) patchset whose
// base commit moved forward on target_ref.
//
// Policy evaluation is strictly fail-closed: any overlap with edited paths,
// any modification to .gitslice/** or sensitive global/build/manifest files,
// any missing/non-passing required check, or any check trigger/input overlap
// refuses carryover and forces a fresh CI run.
type CheckCarryoverPolicy struct {
	// SensitivePathGlobs lists path globs (matched against account-relative
	// logical paths) that invalidate optimistic check carryover whenever any
	// upstream commit between old base and new head touches them.
	SensitivePathGlobs []string

	// AllowedUpstreamGlobs, when non-empty, further restricts carryover so
	// EVERY upstream changed path must match at least one allowed glob (in
	// addition to not matching any SensitivePathGlobs or .gitslice/**).
	AllowedUpstreamGlobs []string

	// StrictRootCheckScope, when true, refuses to carry over root-level checks
	// that omit an explicit `paths:` filter.
	StrictRootCheckScope bool
}

// DefaultCheckCarryoverPolicy returns a conservative default carryover policy
// that blocks carryover whenever policy, CI, container, build, vendored, or
// dependency manifest files changed upstream. Glob matching is case-insensitive.
//
// Note: a root-level check in `/.gitslice/checks.yaml` with no `paths:` filter
// still carries over when upstream touched only strictly disjoint non-sensitive
// paths outside the check's `working_dir`, `include:`, and `build:` inputs;
// set StrictRootCheckScope=true to require an explicit `paths:` filter on root
// checks before carrying them over.
func DefaultCheckCarryoverPolicy() CheckCarryoverPolicy {
	return CheckCarryoverPolicy{
		SensitivePathGlobs: []string{
			// Gitslice policy & CI definitions (also enforced unconditionally via touchesGitslice).
			".gitslice/**",
			"**/.gitslice/**",
			// CI / workflow infrastructure.
			"ci/**",
			".github/**",
			".gitlab-ci.yml",
			".circleci/**",
			".buildkite/**",
			".gitmodules",
			// Containers, makefiles & toolchain pins.
			"dockerfile",
			"**/dockerfile",
			"dockerfile.*",
			"**/dockerfile.*",
			"*.dockerfile",
			"**/*.dockerfile",
			"containerfile",
			"**/containerfile",
			"containerfile.*",
			"**/containerfile.*",
			".dockerignore",
			"**/.dockerignore",
			"docker-compose*.yml",
			"**/docker-compose*.yml",
			"docker-compose*.yaml",
			"**/docker-compose*.yaml",
			"makefile",
			"**/makefile",
			"gnumakefile",
			"**/gnumakefile",
			"*.mk",
			"**/*.mk",
			".tool-versions",
			"**/.tool-versions",
			".go-version",
			"**/.go-version",
			".nvmrc",
			"**/.nvmrc",
			".node-version",
			"**/.node-version",
			".python-version",
			"**/.python-version",
			".golangci.yml",
			"**/.golangci.yml",
			".golangci.yaml",
			"**/.golangci.yaml",
			// Go modules, workspaces & vendor trees.
			"go.mod",
			"**/go.mod",
			"go.sum",
			"**/go.sum",
			"go.work",
			"**/go.work",
			"go.work.sum",
			"**/go.work.sum",
			"vendor/**",
			"**/vendor/**",
			// JavaScript / TypeScript manifests & lockfiles.
			"package.json",
			"**/package.json",
			"package-lock.json",
			"**/package-lock.json",
			"pnpm-lock.yaml",
			"**/pnpm-lock.yaml",
			"pnpm-workspace.yaml",
			"**/pnpm-workspace.yaml",
			"yarn.lock",
			"**/yarn.lock",
			"bun.lock",
			"**/bun.lock",
			"bun.lockb",
			"**/bun.lockb",
			"tsconfig.json",
			"**/tsconfig.json",
			"tsconfig.*.json",
			"**/tsconfig.*.json",
			// Rust / Python / Ruby / Bazel / Nix / JVM / CMake manifests.
			"cargo.toml",
			"**/cargo.toml",
			"cargo.lock",
			"**/cargo.lock",
			"pyproject.toml",
			"**/pyproject.toml",
			"poetry.lock",
			"**/poetry.lock",
			"uv.lock",
			"**/uv.lock",
			"setup.py",
			"**/setup.py",
			"setup.cfg",
			"**/setup.cfg",
			"requirements*.txt",
			"**/requirements*.txt",
			"gemfile",
			"**/gemfile",
			"gemfile.lock",
			"**/gemfile.lock",
			"workspace",
			"**/workspace",
			"workspace.bazel",
			"**/workspace.bazel",
			"module.bazel",
			"**/module.bazel",
			"build",
			"**/build",
			"build.bazel",
			"**/build.bazel",
			"*.bzl",
			"**/*.bzl",
			".bazelrc",
			"**/.bazelrc",
			"flake.nix",
			"**/flake.nix",
			"flake.lock",
			"**/flake.lock",
			"cmakelists.txt",
			"**/cmakelists.txt",
			"pom.xml",
			"**/pom.xml",
			"build.gradle",
			"**/build.gradle",
			"build.gradle.kts",
			"**/build.gradle.kts",
		},
	}
}

// IsSensitivePath reports whether canonicalPath (under account) is a sensitive
// policy/build/manifest file or fails the policy's optional allowlist.
func (p CheckCarryoverPolicy) IsSensitivePath(canonicalPath, account string) (bool, string) {
	cleaned := canonicalCleanPath(canonicalPath)
	if cleaned == "" {
		return true, "empty path"
	}
	if touchesGitslice(cleaned) {
		return true, ".gitslice policy/config path"
	}
	candidates := candidateLogicalPaths(cleaned, account)
	for _, glob := range p.SensitivePathGlobs {
		glob = strings.ToLower(strings.TrimSpace(glob))
		if glob == "" {
			continue
		}
		for _, cand := range candidates {
			matched, err := doublestar.Match(glob, strings.ToLower(cand))
			if err != nil {
				// Fail closed on invalid policy pattern.
				return true, fmt.Sprintf("invalid sensitive path glob %q", glob)
			}
			if matched {
				return true, fmt.Sprintf("matches sensitive path pattern %q", glob)
			}
		}
	}
	if len(p.AllowedUpstreamGlobs) > 0 {
		allowed := false
		for _, glob := range p.AllowedUpstreamGlobs {
			glob = strings.ToLower(strings.TrimSpace(glob))
			if glob == "" {
				continue
			}
			for _, cand := range candidates {
				matched, err := doublestar.Match(glob, strings.ToLower(cand))
				if err != nil {
					return true, fmt.Sprintf("invalid allowed upstream glob %q", glob)
				}
				if matched {
					allowed = true
					break
				}
			}
			if allowed {
				break
			}
		}
		if !allowed {
			return true, "upstream path outside configured carryover allowlist"
		}
	}
	return false, ""
}

// CheckCarryoverMetadata captures structured provenance embedded in the summary
// of a check run carried over across a path-disjoint optimistic pushrebase.
type CheckCarryoverMetadata struct {
	Strategy       string
	FromPatchsetID string
	FromPatchsetNo int64
	FromBaseCommit string
	ToBaseCommit   string
}

// FormatCarryoverSummary formats a check run summary tagged with structured
// path-disjoint carryover metadata.
func FormatCarryoverSummary(meta CheckCarryoverMetadata, prevSummary string) string {
	strategy := strings.TrimSpace(meta.Strategy)
	if strategy == "" {
		strategy = carryoverStrategyPathDisjoint
	}
	tag := fmt.Sprintf("[carryover=%s from_patchset=%s from_base=%s to_base=%s]",
		strategy,
		strings.TrimSpace(meta.FromPatchsetID),
		shortHotCommitID(meta.FromBaseCommit),
		shortHotCommitID(meta.ToBaseCommit),
	)
	base := fmt.Sprintf("%s%d %s", carryoverSummaryPrefix, meta.FromPatchsetNo, tag)
	prevSummary = strings.TrimSpace(prevSummary)
	if prevSummary == "" ||
		strings.HasPrefix(prevSummary, carryoverSummaryPrefix) ||
		strings.HasPrefix(prevSummary, "reused passing result from patchset ") {
		return base
	}
	return base + ": " + prevSummary
}

// ParseCarryoverMetadata extracts CheckCarryoverMetadata from a check run
// summary produced by FormatCarryoverSummary.
func ParseCarryoverMetadata(summary string) (CheckCarryoverMetadata, bool) {
	summary = strings.TrimSpace(summary)
	if !strings.HasPrefix(summary, carryoverSummaryPrefix) {
		return CheckCarryoverMetadata{}, false
	}
	rest := strings.TrimPrefix(summary, carryoverSummaryPrefix)
	openIdx := strings.Index(rest, "[")
	closeIdx := strings.Index(rest, "]")
	if openIdx <= 0 || closeIdx <= openIdx {
		return CheckCarryoverMetadata{}, false
	}
	psNumStr := strings.TrimSpace(rest[:openIdx])
	psNum, err := strconv.ParseInt(psNumStr, 10, 64)
	if err != nil {
		return CheckCarryoverMetadata{}, false
	}
	meta := CheckCarryoverMetadata{FromPatchsetNo: psNum}
	fields := strings.Fields(rest[openIdx+1 : closeIdx])
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch k {
		case "carryover":
			meta.Strategy = v
		case "from_patchset":
			meta.FromPatchsetID = v
		case "from_base":
			meta.FromBaseCommit = v
		case "to_base":
			meta.ToBaseCommit = v
		}
	}
	if meta.Strategy == "" || meta.FromPatchsetID == "" {
		return CheckCarryoverMetadata{}, false
	}
	return meta, true
}

// CarryoverDecision describes whether path-disjoint optimistic check carryover
// is permitted for a pushrebased patchset and which checks qualify.
type CarryoverDecision struct {
	Allowed            bool
	AllRequiredCarried bool
	Reason             string
	FromPatchset       *corev1.Patchset
	UpstreamPaths      []string
	EditedPaths        []string
	RequiredChecks     []string
	CarriedChecks      []string
	DisqualifiedChecks map[string]string
	EligibleRuns       map[string]*corev1.CheckRun
}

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

// checkDefinitionOverlapsUpstream checks whether any upstream changed logical
// path overlaps an automations.yaml check's `paths:` trigger, defining directory
// (for subfolder automations without `paths:`), `working_dir`, `include:` paths,
// or `build:` Dockerfile/inputs.
func checkDefinitionOverlapsUpstream(
	ctx context.Context,
	files TreeFiles,
	account string,
	rootTreeID string,
	qualifiedCheckName string,
	logicalUpstream []string,
	strictRootScope bool,
) (bool, string, error) {
	definingDir, localName := splitQualifiedCheckID(qualifiedCheckName)
	folder := "/" + strings.Trim(account, "/")
	if definingDir != "" {
		folder += "/" + definingDir
	}
	cfgPath := folder + "/" + automations.FileName
	data, err := files.ReadFile(ctx, rootTreeID, cfgPath)
	if errors.Is(err, automations.ErrNotFound) {
		return false, "", nil
	}
	if err != nil {
		return true, fmt.Sprintf("error reading %s", cfgPath), err
	}
	file, _, err := automations.ParsePartial(data)
	if err != nil || file == nil {
		return true, fmt.Sprintf("error parsing %s", cfgPath), err
	}
	auto, ok := file.Automations[localName]
	if !ok {
		for _, candidate := range file.Automations {
			for _, c := range candidate.Checks {
				if c == localName {
					auto = candidate
					ok = true
					break
				}
			}
			if ok {
				break
			}
		}
	}
	if !ok {
		return false, "", nil
	}

	// 1. Explicit `paths:` trigger check.
	if len(auto.Paths) > 0 {
		for _, pattern := range auto.Paths {
			if !doublestar.ValidatePattern(pattern) {
				return true, fmt.Sprintf("invalid check paths glob %q", pattern), nil
			}
			absolute := strings.HasPrefix(pattern, "/")
			for _, u := range logicalUpstream {
				var target string
				if absolute {
					target = "/" + strings.TrimPrefix(path.Clean("/"+u), "/")
				} else {
					if !logicalPathUnderDir(definingDir, u) {
						continue
					}
					target = logicalRelativeToDir(definingDir, u)
				}
				matched, matchErr := doublestar.Match(pattern, target)
				if matchErr != nil {
					return true, fmt.Sprintf("match check paths glob %q failed", pattern), nil
				}
				if matched {
					return true, fmt.Sprintf("upstream path %q matched check paths trigger %q", u, pattern), nil
				}
			}
		}
	} else {
		// 2. Implicit scope when `paths:` is omitted:
		// For subfolder checks, the check runs on any change under definingDir.
		if definingDir != "" {
			for _, u := range logicalUpstream {
				if logicalPathUnderDir(definingDir, u) {
					return true, fmt.Sprintf("upstream path %q is inside check folder %q", u, definingDir), nil
				}
			}
		} else if strictRootScope {
			return true, "root-level check has no explicit paths filter (strict root scope enabled)", nil
		}
		// If a non-root working_dir is configured, any change under working_dir
		// invalidates carryover.
		if auto.Action.Bash != nil {
			if wd := resolveCheckInputPath(definingDir, auto.Action.Bash.WorkingDir); wd != "" && wd != "/" {
				for _, u := range logicalUpstream {
					if pathsOverlap("/"+strings.TrimPrefix(wd, "/"), "/"+strings.TrimPrefix(u, "/")) {
						return true, fmt.Sprintf("upstream path %q overlaps check working_dir %q", u, wd), nil
					}
				}
			}
		}
	}

	if auto.Action.Bash != nil {
		// 3. Extra materialized `include:` prefixes.
		for _, inc := range auto.Action.Bash.Include {
			resolved := resolveCheckInputPath(definingDir, inc)
			if resolved == "" {
				continue
			}
			for _, u := range logicalUpstream {
				if pathsOverlap("/"+strings.TrimPrefix(resolved, "/"), "/"+strings.TrimPrefix(u, "/")) {
					return true, fmt.Sprintf("upstream path %q overlaps check include %q", u, resolved), nil
				}
			}
		}

		// 4. Container `build:` Dockerfile and inputs.
		if auto.Action.Bash.Build != nil {
			buildCtx := resolveCheckInputPath(definingDir, auto.Action.Bash.Build.Context)
			inputs := make([]string, 0, 1+len(auto.Action.Bash.Build.Inputs))
			if strings.TrimSpace(auto.Action.Bash.Build.Dockerfile) != "" {
				inputs = append(inputs, auto.Action.Bash.Build.Dockerfile)
			}
			inputs = append(inputs, auto.Action.Bash.Build.Inputs...)
			for _, rel := range inputs {
				resolved := resolveCheckInputPath(buildCtx, rel)
				if resolved == "" {
					continue
				}
				for _, u := range logicalUpstream {
					if pathsOverlap("/"+strings.TrimPrefix(resolved, "/"), "/"+strings.TrimPrefix(u, "/")) {
						return true, fmt.Sprintf("upstream path %q overlaps check build input %q", u, resolved), nil
					}
				}
			}
		}
	}

	return false, "", nil
}

func splitQualifiedCheckID(id string) (string, string) {
	id = strings.Trim(strings.TrimSpace(id), "/")
	if idx := strings.LastIndex(id, "/"); idx >= 0 {
		return id[:idx], id[idx+1:]
	}
	return "", id
}

func logicalPathUnderDir(definingDir, logicalPath string) bool {
	if definingDir == "" || definingDir == "/" {
		return true
	}
	return gspaths.Contains("/"+strings.Trim(definingDir, "/"), "/"+strings.TrimPrefix(logicalPath, "/"))
}

func logicalRelativeToDir(definingDir, logicalPath string) string {
	logicalPath = strings.TrimPrefix(logicalPath, "/")
	if definingDir == "" || definingDir == "/" {
		if logicalPath == "" {
			return "."
		}
		return logicalPath
	}
	dir := strings.Trim(definingDir, "/")
	if logicalPath == dir {
		return "."
	}
	return strings.TrimPrefix(logicalPath, dir+"/")
}

func resolveCheckInputPath(baseDir, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." {
		if baseDir == "" || baseDir == "/" {
			return "/"
		}
		return strings.Trim(baseDir, "/")
	}
	if strings.HasPrefix(raw, "/") {
		cleaned := path.Clean(raw)
		if cleaned == "/" {
			return "/"
		}
		return strings.TrimPrefix(cleaned, "/")
	}
	base := "/"
	if baseDir != "" && baseDir != "/" {
		base = "/" + strings.Trim(baseDir, "/")
	}
	cleaned := path.Clean(path.Join(base, raw))
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimPrefix(cleaned, "/")
}

func latestCheckRunsByName(runs []*corev1.CheckRun) map[string]*corev1.CheckRun {
	latest := make(map[string]*corev1.CheckRun, len(runs))
	for _, run := range runs {
		if run == nil {
			continue
		}
		name := strings.TrimSpace(run.GetCheckName())
		if name == "" {
			continue
		}
		cur := latest[name]
		if cur == nil || run.GetAttempt() > cur.GetAttempt() ||
			(run.GetAttempt() == cur.GetAttempt() && run.GetCreatedAt() >= cur.GetCreatedAt()) {
			latest[name] = run
		}
	}
	return latest
}

func immediatePriorPatchset(cs *corev1.Changeset, patchset *corev1.Patchset) *corev1.Patchset {
	if cs == nil || patchset == nil {
		return nil
	}
	patchsets := cs.GetPatchsets()
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i] != nil && patchsets[i].GetId() == patchset.GetId() {
			if i > 0 {
				return patchsets[i-1]
			}
			return nil
		}
	}
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i] != nil && patchsets[i].GetId() != "" && patchsets[i].GetId() != patchset.GetId() {
			return patchsets[i]
		}
	}
	return nil
}

func collectDiffPaths(changed []storage.TreeEntry, removed []string) []string {
	seen := make(map[string]struct{}, len(changed)+len(removed))
	out := make([]string, 0, len(changed)+len(removed))
	add := func(p string) {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for _, entry := range changed {
		add(entry.Path)
	}
	for _, p := range removed {
		add(p)
	}
	sort.Strings(out)
	return out
}

func collectPatchsetEditedPaths(patchsets ...*corev1.Patchset) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		cleaned := canonicalCleanPath(p)
		if cleaned == "" || cleaned == "/" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for _, ps := range patchsets {
		if ps == nil {
			continue
		}
		for _, p := range ps.GetChangedPaths() {
			add(p)
		}
		for _, edit := range ps.GetFileEdits() {
			if edit == nil {
				continue
			}
			add(edit.GetPath())
			add(edit.GetOldPath())
		}
	}
	sort.Strings(out)
	return out
}

func canonicalCleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func candidateLogicalPaths(canonicalPath, account string) []string {
	trimmed := strings.TrimPrefix(canonicalPath, "/")
	if trimmed == "" {
		return nil
	}
	account = strings.Trim(strings.TrimSpace(account), "/")
	if account != "" && strings.HasPrefix(trimmed, account+"/") {
		logical := strings.TrimPrefix(trimmed, account+"/")
		if logical != "" {
			return []string{logical, trimmed}
		}
	}
	return []string{trimmed}
}

// pathsOverlap reports whether two canonical paths are equal or one is an
// ancestor directory of the other.
func pathsOverlap(a, b string) bool {
	ca := canonicalCleanPath(a)
	cb := canonicalCleanPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if ca == cb {
		return true
	}
	return gspaths.Contains(ca, cb) || gspaths.Contains(cb, ca)
}

func reusedCheckSummary(prevNumber int64, prevSummary string) string {
	base := fmt.Sprintf("reused passing result from patchset %d (identical tree)", prevNumber)
	prevSummary = strings.TrimSpace(prevSummary)
	if prevSummary == "" || strings.HasPrefix(prevSummary, "reused passing result from patchset ") {
		return base
	}
	return base + ": " + prevSummary
}
