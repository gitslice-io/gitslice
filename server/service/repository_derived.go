package service

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DirectoryStats summarizes recursive file/directory counts, byte totals, and
// a deterministic content digest for a directory at a commit.
type DirectoryStats struct {
	CommitID            string
	Path                string
	TreeID              string
	DirectFiles         int64
	DirectDirs          int64
	TotalFiles          int64
	TotalDirs           int64
	TotalBytes          int64
	SimpleContentDigest string
}

// GetDirectoryStats returns instant recursive directory statistics for dirPath
// at commitID (or the default ref head when commitID is empty), backed by the
// versioned fsnodes derived data manager. Standard account and slice read
// authorization is enforced before any derived data is read or computed.
func (s *RepositoryService) GetDirectoryStats(
	ctx context.Context,
	sliceRef *corev1.SliceRef,
	commitID, dirPath string,
) (*DirectoryStats, error) {
	if s == nil || s.Derived == nil {
		return nil, status.Error(codes.Unimplemented, "derived data manager is not configured")
	}
	p, err := s.authorizeDerivedDirPath(ctx, sliceRef, dirPath)
	if err != nil {
		return nil, err
	}
	commitID, err = s.resolveDerivedCommitID(ctx, commitID, p)
	if err != nil {
		return nil, err
	}
	summary, err := s.Derived.GetFsnode(ctx, commitID, p)
	if err != nil {
		return nil, grpcError(err)
	}
	return &DirectoryStats{
		CommitID:            commitID,
		Path:                p,
		TreeID:              summary.TreeID,
		DirectFiles:         summary.DirectFiles,
		DirectDirs:          summary.DirectDirs,
		TotalFiles:          summary.TotalFiles,
		TotalDirs:           summary.TotalDirs,
		TotalBytes:          summary.TotalBytes,
		SimpleContentDigest: summary.SimpleContentDigest,
	}, nil
}

// DiffDirectorySkeleton computes structural path changes (added, removed,
// kind-changed) under dirPath between commitA and commitB using derived
// skeleton_manifests, skipping unchanged structural subtrees even when file
// contents were edited.
func (s *RepositoryService) DiffDirectorySkeleton(
	ctx context.Context,
	sliceRef *corev1.SliceRef,
	commitA, commitB, dirPath string,
) ([]derived.SkeletonChange, error) {
	if s == nil || s.Derived == nil {
		return nil, status.Error(codes.Unimplemented, "derived data manager is not configured")
	}
	p, err := s.authorizeDerivedDirPath(ctx, sliceRef, dirPath)
	if err != nil {
		return nil, err
	}
	commitA, err = s.resolveDerivedCommitID(ctx, commitA, p)
	if err != nil {
		return nil, err
	}
	commitB, err = s.resolveDerivedCommitID(ctx, commitB, p)
	if err != nil {
		return nil, err
	}
	if commitA == commitB {
		return nil, nil
	}

	rootA, err := s.Repository.RootTreeForCommit(ctx, commitA)
	if err != nil {
		return nil, grpcError(err)
	}
	rootB, err := s.Repository.RootTreeForCommit(ctx, commitB)
	if err != nil {
		return nil, grpcError(err)
	}
	if rootA == rootB {
		return nil, nil
	}

	entryA, errA := s.Repository.GetEntryAtTree(ctx, rootA, p)
	if errA != nil && !errors.Is(errA, storage.ErrNotFound) {
		return nil, grpcError(errA)
	}
	entryB, errB := s.Repository.GetEntryAtTree(ctx, rootB, p)
	if errB != nil && !errors.Is(errB, storage.ErrNotFound) {
		return nil, grpcError(errB)
	}

	existsA := errA == nil && entryA != nil
	existsB := errB == nil && entryB != nil
	switch {
	case !existsA && !existsB:
		return nil, nil
	case !existsA && existsB:
		if entryB.Kind != "directory" {
			return nil, status.Errorf(codes.InvalidArgument, "path %s is not a directory", p)
		}
		subChanges, err := s.Derived.DiffSkeletonUnder(ctx, treestore.EmptyRootID(), entryB.TreeID, p)
		if err != nil {
			return nil, grpcError(err)
		}
		out := make([]derived.SkeletonChange, 0, 1+len(subChanges))
		out = append(out, derived.SkeletonChange{Path: p, Op: derived.SkeletonOpAdded, NewKind: "directory"})
		out = append(out, subChanges...)
		return out, nil
	case existsA && !existsB:
		if entryA.Kind != "directory" {
			return nil, status.Errorf(codes.InvalidArgument, "path %s is not a directory", p)
		}
		subChanges, err := s.Derived.DiffSkeletonUnder(ctx, entryA.TreeID, treestore.EmptyRootID(), p)
		if err != nil {
			return nil, grpcError(err)
		}
		out := make([]derived.SkeletonChange, 0, 1+len(subChanges))
		out = append(out, derived.SkeletonChange{Path: p, Op: derived.SkeletonOpRemoved, OldKind: "directory"})
		out = append(out, subChanges...)
		return out, nil
	default:
		if entryA.Kind != "directory" || entryB.Kind != "directory" {
			return nil, status.Errorf(codes.InvalidArgument, "path %s is not a directory", p)
		}
		changes, err := s.Derived.DiffSkeletonUnder(ctx, entryA.TreeID, entryB.TreeID, p)
		if err != nil {
			return nil, grpcError(err)
		}
		return changes, nil
	}
}

func (s *RepositoryService) authorizeDerivedDirPath(ctx context.Context, sliceRef *corev1.SliceRef, dirPath string) (string, error) {
	subjectID := optionalSubject(ctx)
	p, err := repositoryReadPath(dirPath)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	if sliceRef != nil {
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, sliceRef, authz.ActionRead)
		if err != nil {
			return "", err
		}
		if err := ensureRepositoryPathInSlice(slice, p); err != nil {
			return "", err
		}
		return p, nil
	}
	// Never expose global "/" recursive counts because "/" mixes accounts with
	// different visibility and membership boundaries.
	if accountSlugForRepositoryPath(p) == "" {
		return "", status.Error(codes.PermissionDenied, "directory stats require an account or slice path")
	}
	if err := s.ensureRepositoryPathRead(ctx, subjectID, p); err != nil {
		return "", err
	}
	return p, nil
}

func (s *RepositoryService) resolveDerivedCommitID(ctx context.Context, commitID, dirPath string) (string, error) {
	commitID = strings.TrimSpace(commitID)
	if commitID != "" {
		return commitID, nil
	}
	if s.Repository == nil {
		return "", status.Error(codes.FailedPrecondition, "repository store is not configured")
	}
	targetRef, err := resolveAccountTargetRef(ctx, s.Auth, accountSlugForRepositoryPath(dirPath), "")
	if err != nil {
		return "", err
	}
	ref, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return "", grpcError(err)
	}
	if ref == nil || strings.TrimSpace(ref.GetCommitId()) == "" {
		return "", status.Error(codes.NotFound, "default ref has no head commit")
	}
	return ref.GetCommitId(), nil
}
