package service

import (
	"context"
	"strings"

	"gitslice.io/gitslice/contracts/rpclimits"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	readTreesMaxExcludeIDs = 4096
	// Keep serialized ReadTrees responses safely below rpclimits.MaxUnaryMessageBytes.
	readTreesMaxResponseBytes = 16 << 20
)

// ReadTrees returns depth-bounded directory snapshots rooted at req.Path in a
// single RPC, skipping any subtrees whose tree_id appears in req.ExcludeTreeIds.
//
// Authentication, authorization, and slice path visibility are enforced strictly
// so entries outside the caller's authorized scope or slice definition are never
// leaked (neither as directory entries nor via ancestor TreeIds).
func (s *RepositoryService) ReadTrees(ctx context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	if req == nil {
		req = &corev1.ReadTreesRequest{}
	}
	subjectID := optionalSubject(ctx)

	p, err := repositoryReadPath(req.GetPath())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.GetMaxDepth() < 0 {
		return nil, status.Error(codes.InvalidArgument, "max_depth must be non-negative")
	}
	if req.GetMaxNodes() < 0 {
		return nil, status.Error(codes.InvalidArgument, "max_nodes must be non-negative")
	}
	if len(req.GetExcludeTreeIds()) > readTreesMaxExcludeIDs {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d exclude_tree_ids may be specified", readTreesMaxExcludeIDs)
	}

	maxDepth := int(req.GetMaxDepth())
	if maxDepth > treestore.MaxSubtreeDepth {
		maxDepth = treestore.MaxSubtreeDepth
	}
	maxNodes := int(req.GetMaxNodes())
	if maxNodes == 0 {
		maxNodes = treestore.DefaultSubtreeMaxNodes
	}
	if maxNodes > treestore.MaxSubtreeNodes {
		maxNodes = treestore.MaxSubtreeNodes
	}

	var excludeSet map[string]struct{}
	if len(req.GetExcludeTreeIds()) > 0 {
		excludeSet = make(map[string]struct{}, len(req.GetExcludeTreeIds()))
		for _, id := range req.GetExcludeTreeIds() {
			if id = strings.TrimSpace(id); id != "" {
				excludeSet[id] = struct{}{}
			}
		}
	}

	var (
		pathFilter        func(string) bool
		filterErr         error
		containedPrefixes []string
		enforceProjection bool
		resolvedSlice     *corev1.Slice
	)

	if req.GetSlice() != nil {
		if req.GetSlice().GetAccount() == "" || req.GetSlice().GetSlice() == "" {
			return nil, status.Error(codes.InvalidArgument, "slice ref is required")
		}
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		resolvedSlice = slice
		includedPrefixes, err := canonicalSliceIncludedPaths(slice)
		if err != nil {
			return nil, err
		}
		if !isPathVisibleInPrefixes(includedPrefixes, p) {
			return nil, status.Errorf(codes.PermissionDenied, "path %s is outside slice %s/%s", p, slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		}
		containedPrefixes = includedPrefixes
		if !isPathContainedInPrefixes(includedPrefixes, p) {
			enforceProjection = true
			pathFilter = func(repoPath string) bool {
				return isPathVisibleInPrefixes(includedPrefixes, repoPath)
			}
		}
	} else {
		principal, hasPrincipal := authctx.PrincipalFrom(ctx)
		isScopedKey := hasPrincipal && principal.KeyID != "" && principal.SubjectID == subjectID && principal.HasSliceScope
		if p == "/" {
			if isScopedKey {
				scopedPrefixes, err := s.readableScopedPrefixes(ctx, subjectID, principal.SliceIDs)
				if err != nil {
					return nil, err
				}
				containedPrefixes = scopedPrefixes
				enforceProjection = true
				pathFilter = func(repoPath string) bool {
					return isPathVisibleInPrefixes(scopedPrefixes, repoPath)
				}
			} else {
				var (
					allowedAccounts map[string]struct{}
					loadedAccounts  bool
				)
				enforceProjection = true
				pathFilter = func(repoPath string) bool {
					if filterErr != nil {
						return false
					}
					slug := accountSlugForRepositoryPath(repoPath)
					if slug == "" {
						return false
					}
					if !loadedAccounts {
						loadedAccounts = true
						allowedAccounts, filterErr = s.readableRootAccounts(ctx, subjectID)
						if filterErr != nil {
							return false
						}
					}
					_, ok := allowedAccounts[slug]
					return ok
				}
			}
		} else {
			if err := s.ensureRepositoryPathRead(ctx, subjectID, p); err != nil {
				return nil, err
			}
			if isScopedKey {
				scopedPrefixes, err := s.readableScopedPrefixes(ctx, subjectID, principal.SliceIDs)
				if err != nil {
					return nil, err
				}
				if !isPathVisibleInPrefixes(scopedPrefixes, p) {
					return nil, status.Errorf(codes.PermissionDenied, "path %s is outside scoped api key slices", p)
				}
				containedPrefixes = scopedPrefixes
				if !isPathContainedInPrefixes(scopedPrefixes, p) {
					enforceProjection = true
					pathFilter = func(repoPath string) bool {
						return isPathVisibleInPrefixes(scopedPrefixes, repoPath)
					}
				}
			}
		}
	}

	rootTreeID := strings.TrimSpace(req.GetRootTreeId())
	commitID := strings.TrimSpace(req.GetCommitId())
	if rootTreeID != "" {
		if err := s.ensureAuthorizedRootTree(ctx, subjectID, rootTreeID); err != nil {
			return nil, err
		}
	} else {
		if commitID == "" {
			var err error
			commitID, err = s.resolveReadHeadCommitID(ctx, resolvedSlice, accountSlugForRepositoryPath(p))
			if err != nil {
				return nil, err
			}
		}
		var err error
		rootTreeID, err = s.Repository.RootTreeForCommit(ctx, commitID)
		if err != nil {
			return nil, grpcError(err)
		}
	}

	sub, err := s.Repository.ReadSubtreeAtTree(ctx, rootTreeID, p, storage.SubtreeOptions{
		MaxDepth:       maxDepth,
		MaxNodes:       maxNodes,
		MaxEntries:     treestore.DefaultSubtreeMaxEntries,
		ExcludeTreeIDs: excludeSet,
		PathFilter:     pathFilter,
	})
	if filterErr != nil {
		return nil, filterErr
	}
	if err != nil {
		return nil, grpcError(err)
	}

	// Build proto snapshots, sanitizing ancestor directory TreeIds bottom-up
	// when a projection filter is active so hidden siblings outside the slice
	// or scoped key never leak directly or indirectly through a parent TreeId.
	snaps := make([]*corev1.TreeSnapshot, len(sub.Nodes))
	for i, node := range sub.Nodes {
		snap := &corev1.TreeSnapshot{
			Path:      node.Path,
			TreeId:    node.TreeID,
			Entries:   make([]*corev1.TreeEntry, 0, len(node.Entries)),
			Truncated: node.Truncated,
		}
		for _, entry := range node.Entries {
			snap.Entries = append(snap.Entries, treeEntryFromRepositoryEntry(entry))
		}
		snaps[i] = snap
	}

	if enforceProjection {
		projectedTreeIDs := make(map[string]string, len(snaps))
		// Process in reverse BFS order (deepest first) so each parent can
		// embed its child's sanitized projection-local TreeId.
		for i := len(snaps) - 1; i >= 0; i-- {
			snap := snaps[i]
			nodeContained := len(containedPrefixes) > 0 && isPathContainedInPrefixes(containedPrefixes, snap.Path)
			if !nodeContained && len(containedPrefixes) == 0 && snap.Path != "/" {
				// Global root read with account-level filtering: any path
				// inside a readable account is fully contained in that account.
				nodeContained = true
			}
			if nodeContained {
				projectedTreeIDs[snap.Path] = snap.TreeId
				continue
			}
			for _, te := range snap.Entries {
				if te.GetKind() != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
					continue
				}
				childContained := len(containedPrefixes) > 0 && isPathContainedInPrefixes(containedPrefixes, te.GetPath())
				if !childContained && len(containedPrefixes) == 0 && te.GetPath() != "/" {
					childContained = true
				}
				if !childContained {
					te.TreeId = projectedTreeIDs[te.GetPath()]
				}
			}
			if snap.Truncated {
				snap.TreeId = ""
			} else {
				snap.TreeId = treeIDFromProtoEntries(snap.Entries)
			}
			projectedTreeIDs[snap.Path] = snap.TreeId
		}
	}

	maxRespBytes := readTreesMaxResponseBytes
	if capLimit := rpclimits.MaxUnaryMessageBytes / 4; capLimit > 0 && capLimit < maxRespBytes {
		maxRespBytes = capLimit
	}

	resp := &corev1.ReadTreesResponse{
		CommitId:  commitID,
		Trees:     make([]*corev1.TreeSnapshot, 0, len(snaps)),
		Truncated: sub.Truncated,
	}
	respBytes := proto.Size(resp)

	for _, snap := range snaps {
		snapBytes := proto.Size(snap) + 8
		if respBytes+snapBytes > maxRespBytes {
			if len(resp.Trees) > 0 {
				resp.Truncated = true
				break
			}
			// Single snapshot exceeds the wire budget: trim entries until it fits.
			snap.Truncated = true
			snap.TreeId = ""
			for len(snap.Entries) > 0 && respBytes+proto.Size(snap)+8 > maxRespBytes {
				cut := len(snap.Entries) / 2
				if cut == len(snap.Entries) {
					cut--
				}
				snap.Entries = snap.Entries[:cut]
			}
			resp.Truncated = true
			resp.Trees = append(resp.Trees, snap)
			break
		}
		resp.Trees = append(resp.Trees, snap)
		respBytes += snapBytes
	}

	return resp, nil
}

func treeIDFromProtoEntries(entries []*corev1.TreeEntry) string {
	idEntries := make([]objectid.TreeEntry, 0, len(entries))
	for _, entry := range entries {
		idEntries = append(idEntries, objectid.TreeEntry{
			Name:        entry.GetName(),
			Kind:        projectedObjectKind(entry.GetKind()),
			Mode:        entry.GetMode(),
			TreeID:      entry.GetTreeId(),
			BlobID:      entry.GetBlobId(),
			Size:        entry.GetSize(),
			ContentHash: entry.GetContentHash(),
		})
	}
	return objectid.TreeID(idEntries)
}

func canonicalSliceIncludedPaths(slice *corev1.Slice) ([]string, error) {
	raw := slice.GetDefinition().GetIncludedPaths()
	out := make([]string, 0, len(raw))
	for _, prefix := range raw {
		canonical, err := repositoryReadPath(prefix)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		out = append(out, canonical)
	}
	return out, nil
}

func isPathContainedInPrefixes(prefixes []string, p string) bool {
	for _, prefix := range prefixes {
		if repositoryPathContains(prefix, p) {
			return true
		}
	}
	return false
}

func isPathVisibleInPrefixes(prefixes []string, p string) bool {
	for _, prefix := range prefixes {
		if repositoryPathContains(prefix, p) || repositoryPathContains(p, prefix) {
			return true
		}
	}
	return false
}
