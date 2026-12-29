package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// CacheStore implements storage.CacheStore backed by PostgreSQL or MySQL/TiDB.
type CacheStore struct {
	db       *sql.DB
	readPool *sql.DB
}

func (s *CacheStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

const cacheSnapshotSelectColumns = `
	id, account, slice_id, slice_name, mount_name, cache_key, scope,
	root_tree_id, total_bytes, file_count, retention_seconds, expires_at,
	changeset_id, created_by_subject_id, created_at, last_accessed_at
`

func effectiveSQLCacheNow(now time.Time) time.Time {
	if now.IsZero() {
		now = time.Now()
	}
	return now.UTC().Truncate(time.Microsecond)
}

func scanCacheSnapshotRow(row scanner) (*corev1.CacheSnapshot, error) {
	var snap corev1.CacheSnapshot
	var sliceName string
	var expiresAt, createdAt, lastAccessedAt time.Time
	if err := row.Scan(
		&snap.Id, &snap.Account, &snap.SliceId, &sliceName, &snap.MountName, &snap.Key, &snap.Scope,
		&snap.RootTreeId, &snap.TotalBytes, &snap.FileCount, &snap.RetentionSeconds, &expiresAt,
		&snap.ChangesetId, &snap.CreatedBySubjectId, &createdAt, &lastAccessedAt,
	); err != nil {
		return nil, err
	}
	if sliceName != "" {
		snap.Slice = &corev1.SliceRef{Account: snap.Account, Slice: sliceName}
	}
	snap.ExpiresAt = formatTime(expiresAt)
	snap.CreatedAt = formatTime(createdAt)
	snap.LastAccessedAt = formatTime(lastAccessedAt)
	return &snap, nil
}

func (s *CacheStore) ResolveCache(ctx context.Context, in storage.ResolveCacheInput) (storage.ResolveCacheResult, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	mountName := strings.TrimSpace(in.MountName)
	key := strings.TrimSpace(in.Key)
	if sliceID == "" || mountName == "" || key == "" || len(in.Scopes) == 0 {
		return storage.ResolveCacheResult{}, fmt.Errorf("%w: slice_id, mount_name, key, and scopes are required", ErrInvalid)
	}
	now := effectiveSQLCacheNow(in.Now)

	scopes := make([]string, 0, len(in.Scopes))
	for _, sc := range in.Scopes {
		if trimmed := strings.TrimSpace(sc); trimmed != "" {
			scopes = append(scopes, trimmed)
		}
	}
	if len(scopes) == 0 {
		return storage.ResolveCacheResult{}, fmt.Errorf("%w: at least one scope is required", ErrInvalid)
	}

	// Pass 1: exact key match in scope priority order.
	for _, scope := range scopes {
		snap, err := scanCacheSnapshotRow(s.readDB().QueryRowContext(ctx, `
			select `+cacheSnapshotSelectColumns+`
			from build_cache_snapshots
			where slice_id = $1
			  and mount_name = $2
			  and scope = $3
			  and cache_key = $4
			  and expires_at > $5
			order by created_at desc, id desc
			limit 1
		`, sliceID, mountName, scope, key, now))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return storage.ResolveCacheResult{}, err
		}
		s.touchLastAccessed(ctx, snap, now)
		return storage.ResolveCacheResult{
			Hit:        true,
			ExactMatch: true,
			MatchedKey: snap.GetKey(),
			Snapshot:   snap,
		}, nil
	}

	// Pass 2: fallback key prefix match in order; newest live snapshot across allowed scopes wins.
	scopePlaceholders, scopeArgs := inClauseStrings(4, scopes)
	for _, rawPrefix := range in.FallbackKeys {
		prefix := strings.TrimSpace(rawPrefix)
		if prefix == "" {
			continue
		}
		args := make([]any, 0, 4+len(scopeArgs))
		args = append(args, sliceID, mountName, escapeLikePrefix(prefix)+"%")
		args = append(args, scopeArgs...)
		args = append(args, now)
		nowArgIdx := len(args)

		query := fmt.Sprintf(`
			select %s
			from build_cache_snapshots
			where slice_id = $1
			  and mount_name = $2
			  and cache_key like $3 escape '\'
			  and scope in (%s)
			  and expires_at > $%d
			order by created_at desc, id desc
			limit 1
		`, cacheSnapshotSelectColumns, scopePlaceholders, nowArgIdx)

		snap, err := scanCacheSnapshotRow(s.readDB().QueryRowContext(ctx, query, args...))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return storage.ResolveCacheResult{}, err
		}
		s.touchLastAccessed(ctx, snap, now)
		return storage.ResolveCacheResult{
			Hit:                   true,
			ExactMatch:            false,
			MatchedKey:            snap.GetKey(),
			MatchedFallbackPrefix: prefix,
			Snapshot:              snap,
		}, nil
	}

	return storage.ResolveCacheResult{Hit: false}, nil
}

func (s *CacheStore) touchLastAccessed(ctx context.Context, snap *corev1.CacheSnapshot, now time.Time) {
	if snap == nil || snap.GetId() == "" {
		return
	}
	if _, err := s.db.ExecContext(ctx, `
		update build_cache_snapshots
		set last_accessed_at = $1
		where id = $2
	`, now, snap.GetId()); err == nil {
		snap.LastAccessedAt = formatTime(now)
	}
}

func (s *CacheStore) CommitCacheSnapshot(ctx context.Context, in storage.CommitCacheSnapshotInput) (storage.CommitCacheSnapshotResult, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	mountName := strings.TrimSpace(in.MountName)
	key := strings.TrimSpace(in.Key)
	scope := strings.TrimSpace(in.Scope)
	rootTreeID := strings.TrimSpace(in.RootTreeID)
	if sliceID == "" || mountName == "" || key == "" || scope == "" || rootTreeID == "" {
		return storage.CommitCacheSnapshotResult{}, fmt.Errorf("%w: slice_id, mount_name, key, scope, and root_tree_id are required", ErrInvalid)
	}
	if in.TotalBytes < 0 || in.FileCount < 0 {
		return storage.CommitCacheSnapshotResult{}, fmt.Errorf("%w: total_bytes and file_count must be non-negative", ErrInvalid)
	}

	retentionSecs := in.RetentionSeconds
	if retentionSecs <= 0 {
		retentionSecs = storage.DefaultCacheRetentionSeconds
	}
	if retentionSecs > storage.MaxCacheRetentionSeconds {
		return storage.CommitCacheSnapshotResult{}, fmt.Errorf("%w: retention_seconds exceeds maximum", ErrInvalid)
	}

	maxSnapshots := in.MaxSnapshots
	if maxSnapshots <= 0 {
		maxSnapshots = storage.DefaultCacheMaxSnapshots
	}
	if maxSnapshots > storage.MaxCacheSnapshotsLimit {
		return storage.CommitCacheSnapshotResult{}, fmt.Errorf("%w: max_snapshots exceeds maximum", ErrInvalid)
	}

	sliceName := ""
	if in.Slice != nil {
		sliceName = strings.TrimSpace(in.Slice.GetSlice())
	}
	id, err := objectid.RandomID("cache")
	if err != nil {
		return storage.CommitCacheSnapshotResult{}, err
	}
	now := effectiveSQLCacheNow(in.Now)
	expiresAt := now.Add(time.Duration(retentionSecs) * time.Second)

	return inTx(ctx, s.db, func(tx *sql.Tx) (storage.CommitCacheSnapshotResult, error) {
		if _, err := tx.ExecContext(ctx, `
			insert into build_cache_snapshots(
				id, account, slice_id, slice_name, mount_name, cache_key, scope,
				root_tree_id, total_bytes, file_count, retention_seconds, expires_at,
				changeset_id, created_by_subject_id, created_at, last_accessed_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $15)
		`, id, strings.TrimSpace(in.Account), sliceID, sliceName, mountName, key, scope,
			rootTreeID, in.TotalBytes, in.FileCount, retentionSecs, expiresAt,
			strings.TrimSpace(in.ChangesetID), strings.TrimSpace(in.CreatedBySubjectID), now); err != nil {
			return storage.CommitCacheSnapshotResult{}, err
		}

		// Prune expired snapshots for this (slice_id, mount_name, scope).
		expRes, err := tx.ExecContext(ctx, `
			delete from build_cache_snapshots
			where slice_id = $1
			  and mount_name = $2
			  and scope = $3
			  and expires_at <= $4
		`, sliceID, mountName, scope, now)
		if err != nil {
			return storage.CommitCacheSnapshotResult{}, err
		}
		prunedExpired, _ := expRes.RowsAffected()

		// Enforce max_snapshots by selecting live IDs newest-first and deleting
		// overflow IDs in a portable way (avoids MySQL Error 1093 subquery restriction).
		liveIDs, err := querySlice(ctx, tx, scanString, `
			select id
			from build_cache_snapshots
			where slice_id = $1
			  and mount_name = $2
			  and scope = $3
			  and expires_at > $4
			order by created_at desc, id desc
		`, sliceID, mountName, scope, now)
		if err != nil {
			return storage.CommitCacheSnapshotResult{}, err
		}

		var evictedOverflow int64
		if len(liveIDs) > maxSnapshots {
			victims := liveIDs[maxSnapshots:]
			placeholders, victimArgs := inClauseStrings(1, victims)
			evRes, err := tx.ExecContext(ctx, `delete from build_cache_snapshots where id in (`+placeholders+`)`, victimArgs...)
			if err != nil {
				return storage.CommitCacheSnapshotResult{}, err
			}
			evictedOverflow, _ = evRes.RowsAffected()
		}

		snap, err := scanCacheSnapshotRow(tx.QueryRowContext(ctx, `
			select `+cacheSnapshotSelectColumns+`
			from build_cache_snapshots
			where id = $1
		`, id))
		if err != nil {
			return storage.CommitCacheSnapshotResult{}, err
		}
		return storage.CommitCacheSnapshotResult{
			Snapshot:             snap,
			PrunedExpiredCount:   int32(prunedExpired),
			EvictedOverflowCount: int32(evictedOverflow),
		}, nil
	})
}

func (s *CacheStore) GetCacheSnapshot(ctx context.Context, sliceID, snapshotID string) (*corev1.CacheSnapshot, error) {
	sliceID = strings.TrimSpace(sliceID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sliceID == "" || snapshotID == "" {
		return nil, fmt.Errorf("%w: slice_id and snapshot_id are required", ErrInvalid)
	}
	snap, err := scanCacheSnapshotRow(s.readDB().QueryRowContext(ctx, `
		select `+cacheSnapshotSelectColumns+`
		from build_cache_snapshots
		where slice_id = $1 and id = $2
	`, sliceID, snapshotID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return snap, err
}

func (s *CacheStore) ListCacheSnapshots(ctx context.Context, filter storage.ListCacheSnapshotsFilter) ([]*corev1.CacheSnapshot, error) {
	sliceID := strings.TrimSpace(filter.SliceID)
	if sliceID == "" {
		return nil, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	now := effectiveSQLCacheNow(filter.Now)

	whereParts := []string{"slice_id = $1"}
	args := []any{sliceID}
	if mountName := strings.TrimSpace(filter.MountName); mountName != "" {
		args = append(args, mountName)
		whereParts = append(whereParts, fmt.Sprintf("mount_name = $%d", len(args)))
	}
	if scope := strings.TrimSpace(filter.Scope); scope != "" {
		args = append(args, scope)
		whereParts = append(whereParts, fmt.Sprintf("scope = $%d", len(args)))
	}
	if !filter.IncludeExpired {
		args = append(args, now)
		whereParts = append(whereParts, fmt.Sprintf("expires_at > $%d", len(args)))
	}
	args = append(args, limit)

	rows, err := s.readDB().QueryContext(ctx, `
		select `+cacheSnapshotSelectColumns+`
		from build_cache_snapshots
		where `+strings.Join(whereParts, " and ")+`
		order by created_at desc, id desc
		limit $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []*corev1.CacheSnapshot
	for rows.Next() {
		snap, err := scanCacheSnapshotRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, snap)
	}
	return items, rows.Err()
}

func (s *CacheStore) DeleteCacheSnapshot(ctx context.Context, sliceID, snapshotID string) error {
	sliceID = strings.TrimSpace(sliceID)
	snapshotID = strings.TrimSpace(snapshotID)
	if sliceID == "" || snapshotID == "" {
		return fmt.Errorf("%w: slice_id and snapshot_id are required", ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		delete from build_cache_snapshots
		where slice_id = $1 and id = $2
	`, sliceID, snapshotID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *CacheStore) ListLiveCacheRootTrees(ctx context.Context, now time.Time) ([]string, error) {
	t := effectiveSQLCacheNow(now)
	return querySlice(ctx, s.readDB(), scanString, `
		select distinct root_tree_id
		from build_cache_snapshots
		where expires_at > $1
		order by root_tree_id
	`, t)
}

func escapeLikePrefix(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix)
}
