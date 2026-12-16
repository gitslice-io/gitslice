package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func (s *ChangesetStore) UpsertPatchsetConversation(ctx context.Context, rec storage.PatchsetConversationRecord) (*corev1.PatchsetConversationSummary, error) {
	if rec.Summary == nil || strings.TrimSpace(rec.Summary.GetChangesetId()) == "" || strings.TrimSpace(rec.Summary.GetPatchsetId()) == "" {
		return nil, ErrInvalid
	}
	sum := rec.Summary
	now := time.Now().UTC()
	if ts := strings.TrimSpace(sum.GetCreatedAt()); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			now = parsed.UTC()
		}
	}
	models := sum.GetModels()
	if models == nil {
		models = []string{}
	}
	modelsJSON := jsonVal(models)

	d := dialectForDB(s.db)
	var upsertSQL string
	if isMySQLDialect(d) {
		upsertSQL = `
			insert into patchset_conversations (
				changeset_id, patchset_id, harness, harness_version, external_session_id,
				models_json, turn_count, mode, redacted, start_cursor, end_cursor,
				input_tokens, output_tokens, payload_hash, created_at
			) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			on duplicate key update
				harness = values(harness),
				harness_version = values(harness_version),
				external_session_id = values(external_session_id),
				models_json = values(models_json),
				turn_count = values(turn_count),
				mode = values(mode),
				redacted = values(redacted),
				start_cursor = values(start_cursor),
				end_cursor = values(end_cursor),
				input_tokens = values(input_tokens),
				output_tokens = values(output_tokens),
				payload_hash = values(payload_hash),
				created_at = values(created_at)
		`
	} else {
		upsertSQL = `
			insert into patchset_conversations (
				changeset_id, patchset_id, harness, harness_version, external_session_id,
				models_json, turn_count, mode, redacted, start_cursor, end_cursor,
				input_tokens, output_tokens, payload_hash, created_at
			) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			on conflict (patchset_id) do update set
				harness = excluded.harness,
				harness_version = excluded.harness_version,
				external_session_id = excluded.external_session_id,
				models_json = excluded.models_json,
				turn_count = excluded.turn_count,
				mode = excluded.mode,
				redacted = excluded.redacted,
				start_cursor = excluded.start_cursor,
				end_cursor = excluded.end_cursor,
				input_tokens = excluded.input_tokens,
				output_tokens = excluded.output_tokens,
				payload_hash = excluded.payload_hash,
				created_at = excluded.created_at
		`
	}
	if _, err := s.db.ExecContext(ctx, upsertSQL,
		sum.GetChangesetId(),
		sum.GetPatchsetId(),
		sum.GetHarness(),
		sum.GetHarnessVersion(),
		sum.GetExternalSessionId(),
		modelsJSON,
		sum.GetTurnCount(),
		sum.GetMode(),
		sum.GetRedacted(),
		sum.GetStartCursor(),
		sum.GetEndCursor(),
		sum.GetInputTokens(),
		sum.GetOutputTokens(),
		rec.PayloadHash,
		now,
	); err != nil {
		return nil, err
	}
	out := &corev1.PatchsetConversationSummary{
		ChangesetId:       sum.GetChangesetId(),
		PatchsetId:        sum.GetPatchsetId(),
		Harness:           sum.GetHarness(),
		HarnessVersion:    sum.GetHarnessVersion(),
		ExternalSessionId: sum.GetExternalSessionId(),
		Models:            append([]string(nil), models...),
		TurnCount:         sum.GetTurnCount(),
		Mode:              sum.GetMode(),
		Redacted:          sum.GetRedacted(),
		StartCursor:       sum.GetStartCursor(),
		EndCursor:         sum.GetEndCursor(),
		CreatedAt:         now.Format(time.RFC3339Nano),
		InputTokens:       sum.GetInputTokens(),
		OutputTokens:      sum.GetOutputTokens(),
	}
	return out, nil
}

func (s *ChangesetStore) GetPatchsetConversationRecord(ctx context.Context, changesetID, patchsetID string) (*storage.PatchsetConversationRecord, error) {
	row := s.readDB().QueryRowContext(ctx, `
		select changeset_id, patchset_id, harness, harness_version, external_session_id,
		       models_json, turn_count, mode, redacted, start_cursor, end_cursor,
		       input_tokens, output_tokens, payload_hash, created_at
		from patchset_conversations
		where patchset_id = $1 and changeset_id = $2
	`, patchsetID, changesetID)
	rec, err := scanPatchsetConversationRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

func (s *ChangesetStore) DeletePatchsetConversation(ctx context.Context, changesetID, patchsetID string) error {
	res, err := s.db.ExecContext(ctx, `
		delete from patchset_conversations
		where patchset_id = $1 and changeset_id = $2
	`, patchsetID, changesetID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *ChangesetStore) listPatchsetConversationSummaries(ctx context.Context, changesetIDs []string) (map[string]*corev1.PatchsetConversationSummary, error) {
	return s.listPatchsetConversationSummariesWith(ctx, s.db, changesetIDs)
}

func (s *ChangesetStore) listPatchsetConversationSummariesWith(ctx context.Context, q dbtx, changesetIDs []string) (map[string]*corev1.PatchsetConversationSummary, error) {
	out := make(map[string]*corev1.PatchsetConversationSummary)
	if len(changesetIDs) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(changesetIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select changeset_id, patchset_id, harness, harness_version, external_session_id,
			       models_json, turn_count, mode, redacted, start_cursor, end_cursor,
			       input_tokens, output_tokens, payload_hash, created_at
			from patchset_conversations
			where changeset_id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanPatchsetConversationRecord(rows)
			if err != nil {
				return err
			}
			if rec != nil && rec.Summary != nil {
				out[rec.Summary.PatchsetId] = rec.Summary
			}
		}
		return rows.Err()
	})
	return out, err
}

type patchsetConversationScanner interface {
	Scan(dest ...any) error
}

func scanPatchsetConversationRecord(s patchsetConversationScanner) (*storage.PatchsetConversationRecord, error) {
	var sum corev1.PatchsetConversationSummary
	var modelsJSON []byte
	var payloadHash string
	var createdAt time.Time
	if err := s.Scan(
		&sum.ChangesetId,
		&sum.PatchsetId,
		&sum.Harness,
		&sum.HarnessVersion,
		&sum.ExternalSessionId,
		&modelsJSON,
		&sum.TurnCount,
		&sum.Mode,
		&sum.Redacted,
		&sum.StartCursor,
		&sum.EndCursor,
		&sum.InputTokens,
		&sum.OutputTokens,
		&payloadHash,
		&createdAt,
	); err != nil {
		return nil, err
	}
	if len(modelsJSON) > 0 {
		var models []string
		if err := decodeJSON(modelsJSON, &models); err != nil {
			return nil, err
		}
		sum.Models = models
	}
	sum.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &storage.PatchsetConversationRecord{
		Summary:     &sum,
		PayloadHash: payloadHash,
	}, nil
}
