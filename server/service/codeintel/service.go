package codeintel

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/lru"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	PrecisionPrecise       = "precise"
	PrecisionPreciseMapped = "precise_mapped"
	PrecisionHeuristic     = "heuristic"

	precisionPrecise       = PrecisionPrecise
	precisionPreciseMapped = PrecisionPreciseMapped
	precisionHeuristic     = PrecisionHeuristic

	defaultRefLimit = 100
	maxRefLimit     = 200
	maxFileBytes    = 2 << 20 // 2 MiB per source file read for diff-mapping/fallback/preview
	maxPreviewLen   = 180
	maxPreviewFiles = 40

	recentIndexListLimit = 50
	recentIndexCacheTTL  = 10 * time.Second
	maxCachedBlobBytes   = 512 << 10 // 512 KiB per cached file blob
	blobCacheMaxBytes    = 16 << 20  // 16 MiB total in-memory blob cache
	previewConcurrency   = 12
)

type cachedTreeFile struct {
	contentHash string
	size        int64
	found       bool
}

type serviceCaches struct {
	rootTrees     *lru.Cache[string, string]
	treeFiles     *lru.Cache[string, cachedTreeFile]
	blobs         *lru.Cache[string, []byte]
	recentIndexes *lru.Cache[string, []*storage.CodeIntelIndexRecord]
}

// Ingester is the minimal SCIP index ingestion contract consumed by trusted
// automation run handlers (e.g., AutomationRunService.ServeCodeIntelHTTP).
type Ingester interface {
	IngestSCIPIndex(
		ctx context.Context,
		slice *corev1.Slice,
		commitID, pathPrefix, indexerName, indexerVersion string,
		scipData []byte,
		uploadedBySubjectID string,
		allowPath func(canonicalPath string) bool,
	) (*corev1.CodeIntelIndex, error)
}

// Service implements gitslice.core.v1.CodeIntelService with 3-tier resolution:
// exact SCIP (Tier 2), ancestor SCIP diff-mapping (Tier 3), and zero-config
// import/scope-aware fallback (Tier 1).
type Service struct {
	Auth        storage.AuthStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Changesets  storage.ChangesetStore
	CodeIntel   storage.CodeIntelStore
	ObjectStore objectstore.Store
	Derived     *derived.Manager

	shardsOnce sync.Once
	shardStore *internalcodeintel.ShardStore

	cachesOnce sync.Once
	cache      *serviceCaches
}

func (s *Service) shards() *internalcodeintel.ShardStore {
	s.shardsOnce.Do(func() {
		if s.ObjectStore != nil {
			s.shardStore = internalcodeintel.NewShardStore(s.ObjectStore)
		}
	})
	return s.shardStore
}

func (s *Service) caches() *serviceCaches {
	s.cachesOnce.Do(func() {
		s.cache = &serviceCaches{
			rootTrees: lru.New[string, string](2048),
			treeFiles: lru.New[string, cachedTreeFile](4096),
			blobs: lru.New[string, []byte](1024,
				lru.WithMaxBytes(blobCacheMaxBytes, func(b []byte) int64 {
					return int64(len(b) + 64)
				}),
			),
			recentIndexes: lru.New[string, []*storage.CodeIntelIndexRecord](256),
		}
	})
	return s.cache
}

func (s *Service) invalidateSliceIndexesCache(sliceID string) {
	if s == nil || s.cache == nil {
		return
	}
	if id := strings.TrimSpace(sliceID); id != "" {
		s.cache.recentIndexes.Delete(id)
	}
}

func (s *Service) UploadCodeIntelIndex(ctx context.Context, req *corev1.UploadCodeIntelIndexRequest) (*corev1.CodeIntelIndex, error) {
	if s.CodeIntel == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionWrite)
	if err != nil {
		return nil, err
	}

	commitID := strings.TrimSpace(req.GetCommitId())
	if commitID == "" && s.Repository != nil {
		targetRef, rerr := svckit.ResolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				commitID = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}
	return s.IngestSCIPIndex(ctx, slice, commitID, req.GetPathPrefix(), req.GetIndexerName(), req.GetIndexerVersion(), req.GetScipData(), subjectID, func(canonicalPath string) bool {
		return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
	})
}

// IngestSCIPIndex parses, compiles, stores, and registers a SCIP code
// intelligence index for slice at commitID, enforcing allowPath containment.
func (s *Service) IngestSCIPIndex(
	ctx context.Context,
	slice *corev1.Slice,
	commitID, pathPrefix, indexerName, indexerVersion string,
	scipData []byte,
	uploadedBySubjectID string,
	allowPath func(canonicalPath string) bool,
) (*corev1.CodeIntelIndex, error) {
	if s == nil || s.CodeIntel == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	if slice == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, status.Error(codes.InvalidArgument, "commit_id is required when slice head cannot be resolved")
	}
	if len(scipData) == 0 {
		return nil, status.Error(codes.InvalidArgument, "scip_data is required")
	}

	parsed, err := internalcodeintel.ParseSCIP(scipData)
	if err != nil {
		if errors.Is(err, internalcodeintel.ErrPayloadTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	indexID, err := objectid.RandomID("ci")
	if err != nil {
		return nil, status.Errorf(codes.Internal, "generate codeintel index id: %v", err)
	}
	rootKey := internalcodeintel.RootObjectKey(slice.GetId(), indexID)
	var included []string
	if slice.GetDefinition() != nil {
		included = slice.GetDefinition().GetIncludedPaths()
	}
	if allowPath == nil {
		allowPath = func(canonicalPath string) bool {
			return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
		}
	}

	compiled, err := s.shards().CompileAndStore(ctx, rootKey, parsed, internalcodeintel.CompileOptions{
		SliceIncludedPaths: included,
		PathPrefix:         pathPrefix,
		IndexerName:        indexerName,
		IndexerVersion:     indexerVersion,
		AllowPath:          allowPath,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}

	rec, err := s.CodeIntel.CreateCodeIntelIndex(ctx, storage.CreateCodeIntelIndexInput{
		ID:                  indexID,
		SliceID:             slice.GetId(),
		Slice:               slice.GetRef(),
		CommitID:            commitID,
		IndexerName:         compiled.IndexerName,
		IndexerVersion:      compiled.IndexerVersion,
		RootObjectKey:       rootKey,
		DocumentCount:       compiled.DocumentCount,
		SymbolCount:         compiled.SymbolCount,
		OccurrenceCount:     compiled.OccurrenceCount,
		SizeBytes:           compiled.SizeBytes,
		UploadedBySubjectID: uploadedBySubjectID,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.invalidateSliceIndexesCache(slice.GetId())
	s.resolveIndexUsernames(ctx, rec.Index)
	return rec.Index, nil
}

func (s *Service) ListCodeIntelIndexes(ctx context.Context, req *corev1.ListCodeIntelIndexesRequest) (*corev1.ListCodeIntelIndexesResponse, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence is not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	recs, err := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), req.GetCommitId(), int(req.GetLimit()))
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	indexes := make([]*corev1.CodeIntelIndex, 0, len(recs))
	for _, r := range recs {
		if r != nil && r.Index != nil {
			indexes = append(indexes, r.Index)
		}
	}
	s.resolveIndexUsernames(ctx, indexes...)
	return &corev1.ListCodeIntelIndexesResponse{Indexes: indexes}, nil
}

func (s *Service) DeleteCodeIntelIndex(ctx context.Context, req *corev1.DeleteCodeIntelIndexRequest) (*corev1.Empty, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	rec, err := s.CodeIntel.GetCodeIntelIndex(ctx, id)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rec.Index.GetSlice(), authz.ActionWrite); err != nil {
		return nil, err
	}
	if err := s.CodeIntel.DeleteCodeIntelIndex(ctx, rec.Index.GetId()); err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.invalidateSliceIndexesCache(rec.SliceID)
	return &corev1.Empty{}, nil
}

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
	if s.CodeIntel != nil && s.ObjectStore != nil {
		recent := s.listRecentIndexes(ctx, slice.GetId())
		if !isDraft && effCommit != "" {
			for _, rec := range recent {
				if rec != nil && rec.Index != nil && strings.TrimSpace(rec.Index.GetCommitId()) == effCommit {
					tgt.scipRecord = rec
					tgt.exactSCIP = true
					return tgt, nil
				}
			}
			// Only query the DB specifically for effCommit when the recent window
			// was saturated (older historical commit lookup).
			if len(recent) >= recentIndexListLimit {
				if exact, lerr := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), effCommit, 1); lerr == nil && len(exact) > 0 {
					tgt.scipRecord = exact[0]
					tgt.exactSCIP = true
					return tgt, nil
				}
			}
		}
		if len(recent) > 0 {
			tgt.scipRecord = s.pickNearestAncestorIndex(ctx, effCommit, recent)
			tgt.exactSCIP = false
		}
	}
	return tgt, nil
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
	candidates []*storage.CodeIntelIndexRecord,
) *storage.CodeIntelIndexRecord {
	if len(candidates) == 0 {
		return nil
	}
	byCommit := make(map[string]*storage.CodeIntelIndexRecord, len(candidates))
	for _, rec := range candidates {
		if rec == nil || rec.Index == nil {
			continue
		}
		cid := strings.TrimSpace(rec.Index.GetCommitId())
		if cid != "" {
			if _, exists := byCommit[cid]; !exists {
				byCommit[cid] = rec
			}
		}
	}
	if startCommitID != "" {
		if rec, ok := byCommit[startCommitID]; ok {
			return rec
		}
		if s.Repository != nil {
			if ancestry, err := s.Repository.CommitAncestry(ctx, startCommitID, 256); err == nil {
				for _, ancID := range ancestry {
					if rec, ok := byCommit[ancID]; ok {
						return rec
					}
				}
			}
		}
	}
	// Fallback to latest uploaded index for the slice if ancestry is shallow or unavailable.
	return candidates[0]
}
