package postgres

import (
	"context"
	"database/sql"
	"errors"

	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/internal/sqldb"
)

const packedObjectInsertChunkSize = 1000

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
