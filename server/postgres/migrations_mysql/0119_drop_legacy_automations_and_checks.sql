-- Complete Workflows & Checks v2 operational columns and drop all retired
-- legacy automation, trigger, check_run, webhook_event, and agent_daemon tables
-- (MySQL 8.0/8.4 & TiDB v8.5+ parity - docs/design/34_workflows_and_checks.md §6).

-- 1. Operational event fan-out columns on workflow_events (replacing webhook_events).
ALTER TABLE workflow_events ADD COLUMN actor_subject_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN target_ref VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN tag_name VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN changed_paths_json JSON NULL;
ALTER TABLE workflow_events ADD COLUMN fanned_out_at DATETIME(6) NULL;
ALTER TABLE workflow_events ADD COLUMN lease_until DATETIME(6) NULL;
ALTER TABLE workflow_events ADD COLUMN last_error TEXT NULL;
CREATE INDEX idx_workflow_events_fanout
    ON workflow_events (fanned_out_at, failed_at, created_at, id);

-- 2. Runtime metadata, state, and single-use callback token hash columns on workflow_runs.
ALTER TABLE workflow_runs ADD COLUMN folder VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN action VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN event_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN event_kind VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN target_ref VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN definition_commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN config_file VARCHAR(512) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN template_id VARCHAR(191) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN template_commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN triggered_by VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN triggered_by_kind VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN inputs_json JSON NULL;
ALTER TABLE workflow_runs ADD COLUMN state_json MEDIUMTEXT NULL;
ALTER TABLE workflow_runs ADD COLUMN callback_token_hash VARCHAR(80) NULL;
ALTER TABLE workflow_runs ADD COLUMN error_message TEXT NULL;
ALTER TABLE workflow_runs ADD COLUMN response_status INT NOT NULL DEFAULT 0;
ALTER TABLE workflow_runs ADD COLUMN queue_reason TEXT NULL;
ALTER TABLE workflow_runs ADD COLUMN target_slice_handle VARCHAR(191) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN checkout_prefixes_json JSON NULL;
ALTER TABLE workflow_runs ADD COLUMN pinned_commit_id VARCHAR(80) NOT NULL DEFAULT '';

-- 3. Execution epoch tagging on workflow_run_logs (multi-run replay contract H31).
ALTER TABLE workflow_run_logs ADD COLUMN execution_epoch INT NOT NULL DEFAULT 1;

-- 4. 24-hour RPC/MCP mutation idempotency deduplication (M5).
CREATE TABLE IF NOT EXISTS workflow_idempotency_keys (
    account_id VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
    scope VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
    idempotency_key VARCHAR(128) COLLATE utf8mb4_bin NOT NULL,
    result_run_id VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (account_id, scope, idempotency_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX idx_workflow_idempotency_exp
    ON workflow_idempotency_keys (expires_at);

-- 5. Drop retired legacy columns on slices and slice_definition_versions.
ALTER TABLE slices DROP COLUMN ci_daemon_id;
ALTER TABLE slices DROP COLUMN required_checks;
ALTER TABLE slice_definition_versions DROP COLUMN required_checks;

-- 6. Drop all retired legacy tables (child tables before parent tables).
DROP TABLE IF EXISTS automation_run_logs;
DROP TABLE IF EXISTS automation_artifacts;
DROP TABLE IF EXISTS automation_runs;
DROP TABLE IF EXISTS automation_caches;
DROP TABLE IF EXISTS automation_slice_grants;
DROP TABLE IF EXISTS automation_schedules;
DROP TABLE IF EXISTS automation_definition_triggers;
DROP TABLE IF EXISTS automation_definition_checks;
DROP TABLE IF EXISTS automation_definition_problems;
DROP TABLE IF EXISTS automation_definitions;
DROP TABLE IF EXISTS inbound_webhooks;
DROP TABLE IF EXISTS webhook_events;
DROP TABLE IF EXISTS check_run_logs;
DROP TABLE IF EXISTS check_runs;
DROP TABLE IF EXISTS check_results;
DROP TABLE IF EXISTS daemon_slice_exposures;
DROP TABLE IF EXISTS slice_ci_daemons;
DROP TABLE IF EXISTS account_ci_daemons;
DROP TABLE IF EXISTS agent_daemons;
