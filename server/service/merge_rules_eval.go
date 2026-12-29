package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/mergerules"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/server/storage"
)

const maxMergeRuleFileBytes = 1 << 20

// mergeRuleEval summarizes hot-file merge rules that apply to a merged or
// regenerated patchset.
type mergeRuleEval struct {
	// RecheckChecks lists explicit check names configured via `recheck:` on
	// rules governing merged paths or changed hot base files.
	RecheckChecks []string
	// RecheckRequiredPaths lists merged paths governed by `merge: recheck`.
	RecheckRequiredPaths []string
	// RegenerateByCheck maps check name -> sorted canonical paths that should
	// be captured and written back on pass. Empty on submit_regenerate
	// patchsets to prevent infinite regeneration loops.
	RegenerateByCheck map[string][]string
}

func (e mergeRuleEval) RegenerateCheckNames() []string {
	if len(e.RegenerateByCheck) == 0 {
		return nil
	}
	names := make([]string, 0, len(e.RegenerateByCheck))
	for name := range e.RegenerateByCheck {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (e mergeRuleEval) AllRegeneratePaths() []string {
	if len(e.RegenerateByCheck) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, paths := range e.RegenerateByCheck {
		for _, p := range paths {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func newMergeRuleResolver(repo storage.RepositoryStore, objects ObjectStore) *gitslicecfg.Resolver[*mergerules.File] {
	return mergerules.NewResolver(func(ctx context.Context, rootTreeID, cfgPath string) ([]byte, bool, error) {
		if repo == nil || objects == nil || strings.TrimSpace(rootTreeID) == "" {
			return nil, false, nil
		}
		reader := newGitsliceTreeReader(repo, objects, maxMergeRuleFileBytes, "", os.ErrNotExist)
		data, err := reader.ReadFile(ctx, rootTreeID, cfgPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return data, true, nil
	})
}

func isMergedPatchsetKind(kind string) bool {
	switch kind {
	case storage.SubmitMergeKind, storage.RestackKind, "sync", storage.SubmitRegenerateKind:
		return true
	default:
		return false
	}
}

// previousPatchsetForBase finds the most recent earlier patchset in cs whose
// BaseCommitId differs from patchset.BaseCommitId. This identifies the
// upstream commit range and pre-merge paths that were merged into patchset
// (including across a submit_merge -> submit_regenerate pair).
func previousPatchsetForBase(cs *corev1.Changeset, patchset *corev1.Patchset) *corev1.Patchset {
	if cs == nil || patchset == nil {
		return nil
	}
	curBase := strings.TrimSpace(patchset.GetBaseCommitId())
	if curBase == "" {
		return nil
	}
	patchsets := cs.GetPatchsets()
	start := len(patchsets) - 1
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i] != nil && patchsets[i].GetId() == patchset.GetId() {
			start = i - 1
			break
		}
	}
	for i := start; i >= 0; i-- {
		prev := patchsets[i]
		if prev == nil {
			continue
		}
		prevBase := strings.TrimSpace(prev.GetBaseCommitId())
		if prevBase != "" && prevBase != curBase {
			return prev
		}
	}
	return nil
}

func entryFingerprintChanged(ctx context.Context, repo storage.RepositoryStore, oldTreeID, newTreeID, p string) (bool, error) {
	if oldTreeID == newTreeID {
		return false, nil
	}
	oldEntry, err := repo.GetEntryAtTree(ctx, oldTreeID, p)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	newEntry, err := repo.GetEntryAtTree(ctx, newTreeID, p)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	oldExists := oldEntry != nil
	newExists := newEntry != nil
	if oldExists != newExists {
		return true, nil
	}
	if !oldExists {
		return false, nil
	}
	return oldEntry.Kind != newEntry.Kind || oldEntry.ContentHash != newEntry.ContentHash || oldEntry.Mode != newEntry.Mode, nil
}

// evaluateMergedPatchsetRules resolves `.gitslice/merge.yaml` on the landed
// base of a merged/regenerated patchset and returns any required recheck and
// regenerate actions for paths that changed upstream during the merge.
func evaluateMergedPatchsetRules(
	ctx context.Context,
	repo storage.RepositoryStore,
	objects ObjectStore,
	cs *corev1.Changeset,
	patchset *corev1.Patchset,
) (mergeRuleEval, error) {
	var out mergeRuleEval
	if repo == nil || objects == nil || cs == nil || patchset == nil {
		return out, nil
	}
	if !isMergedPatchsetKind(patchset.GetKind()) {
		return out, nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	baseCommitID := strings.TrimSpace(patchset.GetBaseCommitId())
	prevPS := previousPatchsetForBase(cs, patchset)
	prevBaseCommitID := strings.TrimSpace(prevPS.GetBaseCommitId())
	if account == "" || baseCommitID == "" || prevBaseCommitID == "" || prevBaseCommitID == baseCommitID {
		return out, nil
	}
	baseRootTree, err := repo.RootTreeForCommit(ctx, baseCommitID)
	if err != nil {
		return out, err
	}
	prevRootTree, err := repo.RootTreeForCommit(ctx, prevBaseCommitID)
	if err != nil {
		return out, err
	}
	if prevRootTree == baseRootTree {
		return out, nil
	}

	resolver := newMergeRuleResolver(repo, objects)
	seenRecheck := map[string]struct{}{}
	addRecheck := func(names []string) {
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			if _, ok := seenRecheck[n]; ok {
				continue
			}
			seenRecheck[n] = struct{}{}
			out.RecheckChecks = append(out.RecheckChecks, n)
		}
	}

	seenRecheckPaths := map[string]struct{}{}
	regenSets := map[string]map[string]struct{}{}
	baseChangeFiles := map[string]*mergerules.File{}

	// Inspect both the merged patchset's paths and the pre-merge patchset's
	// paths so a merge: regenerate placeholder (which takes upstream's version
	// and may be filtered as a no-op edit until regenerated) is still tracked.
	candidatePaths := make([]string, 0, len(patchset.GetChangedPaths())+len(prevPS.GetChangedPaths()))
	seenCand := map[string]struct{}{}
	for _, list := range [][]string{patchset.GetChangedPaths(), prevPS.GetChangedPaths()} {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, dup := seenCand[p]; dup {
				continue
			}
			seenCand[p] = struct{}{}
			candidatePaths = append(candidatePaths, p)
		}
	}

	for _, p := range candidatePaths {
		_, mf, exists, err := resolver.Nearest(ctx, baseRootTree, account, p)
		if err != nil {
			return out, err
		}
		if exists && mf != nil && mf.HasBaseChangeRecheck() {
			baseChangeFiles[mf.Dir] = mf
		}
		changed, err := entryFingerprintChanged(ctx, repo, prevRootTree, baseRootTree, p)
		if err != nil {
			return out, err
		}
		if !changed || !exists || mf == nil {
			continue
		}
		rule, matched := mf.MatchRule(p)
		if !matched {
			continue
		}
		addRecheck(rule.Recheck)
		if rule.Strategy == mergerules.Recheck {
			if _, ok := seenRecheckPaths[p]; !ok {
				seenRecheckPaths[p] = struct{}{}
				out.RecheckRequiredPaths = append(out.RecheckRequiredPaths, p)
			}
		}
		if rule.Strategy == mergerules.Regenerate && rule.Check != "" && patchset.GetKind() != storage.SubmitRegenerateKind {
			if regenSets[rule.Check] == nil {
				regenSets[rule.Check] = map[string]struct{}{}
			}
			regenSets[rule.Check][p] = struct{}{}
		}
	}

	// If any governing folder had a hot file (recheck_on_base_change: true)
	// change between prevBase and base, include its configured recheck checks.
	for dir, mf := range baseChangeFiles {
		changedEntries, removedPaths, err := repo.DiffTreeAtTree(ctx, prevRootTree, baseRootTree, dir)
		if err != nil {
			return out, err
		}
		for _, e := range changedEntries {
			_, nearest, exists, err := resolver.Nearest(ctx, baseRootTree, account, e.Path)
			if err != nil {
				return out, err
			}
			if !exists || nearest == nil || nearest.Dir != mf.Dir {
				continue
			}
			if rule, ok := mf.MatchBaseChangeRecheck(e.Path); ok {
				addRecheck(rule.Recheck)
			}
		}
		for _, rp := range removedPaths {
			_, nearest, exists, err := resolver.Nearest(ctx, baseRootTree, account, rp)
			if err != nil {
				return out, err
			}
			if !exists || nearest == nil || nearest.Dir != mf.Dir {
				continue
			}
			if rule, ok := mf.MatchBaseChangeRecheck(rp); ok {
				addRecheck(rule.Recheck)
			}
		}
	}

	sort.Strings(out.RecheckChecks)
	sort.Strings(out.RecheckRequiredPaths)
	if len(regenSets) > 0 {
		out.RegenerateByCheck = make(map[string][]string, len(regenSets))
		for checkName, pathSet := range regenSets {
			paths := make([]string, 0, len(pathSet))
			for p := range pathSet {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			out.RegenerateByCheck[checkName] = paths
		}
	}
	return out, nil
}

// findHotBaseChangeBetween returns the first file governed by a
// `recheck_on_base_change: true` rule in `.gitslice/merge.yaml` (on
// headRootTree) that changed or was removed between oldRootTree and
// headRootTree in any governing folder touched by patchset.
func findHotBaseChangeBetween(
	ctx context.Context,
	repo storage.RepositoryStore,
	objects ObjectStore,
	account string,
	patchset *corev1.Patchset,
	oldRootTree string,
	headRootTree string,
) (string, error) {
	if repo == nil || objects == nil || patchset == nil || strings.TrimSpace(account) == "" || oldRootTree == "" || headRootTree == "" || oldRootTree == headRootTree {
		return "", nil
	}
	resolver := newMergeRuleResolver(repo, objects)
	seenFolders := map[string]*mergerules.File{}
	for _, p := range collectPatchsetEditedPaths(patchset) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		_, mf, exists, err := resolver.Nearest(ctx, headRootTree, account, p)
		if err != nil {
			return "", err
		}
		if exists && mf != nil && mf.HasBaseChangeRecheck() {
			seenFolders[mf.Dir] = mf
		}
	}
	if len(seenFolders) == 0 {
		return "", nil
	}

	dirs := make([]string, 0, len(seenFolders))
	for dir := range seenFolders {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		mf := seenFolders[dir]
		changedEntries, removedPaths, err := repo.DiffTreeAtTree(ctx, oldRootTree, headRootTree, dir)
		if err != nil {
			return "", err
		}
		for _, e := range changedEntries {
			_, nearest, exists, err := resolver.Nearest(ctx, headRootTree, account, e.Path)
			if err != nil {
				return "", err
			}
			if !exists || nearest == nil || nearest.Dir != mf.Dir {
				continue
			}
			if _, ok := mf.MatchBaseChangeRecheck(e.Path); ok {
				return e.Path, nil
			}
		}
		for _, rp := range removedPaths {
			_, nearest, exists, err := resolver.Nearest(ctx, headRootTree, account, rp)
			if err != nil {
				return "", err
			}
			if !exists || nearest == nil || nearest.Dir != mf.Dir {
				continue
			}
			if _, ok := mf.MatchBaseChangeRecheck(rp); ok {
				return rp, nil
			}
		}
	}
	return "", nil
}

// checkHotBaseChanges checks whether any file governed by a
// `recheck_on_base_change: true` rule in `.gitslice/merge.yaml` (on the landed
// head tree) moved between the patchset's base commit and headCommitID, or
// whether a required check backed only by a user-uploaded local container
// result had its Dockerfile change on base. When one moved, it returns a
// stale-base submit block error so merge_on_submit rebases and re-runs CI (or
// the author is prompted to run gs sync).
func (s *ChangesetService) checkHotBaseChanges(ctx context.Context, cs *corev1.Changeset, headCommitID string) error {
	if s == nil || s.Repository == nil || s.ObjectStore == nil || cs == nil {
		return nil
	}
	if cs.GetStatus() == "pending_publish" || cs.GetStatus() == "submitted" {
		return nil
	}
	patchset := currentPatchset(cs)
	if patchset == nil {
		return nil
	}
	oldBase := strings.TrimSpace(patchset.GetBaseCommitId())
	headCommitID = strings.TrimSpace(headCommitID)
	if oldBase == "" || headCommitID == "" || oldBase == headCommitID {
		return nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	if account == "" {
		return nil
	}
	headRootTree, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		return err
	}
	oldRootTree, err := s.Repository.RootTreeForCommit(ctx, oldBase)
	if err != nil {
		return err
	}
	if oldRootTree == headRootTree {
		return nil
	}

	hotPath, err := findHotBaseChangeBetween(ctx, s.Repository, s.ObjectStore, account, patchset, oldRootTree, headRootTree)
	if err != nil {
		return err
	}
	if hotPath != "" {
		return storage.NewSubmitBlockedError(
			storage.SubmitBlockCodeStalePathBase,
			fmt.Sprintf("hot file %s changed on base since %s; rebase and re-check before submitting", hotPath, shortHotCommitID(oldBase)),
		)
	}
	return s.checkStaleLocalContainerDockerfileBase(ctx, cs, patchset, oldBase, oldRootTree, headCommitID, headRootTree)
}

func shortHotCommitID(commitID string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(commitID), "sha256:")
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

// canRunRegenerateCheck reports whether the slice has an available CI daemon
// and checkName is defined in `.gitslice/automations.yaml` on newBaseTreeID (or
// newBaseCommitID when newBaseTreeID is empty) for path p.
func (s *ChangesetStackService) canRunRegenerateCheck(ctx context.Context, cs *corev1.Changeset, newBaseCommitID, newBaseTreeID, p, checkName string) bool {
	if s == nil || s.Runners == nil || s.Slices == nil || s.Repository == nil || s.ObjectStore == nil || cs == nil || strings.TrimSpace(checkName) == "" {
		return false
	}
	slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if err != nil || slice == nil {
		return false
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return false
	}
	pool, _, _ := s.Runners.GetSliceRunnerPool(ctx, slice.GetId())
	if len(pool) == 0 {
		pool, _, _ = s.Runners.GetAccountRunnerPool(ctx, account)
	}
	if len(pool) == 0 {
		return false
	}
	treeID := strings.TrimSpace(newBaseTreeID)
	if treeID == "" && strings.TrimSpace(newBaseCommitID) != "" {
		resolved, err := s.Repository.RootTreeForCommit(ctx, newBaseCommitID)
		if err != nil {
			return false
		}
		treeID = strings.TrimSpace(resolved)
	}
	if treeID == "" {
		return false
	}
	folder := path.Dir(p)
	if folder == "." || folder == "/" || !strings.HasPrefix(folder, "/"+account) {
		folder = "/" + account
	}
	cf, err := workflowspec.LoadFolder(ctx, TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}, treeID, account, folder, workflowspec.ErrNotFound)
	if err != nil || cf == nil {
		return false
	}
	for _, wf := range cf.Workflows {
		if wf.Bash == nil {
			continue
		}
		if wf.ID == checkName {
			return true
		}
		for _, chk := range wf.Checks {
			if chk.Key == checkName {
				return true
			}
		}
	}
	return false
}

// mergeRuleRequiredChecks returns any extra required checks demanded by
// `.gitslice/merge.yaml` for a merged/regenerated patchset, and validates that
// `merge: recheck` paths have at least one check verifying them.
func (s *ChangesetService) mergeRuleRequiredChecks(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, existingRequired []string) ([]string, error) {
	eval, err := evaluateMergedPatchsetRules(ctx, s.Repository, s.ObjectStore, cs, patchset)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var extra []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		extra = append(extra, name)
	}
	for _, name := range eval.RecheckChecks {
		add(name)
	}
	for _, name := range eval.RegenerateCheckNames() {
		add(name)
	}
	// For merge: recheck with no explicit `recheck:` check names, require any
	// matching required checks for those paths; if zero required checks
	// exist anywhere on the slice/folder for this merged patchset, refuse to
	// blindly trust a clean text merge of a merge: recheck hot file.
	if len(eval.RecheckRequiredPaths) > 0 && len(extra) == 0 {
		hasExisting := len(existingRequired) > 0 ||
			len(cs.GetSubmitRequirements().GetRequiredChecks()) > 0 ||
			len(patchset.GetSubmitRequirements().GetRequiredChecks()) > 0
		if !hasExisting {
			return nil, storage.NewSubmitBlockedError(
				storage.SubmitBlockCodeChecksMissing,
				fmt.Sprintf("merged hot file %s uses merge: recheck, but no verification check is configured (add recheck: [...] in .gitslice/merge.yaml or a required automation in .gitslice/automations.yaml)", strings.Join(eval.RecheckRequiredPaths, ", ")),
			)
		}
	}
	sort.Strings(extra)
	return extra, nil
}
