package service

import (
	"context"
	"io"
	"sort"
	"strings"

	"gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxCodeIntelDiffPaths   = 2000
	maxEarlyCutoffDiffFiles = 200
	maxEarlyCutoffFileBytes = 2 << 20 // 2 MiB per file cap for API surface fingerprinting
	earlyCutoffReadWorkers  = 16
)

type runCodeIntelDiff struct {
	BaseCommitID string   `json:"base_commit_id"`
	HeadCommitID string   `json:"head_commit_id"`
	ChangedPaths []string `json:"changed_paths"`
	DeletedPaths []string `json:"deleted_paths"`
	// Pointer slices distinguish "server performed early-cutoff classification
	// (always serialized as a JSON array, even when empty: [])" from
	// "unclassified/truncated diff (omitted)".
	APIChangedPaths   *[]string `json:"api_changed_paths,omitempty"`
	APIUnchangedPaths *[]string `json:"api_unchanged_paths,omitempty"`
	Truncated         bool      `json:"truncated,omitempty"`
}

func (s *AutomationRunService) resolveRunCodeIntelCommitID(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) string {
	commitID := strings.TrimSpace(run.CommitID)
	if commitID == "" {
		commitID = strings.TrimSpace(run.DefinitionCommitID)
	}
	if commitID == "" && s.Repository != nil {
		targetRef, rerr := resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				commitID = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}
	return commitID
}

func (s *AutomationRunService) resolveRunCodeIntelRootTreeID(ctx context.Context, run *storage.AutomationRun, slice *corev1.Slice) (string, error) {
	if run == nil {
		return "", status.Error(codes.FailedPrecondition, "automation run is required")
	}
	if csID := strings.TrimSpace(run.ChangesetID); csID != "" && s.Changesets != nil {
		cs, err := s.Changesets.Get(ctx, csID)
		if err != nil {
			return "", grpcError(err)
		}
		if cs != nil {
			targetPS := strings.TrimSpace(run.PatchsetID)
			if targetPS == "" {
				targetPS = strings.TrimSpace(cs.GetCurrentPatchsetId())
			}
			var matched *corev1.Patchset
			for _, ps := range cs.GetPatchsets() {
				if ps == nil {
					continue
				}
				if targetPS != "" && ps.GetId() == targetPS {
					matched = ps
					break
				}
				if targetPS == "" {
					matched = ps
				}
			}
			if targetPS != "" && matched == nil {
				return "", status.Errorf(codes.FailedPrecondition, "patchset %s not found on changeset %s", targetPS, csID)
			}
			if matched != nil {
				if treeID := strings.TrimSpace(matched.GetResultTreeId()); treeID != "" {
					return treeID, nil
				}
			}
		}
	}

	commitID := s.resolveRunCodeIntelCommitID(ctx, run, slice)
	if commitID == "" || s.Repository == nil {
		return "", status.Error(codes.FailedPrecondition, "automation run has no root_tree_id to attach code intelligence overlay to")
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return "", grpcError(err)
	}
	rootTreeID = strings.TrimSpace(rootTreeID)
	if rootTreeID == "" {
		return "", status.Errorf(codes.FailedPrecondition, "commit %s has no root_tree_id", commitID)
	}
	return rootTreeID, nil
}

func (s *AutomationRunService) computeRunCodeIntelDiff(
	ctx context.Context,
	scope *resolvedRunCodeIntelScope,
	baseCommitID, headCommitID string,
) *runCodeIntelDiff {
	baseCommitID = strings.TrimSpace(baseCommitID)
	headCommitID = strings.TrimSpace(headCommitID)
	if s.Repository == nil || scope == nil || baseCommitID == "" || headCommitID == "" {
		return nil
	}
	if baseCommitID == headCommitID {
		return &runCodeIntelDiff{
			BaseCommitID: baseCommitID,
			HeadCommitID: headCommitID,
			ChangedPaths: []string{},
			DeletedPaths: []string{},
		}
	}
	newTree, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil || strings.TrimSpace(newTree) == "" {
		return nil
	}
	return s.computeRunCodeIntelDiffToTree(ctx, scope, baseCommitID, headCommitID, newTree)
}

func (s *AutomationRunService) computeRunCodeIntelDiffToTree(
	ctx context.Context,
	scope *resolvedRunCodeIntelScope,
	baseCommitID, headCommitID, newTree string,
) *runCodeIntelDiff {
	baseCommitID = strings.TrimSpace(baseCommitID)
	headCommitID = strings.TrimSpace(headCommitID)
	newTree = strings.TrimSpace(newTree)
	if s.Repository == nil || scope == nil || baseCommitID == "" || newTree == "" {
		return nil
	}
	oldTree, err := s.Repository.RootTreeForCommit(ctx, baseCommitID)
	if err != nil || strings.TrimSpace(oldTree) == "" {
		return nil
	}
	if oldTree == newTree {
		return &runCodeIntelDiff{
			BaseCommitID: baseCommitID,
			HeadCommitID: headCommitID,
			ChangedPaths: []string{},
			DeletedPaths: []string{},
		}
	}
	changedEntries, removedPaths, err := s.Repository.DiffTreeAtTree(ctx, oldTree, newTree, scope.runFolder)
	if err != nil {
		return nil
	}

	folderPrefix := strings.TrimRight(scope.runFolder, "/") + "/"
	toRelative := func(canonical string) (string, bool) {
		if !scope.allowPath(canonical) {
			return "", false
		}
		rel, ok := strings.CutPrefix(canonical, folderPrefix)
		if !ok || rel == "" {
			return "", false
		}
		return rel, true
	}

	diff := &runCodeIntelDiff{
		BaseCommitID: baseCommitID,
		HeadCommitID: headCommitID,
		ChangedPaths: []string{},
		DeletedPaths: []string{},
	}
	changedByRel := make(map[string]storage.TreeEntry, len(changedEntries))
	for _, entry := range changedEntries {
		if entry.Kind == "directory" {
			continue
		}
		rel, ok := toRelative(entry.Path)
		if !ok {
			continue
		}
		if _, dup := changedByRel[rel]; dup {
			continue
		}
		if len(diff.ChangedPaths) >= maxCodeIntelDiffPaths {
			diff.Truncated = true
			break
		}
		changedByRel[rel] = entry
		diff.ChangedPaths = append(diff.ChangedPaths, rel)
	}

	deletedSeen := make(map[string]struct{}, len(removedPaths))
	addDeleted := func(canonical string) {
		if diff.Truncated {
			return
		}
		rel, ok := toRelative(canonical)
		if !ok {
			return
		}
		if _, dup := deletedSeen[rel]; dup {
			return
		}
		if len(diff.DeletedPaths) >= maxCodeIntelDiffPaths {
			diff.Truncated = true
			return
		}
		deletedSeen[rel] = struct{}{}
		diff.DeletedPaths = append(diff.DeletedPaths, rel)
	}
	for _, removed := range removedPaths {
		if diff.Truncated {
			break
		}
		entry, gerr := s.Repository.GetEntryAtTree(ctx, oldTree, removed)
		if gerr == nil && entry != nil && entry.Kind == "directory" {
			children, lerr := s.Repository.ListTreeAtTree(ctx, oldTree, removed)
			if lerr != nil {
				diff.Truncated = true
				break
			}
			for _, child := range children {
				if child.Kind == "directory" {
					continue
				}
				addDeleted(child.Path)
			}
			continue
		}
		addDeleted(removed)
	}

	sort.Strings(diff.ChangedPaths)
	sort.Strings(diff.DeletedPaths)

	if !diff.Truncated && len(diff.ChangedPaths) > 0 && len(diff.ChangedPaths) <= maxEarlyCutoffDiffFiles && s.Tree.Objects != nil {
		apiChanged, apiUnchanged := s.classifyRunCodeIntelDiff(ctx, oldTree, diff.ChangedPaths, changedByRel)
		diff.APIChangedPaths = apiChanged
		diff.APIUnchangedPaths = apiUnchanged
	}
	return diff
}

func (s *AutomationRunService) readBoundedBlob(ctx context.Context, contentHash string, maxBytes int64) ([]byte, bool) {
	contentHash = strings.TrimSpace(contentHash)
	if contentHash == "" || s.Tree.Objects == nil {
		return nil, false
	}
	rc, err := s.Tree.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, maxBytes+1)
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func (s *AutomationRunService) classifyRunCodeIntelDiff(
	ctx context.Context,
	oldTree string,
	changedPaths []string,
	changedByRel map[string]storage.TreeEntry,
) (*[]string, *[]string) {
	type blobPair struct {
		oldBytes []byte
		hasOld   bool
		newBytes []byte
		hasNew   bool
	}
	pairs := make([]blobPair, len(changedPaths))
	idxByRel := make(map[string]int, len(changedPaths))
	for i, rel := range changedPaths {
		idxByRel[rel] = i
	}

	var group errgroup.Group
	group.SetLimit(earlyCutoffReadWorkers)
	for i, rel := range changedPaths {
		i, rel := i, rel
		newEntry, ok := changedByRel[rel]
		if !ok || strings.TrimSpace(newEntry.ContentHash) == "" || newEntry.Size > maxEarlyCutoffFileBytes {
			continue
		}
		group.Go(func() error {
			oldEntry, err := s.Repository.GetFileAtTree(ctx, oldTree, newEntry.Path)
			if err != nil || oldEntry == nil || strings.TrimSpace(oldEntry.ContentHash) == "" || oldEntry.Size > maxEarlyCutoffFileBytes {
				return nil
			}
			if oldEntry.ContentHash == newEntry.ContentHash {
				pairs[i] = blobPair{
					oldBytes: []byte{},
					hasOld:   true,
					newBytes: []byte{},
					hasNew:   true,
				}
				return nil
			}
			oldBytes, okOld := s.readBoundedBlob(ctx, oldEntry.ContentHash, maxEarlyCutoffFileBytes)
			if !okOld {
				return nil
			}
			newBytes, okNew := s.readBoundedBlob(ctx, newEntry.ContentHash, maxEarlyCutoffFileBytes)
			if !okNew {
				return nil
			}
			pairs[i] = blobPair{
				oldBytes: oldBytes,
				hasOld:   true,
				newBytes: newBytes,
				hasNew:   true,
			}
			return nil
		})
	}
	_ = group.Wait()

	classified := codeintel.ClassifyChangedFiles(
		changedPaths,
		func(rel string) ([]byte, bool) {
			idx, ok := idxByRel[rel]
			if !ok || !pairs[idx].hasOld {
				return nil, false
			}
			return pairs[idx].oldBytes, true
		},
		func(rel string) ([]byte, bool) {
			idx, ok := idxByRel[rel]
			if !ok || !pairs[idx].hasNew {
				return nil, false
			}
			return pairs[idx].newBytes, true
		},
	)
	apiChanged := classified.APIChangedPaths
	if apiChanged == nil {
		apiChanged = []string{}
	}
	apiUnchanged := classified.APIUnchangedPaths
	if apiUnchanged == nil {
		apiUnchanged = []string{}
	}
	return &apiChanged, &apiUnchanged
}
