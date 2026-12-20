package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

var (
	_ packed.Index        = (*PackedObjectStore)(nil)
	_ packed.BatchIndex   = (*PackedObjectStore)(nil)
	_ packed.CompactIndex = (*PackedObjectStore)(nil)
)

const (
	packedObjectInsertChunkSize = 1000
	packedObjectLookupChunkSize = 1000
)

// PackedObjectStore persists the packed_objects byte-range index in Postgres.
type PackedObjectStore struct {
	db       *sql.DB
	readPool *sql.DB
	writeDB  *sql.DB
}

func (s *PackedObjectStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func (s *PackedObjectStore) recordDB() *sql.DB {
	if s.writeDB != nil {
		return s.writeDB
	}
	return s.db
}

func (s *PackedObjectStore) Lookup(ctx context.Context, objectKey string) (packed.Location, bool, error) {
	loc, found, err := lookupPackedObjectFrom(ctx, s.readDB(), objectKey)
	if err != nil || found {
		return loc, found, err
	}
	if s.readPool != nil && s.readPool != s.db {
		return lookupPackedObjectFrom(ctx, s.db, objectKey)
	}
	return packed.Location{}, false, nil
}

// LookupPrimary resolves objectKey directly against the primary database,
// bypassing any read replica. Used by resilient read recovery after a packfile
// NotFound to refresh stale pre-compaction locations.
func (s *PackedObjectStore) LookupPrimary(ctx context.Context, objectKey string) (packed.Location, bool, error) {
	return lookupPackedObjectFrom(ctx, s.db, objectKey)
}

// LookupBatchPrimary resolves keys directly against the primary database,
// bypassing any read replica.
func (s *PackedObjectStore) LookupBatchPrimary(ctx context.Context, keys []string) (map[string]packed.Location, error) {
	out := make(map[string]packed.Location, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	unique := uniqueStringsPreservingOrder(keys)
	if err := lookupPackedObjectsFrom(ctx, s.db, unique, out); err != nil {
		return nil, err
	}
	return out, nil
}

// LookupBatch resolves many packed object locations in chunked IN (...) queries
// against the read replica, falling back to primary only for keys missing from
// the replica.
func (s *PackedObjectStore) LookupBatch(ctx context.Context, keys []string) (map[string]packed.Location, error) {
	out := make(map[string]packed.Location, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	unique := uniqueStringsPreservingOrder(keys)
	if err := lookupPackedObjectsFrom(ctx, s.readDB(), unique, out); err != nil {
		return nil, err
	}
	if s.readPool != nil && s.readPool != s.db && len(out) < len(unique) {
		missing := make([]string, 0, len(unique)-len(out))
		for _, k := range unique {
			if _, ok := out[k]; !ok {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			if err := lookupPackedObjectsFrom(ctx, s.db, missing, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func lookupPackedObjectFrom(ctx context.Context, q dbtx, objectKey string) (packed.Location, bool, error) {
	var loc packed.Location
	err := q.QueryRowContext(ctx, `
		select pack_key, byte_offset, byte_length, codec, raw_length
		from packed_objects
		where object_key = $1
	`, objectKey).Scan(&loc.PackKey, &loc.Offset, &loc.Length, &loc.Codec, &loc.RawLength)
	if errors.Is(err, sql.ErrNoRows) {
		return packed.Location{}, false, nil
	}
	if err != nil {
		return packed.Location{}, false, err
	}
	return loc, true, nil
}

func lookupPackedObjectsFrom(ctx context.Context, q dbtx, keys []string, out map[string]packed.Location) error {
	return sqldb.ChunkSlice(keys, packedObjectLookupChunkSize, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select object_key, pack_key, byte_offset, byte_length, codec, raw_length
			from packed_objects
			where object_key in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var objectKey string
			var loc packed.Location
			if err := rows.Scan(&objectKey, &loc.PackKey, &loc.Offset, &loc.Length, &loc.Codec, &loc.RawLength); err != nil {
				return err
			}
			out[objectKey] = loc
		}
		return rows.Err()
	})
}

func (s *PackedObjectStore) RecordPack(ctx context.Context, packKey string, entries []packed.IndexedEntry) error {
	if len(entries) == 0 {
		return nil
	}
	d := dialectForDB(s.recordDB())
	return sqldb.ChunkSlice(entries, packedObjectInsertChunkSize, func(chunk []packed.IndexedEntry) error {
		q := d.UpsertDoNothingSQL(
			"packed_objects",
			[]string{"object_key", "pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
			[]string{"object_key"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*6)
		for _, entry := range chunk {
			args = append(args, entry.ObjectKey, packKey, entry.Offset, entry.Length, entry.Codec, entry.RawLength)
		}
		_, err := s.recordDB().ExecContext(ctx, q, args...)
		return err
	})
}

func (s *PackedObjectStore) DeleteKey(ctx context.Context, objectKey string) error {
	_, err := s.db.ExecContext(ctx, `delete from packed_objects where object_key = $1`, objectKey)
	return err
}

// DeleteKeys deletes packed_objects index rows for objectKeys in bounded chunks.
func (s *PackedObjectStore) DeleteKeys(ctx context.Context, objectKeys []string) error {
	unique := uniqueSortedStrings(objectKeys)
	if len(unique) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(unique, objectGCDeleteChunkSize, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		_, err := s.db.ExecContext(ctx, `
			delete from packed_objects
			where object_key in (`+inSQL+`)
		`, args...)
		return err
	})
}

// ListTreeCandidatesPage enumerates packed_objects rows under "trees/" in
// keyset-paginated ascending object_key order for online object GC.
func (s *PackedObjectStore) ListTreeCandidatesPage(ctx context.Context, afterObjectKey string, limit int) ([]storage.PackedTreeGCCandidate, error) {
	if limit <= 0 {
		limit = storage.DefaultObjectGCCandidatePageSize
	}
	rows, err := s.db.QueryContext(ctx, `
		select object_key, pack_key, byte_length, raw_length, created_at
		from packed_objects
		where object_key like 'trees/%'
		  and object_key > $1
		order by object_key asc
		limit $2
	`, afterObjectKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storage.PackedTreeGCCandidate, 0, min(limit, 1024))
	for rows.Next() {
		var c storage.PackedTreeGCCandidate
		var byteLen, rawLen int64
		if err := rows.Scan(&c.ObjectKey, &c.PackKey, &byteLen, &rawLen, &c.CreatedAt); err != nil {
			return nil, err
		}
		if byteLen > 0 {
			c.Size = byteLen
		} else if rawLen > 0 {
			c.Size = rawLen
		}
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// FilterUnreferencedPackKeys returns the subset of packKeys that currently have
// zero referencing rows in packed_objects (checked against primary s.db).
func (s *PackedObjectStore) FilterUnreferencedPackKeys(ctx context.Context, packKeys []string) ([]string, error) {
	unique := uniqueSortedStrings(packKeys)
	if len(unique) == 0 {
		return nil, nil
	}
	referenced := make(map[string]struct{}, len(unique))
	if err := sqldb.ChunkSlice(unique, packedObjectLookupChunkSize, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select distinct pack_key
			from packed_objects
			where pack_key in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pk string
			if err := rows.Scan(&pk); err != nil {
				return err
			}
			referenced[pk] = struct{}{}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	var unreferenced []string
	for _, pk := range unique {
		if _, ok := referenced[pk]; !ok {
			unreferenced = append(unreferenced, pk)
		}
	}
	return unreferenced, nil
}

// ListPacks implements packed.CompactIndex, returning all distinct pack keys
// currently referenced by packed_objects in ascending order.
func (s *PackedObjectStore) ListPacks(ctx context.Context) ([]string, error) {
	return querySlice(ctx, s.db, scanString, `
		select distinct pack_key
		from packed_objects
		order by pack_key asc
	`)
}

// ListPackEntries implements packed.CompactIndex, returning all indexed entries
// currently pointing at packKey.
func (s *PackedObjectStore) ListPackEntries(ctx context.Context, packKey string) ([]packed.IndexedEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		select object_key, byte_offset, byte_length, codec, raw_length
		from packed_objects
		where pack_key = $1
		order by object_key asc
	`, packKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []packed.IndexedEntry
	for rows.Next() {
		var e packed.IndexedEntry
		if err := rows.Scan(&e.ObjectKey, &e.Offset, &e.Length, &e.Codec, &e.RawLength); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReplacePack implements packed.CompactIndex, atomically updating surviving
// entries to point at newPackKey (preserving their original created_at and
// never resurrecting concurrently deleted keys) and deleting all remaining rows
// still pointing at oldPackKey.
func (s *PackedObjectStore) ReplacePack(ctx context.Context, oldPackKey, newPackKey string, entries []packed.IndexedEntry) error {
	if len(entries) > 0 && newPackKey == "" {
		return fmt.Errorf("new pack key is required when replacing pack %q with %d entries", oldPackKey, len(entries))
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if len(entries) > 0 {
			query := `
				update packed_objects
				set pack_key = $1, byte_offset = $2, byte_length = $3, codec = $4, raw_length = $5
				where object_key = $6
			`
			if oldPackKey != "" {
				query = `
					update packed_objects
					set pack_key = $1, byte_offset = $2, byte_length = $3, codec = $4, raw_length = $5
					where object_key = $6 and pack_key = $7
				`
			}
			stmt, err := tx.PrepareContext(ctx, query)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, entry := range entries {
				var execErr error
				if oldPackKey != "" {
					_, execErr = stmt.ExecContext(ctx, newPackKey, entry.Offset, entry.Length, entry.Codec, entry.RawLength, entry.ObjectKey, oldPackKey)
				} else {
					_, execErr = stmt.ExecContext(ctx, newPackKey, entry.Offset, entry.Length, entry.Codec, entry.RawLength, entry.ObjectKey)
				}
				if execErr != nil {
					return execErr
				}
			}
		}
		if oldPackKey != "" && oldPackKey != newPackKey {
			if _, err := tx.ExecContext(ctx, `delete from packed_objects where pack_key = $1`, oldPackKey); err != nil {
				return err
			}
		}
		return nil
	})
}
