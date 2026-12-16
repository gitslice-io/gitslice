-- Durable multi-replica speculative land queue state.
-- Composite key columns stay well under InnoDB's 3072-byte index limit, and
-- MySQL 8.0 / TiDB omit CREATE INDEX IF NOT EXISTS and partial WHERE clauses.

CREATE TABLE IF NOT EXISTS land_queue_entries (
    id VARCHAR(128) NOT NULL,
    account VARCHAR(128) NOT NULL,
    slice_name VARCHAR(128) NOT NULL,
    target_ref VARCHAR(255) NOT NULL,
    changeset_id VARCHAR(128) NOT NULL,
    expected_patchset_id VARCHAR(128) NOT NULL DEFAULT '',
    edited_paths_json LONGTEXT NOT NULL,
    submitted_by VARCHAR(128) NOT NULL DEFAULT '',
    state VARCHAR(32) NOT NULL,
    batch_id VARCHAR(512) NOT NULL DEFAULT '',
    commit_id VARCHAR(128) NOT NULL DEFAULT '',
    failure_reason LONGTEXT NOT NULL,
    last_error LONGTEXT NOT NULL,
    validation_attempts INT NOT NULL DEFAULT 0,
    infra_attempts INT NOT NULL DEFAULT 0,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    finished_at DATETIME(6) NULL,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_land_queue_entries_lane_state
    ON land_queue_entries (account, slice_name, target_ref, state, created_at);

CREATE INDEX idx_land_queue_entries_changeset
    ON land_queue_entries (changeset_id, created_at);

CREATE INDEX idx_land_queue_entries_finished_at
    ON land_queue_entries (finished_at);
