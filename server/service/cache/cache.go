// Package cache implements corev1.CacheServiceServer for ephemeral warm
// build-cache slices (RFC 45), enforcing slice ACLs and draft-vs-main
// cache-poisoning isolation.
package cache

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var validDraftIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// Service implements gitslice.core.v1.CacheServiceServer.
type Service struct {
	Auth       storage.AuthStore
	Slices     storage.SliceStore
	Changesets storage.ChangesetStore
	Caches     storage.CacheStore
	Now        func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (s *Service) ResolveCache(ctx context.Context, req *corev1.ResolveCacheRequest) (*corev1.ResolveCacheResponse, error) {
	if s.Caches == nil {
		return nil, status.Error(codes.Unavailable, "warm build cache is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireSliceRef(req.GetSlice()); err != nil {
		return nil, err
	}
	sl, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}

	mountName := strings.TrimSpace(req.GetMountName())
	if err := cachecfg.ValidateMountName(mountName); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "mount_name: %v", err)
	}
	key, err := validateCacheKey(req.GetKey())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "key: %v", err)
	}
	fallbacks := make([]string, 0, len(req.GetFallbackKeys()))
	for i, rawFB := range req.GetFallbackKeys() {
		fb, fbErr := validateCacheKey(rawFB)
		if fbErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "fallback_keys[%d]: %v", i, fbErr)
		}
		fallbacks = append(fallbacks, fb)
	}
	scope, err := normalizeAndValidateScope(req.GetScope())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "scope: %v", err)
	}

	// Cache-poisoning isolation:
	// - "main" lookups read ONLY "main" snapshots (never untrusted drafts).
	// - "draft:<id>" lookups read their own draft scope first, then fall back to "main"
	//   (never reading another changeset's draft scope).
	allowedScopes := []string{storage.CacheScopeMain}
	if scope != storage.CacheScopeMain {
		allowedScopes = []string{scope, storage.CacheScopeMain}
	}

	res, err := s.Caches.ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID:      sl.GetId(),
		MountName:    mountName,
		Key:          key,
		FallbackKeys: fallbacks,
		Scopes:       allowedScopes,
		Now:          s.now(),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if res.Snapshot != nil {
		if err := s.enrichUsernames(ctx, res.Snapshot); err != nil {
			return nil, svckit.GRPCError(err)
		}
	}
	return &corev1.ResolveCacheResponse{
		Hit:                   res.Hit,
		ExactMatch:            res.ExactMatch,
		MatchedKey:            res.MatchedKey,
		MatchedFallbackPrefix: res.MatchedFallbackPrefix,
		Snapshot:              res.Snapshot,
	}, nil
}

func (s *Service) CommitCacheSnapshot(ctx context.Context, req *corev1.CommitCacheSnapshotRequest) (*corev1.CommitCacheSnapshotResponse, error) {
	if s.Caches == nil {
		return nil, status.Error(codes.Unavailable, "warm build cache is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireSliceRef(req.GetSlice()); err != nil {
		return nil, err
	}

	mountName := strings.TrimSpace(req.GetMountName())
	if err := cachecfg.ValidateMountName(mountName); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "mount_name: %v", err)
	}
	key, err := validateCacheKey(req.GetKey())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "key: %v", err)
	}
	scope, err := normalizeAndValidateScope(req.GetScope())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "scope: %v", err)
	}
	rootTreeID, err := validateRootTreeID(req.GetRootTreeId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "root_tree_id: %v", err)
	}
	if req.GetTotalBytes() < 0 {
		return nil, status.Error(codes.InvalidArgument, "total_bytes must be non-negative")
	}
	if req.GetFileCount() < 0 {
		return nil, status.Error(codes.InvalidArgument, "file_count must be non-negative")
	}
	if req.GetRetentionSeconds() < 0 || req.GetRetentionSeconds() > storage.MaxCacheRetentionSeconds {
		return nil, status.Errorf(codes.InvalidArgument, "retention_seconds must be between 0 and %d", storage.MaxCacheRetentionSeconds)
	}
	if req.GetMaxSnapshots() < 0 || int(req.GetMaxSnapshots()) > storage.MaxCacheSnapshotsLimit {
		return nil, status.Errorf(codes.InvalidArgument, "max_snapshots must be between 0 and %d", storage.MaxCacheSnapshotsLimit)
	}

	changesetID := strings.TrimSpace(req.GetChangesetId())

	var sl *corev1.Slice
	if scope == storage.CacheScopeMain {
		// Promoting/writing to main requires write/submit authority on the slice
		// (writer, admin, or owner; contributors and readers are rejected).
		sl, err = svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionSubmit)
		if err != nil {
			return nil, err
		}
	} else {
		// Writing to an isolated draft:<id> namespace requires explicit propose
		// capability (contributor or higher; readers and public non-members are rejected).
		sl, err = svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionPropose)
		if err != nil {
			return nil, err
		}
		hasExplicit, capErr := authz.New(s.Auth).HasExplicitCapability(ctx, subjectID, sl, authz.ActionPropose)
		if capErr != nil {
			return nil, svckit.GRPCError(capErr)
		}
		if !hasExplicit {
			return nil, status.Error(codes.PermissionDenied, "explicit slice membership is required to write draft build-cache snapshots")
		}
		if changesetID != "" {
			draftID := strings.TrimPrefix(scope, storage.CacheScopeDraftPrefix)
			if changesetID != draftID {
				return nil, status.Errorf(codes.InvalidArgument, "changeset_id %q must match draft scope %q", changesetID, scope)
			}
		}
	}

	// If a changeset_id is attached, validate slice ownership and ensure unlanded
	// draft changesets can never write into the shared "main" cache namespace.
	if changesetID != "" {
		if s.Changesets == nil {
			if scope == storage.CacheScopeMain {
				return nil, status.Error(codes.FailedPrecondition, "cannot verify changeset landed status for main cache scope")
			}
		} else {
			cs, csErr := s.Changesets.Get(ctx, changesetID)
			if csErr != nil {
				return nil, svckit.GRPCError(csErr)
			}
			if !sameSliceRef(cs.GetAuthoringSlice(), sl.GetRef()) {
				return nil, status.Error(codes.PermissionDenied, "changeset does not belong to target slice")
			}
			if scope == storage.CacheScopeMain && cs.GetStatus() != "submitted" {
				return nil, status.Errorf(codes.PermissionDenied, "unlanded changeset %s (status=%s) cannot write to main cache scope; use draft:%s", changesetID, cs.GetStatus(), changesetID)
			}
		}
	}

	res, err := s.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:            sl.GetRef().GetAccount(),
		SliceID:            sl.GetId(),
		Slice:              sl.GetRef(),
		MountName:          mountName,
		Key:                key,
		Scope:              scope,
		RootTreeID:         rootTreeID,
		TotalBytes:         req.GetTotalBytes(),
		FileCount:          req.GetFileCount(),
		RetentionSeconds:   req.GetRetentionSeconds(),
		MaxSnapshots:       int(req.GetMaxSnapshots()),
		ChangesetID:        changesetID,
		CreatedBySubjectID: subjectID,
		Now:                s.now(),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if res.Snapshot != nil {
		if err := s.enrichUsernames(ctx, res.Snapshot); err != nil {
			return nil, svckit.GRPCError(err)
		}
	}
	return &corev1.CommitCacheSnapshotResponse{
		Snapshot:             res.Snapshot,
		PrunedExpiredCount:   res.PrunedExpiredCount,
		EvictedOverflowCount: res.EvictedOverflowCount,
	}, nil
}

func (s *Service) ListCacheSnapshots(ctx context.Context, req *corev1.ListCacheSnapshotsRequest) (*corev1.ListCacheSnapshotsResponse, error) {
	if s.Caches == nil {
		return nil, status.Error(codes.Unavailable, "warm build cache is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireSliceRef(req.GetSlice()); err != nil {
		return nil, err
	}
	sl, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}

	mountName := strings.TrimSpace(req.GetMountName())
	if mountName != "" {
		if err := cachecfg.ValidateMountName(mountName); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "mount_name: %v", err)
		}
	}
	scopeFilter := strings.TrimSpace(req.GetScope())
	if scopeFilter != "" {
		scopeFilter, err = normalizeAndValidateScope(scopeFilter)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "scope: %v", err)
		}
	}

	snapshots, err := s.Caches.ListCacheSnapshots(ctx, storage.ListCacheSnapshotsFilter{
		SliceID:        sl.GetId(),
		MountName:      mountName,
		Scope:          scopeFilter,
		Limit:          int(req.GetLimit()),
		IncludeExpired: req.GetIncludeExpired(),
		Now:            s.now(),
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.enrichUsernames(ctx, snapshots...); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.ListCacheSnapshotsResponse{Snapshots: snapshots}, nil
}

func (s *Service) DeleteCacheSnapshot(ctx context.Context, req *corev1.DeleteCacheSnapshotRequest) (*corev1.Empty, error) {
	if s.Caches == nil {
		return nil, status.Error(codes.Unavailable, "warm build cache is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireSliceRef(req.GetSlice()); err != nil {
		return nil, err
	}
	snapshotID := strings.TrimSpace(req.GetSnapshotId())
	if snapshotID == "" {
		return nil, status.Error(codes.InvalidArgument, "snapshot_id is required")
	}

	sl, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}

	authorizer := authz.New(s.Auth)
	submitErr := authorizer.Authorize(ctx, subjectID, sl, authz.ActionSubmit)
	canSubmit := submitErr == nil
	if !canSubmit {
		// Reject archived slice conflicts directly instead of masking as PermissionDenied.
		if err := authorizer.Authorize(ctx, subjectID, sl, authz.ActionPropose); err != nil {
			return nil, svckit.GRPCError(err)
		}
		hasExplicit, capErr := authorizer.HasExplicitCapability(ctx, subjectID, sl, authz.ActionPropose)
		if capErr != nil {
			return nil, svckit.GRPCError(capErr)
		}
		if !hasExplicit {
			return nil, status.Error(codes.PermissionDenied, "permission denied to delete cache snapshot")
		}
	}

	snap, err := s.Caches.GetCacheSnapshot(ctx, sl.GetId(), snapshotID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if !canSubmit {
		// Contributors may only delete draft snapshots they created themselves.
		if !strings.HasPrefix(snap.GetScope(), storage.CacheScopeDraftPrefix) || snap.GetCreatedBySubjectId() != subjectID {
			return nil, status.Error(codes.PermissionDenied, "only slice writers or the draft snapshot creator can delete this snapshot")
		}
	}

	if err := s.Caches.DeleteCacheSnapshot(ctx, sl.GetId(), snapshotID); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.Empty{}, nil
}

func (s *Service) enrichUsernames(ctx context.Context, snapshots ...*corev1.CacheSnapshot) error {
	if s.Auth == nil || len(snapshots) == 0 {
		return nil
	}
	ids := make([]string, 0, len(snapshots))
	for _, snap := range snapshots {
		if snap != nil && snap.GetCreatedBySubjectId() != "" {
			ids = append(ids, snap.GetCreatedBySubjectId())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	names, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, ids...)
	if err != nil {
		return err
	}
	for _, snap := range snapshots {
		if snap == nil {
			continue
		}
		if u := names[strings.TrimSpace(snap.GetCreatedBySubjectId())]; u != "" {
			snap.CreatedByUsername = u
		}
	}
	return nil
}

func requireSliceRef(ref *corev1.SliceRef) error {
	if ref == nil || strings.TrimSpace(ref.GetAccount()) == "" || strings.TrimSpace(ref.GetSlice()) == "" {
		return status.Error(codes.InvalidArgument, "slice account and name are required")
	}
	return nil
}

func normalizeAndValidateScope(raw string) (string, error) {
	scope := strings.TrimSpace(raw)
	if scope == "" || scope == storage.CacheScopeMain {
		return storage.CacheScopeMain, nil
	}
	if strings.HasPrefix(scope, storage.CacheScopeDraftPrefix) {
		id := strings.TrimPrefix(scope, storage.CacheScopeDraftPrefix)
		if !validDraftIDRE.MatchString(id) {
			return "", fmt.Errorf("invalid draft scope %q (expected draft:<id>)", raw)
		}
		return scope, nil
	}
	return "", fmt.Errorf("invalid scope %q (must be %q or %q<id>)", raw, storage.CacheScopeMain, storage.CacheScopeDraftPrefix)
}

func validateCacheKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", fmt.Errorf("cache key must not be empty")
	}
	if len(key) > cachecfg.MaxKeyLength {
		return "", fmt.Errorf("cache key exceeds maximum length of %d characters", cachecfg.MaxKeyLength)
	}
	if strings.Contains(key, "..") || strings.ContainsRune(key, '\\') || strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("cache key must not contain path traversal or leading slash")
	}
	for _, r := range key {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == 0 || r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("cache key must not contain whitespace or control characters")
		}
	}
	return key, nil
}

func validateRootTreeID(raw string) (string, error) {
	treeID := strings.TrimSpace(raw)
	if treeID == "" {
		return "", fmt.Errorf("root_tree_id is required")
	}
	if len(treeID) > 256 {
		return "", fmt.Errorf("root_tree_id exceeds maximum length of 256 characters")
	}
	if strings.Contains(treeID, "..") || strings.ContainsAny(treeID, `/\`) || strings.HasPrefix(treeID, ".") {
		return "", fmt.Errorf("root_tree_id must be a single safe object identifier")
	}
	for _, r := range treeID {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == 0 || r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("root_tree_id must not contain whitespace or control characters")
		}
	}
	return treeID, nil
}

func sameSliceRef(a, b *corev1.SliceRef) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.GetAccount()), strings.TrimSpace(b.GetAccount())) &&
		strings.EqualFold(strings.TrimSpace(a.GetSlice()), strings.TrimSpace(b.GetSlice()))
}
