package storage

import (
	"context"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type CreateReleaseInput struct {
	SliceID         string
	Slice           *corev1.SliceRef
	TagName         string
	CommitID        string
	Title           string
	Body            string
	Prerelease      bool
	Draft           bool
	AuthorSubjectID string
}

type UpdateReleaseInput struct {
	ID         string
	Title      *string
	Body       *string
	Prerelease *bool
	Draft      *bool
}

type UpsertReleaseAssetInput struct {
	ReleaseID           string
	Name                string
	ContentType         string
	SizeBytes           int64
	SHA256              string
	ObjectKey           string
	UploadedBySubjectID string
}

type ReleaseAssetRecord struct {
	Asset     *corev1.ReleaseAsset
	ObjectKey string
}

// ReleaseStore persists slice-scoped releases and downloadable release assets.
type ReleaseStore interface {
	CreateRelease(ctx context.Context, in CreateReleaseInput) (*corev1.Release, error)
	GetRelease(ctx context.Context, id string) (*corev1.Release, error)
	GetReleaseByTag(ctx context.Context, sliceID, tagName string) (*corev1.Release, error)
	ListReleases(ctx context.Context, sliceID string, includeDrafts bool, limit int) ([]*corev1.Release, error)
	UpdateRelease(ctx context.Context, in UpdateReleaseInput) (*corev1.Release, error)
	DeleteRelease(ctx context.Context, id string) error
	UpsertReleaseAsset(ctx context.Context, in UpsertReleaseAssetInput) (*corev1.ReleaseAsset, error)
	GetReleaseAssetByName(ctx context.Context, releaseID, name string) (*ReleaseAssetRecord, error)
	IncrementReleaseAssetDownload(ctx context.Context, assetID string) error
	DeleteReleaseAsset(ctx context.Context, releaseID, assetID string) error
}
