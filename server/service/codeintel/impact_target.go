package codeintel

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultImpactMaxSymbols    = 50
	maxImpactMaxSymbols        = 200
	defaultImpactMaxRefsPerSym = 20
	maxImpactMaxRefsPerSym     = 100
	maxImpactAnalyzedFiles     = 100
	maxImpactSourceBytes       = 16 << 20 // 16 MiB total source read budget per request
	maxImpactBucketLoads       = 64
	maxImpactHeuristicLookups  = 15
	maxImpactConcurrency       = 8
	maxImpactAncestryDepth     = 64
	maxImpactPreviewFiles      = 24
	maxImpactDownstreamDirs    = 20
	maxImpactSemanticConflicts = 25
	maxImpactPeerListLimit     = 50
)

type impactTarget struct {
	subjectID        string
	changeset        *corev1.Changeset
	patchset         *corev1.Patchset
	slice            *corev1.Slice
	baseCommitID     string
	baseTreeID       string
	resultTreeID     string
	allChangedPaths  []string
	changedPathSet   map[string]bool
	ancestryOnce     sync.Once
	verifiedAncestry map[string]int // commitID -> distance (0 = baseCommitID)
}

type impactBudget struct {
	mu          sync.Mutex
	sourceBytes int64
	bucketLoads map[string]struct{}
	exhausted   bool
}

func newImpactBudget() *impactBudget {
	return &impactBudget{
		bucketLoads: make(map[string]struct{}),
	}
}

func (b *impactBudget) tryReserveSourceBytes(n int64) bool {
	if n < 0 {
		n = 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sourceBytes+n > maxImpactSourceBytes {
		b.exhausted = true
		return false
	}
	b.sourceBytes += n
	return true
}

func (b *impactBudget) tryReserveBucket(rootKey string, bucketID int) bool {
	key := rootKey + "|" + string(rune(bucketID))
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.bucketLoads[key]; ok {
		return true
	}
	if len(b.bucketLoads) >= maxImpactBucketLoads {
		b.exhausted = true
		return false
	}
	b.bucketLoads[key] = struct{}{}
	return true
}

func (b *impactBudget) isExhausted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exhausted
}

func (s *Service) resolveImpactTarget(ctx context.Context, req *corev1.AnalyzeChangesetImpactRequest) (*impactTarget, error) {
	if s == nil || s.Changesets == nil || s.Repository == nil {
		return nil, status.Error(codes.Unavailable, "changeset impact analysis is not enabled on this server")
	}
	csID := strings.TrimSpace(req.GetChangesetId())
	if csID == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id is required")
	}
	cs, err := s.Changesets.Get(ctx, csID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if cs == nil || cs.GetAuthoringSlice() == nil {
		return nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}

	subjectID := svckit.OptionalSubject(ctx)
	slice, err := s.authorizeChangesetReadSlice(ctx, subjectID, cs)
	if err != nil {
		return nil, err
	}

	ps, err := selectPatchsetStrict(cs, strings.TrimSpace(req.GetPatchsetId()))
	if err != nil {
		return nil, err
	}

	baseCommitID := strings.TrimSpace(ps.GetBaseCommitId())
	if baseCommitID == "" {
		baseCommitID = strings.TrimSpace(cs.GetBaseCommitId())
	}

	baseTreeID := strings.TrimSpace(ps.GetBaseTreeId())
	if baseTreeID == "" && strings.TrimSpace(ps.GetBaseKind()) != "patchset" && baseCommitID != "" {
		baseTreeID = s.rootTreeForCommit(ctx, baseCommitID)
	}
	resultTreeID := strings.TrimSpace(ps.GetResultTreeId())
	if resultTreeID == "" && cs.GetStatus() == "submitted" && ps.GetId() == cs.GetCurrentPatchsetId() && strings.TrimSpace(cs.GetCommitId()) != "" {
		resultTreeID = s.rootTreeForCommit(ctx, strings.TrimSpace(cs.GetCommitId()))
	}
	if baseTreeID == "" || resultTreeID == "" {
		return nil, status.Error(codes.FailedPrecondition, "patchset snapshot trees are unavailable for impact analysis")
	}

	// Build the FULL authorized changed-path set before any file-cap truncation so
	// in_changed_file classification stays accurate even on >100-file changesets.
	changedSet := make(map[string]bool)
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if svckit.EnsureRepositoryPathInSlice(slice, p) != nil {
			return
		}
		changedSet[p] = true
	}
	for _, p := range ps.GetChangedPaths() {
		addPath(p)
	}
	for _, edit := range ps.GetFileEdits() {
		if edit != nil {
			addPath(edit.GetPath())
		}
	}
	allPaths := make([]string, 0, len(changedSet))
	for p := range changedSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	return &impactTarget{
		subjectID:       subjectID,
		changeset:       cs,
		patchset:        ps,
		slice:           slice,
		baseCommitID:    baseCommitID,
		baseTreeID:      baseTreeID,
		resultTreeID:    resultTreeID,
		allChangedPaths: allPaths,
		changedPathSet:  changedSet,
	}, nil
}

// authorizeChangesetReadSlice enforces read authorization on cs.AuthoringSlice,
// matching ChangesetService's delegated controller read semantics when a human
// controller inspects their claimed agent's changeset.
func (s *Service) authorizeChangesetReadSlice(ctx context.Context, subjectID string, cs *corev1.Changeset) (*corev1.Slice, error) {
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, cs.GetAuthoringSlice(), authz.ActionRead)
	if err == nil {
		return slice, nil
	}
	if status.Code(err) != codes.PermissionDenied || strings.TrimSpace(subjectID) == "" || s.Auth == nil || s.Slices == nil {
		return nil, err
	}
	authorID := strings.TrimSpace(cs.GetAuthor())
	if authorID == "" || authorID == strings.TrimSpace(subjectID) {
		return nil, err
	}
	subjects, serr := s.Auth.SubjectsByIDs(ctx, []string{authorID})
	if serr != nil || strings.TrimSpace(subjects[authorID].ControllerSubjectID) != strings.TrimSpace(subjectID) {
		return nil, err
	}
	return svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, authorID, cs.GetAuthoringSlice(), authz.ActionRead)
}

func selectPatchsetStrict(cs *corev1.Changeset, patchsetID string) (*corev1.Patchset, error) {
	if cs == nil {
		return nil, status.Error(codes.NotFound, "changeset not found")
	}
	if patchsetID == "" {
		curID := strings.TrimSpace(cs.GetCurrentPatchsetId())
		if curID == "" {
			return nil, status.Error(codes.FailedPrecondition, "changeset has no current patchset")
		}
		for _, ps := range cs.GetPatchsets() {
			if ps != nil && ps.GetId() == curID {
				return ps, nil
			}
		}
		return nil, status.Error(codes.FailedPrecondition, "current patchset metadata not found")
	}
	for _, ps := range cs.GetPatchsets() {
		if ps != nil && ps.GetId() == patchsetID {
			if ps.GetChangesetId() != "" && ps.GetChangesetId() != cs.GetId() {
				return nil, status.Error(codes.PermissionDenied, "patchset does not belong to changeset")
			}
			return ps, nil
		}
	}
	return nil, status.Error(codes.NotFound, "patchset not found")
}

func (s *Service) readFileWithState(
	ctx context.Context,
	rootTreeID, canonicalPath string,
	budget *impactBudget,
) (internalcodeintel.FileReadState, string, []byte) {
	if s.Repository == nil || rootTreeID == "" || canonicalPath == "" {
		return internalcodeintel.FileStateUnavailable, "", nil
	}
	if err := ctx.Err(); err != nil {
		return internalcodeintel.FileStateUnavailable, "", nil
	}
	entry, err := s.Repository.GetFileAtTree(ctx, rootTreeID, canonicalPath)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return internalcodeintel.FileStateAbsent, "", nil
		}
		return internalcodeintel.FileStateUnavailable, "", nil
	}
	if entry == nil || entry.ContentHash == "" {
		return internalcodeintel.FileStateAbsent, "", nil
	}
	if entry.Size > maxFileBytes {
		return internalcodeintel.FileStateOversized, entry.ContentHash, nil
	}
	if budget != nil && !budget.tryReserveSourceBytes(entry.Size) {
		return internalcodeintel.FileStateOversized, entry.ContentHash, nil
	}
	if s.ObjectStore == nil {
		return internalcodeintel.FileStateUnavailable, entry.ContentHash, nil
	}
	data, ok := s.readBlobByHashStrict(ctx, entry.ContentHash, entry.Size)
	if !ok {
		return internalcodeintel.FileStateUnavailable, entry.ContentHash, nil
	}
	if internalcodeintel.IsBinaryContent(data) {
		return internalcodeintel.FileStateBinary, entry.ContentHash, nil
	}
	return internalcodeintel.FileStatePresent, entry.ContentHash, data
}

func (s *Service) readBlobByHashStrict(ctx context.Context, contentHash string, size int64) ([]byte, bool) {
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
		if rerr != nil {
			return nil, time.Time{}, false, rerr
		}
		if len(raw) > maxFileBytes {
			return nil, time.Time{}, false, io.ErrShortBuffer
		}
		cacheable := len(raw) <= maxCachedBlobBytes
		return raw, time.Time{}, cacheable, nil
	})
	if err != nil {
		return nil, false
	}
	return data, true
}

func (t *impactTarget) loadVerifiedAncestry(ctx context.Context, repo storage.RepositoryStore) map[string]int {
	t.ancestryOnce.Do(func() {
		t.verifiedAncestry = make(map[string]int)
		if t.baseCommitID == "" {
			return
		}
		t.verifiedAncestry[t.baseCommitID] = 0
		if repo == nil {
			return
		}
		anc, err := repo.CommitAncestry(ctx, t.baseCommitID, maxImpactAncestryDepth)
		if err != nil {
			return
		}
		for i, cid := range anc {
			cid = strings.TrimSpace(cid)
			if cid == "" {
				continue
			}
			if _, exists := t.verifiedAncestry[cid]; !exists {
				t.verifiedAncestry[cid] = i + 1
			}
		}
	})
	return t.verifiedAncestry
}

// selectSameSliceVerifiedIndex locates the best same-slice SCIP index covering
// canonicalPath whose commit is EITHER exact baseCommitID OR a verified ancestor
// of baseCommitID. It NEVER uses cross-slice donor indexes and NEVER falls back
// to an unrelated newest index.
func (s *Service) selectSameSliceVerifiedIndex(
	ctx context.Context,
	tgt *impactTarget,
	canonicalPath string,
) (*storage.CodeIntelIndexRecord, bool) {
	if s.CodeIntel == nil || s.ObjectStore == nil || tgt == nil || tgt.slice == nil {
		return nil, false
	}
	recent := s.listRecentIndexes(ctx, tgt.slice.GetId())
	if len(recent) == 0 {
		return nil, false
	}
	ancestry := tgt.loadVerifiedAncestry(ctx, s.Repository)
	if len(ancestry) == 0 {
		return nil, false
	}

	var (
		bestRec   *storage.CodeIntelIndexRecord
		bestDist  = int(1 << 30)
		bestExact bool
	)
	for _, rec := range recent {
		if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
			continue
		}
		cid := strings.TrimSpace(rec.Index.GetCommitId())
		dist, isAnc := ancestry[cid]
		if !isAnc {
			continue
		}
		if dist > bestDist {
			continue
		}
		if !s.indexCoversPath(ctx, rec, canonicalPath) {
			continue
		}
		if bestRec == nil || dist < bestDist || (dist == bestDist && rec.Index.GetCreatedAt() > bestRec.Index.GetCreatedAt()) {
			bestRec = rec
			bestDist = dist
			bestExact = dist == 0
		}
	}
	return bestRec, bestExact
}

// prioritizeImpactPaths sorts changed paths deterministically, preferring code
// files over config/non-code files when the changeset exceeds maxImpactAnalyzedFiles.
func prioritizeImpactPaths(allPaths []string) (selected []string, truncated bool) {
	if len(allPaths) <= maxImpactAnalyzedFiles {
		return allPaths, false
	}
	ranked := make([]string, len(allPaths))
	copy(ranked, allPaths)
	rankPath := func(p string) int {
		if internalcodeintel.IsConfigOrBuildPath(p) {
			return 1
		}
		if internalcodeintel.IsNonCodePath(p) {
			return 2
		}
		return 0
	}
	sort.Slice(ranked, func(i, j int) bool {
		ri, rj := rankPath(ranked[i]), rankPath(ranked[j])
		if ri != rj {
			return ri < rj
		}
		return ranked[i] < ranked[j]
	})
	return ranked[:maxImpactAnalyzedFiles], true
}
