package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
)

// DomainEventStore persists durable, monotonically ordered domain_events rows
// in PostgreSQL or MySQL/TiDB.
type DomainEventStore struct {
	db *sql.DB
}

func (s *DomainEventStore) AppendDomainEvent(ctx context.Context, ev storage.DomainEvent) (int64, error) {
	return appendDomainEvent(ctx, s.db, dialectForDB(s.db), ev)
}

// AppendDomainEventTx records a domain event inside an existing SQL transaction.
func (s *DomainEventStore) AppendDomainEventTx(ctx context.Context, tx *sql.Tx, ev storage.DomainEvent) (int64, error) {
	if tx == nil {
		return s.AppendDomainEvent(ctx, ev)
	}
	return appendDomainEvent(ctx, tx, dialectForDB(s.db), ev)
}

// AppendDomainEventAnyTx implements transactional recording for generic tx
// callers (such as eventbus.TxRecorder) without coupling them to postgres.
func (s *DomainEventStore) AppendDomainEventAnyTx(ctx context.Context, tx any, ev storage.DomainEvent) (int64, error) {
	if sqlTx, ok := tx.(*sql.Tx); ok && sqlTx != nil {
		return s.AppendDomainEventTx(ctx, sqlTx, ev)
	}
	return s.AppendDomainEvent(ctx, ev)
}

func appendDomainEvent(ctx context.Context, db dbtx, d interface{ SupportsReturning() bool }, ev storage.DomainEvent) (int64, error) {
	ev.Kind = strings.TrimSpace(ev.Kind)
	if ev.Kind == "" {
		return 0, fmt.Errorf("%w: domain event kind is required", storage.ErrInvalid)
	}
	if strings.TrimSpace(ev.ID) == "" {
		id, err := objectid.RandomID("devt")
		if err != nil {
			return 0, err
		}
		ev.ID = id
	}
	ev.Account = strings.ToLower(strings.TrimSpace(ev.Account))
	ev.SliceKey = strings.ToLower(strings.TrimSpace(ev.SliceKey))
	ev.ChangesetID = strings.TrimSpace(ev.ChangesetID)
	ev.RunID = strings.TrimSpace(ev.RunID)
	ev.EntityID = strings.TrimSpace(ev.EntityID)
	ev.RecipientSubjectID = strings.TrimSpace(ev.RecipientSubjectID)
	ev.ActorSubjectID = strings.TrimSpace(ev.ActorSubjectID)
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		ev.CreatedAt = ev.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	if d != nil && d.SupportsReturning() {
		var seq int64
		if err := db.QueryRowContext(ctx, `
			insert into domain_events (
				id, kind, account, slice_key, changeset_id, run_id, entity_id,
				recipient_subject_id, actor_subject_id, data, created_at
			) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			returning seq
		`,
			ev.ID, ev.Kind, ev.Account, ev.SliceKey, ev.ChangesetID, ev.RunID, ev.EntityID,
			ev.RecipientSubjectID, ev.ActorSubjectID, ev.Data, ev.CreatedAt,
		).Scan(&seq); err != nil {
			return 0, err
		}
		return seq, nil
	}
	res, err := db.ExecContext(ctx, `
		insert into domain_events (
			id, kind, account, slice_key, changeset_id, run_id, entity_id,
			recipient_subject_id, actor_subject_id, data, created_at
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`,
		ev.ID, ev.Kind, ev.Account, ev.SliceKey, ev.ChangesetID, ev.RunID, ev.EntityID,
		ev.RecipientSubjectID, ev.ActorSubjectID, ev.Data, ev.CreatedAt,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *DomainEventStore) ListDomainEventsAfter(ctx context.Context, afterSeq int64, filter storage.DomainEventFilter, limit int) ([]storage.DomainEvent, error) {
	if filter.Empty() {
		return nil, nil
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	args := []any{afterSeq}
	nextArg := 2
	var clauses []string

	addInClause := func(col string, vals []string, lower bool) {
		clean := make([]string, 0, len(vals))
		seen := make(map[string]struct{}, len(vals))
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if lower {
				v = strings.ToLower(v)
			}
			if v == "" {
				continue
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			clean = append(clean, v)
		}
		if len(clean) == 0 {
			return
		}
		inSQL, inArgs := inClauseStrings(nextArg, clean)
		nextArg += len(inArgs)
		args = append(args, inArgs...)
		clauses = append(clauses, fmt.Sprintf("%s in (%s)", col, inSQL))
	}

	addInClause("changeset_id", filter.ChangesetIDs, false)
	addInClause("slice_key", filter.SliceKeys, true)
	addInClause("run_id", filter.RunIDs, false)
	addInClause("account", filter.Accounts, true)
	if recipient := strings.TrimSpace(filter.RecipientSubjectID); recipient != "" {
		clauses = append(clauses, fmt.Sprintf("recipient_subject_id = $%d", nextArg))
		args = append(args, recipient)
		nextArg++
	}
	if len(clauses) == 0 {
		return nil, nil
	}
	limitArg := nextArg
	args = append(args, limit)

	query := fmt.Sprintf(`
		select seq, id, kind, account, slice_key, changeset_id, run_id, entity_id,
		       recipient_subject_id, actor_subject_id, coalesce(data, ''), created_at
		from domain_events
		where seq > $1 and (%s)
		order by seq asc
		limit $%d
	`, strings.Join(clauses, " or "), limitArg)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []storage.DomainEvent
	for rows.Next() {
		var ev storage.DomainEvent
		if err := rows.Scan(
			&ev.Seq, &ev.ID, &ev.Kind, &ev.Account, &ev.SliceKey,
			&ev.ChangesetID, &ev.RunID, &ev.EntityID,
			&ev.RecipientSubjectID, &ev.ActorSubjectID, &ev.Data, &ev.CreatedAt,
		); err != nil {
			return nil, err
		}
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *DomainEventStore) DomainEventSeqBounds(ctx context.Context) (int64, int64, error) {
	var earliest, latest int64
	if err := s.db.QueryRowContext(ctx, `
		select coalesce(min(seq), 0), coalesce(max(seq), 0)
		from domain_events
	`).Scan(&earliest, &latest); err != nil {
		return 0, 0, err
	}
	return earliest, latest, nil
}

const pruneDomainEventsBatchSize = 1000

func (s *DomainEventStore) PruneDomainEvents(ctx context.Context, before time.Time) error {
	cutoff := before.UTC()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := s.db.QueryContext(ctx, `
			select seq
			from domain_events
			where created_at < $1
			order by created_at asc, seq asc
			limit $2
		`, cutoff, pruneDomainEventsBatchSize)
		if err != nil {
			return err
		}
		var seqs []int64
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				_ = rows.Close()
				return err
			}
			seqs = append(seqs, seq)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(seqs) == 0 {
			return nil
		}
		var b strings.Builder
		args := make([]any, len(seqs))
		for i, seq := range seqs {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "$%d", i+1)
			args[i] = seq
		}
		if _, err := s.db.ExecContext(ctx, `delete from domain_events where seq in (`+b.String()+`)`, args...); err != nil {
			return err
		}
		if len(seqs) < pruneDomainEventsBatchSize {
			return nil
		}
	}
}

var _ storage.DomainEventStore = (*DomainEventStore)(nil)
