package memory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

type AgentPauseStore struct {
	b *backend
}

func agentPauseKey(scopeKind, scopeID string) (string, string, string, error) {
	kind := strings.ToLower(strings.TrimSpace(scopeKind))
	id := strings.TrimSpace(scopeID)
	if kind != storage.AgentPauseScopeAccount && kind != storage.AgentPauseScopeSlice {
		return "", "", "", fmt.Errorf("%w: invalid agent pause scope kind %q", storage.ErrInvalid, scopeKind)
	}
	if id == "" {
		return "", "", "", fmt.Errorf("%w: agent pause scope_id is required", storage.ErrInvalid)
	}
	return kind + "\x00" + id, kind, id, nil
}

func (s *AgentPauseStore) GetAgentPauseState(_ context.Context, scopeKind, scopeID string) (storage.AgentPauseState, error) {
	key, kind, id, err := agentPauseKey(scopeKind, scopeID)
	if err != nil {
		return storage.AgentPauseState{}, err
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if st, ok := s.b.agentPauseStates[key]; ok {
		return st, nil
	}
	return storage.AgentPauseState{ScopeKind: kind, ScopeID: id}, nil
}

func (s *AgentPauseStore) SetAgentPauseState(_ context.Context, in storage.SetAgentPauseInput) (storage.AgentPauseState, error) {
	key, kind, id, err := agentPauseKey(in.ScopeKind, in.ScopeID)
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
	st := storage.AgentPauseState{
		ScopeKind:          kind,
		ScopeID:            id,
		AutomationsPaused:  in.AutomationsPaused,
		AgentSubmitsPaused: in.AgentSubmitsPaused,
		UpdatedAt:          now,
	}
	if paused {
		st.Reason = reason
		st.PausedBySubjectID = actor
		st.PausedAt = now
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.agentPauseStates == nil {
		s.b.agentPauseStates = make(map[string]storage.AgentPauseState)
	}
	s.b.agentPauseStates[key] = st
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
