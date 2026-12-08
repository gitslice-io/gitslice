package service

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	codeIntelPrecisionPrecise       = "precise"
	codeIntelPrecisionPreciseMapped = "precise_mapped"
	codeIntelPrecisionHeuristic     = "heuristic"

	defaultCodeIntelRefLimit = 100
	maxCodeIntelRefLimit     = 200
	maxCodeIntelFileBytes    = 2 << 20 // 2 MiB per source file read for diff-mapping/fallback/preview
	maxCodeIntelPreviewLen   = 180
	maxCodeIntelPreviewFiles = 40
)

// CodeIntelService implements gitslice.core.v1.CodeIntelService with 3-tier
// resolution: exact SCIP (Tier 2), ancestor SCIP diff-mapping (Tier 3), and
// zero-config import/scope-aware fallback (Tier 1).
type CodeIntelService struct {
	Auth        storage.AuthStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Changesets  storage.ChangesetStore
	CodeIntel   storage.CodeIntelStore
	ObjectStore ObjectStore
	Derived     *derived.Manager

	shardsOnce sync.Once
	shardStore *codeintel.ShardStore
}

func (s *CodeIntelService) shards() *codeintel.ShardStore {
	s.shardsOnce.Do(func() {
		if s.ObjectStore != nil {
			s.shardStore = codeintel.NewShardStore(s.ObjectStore)
		}
	})
	return s.shardStore
}

func (s *CodeIntelService) UploadCodeIntelIndex(ctx context.Context, req *corev1.UploadCodeIntelIndexRequest) (*corev1.CodeIntelIndex, error) {
	if s.CodeIntel == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionWrite)
	if err != nil {
		return nil, err
	}

	commitID := strings.TrimSpace(req.GetCommitId())
	if commitID == "" && s.Repository != nil {
		targetRef, rerr := resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				commitID = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}
	return s.ingestSCIPIndex(ctx, slice, commitID, req.GetPathPrefix(), req.GetIndexerName(), req.GetIndexerVersion(), req.GetScipData(), subjectID, func(canonicalPath string) bool {
		return ensureRepositoryPathInSlice(slice, canonicalPath) == nil
	})
}

func (s *CodeIntelService) ingestSCIPIndex(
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

	parsed, err := codeintel.ParseSCIP(scipData)
	if err != nil {
		if errors.Is(err, codeintel.ErrPayloadTooLarge) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	indexID, err := objectid.RandomID("ci")
	if err != nil {
		return nil, status.Errorf(codes.Internal, "generate codeintel index id: %v", err)
	}
	rootKey := codeintel.RootObjectKey(slice.GetId(), indexID)
	var included []string
	if slice.GetDefinition() != nil {
		included = slice.GetDefinition().GetIncludedPaths()
	}
	if allowPath == nil {
		allowPath = func(canonicalPath string) bool {
			return ensureRepositoryPathInSlice(slice, canonicalPath) == nil
		}
	}

	compiled, err := s.shards().CompileAndStore(ctx, rootKey, parsed, codeintel.CompileOptions{
		SliceIncludedPaths: included,
		PathPrefix:         pathPrefix,
		IndexerName:        indexerName,
		IndexerVersion:     indexerVersion,
		AllowPath:          allowPath,
	})
	if err != nil {
		return nil, grpcError(err)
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
		return nil, grpcError(err)
	}
	s.resolveIndexUsernames(ctx, rec.Index)
	return rec.Index, nil
}

func (s *CodeIntelService) ListCodeIntelIndexes(ctx context.Context, req *corev1.ListCodeIntelIndexesRequest) (*corev1.ListCodeIntelIndexesResponse, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence is not enabled on this server")
	}
	subjectID := optionalSubject(ctx)
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	recs, err := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), req.GetCommitId(), int(req.GetLimit()))
	if err != nil {
		return nil, grpcError(err)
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

func (s *CodeIntelService) DeleteCodeIntelIndex(ctx context.Context, req *corev1.DeleteCodeIntelIndexRequest) (*corev1.Empty, error) {
	if s.CodeIntel == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence is not enabled on this server")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(req.GetId())
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	rec, err := s.CodeIntel.GetCodeIntelIndex(ctx, id)
	if err != nil {
		return nil, grpcError(err)
	}
	if _, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rec.Index.GetSlice(), authz.ActionWrite); err != nil {
		return nil, err
	}
	if err := s.CodeIntel.DeleteCodeIntelIndex(ctx, rec.Index.GetId()); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}

type resolvedCodeIntelTarget struct {
	slice         *corev1.Slice
	canonicalPath string
	commitID      string
	rootTreeID    string
	isDraft       bool

	// Best matching SCIP index (nil if none uploaded for slice).
	scipRecord *storage.CodeIntelIndexRecord
	exactSCIP  bool
}

func (s *CodeIntelService) resolveTarget(
	ctx context.Context,
	sliceRef *corev1.SliceRef,
	commitID, rawPath, changesetID, patchsetID, rootTreeID string,
) (*resolvedCodeIntelTarget, error) {
	subjectID := optionalSubject(ctx)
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
			return nil, grpcError(gerr)
		}
		if sliceRef == nil {
			sliceRef = cs.GetAuthoringSlice()
		}
		slice, err = resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, authz.ActionRead)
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
		slice, err = resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, authz.ActionRead)
		if err != nil {
			return nil, err
		}
	}

	if err := ensureRepositoryPathInSlice(slice, canonicalPath); err != nil {
		return nil, err
	}

	if effCommit == "" && s.Repository != nil {
		targetRef, rerr := resolveSliceTargetRef(ctx, s.Auth, slice, "")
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

	if effRootTree == "" && effCommit != "" && s.Repository != nil {
		if rt, rerr := s.Repository.RootTreeForCommit(ctx, effCommit); rerr == nil {
			effRootTree = rt
		}
	}

	tgt := &resolvedCodeIntelTarget{
		slice:         slice,
		canonicalPath: canonicalPath,
		commitID:      effCommit,
		rootTreeID:    effRootTree,
		isDraft:       isDraft,
	}

	// Locate Tier-2 exact SCIP index or Tier-3 nearest indexed ancestor.
	if s.CodeIntel != nil && s.ObjectStore != nil {
		if !isDraft && effCommit != "" {
			if exact, lerr := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), effCommit, 1); lerr == nil && len(exact) > 0 {
				tgt.scipRecord = exact[0]
				tgt.exactSCIP = true
				return tgt, nil
			}
		}
		if recent, lerr := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), "", 50); lerr == nil && len(recent) > 0 {
			tgt.scipRecord = s.pickNearestAncestorIndex(ctx, effCommit, recent)
			tgt.exactSCIP = false
		}
	}
	return tgt, nil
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

func (s *CodeIntelService) pickNearestAncestorIndex(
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

func (s *CodeIntelService) GetFileCodeIntel(ctx context.Context, req *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error) {
	tgt, err := s.resolveTarget(
		ctx,
		req.GetSlice(),
		req.GetCommitId(),
		req.GetPath(),
		req.GetChangesetId(),
		req.GetPatchsetId(),
		req.GetRootTreeId(),
	)
	if err != nil {
		return nil, err
	}

	resp := &corev1.GetFileCodeIntelResponse{
		CommitId:  tgt.commitID,
		Path:      tgt.canonicalPath,
		Precision: codeIntelPrecisionHeuristic,
	}

	// Tier 2: exact SCIP match.
	if tgt.scipRecord != nil && tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			resp.Precision = codeIntelPrecisionPrecise
			resp.IndexedCommitId = tgt.scipRecord.Index.GetCommitId()
			resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
			resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
			resp.Occurrences = toProtoOccurrences(shard.Occurrences, codeIntelPrecisionPrecise)
			return resp, nil
		}
	}

	// Tier 3: ancestor SCIP diff-mapping.
	if tgt.scipRecord != nil && !tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			ancBytes, ancOK := s.readFileAtCommit(ctx, tgt.scipRecord.Index.GetCommitId(), tgt.canonicalPath)
			currBytes, currOK := s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath)
			if ancOK && currOK {
				lm := codeintel.ComputeLineMap(ancBytes, currBytes)
				mapped := codeintel.MapOccurrencesForward(shard.Occurrences, lm)
				if len(mapped) > 0 {
					resp.Precision = codeIntelPrecisionPreciseMapped
					resp.IndexedCommitId = tgt.scipRecord.Index.GetCommitId()
					resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
					resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
					resp.Occurrences = toProtoOccurrences(mapped, codeIntelPrecisionPreciseMapped)
					return resp, nil
				}
			}
		}
	}

	// Tier 1: zero-config heuristic occurrences.
	if currBytes, ok := s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath); ok {
		occs := codeintel.ExtractHeuristicOccurrences(tgt.canonicalPath, currBytes)
		resp.Occurrences = toProtoOccurrences(occs, codeIntelPrecisionHeuristic)
	}
	return resp, nil
}

func (s *CodeIntelService) ResolveSymbol(ctx context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error) {
	if req.GetLine() < 1 || req.GetCol() < 1 {
		return nil, status.Error(codes.InvalidArgument, "line and col must be >= 1")
	}
	tgt, err := s.resolveTarget(
		ctx,
		req.GetSlice(),
		req.GetCommitId(),
		req.GetPath(),
		req.GetChangesetId(),
		req.GetPatchsetId(),
		req.GetRootTreeId(),
	)
	if err != nil {
		return nil, err
	}

	refLimit := int(req.GetReferenceLimit())
	if refLimit <= 0 {
		refLimit = defaultCodeIntelRefLimit
	}
	if refLimit > maxCodeIntelRefLimit {
		refLimit = maxCodeIntelRefLimit
	}

	// Tier 2: exact SCIP resolution.
	if tgt.scipRecord != nil && tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			if occ, ok := codeintel.FindOccurrenceAt(shard, req.GetLine(), req.GetCol()); ok {
				symRec, _ := s.shards().GetSymbol(ctx, tgt.scipRecord.RootObjectKey, occ.Symbol)
				return s.buildSCIPResolveResponse(
					ctx,
					tgt,
					tgt.scipRecord,
					occ,
					symRec,
					codeIntelPrecisionPrecise,
					nil,
					refLimit,
				), nil
			}
		}
	}

	// Tier 3: ancestor SCIP diff-mapped resolution.
	if tgt.scipRecord != nil && !tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			ancBytes, ancOK := s.readFileAtCommit(ctx, tgt.scipRecord.Index.GetCommitId(), tgt.canonicalPath)
			currBytes, currOK := s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath)
			if ancOK && currOK {
				lm := codeintel.ComputeLineMap(ancBytes, currBytes)
				if ancLine, mapped := lm.MapCurrentToAncestor(req.GetLine()); mapped {
					if occ, ok := codeintel.FindOccurrenceAt(shard, ancLine, req.GetCol()); ok {
						symRec, _ := s.shards().GetSymbol(ctx, tgt.scipRecord.RootObjectKey, occ.Symbol)
						return s.buildSCIPResolveResponse(
							ctx,
							tgt,
							tgt.scipRecord,
							occ,
							symRec,
							codeIntelPrecisionPreciseMapped,
							lm,
							refLimit,
						), nil
					}
				}
			}
		}
	}

	// Tier 1: zero-config import- & scope-aware fallback.
	currBytes, ok := s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath)
	if !ok {
		return &corev1.ResolveSymbolResponse{
			Precision: codeIntelPrecisionHeuristic,
		}, nil
	}

	env := s.buildFallbackEnv(tgt)
	res := codeintel.ResolveHeuristic(
		ctx,
		tgt.canonicalPath,
		currBytes,
		req.GetLine(),
		req.GetCol(),
		req.GetSymbolHint(),
		refLimit,
		env,
	)
	if res == nil {
		return &corev1.ResolveSymbolResponse{
			Precision: codeIntelPrecisionHeuristic,
		}, nil
	}

	previewCache := make(map[string][]string)
	return &corev1.ResolveSymbolResponse{
		Precision:       codeIntelPrecisionHeuristic,
		Symbol:          res.Symbol,
		DisplayName:     res.DisplayName,
		Kind:            res.Kind,
		HoverMarkdown:   res.HoverMarkdown,
		Definitions:     s.hydrateLocations(ctx, tgt, res.Definitions, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		Implementations: s.hydrateLocations(ctx, tgt, res.Implementations, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		References:      s.hydrateLocations(ctx, tgt, res.References, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		TotalReferences: res.TotalReferences,
	}, nil
}

func (s *CodeIntelService) buildSCIPResolveResponse(
	ctx context.Context,
	tgt *resolvedCodeIntelTarget,
	idxRec *storage.CodeIntelIndexRecord,
	occ codeintel.FileOccurrence,
	symRec *codeintel.SymbolRecord,
	precision string,
	currentFileLineMap *codeintel.LineMap,
	refLimit int,
) *corev1.ResolveSymbolResponse {
	indexedCommit := idxRec.Index.GetCommitId()
	resp := &corev1.ResolveSymbolResponse{
		Precision:       precision,
		IndexedCommitId: indexedCommit,
		Symbol:          occ.Symbol,
		DisplayName:     codeintel.SCIPDisplayName("", occ.Symbol),
		Kind:            codeintel.SCIPKindName(0, occ.Symbol),
		IndexerName:     idxRec.Index.GetIndexerName(),
		IndexerVersion:  idxRec.Index.GetIndexerVersion(),
	}
	if symRec != nil {
		if symRec.DisplayName != "" {
			resp.DisplayName = symRec.DisplayName
		}
		if symRec.Kind != "" {
			resp.Kind = symRec.Kind
		}
		resp.HoverMarkdown = symRec.HoverMarkdown
		resp.TotalReferences = symRec.TotalReferences

		refs := symRec.References
		if len(refs) > refLimit {
			refs = refs[:refLimit]
		}
		previewCache := make(map[string][]string)
		locCommit := indexedCommit
		locTree := ""
		if precision == codeIntelPrecisionPrecise {
			locCommit = tgt.commitID
			locTree = tgt.rootTreeID
		}
		resp.Definitions = s.hydrateLocations(ctx, tgt, symRec.Definitions, locCommit, locTree, currentFileLineMap, previewCache)
		resp.Implementations = s.hydrateLocations(ctx, tgt, symRec.Implementations, locCommit, locTree, currentFileLineMap, previewCache)
		resp.References = s.hydrateLocations(ctx, tgt, refs, locCommit, locTree, currentFileLineMap, previewCache)
	}
	if occ.OverrideDoc != "" {
		if resp.HoverMarkdown == "" {
			resp.HoverMarkdown = occ.OverrideDoc
		} else if !strings.Contains(resp.HoverMarkdown, occ.OverrideDoc) {
			resp.HoverMarkdown = resp.HoverMarkdown + "\n\n" + occ.OverrideDoc
		}
	}
	return resp
}

func (s *CodeIntelService) hydrateLocations(
	ctx context.Context,
	tgt *resolvedCodeIntelTarget,
	locs []codeintel.SymbolLocation,
	defaultCommitID string,
	defaultRootTreeID string,
	currentFileLineMap *codeintel.LineMap,
	previewCache map[string][]string,
) []*corev1.CodeIntelLocation {
	if len(locs) == 0 {
		return nil
	}
	out := make([]*corev1.CodeIntelLocation, 0, len(locs))
	for _, loc := range locs {
		if ensureRepositoryPathInSlice(tgt.slice, loc.Path) != nil {
			continue
		}
		startLine := loc.StartLine
		endLine := loc.EndLine
		commitID := defaultCommitID
		treeID := defaultRootTreeID

		// When diff-mapping current file against an ancestor index, shift
		// locations inside the current file to current-file coordinates.
		if currentFileLineMap != nil && loc.Path == tgt.canonicalPath {
			if mappedStart, ok := currentFileLineMap.MapAncestorToCurrent(startLine); ok {
				startLine = mappedStart
				if endLine == loc.StartLine {
					endLine = mappedStart
				} else if mappedEnd, endOK := currentFileLineMap.MapAncestorToCurrent(endLine); endOK && mappedEnd >= mappedStart {
					endLine = mappedEnd
				}
				commitID = tgt.commitID
				treeID = tgt.rootTreeID
			}
		}

		preview := s.linePreview(ctx, treeID, commitID, loc.Path, startLine, previewCache)
		out = append(out, &corev1.CodeIntelLocation{
			Path:            loc.Path,
			StartLine:       startLine,
			StartCol:        loc.StartCol,
			EndLine:         endLine,
			EndCol:          loc.EndCol,
			LinePreview:     preview,
			EnclosingSymbol: loc.EnclosingSymbol,
			CommitId:        commitID,
		})
	}
	return out
}

func (s *CodeIntelService) linePreview(
	ctx context.Context,
	rootTreeID, commitID, canonicalPath string,
	line int32,
	cache map[string][]string,
) string {
	if line < 1 {
		return ""
	}
	cacheKey := rootTreeID + "|" + commitID + "|" + canonicalPath
	lines, ok := cache[cacheKey]
	if !ok {
		if len(cache) >= maxCodeIntelPreviewFiles {
			return ""
		}
		var data []byte
		var found bool
		if rootTreeID != "" {
			data, found = s.readFileAtTree(ctx, rootTreeID, canonicalPath)
		} else if commitID != "" {
			data, found = s.readFileAtCommit(ctx, commitID, canonicalPath)
		}
		if found {
			lines = strings.Split(string(data), "\n")
		}
		cache[cacheKey] = lines
	}
	if int(line) > len(lines) {
		return ""
	}
	snippet := strings.TrimSpace(strings.TrimRight(lines[line-1], "\r"))
	if len(snippet) > maxCodeIntelPreviewLen {
		snippet = snippet[:maxCodeIntelPreviewLen] + "…"
	}
	return snippet
}

func (s *CodeIntelService) buildFallbackEnv(tgt *resolvedCodeIntelTarget) codeintel.FallbackEnv {
	var included []string
	if tgt.slice != nil && tgt.slice.GetDefinition() != nil {
		included = tgt.slice.GetDefinition().GetIncludedPaths()
	}
	return codeintel.FallbackEnv{
		ReadFile: func(ctx context.Context, canonicalPath string) ([]byte, bool) {
			if ensureRepositoryPathInSlice(tgt.slice, canonicalPath) != nil {
				return nil, false
			}
			return s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, canonicalPath)
		},
		ListDirFiles: func(ctx context.Context, dirPath string) ([]string, error) {
			if s.Repository == nil || tgt.rootTreeID == "" {
				return nil, nil
			}
			entries, err := s.Repository.ListDirectoryAtTree(ctx, tgt.rootTreeID, dirPath)
			if err != nil {
				return nil, err
			}
			var files []string
			for _, e := range entries {
				if e.Kind != "file" {
					continue
				}
				fp := e.Path
				if fp == "" {
					fp = path.Join(dirPath, e.Name)
				}
				if ensureRepositoryPathInSlice(tgt.slice, fp) == nil {
					files = append(files, fp)
				}
			}
			return files, nil
		},
		QueryDeclarations: func(ctx context.Context, symbolName string, limit int) ([]codesearch.Symbol, error) {
			if s.Derived == nil || tgt.commitID == "" || len(included) == 0 {
				return nil, nil
			}
			res, err := s.Derived.QuerySymbols(ctx, derived.SymbolQueryOptions{
				CommitID:          tgt.commitID,
				PathPrefixes:      included,
				Query:             symbolName,
				MaxResults:        limit,
				MaxColdDeriveDirs: 64,
			})
			if err != nil || res == nil {
				return nil, err
			}
			return res.Symbols, nil
		},
		QueryReferences: func(ctx context.Context, symbolName string, limit int) ([]codesearch.Reference, error) {
			if s.Derived == nil || tgt.commitID == "" || len(included) == 0 {
				return nil, nil
			}
			res, err := s.Derived.FindReferences(ctx, derived.ReferenceQueryOptions{
				CommitID:          tgt.commitID,
				PathPrefixes:      included,
				Symbol:            symbolName,
				CaseSensitive:     true,
				MaxResults:        limit,
				MaxColdDeriveDirs: 64,
			})
			if err != nil || res == nil {
				return nil, err
			}
			return res.References, nil
		},
	}
}

func (s *CodeIntelService) readFileAtTarget(ctx context.Context, rootTreeID, commitID, canonicalPath string) ([]byte, bool) {
	if rootTreeID != "" {
		if data, ok := s.readFileAtTree(ctx, rootTreeID, canonicalPath); ok {
			return data, true
		}
	}
	if commitID != "" {
		return s.readFileAtCommit(ctx, commitID, canonicalPath)
	}
	return nil, false
}

func (s *CodeIntelService) readFileAtCommit(ctx context.Context, commitID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || commitID == "" {
		return nil, false
	}
	rt, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil || rt == "" {
		return nil, false
	}
	return s.readFileAtTree(ctx, rt, canonicalPath)
}

func (s *CodeIntelService) readFileAtTree(ctx context.Context, rootTreeID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || s.ObjectStore == nil || rootTreeID == "" {
		return nil, false
	}
	entry, err := s.Repository.GetFileAtTree(ctx, rootTreeID, canonicalPath)
	if err != nil || entry == nil || entry.ContentHash == "" {
		return nil, false
	}
	if entry.Size > maxCodeIntelFileBytes {
		return nil, false
	}
	rc, err := s.ObjectStore.Get(ctx, objectstore.BlobKey(entry.ContentHash), 0, maxCodeIntelFileBytes+1)
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxCodeIntelFileBytes+1))
	if err != nil || len(data) > maxCodeIntelFileBytes {
		return nil, false
	}
	return data, true
}

func (s *CodeIntelService) resolveIndexUsernames(ctx context.Context, indexes ...*corev1.CodeIntelIndex) {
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
	usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, uniqueNonEmptyStrings(ids...)...)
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

func toProtoOccurrences(occs []codeintel.FileOccurrence, precision string) []*corev1.CodeIntelOccurrence {
	out := make([]*corev1.CodeIntelOccurrence, 0, len(occs))
	for _, o := range occs {
		out = append(out, &corev1.CodeIntelOccurrence{
			StartLine:    o.StartLine,
			StartCol:     o.StartCol,
			EndLine:      o.EndLine,
			EndCol:       o.EndCol,
			Symbol:       o.Symbol,
			IsDefinition: o.IsDefinition(),
			Precision:    precision,
			SymbolRoles:  o.SymbolRoles,
		})
	}
	return out
}
