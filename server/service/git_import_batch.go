package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/gitimport"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxImportBatchCommits = 1000
	maxImportBatchEdits   = 250000
	maxImportSourceLength = 1024
)

func (s *RepositoryService) BeginGitImport(ctx context.Context, req *corev1.BeginGitImportRequest) (*corev1.BeginGitImportResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireNoAPIKeyWriteLeaseForGitImport(ctx, subjectID); err != nil {
		return nil, err
	}
	if req.AuthoringSlice == nil {
		return nil, status.Error(codes.InvalidArgument, "authoring slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.AuthoringSlice, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	mountPath, err := paths.Canonical(req.MountPath)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !paths.InAnyPrefix(slice.Definition.IncludedPaths, mountPath) {
		return nil, status.Errorf(codes.FailedPrecondition, "mount path %s is outside slice %s/%s", mountPath, slice.Ref.Account, slice.Ref.Slice)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "shallow"
	}
	if mode != "shallow" && mode != "deep" {
		return nil, status.Error(codes.InvalidArgument, "import mode must be shallow or deep")
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, req.TargetRef)
	if err != nil {
		return nil, err
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		return nil, status.Error(codes.InvalidArgument, "import source is required")
	}
	if len(source) > maxImportSourceLength {
		return nil, status.Errorf(codes.InvalidArgument, "import source exceeds %d characters", maxImportSourceLength)
	}
	normSource := storage.NormalizeGitImportSource(source)
	if normSource == "" {
		normSource = source
	}

	// Inspect pre-existing import state BEFORE creating/updating any git_imports
	// row so provenance reflects what was already on the mount.
	existingInfo, err := s.inspectGitImportMount(ctx, targetRef, mountPath)
	if err != nil {
		return nil, grpcError(err)
	}

	res := &corev1.BeginGitImportResponse{
		TargetRef:              targetRef,
		MountPath:              mountPath,
		ExistingSource:         existingInfo.source,
		LastGitCommitId:        existingInfo.lastGitCommitID,
		ExistingAuthoringSlice: existingInfo.authoringSlice,
		ExistingMode:           existingInfo.mode,
	}
	if req.Resume {
		resumed, err := s.prepareResumedGitImport(ctx, subjectID, normSource, mountPath, slice, targetRef, mode, int(req.TotalCommits), existingInfo)
		if err != nil {
			return nil, grpcError(err)
		}
		res.ImportId = resumed.importID
		res.CompletedCommits = resumed.completedCommits
		res.FinalCommitId = resumed.finalCommitID
		if res.LastGitCommitId == "" && resumed.lastGitCommitID != "" {
			res.LastGitCommitId = resumed.lastGitCommitID
		}
	}

	ref, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return nil, grpcError(err)
	}
	files, err := s.Repository.ListFiles(ctx, ref.CommitId, mountPath)
	if err != nil {
		return nil, grpcError(err)
	}
	res.HasExistingFiles = len(files) > 0
	res.ExistingMountFileCount = int32(len(files))
	res.MountedFiles = make([]*corev1.TreeEntry, 0, len(files))
	for _, file := range files {
		res.MountedFiles = append(res.MountedFiles, &corev1.TreeEntry{
			Path:        file.Path,
			Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
			BlobId:      file.BlobID,
			ContentHash: file.ContentHash,
			Mode:        file.Mode,
			Size:        file.Size,
		})
	}
	return res, nil
}

func (s *RepositoryService) ImportGitCommitBatch(ctx context.Context, req *corev1.ImportGitCommitBatchRequest) (*corev1.ImportGitCommitBatchResponse, error) {
	s.lastBulkImportUnixNano.Store(time.Now().UnixNano())
	defer func() {
		s.lastBulkImportUnixNano.Store(time.Now().UnixNano())
	}()
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireNoAPIKeyWriteLeaseForGitImport(ctx, subjectID); err != nil {
		return nil, err
	}
	if req.AuthoringSlice == nil {
		return nil, status.Error(codes.InvalidArgument, "authoring slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.AuthoringSlice, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	if slice.Archived {
		return nil, status.Error(codes.FailedPrecondition, "slice is archived")
	}
	if slice.Definition != nil {
		if slice.Definition.RequiredApprovals > 0 || slice.Definition.RequiredHumanApprovals > 0 {
			return nil, status.Error(codes.FailedPrecondition, "slice requires approvals; direct batched import cannot bypass slice submit requirements")
		}
	}
	mountPath, err := paths.Canonical(req.MountPath)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !paths.InAnyPrefix(slice.Definition.IncludedPaths, mountPath) {
		return nil, status.Errorf(codes.FailedPrecondition, "mount path %s is outside slice %s/%s", mountPath, slice.Ref.Account, slice.Ref.Slice)
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, req.TargetRef)
	if err != nil {
		return nil, err
	}
	if len(req.Commits) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one commit is required")
	}
	if len(req.Commits) > maxImportBatchCommits {
		return nil, status.Errorf(codes.InvalidArgument, "batch has %d commits, exceeds %d commit limit", len(req.Commits), maxImportBatchCommits)
	}

	// Idempotent retry: skip commits already recorded for this import session.
	existingByGitID := map[string]storage.GitImportedCommitRecord{}
	if req.ImportId != "" {
		if err := s.requireOwnedGitImport(ctx, req.ImportId, slice.Id, mountPath, targetRef); err != nil {
			return nil, err
		}
		var rows []storage.GitImportedCommitRecord
		var err error
		if targeted, ok := s.Repository.(interface {
			ListGitImportCommitsByGitIDs(context.Context, string, []string) ([]storage.GitImportedCommitRecord, error)
		}); ok {
			gitIDs := make([]string, 0, len(req.Commits))
			for _, commit := range req.Commits {
				if commit != nil && strings.TrimSpace(commit.GitCommitId) != "" {
					gitIDs = append(gitIDs, commit.GitCommitId)
				}
			}
			rows, err = targeted.ListGitImportCommitsByGitIDs(ctx, req.ImportId, gitIDs)
		} else {
			rows, err = s.Repository.ListGitImportCommits(ctx, req.ImportId)
		}
		if err != nil {
			return nil, grpcError(err)
		}
		for _, row := range rows {
			existingByGitID[row.GitCommitID] = row
		}
	}

	var totalEdits int
	var allNormalizedEdits []*corev1.FileEdit
	allChangedSet := map[string]struct{}{}
	pendingInputs := make([]*corev1.ImportGitCommitInput, 0, len(req.Commits))
	alreadyDone := make([]*corev1.ImportedGitCommit, 0)
	for _, commit := range req.Commits {
		if commit == nil || strings.TrimSpace(commit.GitCommitId) == "" {
			return nil, status.Error(codes.InvalidArgument, "each commit requires git_commit_id")
		}
		if existing, ok := existingByGitID[commit.GitCommitId]; ok {
			alreadyDone = append(alreadyDone, &corev1.ImportedGitCommit{
				GitCommitId:    existing.GitCommitID,
				NativeCommitId: existing.NativeCommitID,
				Message:        existing.Message,
			})
			continue
		}
		totalEdits += len(commit.Edits)
		if totalEdits > maxImportBatchEdits {
			return nil, status.Errorf(codes.InvalidArgument, "batch exceeds %d total edits", maxImportBatchEdits)
		}
		pendingInputs = append(pendingInputs, commit)
	}
	if len(pendingInputs) == 0 {
		res := &corev1.ImportGitCommitBatchResponse{Commits: alreadyDone}
		if len(alreadyDone) > 0 {
			res.FinalCommitId = alreadyDone[len(alreadyDone)-1].NativeCommitId
		}
		return res, nil
	}

	specs := make([]storage.GitImportCommitSpec, 0, len(pendingInputs))
	for _, commit := range pendingInputs {
		normalized := make([]*corev1.FileEdit, len(commit.Edits))
		changedSet := make(map[string]struct{}, len(commit.Edits))
		for i, edit := range commit.Edits {
			n, err := normalizeEdit(edit, true)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			for _, p := range editPaths(n) {
				if !paths.InAnyPrefix([]string{mountPath}, p) {
					return nil, status.Errorf(codes.FailedPrecondition, "path %s is outside mount path %s", p, mountPath)
				}
				if !paths.InAnyPrefix(slice.Definition.IncludedPaths, p) {
					return nil, status.Errorf(codes.FailedPrecondition, "path %s is outside slice %s/%s", p, slice.Ref.Account, slice.Ref.Slice)
				}
				changedSet[p] = struct{}{}
				allChangedSet[p] = struct{}{}
			}
			normalized[i] = n
			allNormalizedEdits = append(allNormalizedEdits, n)
		}
		changedPaths := make([]string, 0, len(changedSet))
		for p := range changedSet {
			changedPaths = append(changedPaths, p)
		}
		sort.Strings(changedPaths)
		title := strings.TrimSpace(commit.Message)
		if title == "" {
			title = "Import git commit " + gitimport.ShortCommit(commit.GitCommitId)
		}
		specs = append(specs, storage.GitImportCommitSpec{
			GitCommitID:  commit.GitCommitId,
			Position:     int(commit.Position),
			Title:        title,
			Description:  commit.Description,
			FullMessage:  commit.FullMessage,
			AuthorName:   commit.AuthorName,
			AuthorEmail:  commit.AuthorEmail,
			AuthoredAt:   commit.AuthoredAt,
			ChangedPaths: changedPaths,
			FileEdits:    normalized,
		})
	}

	if err := requireEditBlobsAccessible(ctx, s.Blobs, slice, allNormalizedEdits); err != nil {
		return nil, err
	}
	if err := s.validator.hydrateBlobsMetadata(ctx, allNormalizedEdits); err != nil {
		return nil, err
	}

	// Enforce .gitslice/ admin approval, slice manifest validation & human-admin
	// escalation gates, folder required checks, and .gitslice/owners.yaml
	// path-owner approval across every path touched by this batch, matching
	// direct submit.
	allChangedPaths := make([]string, 0, len(allChangedSet))
	for p := range allChangedSet {
		allChangedPaths = append(allChangedPaths, p)
	}
	sort.Strings(allChangedPaths)
	if len(allChangedPaths) > 0 {
		ref, err := s.Repository.GetRef(ctx, targetRef)
		if err != nil {
			return nil, grpcError(err)
		}
		if err := s.requireImportBatchApprovals(ctx, subjectID, slice, ref.CommitId, allChangedPaths, allNormalizedEdits); err != nil {
			return nil, err
		}
	}

	published, err := s.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  req.ImportId,
		SubjectID: subjectID,
		SliceID:   slice.Id,
		TargetRef: targetRef,
		Commits:   specs,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if len(published) > 0 && s.onCommitPublished != nil {
		s.onCommitPublished(targetRef)
	}

	res := &corev1.ImportGitCommitBatchResponse{
		Commits: make([]*corev1.ImportedGitCommit, 0, len(alreadyDone)+len(published)),
	}
	res.Commits = append(res.Commits, alreadyDone...)
	for _, p := range published {
		res.Commits = append(res.Commits, &corev1.ImportedGitCommit{
			GitCommitId:    p.GitCommitID,
			NativeCommitId: p.NativeCommitID,
			Message:        p.Message,
		})
		res.FinalCommitId = p.NativeCommitID
	}
	return res, nil
}

func (s *RepositoryService) requireImportBatchApprovals(
	ctx context.Context,
	subjectID string,
	slice *corev1.Slice,
	headCommitID string,
	changedPaths []string,
	edits []*corev1.FileEdit,
) error {
	core := s.changesetsCore
	if core == nil {
		core = &changesetCore{
			Auth:        s.Auth,
			Blobs:       s.Blobs,
			Changesets:  s.Changesets,
			Repository:  s.Repository,
			Slices:      s.Slices,
			ObjectStore: s.ObjectStore,
			validator:   s.validator,
		}
	}
	rules := core.changesets()
	ps := &corev1.Patchset{
		Author:       subjectID,
		BaseCommitId: headCommitID,
		ChangedPaths: changedPaths,
		FileEdits:    edits,
	}
	if touched, err := rules.patchsetTouchedGitslicePathForSubmit(ctx, ps, headCommitID); err != nil {
		return grpcError(err)
	} else if touched != "" {
		account := slice.Ref.Account
		if segs := strings.Split(strings.TrimPrefix(strings.TrimSpace(touched), "/"), "/"); len(segs) >= 2 && segs[0] != "" {
			account = segs[0]
		}
		ownerSubjects, err := rules.accountAdminSubjects(ctx, account)
		if err != nil {
			return grpcError(err)
		}
		res := rules.evaluateOwnerRule(ctx, []string{subjectID}, nil, ownerRuleSpec{
			ownerSubjects: ownerSubjects,
			require:       1,
			selfBySubject: true,
		})
		if res.err != nil {
			return res.err
		}
		if res.count < 1 {
			return status.Errorf(codes.FailedPrecondition, ".gitslice configuration path %s requires an owner or admin of %s", touched, account)
		}
	}
	cs := &corev1.Changeset{
		Author:         subjectID,
		AuthoringSlice: slice.Ref,
		Patchsets:      []*corev1.Patchset{ps},
	}
	if err := rules.validateAndAuthorizeSliceManifests(ctx, cs, headCommitID); err != nil {
		return grpcError(err)
	}
	if folderRequired, err := rules.folderRequiredChecksForPaths(ctx, slice.Ref.Account, headCommitID, changedPaths); err != nil {
		return grpcError(err)
	} else if len(folderRequired) > 0 {
		return status.Errorf(codes.FailedPrecondition, "target paths require checks (%s); direct batch import cannot bypass required checks", strings.Join(folderRequired, ", "))
	}
	return rules.requirePathOwnersForDirectOperation(ctx, headCommitID, subjectID, changedPaths)
}

func (s *RepositoryService) requireOwnedGitImport(ctx context.Context, importID, _ string, mountPath, targetRef string) error {
	rec, err := s.Repository.GetGitImportByID(ctx, importID)
	if err != nil {
		return grpcError(err)
	}
	if rec.MountPath != mountPath || rec.TargetRef != targetRef {
		return status.Error(codes.PermissionDenied, "import_id does not belong to the requested mount path and target ref")
	}
	return nil
}

// GetGitImportStatus returns read-only Git import status and provenance for a
// slice or mount path without creating or mutating any git_imports records.
func (s *RepositoryService) GetGitImportStatus(ctx context.Context, req *corev1.GetGitImportStatusRequest) (*corev1.GetGitImportStatusResponse, error) {
	subjectID := optionalSubject(ctx)
	rawMount := strings.TrimSpace(req.GetMountPath())
	if rawMount == "" && req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "mount_path or slice is required")
	}

	var mountPath string
	var targetRef string
	if req.GetSlice() != nil {
		if req.Slice.GetAccount() == "" || req.Slice.GetSlice() == "" {
			return nil, status.Error(codes.InvalidArgument, "slice ref is required")
		}
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.Slice, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		targetRef, err = resolveSliceTargetRef(ctx, s.Auth, slice, req.GetTargetRef())
		if err != nil {
			return nil, err
		}
		if rawMount != "" {
			mountPath, err = paths.Canonical(rawMount)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			if err := ensureRepositoryPathInSlice(slice, mountPath); err != nil {
				return nil, err
			}
		} else {
			included := slice.GetDefinition().GetIncludedPaths()
			if len(included) != 1 {
				return &corev1.GetGitImportStatusResponse{
					Found:     false,
					TargetRef: targetRef,
				}, nil
			}
			mountPath, err = paths.Canonical(included[0])
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
	} else {
		var err error
		mountPath, err = paths.Canonical(rawMount)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		account := accountSlugForRepositoryPath(mountPath)
		if account == "" {
			return nil, status.Error(codes.InvalidArgument, "mount_path must be under an account")
		}
		if err := s.ensureRepositoryPathRead(ctx, subjectID, mountPath); err != nil {
			return nil, err
		}
		targetRef, err = resolveAccountTargetRef(ctx, s.Auth, account, req.GetTargetRef())
		if err != nil {
			return nil, err
		}
	}

	hasFiles, err := s.mountHasExistingFiles(ctx, targetRef, mountPath)
	if err != nil {
		return nil, grpcError(err)
	}
	info, err := s.inspectGitImportMount(ctx, targetRef, mountPath)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.GetGitImportStatusResponse{
		Found:               info.found,
		ImportId:            info.importID,
		Source:              info.source,
		MountPath:           mountPath,
		AuthoringSlice:      info.authoringSlice,
		Mode:                info.mode,
		Status:              info.status,
		ImportedCount:       info.importedCount,
		TotalCommits:        info.totalCommits,
		LastGitCommitId:     info.lastGitCommitID,
		FinalNativeCommitId: info.finalNativeCommitID,
		HasExistingFiles:    hasFiles,
		TargetRef:           targetRef,
	}, nil
}

type gitImportMountInspection struct {
	found               bool
	importID            string
	source              string
	authoringSlice      *corev1.SliceRef
	mode                string
	status              string
	importedCount       int64
	totalCommits        int64
	lastGitCommitID     string
	finalNativeCommitID string

	rows          []storage.GitImportRecord
	latestHistory *storage.GitImportedCommitRecord
	historyImport *storage.GitImportRecord
}

func (s *RepositoryService) inspectGitImportMount(ctx context.Context, targetRef, mountPath string) (gitImportMountInspection, error) {
	rows, err := s.Repository.ListGitImportsByMount(ctx, mountPath, targetRef)
	if err != nil {
		return gitImportMountInspection{}, err
	}
	latestHist, histImp, err := s.latestGitImportFromHistory(ctx, targetRef, mountPath)
	if err != nil {
		return gitImportMountInspection{}, err
	}

	out := gitImportMountInspection{
		rows:          rows,
		latestHistory: latestHist,
		historyImport: histImp,
	}

	if len(rows) > 0 {
		primary := selectPrimaryGitImportRecord(rows)
		out.found = true
		out.importID = primary.ID
		out.source = normalizedOrRawSource(primary.Source)
		if primary.AuthoringAccount != "" && primary.AuthoringSlice != "" {
			out.authoringSlice = &corev1.SliceRef{
				Account: primary.AuthoringAccount,
				Slice:   primary.AuthoringSlice,
			}
		}
		out.mode = primary.Mode
		out.status = primary.Status
		out.importedCount = int64(primary.ImportedCount)
		out.totalCommits = int64(primary.TotalCommits)
		out.lastGitCommitID = primary.LastGitCommitID
		out.finalNativeCommitID = primary.FinalNativeCommitID

		// Check whether a more recently updated row for the same source (for
		// example, a follow mirror row that ran after the initial deep import)
		// has a newer tip SHA.
		var newestWithTip *storage.GitImportRecord
		for i := range rows {
			r := &rows[i]
			if r.LastGitCommitID == "" {
				continue
			}
			if out.source != "" && r.Source != "" && !storage.GitImportSourcesMatch(r.Source, out.source) {
				continue
			}
			if newestWithTip == nil || r.UpdatedAt.After(newestWithTip.UpdatedAt) {
				newestWithTip = r
			}
		}
		if newestWithTip != nil && newestWithTip.UpdatedAt.After(primary.UpdatedAt) {
			out.lastGitCommitID = newestWithTip.LastGitCommitID
			if newestWithTip.FinalNativeCommitID != "" {
				out.finalNativeCommitID = newestWithTip.FinalNativeCommitID
			}
		}

		// Prefer the latest commit touching mountPath when it has git_import
		// metadata compatible with the primary source (or no conflicting source).
		if latestHist != nil && latestHist.GitCommitID != "" {
			compatible := histImp == nil || strings.TrimSpace(histImp.Source) == "" ||
				out.source == "" || storage.GitImportSourcesMatch(histImp.Source, out.source)
			if compatible {
				out.lastGitCommitID = latestHist.GitCommitID
				if latestHist.NativeCommitID != "" {
					out.finalNativeCommitID = latestHist.NativeCommitID
				}
			}
		}
		return out, nil
	}

	// Fallback: no git_imports row anchored at (mountPath, targetRef), so
	// inspect the latest commit touching mountPath for git_import metadata.
	if latestHist != nil && latestHist.GitCommitID != "" {
		out.found = true
		out.importID = latestHist.ImportID
		out.lastGitCommitID = latestHist.GitCommitID
		out.finalNativeCommitID = latestHist.NativeCommitID
		out.importedCount = 1
		out.status = "completed"
		if histImp != nil {
			out.source = normalizedOrRawSource(histImp.Source)
			if histImp.AuthoringAccount != "" && histImp.AuthoringSlice != "" {
				out.authoringSlice = &corev1.SliceRef{
					Account: histImp.AuthoringAccount,
					Slice:   histImp.AuthoringSlice,
				}
			}
			out.mode = histImp.Mode
			if histImp.Status != "" {
				out.status = histImp.Status
			}
			if histImp.ImportedCount > 0 {
				out.importedCount = int64(histImp.ImportedCount)
			}
			out.totalCommits = int64(histImp.TotalCommits)
		}
	}
	return out, nil
}

func selectPrimaryGitImportRecord(rows []storage.GitImportRecord) storage.GitImportRecord {
	best := rows[0]
	for _, r := range rows[1:] {
		if gitImportPrimaryBetter(r, best) {
			best = r
		}
	}
	return best
}

func gitImportPrimaryBetter(a, b storage.GitImportRecord) bool {
	aHasProgress := a.ImportedCount > 0 || a.LastGitCommitID != ""
	bHasProgress := b.ImportedCount > 0 || b.LastGitCommitID != ""
	if aHasProgress != bHasProgress {
		return aHasProgress
	}
	aFollow := strings.EqualFold(strings.TrimSpace(a.Mode), storage.GitMirrorModeFollow)
	bFollow := strings.EqualFold(strings.TrimSpace(b.Mode), storage.GitMirrorModeFollow)
	if aFollow != bFollow {
		return !aFollow
	}
	if a.ImportedCount != b.ImportedCount {
		return a.ImportedCount > b.ImportedCount
	}
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.ID > b.ID
}

func normalizedOrRawSource(raw string) string {
	if norm := storage.NormalizeGitImportSource(raw); norm != "" {
		return norm
	}
	return strings.TrimSpace(raw)
}

func (s *RepositoryService) mountHasExistingFiles(ctx context.Context, targetRef, mountPath string) (bool, error) {
	ref, err := s.Repository.GetRef(ctx, targetRef)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ref == nil || strings.TrimSpace(ref.CommitId) == "" {
		return false, nil
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, ref.CommitId)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	foundFile := false
	err = s.Repository.WalkTreeAtTree(ctx, rootTreeID, mountPath, "", func(entry storage.TreeEntry) (bool, error) {
		if entry.Kind == "file" {
			foundFile = true
			return false, nil
		}
		return true, nil
	})
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return foundFile, nil
}

func (s *RepositoryService) latestGitImportFromHistory(ctx context.Context, targetRef, mountPath string) (*storage.GitImportedCommitRecord, *storage.GitImportRecord, error) {
	page, err := s.Repository.ListCommitPageByPathPrefixes(ctx, targetRef, []string{mountPath}, 50, "")
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if page == nil || len(page.Commits) == 0 {
		return nil, nil, nil
	}
	ids := make([]string, 0, len(page.Commits))
	for _, c := range page.Commits {
		if c != nil && c.Id != "" {
			ids = append(ids, c.Id)
		}
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	byCommit, err := s.Repository.GitImportsForCommits(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range page.Commits {
		if c == nil || c.Id == "" {
			continue
		}
		rec, ok := byCommit[c.Id]
		if !ok || strings.TrimSpace(rec.GitCommitID) == "" {
			continue
		}
		recCopy := rec
		var imp *storage.GitImportRecord
		if recCopy.ImportID != "" {
			loaded, err := s.Repository.GetGitImportByID(ctx, recCopy.ImportID)
			if err == nil {
				imp = loaded
			} else if !errors.Is(err, storage.ErrNotFound) {
				return nil, nil, err
			}
		}
		return &recCopy, imp, nil
	}
	return nil, nil, nil
}

type resumedGitImportResult struct {
	importID         string
	completedCommits []*corev1.ImportedGitCommit
	completedByGitID map[string]storage.GitImportedCommitRecord
	finalCommitID    string
	lastGitCommitID  string
}

const (
	gitImportHistoryScanPageSize = 100
	gitImportHistoryScanMaxPages = 20
)

func (s *RepositoryService) prepareResumedGitImport(
	ctx context.Context,
	subjectID, normSource, mountPath string,
	slice *corev1.Slice,
	targetRef, mode string,
	totalCommits int,
	existing gitImportMountInspection,
) (resumedGitImportResult, error) {
	var matchingRows []storage.GitImportRecord
	for _, r := range existing.rows {
		if storage.GitImportSourcesMatch(r.Source, normSource) {
			matchingRows = append(matchingRows, r)
		}
	}

	// Select an existing row for the same (mountPath, targetRef, normalized
	// source, mode) regardless of authoring_slice so resume is never fragmented
	// across slices (e.g. account/home vs account/repo) or URL formatting.
	var reuseRow *storage.GitImportRecord
	for i := range matchingRows {
		r := &matchingRows[i]
		if !strings.EqualFold(strings.TrimSpace(r.Mode), mode) {
			continue
		}
		if reuseRow == nil || gitImportResumeCandidateBetter(*r, *reuseRow, slice.Id) {
			reuseRow = r
		}
	}

	var activeRecord *storage.GitImportRecord
	var err error
	if reuseRow != nil {
		activeRecord, err = s.Repository.ResumeGitImport(ctx, reuseRow.ID, totalCommits)
	} else {
		activeRecord, err = s.Repository.GetOrCreateGitImport(ctx, subjectID, normSource, mountPath, slice.Ref, slice.Id, targetRef, mode, totalCommits)
	}
	if err != nil {
		return resumedGitImportResult{}, err
	}

	// Load completed commits from every matching git_imports row on this mount
	// (including rows from other slices or follow mirrors for the same source),
	// ordering oldest-updated first so the newest native commit wins at the end.
	orderedRows := append([]storage.GitImportRecord(nil), matchingRows...)
	sort.Slice(orderedRows, func(i, j int) bool {
		if !orderedRows[i].UpdatedAt.Equal(orderedRows[j].UpdatedAt) {
			return orderedRows[i].UpdatedAt.Before(orderedRows[j].UpdatedAt)
		}
		return orderedRows[i].ID < orderedRows[j].ID
	})

	loadedImportIDs := map[string]bool{}
	completedByGitID := map[string]storage.GitImportedCommitRecord{}
	orderedCommits := make([]storage.GitImportedCommitRecord, 0)
	addCommit := func(rec storage.GitImportedCommitRecord) {
		if strings.TrimSpace(rec.GitCommitID) == "" {
			return
		}
		if _, exists := completedByGitID[rec.GitCommitID]; exists {
			return
		}
		completedByGitID[rec.GitCommitID] = rec
		orderedCommits = append(orderedCommits, rec)
	}

	for _, r := range orderedRows {
		if loadedImportIDs[r.ID] {
			continue
		}
		loadedImportIDs[r.ID] = true
		rows, err := s.Repository.ListGitImportCommits(ctx, r.ID)
		if err != nil {
			return resumedGitImportResult{}, err
		}
		for _, row := range rows {
			addCommit(row)
		}
	}

	// Also inspect the mount's committed history so any already-imported Git
	// commits recorded on commits touching mountPath (for example via another
	// import row or follow mirror) are recognized and skipped.
	if err := s.mergeHistoryGitImportCommits(ctx, targetRef, mountPath, normSource, loadedImportIDs, completedByGitID, &orderedCommits); err != nil {
		return resumedGitImportResult{}, err
	}

	res := resumedGitImportResult{
		importID:         activeRecord.ID,
		completedCommits: make([]*corev1.ImportedGitCommit, 0, len(orderedCommits)),
		completedByGitID: completedByGitID,
	}
	for _, rec := range orderedCommits {
		res.completedCommits = append(res.completedCommits, &corev1.ImportedGitCommit{
			GitCommitId:    rec.GitCommitID,
			NativeCommitId: rec.NativeCommitID,
			Message:        rec.Message,
		})
		if rec.NativeCommitID != "" {
			res.finalCommitID = rec.NativeCommitID
		}
		if rec.GitCommitID != "" {
			res.lastGitCommitID = rec.GitCommitID
		}
	}
	if existing.latestHistory != nil {
		if matched, ok := completedByGitID[existing.latestHistory.GitCommitID]; ok {
			if matched.NativeCommitID != "" {
				res.finalCommitID = matched.NativeCommitID
			}
			res.lastGitCommitID = matched.GitCommitID
		}
	}
	return res, nil
}

func gitImportResumeCandidateBetter(a, b storage.GitImportRecord, preferredSliceID string) bool {
	if a.ImportedCount != b.ImportedCount {
		return a.ImportedCount > b.ImportedCount
	}
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	aPref := a.AuthoringSliceID == preferredSliceID
	bPref := b.AuthoringSliceID == preferredSliceID
	if aPref != bPref {
		return aPref
	}
	return a.ID > b.ID
}

func (s *RepositoryService) mergeHistoryGitImportCommits(
	ctx context.Context,
	targetRef, mountPath, normSource string,
	loadedImportIDs map[string]bool,
	completedByGitID map[string]storage.GitImportedCommitRecord,
	orderedCommits *[]storage.GitImportedCommitRecord,
) error {
	importCache := map[string]*storage.GitImportRecord{}
	var historyNewestFirst []storage.GitImportedCommitRecord
	seenInHistory := map[string]bool{}
	pageToken := ""

	for pageNum := 0; pageNum < gitImportHistoryScanMaxPages; pageNum++ {
		page, err := s.Repository.ListCommitPageByPathPrefixes(ctx, targetRef, []string{mountPath}, gitImportHistoryScanPageSize, pageToken)
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		if err != nil {
			return err
		}
		if page == nil || len(page.Commits) == 0 {
			break
		}
		ids := make([]string, 0, len(page.Commits))
		for _, c := range page.Commits {
			if c != nil && c.Id != "" {
				ids = append(ids, c.Id)
			}
		}
		byCommit, err := s.Repository.GitImportsForCommits(ctx, ids)
		if err != nil {
			return err
		}

		sawGitImport := false
		sawNewOnPage := false
		for _, c := range page.Commits {
			if c == nil || c.Id == "" {
				continue
			}
			rec, ok := byCommit[c.Id]
			if !ok || strings.TrimSpace(rec.GitCommitID) == "" {
				continue
			}
			sawGitImport = true
			if _, exists := completedByGitID[rec.GitCommitID]; exists {
				continue
			}
			// Check whether the commit's import_id belongs to a different repo.
			if rec.ImportID != "" {
				imp, cached := importCache[rec.ImportID]
				if !cached {
					loaded, err := s.Repository.GetGitImportByID(ctx, rec.ImportID)
					if err != nil && !errors.Is(err, storage.ErrNotFound) {
						return err
					}
					imp = loaded
					importCache[rec.ImportID] = imp
				}
				if imp != nil && strings.TrimSpace(imp.Source) != "" && !storage.GitImportSourcesMatch(imp.Source, normSource) {
					continue
				}
				if imp != nil && !loadedImportIDs[imp.ID] {
					loadedImportIDs[imp.ID] = true
					rows, err := s.Repository.ListGitImportCommits(ctx, imp.ID)
					if err != nil {
						return err
					}
					for _, row := range rows {
						if strings.TrimSpace(row.GitCommitID) == "" {
							continue
						}
						if _, exists := completedByGitID[row.GitCommitID]; exists {
							continue
						}
						completedByGitID[row.GitCommitID] = row
						*orderedCommits = append(*orderedCommits, row)
						sawNewOnPage = true
					}
					if _, exists := completedByGitID[rec.GitCommitID]; exists {
						continue
					}
				}
			}
			if !seenInHistory[rec.GitCommitID] {
				seenInHistory[rec.GitCommitID] = true
				historyNewestFirst = append(historyNewestFirst, rec)
				sawNewOnPage = true
			}
		}

		// Stop early once we reach history already covered by completedByGitID.
		if sawGitImport && !sawNewOnPage {
			break
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	// Append history-only commits in oldest-first order so FinalCommitId stays
	// anchored on the newest commit.
	for i := len(historyNewestFirst) - 1; i >= 0; i-- {
		rec := historyNewestFirst[i]
		if _, exists := completedByGitID[rec.GitCommitID]; exists {
			continue
		}
		completedByGitID[rec.GitCommitID] = rec
		*orderedCommits = append(*orderedCommits, rec)
	}
	return nil
}

func (s *RepositoryService) CompleteGitImport(ctx context.Context, req *corev1.CompleteGitImportRequest) (*corev1.CompleteGitImportResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.AuthoringSlice == nil {
		return nil, status.Error(codes.InvalidArgument, "authoring slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.AuthoringSlice, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	mountPath, err := paths.Canonical(req.MountPath)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !paths.InAnyPrefix(slice.Definition.IncludedPaths, mountPath) {
		return nil, status.Errorf(codes.FailedPrecondition, "mount path %s is outside slice %s/%s", mountPath, slice.Ref.Account, slice.Ref.Slice)
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, req.TargetRef)
	if err != nil {
		return nil, err
	}
	if drainer, ok := s.Changesets.(storage.DerivedIndexStore); ok {
		if err := drainer.WaitForOutboxDrain(ctx); err != nil {
			return nil, grpcError(err)
		}
	}
	if req.ImportId != "" {
		if err := s.requireOwnedGitImport(ctx, req.ImportId, slice.Id, mountPath, targetRef); err != nil {
			return nil, err
		}
	}
	if req.ImportId != "" && req.FinalCommitId != "" {
		if err := s.Repository.CompleteGitImport(ctx, req.ImportId, req.FinalCommitId); err != nil {
			return nil, grpcError(err)
		}
	}
	return &corev1.CompleteGitImportResponse{FinalCommitId: req.FinalCommitId}, nil
}
