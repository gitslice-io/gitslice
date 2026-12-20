package codeintel

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type resolvedTarget struct {
	slice         *corev1.Slice
	canonicalPath string
	commitID      string
	rootTreeID    string
	isDraft       bool

	// Best matching SCIP index (nil if none uploaded for slice).
	scipRecord *storage.CodeIntelIndexRecord
	exactSCIP  bool
}

func (s *Service) resolveTarget(
	ctx context.Context,
	sliceRef *corev1.SliceRef,
	commitID, rawPath, changesetID, patchsetID, rootTreeID string,
) (*resolvedTarget, error) {
	subjectID := svckit.OptionalSubject(ctx)
	canonicalPath, err := paths.Canonical(rawPath)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	var (
		slice                  *corev1.Slice
		effCommit              = strings.TrimSpace(commitID)
		effRootTree            = strings.TrimSpace(rootTreeID)
		callerSuppliedRootTree = effRootTree != ""
		needRootTreeAuth       = callerSuppliedRootTree
		isDraft                bool
	)

	csID := strings.TrimSpace(changesetID)
	if csID != "" {
		if s.Changesets == nil {
			return nil, status.Error(codes.Unavailable, "changesets store is not enabled")
		}
		cs, gerr := s.Changesets.Get(ctx, csID)
		if gerr != nil {
			return nil, svckit.GRPCError(gerr)
		}
		if sliceRef == nil {
			sliceRef = cs.GetAuthoringSlice()
		}
		slice, err = svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		// Verify the requested changeset belongs to this authorized slice.
		if cs.GetAuthoringSlice() != nil && slice.GetRef() != nil {
			if cs.GetAuthoringSlice().GetAccount() != slice.GetRef().GetAccount() ||
				cs.GetAuthoringSlice().GetSlice() != slice.GetRef().GetSlice() {
				return nil, status.Error(codes.PermissionDenied, "changeset does not belong to slice")
			}
		}
		ps := selectPatchset(cs, strings.TrimSpace(patchsetID))
		if ps == nil {
			return nil, status.Error(codes.NotFound, "patchset not found")
		}
		if effCommit == "" {
			effCommit = strings.TrimSpace(ps.GetBaseCommitId())
		}
		if effRootTree == "" {
			effRootTree = strings.TrimSpace(ps.GetResultTreeId())
			needRootTreeAuth = false
		} else if effRootTree == strings.TrimSpace(ps.GetResultTreeId()) || effRootTree == strings.TrimSpace(ps.GetBaseTreeId()) {
			needRootTreeAuth = false
		}
		isDraft = true
	} else {
		if sliceRef == nil {
			return nil, status.Error(codes.InvalidArgument, "slice is required")
		}
		slice, err = svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, authz.ActionRead)
		if err != nil {
			return nil, err
		}
	}

	if err := svckit.EnsureRepositoryPathInSlice(slice, canonicalPath); err != nil {
		return nil, err
	}

	if effCommit == "" && s.Repository != nil {
		targetRef, rerr := svckit.ResolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				effCommit = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}

	if needRootTreeAuth && effRootTree != "" && s.Repository != nil {
		// Authorize caller-supplied root_tree_id (must match a commit or a
		// changeset authored in this slice).
		okTree := false
		if has, herr := s.Repository.HasCommitWithRootTree(ctx, effRootTree); herr == nil && has {
			okTree = true
		} else if s.Changesets != nil {
			if refs, aerr := s.Changesets.AuthoringSlicesForTree(ctx, effRootTree); aerr == nil {
				for _, r := range refs {
					if r.GetAccount() == slice.GetRef().GetAccount() && r.GetSlice() == slice.GetRef().GetSlice() {
						okTree = true
						isDraft = true
						break
					}
				}
			}
		}
		if !okTree {
			return nil, status.Error(codes.PermissionDenied, "root_tree_id is not accessible in this slice")
		}
	}

	if effRootTree == "" && effCommit != "" {
		if rt := s.rootTreeForCommit(ctx, effCommit); rt != "" {
			effRootTree = rt
		}
	}

	tgt := &resolvedTarget{
		slice:         slice,
		canonicalPath: canonicalPath,
		commitID:      effCommit,
		rootTreeID:    effRootTree,
		isDraft:       isDraft,
	}

	// Locate Tier-2 exact SCIP index or Tier-3 nearest indexed ancestor using a
	// single short-TTL cached slice query instead of two DB queries per click.
	// When the target slice has no direct index (for example a sub-slice like
	// gitslice/cli or a monorepo umbrella slice like gitslice/home), reuse an
	// index from an overlapping slice in the same account that covers
	// canonicalPath and that the caller is also authorized to read.
	if s.CodeIntel != nil && s.ObjectStore != nil {
		if rec, exact := s.matchSCIPIndexForSlice(ctx, slice.GetId(), canonicalPath, effCommit, isDraft); rec != nil {
			tgt.scipRecord = rec
			tgt.exactSCIP = exact
			return tgt, nil
		}
		if rec, exact := s.findOverlappingSliceIndex(ctx, subjectID, slice, canonicalPath, effCommit, isDraft); rec != nil {
			tgt.scipRecord = rec
			tgt.exactSCIP = exact
		}
	}
	return tgt, nil
}

func (s *Service) indexCoversPath(ctx context.Context, rec *storage.CodeIntelIndexRecord, canonicalPath string) bool {
	if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
		return false
	}
	if canonicalPath == "" || s.ObjectStore == nil {
		return true
	}
	ok, err := s.shards().HasFile(ctx, rec.RootObjectKey, canonicalPath)
	return err == nil && ok
}

func (s *Service) matchSCIPIndexForSlice(
	ctx context.Context,
	sliceID string,
	canonicalPath string,
	effCommit string,
	isDraft bool,
) (*storage.CodeIntelIndexRecord, bool) {
	recent := s.listRecentIndexes(ctx, sliceID)
	if !isDraft && effCommit != "" {
		for _, rec := range recent {
			if rec != nil && rec.Index != nil && strings.TrimSpace(rec.Index.GetCommitId()) == effCommit {
				if s.indexCoversPath(ctx, rec, canonicalPath) {
					return rec, true
				}
			}
		}
		// Only query the DB specifically for effCommit when the recent window
		// was saturated (older historical commit lookup).
		if len(recent) >= recentIndexListLimit {
			if exact, lerr := s.CodeIntel.ListCodeIntelIndexes(ctx, sliceID, effCommit, 20); lerr == nil {
				for _, rec := range exact {
					if s.indexCoversPath(ctx, rec, canonicalPath) {
						return rec, true
					}
				}
			}
		}
	}
	if len(recent) > 0 {
		if rec := s.pickNearestAncestorIndex(ctx, effCommit, canonicalPath, recent); rec != nil {
			return rec, false
		}
	}
	return nil, false
}

func (s *Service) findOverlappingSliceIndex(
	ctx context.Context,
	subjectID string,
	targetSlice *corev1.Slice,
	canonicalPath string,
	effCommit string,
	isDraft bool,
) (*storage.CodeIntelIndexRecord, bool) {
	if s.Slices == nil || targetSlice == nil || targetSlice.GetRef() == nil {
		return nil, false
	}
	account := strings.TrimSpace(targetSlice.GetRef().GetAccount())
	if account == "" {
		return nil, false
	}
	candidates := s.listAccountSlices(ctx, account)
	if len(candidates) == 0 {
		return nil, false
	}

	var authorizer authz.Authorizer
	if s.Auth != nil {
		authorizer = authz.New(s.Auth)
	}

	var (
		bestRec         *storage.CodeIntelIndexRecord
		bestExact       bool
		bestSpecificity int
		bestCreatedAt   string
	)
	for _, other := range candidates {
		if other == nil || other.GetId() == "" || other.GetId() == targetSlice.GetId() {
			continue
		}
		if svckit.EnsureRepositoryPathInSlice(other, canonicalPath) != nil {
			continue
		}
		// Strict authorization: caller must also be allowed to read the donor
		// slice so private slice indexes never leak to unauthorized viewers.
		if s.Auth != nil && authorizer.Authorize(ctx, subjectID, other, authz.ActionRead) != nil {
			continue
		}
		rec, exact := s.matchSCIPIndexForSlice(ctx, other.GetId(), canonicalPath, effCommit, isDraft)
		if rec == nil {
			continue
		}
		spec := slicePathSpecificity(other, canonicalPath)
		createdAt := rec.Index.GetCreatedAt()
		if bestRec == nil ||
			(exact && !bestExact) ||
			(exact == bestExact && spec > bestSpecificity) ||
			(exact == bestExact && spec == bestSpecificity && createdAt > bestCreatedAt) {
			bestRec = rec
			bestExact = exact
			bestSpecificity = spec
			bestCreatedAt = createdAt
		}
	}
	return bestRec, bestExact
}

func slicePathSpecificity(slice *corev1.Slice, canonicalPath string) int {
	if slice == nil || slice.GetDefinition() == nil {
		return 0
	}
	best := 0
	for _, inc := range slice.GetDefinition().GetIncludedPaths() {
		clean := strings.TrimSuffix(strings.TrimSpace(inc), "/")
		if clean == "" {
			if best < 1 {
				best = 1
			}
			continue
		}
		if canonicalPath == clean || strings.HasPrefix(canonicalPath, clean+"/") {
			if len(clean) > best {
				best = len(clean)
			}
		}
	}
	return best
}

func (s *Service) listAccountSlices(ctx context.Context, account string) []*corev1.Slice {
	if s == nil || s.Slices == nil || strings.TrimSpace(account) == "" {
		return nil
	}
	key := strings.TrimSpace(account)
	slices, err := s.caches().accountSlices.GetOrLoad(ctx, key, key, func(loadCtx context.Context) ([]*corev1.Slice, time.Time, bool, error) {
		listed, _, lerr := s.Slices.ListSorted(loadCtx, key, "all", "", "", 200, false, storage.SliceSortName)
		if lerr != nil {
			return nil, time.Time{}, false, lerr
		}
		return listed, time.Now().Add(accountSlicesCacheTTL), true, nil
	})
	if err != nil {
		return nil
	}
	return slices
}

func (s *Service) listRecentIndexes(ctx context.Context, sliceID string) []*storage.CodeIntelIndexRecord {
	if s == nil || s.CodeIntel == nil || strings.TrimSpace(sliceID) == "" {
		return nil
	}
	key := strings.TrimSpace(sliceID)
	recs, err := s.caches().recentIndexes.GetOrLoad(ctx, key, key, func(loadCtx context.Context) ([]*storage.CodeIntelIndexRecord, time.Time, bool, error) {
		listed, lerr := s.CodeIntel.ListCodeIntelIndexes(loadCtx, key, "", recentIndexListLimit)
		if lerr != nil {
			return nil, time.Time{}, false, lerr
		}
		return listed, time.Now().Add(recentIndexCacheTTL), true, nil
	})
	if err != nil {
		return nil
	}
	return recs
}

func selectPatchset(cs *corev1.Changeset, patchsetID string) *corev1.Patchset {
	if cs == nil {
		return nil
	}
	if patchsetID == "" {
		patchsetID = strings.TrimSpace(cs.GetCurrentPatchsetId())
	}
	for _, ps := range cs.GetPatchsets() {
		if ps.GetId() == patchsetID {
			return ps
		}
	}
	if len(cs.GetPatchsets()) > 0 {
		return cs.GetPatchsets()[len(cs.GetPatchsets())-1]
	}
	return nil
}

func (s *Service) pickNearestAncestorIndex(
	ctx context.Context,
	startCommitID string,
	canonicalPath string,
	candidates []*storage.CodeIntelIndexRecord,
) *storage.CodeIntelIndexRecord {
	if len(candidates) == 0 {
		return nil
	}
	byCommit := make(map[string][]*storage.CodeIntelIndexRecord, len(candidates))
	for _, rec := range candidates {
		if rec == nil || rec.Index == nil {
			continue
		}
		cid := strings.TrimSpace(rec.Index.GetCommitId())
		if cid != "" {
			byCommit[cid] = append(byCommit[cid], rec)
		}
	}
	matchAtCommit := func(cid string) *storage.CodeIntelIndexRecord {
		for _, rec := range byCommit[cid] {
			if s.indexCoversPath(ctx, rec, canonicalPath) {
				return rec
			}
		}
		return nil
	}
	if startCommitID != "" {
		if rec := matchAtCommit(startCommitID); rec != nil {
			return rec
		}
		if s.Repository != nil {
			if ancestry, err := s.Repository.CommitAncestry(ctx, startCommitID, 256); err == nil {
				for _, ancID := range ancestry {
					if rec := matchAtCommit(ancID); rec != nil {
						return rec
					}
				}
			}
		}
	}
	// Fallback to the newest uploaded index covering canonicalPath when ancestry
	// is shallow or unavailable.
	for _, rec := range candidates {
		if s.indexCoversPath(ctx, rec, canonicalPath) {
			return rec
		}
	}
	return nil
}

func (s *Service) rootTreeForCommit(ctx context.Context, commitID string) string {
	if s.Repository == nil || strings.TrimSpace(commitID) == "" {
		return ""
	}
	cid := strings.TrimSpace(commitID)
	rt, err := s.caches().rootTrees.GetOrLoad(ctx, cid, cid, func(loadCtx context.Context) (string, time.Time, bool, error) {
		treeID, rerr := s.Repository.RootTreeForCommit(loadCtx, cid)
		if rerr != nil {
			return "", time.Time{}, false, rerr
		}
		treeID = strings.TrimSpace(treeID)
		return treeID, time.Time{}, treeID != "", nil
	})
	if err != nil {
		return ""
	}
	return rt
}

func (s *Service) lookupTreeFileAtTree(ctx context.Context, rootTreeID, canonicalPath string) cachedTreeFile {
	if s.Repository == nil || rootTreeID == "" || canonicalPath == "" {
		return cachedTreeFile{}
	}
	key := rootTreeID + "|" + canonicalPath
	res, err := s.caches().treeFiles.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (cachedTreeFile, time.Time, bool, error) {
		entry, gerr := s.Repository.GetFileAtTree(loadCtx, rootTreeID, canonicalPath)
		if gerr != nil {
			if errors.Is(gerr, storage.ErrNotFound) {
				return cachedTreeFile{}, time.Time{}, true, nil
			}
			return cachedTreeFile{}, time.Time{}, false, gerr
		}
		if entry == nil || entry.ContentHash == "" {
			return cachedTreeFile{}, time.Time{}, true, nil
		}
		return cachedTreeFile{
			contentHash: entry.ContentHash,
			size:        entry.Size,
			found:       true,
		}, time.Time{}, true, nil
	})
	if err != nil {
		return cachedTreeFile{}
	}
	return res
}

func (s *Service) readBlobByHash(ctx context.Context, contentHash string, size int64) ([]byte, bool) {
	if s.ObjectStore == nil || contentHash == "" || size > maxFileBytes {
		return nil, false
	}
	data, err := s.caches().blobs.GetOrLoad(ctx, contentHash, contentHash, func(loadCtx context.Context) ([]byte, time.Time, bool, error) {
		rc, gerr := s.ObjectStore.Get(loadCtx, objectstore.BlobKey(contentHash), 0, maxFileBytes+1)
		if gerr != nil {
			return nil, time.Time{}, false, gerr
		}
		defer rc.Close()
		raw, rerr := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
		if rerr != nil || len(raw) > maxFileBytes {
			return nil, time.Time{}, false, io.ErrUnexpectedEOF
		}
		cacheable := len(raw) <= maxCachedBlobBytes
		return raw, time.Time{}, cacheable, nil
	})
	if err != nil {
		return nil, false
	}
	return data, true
}

// loadAncestorAndCurrent checks whether canonicalPath has the identical content
// hash at indexedCommit and tgt (avoiding both blob reads and diff-mapping when
// untouched). When the file changed, it fetches ancestor and current bytes in
// parallel via the immutable blob cache.
func (s *Service) loadAncestorAndCurrent(
	ctx context.Context,
	indexedCommit string,
	tgt *resolvedTarget,
) (unchanged bool, ancBytes []byte, ancOK bool, currBytes []byte, currOK bool) {
	var (
		ancMeta  cachedTreeFile
		currMeta cachedTreeFile
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if ancTree := s.rootTreeForCommit(ctx, indexedCommit); ancTree != "" {
			ancMeta = s.lookupTreeFileAtTree(ctx, ancTree, tgt.canonicalPath)
		}
	}()
	go func() {
		defer wg.Done()
		currTree := tgt.rootTreeID
		if currTree == "" && tgt.commitID != "" {
			currTree = s.rootTreeForCommit(ctx, tgt.commitID)
		}
		if currTree != "" {
			currMeta = s.lookupTreeFileAtTree(ctx, currTree, tgt.canonicalPath)
		}
	}()
	wg.Wait()

	if !ancMeta.found || !currMeta.found {
		return false, nil, false, nil, false
	}
	if ancMeta.contentHash != "" && ancMeta.contentHash == currMeta.contentHash {
		return true, nil, false, nil, false
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		ancBytes, ancOK = s.readBlobByHash(ctx, ancMeta.contentHash, ancMeta.size)
	}()
	go func() {
		defer wg.Done()
		currBytes, currOK = s.readBlobByHash(ctx, currMeta.contentHash, currMeta.size)
	}()
	wg.Wait()
	return false, ancBytes, ancOK, currBytes, currOK
}

func (s *Service) readFileAtTarget(ctx context.Context, rootTreeID, commitID, canonicalPath string) ([]byte, bool) {
	if rootTreeID != "" {
		return s.readFileAtTree(ctx, rootTreeID, canonicalPath)
	}
	if commitID != "" {
		return s.readFileAtCommit(ctx, commitID, canonicalPath)
	}
	return nil, false
}

func (s *Service) readFileAtCommit(ctx context.Context, commitID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || commitID == "" {
		return nil, false
	}
	rt := s.rootTreeForCommit(ctx, commitID)
	if rt == "" {
		return nil, false
	}
	return s.readFileAtTree(ctx, rt, canonicalPath)
}

func (s *Service) readFileAtTree(ctx context.Context, rootTreeID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || s.ObjectStore == nil || rootTreeID == "" {
		return nil, false
	}
	meta := s.lookupTreeFileAtTree(ctx, rootTreeID, canonicalPath)
	if !meta.found || meta.contentHash == "" {
		return nil, false
	}
	return s.readBlobByHash(ctx, meta.contentHash, meta.size)
}
