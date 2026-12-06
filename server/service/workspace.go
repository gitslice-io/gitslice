package service

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WorkspaceService implements gitslice.core.v1.WorkspaceService for
// hydrating, syncing, and reading single-slice workspace snapshots.
type WorkspaceService struct {
	Auth        storage.RoleLookupStore
	Repository  storage.RepositoryStore
	Slices      storage.SliceStore
	ObjectStore ObjectStore
	validator   diffValidator
}

func (s *WorkspaceService) GetWorkspaceState(ctx context.Context, req *corev1.GetWorkspaceStateRequest) (*corev1.WorkspaceState, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := sliceRefFromWorkspace(req.Workspace)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionRead)
	if err != nil {
		return nil, err
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
	if err != nil {
		return nil, err
	}
	target, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.WorkspaceState{
		Ref:          req.Workspace,
		BaseCommitId: target.CommitId,
		Slice: &corev1.SliceBinding{
			Slice:               ref,
			SliceId:             slice.Id,
			SliceDefinitionHash: slice.DefinitionHash,
		},
		HydratedPaths: slice.Definition.IncludedPaths,
	}, nil
}

func (s *WorkspaceService) HydratePaths(ctx context.Context, req *corev1.HydratePathsRequest) (*corev1.HydratePathsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.Paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one path is required")
	}
	p, err := paths.Canonical(req.Paths[0])
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	account := accountSlugForRepositoryPath(p)
	if account != "" {
		if err := ensurePathRead(ctx, s.Auth, s.Slices, subjectID, account, p); err != nil {
			return nil, err
		}
	}
	targetRef, err := resolveAccountTargetRef(ctx, s.Auth, account, "")
	if err != nil {
		return nil, err
	}
	target, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return nil, grpcError(err)
	}
	read, err := readFile(ctx, s.Repository, s.ObjectStore, &corev1.ReadFileRequest{CommitId: target.CommitId, Path: p})
	if err != nil {
		return nil, err
	}
	resolved, err := resolvePath(ctx, s.Repository, &corev1.ResolvePathRequest{CommitId: target.CommitId, Path: p})
	if err != nil {
		return nil, err
	}
	return &corev1.HydratePathsResponse{Path: p, Entry: resolved.Entry, Data: read.Data}, nil
}

func (s *WorkspaceService) ValidateWorkspaceDiff(ctx context.Context, req *corev1.ValidateWorkspaceDiffRequest) (*corev1.ValidateWorkspaceDiffResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := sliceRefFromWorkspace(req.Workspace)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, ref, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	baseCommitID := req.BaseCommitId
	if baseCommitID == "" {
		targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if err != nil {
			return nil, err
		}
		target, err := s.Repository.GetRef(ctx, targetRef)
		if err != nil {
			return nil, grpcError(err)
		}
		baseCommitID = target.CommitId
	}
	validation, err := s.validator.validateFileEdits(ctx, slice, baseCommitID, "", req.FileEdits, false)
	if err != nil {
		return nil, err
	}
	return validation, nil
}

func (s *WorkspaceService) RecordWorkspaceOperation(ctx context.Context, req *corev1.RecordWorkspaceOperationRequest) (*corev1.RecordWorkspaceOperationResponse, error) {
	if _, err := requireSubject(ctx); err != nil {
		return nil, err
	}
	id, err := objectid.RandomID("op")
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.RecordWorkspaceOperationResponse{OperationId: id}, nil
}

func sliceRefFromWorkspace(ref *corev1.WorkspaceRef) (*corev1.SliceRef, error) {
	if ref == nil || ref.Id == "" {
		return nil, fmt.Errorf("workspace id is required")
	}
	account, slice, ok := storage.SplitSliceHandle(ref.Id)
	if !ok {
		return nil, fmt.Errorf("workspace id must be account:slice")
	}
	return &corev1.SliceRef{Account: account, Slice: slice}, nil
}
