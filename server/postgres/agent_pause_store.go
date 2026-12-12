package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

type AgentPauseStore struct {
	db *sql.DB
}

func normalizeAgentPauseScope(scopeKind, scopeID string) (string, string, error) {
	kind := strings.ToLower(strings.TrimSpace(scopeKind))
	id := strings.TrimSpace(scopeID)
	if kind != storage.AgentPauseScopeAccount && kind != storage.AgentPauseScopeSlice {
		return "", "", fmt.Errorf("%w: invalid agent pause scope kind %q", ErrInvalid, scopeKind)
	}
	if id == "" {
		return "", "", fmt.Errorf("%w: agent pause scope_id is required", ErrInvalid)
	}
	return kind, id, nil
}

func (s *AgentPauseStore) GetAgentPauseState(ctx context.Context, scopeKind, scopeID string) (storage.AgentPauseState, error) {
	kind, id, err := normalizeAgentPauseScope(scopeKind, scopeID)
	if err != nil {
		return storage.AgentPauseState{}, err
	}
	var st storage.AgentPauseState
	var pausedAt sql.NullTime
	var updatedAt time.Time
	err = s.db.QueryRowContext(ctx, `
		select scope_kind, scope_id, automations_paused, agent_submits_paused,
		       reason, paused_by_subject_id, paused_at, updated_at
		from agent_pause_states
		where scope_kind = $1 and scope_id = $2
	`, kind, id).Scan(
		&st.ScopeKind, &st.ScopeID, &st.AutomationsPaused, &st.AgentSubmitsPaused,
		&st.Reason, &st.PausedBySubjectID, &pausedAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.AgentPauseState{ScopeKind: kind, ScopeID: id}, nil
	}
	if err != nil {
		return storage.AgentPauseState{}, err
	}
	if pausedAt.Valid {
		st.PausedAt = pausedAt.Time.UTC()
	}
	st.UpdatedAt = updatedAt.UTC()
	return st, nil
}

func (s *AgentPauseStore) SetAgentPauseState(ctx context.Context, in storage.SetAgentPauseInput) (storage.AgentPauseState, error) {
	kind, id, err := normalizeAgentPauseScope(in.ScopeKind, in.ScopeID)
	if err != nil {
		return storage.AgentPauseState{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	reason := strings.TrimSpace(in.Reason)
	if len(reason) > 500 {
		reason = reason[:500]
	}
	actor := strings.TrimSpace(in.ActorSubjectID)
	paused := in.AutomationsPaused || in.AgentSubmitsPaused
	var pausedAt any
	if paused {
		pausedAt = now
	} else {
		reason = ""
		actor = ""
		pausedAt = nil
	}
	if isMySQLDB(s.db) {
		_, err = s.db.ExecContext(ctx, `
			insert into agent_pause_states(
				scope_kind, scope_id, automations_paused, agent_submits_paused,
				reason, paused_by_subject_id, paused_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8)
			on duplicate key update
				automations_paused = values(automations_paused),
				agent_submits_paused = values(agent_submits_paused),
				reason = values(reason),
				paused_by_subject_id = values(paused_by_subject_id),
				paused_at = values(paused_at),
				updated_at = values(updated_at)
		`, kind, id, in.AutomationsPaused, in.AgentSubmitsPaused, reason, actor, pausedAt, now)
	} else {
		_, err = s.db.ExecContext(ctx, `
			insert into agent_pause_states(
				scope_kind, scope_id, automations_paused, agent_submits_paused,
				reason, paused_by_subject_id, paused_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8)
			on conflict (scope_kind, scope_id) do update set
				automations_paused = excluded.automations_paused,
				agent_submits_paused = excluded.agent_submits_paused,
				reason = excluded.reason,
				paused_by_subject_id = excluded.paused_by_subject_id,
				paused_at = excluded.paused_at,
				updated_at = excluded.updated_at
		`, kind, id, in.AutomationsPaused, in.AgentSubmitsPaused, reason, actor, pausedAt, now)
	}
	if err != nil {
		return storage.AgentPauseState{}, err
	}
	st := storage.AgentPauseState{
		ScopeKind:          kind,
		ScopeID:            id,
		AutomationsPaused:  in.AutomationsPaused,
		AgentSubmitsPaused: in.AgentSubmitsPaused,
		Reason:             reason,
		PausedBySubjectID:  actor,
		UpdatedAt:          now,
	}
	if paused {
		st.PausedAt = now
	}
	return st, nil
}

func (s *AgentPauseStore) EffectiveAgentPauseState(ctx context.Context, account, sliceID string) (storage.AgentPauseState, error) {
	acct := strings.TrimSpace(account)
	sid := strings.TrimSpace(sliceID)
	var out storage.AgentPauseState
	if sid != "" {
		out = storage.AgentPauseState{ScopeKind: storage.AgentPauseScopeSlice, ScopeID: sid}
	} else {
		out = storage.AgentPauseState{ScopeKind: storage.AgentPauseScopeAccount, ScopeID: acct}
	}
	if acct != "" {
		st, err := s.GetAgentPauseState(ctx, storage.AgentPauseScopeAccount, acct)
		if err != nil {
			return storage.AgentPauseState{}, err
		}
		if st.AutomationsPaused || st.AgentSubmitsPaused {
			out.AutomationsPaused = out.AutomationsPaused || st.AutomationsPaused
			out.AgentSubmitsPaused = out.AgentSubmitsPaused || st.AgentSubmitsPaused
			if out.Reason == "" {
				out.Reason = st.Reason
			}
			if out.PausedBySubjectID == "" {
				out.PausedBySubjectID = st.PausedBySubjectID
			}
			if out.PausedAt.IsZero() {
				out.PausedAt = st.PausedAt
			}
			if st.UpdatedAt.After(out.UpdatedAt) {
				out.UpdatedAt = st.UpdatedAt
			}
		}
	}
	if sid != "" {
		st, err := s.GetAgentPauseState(ctx, storage.AgentPauseScopeSlice, sid)
		if err != nil {
			return storage.AgentPauseState{}, err
		}
		if st.AutomationsPaused || st.AgentSubmitsPaused {
			out.AutomationsPaused = out.AutomationsPaused || st.AutomationsPaused
			out.AgentSubmitsPaused = out.AgentSubmitsPaused || st.AgentSubmitsPaused
			if st.Reason != "" {
				out.Reason = st.Reason
			}
			if st.PausedBySubjectID != "" {
				out.PausedBySubjectID = st.PausedBySubjectID
			}
			if !st.PausedAt.IsZero() {
				out.PausedAt = st.PausedAt
			}
			if st.UpdatedAt.After(out.UpdatedAt) {
				out.UpdatedAt = st.UpdatedAt
			}
		}
	}
	return out, nil
}
