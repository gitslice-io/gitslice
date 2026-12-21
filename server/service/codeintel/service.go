package codeintel

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/lru"
	"gitslice.io/gitslice/server/internal/searchshard"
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
	maxRetainedGCListLimit            = 500
	maxRetainedIndexesPerSliceIndexer = 3
	recentIndexCacheTTL               = 10 * time.Second
	accountSlicesCacheTTL             = 15 * time.Second
	overlayCacheTTL                   = 10 * time.Second
	sliceCodeIntelLeaseTTL            = 30 * time.Second
	sliceCodeIntelLeaseWait           = 30 * time.Second
	maxCrossFileDiffPaths             = 2000
	maxDraftFallbackFiles             = 64
	maxFastForwardSlicesPerCommit     = 32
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
	treeDiffs     *lru.Cache[string, *cachedTreeDiff]
	lineMaps      *lru.Cache[string, *internalcodeintel.LineMap]
	overlays      *lru.Cache[string, []*internalcodeintel.SCIPOverlay]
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
	IngestSCIPOverlay(
		ctx context.Context,
		slice *corev1.Slice,
		pathPrefix, indexerName, indexerVersion string,
		scipData []byte,
		opts OverlayIngestOptions,
		uploadedBySubjectID string,
		allowPath func(canonicalPath string) bool,
	) (*OverlayInfo, error)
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
	SearchIndex *searchshard.Service
	Leases      storage.LeaseCoordinator
	NodeID      string

	shardsOnce sync.Once
	shardStore *internalcodeintel.ShardStore

	cachesOnce sync.Once
	cache      *serviceCaches

	sliceLockMu sync.Mutex
	sliceLocks  map[string]*sync.Mutex
}

func (s *Service) shards() *internalcodeintel.ShardStore {
	s.shardsOnce.Do(func() {
		if s.ObjectStore != nil {
			s.shardStore = internalcodeintel.NewShardStore(
				s.ObjectStore,
				internalcodeintel.WithNotFoundMatcher(func(err error) bool {
					return errors.Is(err, storage.ErrNotFound)
				}),
			)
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
			treeDiffs:     lru.New[string, *cachedTreeDiff](512),
			lineMaps:      lru.New[string, *internalcodeintel.LineMap](1024),
			overlays:      lru.New[string, []*internalcodeintel.SCIPOverlay](256),
		}
	})
	return s.cache
}

func (s *Service) sliceLockFor(sliceID string) *sync.Mutex {
	s.sliceLockMu.Lock()
	defer s.sliceLockMu.Unlock()
	if s.sliceLocks == nil {
		s.sliceLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.sliceLocks[sliceID]
	if !ok {
		mu = &sync.Mutex{}
		s.sliceLocks[sliceID] = mu
	}
	return mu
}

// withSliceCodeIntelLock serializes mutating SCIP delta, retention pruning,
// overlay directory updates, and CAS GC operations per slice both in-process
// (via per-slice sync.Mutex) and across replicas (via storage.LeaseCoordinator
// when configured) so concurrent base_index_id=latest deltas never suffer lost
// updates and live CAS blobs are never reclaimed mid-write.
func (s *Service) withSliceCodeIntelLock(ctx context.Context, sliceID string, fn func(context.Context) error) error {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return fn(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	mu := s.sliceLockFor(sliceID)
	mu.Lock()
	defer mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Leases != nil {
		leaseName := storage.FormatLeaseName("codeintel:slice", sliceID)
		owner := storage.FormatLeaseOwner(s.NodeID, "codeintel")
		release, acquired, err := storage.AcquireLeaseWithRetry(ctx, s.Leases, leaseName, owner, sliceCodeIntelLeaseTTL, sliceCodeIntelLeaseWait)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return svckit.GRPCError(err)
		}
		if !acquired {
			return status.Error(codes.Aborted, "codeintel slice lock busy; please retry")
		}
		defer release()
	}
	return fn(ctx)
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
		_ = s.withSliceCodeIntelLock(ctx, slice.GetId(), func(lockCtx context.Context) error {
			s.deleteIndexObjectsSafely(lockCtx, slice.GetId(), []string{rootKey})
			return nil
		})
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
// rows and their unreferenced object-store payloads so repeated CI uploads do
// not accumulate unbounded storage while allowing multiple languages and
// monorepo subprojects to coexist on the same slice. Errors are logged and
// never fail the upload.
func (s *Service) pruneSupersededIndexes(ctx context.Context, sliceID, indexerName, pathPrefix string) {
	if s == nil || s.CodeIntel == nil {
		return
	}
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return
	}
	if err := s.withSliceCodeIntelLock(ctx, sliceID, func(lockCtx context.Context) error {
		s.pruneSupersededIndexesLocked(lockCtx, sliceID, indexerName, pathPrefix)
		return nil
	}); err != nil {
		slog.Warn("codeintel: acquire slice lock for retention pruning failed", "slice_id", sliceID, "error", err)
	}
}

// pruneSupersededIndexesLocked performs retention pruning assuming the caller
// already holds withSliceCodeIntelLock for sliceID.
func (s *Service) pruneSupersededIndexesLocked(ctx context.Context, sliceID, indexerName, pathPrefix string) {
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
	var deletedRootKeys []string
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
		if rk := strings.TrimSpace(rec.RootObjectKey); rk != "" {
			deletedRootKeys = append(deletedRootKeys, rk)
		}
	}
	if len(deletedRootKeys) > 0 {
		s.deleteIndexObjectsSafely(ctx, sliceID, deletedRootKeys)
	}
}

// deleteIndexObjectsSafely removes retired index manifests and only the CAS
// blobs not referenced by any remaining retained index on sliceID. Must be
// called while holding withSliceCodeIntelLock for sliceID.
func (s *Service) deleteIndexObjectsSafely(ctx context.Context, sliceID string, deletedRootKeys []string) {
	if s == nil || s.ObjectStore == nil || len(deletedRootKeys) == 0 {
		return
	}
	deletedSet := make(map[string]struct{}, len(deletedRootKeys))
	for _, rk := range deletedRootKeys {
		rk = strings.TrimSpace(rk)
		if rk != "" {
			deletedSet[rk] = struct{}{}
		}
	}
	if len(deletedSet) == 0 {
		return
	}

	var retainedRootKeys []string
	if s.CodeIntel != nil && strings.TrimSpace(sliceID) != "" {
		remaining, err := s.CodeIntel.ListCodeIntelIndexes(ctx, sliceID, "", maxRetainedGCListLimit)
		if err != nil {
			slog.Warn("codeintel: list retained indexes before CAS GC failed; skipping object deletion", "slice_id", sliceID, "error", err)
			return
		}
		retainedRootKeys = make([]string, 0, len(remaining))
		for _, r := range remaining {
			if r == nil {
				continue
			}
			rk := strings.TrimSpace(r.RootObjectKey)
			if rk == "" {
				continue
			}
			if _, isDeleted := deletedSet[rk]; isDeleted {
				continue
			}
			retainedRootKeys = append(retainedRootKeys, rk)
		}
	}

	keepCASKeys, err := s.shards().CollectReferencedCASKeys(ctx, retainedRootKeys)
	if err != nil {
		slog.Warn("codeintel: collect referenced CAS keys failed; skipping object deletion", "slice_id", sliceID, "error", err)
		return
	}

	for _, rk := range deletedRootKeys {
		rk = strings.TrimSpace(rk)
		if rk == "" {
			continue
		}
		if err := s.shards().DeleteUnreferencedCASKeys(ctx, rk, keepCASKeys); err != nil {
			slog.Warn("codeintel: delete unreferenced CAS objects failed", "slice_id", sliceID, "root_key", rk, "error", err)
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
	if err := s.withSliceCodeIntelLock(ctx, rec.SliceID, func(lockCtx context.Context) error {
		if derr := s.CodeIntel.DeleteCodeIntelIndex(lockCtx, rec.Index.GetId()); derr != nil {
			return svckit.GRPCError(derr)
		}
		if s.ObjectStore != nil && strings.TrimSpace(rec.RootObjectKey) != "" {
			s.deleteIndexObjectsSafely(lockCtx, rec.SliceID, []string{rec.RootObjectKey})
		}
		s.invalidateSliceIndexesCache(rec.SliceID)
		return nil
	}); err != nil {
		return nil, err
	}
	return &corev1.Empty{}, nil
}

func (s *Service) resolveIndexUsernames(ctx context.Context, indexes ...*corev1.CodeIntelIndex) {
	if s.Auth == nil || len(indexes) == 0 {
		return
	}
	ids := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		if idx != nil && idx.UploadedBySubjectId != "" {
			ids = append(ids, idx.UploadedBySubjectId)
		}
	}
	if len(ids) == 0 {
		return
	}
	usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, svckit.UniqueNonEmptyStrings(ids...)...)
	if err != nil {
		return
	}
	for _, idx := range indexes {
		if idx == nil {
			continue
		}
		if u := usernames[strings.TrimSpace(idx.UploadedBySubjectId)]; u != "" {
			idx.UploadedByUsername = u
		}
	}
}
