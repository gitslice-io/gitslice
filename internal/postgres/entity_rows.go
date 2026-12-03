package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/sqldb"
)

func (s *ChangesetStore) ensurePathEntityTx(ctx context.Context, tx *sql.Tx, targetRef, baseCommitID, p string) (*pathEntity, error) {
	entity, err := getCurrentPathEntityTx(ctx, tx, targetRef, p)
	if err == nil {
		return entity, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	entry, err := s.repository.getEntryAtCommitTx(ctx, tx, baseCommitID, p)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	kind := entry.Kind
	contentHash := ""
	mode := uint32(0)
	if kind == "file" {
		contentHash = entry.ContentHash
		mode = entry.Mode
	}
	entity, err = s.createEntityTx(ctx, tx, "", p, kind, contentHash, mode)
	if err != nil {
		return nil, err
	}
	if err := upsertCurrentPathEntityTx(ctx, tx, dialectForDB(s.db), targetRef, *entity); err != nil {
		return nil, err
	}
	return entity, nil
}

func (s *ChangesetStore) createEntityTx(ctx context.Context, tx *sql.Tx, commitID, p, kind, contentHash string, mode uint32) (*pathEntity, error) {
	accountID, err := accountIDForPathTx(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	entityID, err := objectid.RandomID("ent")
	if err != nil {
		return nil, err
	}
	var created any
	if commitID != "" {
		created = commitID
	}
	q := dialectForDB(s.db).UpsertDoNothingSQL(
		"fs_entities",
		[]string{"account_id", "entity_id", "kind", "created_commit_id"},
		nil,
		1,
	)
	_, err = tx.ExecContext(ctx, q, accountID, entityID, kind, created)
	if err != nil {
		return nil, err
	}
	return &pathEntity{Path: p, AccountID: accountID, EntityID: entityID, Kind: kind, ContentHash: contentHash, Mode: mode}, nil
}

func insertFSEntitiesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, created []stagedEntityCreation) error {
	if len(created) == 0 {
		return nil
	}
	type entityKey struct {
		accountID string
		entityID  string
	}
	seen := make(map[entityKey]struct{}, len(created))
	deduped := make([]stagedEntityCreation, 0, len(created))
	for _, item := range created {
		k := entityKey{accountID: item.entity.AccountID, entityID: item.entity.EntityID}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, item)
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(deduped, 1000, func(chunk []stagedEntityCreation) error {
		q := d.UpsertDoNothingSQL(
			"fs_entities",
			[]string{"account_id", "entity_id", "kind", "created_commit_id"},
			nil,
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*4)
		for _, item := range chunk {
			args = append(args, item.entity.AccountID, item.entity.EntityID, item.entity.Kind, nullString(item.createdCommitID))
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func accountIDForPathTx(ctx context.Context, tx *sql.Tx, p string) (string, error) {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return "", ErrInvalid
	}
	slug := strings.Split(trimmed, "/")[0]
	var accountID string
	err := tx.QueryRowContext(ctx, `
		select id
		from accounts
		where slug = $1
	`, slug).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return accountID, err
}

func accountIDsForPathsTx(ctx context.Context, tx *sql.Tx, paths []string) (map[string]string, error) {
	out := map[string]string{}
	slugs := accountSlugsForPaths(paths)
	if len(slugs) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(slugs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := tx.QueryContext(ctx, `
			select slug, id
			from accounts
			where slug in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var slug, accountID string
			if err := rows.Scan(&slug, &accountID); err != nil {
				return err
			}
			out[slug] = accountID
		}
		return rows.Err()
	})
	return out, err
}

func accountSlugsForPaths(paths []string) []string {
	seen := map[string]struct{}{}
	for _, p := range paths {
		trimmed := strings.Trim(p, "/")
		if trimmed == "" {
			continue
		}
		slug := strings.Split(trimmed, "/")[0]
		seen[slug] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for slug := range seen {
		out = append(out, slug)
	}
	sort.Strings(out)
	return out
}

func getCurrentPathEntitiesTx(ctx context.Context, tx *sql.Tx, targetRef string, paths []string) (map[string]pathEntity, error) {
	out := make(map[string]pathEntity, len(paths))
	paths = uniqueSortedStrings(paths)
	if len(paths) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(paths, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		rows, err := tx.QueryContext(ctx, `
			select path, account_id, entity_id, kind, content_hash, mode
			from current_path_entities
			where target_ref = $1 and path in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var entity pathEntity
			var contentHash sql.NullString
			var mode sql.NullInt64
			if err := rows.Scan(&entity.Path, &entity.AccountID, &entity.EntityID, &entity.Kind, &contentHash, &mode); err != nil {
				return err
			}
			entity.ContentHash = contentHash.String
			if mode.Valid && mode.Int64 > 0 {
				entity.Mode = uint32(mode.Int64)
			}
			out[entity.Path] = entity
		}
		return rows.Err()
	})
	return out, err
}

func getCurrentPathEntityTx(ctx context.Context, tx *sql.Tx, targetRef, p string) (*pathEntity, error) {
	var entity pathEntity
	var contentHash sql.NullString
	var mode sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		select path, account_id, entity_id, kind, content_hash, mode
		from current_path_entities
		where target_ref = $1 and path = $2
	`, targetRef, p).Scan(&entity.Path, &entity.AccountID, &entity.EntityID, &entity.Kind, &contentHash, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	entity.ContentHash = contentHash.String
	if mode.Valid && mode.Int64 > 0 {
		entity.Mode = uint32(mode.Int64)
	}
	return &entity, nil
}

func upsertCurrentPathEntityTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, entity pathEntity) error {
	var mode any
	if entity.Mode != 0 {
		mode = int(entity.Mode)
	}
	var contentHash any
	if entity.ContentHash != "" {
		contentHash = entity.ContentHash
	}
	q := dialectOrDefault(d).UpsertDoUpdateSQL(
		"current_path_entities",
		[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
		[]string{"target_ref", "path"},
		[]string{"account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
		1,
	)
	_, err := tx.ExecContext(ctx, q, targetRef, entity.Path, entity.AccountID, entity.EntityID, entity.Kind, contentHash, mode, time.Now().UTC())
	return err
}

func upsertCurrentPathEntitiesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, entities []pathEntity) error {
	if len(entities) == 0 {
		return nil
	}
	now := time.Now().UTC()
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(entities, 500, func(chunk []pathEntity) error {
		q := d.UpsertDoUpdateSQL(
			"current_path_entities",
			[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			[]string{"target_ref", "path"},
			[]string{"account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*8)
		for _, entity := range chunk {
			var mode any
			if entity.Mode > 0 {
				mode = int32(entity.Mode)
			}
			args = append(args, targetRef, entity.Path, entity.AccountID, entity.EntityID, entity.Kind, nullString(entity.ContentHash), mode, now)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func deleteCurrentPathEntityTx(ctx context.Context, tx *sql.Tx, targetRef, p string, recursive bool) error {
	if recursive {
		_, err := tx.ExecContext(ctx, `
			delete from current_path_entities
			where target_ref = $1
			  and (path = $2 or path like $3 escape '\')
		`, targetRef, p, likePrefixPattern(p))
		return err
	}
	_, err := tx.ExecContext(ctx, `
		delete from current_path_entities
		where target_ref = $1 and path = $2
	`, targetRef, p)
	return err
}

func deleteCurrentPathEntitiesTx(ctx context.Context, tx *sql.Tx, targetRef string, paths []string) error {
	paths = uniqueSortedStrings(paths)
	if len(paths) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(paths, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			delete from current_path_entities
			where target_ref = $1 and path in (`+inSQL+`)
		`, args...)
		return err
	})
}

func moveCurrentPathEntityTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, oldPath, newPath string, entity pathEntity) error {
	if entity.Kind == "directory" {
		pathExpr := `$2 || substr(path, char_length($3) + 1)`
		if isMySQLDialect(d) {
			pathExpr = `concat($2, substr(path, char_length($3) + 1))`
		}
		_, err := tx.ExecContext(ctx, `
			update current_path_entities
			set path = `+pathExpr+`,
			    updated_at = now()
			where target_ref = $1
			  and path <> $3
			  and (path = $3 or path like $4 escape '\')
		`, targetRef, newPath, oldPath, likePrefixPattern(oldPath))
		if err != nil {
			return err
		}
	}
	if err := deleteCurrentPathEntityTx(ctx, tx, targetRef, oldPath, false); err != nil {
		return err
	}
	return upsertCurrentPathEntityTx(ctx, tx, d, targetRef, entity)
}

// copyCurrentPathEntitiesTx copies the flat index rows at oldPath and under it
// to newPath, each as a new entity of accountID created in commitID.
func copyCurrentPathEntitiesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, oldPath, newPath, accountID, commitID string) error {
	if !isMySQLDialect(d) {
		_, err := tx.ExecContext(ctx, `
			with source as (
				select $4 || substring(path from length($2) + 1) as path,
				       'ent_' || md5(random()::text || clock_timestamp()::text || path) as entity_id,
				       kind, content_hash, mode
				from current_path_entities
				where target_ref = $1
				  and (path = $2 or path like $3 escape '\')
			),
			entities as (
				insert into fs_entities(account_id, entity_id, kind, created_commit_id)
				select $5, entity_id, kind, $6 from source
			)
			insert into current_path_entities(target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at)
			select $1, path, $5, entity_id, kind, content_hash, mode, now() from source
			on conflict (target_ref, path) do update
			set account_id = excluded.account_id,
			    entity_id = excluded.entity_id,
			    kind = excluded.kind,
			    content_hash = excluded.content_hash,
			    mode = excluded.mode,
			    updated_at = now()
		`, targetRef, oldPath, likePrefixPattern(oldPath), newPath, accountID, commitID)
		return err
	}
	rows, err := tx.QueryContext(ctx, `
		select path, kind, content_hash, mode
		from current_path_entities
		where target_ref = $1
		  and (path = $2 or path like $3 escape '\')
	`, targetRef, oldPath, likePrefixPattern(oldPath))
	if err != nil {
		return err
	}
	var created []stagedEntityCreation
	var entities []pathEntity
	for rows.Next() {
		var p, kind string
		var contentHash sql.NullString
		var mode sql.NullInt64
		if err := rows.Scan(&p, &kind, &contentHash, &mode); err != nil {
			_ = rows.Close()
			return err
		}
		entID, err := objectid.RandomID("ent")
		if err != nil {
			_ = rows.Close()
			return err
		}
		e := pathEntity{
			Path:        newPath + strings.TrimPrefix(p, oldPath),
			AccountID:   accountID,
			EntityID:    entID,
			Kind:        kind,
			ContentHash: contentHash.String,
		}
		if mode.Valid && mode.Int64 > 0 {
			e.Mode = uint32(mode.Int64)
		}
		created = append(created, stagedEntityCreation{entity: e, createdCommitID: commitID})
		entities = append(entities, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if err := insertFSEntitiesTx(ctx, tx, d, created); err != nil {
		return err
	}
	return upsertCurrentPathEntitiesTx(ctx, tx, d, targetRef, entities)
}

func markEntityDeletedTx(ctx context.Context, tx *sql.Tx, entity pathEntity, commitID string) error {
	_, err := tx.ExecContext(ctx, `
		update fs_entities
		set deleted_commit_id = $3
		where account_id = $1 and entity_id = $2
	`, entity.AccountID, entity.EntityID, commitID)
	return err
}

func markEntitiesDeletedTx(ctx context.Context, tx *sql.Tx, deleted []stagedEntityDeletion) error {
	for _, item := range deleted {
		if _, err := tx.ExecContext(ctx, `
			update fs_entities
			set deleted_commit_id = $3
			where account_id = $1 and entity_id = $2
		`, item.entity.AccountID, item.entity.EntityID, item.commitID); err != nil {
			return err
		}
	}
	return nil
}

func insertEntityChangeTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, commitID string, change entityChange, committedAt time.Time) error {
	source := change.Source
	if source == "" {
		source = "explicit"
	}
	confidence := change.Confidence
	if confidence == 0 {
		confidence = 100
	}
	var oldPath any
	if change.OldPath != "" {
		oldPath = change.OldPath
	}
	var contentHash any
	if change.ContentHash != "" {
		contentHash = change.ContentHash
	}
	var mode any
	if change.Mode != 0 {
		mode = int(change.Mode)
	}
	q := dialectOrDefault(d).UpsertDoNothingSQL(
		"commit_entity_changes",
		[]string{
			"target_ref", "commit_id", "account_id", "entity_id", "kind", "path", "old_path",
			"change_kind", "source", "confidence", "content_hash", "mode", "committed_at",
		},
		nil,
		1,
	)
	_, err := tx.ExecContext(ctx, q, targetRef, commitID, change.Entity.AccountID, change.Entity.EntityID, change.Entity.Kind, change.Path, oldPath, change.ChangeKind, source, confidence, contentHash, mode, committedAt)
	return err
}

func insertEntityChangesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, commitID string, changes []entityChange, committedAt time.Time) error {
	if len(changes) == 0 {
		return nil
	}
	type changeKey struct {
		accountID  string
		entityID   string
		path       string
		changeKind string
	}
	seen := make(map[changeKey]struct{}, len(changes))
	deduped := make([]entityChange, 0, len(changes))
	for _, change := range changes {
		k := changeKey{
			accountID:  change.Entity.AccountID,
			entityID:   change.Entity.EntityID,
			path:       change.Path,
			changeKind: change.ChangeKind,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, change)
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(deduped, 500, func(chunk []entityChange) error {
		q := d.UpsertDoNothingSQL(
			"commit_entity_changes",
			[]string{
				"target_ref", "commit_id", "account_id", "entity_id", "kind", "path", "old_path",
				"change_kind", "source", "confidence", "content_hash", "mode", "committed_at",
			},
			nil,
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*13)
		for _, change := range chunk {
			source := change.Source
			if source == "" {
				source = "explicit"
			}
			confidence := change.Confidence
			if confidence == 0 {
				confidence = 100
			}
			var mode any
			if change.Mode > 0 {
				mode = int32(change.Mode)
			}
			args = append(args,
				targetRef,
				commitID,
				change.Entity.AccountID,
				change.Entity.EntityID,
				change.Entity.Kind,
				change.Path,
				nullString(change.OldPath),
				change.ChangeKind,
				source,
				confidence,
				nullString(change.ContentHash),
				mode,
				committedAt,
			)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func pathEntitiesFromMap(values map[string]pathEntity) []pathEntity {
	paths := make([]string, 0, len(values))
	for p := range values {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]pathEntity, 0, len(paths))
	for _, p := range paths {
		out = append(out, values[p])
	}
	return out
}

func stringsFromSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
