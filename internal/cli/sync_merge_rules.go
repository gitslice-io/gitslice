package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/internal/mergerules"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const syncRegenerateTimeout = 2 * time.Minute

type syncRegenerateTarget struct {
	Path    string
	RuleDir string
	Command string
	Check   string
}

func (r Runner) lookupSyncMergeRule(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, newBaseCommitID string, remote map[string]remoteWorkspaceFile, targetPath string) (mergerules.MatchedRule, bool, error) {
	return mergerules.LookupRule(targetPath, func(cfg string) ([]byte, bool, error) {
		file, ok := remote[cfg]
		if !ok {
			return nil, false, nil
		}
		return r.remoteFileBytes(ctx, repo, cache, newBaseCommitID, file.BaseSnapshotFile, true)
	})
}

// applySyncMergeRule resolves a sync conflict by the path's rule in
// .gitslice/merge.yaml, read from the new base: union merges the lines,
// newest takes the new base's version, ours keeps the workspace's. It
// reports whether a rule resolved the conflict.
func (r Runner) applySyncMergeRule(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict, plan *workspaceSyncPlan) (bool, error) {
	matched, ok, err := r.lookupSyncMergeRule(ctx, repo, cache, newBaseCommitID, remote, conflict.Path)
	if err != nil || !ok {
		return false, err
	}
	return r.applyMatchedSyncMergeRule(ctx, repo, cache, oldBaseCommitID, newBaseCommitID, base, current, remote, conflict, matched, plan)
}

func (r Runner) applyMatchedSyncMergeRule(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, oldBaseCommitID, newBaseCommitID string, base BaseSnapshot, current map[string]workingFile, remote map[string]remoteWorkspaceFile, conflict WorkspaceConflict, matched mergerules.MatchedRule, plan *workspaceSyncPlan) (bool, error) {
	remoteFile, remoteOK := remote[conflict.Path]
	switch matched.Rule.Strategy {
	case mergerules.Ours:
		recordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
		return true, nil
	case mergerules.Newest:
		if remoteOK {
			plan.RemoteUpserts = append(plan.RemoteUpserts, remoteFile)
		} else {
			plan.RemoteDeletes = append(plan.RemoteDeletes, conflict.Path)
		}
		plan.UpdatedPaths = appendUniqueString(plan.UpdatedPaths, conflict.Path)
		plan.LocalPaths = removeStringValue(plan.LocalPaths, conflict.Path)
		recordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
		return true, nil
	case mergerules.Union:
		baseFile, baseOK := base.Files[conflict.Path]
		localFile, localOK := current[conflict.Path]
		if !baseOK || !localOK || !remoteOK {
			return false, nil
		}
		baseData, baseExists, err := r.remoteFileBytes(ctx, repo, cache, oldBaseCommitID, baseFile, true)
		if err != nil {
			return false, err
		}
		localData, localExists, err := localWorkspaceFileBytes(localFile, true)
		if err != nil {
			return false, err
		}
		remoteData, remoteExists, err := r.remoteFileBytes(ctx, repo, cache, newBaseCommitID, remoteFile.BaseSnapshotFile, true)
		if err != nil {
			return false, err
		}
		if !baseExists || !localExists || !remoteExists {
			return false, nil
		}
		plan.MergedFiles = append(plan.MergedFiles, mergedWorkspaceFile{
			Path: conflict.Path,
			Data: mergerules.MergeUnion(baseData, localData, remoteData),
			Mode: normalizedSnapshotMode(localFile.Mode),
		})
		plan.MergedPaths = appendUniqueString(plan.MergedPaths, conflict.Path)
		recordSyncRecheck(plan, conflict.Path, matched.Rule.Recheck)
		return true, nil
	case mergerules.AST, mergerules.Line, mergerules.Fail, mergerules.Recheck:
		// Overlapping edits that line/AST merge could not resolve (or fail rules) still conflict.
		return false, nil
	}
	return false, nil
}

func recordSyncRecheck(plan *workspaceSyncPlan, targetPath string, checks []string) {
	if plan == nil || len(checks) == 0 {
		return
	}
	plan.RecheckPaths = appendUniqueString(plan.RecheckPaths, targetPath)
	for _, c := range checks {
		plan.RecheckChecks = appendUniqueString(plan.RecheckChecks, c)
	}
}

// runSyncRegenerators runs each unique (RuleDir, Command) regenerator command
// configured by `.gitslice/merge.yaml` after the post-sync working tree has
// been applied, then reads back the regenerated files into plan.MergedFiles
// so any active changeset uploads the regenerated output.
func (r Runner) runSyncRegenerators(ctx context.Context, ws WorkspaceConfig, root string, targets []syncRegenerateTarget, plan *workspaceSyncPlan) ([]string, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	type cmdKey struct {
		dir string
		cmd string
	}
	var order []cmdKey
	seenCmd := map[cmdKey]struct{}{}
	for _, t := range targets {
		k := cmdKey{dir: t.RuleDir, cmd: t.Command}
		if _, ok := seenCmd[k]; ok {
			continue
		}
		seenCmd[k] = struct{}{}
		order = append(order, k)
	}
	for _, k := range order {
		workDir := absRoot
		if rel, err := workspaceRelPath(ws, k.dir); err == nil && rel != "" && rel != "." {
			candidate := filepath.Join(absRoot, filepath.FromSlash(rel))
			if relCheck, relErr := filepath.Rel(absRoot, candidate); relErr == nil && relCheck != ".." && !strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
				if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
					workDir = candidate
				}
			}
		}
		runCtx, cancel := context.WithTimeout(ctx, syncRegenerateTimeout)
		cmd := exec.CommandContext(runCtx, "sh", "-c", k.cmd)
		cmd.Dir = workDir
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			snippet := strings.TrimSpace(out.String())
			if len(snippet) > 512 {
				snippet = snippet[:512] + "..."
			}
			msg := fmt.Sprintf("regenerate command %q failed in %s: %v", k.cmd, workDir, runErr)
			if snippet != "" {
				msg += "\n" + snippet
			}
			return nil, userError("sync_regenerate_failed", msg, "Fix the error or run gs sync --no-regenerate to resolve manually.")
		}
	}

	mergedIdx := make(map[string]int, len(plan.MergedFiles))
	for i, f := range plan.MergedFiles {
		mergedIdx[f.Path] = i
	}
	var regenerated []string
	for _, t := range targets {
		rel, err := workspaceRelPath(ws, t.Path)
		if err != nil {
			return nil, err
		}
		absFile := filepath.Join(absRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(absFile)
		if errors.Is(err, os.ErrNotExist) {
			plan.LocalPaths = appendUniqueString(plan.LocalPaths, t.Path)
			regenerated = appendUniqueString(regenerated, t.Path)
			continue
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(absFile)
		if err != nil {
			return nil, err
		}
		mode := uint32(0o100644)
		if info.Mode()&0o111 != 0 {
			mode = 0o100755
		}
		mf := mergedWorkspaceFile{
			Path: t.Path,
			Data: data,
			Mode: mode,
		}
		if idx, ok := mergedIdx[t.Path]; ok {
			plan.MergedFiles[idx] = mf
		} else {
			mergedIdx[t.Path] = len(plan.MergedFiles)
			plan.MergedFiles = append(plan.MergedFiles, mf)
		}
		plan.MergedPaths = appendUniqueString(plan.MergedPaths, t.Path)
		plan.LocalPaths = appendUniqueString(plan.LocalPaths, t.Path)
		regenerated = appendUniqueString(regenerated, t.Path)
	}
	sort.Strings(regenerated)
	sort.Strings(plan.MergedPaths)
	sort.Strings(plan.LocalPaths)
	return regenerated, nil
}
