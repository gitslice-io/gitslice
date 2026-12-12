package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxCASFileBytes = 16 * 1024 * 1024 // 16 MiB

func cleanCASRepoPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must start with '/'")
	}
	cleaned := path.Clean(p)
	if cleaned == "/" || cleaned == "." || !strings.HasPrefix(cleaned, "/") || strings.Contains(p, "..") {
		return "", fmt.Errorf("invalid path %q", raw)
	}
	return cleaned, nil
}

// CompareAndSwapFile atomically commits a single-file update when the file's
// current blob_id at the slice's target ref head matches expected_blob_id
// (or when expected_blob_id is empty and the file does not yet exist).
// Concurrent callers racing on the same path serialize through path_heads CAS
// so strictly one lands and losers receive FailedPrecondition.
func (s *RepositoryService) CompareAndSwapFile(ctx context.Context, req *corev1.CompareAndSwapFileRequest) (*corev1.CompareAndSwapFileResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	cleanPath, err := cleanCASRepoPath(req.GetPath())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if gitslicecfg.FirstGitslicePath([]string{cleanPath}) != "" {
		return nil, status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be modified via compare-and-swap; use a changeset")
	}
	if len(req.GetContent()) > maxCASFileBytes {
		return nil, status.Errorf(codes.InvalidArgument, "content exceeds maximum compare-and-swap size (%d bytes)", maxCASFileBytes)
	}
	modeStr := strings.TrimSpace(req.GetMode())
	var fileMode uint32 = 0o100644
	switch modeStr {
	case "", "100644":
		fileMode = 0o100644
	case "100755":
		fileMode = 0o100755
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported file mode %q (use 100644 or 100755)", modeStr)
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	if !sliceIncludesPath(slice, cleanPath) {
		return nil, status.Errorf(codes.PermissionDenied, "path %s is outside slice %s/%s", cleanPath, slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	}
	if err := enforceAPIKeyWritePaths(ctx, subjectID, cleanPath); err != nil {
		return nil, err
	}
	var pauseStore storage.AgentPauseStore
	if s.changesetsCore != nil {
		pauseStore = s.changesetsCore.AgentPause
	}
	if err := checkAgentSubmitsNotPaused(ctx, pauseStore, s.Auth, s.Slices, slice.GetRef(), slice.GetId(), subjectID); err != nil {
		return nil, err
	}
	if s.Changesets == nil || s.Blobs == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "compare-and-swap writes are not enabled on this server")
	}

	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		return nil, err
	}
	headRef, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return nil, grpcError(err)
	}
	headCommitID := headRef.GetCommitId()

	// Verify expected_blob_id against current head before creating a changeset.
	expectedBlob := strings.TrimSpace(req.GetExpectedBlobId())
	existing, gerr := s.Repository.GetFile(ctx, headCommitID, cleanPath)
	if gerr != nil && !errors.Is(gerr, storage.ErrNotFound) {
		return nil, grpcError(gerr)
	}
	op := "update"
	if expectedBlob == "" {
		op = "add"
		if existing != nil && existing.BlobID != "" {
			return nil, status.Errorf(codes.FailedPrecondition, "file %s already exists (blob_id %s); pass expected_blob_id to update", cleanPath, existing.BlobID)
		}
	} else {
		if existing == nil || existing.BlobID == "" {
			return nil, status.Errorf(codes.FailedPrecondition, "file %s does not exist (expected blob_id %s)", cleanPath, expectedBlob)
		}
		if existing.BlobID != expectedBlob {
			return nil, status.Errorf(codes.FailedPrecondition, "compare-and-swap mismatch on %s: expected blob_id %s, current is %s", cleanPath, expectedBlob, existing.BlobID)
		}
	}

	// Persist blob content and metadata.
	content := req.GetContent()
	blobID := objectid.BlobID(content)
	contentHash := objectid.RawContentHash(content)
	objKey := objectstore.BlobKey(contentHash)
	if err := s.ObjectStore.Put(ctx, objKey, bytes.NewReader(content)); err != nil {
		return nil, grpcError(err)
	}
	if err := s.Blobs.Upsert(ctx, blobID, contentHash, int64(len(content)), objKey); err != nil {
		return nil, grpcError(err)
	}
	if err := s.Blobs.AssociateSlices(ctx, slice.GetId(), []string{contentHash}); err != nil {
		return nil, grpcError(err)
	}

	edits := []*corev1.FileEdit{
		{
			Path:        cleanPath,
			Op:          op,
			BlobId:      blobID,
			ContentHash: contentHash,
			Mode:        fileMode,
		},
	}
	validation, err := s.validator.validateFileEditsReading(ctx, slice, headCommitID, "", edits, true, nil)
	if err != nil {
		return nil, err
	}

	title := strings.TrimSpace(req.GetMessage())
	if title == "" {
		title = fmt.Sprintf("cas: update %s", cleanPath)
	}
	releaseQuota, err := consumeAPIKeyChangesetQuota(ctx, s.Auth, subjectID)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	cs, err := s.Changesets.Create(storeCtx, subjectID, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		Title:          title,
		Description:    "Atomic single-file compare-and-swap commit.",
		BaseCommitId:   headCommitID,
		TargetRef:      targetRef,
	})
	if err != nil {
		releaseQuota()
		return nil, grpcError(err)
	}
	patchset, err := s.Changesets.AddPatchset(storeCtx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId:       headCommitID,
		Author:             subjectID,
		ChangedPaths:       validation.AffectedPaths,
		FileEdits:          edits,
		Coverage:           validation.Coverage,
		SubmitRequirements: validation.SubmitRequirements,
		PathBases:          validation.PathBases,
		ReadSet:            validation.ReadSet,
		WriteSet:           validation.WriteSet,
	})
	if err != nil {
		_ = s.Changesets.Abandon(context.WithoutCancel(ctx), cs.GetId())
		return nil, grpcError(err)
	}
	subRes, err := s.Changesets.SubmitChangeset(storeCtx, storage.SubmitInput{
		ChangesetID:               cs.GetId(),
		ExpectedCurrentPatchsetID: patchset.GetId(),
	})
	if err != nil {
		// Clean up the ephemeral CAS changeset on conflict or gate failure so no
		// orphaned draft changesets accumulate.
		_ = s.Changesets.Abandon(context.WithoutCancel(ctx), cs.GetId())
		if errors.Is(err, storage.ErrConflict) || isStaleBase(err) {
			return nil, status.Errorf(codes.FailedPrecondition, "compare-and-swap conflict on %s: path was modified concurrently", cleanPath)
		}
		return nil, grpcError(err)
	}
	commitID := subRes.GetCommitId()
	if commitID == "" {
		deadline := time.Now().Add(pathOperationPublishTimeout)
		for commitID == "" {
			if _, perr := s.Changesets.PublishPendingForRef(ctx, targetRef, 16); perr != nil && !errors.Is(perr, storage.ErrConflict) {
				return nil, grpcError(perr)
			}
			curCS, gerr := s.Changesets.Get(ctx, cs.GetId())
			if gerr != nil {
				return nil, grpcError(gerr)
			}
			if curCS.GetStatus() == "submitted" && curCS.GetCommitId() != "" {
				commitID = curCS.GetCommitId()
				break
			}
			if time.Now().After(deadline) {
				return nil, status.Errorf(codes.DeadlineExceeded, "compare-and-swap changeset %s has not published yet", cs.GetId())
			}
			select {
			case <-ctx.Done():
				return nil, status.FromContextError(ctx.Err()).Err()
			case <-time.After(15 * time.Millisecond):
			}
		}
	}
	return &corev1.CompareAndSwapFileResponse{
		CommitId:    commitID,
		BlobId:      blobID,
		ChangesetId: cs.GetId(),
		Path:        cleanPath,
	}, nil
}
