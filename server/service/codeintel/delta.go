package codeintel

import (
	"context"
	"errors"
	"io/fs"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LatestSCIPIndex returns the newest packed v2 SCIP index on slice matching
// indexerName (when non-empty), normalized pathPrefix, and allowPath
// containment. Returns (nil, nil) when no matching base index exists yet.
func (s *Service) LatestSCIPIndex(
	ctx context.Context,
	slice *corev1.Slice,
	indexerName, pathPrefix string,
	allowPath func(canonicalPath string) bool,
) (*LatestIndexInfo, error) {
	if s == nil || s.CodeIntel == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	if slice == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	if allowPath == nil {
		allowPath = func(canonicalPath string) bool {
			return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
		}
	}

	recs, err := s.CodeIntel.ListCodeIntelIndexes(ctx, slice.GetId(), "", recentIndexListLimit)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	rec, manifest := s.pickMatchingPackedIndex(ctx, recs, indexerName, pathPrefix, allowPath)
	if rec == nil || rec.Index == nil {
		return nil, nil
	}
	s.resolveIndexUsernames(ctx, rec.Index)
	prefix := ""
	if manifest != nil {
		prefix = internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix)
	}
	return &LatestIndexInfo{
		Index:      rec.Index,
		PathPrefix: prefix,
	}, nil
}

// IngestSCIPDelta compiles and stores an incremental SCIP delta (changed/added
// files and/or deleted paths) on top of an existing packed SCIP index on the
// same slice, publishing a new self-contained index at commitID.
func (s *Service) IngestSCIPDelta(
	ctx context.Context,
	slice *corev1.Slice,
	commitID, pathPrefix, indexerName, indexerVersion string,
	scipData []byte,
	delta DeltaIngestOptions,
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

	baseIndexID := strings.TrimSpace(delta.BaseIndexID)
	baseCommitID := strings.TrimSpace(delta.BaseCommitID)
	if baseIndexID == "" && baseCommitID == "" {
		if len(delta.DeletedPaths) > 0 {
			return nil, status.Error(codes.InvalidArgument, "base_index_id or base_commit_id is required when delete_path is set")
		}
		return s.IngestSCIPIndex(ctx, slice, commitID, pathPrefix, indexerName, indexerVersion, scipData, uploadedBySubjectID, allowPath)
	}
	if len(scipData) == 0 && len(delta.DeletedPaths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "scip_data or delete_path is required")
	}

	if allowPath == nil {
		allowPath = func(canonicalPath string) bool {
			return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
		}
	}

	wantIndexer := strings.TrimSpace(indexerName)
	if wantIndexer == "" && len(scipData) > 0 && (baseIndexID == "" || strings.EqualFold(baseIndexID, "latest")) {
		meta, err := internalcodeintel.PeekSCIPMetadata(scipData)
		if err != nil {
			return nil, mapCodeIntelCompileError(err)
		}
		wantIndexer = strings.TrimSpace(meta.ToolName)
	}

	baseRec, err := s.resolveBaseIndex(ctx, slice.GetId(), baseIndexID, baseCommitID, wantIndexer, pathPrefix, allowPath)
	if err != nil {
		return nil, err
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

	compiled, err := s.shards().CompileAndStoreSCIPDelta(ctx, rootKey, baseRec.RootObjectKey, scipData, internalcodeintel.DeltaCompileOptions{
		CompileOptions: internalcodeintel.CompileOptions{
			SliceIncludedPaths: included,
			PathPrefix:         pathPrefix,
			IndexerName:        indexerName,
			IndexerVersion:     indexerVersion,
			AllowPath:          allowPath,
		},
		DeletedPaths: delta.DeletedPaths,
	})
	if err != nil {
		return nil, mapCodeIntelCompileError(err)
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
	s.pruneSupersededIndexes(ctx, slice.GetId(), compiled.IndexerName, compiled.PathPrefix)
	s.invalidateSliceIndexesCache(slice.GetId())
	if slice.GetRef() != nil {
		s.invalidateAccountSlicesCache(slice.GetRef().GetAccount())
	}
	s.resolveIndexUsernames(ctx, rec.Index)
	return rec.Index, nil
}

func (s *Service) resolveBaseIndex(
	ctx context.Context,
	sliceID, baseIndexID, baseCommitID, indexerName, pathPrefix string,
	allowPath func(canonicalPath string) bool,
) (*storage.CodeIntelIndexRecord, error) {
	if baseIndexID != "" && !strings.EqualFold(baseIndexID, "latest") {
		rec, err := s.CodeIntel.GetCodeIntelIndex(ctx, baseIndexID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, status.Error(codes.NotFound, "base codeintel index not found in slice")
			}
			return nil, svckit.GRPCError(err)
		}
		if rec == nil || rec.Index == nil || rec.SliceID != sliceID || strings.TrimSpace(rec.RootObjectKey) == "" {
			// Return NotFound (not PermissionDenied) so callers cannot probe
			// index IDs belonging to other slices.
			return nil, status.Error(codes.NotFound, "base codeintel index not found in slice")
		}
		return rec, nil
	}

	recs, err := s.CodeIntel.ListCodeIntelIndexes(ctx, sliceID, baseCommitID, recentIndexListLimit)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	rec, _ := s.pickMatchingPackedIndex(ctx, recs, indexerName, pathPrefix, allowPath)
	if rec == nil {
		return nil, status.Error(codes.NotFound, "no matching base codeintel index found; upload a full SCIP index first")
	}
	return rec, nil
}

func (s *Service) pickMatchingPackedIndex(
	ctx context.Context,
	recs []*storage.CodeIntelIndexRecord,
	indexerName, pathPrefix string,
	allowPath func(canonicalPath string) bool,
) (*storage.CodeIntelIndexRecord, *internalcodeintel.Manifest) {
	wantIndexer := strings.ToLower(strings.TrimSpace(indexerName))
	wantPrefix := internalcodeintel.NormalizeManifestPathPrefix(pathPrefix)
	for _, rec := range recs {
		if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
			continue
		}
		if wantIndexer != "" && strings.ToLower(strings.TrimSpace(rec.Index.GetIndexerName())) != wantIndexer {
			continue
		}
		manifest, err := s.shards().GetManifest(ctx, rec.RootObjectKey)
		if err != nil || manifest == nil || !manifest.IsPacked() {
			continue
		}
		if internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix) != wantPrefix {
			continue
		}
		if !manifestWithinAllowPath(manifest, allowPath) {
			continue
		}
		return rec, manifest
	}
	return nil, nil
}

func manifestWithinAllowPath(manifest *internalcodeintel.Manifest, allowPath func(canonicalPath string) bool) bool {
	if manifest == nil || allowPath == nil {
		return true
	}
	for p, entry := range manifest.FileOffsets {
		if entry.Length <= 0 {
			continue
		}
		if !allowPath(p) {
			return false
		}
	}
	return true
}

func mapCodeIntelCompileError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, internalcodeintel.ErrPayloadTooLarge):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, internalcodeintel.ErrInvalidSCIP), errors.Is(err, internalcodeintel.ErrBaseIndexMismatch):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, internalcodeintel.ErrBaseIndexUnsupported):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, internalcodeintel.ErrBaseIndexForbidden):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return status.Error(codes.NotFound, "base codeintel index payload not found")
	default:
		return svckit.GRPCError(err)
	}
}
