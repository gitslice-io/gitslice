package workspace

import (
	"context"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/merge"
	"gitslice.io/gitslice/contracts/mergehunks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	DefaultSyncMergeStrategy = "line"
	SyncMergeLine            = "line"
	SyncMergeManual          = "manual"
	SyncMergeOurs            = "ours"
	SyncMergeTheirs          = "theirs"
)

// BuildSyncPlan computes the 3-way sync plan between base, current working
// files, and remote files at newBaseCommitID.
func BuildSyncPlan(oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remote map[string]worktree.RemoteFile) worktree.SyncPlan {
	pathSet := map[string]struct{}{}
	for p := range base.Files {
		pathSet[p] = struct{}{}
	}
	for p := range current {
		pathSet[p] = struct{}{}
	}
	for p := range remote {
		pathSet[p] = struct{}{}
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	plan := worktree.SyncPlan{}
	for _, p := range allPaths {
		baseFile, baseOK := base.Files[p]
		localFile, localOK := current[p]
		remoteFile, remoteOK := remote[p]
		localSnapshot := localFile.BaseSnapshotFile
		remoteSnapshot := remoteFile.BaseSnapshotFile
		localChanged := !worktree.SameSnapshotFile(baseFile, baseOK, localSnapshot, localOK)
		remoteChanged := !worktree.SameSnapshotFile(baseFile, baseOK, remoteSnapshot, remoteOK)
		switch {
		case !localChanged && remoteChanged:
			plan.UpdatedPaths = append(plan.UpdatedPaths, p)
			if remoteOK {
				plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
			} else {
				plan.RemoteDeletes = append(plan.RemoteDeletes, p)
			}
		case localChanged && remoteChanged:
			if worktree.SameSnapshotFile(localSnapshot, localOK, remoteSnapshot, remoteOK) {
				plan.UpdatedPaths = append(plan.UpdatedPaths, p)
				continue
			}
			plan.LocalPaths = append(plan.LocalPaths, p)
			plan.Conflicts = append(plan.Conflicts, worktree.NewConflict(oldBaseCommitID, newBaseCommitID, p, baseFile, baseOK, localSnapshot, localOK, remoteSnapshot, remoteOK))
		case localChanged:
			plan.LocalPaths = append(plan.LocalPaths, p)
		}
	}
	return plan
}

// NormalizeSyncMergeStrategy validates and normalizes a --merge strategy flag.
func NormalizeSyncMergeStrategy(strategy string) (string, error) {
	strategy = strings.ToLower(strings.TrimSpace(strategy))
	if strategy == "" {
		return DefaultSyncMergeStrategy, nil
	}
	switch strategy {
	case SyncMergeLine, SyncMergeManual, SyncMergeOurs, SyncMergeTheirs:
		return strategy, nil
	default:
		return "", clibase.UserError("invalid_args", "invalid sync merge strategy "+strategy, "Use --merge line, --merge manual, --merge ours, or --merge theirs.")
	}
}

// ApplySyncMergeStrategy applies strategy to plan's conflicts using default
// regeneration behavior.
func ApplySyncMergeStrategy(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID, strategy string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remote map[string]worktree.RemoteFile, plan *worktree.SyncPlan) error {
	return ApplySyncMergeStrategyWithOptions(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, strategy, false, base, current, remote, plan)
}

// ApplySyncMergeStrategyWithOptions applies strategy and .gitslice/merge.yaml
// rules to plan's conflicts.
func ApplySyncMergeStrategyWithOptions(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID, strategy string, noRegenerate bool, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remote map[string]worktree.RemoteFile, plan *worktree.SyncPlan) error {
	if len(plan.Conflicts) == 0 {
		return nil
	}
	if strategy == SyncMergeManual {
		return nil
	}
	remaining := make([]wsmeta.Conflict, 0, len(plan.Conflicts))
	for _, conflict := range plan.Conflicts {
		switch strategy {
		case SyncMergeOurs:
			continue
		case SyncMergeTheirs:
			remoteFile, remoteOK := remote[conflict.Path]
			if remoteOK {
				plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
			} else {
				plan.RemoteDeletes = append(plan.RemoteDeletes, conflict.Path)
			}
			plan.UpdatedPaths = worktree.AppendUniqueString(plan.UpdatedPaths, conflict.Path)
			plan.LocalPaths = worktree.RemoveStringValue(plan.LocalPaths, conflict.Path)
		case SyncMergeLine:
			matched, hasRule, err := worktree.LookupSyncMergeRule(ctx, repo, cache, newBaseCommitID, remote, conflict.Path)
			if err != nil {
				return err
			}
			// merge: regenerate NEVER trusts a 3-way text merge (even a
			// textually clean one). Start from upstream's version and run the
			// configured local command once the tree is updated on disk.
			if hasRule && matched.Rule.Strategy == mergerules.Regenerate {
				worktree.RecordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
				if !noRegenerate && matched.Rule.Command != "" {
					remoteFile, remoteOK := remote[conflict.Path]
					if remoteOK {
						plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
					} else {
						plan.RemoteDeletes = append(plan.RemoteDeletes, conflict.Path)
					}
					plan.UpdatedPaths = worktree.AppendUniqueString(plan.UpdatedPaths, conflict.Path)
					plan.RegenerateTargets = append(plan.RegenerateTargets, worktree.SyncRegenerateTarget{
						Path:    conflict.Path,
						RuleDir: matched.Dir,
						Command: matched.Rule.Command,
						Check:   matched.Rule.Check,
					})
					continue
				}
				conflict.ConflictClass = "sync_regenerate"
				remaining = append(remaining, conflict)
				continue
			}

			// merge: lww (last-writer-wins) skips 3-way merging and keeps the
			// local writer's version cleanly on text, binary, add/add, and
			// modify/delete races.
			if hasRule && matched.Rule.Strategy == mergerules.LWW {
				worktree.RecordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
				continue
			}

			// merge: fail NEVER auto-merges when both sides modified the path
			// (not even a clean 3-way line merge); always emit a sync_manual
			// conflict (with structured hunks if overlapping lines exist).
			if hasRule && matched.Rule.Strategy == mergerules.Fail {
				hunks, err := workspaceConflictHunks(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict)
				if err != nil {
					return err
				}
				conflict.ConflictClass = "sync_manual"
				conflict.Hunks = hunks
				remaining = append(remaining, conflict)
				continue
			}

			allowStructuredMerge := !hasRule || matched.Rule.Strategy == mergerules.AST || matched.Rule.Strategy == mergerules.Recheck
			merged, hunks, ok, err := tryLineMergeWorkspaceConflictWithOptions(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict, allowStructuredMerge)
			if err != nil {
				return err
			}
			if !ok {
				if hasRule {
					resolved, err := worktree.ApplyMatchedSyncMergeRule(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict, matched, plan)
					if err != nil {
						return err
					}
					if resolved {
						continue
					}
				}
				conflict.Hunks = hunks
				remaining = append(remaining, conflict)
				continue
			}
			plan.MergedFiles = append(plan.MergedFiles, merged)
			plan.MergedPaths = worktree.AppendUniqueString(plan.MergedPaths, conflict.Path)
			if hasRule {
				if matched.Rule.Strategy == mergerules.Recheck {
					plan.RecheckPaths = worktree.AppendUniqueString(plan.RecheckPaths, conflict.Path)
				}
				worktree.RecordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
			}
		}
	}
	plan.Conflicts = remaining
	sort.Strings(plan.LocalPaths)
	sort.Strings(plan.UpdatedPaths)
	sort.Strings(plan.MergedPaths)
	sort.Strings(plan.RecheckPaths)
	sort.Strings(plan.RecheckChecks)
	return nil
}

func canLineMergeConflictSides(cache *clientcache.ObjectCache, baseFile wsmeta.BaseSnapshotFile, localFile worktree.WorkingFile, remoteFile worktree.RemoteFile) bool {
	if ok, _ := worktree.ProbeFileTextEligible(cache, "", baseFile.ContentHash, baseFile.Mode, baseFile.Size); !ok {
		return false
	}
	if ok, _ := worktree.ProbeFileTextEligible(cache, localFile.AbsPath, localFile.ContentHash, localFile.Mode, localFile.Size); !ok {
		return false
	}
	if ok, _ := worktree.ProbeFileTextEligible(cache, "", remoteFile.ContentHash, remoteFile.Mode, remoteFile.Size); !ok {
		return false
	}
	return true
}

func workspaceConflictHunks(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remote map[string]worktree.RemoteFile, conflict wsmeta.Conflict) ([]wsmeta.ConflictHunk, error) {
	baseFile, baseOK := base.Files[conflict.Path]
	localFile, localOK := current[conflict.Path]
	remoteFile, remoteOK := remote[conflict.Path]
	if !baseOK || !localOK || !remoteOK {
		return nil, nil
	}
	if !canLineMergeConflictSides(cache, baseFile, localFile, remoteFile) {
		return nil, nil
	}
	baseData, baseExists, err := worktree.RemoteFileBytes(ctx, repo, cache, oldBaseCommitID, baseFile, true)
	if err != nil {
		return nil, err
	}
	localData, localExists, err := worktree.LocalWorkspaceFileBytes(localFile, true)
	if err != nil {
		return nil, err
	}
	remoteData, remoteExists, err := worktree.RemoteFileBytes(ctx, repo, cache, newBaseCommitID, remoteFile.BaseSnapshotFile, true)
	if err != nil {
		return nil, err
	}
	if !baseExists || !localExists || !remoteExists {
		return nil, nil
	}
	if !worktree.IsTextConflictSide(baseData, true) || !worktree.IsTextConflictSide(localData, true) || !worktree.IsTextConflictSide(remoteData, true) {
		return nil, nil
	}
	_, rawHunks := diffutil.Merge3WithHunks(baseData, localData, remoteData, "gitslice local", "gitslice remote")
	if len(rawHunks) == 0 {
		return nil, nil
	}
	return buildWorkspaceConflictHunks(conflict.Path, baseData, localData, remoteData, rawHunks), nil
}

func buildWorkspaceConflictHunks(filePath string, base, ours, theirs []byte, raw []diffutil.ConflictHunk) []wsmeta.ConflictHunk {
	enriched := mergehunks.BuildEnrichedConflictHunks(filePath, base, ours, theirs, raw)
	if len(enriched) == 0 {
		return nil
	}
	out := make([]wsmeta.ConflictHunk, 0, len(enriched))
	for _, h := range enriched {
		out = append(out, wsmeta.ConflictHunk{
			StartLine: h.StartLine,
			EndLine:   h.EndLine,
			Base:      h.Base,
			Ours:      h.Ours,
			Theirs:    h.Theirs,
			Symbol:    h.Symbol,
		})
	}
	return out
}

func buildSemanticWorkspaceConflictHunks(base, ours, theirs []byte, reason string) []wsmeta.ConflictHunk {
	h := mergehunks.BuildSemanticEnrichedHunk(base, ours, theirs, reason)
	return []wsmeta.ConflictHunk{{
		StartLine: h.StartLine,
		EndLine:   h.EndLine,
		Base:      h.Base,
		Ours:      h.Ours,
		Theirs:    h.Theirs,
		Symbol:    h.Symbol,
	}}
}

func tryLineMergeWorkspaceConflictWithOptions(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base wsmeta.BaseSnapshot, current map[string]worktree.WorkingFile, remote map[string]worktree.RemoteFile, conflict wsmeta.Conflict, allowStructuredMerge bool) (worktree.MergedFile, []wsmeta.ConflictHunk, bool, error) {
	baseFile, baseOK := base.Files[conflict.Path]
	localFile, localOK := current[conflict.Path]
	remoteFile, remoteOK := remote[conflict.Path]
	if !baseOK || !localOK || !remoteOK {
		return worktree.MergedFile{}, nil, false, nil
	}
	baseMode := worktree.NormalizedSnapshotMode(baseFile.Mode)
	localMode := worktree.NormalizedSnapshotMode(localFile.Mode)
	remoteMode := worktree.NormalizedSnapshotMode(remoteFile.Mode)
	if baseMode != localMode || baseMode != remoteMode {
		return worktree.MergedFile{}, nil, false, nil
	}
	if !canLineMergeConflictSides(cache, baseFile, localFile, remoteFile) {
		return worktree.MergedFile{}, nil, false, nil
	}
	baseData, baseExists, err := worktree.RemoteFileBytes(ctx, repo, cache, oldBaseCommitID, baseFile, true)
	if err != nil {
		return worktree.MergedFile{}, nil, false, err
	}
	localData, localExists, err := worktree.LocalWorkspaceFileBytes(localFile, true)
	if err != nil {
		return worktree.MergedFile{}, nil, false, err
	}
	remoteData, remoteExists, err := worktree.RemoteFileBytes(ctx, repo, cache, newBaseCommitID, remoteFile.BaseSnapshotFile, true)
	if err != nil {
		return worktree.MergedFile{}, nil, false, err
	}
	if !baseExists || !localExists || !remoteExists {
		return worktree.MergedFile{}, nil, false, nil
	}
	if !worktree.IsTextConflictSide(baseData, true) || !worktree.IsTextConflictSide(localData, true) || !worktree.IsTextConflictSide(remoteData, true) {
		return worktree.MergedFile{}, nil, false, nil
	}
	merged, ok := wsmeta.MergeTextLines(baseData, localData, remoteData)
	var semanticReason string
	if ok && allowStructuredMerge {
		if reason, valid := merge.ValidateMerged(conflict.Path, baseData, localData, remoteData, merged); !valid {
			ok = false
			semanticReason = reason
		}
	}
	if !ok && semanticReason == "" && allowStructuredMerge {
		if autoMerged, autoOK := merge.TryAutoMerge(conflict.Path, baseData, localData, remoteData); autoOK {
			merged, ok = autoMerged, true
		}
	}
	if !ok {
		if semanticReason != "" {
			hunks := buildSemanticWorkspaceConflictHunks(baseData, localData, remoteData, semanticReason)
			return worktree.MergedFile{}, hunks, false, nil
		}
		_, rawHunks := diffutil.Merge3WithHunks(baseData, localData, remoteData, "gitslice local", "gitslice remote")
		hunks := buildWorkspaceConflictHunks(conflict.Path, baseData, localData, remoteData, rawHunks)
		return worktree.MergedFile{}, hunks, false, nil
	}
	return worktree.MergedFile{
		Path: conflict.Path,
		Data: merged,
		Mode: localMode,
	}, nil, true, nil
}

// PrefetchSyncPlanBlobs prefetches base and remote blobs required by plan into
// cache before applying merges or writing files.
func PrefetchSyncPlanBlobs(
	ctx context.Context,
	repo corev1.RepositoryServiceClient,
	blob corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	cache *clientcache.ObjectCache,
	oldBaseCommitID, newBaseCommitID string,
	base wsmeta.BaseSnapshot,
	remoteFiles map[string]worktree.RemoteFile,
	plan worktree.SyncPlan,
	lazyMode bool,
) error {
	var oldTargets []transfer.RemoteReadTarget
	var newTargets []transfer.RemoteReadTarget
	if !lazyMode {
		for _, up := range plan.RemoteUpserts {
			if up.ContentHash != "" {
				newTargets = append(newTargets, transfer.RemoteReadTarget{
					Path:        up.Path,
					ContentHash: up.ContentHash,
					Size:        up.Size,
				})
			}
		}
	}
	for _, c := range plan.Conflicts {
		if bf, ok := base.Files[c.Path]; ok && bf.ContentHash != "" {
			oldTargets = append(oldTargets, transfer.RemoteReadTarget{
				Path:        bf.Path,
				ContentHash: bf.ContentHash,
				Size:        bf.Size,
			})
		}
		if rf, ok := remoteFiles[c.Path]; ok && rf.ContentHash != "" {
			newTargets = append(newTargets, transfer.RemoteReadTarget{
				Path:        rf.Path,
				ContentHash: rf.ContentHash,
				Size:        rf.Size,
			})
		}
	}
	if len(oldTargets) > 0 {
		if _, err := transfer.PrefetchRemoteFilesToCache(ctx, repo, blob, sliceRef, cache, oldBaseCommitID, oldTargets); err != nil {
			return err
		}
	}
	if len(newTargets) > 0 {
		if _, err := transfer.PrefetchRemoteFilesToCache(ctx, repo, blob, sliceRef, cache, newBaseCommitID, newTargets); err != nil {
			return err
		}
	}
	return nil
}

// ManifestRemoteFiles converts a lazyfs.Manifest into a map of worktree.RemoteFile
// for sync planning.
func ManifestRemoteFiles(ws wsmeta.Config, manifest *lazyfs.Manifest) (map[string]worktree.RemoteFile, error) {
	out := map[string]worktree.RemoteFile{}
	var err error
	manifest.Files(func(entry lazyfs.BaseEntry) {
		rel, relErr := worktree.RelPath(ws, entry.Path)
		if relErr != nil {
			err = relErr
			return
		}
		out[entry.Path] = worktree.RemoteFile{
			BaseSnapshotFile: wsmeta.BaseSnapshotFile{
				Path:        entry.Path,
				RelPath:     rel,
				ContentHash: entry.ContentHash,
				Mode:        worktree.NormalizedSnapshotMode(entry.Mode),
				Size:        entry.Size,
			},
		}
	})
	return out, err
}

func manifestSnapshot(ws wsmeta.Config, manifest *lazyfs.Manifest) wsmeta.BaseSnapshot {
	snapshot := wsmeta.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]wsmeta.BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		rel, err := worktree.RelPath(ws, entry.Path)
		if err != nil {
			rel = strings.TrimPrefix(entry.Path, "/")
		}
		snapshot.Files[entry.Path] = wsmeta.BaseSnapshotFile{
			Path:        entry.Path,
			RelPath:     rel,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}
