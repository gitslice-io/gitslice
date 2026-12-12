-- Phase 3 Software Factory: atomic issue claims (leases) and account/slice
-- autonomous agent kill-switch state.

ALTER TABLE issues
    ADD COLUMN claimed_by_subject_id VARCHAR(96) NOT NULL DEFAULT '';

ALTER TABLE issues
    ADD COLUMN claim_run_id VARCHAR(96) NOT NULL DEFAULT '';

ALTER TABLE issues
    ADD COLUMN claim_expires_at DATETIME(6) NULL;

CREATE INDEX idx_issues_claim_expires
    ON issues (slice_id, claim_expires_at);

CREATE TABLE IF NOT EXISTS agent_pause_states (
    scope_kind VARCHAR(24) NOT NULL,
    scope_id VARCHAR(255) NOT NULL,
    automations_paused TINYINT(1) NOT NULL DEFAULT 0,
    agent_submits_paused TINYINT(1) NOT NULL DEFAULT 0,
    reason VARCHAR(512) NOT NULL DEFAULT '',
    paused_by_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    paused_at DATETIME(6) NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (scope_kind, scope_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
