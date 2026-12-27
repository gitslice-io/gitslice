-- Stage 2 workflow catalog projection (MySQL 8.0 / TiDB v8.5.1):
--   - Align automation_runs.automation_id (255) and folder (512) with catalog/schedule limits
--   - automation_definitions, automation_definition_triggers, automation_definition_checks,
--     and automation_definition_problems with utf8mb4_bin collation and inline KEYs
--   - top-level automation_runs lookup indexes for latest-run rollups and cursor pagination

ALTER TABLE automation_runs
    MODIFY COLUMN automation_id VARCHAR(255) NOT NULL;

ALTER TABLE automation_runs
    MODIFY COLUMN folder VARCHAR(512) NOT NULL;

CREATE TABLE IF NOT EXISTS automation_definitions (
    account VARCHAR(128) NOT NULL,
    account_id VARCHAR(96) NOT NULL DEFAULT '',
    automation_id VARCHAR(255) NOT NULL,
    name VARCHAR(128) NOT NULL DEFAULT '',
    folder VARCHAR(512) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    source_origin VARCHAR(32) NOT NULL DEFAULT 'automations',
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    description VARCHAR(1024) NOT NULL DEFAULT '',
    target_slice_id VARCHAR(96) NOT NULL DEFAULT '',
    target_slice_handle VARCHAR(255) NOT NULL DEFAULT '',
    target_slice_version BIGINT NOT NULL DEFAULT 0,
    binding_status VARCHAR(32) NOT NULL DEFAULT '',
    action_kind VARCHAR(32) NOT NULL DEFAULT '',
    runs_on_json LONGTEXT NOT NULL,
    filter_json LONGTEXT NOT NULL,
    paths_json LONGTEXT NOT NULL,
    refs_json LONGTEXT NOT NULL,
    concurrency VARCHAR(64) NOT NULL DEFAULT '',
    timeout_ms BIGINT NOT NULL DEFAULT 0,
    retry INT NOT NULL DEFAULT 0,
    has_inputs BOOLEAN NOT NULL DEFAULT FALSE,
    has_manual BOOLEAN NOT NULL DEFAULT FALSE,
    has_schedule BOOLEAN NOT NULL DEFAULT FALSE,
    is_check_producer BOOLEAN NOT NULL DEFAULT FALSE,
    is_required BOOLEAN NOT NULL DEFAULT FALSE,
    cron_expr VARCHAR(128) NOT NULL DEFAULT '',
    timezone VARCHAR(64) NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    source_ref VARCHAR(128) NOT NULL DEFAULT '',
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    config_hash VARCHAR(64) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account, automation_id),
    KEY idx_automation_definitions_folder (account, folder(255)),
    KEY idx_automation_definitions_target_slice (account, target_slice_id),
    KEY idx_automation_definitions_target_handle (account, target_slice_handle)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_definition_triggers (
    account VARCHAR(128) NOT NULL,
    automation_id VARCHAR(255) NOT NULL,
    folder VARCHAR(512) NOT NULL,
    event_kind VARCHAR(64) NOT NULL,
    PRIMARY KEY (account, automation_id, event_kind),
    KEY idx_automation_definition_triggers_event (account, event_kind, automation_id),
    KEY idx_automation_definition_triggers_folder (account, folder(255))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_definition_checks (
    account VARCHAR(128) NOT NULL,
    automation_id VARCHAR(255) NOT NULL,
    folder VARCHAR(512) NOT NULL,
    check_name VARCHAR(255) NOT NULL,
    required BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (account, automation_id, check_name),
    KEY idx_automation_definition_checks_folder (account, folder(255)),
    KEY idx_automation_definition_checks_name (account, check_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_definition_problems (
    account VARCHAR(128) NOT NULL,
    problem_key VARCHAR(64) NOT NULL,
    folder VARCHAR(512) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    name VARCHAR(128) NOT NULL DEFAULT '',
    message LONGTEXT NOT NULL,
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account, problem_key),
    KEY idx_automation_definition_problems_folder (account, folder(255))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_automation_runs_top_level_account
    ON automation_runs (account_id, parent_run_id, created_at DESC, id DESC);

CREATE INDEX idx_automation_runs_top_level_auto
    ON automation_runs (account_id, parent_run_id, automation_id, created_at DESC, id DESC);
