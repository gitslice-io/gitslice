package service

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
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

func directoryChildrenAtTree(ctx context.Context, repo storage.RepositoryStore, rootTreeID, dirPath string) ([]string, error) {
	if repo == nil || strings.TrimSpace(rootTreeID) == "" || strings.TrimSpace(dirPath) == "" {
		return nil, nil
	}
	if canonical, err := paths.Canonical(dirPath); err == nil {
		dirPath = canonical
	}
	entry, err := repo.GetEntryAtTree(ctx, rootTreeID, dirPath)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && entry.Kind == "file") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	err = repo.WalkTreeAtTree(ctx, rootTreeID, dirPath, "", func(e storage.TreeEntry) (bool, error) {
		if e.Path != "" && e.Path != dirPath {
			out = append(out, e.Path)
		}
		return true, nil
	})
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// enforceAPIKeyWritePathsForEditsAt enforces write_path_globs on edits and also
// expands directory descendants for delete, rename/move, and copy operations
// against baseTreeID (or baseCommitID) so a single-level glob such as
// "//acct/repo/*" cannot delete, move, or copy nested files outside the lease.
func enforceAPIKeyWritePathsForEditsAt(ctx context.Context, repo storage.RepositoryStore, subjectID, baseCommitID, baseTreeID string, edits []*corev1.FileEdit) error {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok || len(p.WritePathGlobs) == 0 {
		return nil
	}
	if err := enforceAPIKeyWritePathsForEdits(ctx, subjectID, edits); err != nil {
		return err
	}
	if repo == nil {
		return nil
	}
	baseTreeID = strings.TrimSpace(baseTreeID)
	baseCommitID = strings.TrimSpace(baseCommitID)
	if baseTreeID == "" && baseCommitID == "" {
		return nil
	}
	expandDir := func(dirPath string) ([]string, error) {
		if baseTreeID != "" {
			return directoryChildrenAtTree(ctx, repo, baseTreeID, dirPath)
		}
		return directoryChildrenAtCommit(ctx, repo, baseCommitID, dirPath)
	}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		normalized, err := normalizeEdit(edit, false)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		switch normalized.Op {
		case "delete":
			children, err := expandDir(normalized.Path)
			if err != nil {
				return grpcError(err)
			}
			if err := enforceAPIKeyWritePaths(ctx, subjectID, children...); err != nil {
				return err
			}
		case "rename", "move", "copy":
			children, err := expandDir(normalized.OldPath)
			if err != nil {
				return grpcError(err)
			}
			for _, child := range children {
				if err := enforceAPIKeyWritePaths(ctx, subjectID, child, gitslicecfg.RemapPrefix(normalized.OldPath, normalized.Path, child)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// enforceAPIKeyWritePathsForPatchsetAt enforces write_path_globs on patchset
// including directory descendants at both the patchset base tree/commit and
// the changeset's target ref head commit.
func enforceAPIKeyWritePathsForPatchsetAt(ctx context.Context, repo storage.RepositoryStore, subjectID string, cs *corev1.Changeset, ps *corev1.Patchset) error {
	p, ok := activeAPIKeyPrincipal(ctx, subjectID)
	if !ok || len(p.WritePathGlobs) == 0 || ps == nil {
		return nil
	}
	if err := enforceAPIKeyWritePathsForPatchset(ctx, subjectID, ps); err != nil {
		return err
	}
	if repo == nil {
		return nil
	}
	baseCommitID := strings.TrimSpace(ps.GetBaseCommitId())
	if baseCommitID == "" && cs != nil {
		baseCommitID = strings.TrimSpace(cs.GetBaseCommitId())
	}
	baseTreeID := strings.TrimSpace(ps.GetBaseTreeId())
	if err := enforceAPIKeyWritePathsForEditsAt(ctx, repo, subjectID, baseCommitID, baseTreeID, ps.GetFileEdits()); err != nil {
		return err
	}
	headCommitID, err := targetRefHeadCommitID(ctx, repo, cs)
	if err != nil {
		return grpcError(err)
	}
	if headCommitID != "" && headCommitID != baseCommitID {
		if err := enforceAPIKeyWritePathsForEditsAt(ctx, repo, subjectID, headCommitID, "", ps.GetFileEdits()); err != nil {
			return err
		}
	}
	return nil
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
