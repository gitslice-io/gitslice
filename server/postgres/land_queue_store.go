package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// LandQueueStore persists speculative land queue entries in PostgreSQL or MySQL/TiDB.
type LandQueueStore struct {
	db           *sql.DB
	readPool     *sql.DB
	globalFreeze *globalRefFreezeState
}

var _ storage.LandQueueStore = (*LandQueueStore)(nil)

func (b *backendAdapter) LandQueue() storage.LandQueueStore {
	return b.DB.LandQueue()
}

// GlobalRefFrozen reports whether writes to physical refs/global/main are frozen.
func (s *LandQueueStore) GlobalRefFrozen() bool {
	return s != nil && s.globalFreeze.isEnabled()
}

func (s *LandQueueStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

const landQueueEntryColumns = `
	id, account, slice_name, target_ref, changeset_id, expected_patchset_id,
	edited_paths_json, submitted_by, state, batch_id, commit_id,
	failure_reason, last_error, validation_attempts, infra_attempts,
	created_at, updated_at, finished_at
`

const landQueueTerminalStatesSQL = `('landed', 'evicted', 'errored', 'canceled')`

func scanLandQueueEntryRow(row scanner) (storage.LandQueueEntry, error) {
	var (
		e          storage.LandQueueEntry
		finishedAt sql.NullTime
	)
	if err := row.Scan(
		&e.ID,
		&e.Account,
		&e.SliceName,
		&e.TargetRef,
		&e.ChangesetID,
		&e.ExpectedPatchsetID,
		jsonCol(&e.EditedPaths),
		&e.SubmittedBy,
		&e.State,
		&e.BatchID,
		&e.CommitID,
		&e.FailureReason,
		&e.LastError,
		&e.ValidationAttempts,
		&e.InfraAttempts,
		&e.CreatedAt,
		&e.UpdatedAt,
		&finishedAt,
	); err != nil {
		return storage.LandQueueEntry{}, err
	}
	e.CreatedAt = e.CreatedAt.UTC()
	e.UpdatedAt = e.UpdatedAt.UTC()
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		e.FinishedAt = &t
	}
	if len(e.EditedPaths) == 0 {
		e.EditedPaths = nil
	}
	return e, nil
}

func scanLandQueueEntryRows(rows *sql.Rows) (storage.LandQueueEntry, error) {
	return scanLandQueueEntryRow(rows)
}

func (s *LandQueueStore) UpsertLandQueueEntry(ctx context.Context, entry storage.LandQueueEntry) error {
	entry.ID = strings.TrimSpace(entry.ID)
	entry.Account = strings.TrimSpace(entry.Account)
	entry.SliceName = strings.TrimSpace(entry.SliceName)
	entry.TargetRef = strings.TrimSpace(entry.TargetRef)
	if entry.TargetRef == "" {
		entry.TargetRef = storage.DefaultTargetRef
	}
	entry.ChangesetID = strings.TrimSpace(entry.ChangesetID)
	entry.ExpectedPatchsetID = strings.TrimSpace(entry.ExpectedPatchsetID)
	entry.SubmittedBy = strings.TrimSpace(entry.SubmittedBy)
	entry.State = strings.TrimSpace(entry.State)
	entry.BatchID = strings.TrimSpace(entry.BatchID)
	entry.CommitID = strings.TrimSpace(entry.CommitID)
	entry.FailureReason = strings.TrimSpace(entry.FailureReason)
	entry.LastError = strings.TrimSpace(entry.LastError)
	if entry.ID == "" || entry.Account == "" || entry.SliceName == "" || entry.ChangesetID == "" || entry.State == "" {
		return fmt.Errorf("%w: id, account, slice_name, changeset_id, and state are required", ErrInvalid)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	createdAt := entry.CreatedAt.UTC().Truncate(time.Microsecond)
	if createdAt.IsZero() {
		createdAt = now
	}
	updatedAt := entry.UpdatedAt.UTC().Truncate(time.Microsecond)
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	var finishedAt sql.NullTime
	if entry.FinishedAt != nil && !entry.FinishedAt.IsZero() {
		finishedAt = sql.NullTime{Time: entry.FinishedAt.UTC().Truncate(time.Microsecond), Valid: true}
	}
	editedPaths := entry.EditedPaths
	if editedPaths == nil {
		editedPaths = []string{}
	}

	cols := []string{
		"id", "account", "slice_name", "target_ref", "changeset_id", "expected_patchset_id",
		"edited_paths_json", "submitted_by", "state", "batch_id", "commit_id",
		"failure_reason", "last_error", "validation_attempts", "infra_attempts",
		"created_at", "updated_at", "finished_at",
	}
	valueExprs := []string{
		"$1", "$2", "$3", "$4", "$5", "$6",
		"$7", "$8", "$9", "$10", "$11",
		"$12", "$13", "$14", "$15",
		"$16", "$17", "$18",
	}
	updateCols := []string{
		"account", "slice_name", "target_ref", "changeset_id", "expected_patchset_id",
		"edited_paths_json", "submitted_by", "state", "batch_id", "commit_id",
		"failure_reason", "last_error", "validation_attempts", "infra_attempts",
		"updated_at", "finished_at",
	}
	query := upsertDoUpdateValuesSQL(dialectForDB(s.db), "land_queue_entries", cols, valueExprs, []string{"id"}, updateCols, nil)
	args := []any{
		entry.ID,
		entry.Account,
		entry.SliceName,
		entry.TargetRef,
		entry.ChangesetID,
		entry.ExpectedPatchsetID,
		jsonVal(editedPaths),
		entry.SubmittedBy,
		entry.State,
		entry.BatchID,
		entry.CommitID,
		entry.FailureReason,
		entry.LastError,
		entry.ValidationAttempts,
		entry.InfraAttempts,
		createdAt,
		updatedAt,
		finishedAt,
	}
	if storage.IsTerminalLandQueueState(entry.State) {
		_, err := s.db.ExecContext(ctx, query, args...)
		return err
	}
	if err := s.globalFreeze.check("upsert_land_queue_entry", entry.TargetRef, entry.Account, entry.ID); err != nil {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, entry.Account, entry.TargetRef)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, entry.Account, entry.TargetRef, "land_queue_upserted", entry.ID)
		}
		return nil
	})
}

func (s *LandQueueStore) GetLandQueueEntry(ctx context.Context, id string) (storage.LandQueueEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	const q = `
		select ` + landQueueEntryColumns + `
		from land_queue_entries
		where id = $1
	`
	entry, err := scanLandQueueEntryRow(s.readDB().QueryRowContext(ctx, q, id))
	if errors.Is(err, sql.ErrNoRows) && s.readPool != nil {
		entry, err = scanLandQueueEntryRow(s.db.QueryRowContext(ctx, q, id))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	return entry, err
}

func (s *LandQueueStore) GetLatestLandQueueEntryByChangeset(ctx context.Context, changesetID string) (storage.LandQueueEntry, error) {
	csID := strings.TrimSpace(changesetID)
	if csID == "" {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	const q = `
		select ` + landQueueEntryColumns + `
		from land_queue_entries
		where changeset_id = $1
		order by created_at desc, updated_at desc, id desc
		limit 1
	`
	entry, err := scanLandQueueEntryRow(s.readDB().QueryRowContext(ctx, q, csID))
	if errors.Is(err, sql.ErrNoRows) && s.readPool != nil {
		entry, err = scanLandQueueEntryRow(s.db.QueryRowContext(ctx, q, csID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storage.LandQueueEntry{}, storage.ErrNotFound
	}
	return entry, err
}

func (s *LandQueueStore) ListLandQueueEntries(ctx context.Context, account, sliceName, targetRef string, includeTerminal bool, limit int) ([]storage.LandQueueEntry, error) {
	account = strings.TrimSpace(account)
	sliceName = strings.TrimSpace(sliceName)
	targetRef = strings.TrimSpace(targetRef)

	var (
		conds []string
		args  []any
	)
	addCond := func(col, val string) {
		if val == "" {
			return
		}
		args = append(args, val)
		conds = append(conds, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	addCond("account", account)
	addCond("slice_name", sliceName)
	addCond("target_ref", targetRef)
	if !includeTerminal {
		conds = append(conds, "state not in "+landQueueTerminalStatesSQL)
	}

	var b strings.Builder
	b.WriteString("select " + landQueueEntryColumns + " from land_queue_entries")
	if len(conds) > 0 {
		b.WriteString(" where ")
		b.WriteString(strings.Join(conds, " and "))
	}
	b.WriteString(" order by created_at asc, id asc")
	if limit > 0 {
		args = append(args, limit)
		fmt.Fprintf(&b, " limit $%d", len(args))
	}
	return querySlice(ctx, s.readDB(), scanLandQueueEntryRows, b.String(), args...)
}

func (s *LandQueueStore) ListActiveLandQueueEntries(ctx context.Context) ([]storage.LandQueueEntry, error) {
	return querySlice(ctx, s.db, scanLandQueueEntryRows, `
		select `+landQueueEntryColumns+`
		from land_queue_entries
		where state not in `+landQueueTerminalStatesSQL+`
		order by created_at asc, id asc
	`)
}

func (s *LandQueueStore) PruneTerminalLandQueueEntries(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 || before.IsZero() {
		return 0, nil
	}
	cutoff := before.UTC().Truncate(time.Microsecond)
	ids, err := querySlice(ctx, s.db, scanString, `
		select id
		from land_queue_entries
		where finished_at is not null
		  and finished_at < $1
		  and state in `+landQueueTerminalStatesSQL+`
		order by finished_at asc, id asc
		limit $2
	`, cutoff, limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	var deleted int64
	err = sqldb.ChunkSlice(ids, sqlPruneSingleKeyChunkSize, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := make([]any, 0, 1+len(inArgs))
		args = append(args, cutoff)
		args = append(args, inArgs...)
		res, err := s.db.ExecContext(ctx, `
			delete from land_queue_entries
			where finished_at is not null
			  and finished_at < $1
			  and state in `+landQueueTerminalStatesSQL+`
			  and id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted += n
		return nil
	})
	return deleted, err
}
