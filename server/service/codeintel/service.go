package codeintel

import (
	"context"
	"errors"
	"log/slog"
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

	recentIndexListLimit              = 50
	maxRetainedIndexesPerSliceIndexer = 3
	recentIndexCacheTTL               = 10 * time.Second
	accountSlicesCacheTTL             = 15 * time.Second
	maxCachedBlobBytes                = 512 << 10 // 512 KiB per cached file blob
	blobCacheMaxBytes                 = 16 << 20  // 16 MiB total in-memory blob cache
	previewConcurrency                = 12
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
	accountSlices *lru.Cache[string, []*corev1.Slice]
}

// DeltaIngestOptions configures incremental SCIP delta ingestion on top of an
// existing packed index on the same slice.
type DeltaIngestOptions struct {
	// BaseIndexID selects a specific base index on the same slice, or "latest"
	// to resolve the newest compatible index for (slice, indexer, pathPrefix).
	BaseIndexID string
	// BaseCommitID selects the newest compatible index on the same slice
	// attached to this commit ID when BaseIndexID is empty.
	BaseCommitID string
	// DeletedPaths lists repository-relative, prefix-relative, or canonical
	// paths removed since the base index commit.
	DeletedPaths []string
}

// LatestIndexInfo summarizes the newest matching packed SCIP index alongside
// its normalized manifest path prefix.
type LatestIndexInfo struct {
	Index      *corev1.CodeIntelIndex
	PathPrefix string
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
	IngestSCIPDelta(
		ctx context.Context,
		slice *corev1.Slice,
		commitID, pathPrefix, indexerName, indexerVersion string,
		scipData []byte,
		delta DeltaIngestOptions,
		uploadedBySubjectID string,
		allowPath func(canonicalPath string) bool,
	) (*corev1.CodeIntelIndex, error)
	LatestSCIPIndex(
		ctx context.Context,
		slice *corev1.Slice,
		indexerName, pathPrefix string,
		allowPath func(canonicalPath string) bool,
	) (*LatestIndexInfo, error)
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
			accountSlices: lru.New[string, []*corev1.Slice](256),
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

func (s *Service) invalidateAccountSlicesCache(account string) {
	if s == nil || s.cache == nil {
		return
	}
	if acc := strings.TrimSpace(account); acc != "" {
		s.cache.accountSlices.Delete(acc)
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

	compiled, err := s.shards().CompileAndStoreSCIP(ctx, rootKey, scipData, internalcodeintel.CompileOptions{
		SliceIncludedPaths: included,
		PathPrefix:         pathPrefix,
		IndexerName:        indexerName,
		IndexerVersion:     indexerVersion,
		AllowPath:          allowPath,
	})
	if err != nil {
		if errors.Is(err, internalcodeintel.ErrPayloadTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		if errors.Is(err, internalcodeintel.ErrInvalidSCIP) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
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
		_ = s.shards().DeleteIndex(ctx, rootKey)
		return nil, svckit.GRPCError(err)
	}
	s.pruneSupersededIndexes(ctx, slice.GetId(), compiled.IndexerName, pathPrefix)
	s.invalidateSliceIndexesCache(slice.GetId())
	if slice.GetRef() != nil {
		s.invalidateAccountSlicesCache(slice.GetRef().GetAccount())
	}
	s.resolveIndexUsernames(ctx, rec.Index)
	return rec.Index, nil
}

// pruneSupersededIndexes retains only the newest maxRetainedIndexesPerSliceIndexer
// SCIP indexes per (sliceID, indexerName, pathPrefix), deleting older metadata
// rows and their object-store payloads so repeated CI uploads do not accumulate
// unbounded storage while allowing multiple languages and monorepo subprojects
// to coexist on the same slice. Errors are logged and never fail the upload.
func (s *Service) pruneSupersededIndexes(ctx context.Context, sliceID, indexerName, pathPrefix string) {
	if s == nil || s.CodeIntel == nil {
		return
	}
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return
	}
	recs, err := s.CodeIntel.ListCodeIntelIndexes(ctx, sliceID, "", recentIndexListLimit)
	if err != nil {
		slog.Warn("codeintel: list indexes for retention pruning failed", "slice_id", sliceID, "error", err)
		return
	}
	wantIndexer := strings.ToLower(strings.TrimSpace(indexerName))
	wantPrefix := internalcodeintel.NormalizeManifestPathPrefix(pathPrefix)
	kept := 0
	for _, rec := range recs {
		if rec == nil || rec.Index == nil {
			continue
		}
		if strings.ToLower(strings.TrimSpace(rec.Index.GetIndexerName())) != wantIndexer {
			continue
		}
		recPrefix := ""
		if s.ObjectStore != nil && strings.TrimSpace(rec.RootObjectKey) != "" {
			if manifest, merr := s.shards().GetManifest(ctx, rec.RootObjectKey); merr == nil && manifest != nil {
				recPrefix = internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix)
			}
		}
		if recPrefix != wantPrefix {
			continue
		}
		kept++
		if kept <= maxRetainedIndexesPerSliceIndexer {
			continue
		}
		if err := s.CodeIntel.DeleteCodeIntelIndex(ctx, rec.Index.GetId()); err != nil && !errors.Is(err, storage.ErrNotFound) {
			slog.Warn("codeintel: delete superseded index metadata failed", "slice_id", sliceID, "index_id", rec.Index.GetId(), "error", err)
			continue
		}
		if s.ObjectStore != nil && strings.TrimSpace(rec.RootObjectKey) != "" {
			if err := s.shards().DeleteIndex(ctx, rec.RootObjectKey); err != nil {
				slog.Warn("codeintel: delete superseded index objects failed", "slice_id", sliceID, "index_id", rec.Index.GetId(), "root_key", rec.RootObjectKey, "error", err)
			}
		}
	}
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
	if s.ObjectStore != nil && strings.TrimSpace(rec.RootObjectKey) != "" {
		_ = s.shards().DeleteIndex(ctx, rec.RootObjectKey)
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
