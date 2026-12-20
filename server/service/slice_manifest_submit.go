package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/slicemanifest"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxSliceManifestBytes = 256 << 10

// validateAndAuthorizeSliceManifests validates any edits under
// //<account>/.gitslice/slices/ in cs before submit and enforces the human-admin
// escalation gate (docs/design/43_file_backed_slice_config.md) whenever a
// changeset widens included paths on a public/shared slice or adds/changes Git
// mirror targets or credentials.
func (s *ChangesetService) validateAndAuthorizeSliceManifests(ctx context.Context, cs *corev1.Changeset, headCommitID string) error {
	patchset := currentPatchset(cs)
	if patchset == nil {
		return nil
	}
	edits := patchset.GetFileEdits()
	if len(edits) == 0 {
		return nil
	}

	var authors []string
	var approvers []string
	loadedAuth := false
	ensureAuth := func() error {
		if loadedAuth {
			return nil
		}
		var err error
		authors, err = s.gitsliceAuthorsForChangeset(ctx, cs, patchset, headCommitID)
		if err != nil {
			return grpcError(err)
		}
		if cs.GetId() != "" && patchset.GetId() != "" && s.Changesets != nil {
			approvers, err = s.Changesets.ApprovalSubjects(ctx, cs.GetId(), patchset.GetId())
			if err != nil {
				return grpcError(err)
			}
		}
		loadedAuth = true
		return nil
	}

	for _, edit := range edits {
		for _, candidatePath := range []string{edit.GetPath(), edit.GetOldPath()} {
			if strings.TrimSpace(candidatePath) == "" {
				continue
			}
			if !touchesSliceManifestDir(candidatePath) {
				continue
			}
			account, slug, ok := slicemanifest.ParseManifestPath(candidatePath)
			if !ok {
				return status.Errorf(codes.InvalidArgument, "invalid slice manifest path %q (expected //<account>/.gitslice/slices/<slice>.yaml)", model.FormatDepotPath(candidatePath))
			}

			// Deletes (or renames moving a manifest out of place) cannot silently
			// drop an active slice; require DeleteSlice / gs slice delete.
			isDelete := edit.GetOp() == "delete" || (edit.GetOp() == "rename" && edit.GetOldPath() == candidatePath && edit.GetPath() != candidatePath)
			if isDelete {
				if existing, err := s.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: slug}); err == nil && existing != nil && existing.GetRef().GetSlice() == slug {
					return status.Errorf(codes.FailedPrecondition,
						"cannot delete slice manifest %s for active slice %s/%s; delete the slice via Slice Settings or gs slice delete",
						model.FormatDepotPath(candidatePath), account, slug)
				} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
					return grpcError(err)
				}
				continue
			}

			if edit.GetPath() != candidatePath {
				continue
			}
			data, err := s.readPatchsetEditBytes(ctx, edit)
			if err != nil {
				return err
			}
			manifest, err := slicemanifest.Parse(account, slug, data)
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "%s: %v", model.FormatDepotPath(candidatePath), err)
			}
			ref := &corev1.SliceRef{Account: account, Slice: slug}
			validatedDef, err := s.Slices.ValidateSliceDefinition(ref, &corev1.SliceDefinition{
				IncludedPaths: manifest.Paths,
				Visibility:    "private",
			})
			if err != nil {
				return grpcError(err)
			}

			var existing *corev1.Slice
			if resolved, rErr := s.Slices.Resolve(ctx, ref); rErr == nil && resolved != nil {
				if resolved.GetRef().GetSlice() != slug {
					return status.Errorf(codes.FailedPrecondition, "slice name %s/%s is reserved by former name of %s/%s", account, slug, resolved.GetRef().GetAccount(), resolved.GetRef().GetSlice())
				}
				existing = resolved
			} else if !errors.Is(rErr, storage.ErrNotFound) {
				return grpcError(rErr)
			} else if _, retErr := s.Slices.ResolveRetired(ctx, ref); retErr == nil {
				return status.Errorf(codes.FailedPrecondition, "slice name %s/%s is reserved", account, slug)
			} else if !errors.Is(retErr, storage.ErrNotFound) {
				return grpcError(retErr)
			}

			// Validate Git mirror URL and folder-scoped secret visibility.
			if manifest.Mirror != nil && s.gitMirrorRunner != nil {
				target, urlErr := s.gitMirrorRunner.ValidateURL(manifest.Mirror.URL)
				if urlErr != nil {
					return status.Errorf(codes.InvalidArgument, "%s: mirror.url: %v", model.FormatDepotPath(candidatePath), urlErr)
				}
				if manifest.Mirror.OpenPullRequests {
					if owner, repo := gitmirror.ParseOwnerRepo(target); owner == "" || repo == "" {
						return status.Errorf(codes.InvalidArgument, "%s: mirror.open_pull_requests requires an https repository URL with owner and repo", model.FormatDepotPath(candidatePath))
					}
				}
				candidateSlice := &corev1.Slice{
					Id:         existing.GetId(),
					Ref:        ref,
					Definition: validatedDef,
				}
				if manifest.Mirror.TokenSecret != "" {
					if _, secErr := s.gitMirrorRunner.SecretAt(ctx, candidateSlice, manifest.Mirror.TokenSecret); secErr != nil {
						return status.Errorf(codes.FailedPrecondition, "%s: mirror.token_secret: %v", model.FormatDepotPath(candidatePath), secErr)
					}
				}
				if manifest.Mirror.WebhookSecret != "" {
					if _, secErr := s.gitMirrorRunner.SecretAt(ctx, candidateSlice, manifest.Mirror.WebhookSecret); secErr != nil {
						return status.Errorf(codes.FailedPrecondition, "%s: mirror.webhook_secret: %v", model.FormatDepotPath(candidatePath), secErr)
					}
				}
			}

			// Enforce human-admin escalation gate on exfiltration transitions.
			requireHumanReason, err := s.sliceManifestHumanApprovalReason(ctx, existing, account, slug, candidatePath, manifest)
			if err != nil {
				return err
			}
			if requireHumanReason == "" {
				continue
			}
			if err := ensureAuth(); err != nil {
				return err
			}
			ownerSubjects, err := s.accountAdminSubjects(ctx, account)
			if err != nil {
				return grpcError(err)
			}
			res := s.evaluateOwnerRule(ctx, authors, approvers, ownerRuleSpec{
				ownerSubjects: ownerSubjects,
				require:       1,
				requireHuman:  1,
				selfBySubject: true,
			})
			if res.err != nil {
				return res.err
			}
			if res.humanCount < 1 {
				s.recordRequirementBlock(ctx, cs, requireHumanReason)
				return storage.NewSubmitBlockedError(storage.SubmitBlockCodeApprovalsMissing, requireHumanReason)
			}
		}
	}
	return nil
}

func touchesSliceManifestDir(p string) bool {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	return len(parts) >= 3 && parts[1] == ".gitslice" && parts[2] == slicemanifest.DirSegment
}

func (s *ChangesetService) readPatchsetEditBytes(ctx context.Context, edit *corev1.FileEdit) ([]byte, error) {
	if s.ObjectStore == nil {
		return nil, status.Error(codes.Internal, "object store is not configured")
	}
	contentHash := strings.TrimSpace(edit.GetContentHash())
	if contentHash == "" && strings.TrimSpace(edit.GetBlobId()) != "" && s.Blobs != nil {
		if b, err := s.Blobs.GetByID(ctx, edit.GetBlobId()); err == nil && b != nil {
			contentHash = strings.TrimSpace(b.GetContentHash())
		}
	}
	if contentHash == "" {
		return nil, status.Errorf(codes.InvalidArgument, "%s: missing blob content hash", model.FormatDepotPath(edit.GetPath()))
	}
	rc, err := s.ObjectStore.Get(ctx, objectstore.BlobKey(contentHash), 0, maxSliceManifestBytes+1)
	if err != nil {
		return nil, grpcError(err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxSliceManifestBytes+1))
	if err != nil {
		return nil, grpcError(err)
	}
	if len(data) > maxSliceManifestBytes {
		return nil, status.Errorf(codes.InvalidArgument, "%s: exceeds %d byte slice manifest limit", model.FormatDepotPath(edit.GetPath()), maxSliceManifestBytes)
	}
	return data, nil
}

func (s *ChangesetService) sliceManifestHumanApprovalReason(
	ctx context.Context,
	existing *corev1.Slice,
	account, slug, manifestPath string,
	candidate *slicemanifest.File,
) (string, error) {
	// 1. Widening included_paths on a public or externally shared slice.
	if existing != nil {
		isExposed := strings.EqualFold(existing.GetDefinition().GetVisibility(), "public")
		if !isExposed && s.Slices != nil {
			if members, err := s.Slices.ListMembers(ctx, existing.GetId()); err == nil && len(members) > 0 {
				isExposed = true
			}
		}
		if isExposed && pathsWidenCoverage(existing.GetDefinition().GetIncludedPaths(), candidate.Paths) {
			return fmt.Sprintf("widening included paths on public or shared slice %s/%s via %s requires human owner/admin approval", account, slug, model.FormatDepotPath(manifestPath)), nil
		}
	}

	// 2. Adding or changing Git mirror target URL, mode, or secret names.
	if candidate.Mirror != nil {
		var oldMirror *storage.GitMirror
		if existing != nil && s.gitMirrorRunner != nil && s.gitMirrorRunner.Mirrors != nil {
			if m, err := s.gitMirrorRunner.Mirrors.GetGitMirror(ctx, existing.GetId()); err == nil {
				oldMirror = m
			} else if !errors.Is(err, storage.ErrNotFound) {
				return "", grpcError(err)
			}
		}
		if oldMirror == nil ||
			strings.TrimSpace(oldMirror.URL) != strings.TrimSpace(candidate.Mirror.URL) ||
			oldMirror.EffectiveMode() != candidate.Mirror.Mode ||
			strings.TrimSpace(oldMirror.TokenSecret) != strings.TrimSpace(candidate.Mirror.TokenSecret) ||
			strings.TrimSpace(oldMirror.WebhookSecret) != strings.TrimSpace(candidate.Mirror.WebhookSecret) {
			return fmt.Sprintf("adding or changing Git mirror target or credentials for %s/%s via %s requires human owner/admin approval", account, slug, model.FormatDepotPath(manifestPath)), nil
		}
	}

	return "", nil
}

func pathsWidenCoverage(existingPaths, candidatePaths []string) bool {
	for _, cand := range candidatePaths {
		covered := false
		for _, prev := range existingPaths {
			if cand == prev || strings.HasPrefix(cand, strings.TrimSuffix(prev, "/")+"/") {
				covered = true
				break
			}
		}
		if !covered {
			return true
		}
	}
	return false
}
