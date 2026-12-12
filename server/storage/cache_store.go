package storage

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	// CacheScopeMain is the shared landed build-cache namespace for a slice.
	CacheScopeMain = "main"
	// CacheScopeDraftPrefix prefixes isolated per-changeset draft cache scopes.
	CacheScopeDraftPrefix = "draft:"

	// DefaultCacheRetentionSeconds is the default snapshot TTL (7 days).
	DefaultCacheRetentionSeconds int64 = 7 * 24 * 3600
	// MaxCacheRetentionSeconds is the maximum allowed snapshot TTL (365 days).
	MaxCacheRetentionSeconds int64 = 365 * 24 * 3600
	// DefaultCacheMaxSnapshots is the default per-(slice, mount, scope) snapshot cap.
	DefaultCacheMaxSnapshots = 20
	// MaxCacheSnapshotsLimit is the upper bound for max_snapshots.
	MaxCacheSnapshotsLimit = 1000
)

// ResolveCacheInput specifies parameters for resolving the best matching live
// warm build-cache snapshot.
type ResolveCacheInput struct {
	SliceID      string
	MountName    string
	Key          string
	FallbackKeys []string
	// Scopes lists allowed isolation scopes in exact-match priority order
	// (e.g. ["main"] or ["draft:cs_1", "main"]).
	Scopes []string
	Now    time.Time
}

// ResolveCacheResult describes a ResolveCache lookup outcome.
type ResolveCacheResult struct {
	Hit                   bool
	ExactMatch            bool
	MatchedKey            string
	MatchedFallbackPrefix string
	Snapshot              *corev1.CacheSnapshot
}

// CommitCacheSnapshotInput records a new warm build-cache snapshot and triggers
// TTL expiration pruning and max_snapshots eviction for (SliceID, MountName, Scope).
type CommitCacheSnapshotInput struct {
	Account            string
	SliceID            string
	Slice              *corev1.SliceRef
	MountName          string
	Key                string
	Scope              string
	RootTreeID         string
	TotalBytes         int64
	FileCount          int64
	RetentionSeconds   int64
	MaxSnapshots       int
	ChangesetID        string
	CreatedBySubjectID string
	Now                time.Time
}

// CommitCacheSnapshotResult returns the committed snapshot and pruning counts.
type CommitCacheSnapshotResult struct {
	Snapshot             *corev1.CacheSnapshot
	PrunedExpiredCount   int32
	EvictedOverflowCount int32
}

// ListCacheSnapshotsFilter filters build-cache snapshots within a slice.
type ListCacheSnapshotsFilter struct {
	SliceID        string
	MountName      string
	Scope          string
	Limit          int
	IncludeExpired bool
	Now            time.Time
}

// CacheStore persists ephemeral warm build-cache snapshots (RFC 45).
type CacheStore interface {
	ResolveCache(ctx context.Context, in ResolveCacheInput) (ResolveCacheResult, error)
	CommitCacheSnapshot(ctx context.Context, in CommitCacheSnapshotInput) (CommitCacheSnapshotResult, error)
	GetCacheSnapshot(ctx context.Context, sliceID, snapshotID string) (*corev1.CacheSnapshot, error)
	ListCacheSnapshots(ctx context.Context, filter ListCacheSnapshotsFilter) ([]*corev1.CacheSnapshot, error)
	DeleteCacheSnapshot(ctx context.Context, sliceID, snapshotID string) error
	// ListLiveCacheRootTrees returns distinct root_tree_ids of all live
	// (non-expired) build-cache snapshots for object-store GC reachability.
	ListLiveCacheRootTrees(ctx context.Context, now time.Time) ([]string, error)
}
