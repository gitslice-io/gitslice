package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// AgentStore is the PostgreSQL implementation of storage.AgentStore for the
// bring-your-own-agent feature. See design/16_bring_your_own_agent.md.
type AgentStore struct {
	db *sql.DB
}

func (s *AgentStore) RegisterDaemon(ctx context.Context, in storage.AgentDaemonInput) (*corev1.AgentDaemon, error) {
	metaBytes, err := storage.MarshalRunnerMetadata(in.Metadata)
	if err != nil {
		return nil, err
	}
	var metaArg any
	if len(metaBytes) > 0 {
		metaArg = metaBytes
	}

	// Reuse the daemon row for the same account+name so a restart keeps its id.
	var id string
	err = s.db.QueryRowContext(ctx, `
		select id from agent_daemons where account = $1 and name = $2
	`, in.Account, in.Name).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id, err = objectid.RandomID("agent")
		if err != nil {
			return nil, err
		}
		if _, err := s.db.ExecContext(ctx, `
			insert into agent_daemons(id, subject_id, account, name, runtime, version, status, last_seen_at, metadata)
			values ($1, $2, $3, $4, $5, $6, 'online', now(), $7)
		`, id, in.SubjectID, in.Account, in.Name, in.Runtime, in.Version, metaArg); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if metaArg != nil {
			if _, err := s.db.ExecContext(ctx, `
				update agent_daemons set runtime = $2, version = $3, status = 'online', standby_until = null, last_seen_at = now(), metadata = $4
				where id = $1
			`, id, in.Runtime, in.Version, metaArg); err != nil {
				return nil, err
			}
		} else {
			if _, err := s.db.ExecContext(ctx, `
				update agent_daemons set runtime = $2, version = $3, status = 'online', standby_until = null, last_seen_at = now()
				where id = $1
			`, id, in.Runtime, in.Version); err != nil {
				return nil, err
			}
		}
	}
	return s.GetDaemon(ctx, id)
}

func (s *AgentStore) SetDaemonStatus(ctx context.Context, daemonID, status string) error {
	res, err := s.db.ExecContext(ctx, `
		update agent_daemons
		set status = $2,
		    standby_until = case when $2 = 'offline' then null else standby_until end,
		    last_seen_at = now()
		where id = $1
	`, daemonID, status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return nil
}

// SetDaemonStandby records that the daemon waits on the doorbell until
// until (design/32 layer 1), so it counts as online without polling; a zero
// until clears it.
func (s *AgentStore) SetDaemonStandby(ctx context.Context, daemonID string, until time.Time) error {
	var at any
	if !until.IsZero() {
		at = until
	}
	_, err := s.db.ExecContext(ctx, `update agent_daemons set standby_until = $2 where id = $1`, daemonID, at)
	return err
}

func (s *AgentStore) GetDaemon(ctx context.Context, daemonID string) (*corev1.AgentDaemon, error) {
	row := s.db.QueryRowContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until, metadata, runner_labels
		from agent_daemons where id = $1
	`, daemonID)
	return scanDaemon(row)
}

func (s *AgentStore) GetDaemonsByIDs(ctx context.Context, daemonIDs []string) (map[string]*corev1.AgentDaemon, error) {
	ids := make([]string, 0, len(daemonIDs))
	seen := make(map[string]struct{}, len(daemonIDs))
	for _, raw := range daemonIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return map[string]*corev1.AgentDaemon{}, nil
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until, metadata, runner_labels
		from agent_daemons
		where id in (`+inSQL+`)
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*corev1.AgentDaemon, len(ids))
	for rows.Next() {
		d, err := scanDaemon(rows)
		if err != nil {
			return nil, err
		}
		out[d.Id] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DaemonSubject returns the subject that registered the daemon.
func (s *AgentStore) DaemonSubject(ctx context.Context, daemonID string) (string, error) {
	var subjectID string
	err := s.db.QueryRowContext(ctx, `select subject_id from agent_daemons where id = $1`, daemonID).Scan(&subjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", storage.ErrNotFound
	}
	return subjectID, err
}

// DaemonSubjects returns daemon_id -> subject_id for the requested daemons.
func (s *AgentStore) DaemonSubjects(ctx context.Context, daemonIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(daemonIDs))
	ids := make([]string, 0, len(daemonIDs))
	seen := make(map[string]struct{}, len(daemonIDs))
	for _, raw := range daemonIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	rows, err := s.db.QueryContext(ctx, `
		select id, subject_id from agent_daemons where id in (`+inSQL+`)
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, subjectID string
		if err := rows.Scan(&id, &subjectID); err != nil {
			return nil, err
		}
		out[id] = subjectID
	}
	return out, rows.Err()
}

// SetDaemonLabels replaces the server-managed purpose labels on a daemon.
func (s *AgentStore) SetDaemonLabels(ctx context.Context, daemonID string, labels []string) (*corev1.AgentDaemon, error) {
	encoded, err := storage.MarshalDaemonLabels(labels)
	if err != nil {
		return nil, err
	}
	var arg any
	if len(encoded) > 0 {
		arg = encoded
	}
	res, err := s.db.ExecContext(ctx, `update agent_daemons set runner_labels = $2 where id = $1`, daemonID, arg)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetDaemon(ctx, daemonID); err != nil {
			return nil, err
		}
	}
	return s.GetDaemon(ctx, daemonID)
}

// RenameDaemon sets the name a daemon is shown by; "" clears it. It fails with
// storage.ErrConflict when another daemon of the account is shown by the name.
func (s *AgentStore) RenameDaemon(ctx context.Context, daemonID, displayName string) (*corev1.AgentDaemon, error) {
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var account string
		err := tx.QueryRowContext(ctx, `select account from agent_daemons where id = $1 for update`, daemonID).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		if displayName != "" {
			var conflict bool
			if err := tx.QueryRowContext(ctx, `
				select exists (
					select 1 from agent_daemons
					where account = $1 and id <> $2
					  and lower(coalesce(nullif(label, ''), name)) = lower($3)
				)
			`, account, daemonID, displayName).Scan(&conflict); err != nil {
				return err
			}
			if conflict {
				return storage.ErrConflict
			}
		}
		_, err = tx.ExecContext(ctx, `update agent_daemons set label = $2 where id = $1`, daemonID, displayName)
		return err
	}); err != nil {
		return nil, err
	}
	return s.GetDaemon(ctx, daemonID)
}

func (s *AgentStore) ListDaemons(ctx context.Context, subjectID string) ([]*corev1.AgentDaemon, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until, metadata, runner_labels
		from agent_daemons where subject_id = $1 order by created_at asc
	`, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.AgentDaemon
	for rows.Next() {
		d, err := scanDaemon(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *AgentStore) ExposeDaemon(ctx context.Context, daemonID, sliceID, exposedBy string) error {
	_, err := s.db.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"daemon_slice_exposures",
		[]string{"daemon_id", "slice_id", "exposed_by"},
		[]string{"$1", "$2", "$3"},
		[]string{"daemon_id", "slice_id"},
	), daemonID, sliceID, exposedBy)
	return err
}

func (s *AgentStore) UnexposeDaemon(ctx context.Context, daemonID, sliceID string) error {
	_, err := s.db.ExecContext(ctx, `delete from daemon_slice_exposures where daemon_id = $1 and slice_id = $2`, daemonID, sliceID)
	return err
}

func (s *AgentStore) DaemonExposedTo(ctx context.Context, daemonID, sliceID string) (bool, error) {
	var exposed bool
	err := s.db.QueryRowContext(ctx, `
		select exists(select 1 from daemon_slice_exposures where daemon_id = $1 and slice_id = $2)
	`, daemonID, sliceID).Scan(&exposed)
	return exposed, err
}

func (s *AgentStore) ListDaemonExposures(ctx context.Context, daemonIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(daemonIDs) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, daemonIDs)
	rows, err := s.db.QueryContext(ctx, `
		select daemon_id, slice_id from daemon_slice_exposures where daemon_id in (`+inSQL+`) order by created_at, slice_id
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var daemonID, sliceID string
		if err := rows.Scan(&daemonID, &sliceID); err != nil {
			return nil, err
		}
		out[daemonID] = append(out[daemonID], sliceID)
	}
	return out, rows.Err()
}

func (s *AgentStore) ListDaemonsExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.AgentDaemon, error) {
	rows, err := s.db.QueryContext(ctx, `
		select d.id, d.account, d.name, d.runtime, d.version, d.status, d.last_seen_at, d.created_at, d.label, d.standby_until, d.metadata, d.runner_labels
		from agent_daemons d
		join daemon_slice_exposures e on e.daemon_id = d.id
		where e.slice_id = $1
		order by d.created_at asc
	`, sliceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.AgentDaemon
	for rows.Next() {
		d, err := scanDaemon(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *AgentStore) ListDaemonsExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.AgentDaemon, error) {
	if len(sliceIDs) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(1, sliceIDs)
	rows, err := s.db.QueryContext(ctx, `
		select d.id, d.account, d.name, d.runtime, d.version, d.status, d.last_seen_at, d.created_at, d.label, d.standby_until, d.metadata, d.runner_labels
		from agent_daemons d
		where exists (
			select 1 from daemon_slice_exposures e
			where e.daemon_id = d.id and e.slice_id in (`+inSQL+`)
		)
		order by d.created_at asc
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.AgentDaemon
	for rows.Next() {
		d, err := scanDaemon(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDaemonsForAccounts lists the daemons registered under the accounts.
func (s *AgentStore) ListDaemonsForAccounts(ctx context.Context, accounts []string) ([]*corev1.AgentDaemon, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(1, accounts)
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until, metadata, runner_labels
		from agent_daemons where account in (`+inSQL+`) order by created_at asc
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.AgentDaemon
	for rows.Next() {
		d, err := scanDaemon(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func scanDaemon(row scanner) (*corev1.AgentDaemon, error) {
	var (
		d                     corev1.AgentDaemon
		lastSeenAt, createdAt time.Time
		standbyUntil          sql.NullTime
		metadataRaw           []byte
		labelsRaw             []byte
	)
	if err := row.Scan(&d.Id, &d.Account, &d.Name, &d.Runtime, &d.Version, &d.Status, &lastSeenAt, &createdAt, &d.DisplayName, &standbyUntil, &metadataRaw, &labelsRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	if len(metadataRaw) > 0 {
		if meta, err := storage.UnmarshalRunnerMetadata(metadataRaw); err == nil {
			d.Metadata = meta
		}
	}
	if len(labelsRaw) > 0 {
		if labels, err := storage.UnmarshalDaemonLabels(labelsRaw); err == nil {
			d.Labels = labels
		}
	}
	d.LastSeenAt = lastSeenAt.UTC().Format(time.RFC3339Nano)
	d.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	d.Status = storage.EffectiveDaemonStatus(d.Status, lastSeenAt, standbyUntil.Time, time.Now())
	return &d, nil
}
