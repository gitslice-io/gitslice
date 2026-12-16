package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type BlobStore struct {
	db       *sql.DB
	readPool *sql.DB
}

func (s *BlobStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func (s *BlobStore) Upsert(ctx context.Context, blobID, contentHash string, size int64, storageLocation string) error {
	q := dialectForDB(s.db).UpsertDoUpdateSQL(
		"blobs",
		[]string{"id", "content_hash", "size", "storage_location", "state"},
		[]string{"id"},
		[]string{"content_hash", "size", "storage_location", "state"},
		1,
	)
	_, err := s.db.ExecContext(ctx, q, blobID, contentHash, size, storageLocation, "available")
	return err
}

// UpsertMany is Upsert for many blobs in one statement. Rows are deduplicated
// and sorted by id, so concurrent batches lock rows in the same order.
func (s *BlobStore) UpsertMany(ctx context.Context, blobs []storage.BlobUpsert) error {
	return s.UpsertManyWithGitBlobIDs(ctx, blobs, nil)
}

// UpsertManyWithGitBlobIDs upserts blobs and populates git_blob_id in the same
// batched statement, preserving any existing non-empty git_blob_id on conflict.
func (s *BlobStore) UpsertManyWithGitBlobIDs(ctx context.Context, blobs []storage.BlobUpsert, gitIDs map[string]string) error {
	byID := make(map[string]storage.BlobUpsert, len(blobs))
	for _, blob := range blobs {
		byID[blob.ID] = blob
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	d := dialectForDB(s.db)
	return sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		valuesSQL := sqldb.ValuesClause(1, len(chunk), 6)
		var q string
		if isMySQLDialect(d) {
			q = `insert into blobs(id, content_hash, size, storage_location, state, git_blob_id) values ` + valuesSQL + `
				on duplicate key update
					content_hash = values(content_hash),
					size = values(size),
					storage_location = values(storage_location),
					state = values(state),
					git_blob_id = coalesce(nullif(values(git_blob_id), ''), git_blob_id)`
		} else {
			q = `insert into blobs(id, content_hash, size, storage_location, state, git_blob_id) values ` + valuesSQL + `
				on conflict (id) do update set
					content_hash = excluded.content_hash,
					size = excluded.size,
					storage_location = excluded.storage_location,
					state = excluded.state,
					git_blob_id = coalesce(nullif(excluded.git_blob_id, ''), blobs.git_blob_id)`
		}
		args := make([]any, 0, len(chunk)*6)
		for _, id := range chunk {
			b := byID[id]
			var gitID any
			if gitIDs != nil {
				gitID = nullString(gitIDs[b.ContentHash])
			}
			args = append(args, id, b.ContentHash, b.Size, b.StorageLocation, "available", gitID)
		}
		_, err := s.db.ExecContext(ctx, q, args...)
		return err
	})
}

func (s *BlobStore) GetByIDs(ctx context.Context, blobIDs []string) (map[string]*corev1.BlobRecord, error) {
	out := map[string]*corev1.BlobRecord{}
	if len(blobIDs) == 0 {
		return out, nil
	}
	uniqueIDs := uniqueStringsPreservingOrder(blobIDs)
	if err := getBlobsByIDsFrom(ctx, s.readDB(), uniqueIDs, out); err != nil {
		return nil, err
	}
	if s.readPool != nil && s.readPool != s.db && len(out) < len(uniqueIDs) {
		missing := make([]string, 0, len(uniqueIDs)-len(out))
		for _, id := range uniqueIDs {
			if _, ok := out[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			if err := getBlobsByIDsFrom(ctx, s.db, missing, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func getBlobsByIDsFrom(ctx context.Context, q dbtx, blobIDs []string, out map[string]*corev1.BlobRecord) error {
	return sqldb.ChunkSlice(blobIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select id, content_hash, size, storage_location, state
			from blobs
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var blob corev1.BlobRecord
			if err := rows.Scan(&blob.Id, &blob.ContentHash, &blob.Size, &blob.StorageLocation, &blob.State); err != nil {
				return err
			}
			out[blob.Id] = &blob
		}
		return rows.Err()
	})
}

func (s *BlobStore) GetByID(ctx context.Context, blobID string) (*corev1.BlobRecord, error) {
	var blob corev1.BlobRecord
	err := s.db.QueryRowContext(ctx, `
		select id, content_hash, size, storage_location, state
		from blobs
		where id = $1
	`, blobID).Scan(&blob.Id, &blob.ContentHash, &blob.Size, &blob.StorageLocation, &blob.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &blob, nil
}

func (s *BlobStore) GetByContentHash(ctx context.Context, hashes []string) ([]*corev1.BlobRecord, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	var out []*corev1.BlobRecord
	err := sqldb.ChunkSlice(hashes, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.readDB().QueryContext(ctx, `
			select id, content_hash, size, storage_location, state
			from blobs
			where content_hash in (`+inSQL+`)
			order by content_hash
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var blob corev1.BlobRecord
			if err := rows.Scan(&blob.Id, &blob.ContentHash, &blob.Size, &blob.StorageLocation, &blob.State); err != nil {
				return err
			}
			out = append(out, &blob)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ContentHash < out[j].ContentHash })
	return out, nil
}

// AssociateSlices records that the content hashes are referenced by the
// slice. It is idempotent, and empty input is a no-op.
func (s *BlobStore) AssociateSlices(ctx context.Context, sliceID string, contentHashes []string) error {
	unique := uniqueSortedStrings(contentHashes)
	if len(unique) == 0 {
		return nil
	}
	d := dialectForDB(s.db)
	return sqldb.ChunkSlice(unique, 2000, func(chunk []string) error {
		q := d.UpsertDoNothingSQL(
			"blob_slices",
			[]string{"content_hash", "slice_id"},
			[]string{"content_hash", "slice_id"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*2)
		for _, h := range chunk {
			args = append(args, h, sliceID)
		}
		_, err := s.db.ExecContext(ctx, q, args...)
		return err
	})
}

// SliceAssociations reports which content hashes are associated with the
// slice in blob_slices.
func (s *BlobStore) SliceAssociations(ctx context.Context, sliceID string, contentHashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(contentHashes) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(contentHashes, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{sliceID}, inArgs...)
		rows, err := s.readDB().QueryContext(ctx, `
			select content_hash
			from blob_slices
			where slice_id = $1 and content_hash in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var contentHash string
			if err := rows.Scan(&contentHash); err != nil {
				return err
			}
			out[contentHash] = true
		}
		return rows.Err()
	})
	return out, err
}

// PathsByContentHash returns the path_heads paths currently recording each
// content hash, keyed by hash.
func (s *BlobStore) PathsByContentHash(ctx context.Context, contentHashes []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(contentHashes) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(contentHashes, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.readDB().QueryContext(ctx, `
			select distinct content_hash, path
			from path_heads
			where content_hash in (`+inSQL+`)
			  and content_hash is not null
			order by content_hash, path
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var contentHash, path string
			if err := rows.Scan(&contentHash, &path); err != nil {
				return err
			}
			out[contentHash] = append(out[contentHash], path)
		}
		return rows.Err()
	})
	return out, err
}

func (s *BlobStore) SetGitBlobIDs(ctx context.Context, ids map[string]string) error {
	if len(ids) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(ids))
	for contentHash := range ids {
		hashes = append(hashes, contentHash)
	}
	sort.Strings(hashes)
	d := dialectForDB(s.db)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		return sqldb.ChunkSlice(hashes, 500, func(chunk []string) error {
			if isMySQLDialect(d) {
				var b strings.Builder
				b.WriteString("update blobs set git_blob_id = case content_hash")
				args := make([]any, 0, len(chunk)*3)
				paramIdx := 1
				for _, h := range chunk {
					fmt.Fprintf(&b, " when $%d then $%d", paramIdx, paramIdx+1)
					args = append(args, h, ids[h])
					paramIdx += 2
				}
				b.WriteString(" else git_blob_id end where content_hash in (")
				b.WriteString(sqldb.InClause(paramIdx, len(chunk)))
				b.WriteString(")")
				for _, h := range chunk {
					args = append(args, h)
				}
				_, err := tx.ExecContext(ctx, b.String(), args...)
				return err
			}
			valuesSQL := sqldb.ValuesClause(1, len(chunk), 2)
			args := make([]any, 0, len(chunk)*2)
			for _, h := range chunk {
				args = append(args, h, ids[h])
			}
			_, err := tx.ExecContext(ctx, `
				update blobs as b
				set git_blob_id = v.git_blob_id
				from (values `+valuesSQL+`) as v(content_hash, git_blob_id)
				where b.content_hash = v.content_hash
			`, args...)
			return err
		})
	})
}

func (s *BlobStore) GitBlobIDs(ctx context.Context, contentHashes []string) (map[string]string, error) {
	out := map[string]string{}
	if len(contentHashes) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(contentHashes, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.readDB().QueryContext(ctx, `
			select content_hash, git_blob_id from blobs
			where content_hash in (`+inSQL+`) and git_blob_id is not null
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var contentHash, gitID string
			if err := rows.Scan(&contentHash, &gitID); err != nil {
				return err
			}
			out[contentHash] = gitID
		}
		return rows.Err()
	})
	return out, err
}

func (s *BlobStore) ListMissingGitBlobIDs(ctx context.Context, limit int) ([]*corev1.BlobRecord, error) {
	rows, err := s.readDB().QueryContext(ctx, `
		select id, content_hash, size, storage_location, state
		from blobs
		where git_blob_id is null and state = 'available'
		order by created_at, id
		limit $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.BlobRecord
	for rows.Next() {
		var blob corev1.BlobRecord
		if err := rows.Scan(&blob.Id, &blob.ContentHash, &blob.Size, &blob.StorageLocation, &blob.State); err != nil {
			return nil, err
		}
		out = append(out, &blob)
	}
	return out, rows.Err()
}

func (s *BlobStore) BlobsByGitIDs(ctx context.Context, gitBlobIDs []string) (map[string]*corev1.BlobRecord, error) {
	out := map[string]*corev1.BlobRecord{}
	if len(gitBlobIDs) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(gitBlobIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.readDB().QueryContext(ctx, `
			select git_blob_id, id, content_hash, size, storage_location, state
			from blobs
			where git_blob_id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var gitID string
			var blob corev1.BlobRecord
			if err := rows.Scan(&gitID, &blob.Id, &blob.ContentHash, &blob.Size, &blob.StorageLocation, &blob.State); err != nil {
				return err
			}
			out[gitID] = &blob
		}
		return rows.Err()
	})
	return out, err
}
