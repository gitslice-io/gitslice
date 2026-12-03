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
	db      *sql.DB
	writeDB *sql.DB
}

func (s *PackedObjectStore) recordDB() *sql.DB {
	if s.writeDB != nil {
		return s.writeDB
	}
	return s.db
}

func (s *PackedObjectStore) Lookup(ctx context.Context, objectKey string) (packed.Location, bool, error) {
	var loc packed.Location
	err := s.db.QueryRowContext(ctx, `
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
