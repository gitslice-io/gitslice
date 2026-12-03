package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/internal/gitcompat"
	"gitslice.io/gitslice/internal/gitimport"
	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/keylock"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// GitMirrorPuller ingests commits from a followed Git repository into a
// Gitslice slice via gitmirror.FollowRepo + gitimport + PublishGitImportBatch.
type GitMirrorPuller struct {
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Blobs       storage.BlobStore
	Changesets  storage.ChangesetStore
	ObjectStore ObjectStore
	CacheRoot   string
	MaxCommits  int

	workLocks keylock.Locker
}

// Pull implements gitmirror.PullFunc.
func (p *GitMirrorPuller) Pull(ctx context.Context, account, sliceSlug string, target gitmirror.Target, state gitmirror.FollowState) (*gitmirror.PullResult, error) {
	if p == nil || p.Slices == nil || p.Repository == nil || p.Blobs == nil || p.Changesets == nil || p.ObjectStore == nil {
		return nil, errors.New("follower puller is not configured")
	}
	if strings.TrimSpace(p.CacheRoot) == "" {
		return nil, errors.New("follower cache root is required")
	}

	slice, err := p.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil {
		return nil, err
	}
	subdir, err := gitcompat.MirrorSubdir(slice)
	if err != nil {
		return nil, err
	}
	if subdir == "" {
		return nil, errors.New("follow mode requires a slice with a single root folder")
	}
	mountPath, err := paths.Canonical("/" + subdir)
	if err != nil {
		return nil, err
	}

	workDir := filepath.Join(p.CacheRoot, ".followers", account, sliceSlug+".git")
	unlock := p.workLocks.Lock(workDir)
	defer unlock()

	env, redact := gitmirror.RemoteEnv(target)
	followRes, err := gitmirror.FollowRepo(ctx, gitmirror.FollowConfig{
		WorkDir:    workDir,
		Remote:     target.URL,
		Branch:     target.Branch,
		LastGitSHA: state.LastGitSHA,
		MaxCommits: p.MaxCommits,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		return nil, err
	}
	if followRes.RemoteHead == "" {
		return &gitmirror.PullResult{Subdir: subdir}, nil
	}
	if followRes.UpToDate {
		return &gitmirror.PullResult{
			Head:           followRes.RemoteHead,
			NativeCommitID: state.LastNativeCommitID,
			Subdir:         subdir,
		}, nil
	}

	var specs []storage.GitImportCommitSpec
	known := gitimport.KnownBlobs{}

	if followRes.SnapshotOnly {
		spec, curNative, noChanges, err := p.buildSnapshotCommitSpec(ctx, slice, workDir, mountPath, followRes.RemoteHead, known)
		if err != nil {
			return nil, err
		}
		if noChanges {
			return &gitmirror.PullResult{
				Head:           followRes.RemoteHead,
				NativeCommitID: curNative,
				ForceReset:     followRes.ForceReset,
				Subdir:         subdir,
			}, nil
		}
		specs = []storage.GitImportCommitSpec{spec}
	} else {
		specs, err = p.buildIncrementalCommitSpecs(ctx, slice, workDir, mountPath, state.LastGitSHA, followRes.Commits, known)
		if err != nil {
			return nil, err
		}
	}

	if len(specs) == 0 {
		ref, err := p.Repository.GetRef(ctx, storage.DefaultTargetRef)
		if err != nil {
			return nil, err
		}
		return &gitmirror.PullResult{
			Head:           followRes.RemoteHead,
			NativeCommitID: ref.GetCommitId(),
			MoreRemaining:  followRes.MoreRemaining,
			ForceReset:     followRes.ForceReset,
			Subdir:         subdir,
		}, nil
	}

	authorSubject := strings.TrimSpace(state.AuthorSubjectID)
	var importID string
	if authorSubject != "" {
		rec, err := p.Repository.GetOrCreateGitImport(
			ctx,
			authorSubject,
			target.URL,
			mountPath,
			slice.GetRef(),
			slice.GetId(),
			storage.DefaultTargetRef,
			storage.GitMirrorModeFollow,
			len(specs),
		)
		if err != nil {
			return nil, fmt.Errorf("create follow import record: %w", err)
		}
		importID = rec.ID
	}

	published, err := p.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  importID,
		SubjectID: authorSubject,
		SliceID:   slice.GetId(),
		TargetRef: storage.DefaultTargetRef,
		Commits:   specs,
	})
	if err != nil {
		return nil, fmt.Errorf("publish followed commits: %w", err)
	}
	if drainer, ok := p.Changesets.(storage.DerivedIndexStore); ok {
		if err := drainer.WaitForOutboxDrain(ctx); err != nil {
			return nil, fmt.Errorf("drain follow index outbox: %w", err)
		}
	}

	finalNative := state.LastNativeCommitID
	if len(published) > 0 {
		finalNative = published[len(published)-1].NativeCommitID
		if importID != "" {
			_ = p.Repository.CompleteGitImport(ctx, importID, finalNative)
		}
	}
	return &gitmirror.PullResult{
		Head:           followRes.RemoteHead,
		NativeCommitID: finalNative,
		Imported:       len(published),
		MoreRemaining:  followRes.MoreRemaining,
		ForceReset:     followRes.ForceReset,
		Subdir:         subdir,
	}, nil
}

func (p *GitMirrorPuller) buildSnapshotCommitSpec(
	ctx context.Context,
	slice *corev1.Slice,
	workDir, mountPath, commitSHA string,
	known gitimport.KnownBlobs,
) (storage.GitImportCommitSpec, string, bool, error) {
	ref, err := p.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, err
	}
	files, err := p.Repository.ListFiles(ctx, ref.GetCommitId(), mountPath)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, err
	}
	previous := make(gitimport.Snapshot, len(files))
	for _, f := range files {
		previous[f.Path] = gitimport.File{
			Path:        f.Path,
			BlobID:      f.BlobID,
			ContentHash: f.ContentHash,
			Mode:        f.Mode,
			Size:        f.Size,
		}
	}

	meta, err := gitimport.ReadCommitMetadata(ctx, workDir, commitSHA)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("read git commit %s metadata: %w", commitSHA, err)
	}
	snapshot, blobIDs, err := gitimport.SnapshotMetadata(ctx, workDir, commitSHA, mountPath)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("read git tree %s: %w", commitSHA, err)
	}
	if err := gitimport.StreamAndUploadBlobs(ctx, p.Blobs, p.ObjectStore, workDir, slice.GetId(), snapshot, blobIDs, known, nil); err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("upload blobs for %s: %w", commitSHA, err)
	}
	edits := gitimport.DiffSnapshots(previous, snapshot)
	if len(edits) == 0 {
		return storage.GitImportCommitSpec{}, ref.GetCommitId(), true, nil
	}
	return buildFollowCommitSpec(commitSHA, 1, meta, edits), ref.GetCommitId(), false, nil
}

func (p *GitMirrorPuller) buildIncrementalCommitSpecs(
	ctx context.Context,
	slice *corev1.Slice,
	workDir, mountPath, prevSHA string,
	commits []string,
	known gitimport.KnownBlobs,
) ([]storage.GitImportCommitSpec, error) {
	specs := make([]storage.GitImportCommitSpec, 0, len(commits))
	currentPrev := prevSHA
	for i, sha := range commits {
		meta, err := gitimport.ReadCommitMetadata(ctx, workDir, sha)
		if err != nil {
			return nil, fmt.Errorf("read git commit %s metadata: %w", sha, err)
		}
		deleted, upsertGitPaths, snapshot, blobIDs, err := gitimport.DeltaMetadata(ctx, workDir, currentPrev, sha, mountPath)
		if err != nil {
			return nil, fmt.Errorf("read git delta %s..%s: %w", currentPrev, sha, err)
		}
		if err := gitimport.StreamAndUploadBlobs(ctx, p.Blobs, p.ObjectStore, workDir, slice.GetId(), snapshot, blobIDs, known, nil); err != nil {
			return nil, fmt.Errorf("upload blobs for %s: %w", sha, err)
		}
		edits, err := gitimport.DeltaEditsFromSnapshot(mountPath, deleted, upsertGitPaths, snapshot)
		if err != nil {
			return nil, fmt.Errorf("build edits for %s: %w", sha, err)
		}
		currentPrev = sha
		if len(edits) == 0 {
			continue
		}
		specs = append(specs, buildFollowCommitSpec(sha, i+1, meta, edits))
	}
	return specs, nil
}

func buildFollowCommitSpec(sha string, pos int, meta gitimport.CommitMeta, edits []*corev1.FileEdit) storage.GitImportCommitSpec {
	changedSet := make(map[string]struct{}, len(edits))
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		if edit.Path != "" {
			changedSet[edit.Path] = struct{}{}
		}
		if edit.OldPath != "" {
			changedSet[edit.OldPath] = struct{}{}
		}
	}
	changedPaths := make([]string, 0, len(changedSet))
	for p := range changedSet {
		changedPaths = append(changedPaths, p)
	}
	sort.Strings(changedPaths)
	title := strings.TrimSpace(meta.Subject)
	if title == "" {
		title = "Sync git commit " + gitimport.ShortCommit(sha)
	}
	return storage.GitImportCommitSpec{
		GitCommitID:  sha,
		Position:     pos,
		Title:        title,
		Description:  meta.Body,
		FullMessage:  meta.FullMessage,
		AuthorName:   meta.AuthorName,
		AuthorEmail:  meta.AuthorEmail,
		AuthoredAt:   meta.AuthoredAt,
		ChangedPaths: changedPaths,
		FileEdits:    edits,
	}
}
