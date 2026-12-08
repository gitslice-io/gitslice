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

// CodeIntelStore persists slice-scoped SCIP code intelligence index metadata.
type CodeIntelStore struct {
	db       *sql.DB
	readPool *sql.DB
}

func (s *CodeIntelStore) reader() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

const codeIntelIndexSelectColumns = `
	id, slice_id, account, slice_name, commit_id,
	indexer_name, indexer_version, root_object_key,
	document_count, symbol_count, occurrence_count, size_bytes,
	uploaded_by_subject_id, created_at
`

func scanCodeIntelIndexRow(row scanner) (*storage.CodeIntelIndexRecord, error) {
	var rec storage.CodeIntelIndexRecord
	var idx corev1.CodeIntelIndex
	var account, sliceName string
	var createdAt time.Time
	if err := row.Scan(
		&idx.Id, &rec.SliceID, &account, &sliceName, &idx.CommitId,
		&idx.IndexerName, &idx.IndexerVersion, &rec.RootObjectKey,
		&idx.DocumentCount, &idx.SymbolCount, &idx.OccurrenceCount, &idx.SizeBytes,
		&idx.UploadedBySubjectId, &createdAt,
	); err != nil {
		return nil, err
	}
	idx.Slice = &corev1.SliceRef{Account: account, Slice: sliceName}
	idx.CreatedAt = formatTime(createdAt)
	rec.Index = &idx
	return &rec, nil
}

func (s *CodeIntelStore) CreateCodeIntelIndex(ctx context.Context, in storage.CreateCodeIntelIndexInput) (*storage.CodeIntelIndexRecord, error) {
	sliceID := strings.TrimSpace(in.SliceID)
	commitID := strings.TrimSpace(in.CommitID)
	rootObjectKey := strings.TrimSpace(in.RootObjectKey)
	uploadedBy := strings.TrimSpace(in.UploadedBySubjectID)
	if sliceID == "" || in.Slice == nil || commitID == "" || rootObjectKey == "" || uploadedBy == "" {
		return nil, fmt.Errorf("%w: slice, commit_id, root_object_key, and uploaded_by_subject_id are required", ErrInvalid)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		var err error
		id, err = objectid.RandomID("ci")
		if err != nil {
			return nil, err
		}
	}
	indexerName := strings.TrimSpace(in.IndexerName)
	if len(indexerName) > 255 {
		indexerName = indexerName[:255]
	}
	indexerVersion := strings.TrimSpace(in.IndexerVersion)
	if len(indexerVersion) > 128 {
		indexerVersion = indexerVersion[:128]
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := s.db.ExecContext(ctx, `
		insert into codeintel_indexes(
			id, slice_id, account, slice_name, commit_id,
			indexer_name, indexer_version, root_object_key,
			document_count, symbol_count, occurrence_count, size_bytes,
			uploaded_by_subject_id, created_at
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`, id, sliceID, in.Slice.GetAccount(), in.Slice.GetSlice(), commitID,
		indexerName, indexerVersion, rootObjectKey,
		in.DocumentCount, in.SymbolCount, in.OccurrenceCount, in.SizeBytes,
		uploadedBy, now); err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: codeintel index %q already exists", ErrConflict, id)
		}
		return nil, err
	}
	return &storage.CodeIntelIndexRecord{
		SliceID:       sliceID,
		RootObjectKey: rootObjectKey,
		Index: &corev1.CodeIntelIndex{
			Id:                  id,
			Slice:               &corev1.SliceRef{Account: in.Slice.GetAccount(), Slice: in.Slice.GetSlice()},
			CommitId:            commitID,
			IndexerName:         indexerName,
			IndexerVersion:      indexerVersion,
			DocumentCount:       in.DocumentCount,
			SymbolCount:         in.SymbolCount,
			OccurrenceCount:     in.OccurrenceCount,
			SizeBytes:           in.SizeBytes,
			UploadedBySubjectId: uploadedBy,
			CreatedAt:           formatTime(now),
		},
	}, nil
}

func (s *CodeIntelStore) GetCodeIntelIndex(ctx context.Context, id string) (*storage.CodeIntelIndexRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	rec, err := scanCodeIntelIndexRow(s.reader().QueryRowContext(ctx, `
		select `+codeIntelIndexSelectColumns+`
		from codeintel_indexes
		where id = $1
	`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *CodeIntelStore) ListCodeIntelIndexes(ctx context.Context, sliceID, commitID string, limit int) ([]*storage.CodeIntelIndexRecord, error) {
	sliceID = strings.TrimSpace(sliceID)
	commitID = strings.TrimSpace(commitID)
	if sliceID == "" {
		return nil, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if commitID != "" {
		rows, err = s.reader().QueryContext(ctx, `
			select `+codeIntelIndexSelectColumns+`
			from codeintel_indexes
			where slice_id = $1 and commit_id = $2
			order by created_at desc, id desc
			limit $3
		`, sliceID, commitID, limit)
	} else {
		rows, err = s.reader().QueryContext(ctx, `
			select `+codeIntelIndexSelectColumns+`
			from codeintel_indexes
			where slice_id = $1
			order by created_at desc, id desc
			limit $2
		`, sliceID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*storage.CodeIntelIndexRecord, 0)
	for rows.Next() {
		rec, err := scanCodeIntelIndexRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *CodeIntelStore) DeleteCodeIntelIndex(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id is required", ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `delete from codeintel_indexes where id = $1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
