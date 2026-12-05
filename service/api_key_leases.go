package service

import (
	"context"
	"strings"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func activeAPIKeyPrincipal(ctx context.Context, subjectID string) (authctx.Principal, bool) {
	p, ok := authctx.PrincipalFrom(ctx)
	if !ok || p.KeyID == "" {
		return authctx.Principal{}, false
	}
	if strings.TrimSpace(p.SubjectID) != strings.TrimSpace(subjectID) {
		return authctx.Principal{}, false
	}
	return p, true
}

// enforceAPIKeyWritePaths rejects any write path outside the authenticating API
// key's write_path_globs (fail-closed).
func enforceAPIKeyWritePaths(ctx context.Context, subjectID string, repoPaths ...string) error {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok || len(p.WritePathGlobs) == 0 {
		return nil
	}
	for _, repoPath := range repoPaths {
		if !storage.MatchesAPIKeyWritePaths(p.WritePathGlobs, repoPath) {
			return status.Errorf(codes.PermissionDenied, "path %s is outside API key write_paths", repoPath)
		}
	}
	return nil
}

// enforceAPIKeyWritePathsForEdits normalizes each edit and rejects with
// PermissionDenied if any Path or OldPath (for rename/copy) falls outside the
// authenticating API key's write_path_globs.
func enforceAPIKeyWritePathsForEdits(ctx context.Context, subjectID string, edits []*corev1.FileEdit) error {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok || len(p.WritePathGlobs) == 0 {
		return nil
	}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		normalized, err := normalizeEdit(edit, false)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		if !storage.MatchesAPIKeyWritePaths(p.WritePathGlobs, normalized.Path) {
			return status.Errorf(codes.PermissionDenied, "path %s is outside API key write_paths", normalized.Path)
		}
		if normalized.OldPath != "" && !storage.MatchesAPIKeyWritePaths(p.WritePathGlobs, normalized.OldPath) {
			return status.Errorf(codes.PermissionDenied, "path %s is outside API key write_paths", normalized.OldPath)
		}
	}
	return nil
}

// enforceAPIKeyWritePathsForPatchset verifies that every edit and changed path
// in patchset satisfies the authenticating API key's write_path_globs.
func enforceAPIKeyWritePathsForPatchset(ctx context.Context, subjectID string, ps *corev1.Patchset) error {
	if ps == nil {
		return nil
	}
	if err := enforceAPIKeyWritePathsForEdits(ctx, subjectID, ps.GetFileEdits()); err != nil {
		return err
	}
	return enforceAPIKeyWritePaths(ctx, subjectID, ps.GetChangedPaths()...)
}

// consumeAPIKeyChangesetQuota atomically checks and increments changesets_used
// when the authenticating API key enforces a max_changesets quota. Callers
// should invoke the returned release function if subsequent changeset creation
// fails so rejected requests do not burn quota.
func consumeAPIKeyChangesetQuota(ctx context.Context, auth storage.APIKeyStore, subjectID string) (release func(), err error) {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok || p.MaxChangesets <= 0 {
		return func() {}, nil
	}
	if auth == nil {
		return nil, status.Error(codes.Internal, "auth store is not configured")
	}
	if err := auth.ConsumeAPIKeyChangesetQuota(ctx, p.KeyID); err != nil {
		return nil, grpcError(err)
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		_ = auth.ReleaseAPIKeyChangesetQuota(context.WithoutCancel(ctx), p.KeyID)
	}, nil
}

// requireNoAPIKeyWriteLeaseForGitImport blocks direct git imports under
// path-scoped or quota-capped API keys so imports cannot bypass write_paths or
// max_changesets enforcement.
func requireNoAPIKeyWriteLeaseForGitImport(ctx context.Context, subjectID string) error {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok {
		return nil
	}
	if len(p.WritePathGlobs) > 0 || p.MaxChangesets > 0 {
		return status.Error(codes.PermissionDenied, "path-scoped or quota-capped API keys cannot run direct git imports")
	}
	return nil
}
