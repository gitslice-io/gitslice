package memory

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

type ReleaseStore struct {
	b *backend
}

type memReleaseRecord struct {
	sliceID string
	release *corev1.Release
}

func releaseAssetDownloadURL(releaseID, name string) string {
	return "/v1/releases/" + url.PathEscape(releaseID) + "/assets/" + url.PathEscape(name)
}

func (s *ReleaseStore) CreateRelease(ctx context.Context, in storage.CreateReleaseInput) (*corev1.Release, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	sliceID := strings.TrimSpace(in.SliceID)
	tagName := strings.TrimSpace(in.TagName)
	author := strings.TrimSpace(in.AuthorSubjectID)
	if sliceID == "" || in.Slice == nil || tagName == "" || author == "" {
		return nil, storage.ErrInvalid
	}
	if s.b.releases == nil {
		s.b.releases = make(map[string]*memReleaseRecord)
	}
	for _, rec := range s.b.releases {
		if rec.sliceID == sliceID && rec.release.TagName == tagName {
			return nil, storage.ErrConflict
		}
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = tagName
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	attr := s.b.resolveAttributionLocked(ctx, author)
	rel := &corev1.Release{
		Id:              s.b.nextIDLocked("rel"),
		Slice:           cloneSliceRef(in.Slice),
		TagName:         tagName,
		CommitId:        strings.TrimSpace(in.CommitID),
		Title:           title,
		Body:            strings.TrimSpace(in.Body),
		Prerelease:      in.Prerelease,
		Draft:           in.Draft,
		AuthorSubjectId: author,
		Attribution:     attr.ToProto(),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if !in.Draft {
		rel.PublishedAt = now
	}
	s.b.releases[rel.Id] = &memReleaseRecord{sliceID: sliceID, release: rel}
	return s.cloneReleaseLocked(rel), nil
}

func (s *ReleaseStore) cloneReleaseLocked(rel *corev1.Release) *corev1.Release {
	out := proto.Clone(rel).(*corev1.Release)
	out.Assets = nil
	for _, rec := range s.b.releaseAssets[rel.Id] {
		out.Assets = append(out.Assets, proto.Clone(rec.Asset).(*corev1.ReleaseAsset))
	}
	sort.Slice(out.Assets, func(i, j int) bool { return out.Assets[i].Name < out.Assets[j].Name })
	return out
}

func (s *ReleaseStore) GetRelease(_ context.Context, id string) (*corev1.Release, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.releases[strings.TrimSpace(id)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	return s.cloneReleaseLocked(rec.release), nil
}

func (s *ReleaseStore) GetReleaseByTag(_ context.Context, sliceID, tagName string) (*corev1.Release, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, rec := range s.b.releases {
		if rec.sliceID == strings.TrimSpace(sliceID) && rec.release.TagName == strings.TrimSpace(tagName) {
			return s.cloneReleaseLocked(rec.release), nil
		}
	}
	return nil, storage.ErrNotFound
}

func (s *ReleaseStore) ListReleases(_ context.Context, sliceID string, includeDrafts bool, limit int) ([]*corev1.Release, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var out []*corev1.Release
	for _, rec := range s.b.releases {
		if rec.sliceID != strings.TrimSpace(sliceID) {
			continue
		}
		if !includeDrafts && rec.release.Draft {
			continue
		}
		out = append(out, s.cloneReleaseLocked(rec.release))
	}
	sort.Slice(out, func(i, j int) bool {
		ti := out[i].PublishedAt
		if ti == "" {
			ti = out[i].CreatedAt
		}
		tj := out[j].PublishedAt
		if tj == "" {
			tj = out[j].CreatedAt
		}
		if ti != tj {
			return ti > tj
		}
		return out[i].Id > out[j].Id
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *ReleaseStore) UpdateRelease(_ context.Context, in storage.UpdateReleaseInput) (*corev1.Release, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.releases[strings.TrimSpace(in.ID)]
	if rec == nil {
		return nil, storage.ErrNotFound
	}
	rel := rec.release
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return nil, storage.ErrInvalid
		}
		rel.Title = t
	}
	if in.Body != nil {
		rel.Body = strings.TrimSpace(*in.Body)
	}
	if in.Prerelease != nil {
		rel.Prerelease = *in.Prerelease
	}
	if in.Draft != nil {
		rel.Draft = *in.Draft
		if !rel.Draft && rel.PublishedAt == "" {
			rel.PublishedAt = now
		}
	}
	rel.UpdatedAt = now
	return s.cloneReleaseLocked(rel), nil
}

func (s *ReleaseStore) DeleteRelease(_ context.Context, id string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	id = strings.TrimSpace(id)
	if _, ok := s.b.releases[id]; !ok {
		return storage.ErrNotFound
	}
	delete(s.b.releases, id)
	delete(s.b.releaseAssets, id)
	return nil
}

func (s *ReleaseStore) UpsertReleaseAsset(_ context.Context, in storage.UpsertReleaseAssetInput) (*corev1.ReleaseAsset, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	releaseID := strings.TrimSpace(in.ReleaseID)
	name := strings.TrimSpace(in.Name)
	if s.b.releases[releaseID] == nil {
		return nil, storage.ErrNotFound
	}
	if name == "" || strings.TrimSpace(in.ObjectKey) == "" {
		return nil, storage.ErrInvalid
	}
	ct := strings.TrimSpace(in.ContentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	if s.b.releaseAssets == nil {
		s.b.releaseAssets = make(map[string][]*storage.ReleaseAssetRecord)
	}
	for _, existing := range s.b.releaseAssets[releaseID] {
		if existing.Asset.Name == name {
			existing.Asset.ContentType = ct
			existing.Asset.SizeBytes = in.SizeBytes
			existing.Asset.Sha256 = in.SHA256
			existing.Asset.UploadedBySubjectId = in.UploadedBySubjectID
			existing.Asset.CreatedAt = now
			existing.ObjectKey = in.ObjectKey
			return proto.Clone(existing.Asset).(*corev1.ReleaseAsset), nil
		}
	}
	asset := &corev1.ReleaseAsset{
		Id:                  s.b.nextIDLocked("ras"),
		ReleaseId:           releaseID,
		Name:                name,
		ContentType:         ct,
		SizeBytes:           in.SizeBytes,
		Sha256:              in.SHA256,
		UploadedBySubjectId: in.UploadedBySubjectID,
		CreatedAt:           now,
		DownloadUrl:         releaseAssetDownloadURL(releaseID, name),
	}
	s.b.releaseAssets[releaseID] = append(s.b.releaseAssets[releaseID], &storage.ReleaseAssetRecord{
		Asset:     asset,
		ObjectKey: in.ObjectKey,
	})
	return proto.Clone(asset).(*corev1.ReleaseAsset), nil
}

func (s *ReleaseStore) GetReleaseAssetByName(_ context.Context, releaseID, name string) (*storage.ReleaseAssetRecord, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, rec := range s.b.releaseAssets[strings.TrimSpace(releaseID)] {
		if rec.Asset.Name == strings.TrimSpace(name) {
			return &storage.ReleaseAssetRecord{
				Asset:     proto.Clone(rec.Asset).(*corev1.ReleaseAsset),
				ObjectKey: rec.ObjectKey,
			}, nil
		}
	}
	return nil, storage.ErrNotFound
}

func (s *ReleaseStore) IncrementReleaseAssetDownload(_ context.Context, assetID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, list := range s.b.releaseAssets {
		for _, rec := range list {
			if rec.Asset.Id == strings.TrimSpace(assetID) {
				rec.Asset.DownloadCount++
				return nil
			}
		}
	}
	return nil
}

func (s *ReleaseStore) DeleteReleaseAsset(_ context.Context, releaseID, assetID string) error {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	list := s.b.releaseAssets[strings.TrimSpace(releaseID)]
	kept := list[:0]
	found := false
	for _, rec := range list {
		if rec.Asset.Id == strings.TrimSpace(assetID) {
			found = true
			continue
		}
		kept = append(kept, rec)
	}
	if !found {
		return storage.ErrNotFound
	}
	s.b.releaseAssets[strings.TrimSpace(releaseID)] = kept
	return nil
}
