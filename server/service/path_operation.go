package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pathOperationPublishTimeout bounds the wait for a copy or move to publish.
// The publish is one tree edit plus path heads under the destination, so it is
// quick, but it shares the target ref's publish lock with other changesets.
const pathOperationPublishTimeout = 2 * time.Minute

// CopyPath copies a file or folder and lands it at once. The source may be in
// another slice, even another account's (including across different per-account
// target refs), when the caller can read it there.
func (s *ChangesetService) CopyPath(ctx context.Context, req *corev1.CopyPathRequest) (*corev1.PathOperationResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	slice, source, destination, err := s.pathOperationTarget(ctx, subjectID, req.GetSlice(), req.GetSourcePath(), req.GetDestinationPath())
	if err != nil {
		return nil, err
	}
	destRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		return nil, err
	}
	sourceRef := destRef
	var readable []string
	if !paths.InAnyPrefix(slice.GetDefinition().GetIncludedPaths(), source) {
		if req.GetSourceSlice() == nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s is outside slice %s/%s; name the slice it is read through (source_slice)", model.FormatDepotPath(source), slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		}
		sourceSlice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSourceSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		if !paths.InAnyPrefix(sourceSlice.GetDefinition().GetIncludedPaths(), source) {
			return nil, status.Errorf(codes.FailedPrecondition, "%s is outside slice %s/%s", model.FormatDepotPath(source), sourceSlice.GetRef().GetAccount(), sourceSlice.GetRef().GetSlice())
		}
		def := slice.GetDefinition()
		if def.GetRequiredApprovals() > 0 || def.GetRequiredHumanApprovals() > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "slice %s/%s requires review; use a changeset to copy paths from outside the slice", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
		}
		sourceRef, err = resolveSliceTargetRef(ctx, s.Auth, sourceSlice, "")
		if err != nil {
			return nil, err
		}
		readable = []string{source}
	}
	edit := &corev1.FileEdit{Op: "copy", OldPath: source, Path: destination}
	return s.landPathOperationOnRef(ctx, subjectID, slice, destRef, sourceRef, edit, readable, fmt.Sprintf("Copy %s to %s", model.FormatDepotPath(source), model.FormatDepotPath(destination)))
}

// MovePath moves a file or folder within its slice and lands it at once.
func (s *ChangesetService) MovePath(ctx context.Context, req *corev1.MovePathRequest) (*corev1.PathOperationResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	slice, source, destination, err := s.pathOperationTarget(ctx, subjectID, req.GetSlice(), req.GetSourcePath(), req.GetDestinationPath())
	if err != nil {
		return nil, err
	}
	included := slice.GetDefinition().GetIncludedPaths()
	if !paths.InAnyPrefix(included, source) {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is outside slice %s/%s; a move can't leave its slice", model.FormatDepotPath(source), slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	}
	if isIncludedPath(included, source) {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is one of the slice's included paths; change the slice definition to move it", model.FormatDepotPath(source))
	}
	if paths.Contains(source, destination) {
		return nil, status.Errorf(codes.InvalidArgument, "can't move %s into itself", model.FormatDepotPath(source))
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		return nil, err
	}
	edit := &corev1.FileEdit{Op: "rename", OldPath: source, Path: destination}
	return s.landPathOperationOnRef(ctx, subjectID, slice, targetRef, targetRef, edit, nil, fmt.Sprintf("Move %s to %s", model.FormatDepotPath(source), model.FormatDepotPath(destination)))
}

// pathOperationTarget authorizes the caller to write slice and checks the two
// paths: canonical, different, and a destination inside the slice below its
// included paths.
func (s *ChangesetService) pathOperationTarget(ctx context.Context, subjectID string, ref *corev1.SliceRef, sourcePath, destinationPath string) (*corev1.Slice, string, string, error) {
	if ref == nil {
		return nil, "", "", status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionSubmit)
	if err != nil {
		return nil, "", "", err
	}
	source, err := paths.Canonical(sourcePath)
	if err != nil {
		return nil, "", "", status.Errorf(codes.InvalidArgument, "source path: %v", err)
	}
	destination, err := paths.Canonical(destinationPath)
	if err != nil {
		return nil, "", "", status.Errorf(codes.InvalidArgument, "destination path: %v", err)
	}
	if source == destination {
		return nil, "", "", status.Error(codes.InvalidArgument, "source and destination must differ")
	}
	included := slice.GetDefinition().GetIncludedPaths()
	if !paths.InAnyPrefix(included, destination) {
		return nil, "", "", status.Errorf(codes.FailedPrecondition, "%s is outside slice %s/%s", model.FormatDepotPath(destination), slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	}
	if isIncludedPath(included, destination) {
		return nil, "", "", status.Errorf(codes.FailedPrecondition, "%s is one of the slice's included paths; choose a path inside it", model.FormatDepotPath(destination))
	}
	if gitslicecfg.TouchesGitslice(source) || gitslicecfg.TouchesGitslice(destination) {
		return nil, "", "", status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
	}
	if err := enforceAPIKeyWritePaths(ctx, subjectID, source, destination); err != nil {
		return nil, "", "", err
	}
	return slice, source, destination, nil
}

// buildCrossRefCopyEdits reads source from sourceRef's HEAD and materializes
// destination-ref FileEdits reusing the existing content-addressed blobs
// without re-uploading blob data.
func (s *ChangesetService) buildCrossRefCopyEdits(ctx context.Context, sourceRef, source, destination string) ([]*corev1.FileEdit, error) {
	srcHead, err := s.Repository.GetRef(ctx, sourceRef)
	if err != nil {
		return nil, grpcError(err)
	}
	srcCommitID := srcHead.GetCommitId()
	entry, err := s.Repository.GetEntry(ctx, srcCommitID, source)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "%s does not exist", source)
		}
		return nil, grpcError(err)
	}
	if entry.Kind != "directory" {
		blobID, err := s.resolveCopyBlobID(ctx, entry.BlobID, entry.ContentHash)
		if err != nil {
			return nil, err
		}
		return []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        destination,
			BlobId:      blobID,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
		}}, nil
	}
	srcRootTreeID, err := s.Repository.RootTreeForCommit(ctx, srcCommitID)
	if err != nil {
		return nil, grpcError(err)
	}
	edits := []*corev1.FileEdit{{Op: "mkdir", Path: destination}}
	var walkErr error
	err = s.Repository.WalkTreeAtTree(ctx, srcRootTreeID, source, "", func(e storage.TreeEntry) (bool, error) {
		if e.Path == source {
			return true, nil
		}
		if gitslicecfg.TouchesGitslice(e.Path) {
			walkErr = status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
			return false, nil
		}
		rel := strings.TrimPrefix(e.Path, source)
		if rel == "" || !strings.HasPrefix(rel, "/") {
			return true, nil
		}
		destPath := destination + rel
		if gitslicecfg.TouchesGitslice(destPath) {
			walkErr = status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
			return false, nil
		}
		if e.Kind == "directory" {
			edits = append(edits, &corev1.FileEdit{Op: "mkdir", Path: destPath})
			return true, nil
		}
		blobID, bErr := s.resolveCopyBlobID(ctx, e.BlobID, e.ContentHash)
		if bErr != nil {
			walkErr = bErr
			return false, nil
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        destPath,
			BlobId:      blobID,
			ContentHash: e.ContentHash,
			Mode:        e.Mode,
		})
		return true, nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	if err != nil {
		return nil, grpcError(err)
	}
	return edits, nil
}

func (s *ChangesetService) resolveCopyBlobID(ctx context.Context, blobID, contentHash string) (string, error) {
	if strings.TrimSpace(blobID) != "" {
		return blobID, nil
	}
	if strings.TrimSpace(contentHash) != "" && s.Blobs != nil {
		if recs, err := s.Blobs.GetByContentHash(ctx, []string{contentHash}); err == nil && len(recs) > 0 && recs[0].GetId() != "" {
			return recs[0].GetId(), nil
		}
	}
	return "", status.Error(codes.Internal, "source file is missing blob id")
}

// landPathOperation makes a changeset of the single edit on the latest commit
// and submits it without the slice's required approvals and checks, then
// waits for the commit. .gitslice paths and cross-slice edits into protected
// slices are rejected before reaching SubmitBypassingRequirements.
func (s *ChangesetService) landPathOperationOnRef(ctx context.Context, subjectID string, slice *corev1.Slice, destRef, sourceRef string, edit *corev1.FileEdit, readable []string, title string) (*corev1.PathOperationResponse, error) {
	def := slice.GetDefinition()
	if len(readable) > 0 && (def.GetRequiredApprovals() > 0 || def.GetRequiredHumanApprovals() > 0) {
		return nil, status.Errorf(codes.FailedPrecondition, "slice %s/%s requires review; use a changeset to copy paths from outside the slice", slice.GetRef().GetAccount(), slice.GetRef().GetSlice())
	}
	if gitslicecfg.TouchesGitslice(edit.GetOldPath()) || gitslicecfg.TouchesGitslice(edit.GetPath()) {
		return nil, status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
	}
	if err := enforceAPIKeyWritePaths(ctx, subjectID, edit.GetOldPath(), edit.GetPath()); err != nil {
		return nil, err
	}
	if s.Changesets == nil {
		return nil, status.Error(codes.Unimplemented, "this server can't land a copy or move directly")
	}
	if strings.TrimSpace(destRef) == "" {
		destRef = storage.DefaultTargetRef
	}
	if strings.TrimSpace(sourceRef) == "" {
		sourceRef = destRef
	}
	ref, err := s.Repository.GetRef(ctx, destRef)
	if err != nil {
		return nil, grpcError(err)
	}
	baseCommitID := ref.GetCommitId()
	var edits []*corev1.FileEdit
	if edit.Op == "copy" && sourceRef != destRef {
		edits, err = s.buildCrossRefCopyEdits(ctx, sourceRef, edit.OldPath, edit.Path)
		if err != nil {
			return nil, err
		}
	} else {
		if _, err := s.Repository.GetEntry(ctx, baseCommitID, edit.OldPath); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, status.Errorf(codes.NotFound, "%s does not exist", model.FormatDepotPath(edit.OldPath))
			}
			return nil, grpcError(err)
		}
		edits = []*corev1.FileEdit{edit}
	}
	touchedPaths, err := collectPatchsetPaths(ctx, s.Repository, baseCommitID, "", &corev1.Patchset{
		BaseCommitId: baseCommitID,
		FileEdits:    edits,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if err := enforceAPIKeyWritePaths(ctx, subjectID, touchedPaths...); err != nil {
		return nil, err
	}
	if gitslicecfg.FirstGitslicePath(touchedPaths) != "" {
		return nil, status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
	}
	if _, err := s.Repository.GetEntry(ctx, baseCommitID, edit.Path); err == nil {
		return nil, status.Errorf(codes.AlreadyExists, "%s already exists", model.FormatDepotPath(edit.Path))
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, grpcError(err)
	}
	validation, err := s.validator.validateFileEditsReading(ctx, slice, baseCommitID, "", edits, true, readable)
	if err != nil {
		return nil, err
	}
	if gitslicecfg.FirstGitslicePath(validation.AffectedPaths) != "" {
		return nil, status.Error(codes.FailedPrecondition, ".gitslice configuration paths cannot be copied or moved directly; use a changeset")
	}
	if err := s.ensurePathOperationWithinProtectedSlices(ctx, slice, edit, readable, validation.Coverage); err != nil {
		return nil, err
	}
	if err := s.requirePathOwnersForDirectOperation(ctx, baseCommitID, subjectID, touchedPaths); err != nil {
		return nil, err
	}
	if len(readable) > 0 {
		if folderRequired, err := s.folderRequiredChecksForPaths(ctx, slice.GetRef().GetAccount(), baseCommitID, touchedPaths); err == nil && len(folderRequired) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "destination folder requires checks (%s); use a changeset to copy paths from outside the slice", strings.Join(folderRequired, ", "))
		}
	}
	releaseQuota, err := consumeAPIKeyChangesetQuota(ctx, s.Auth, subjectID)
	if err != nil {
		return nil, err
	}
	cs, err := s.Changesets.Create(ctx, subjectID, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		TargetRef:      destRef,
		BaseCommitId:   baseCommitID,
		Title:          title,
	})
	if err != nil {
		releaseQuota()
		return nil, grpcError(err)
	}
	patchset, err := s.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId:       baseCommitID,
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
		s.abandonPathOperation(ctx, cs.Id)
		return nil, grpcError(err)
	}
	if _, err := s.Changesets.SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: patchset.Id,
		BypassRequirements:        true,
	}); err != nil {
		s.abandonPathOperation(ctx, cs.Id)
		if errors.Is(err, storage.ErrConflict) {
			return nil, status.Errorf(codes.Aborted, "%v; try again", err)
		}
		return nil, grpcError(err)
	}
	cs.CurrentPatchsetId = patchset.Id
	s.emitChangesetSubmitted(ctx, cs, subjectID)
	commitID, err := s.waitForPathOperationPublished(ctx, cs.Id, destRef)
	if err != nil {
		return nil, err
	}
	landed, err := s.Changesets.Get(ctx, cs.Id)
	if err != nil {
		return nil, grpcError(err)
	}
	storage.PopulateChangesetHandles(landed)
	if err := s.resolveAuthors(ctx, landed); err != nil {
		return nil, grpcError(err)
	}
	captureAnalytics(ctx, s.Analytics, analytics.EventPatchsetPushed, map[string]any{
		analytics.PropChangesetID: cs.Id,
		analytics.PropPatchsetID:  patchset.Id,
	})
	return &corev1.PathOperationResponse{Changeset: landed, CommitId: commitID}, nil
}

// abandonPathOperation drops the changeset of a copy or move that could not
// land, so it does not linger as a draft. Its error is ignored: at worst a
// draft is left that the author can abandon.
func (s *ChangesetService) abandonPathOperation(ctx context.Context, changesetID string) {
	_ = s.Changesets.Abandon(context.WithoutCancel(ctx), changesetID)
}

func (s *ChangesetService) waitForPathOperationPublished(ctx context.Context, changesetID, targetRef string) (string, error) {
	deadline := time.Now().Add(pathOperationPublishTimeout)
	for {
		cs, err := s.Changesets.Get(ctx, changesetID)
		if err != nil {
			return "", grpcError(err)
		}
		if cs.Status == "submitted" && cs.CommitId != "" {
			return cs.CommitId, nil
		}
		if _, err := s.Changesets.PublishPendingForRef(ctx, targetRef, 16); err != nil && !errors.Is(err, storage.ErrConflict) {
			return "", grpcError(err)
		}
		if time.Now().After(deadline) {
			return "", status.Errorf(codes.DeadlineExceeded, "changeset %s was submitted but has not published yet; it will land shortly", changesetID)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// isIncludedPath reports whether p is exactly one of the slice's included
// paths: the slice definition owns those folders, not its edits.
func isIncludedPath(included []string, p string) bool {
	for _, prefix := range included {
		if canonical, err := paths.CanonicalPrefix(prefix); err == nil && canonical == p {
			return true
		}
	}
	return false
}

// ensurePathOperationWithinProtectedSlices rejects a copy or move that crosses
// the boundary of any slice covering the affected paths when that slice has
// required approvals or required checks. Intra-slice copies and moves of
// already-reviewed files inside the same protected slice are permitted.
func (s *ChangesetService) ensurePathOperationWithinProtectedSlices(ctx context.Context, authoringSlice *corev1.Slice, edit *corev1.FileEdit, readable []string, coverage []*corev1.PathCoverage) error {
	if s.Slices == nil {
		return nil
	}
	seen := map[string]bool{}
	if authoringSlice != nil && len(readable) == 0 {
		seen[authoringSlice.GetId()] = true
	}
	for _, cov := range coverage {
		for _, id := range cov.GetCoveringSliceIds() {
			if seen[id] {
				continue
			}
			seen[id] = true
			other, err := s.Slices.Get(ctx, id)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return grpcError(err)
			}
			if other.GetArchived() {
				continue
			}
			def := other.GetDefinition()
			if def.GetRequiredApprovals() <= 0 && def.GetRequiredHumanApprovals() <= 0 {
				continue
			}
			inc := def.GetIncludedPaths()
			if !paths.InAnyPrefix(inc, edit.GetOldPath()) || !paths.InAnyPrefix(inc, edit.GetPath()) {
				return status.Errorf(codes.FailedPrecondition, "slice %s/%s requires review or checks; use a changeset to copy or move paths across its boundary", other.GetRef().GetAccount(), other.GetRef().GetSlice())
			}
		}
	}
	return nil
}
