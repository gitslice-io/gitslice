package memory

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

// CacheStore is an in-memory implementation of storage.CacheStore.
type CacheStore struct {
	b *backend
}

type memCacheSnapshot struct {
	seq            int64
	sliceID        string
	createdAt      time.Time
	expiresAt      time.Time
	lastAccessedAt time.Time
	snapshot       *corev1.CacheSnapshot
}

var _ storage.CacheStore = (*CacheStore)(nil)

func effectiveCacheNow(now time.Time) time.Time {
	if now.IsZero() {
		now = time.Now()
	}
	return now.UTC().Truncate(time.Microsecond)
}

func formatCacheTime(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func compareMemSnapshotsNewestFirst(a, b *memCacheSnapshot) bool {
	if !a.createdAt.Equal(b.createdAt) {
		return a.createdAt.After(b.createdAt)
	}
	if a.seq != b.seq {
		return a.seq > b.seq
	}
	return a.snapshot.GetId() > b.snapshot.GetId()
}

func (s *CacheStore) ResolveCache(_ context.Context, in storage.ResolveCacheInput) (storage.ResolveCacheResult, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	mountName := strings.TrimSpace(in.MountName)
	key := strings.TrimSpace(in.Key)
	if sliceID == "" || mountName == "" || key == "" || len(in.Scopes) == 0 {
		return storage.ResolveCacheResult{}, storage.ErrInvalid
	}
	now := effectiveCacheNow(in.Now)

	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	// Pass 1: exact key match in scope priority order (e.g., own draft first, then main).
	for _, rawScope := range in.Scopes {
		scope := strings.TrimSpace(rawScope)
		if scope == "" {
			continue
		}
		var best *memCacheSnapshot
		for _, rec := range s.b.cacheSnapshots {
			if rec.sliceID != sliceID || rec.snapshot.MountName != mountName || rec.snapshot.Scope != scope {
				continue
			}
			if !rec.expiresAt.After(now) {
				continue
			}
			if rec.snapshot.Key != key {
				continue
			}
			if best == nil || compareMemSnapshotsNewestFirst(rec, best) {
				best = rec
			}
		}
		if best != nil {
			best.lastAccessedAt = now
			best.snapshot.LastAccessedAt = formatCacheTime(now)
			return storage.ResolveCacheResult{
				Hit:        true,
				ExactMatch: true,
				MatchedKey: best.snapshot.Key,
				Snapshot:   proto.Clone(best.snapshot).(*corev1.CacheSnapshot),
			}, nil
		}
	}

	// Pass 2: fallback key prefix match in order; newest live snapshot across allowed scopes wins.
	allowedScopes := make(map[string]struct{}, len(in.Scopes))
	for _, rawScope := range in.Scopes {
		if sc := strings.TrimSpace(rawScope); sc != "" {
			allowedScopes[sc] = struct{}{}
		}
	}
	for _, rawPrefix := range in.FallbackKeys {
		prefix := strings.TrimSpace(rawPrefix)
		if prefix == "" {
			continue
		}
		var best *memCacheSnapshot
		for _, rec := range s.b.cacheSnapshots {
			if rec.sliceID != sliceID || rec.snapshot.MountName != mountName {
				continue
			}
			if _, ok := allowedScopes[rec.snapshot.Scope]; !ok {
				continue
			}
			if !rec.expiresAt.After(now) {
				continue
			}
			if !strings.HasPrefix(rec.snapshot.Key, prefix) {
				continue
			}
			if best == nil || compareMemSnapshotsNewestFirst(rec, best) {
				best = rec
			}
		}
		if best != nil {
			best.lastAccessedAt = now
			best.snapshot.LastAccessedAt = formatCacheTime(now)
			return storage.ResolveCacheResult{
				Hit:                   true,
				ExactMatch:            false,
				MatchedKey:            best.snapshot.Key,
				MatchedFallbackPrefix: prefix,
				Snapshot:              proto.Clone(best.snapshot).(*corev1.CacheSnapshot),
			}, nil
		}
	}

	return storage.ResolveCacheResult{Hit: false}, nil
}

func (s *CacheStore) CommitCacheSnapshot(_ context.Context, in storage.CommitCacheSnapshotInput) (storage.CommitCacheSnapshotResult, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	mountName := strings.TrimSpace(in.MountName)
	key := strings.TrimSpace(in.Key)
	scope := strings.TrimSpace(in.Scope)
	rootTreeID := strings.TrimSpace(in.RootTreeID)
	if sliceID == "" || mountName == "" || key == "" || scope == "" || rootTreeID == "" {
		return storage.CommitCacheSnapshotResult{}, storage.ErrInvalid
	}
	if in.TotalBytes < 0 || in.FileCount < 0 {
		return storage.CommitCacheSnapshotResult{}, storage.ErrInvalid
	}

	retentionSecs := in.RetentionSeconds
	if retentionSecs <= 0 {
		retentionSecs = storage.DefaultCacheRetentionSeconds
	}
	if retentionSecs > storage.MaxCacheRetentionSeconds {
		return storage.CommitCacheSnapshotResult{}, storage.ErrInvalid
	}

	maxSnapshots := in.MaxSnapshots
	if maxSnapshots <= 0 {
		maxSnapshots = storage.DefaultCacheMaxSnapshots
	}
	if maxSnapshots > storage.MaxCacheSnapshotsLimit {
		return storage.CommitCacheSnapshotResult{}, storage.ErrInvalid
	}

	now := effectiveCacheNow(in.Now)
	expiresAt := now.Add(time.Duration(retentionSecs) * time.Second)
	nowStr := formatCacheTime(now)

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.cacheSnapshots == nil {
		s.b.cacheSnapshots = make(map[string]*memCacheSnapshot)
	}

	id := s.b.nextIDLocked("cache")
	seq := s.b.next
	snap := &corev1.CacheSnapshot{
		Id:                 id,
		Account:            strings.TrimSpace(in.Account),
		Slice:              cloneSliceRef(in.Slice),
		SliceId:            sliceID,
		MountName:          mountName,
		Key:                key,
		Scope:              scope,
		RootTreeId:         rootTreeID,
		TotalBytes:         in.TotalBytes,
		FileCount:          in.FileCount,
		RetentionSeconds:   retentionSecs,
		ExpiresAt:          formatCacheTime(expiresAt),
		CreatedBySubjectId: strings.TrimSpace(in.CreatedBySubjectID),
		CreatedAt:          nowStr,
		LastAccessedAt:     nowStr,
		ChangesetId:        strings.TrimSpace(in.ChangesetID),
	}
	s.b.cacheSnapshots[id] = &memCacheSnapshot{
		seq:            seq,
		sliceID:        sliceID,
		createdAt:      now,
		expiresAt:      expiresAt,
		lastAccessedAt: now,
		snapshot:       snap,
	}

	// Prune expired snapshots and collect remaining live snapshots in this bucket.
	var prunedExpired int32
	var live []*memCacheSnapshot
	for snapID, rec := range s.b.cacheSnapshots {
		if rec.sliceID != sliceID || rec.snapshot.MountName != mountName || rec.snapshot.Scope != scope {
			continue
		}
		if !rec.expiresAt.After(now) {
			delete(s.b.cacheSnapshots, snapID)
			prunedExpired++
			continue
		}
		live = append(live, rec)
	}

	// Evict oldest snapshots beyond max_snapshots.
	var evictedOverflow int32
	if len(live) > maxSnapshots {
		sort.Slice(live, func(i, j int) bool {
			return compareMemSnapshotsNewestFirst(live[i], live[j])
		})
		for _, victim := range live[maxSnapshots:] {
			delete(s.b.cacheSnapshots, victim.snapshot.Id)
			evictedOverflow++
		}
	}

	return storage.CommitCacheSnapshotResult{
		Snapshot:             proto.Clone(snap).(*corev1.CacheSnapshot),
		PrunedExpiredCount:   prunedExpired,
		EvictedOverflowCount: evictedOverflow,
	}, nil
}

func (s *CacheStore) GetCacheSnapshot(_ context.Context, sliceID, snapshotID string) (*corev1.CacheSnapshot, error) {
	sliceID = strings.TrimSpace(sliceID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sliceID == "" || snapshotID == "" {
		return nil, storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.cacheSnapshots[snapshotID]
	if rec == nil || rec.sliceID != sliceID {
		return nil, storage.ErrNotFound
	}
	return proto.Clone(rec.snapshot).(*corev1.CacheSnapshot), nil
}

func (s *CacheStore) ListCacheSnapshots(_ context.Context, filter storage.ListCacheSnapshotsFilter) ([]*corev1.CacheSnapshot, error) {
	sliceID := strings.TrimSpace(filter.SliceID)
	if sliceID == "" {
		return nil, storage.ErrInvalid
	}
	mountName := strings.TrimSpace(filter.MountName)
	scope := strings.TrimSpace(filter.Scope)
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	now := effectiveCacheNow(filter.Now)

	s.b.mu.Lock()
	defer s.b.mu.Unlock()

	var matched []*memCacheSnapshot
	for _, rec := range s.b.cacheSnapshots {
		if rec.sliceID != sliceID {
			continue
		}
		if mountName != "" && rec.snapshot.MountName != mountName {
			continue
		}
		if scope != "" && rec.snapshot.Scope != scope {
			continue
		}
		if !filter.IncludeExpired && !rec.expiresAt.After(now) {
			continue
		}
		matched = append(matched, rec)
	}
	sort.Slice(matched, func(i, j int) bool {
		return compareMemSnapshotsNewestFirst(matched[i], matched[j])
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([]*corev1.CacheSnapshot, 0, len(matched))
	for _, rec := range matched {
		out = append(out, proto.Clone(rec.snapshot).(*corev1.CacheSnapshot))
	}
	return out, nil
}

func (s *CacheStore) DeleteCacheSnapshot(_ context.Context, sliceID, snapshotID string) error {
	sliceID = strings.TrimSpace(sliceID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sliceID == "" || snapshotID == "" {
		return storage.ErrInvalid
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	rec := s.b.cacheSnapshots[snapshotID]
	if rec == nil || rec.sliceID != sliceID {
		return storage.ErrNotFound
	}
	delete(s.b.cacheSnapshots, snapshotID)
	return nil
}

func (s *CacheStore) ListLiveCacheRootTrees(_ context.Context, now time.Time) ([]string, error) {
	t := effectiveCacheNow(now)
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	seen := make(map[string]struct{})
	var out []string
	for _, rec := range s.b.cacheSnapshots {
		if !rec.expiresAt.After(t) {
			continue
		}
		treeID := rec.snapshot.RootTreeId
		if treeID == "" {
			continue
		}
		if _, dup := seen[treeID]; dup {
			continue
		}
		seen[treeID] = struct{}{}
		out = append(out, treeID)
	}
	sort.Strings(out)
	return out, nil
}
