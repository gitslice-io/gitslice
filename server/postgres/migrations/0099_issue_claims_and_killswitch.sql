-- Phase 3 Software Factory: atomic issue claims (leases) and account/slice
-- autonomous agent kill-switch state.

ALTER TABLE issues
    ADD COLUMN IF NOT EXISTS claimed_by_subject_id text NOT NULL DEFAULT ''::text;

ALTER TABLE issues
    ADD COLUMN IF NOT EXISTS claim_run_id text NOT NULL DEFAULT ''::text;

ALTER TABLE issues
    ADD COLUMN IF NOT EXISTS claim_expires_at timestamp with time zone;

CREATE INDEX IF NOT EXISTS idx_issues_claim_expires
    ON issues (slice_id, claim_expires_at)
    WHERE claimed_by_subject_id <> ''::text;

CREATE TABLE IF NOT EXISTS agent_pause_states (
    scope_kind text NOT NULL,
    scope_id text NOT NULL,
    automations_paused boolean NOT NULL DEFAULT false,
    agent_submits_paused boolean NOT NULL DEFAULT false,
    reason text NOT NULL DEFAULT ''::text,
    paused_by_subject_id text NOT NULL DEFAULT ''::text,
    paused_at timestamp with time zone,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (scope_kind, scope_id)
);
