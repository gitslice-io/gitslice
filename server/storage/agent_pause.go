package storage

import (
	"context"
	"time"
)

const (
	AgentPauseScopeAccount = "account"
	AgentPauseScopeSlice   = "slice"
)

// AgentPauseState represents the emergency autonomous-agent kill-switch state
// for an account or a slice.
type AgentPauseState struct {
	ScopeKind          string
	ScopeID            string
	AutomationsPaused  bool
	AgentSubmitsPaused bool
	Reason             string
	PausedBySubjectID  string
	PausedAt           time.Time
	UpdatedAt          time.Time
}

type SetAgentPauseInput struct {
	ScopeKind          string // "account" or "slice"
	ScopeID            string // account slug or slice ID
	AutomationsPaused  bool
	AgentSubmitsPaused bool
	Reason             string
	ActorSubjectID     string
}

// AgentPauseStore persists emergency autonomous-agent kill-switch state at the
// account and slice scopes.
type AgentPauseStore interface {
	GetAgentPauseState(ctx context.Context, scopeKind, scopeID string) (AgentPauseState, error)
	SetAgentPauseState(ctx context.Context, in SetAgentPauseInput) (AgentPauseState, error)
	// EffectiveAgentPauseState combines account-wide and optional slice-level
	// pause states (either pausing automations or agent submits takes effect).
	EffectiveAgentPauseState(ctx context.Context, account, sliceID string) (AgentPauseState, error)
}
