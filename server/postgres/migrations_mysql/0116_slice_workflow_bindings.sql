-- Stage 4 slice-bound workflow execution grants and immutable run provenance (MySQL 8.0 / TiDB v8.5.1):
--   - automation_slice_grants with MySQL-safe inline KEYs, utf8mb4_bin, and DATETIME(6)
--   - immutable binding provenance columns on automation_runs

CREATE TABLE IF NOT EXISTS automation_slice_grants (
    account VARCHAR(128) NOT NULL,
    automation_id VARCHAR(255) NOT NULL,
    defining_folder VARCHAR(512) NOT NULL,
    target_slice_id VARCHAR(96) NOT NULL,
    target_slice_version BIGINT NOT NULL,
    checkout_scope_hash VARCHAR(64) NOT NULL,
    approved_by VARCHAR(128) NOT NULL,
    approved_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    revoked_at DATETIME(6),
    PRIMARY KEY (account, automation_id, target_slice_id, target_slice_version, checkout_scope_hash),
    KEY idx_automation_slice_grants_active (account, automation_id, target_slice_id, revoked_at),
    KEY idx_automation_slice_grants_slice (account, target_slice_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE automation_runs
    ADD COLUMN target_slice_id VARCHAR(96) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN target_slice_handle VARCHAR(255) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN target_slice_version BIGINT NOT NULL DEFAULT 0;

ALTER TABLE automation_runs
    ADD COLUMN checkout_prefixes_json LONGTEXT;

ALTER TABLE automation_runs
    ADD COLUMN checkout_scope_hash VARCHAR(64) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN pinned_commit_id VARCHAR(80) NOT NULL DEFAULT '';
