package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/objectid"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// AgentStore is the PostgreSQL implementation of storage.AgentStore for the
// bring-your-own-agent feature. See design/16_bring_your_own_agent.md.
type AgentStore struct {
	db *sql.DB
}

func (s *AgentStore) RegisterDaemon(ctx context.Context, in storage.AgentDaemonInput) (*corev1.AgentDaemon, error) {
	// Reuse the daemon row for the same account+name so a restart keeps its id.
	var id string
	err := s.db.QueryRowContext(ctx, `
		select id from agent_daemons where account = $1 and name = $2
	`, in.Account, in.Name).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id, err = objectid.RandomID("agent")
		if err != nil {
			return nil, err
		}
		if _, err := s.db.ExecContext(ctx, `
			insert into agent_daemons(id, subject_id, account, name, runtime, version, status, last_seen_at)
			values ($1, $2, $3, $4, $5, $6, 'online', now())
		`, id, in.SubjectID, in.Account, in.Name, in.Runtime, in.Version); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if _, err := s.db.ExecContext(ctx, `
			update agent_daemons set runtime = $2, version = $3, status = 'online', standby_until = null, last_seen_at = now()
			where id = $1
		`, id, in.Runtime, in.Version); err != nil {
			return nil, err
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
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until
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
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until
		from agent_daemons
		where id = any($1)
	`, ids)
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

// RenameDaemon sets the name a daemon is shown by; "" clears it. It fails with
// storage.ErrConflict when another daemon of the account is shown by the name.
func (s *AgentStore) RenameDaemon(ctx context.Context, daemonID, displayName string) (*corev1.AgentDaemon, error) {
	res, err := s.db.ExecContext(ctx, `
		update agent_daemons set label = $2
		where id = $1
		  and not exists (
		    select 1 from agent_daemons other
		    where other.account = agent_daemons.account and other.id <> agent_daemons.id
		      and $2 <> '' and lower(coalesce(nullif(other.label, ''), other.name)) = lower($2)
		  )
	`, daemonID, displayName)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetDaemon(ctx, daemonID); err != nil {
			return nil, err
		}
		return nil, storage.ErrConflict
	}
	return s.GetDaemon(ctx, daemonID)
}

func (s *AgentStore) ListDaemons(ctx context.Context, subjectID string) ([]*corev1.AgentDaemon, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until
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
	_, err := s.db.ExecContext(ctx, `
		insert into daemon_slice_exposures(daemon_id, slice_id, exposed_by)
		values ($1, $2, $3)
		on conflict (daemon_id, slice_id) do nothing
	`, daemonID, sliceID, exposedBy)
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
	rows, err := s.db.QueryContext(ctx, `
		select daemon_id, slice_id from daemon_slice_exposures where daemon_id = any($1) order by created_at, slice_id
	`, daemonIDs)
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
		select d.id, d.account, d.name, d.runtime, d.version, d.status, d.last_seen_at, d.created_at, d.label, d.standby_until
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

// ListDaemonsForAccounts lists the daemons registered under the accounts.
func (s *AgentStore) ListDaemonsForAccounts(ctx context.Context, accounts []string) ([]*corev1.AgentDaemon, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, label, standby_until
		from agent_daemons where account = any($1) order by created_at asc
	`, accounts)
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

func (s *AgentStore) CreateConversation(ctx context.Context, in storage.ConversationInput) (*corev1.Conversation, error) {
	id, err := objectid.RandomID("conv")
	if err != nil {
		return nil, err
	}
	role, err := storage.NormalizeConversationRole(in.Role)
	if err != nil {
		return nil, err
	}
	subdir := "conversations/" + id
	if _, err := s.db.ExecContext(ctx, `
		insert into agent_conversations(id, daemon_id, subject_id, slice_id, account, slice_name, title, status, role, workspace_subdir, next_seq)
		values ($1, $2, $3, $4, $5, $6, $7, 'active', $8, $9, 1)
	`, id, in.DaemonID, in.SubjectID, in.SliceID, in.Account, in.SliceName, in.Title, role, subdir); err != nil {
		return nil, err
	}
	return s.GetConversation(ctx, id)
}

func (s *AgentStore) GetConversation(ctx context.Context, conversationID string) (*corev1.Conversation, error) {
	row := s.db.QueryRowContext(ctx, `
		select id, daemon_id, slice_id, account, slice_name, title, status, role, workspace_subdir, created_at, updated_at
		from agent_conversations where id = $1
	`, conversationID)
	return scanConversation(row)
}

func (s *AgentStore) ListConversations(ctx context.Context, filter storage.ConversationFilter) ([]*corev1.Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, daemon_id, slice_id, account, slice_name, title, status, role, workspace_subdir, created_at, updated_at
		from agent_conversations
		where ($1 = '' or slice_id = $1) and ($2 = '' or daemon_id = $2) and ($3 = '' or subject_id = $3)
		order by created_at asc
	`, filter.SliceID, filter.DaemonID, filter.SubjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.Conversation
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *AgentStore) SetConversationStatus(ctx context.Context, conversationID, status string) error {
	res, err := s.db.ExecContext(ctx, `
		update agent_conversations set status = $2, updated_at = now() where id = $1
	`, conversationID, status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return nil
}

func (s *AgentStore) AppendEvent(ctx context.Context, conversationID, role, eventType, text, dataJSON, itemID string, clientSeq int64) (*corev1.ConversationEvent, bool, error) {
	type appendResult struct {
		ev      *corev1.ConversationEvent
		created bool
	}
	res, err := inTx(ctx, s.db, func(tx *sql.Tx) (appendResult, error) {
		// Dedup resends: if the daemon's per-conversation client_seq was already
		// stored, return the existing event without advancing the server seq.
		if clientSeq > 0 {
			existing, err := scanEventRow(tx.QueryRowContext(ctx, `
				select id, conversation_id, seq, role, type, text, data_json, created_at, item_id, client_seq
				from agent_conversation_events
				where conversation_id = $1 and client_seq = $2
			`, conversationID, clientSeq))
			if err == nil {
				return appendResult{ev: existing, created: false}, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return appendResult{}, err
			}
		}

		var seq int64
		err := tx.QueryRowContext(ctx, `
			update agent_conversations set next_seq = next_seq + 1, updated_at = now()
			where id = $1 returning next_seq - 1
		`, conversationID).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return appendResult{}, storage.ErrNotFound
		}
		if err != nil {
			return appendResult{}, err
		}

		id, err := objectid.RandomID("ev")
		if err != nil {
			return appendResult{}, err
		}
		var createdAt time.Time
		err = tx.QueryRowContext(ctx, `
			insert into agent_conversation_events(id, conversation_id, seq, role, type, text, data_json, item_id, client_seq)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9) returning created_at
		`, id, conversationID, seq, role, eventType, text, dataJSON, itemID, clientSeq).Scan(&createdAt)
		if err != nil {
			return appendResult{}, err
		}
		return appendResult{
			ev: &corev1.ConversationEvent{
				Id:             id,
				ConversationId: conversationID,
				Seq:            seq,
				Role:           role,
				Type:           eventType,
				Text:           text,
				DataJson:       dataJSON,
				CreatedAt:      createdAt.UTC().Format(time.RFC3339Nano),
				ItemId:         itemID,
				ClientSeq:      clientSeq,
			},
			created: true,
		}, nil
	})
	if err != nil {
		return nil, false, err
	}
	return res.ev, res.created, nil
}

// scanEventRow scans a single agent_conversation_events row (with client_seq) in
// the standard column order into a ConversationEvent.
func scanEventRow(row interface{ Scan(...any) error }) (*corev1.ConversationEvent, error) {
	var (
		ev        corev1.ConversationEvent
		createdAt time.Time
	)
	if err := row.Scan(&ev.Id, &ev.ConversationId, &ev.Seq, &ev.Role, &ev.Type, &ev.Text, &ev.DataJson, &createdAt, &ev.ItemId, &ev.ClientSeq); err != nil {
		return nil, err
	}
	ev.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &ev, nil
}

func (s *AgentStore) ListEvents(ctx context.Context, conversationID string, afterSeq int64) ([]*corev1.ConversationEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, conversation_id, seq, role, type, text, data_json, created_at, item_id, client_seq
		from agent_conversation_events
		where conversation_id = $1 and seq > $2 order by seq asc
	`, conversationID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.ConversationEvent
	for rows.Next() {
		ev, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *AgentStore) UnansweredUserEvents(ctx context.Context, conversationID string) ([]*corev1.ConversationEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, conversation_id, seq, role, type, text, data_json, created_at, item_id, client_seq
		from agent_conversation_events
		where conversation_id = $1 and role = 'user' and type = 'message'
		  and seq > coalesce((select max(seq) from agent_conversation_events
		                      where conversation_id = $1 and role <> 'user'), 0)
		order by seq asc
	`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.ConversationEvent
	for rows.Next() {
		ev, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *AgentStore) ListEventsRange(ctx context.Context, conversationID string, afterSeq, beforeSeq, limit int64) ([]*corev1.ConversationEvent, error) {
	// With a limit we want the newest `limit` events in the window, so fetch seq
	// desc and reverse below; without one, fetch the whole window ascending.
	order := "asc"
	if limit > 0 {
		order = "desc"
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, conversation_id, seq, role, type, text, data_json, created_at, item_id, client_seq
		from agent_conversation_events
		where conversation_id = $1 and seq > $2 and ($3 <= 0 or seq <= $3)
		order by seq `+order+`
		limit case when $4 > 0 then $4 else null end
	`, conversationID, afterSeq, beforeSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.ConversationEvent
	for rows.Next() {
		ev, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if limit > 0 {
		// Fetched newest-first; reverse so the caller gets ascending seq order.
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

func (s *AgentStore) LatestEventSeq(ctx context.Context, conversationID string) (int64, error) {
	var seq sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `
		select max(seq) from agent_conversation_events where conversation_id = $1
	`, conversationID).Scan(&seq); err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

func scanDaemon(row scanner) (*corev1.AgentDaemon, error) {
	var (
		d                     corev1.AgentDaemon
		lastSeenAt, createdAt time.Time
		standbyUntil          sql.NullTime
	)
	if err := row.Scan(&d.Id, &d.Account, &d.Name, &d.Runtime, &d.Version, &d.Status, &lastSeenAt, &createdAt, &d.DisplayName, &standbyUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	d.LastSeenAt = lastSeenAt.UTC().Format(time.RFC3339Nano)
	d.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	d.Status = storage.EffectiveDaemonStatus(d.Status, lastSeenAt, standbyUntil.Time, time.Now())
	return &d, nil
}

func scanConversation(row scanner) (*corev1.Conversation, error) {
	var (
		c                    corev1.Conversation
		account, sliceName   string
		createdAt, updatedAt time.Time
	)
	if err := row.Scan(&c.Id, &c.DaemonId, &c.SliceId, &account, &sliceName, &c.Title, &c.Status, &c.Role, &c.WorkspaceSubdir, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	c.Slice = &corev1.SliceRef{Account: account, Slice: sliceName}
	c.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	c.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	return &c, nil
}
