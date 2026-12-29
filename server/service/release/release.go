// Package release implements corev1.ReleaseServiceServer and the
// /v1/releases/{id}/assets/{name} HTTP handler as an isolated domain
// sub-package under server/service.
package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"gitslice.io/gitslice/contracts/clientversion"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxReleaseAssetUploadBytes = 512 << 20 // 512 MiB for HTTP streaming upload

var releaseAssetNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,254}$`)

// Service manages slice-scoped versioned releases and downloadable
// binary/archive release assets backed by ObjectStore.
type Service struct {
	Auth        storage.AuthStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Runners     storage.RunnerStore
	Releases    storage.ReleaseStore
	ObjectStore objectstore.Store
	// OnCLIReleaseReady is invoked when a non-draft, non-prerelease gs CLI
	// release on gitslice/cli has its checksums.txt uploaded (the final asset
	// published by release workflows), enabling event-driven runner upgrades.
	OnCLIReleaseReady func(ctx context.Context, tag string)
	// OnSliceEvent is invoked best-effort after a durable release mutation to
	// fan out live slice-scoped events without coupling package release to
	// sibling domain services.
	OnSliceEvent func(ctx context.Context, account, slice, kind, entityID string)
}

func (s *Service) notifyReleaseUpdated(ctx context.Context, rel *corev1.Release) {
	if s == nil || s.OnSliceEvent == nil || rel == nil || rel.GetSlice() == nil {
		return
	}
	s.OnSliceEvent(ctx, rel.GetSlice().GetAccount(), rel.GetSlice().GetSlice(), "release.updated", rel.GetId())
}

const (
	cliReleaseAccount   = "gitslice"
	cliReleaseSlice     = "cli"
	cliReleaseChecksums = "checksums.txt"
)

func (s *Service) maybeNotifyCLIReleaseReady(ctx context.Context, rel *corev1.Release, uploadedAssetName string) {
	if s == nil || s.OnCLIReleaseReady == nil || rel == nil {
		return
	}
	if rel.GetDraft() || rel.GetPrerelease() {
		return
	}
	ref := rel.GetSlice()
	if ref == nil || !strings.EqualFold(strings.TrimSpace(ref.GetAccount()), cliReleaseAccount) || !strings.EqualFold(strings.TrimSpace(ref.GetSlice()), cliReleaseSlice) {
		return
	}
	normTag, ok := clientversion.NormalizeSemver(strings.TrimSpace(rel.GetTagName()))
	if !ok || strings.Contains(normTag, "-") {
		return
	}
	ready := strings.EqualFold(strings.TrimSpace(uploadedAssetName), cliReleaseChecksums)
	if !ready {
		for _, a := range rel.GetAssets() {
			if a != nil && strings.EqualFold(strings.TrimSpace(a.GetName()), cliReleaseChecksums) {
				ready = true
				break
			}
		}
	}
	if !ready {
		return
	}
	s.OnCLIReleaseReady(ctx, normTag)
}

func releaseAssetObjectKey(sha256Hex string) string {
	return "release-assets/" + sha256Hex
}

func (s *Service) CreateRelease(ctx context.Context, req *corev1.CreateReleaseRequest) (*corev1.Release, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	tagName := strings.TrimSpace(req.GetTagName())
	if tagName == "" {
		return nil, status.Error(codes.InvalidArgument, "tag_name is required")
	}
	if err := svckit.ValidateTagName(tagName); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionTag)
	if err != nil {
		return nil, err
	}

	commitID := strings.TrimSpace(req.GetCommitId())
	if commitID == "" && s.Repository != nil {
		if targetRef, rerr := svckit.ResolveSliceTargetRef(ctx, s.Auth, slice, ""); rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				commitID = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}

	storeCtx, tagAttr := svckit.WithCapturedAttribution(ctx, s.Auth, subjectID)
	// Best-effort tag creation when publishing (non-draft) and commit is known.
	if !req.GetDraft() && commitID != "" && s.Slices != nil {
		var version int64
		if slice.Definition != nil {
			version = slice.Definition.Version
		}
		_, _, _ = s.Slices.CreateTag(storeCtx, storage.SliceTag{
			SliceID:           slice.GetId(),
			Name:              tagName,
			CommitID:          commitID,
			DefinitionVersion: version,
			Message:           strings.TrimSpace(req.GetTitle()),
			CreatedBy:         subjectID,
			Attribution:       tagAttr,
		})
	}
	rel, err := s.Releases.CreateRelease(storeCtx, storage.CreateReleaseInput{
		SliceID:         slice.GetId(),
		Slice:           slice.GetRef(),
		TagName:         tagName,
		CommitID:        commitID,
		Title:           req.GetTitle(),
		Body:            req.GetBody(),
		Prerelease:      req.GetPrerelease(),
		Draft:           req.GetDraft(),
		AuthorSubjectID: subjectID,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyReleaseUpdated(ctx, rel)
	if err := s.resolveReleaseUsers(ctx, rel); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return rel, nil
}

func (s *Service) GetRelease(ctx context.Context, req *corev1.GetReleaseRequest) (*corev1.Release, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	var rel *corev1.Release
	var err error
	if strings.TrimSpace(req.GetId()) != "" {
		rel, err = s.Releases.GetRelease(ctx, req.GetId())
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionRead); err != nil {
			return nil, err
		}
	} else {
		if req.GetSlice() == nil || strings.TrimSpace(req.GetTagName()) == "" {
			return nil, status.Error(codes.InvalidArgument, "id or (slice, tag_name) is required")
		}
		slice, serr := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if serr != nil {
			return nil, serr
		}
		rel, err = s.Releases.GetReleaseByTag(ctx, slice.GetId(), req.GetTagName())
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
	}
	if rel.GetDraft() {
		if _, derr := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); derr != nil {
			return nil, status.Error(codes.NotFound, "release not found")
		}
	}
	if err := s.resolveReleaseUsers(ctx, rel); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return rel, nil
}

func (s *Service) ListReleases(ctx context.Context, req *corev1.ListReleasesRequest) (*corev1.ListReleasesResponse, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID := svckit.OptionalSubject(ctx)
	if req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}
	includeDrafts := false
	if req.GetIncludeDrafts() && subjectID != "" {
		if _, derr := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionTag); derr == nil {
			includeDrafts = true
		}
	}
	releases, err := s.Releases.ListReleases(ctx, slice.GetId(), includeDrafts, int(req.GetLimit()))
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := s.resolveReleaseUsers(ctx, releases...); err != nil {
		return nil, svckit.GRPCError(err)
	}
	return &corev1.ListReleasesResponse{Releases: releases}, nil
}

func (s *Service) UpdateRelease(ctx context.Context, req *corev1.UpdateReleaseRequest) (*corev1.Release, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	rel, err := s.Releases.GetRelease(ctx, req.GetId())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag)
	if err != nil {
		return nil, err
	}
	updated, err := s.Releases.UpdateRelease(ctx, storage.UpdateReleaseInput{
		ID:         rel.GetId(),
		Title:      req.Title,
		Body:       req.Body,
		Prerelease: req.Prerelease,
		Draft:      req.Draft,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyReleaseUpdated(ctx, updated)
	if rel.GetDraft() && !updated.GetDraft() && updated.GetCommitId() != "" && s.Slices != nil {
		var version int64
		if slice.Definition != nil {
			version = slice.Definition.Version
		}
		tagCtx, tagAttr := svckit.WithCapturedAttribution(ctx, s.Auth, subjectID)
		_, _, _ = s.Slices.CreateTag(tagCtx, storage.SliceTag{
			SliceID:           slice.GetId(),
			Name:              updated.GetTagName(),
			CommitID:          updated.GetCommitId(),
			DefinitionVersion: version,
			Message:           updated.GetTitle(),
			CreatedBy:         subjectID,
			Attribution:       tagAttr,
		})
	}
	if err := s.resolveReleaseUsers(ctx, updated); err != nil {
		return nil, svckit.GRPCError(err)
	}
	if rel.GetDraft() && !updated.GetDraft() {
		s.maybeNotifyCLIReleaseReady(ctx, updated, "")
	}
	return updated, nil
}

func (s *Service) DeleteRelease(ctx context.Context, req *corev1.DeleteReleaseRequest) (*corev1.Empty, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	rel, err := s.Releases.GetRelease(ctx, req.GetId())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); err != nil {
		return nil, err
	}
	if err := s.Releases.DeleteRelease(ctx, rel.GetId()); err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyReleaseUpdated(ctx, rel)
	return &corev1.Empty{}, nil
}

func (s *Service) UploadReleaseAsset(ctx context.Context, req *corev1.UploadReleaseAssetRequest) (*corev1.ReleaseAsset, error) {
	if s.Releases == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "release asset storage is not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.GetName())
	if !releaseAssetNamePattern.MatchString(name) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid asset name %q", name)
	}
	rel, err := s.Releases.GetRelease(ctx, req.GetReleaseId())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); err != nil {
		return nil, err
	}
	data := req.GetData()
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	objKey := releaseAssetObjectKey(shaHex)
	if err := s.ObjectStore.Put(ctx, objKey, bytes.NewReader(data)); err != nil {
		return nil, svckit.GRPCError(err)
	}
	ct := strings.TrimSpace(req.GetContentType())
	if ct == "" {
		ct = http.DetectContentType(data)
	}
	asset, err := s.Releases.UpsertReleaseAsset(ctx, storage.UpsertReleaseAssetInput{
		ReleaseID:           rel.GetId(),
		Name:                name,
		ContentType:         ct,
		SizeBytes:           int64(len(data)),
		SHA256:              shaHex,
		ObjectKey:           objKey,
		UploadedBySubjectID: subjectID,
	})
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyReleaseUpdated(ctx, rel)
	if s.Auth != nil {
		if u := svckit.NewSubjectDirectory(s.Auth).BestEffortUsername(ctx, subjectID); u != "" {
			asset.UploadedByUsername = u
		}
	}
	s.maybeNotifyCLIReleaseReady(ctx, rel, name)
	return asset, nil
}

func (s *Service) DeleteReleaseAsset(ctx context.Context, req *corev1.DeleteReleaseAssetRequest) (*corev1.Empty, error) {
	if s.Releases == nil {
		return nil, status.Error(codes.Unavailable, "releases are not enabled on this server")
	}
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return nil, err
	}
	rel, err := s.Releases.GetRelease(ctx, req.GetReleaseId())
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); err != nil {
		return nil, err
	}
	if err := s.Releases.DeleteReleaseAsset(ctx, rel.GetId(), req.GetAssetId()); err != nil {
		return nil, svckit.GRPCError(err)
	}
	s.notifyReleaseUpdated(ctx, rel)
	return &corev1.Empty{}, nil
}

// ServeAssetHTTP handles GET and PUT /v1/releases/{release_id}/assets/{name}.
func (s *Service) ServeAssetHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.Releases == nil || s.ObjectStore == nil {
		http.Error(w, "release assets are not enabled", http.StatusServiceUnavailable)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/releases/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[1] != "assets" || parts[0] == "" || parts[2] == "" {
		http.NotFound(w, r)
		return
	}
	releaseID, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, "invalid release id", http.StatusBadRequest)
		return
	}
	assetName, err := url.PathUnescape(parts[2])
	if err != nil || !releaseAssetNamePattern.MatchString(assetName) {
		http.Error(w, "invalid asset name", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	subjectID := svckit.OptionalSubject(ctx)
	rel, err := s.Releases.GetRelease(ctx, releaseID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to load release", http.StatusInternalServerError)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionRead); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if rel.GetDraft() {
			if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		rec, err := s.Releases.GetReleaseAssetByName(ctx, rel.GetId(), assetName)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "failed to load asset", http.StatusInternalServerError)
			return
		}
		rc, err := s.ObjectStore.Get(ctx, rec.ObjectKey, 0, 0)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer rc.Close()
		if r.Method == http.MethodGet {
			_ = s.Releases.IncrementReleaseAssetDownload(ctx, rec.Asset.GetId())
		}
		ct := rec.Asset.GetContentType()
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.FormatInt(rec.Asset.GetSizeBytes(), 10))
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", rec.Asset.GetName()))
		if rec.Asset.GetSha256() != "" {
			w.Header().Set("ETag", `"`+rec.Asset.GetSha256()+`"`)
			w.Header().Set("X-Checksum-SHA256", rec.Asset.GetSha256())
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, rc)
		}

	case http.MethodPut:
		if subjectID == "" {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if _, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, rel.GetSlice(), authz.ActionTag); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		limited := io.LimitReader(r.Body, maxReleaseAssetUploadBytes+1)
		var buf bytes.Buffer
		hasher := sha256.New()
		n, err := io.Copy(io.MultiWriter(&buf, hasher), limited)
		if err != nil {
			http.Error(w, "failed to read asset body", http.StatusBadRequest)
			return
		}
		if n > maxReleaseAssetUploadBytes {
			http.Error(w, "asset exceeds 512 MiB limit", http.StatusRequestEntityTooLarge)
			return
		}
		shaHex := hex.EncodeToString(hasher.Sum(nil))
		objKey := releaseAssetObjectKey(shaHex)
		if err := s.ObjectStore.Put(ctx, objKey, bytes.NewReader(buf.Bytes())); err != nil {
			http.Error(w, "failed to store asset", http.StatusInternalServerError)
			return
		}
		ct := strings.TrimSpace(r.Header.Get("Content-Type"))
		if ct == "" {
			ct = http.DetectContentType(buf.Bytes())
		}
		if _, err := s.Releases.UpsertReleaseAsset(ctx, storage.UpsertReleaseAssetInput{
			ReleaseID:           rel.GetId(),
			Name:                assetName,
			ContentType:         ct,
			SizeBytes:           n,
			SHA256:              shaHex,
			ObjectKey:           objKey,
			UploadedBySubjectID: subjectID,
		}); err != nil {
			http.Error(w, "failed to record asset", http.StatusInternalServerError)
			return
		}
		s.notifyReleaseUpdated(ctx, rel)
		s.maybeNotifyCLIReleaseReady(ctx, rel, assetName)
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Service) resolveReleaseUsers(ctx context.Context, releases ...*corev1.Release) error {
	if len(releases) == 0 {
		return nil
	}
	var subjectIDs []string
	var attrs []*corev1.ActorAttribution
	for _, rel := range releases {
		if rel == nil {
			continue
		}
		subjectIDs = append(subjectIDs, rel.AuthorSubjectId)
		if rel.Attribution != nil {
			attrs = append(attrs, rel.Attribution)
		}
		for _, a := range rel.Assets {
			if a != nil {
				subjectIDs = append(subjectIDs, a.UploadedBySubjectId)
			}
		}
	}
	if s.Auth != nil {
		usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, subjectIDs...)
		if err != nil {
			return err
		}
		for _, rel := range releases {
			if rel == nil {
				continue
			}
			if u := usernames[strings.TrimSpace(rel.AuthorSubjectId)]; u != "" {
				rel.AuthorUsername = u
			}
			for _, a := range rel.Assets {
				if a == nil {
					continue
				}
				if u := usernames[strings.TrimSpace(a.UploadedBySubjectId)]; u != "" {
					a.UploadedByUsername = u
				}
			}
		}
	}
	return svckit.EnrichActorAttributions(ctx, s.Auth, s.Runners, attrs...)
}
