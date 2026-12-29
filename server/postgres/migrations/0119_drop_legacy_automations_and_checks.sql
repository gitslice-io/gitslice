-- Complete Workflows & Checks v2 operational columns and drop all retired
-- legacy automation, trigger, check_run, webhook_event, and agent_daemon tables
-- (PostgreSQL - docs/design/34_workflows_and_checks.md §6).

-- 1. Operational event fan-out columns on workflow_events (replacing webhook_events).
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS actor_subject_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS target_ref VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS tag_name VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS changed_paths_json JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS fanned_out_at TIMESTAMPTZ NULL;
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS lease_until TIMESTAMPTZ NULL;
ALTER TABLE workflow_events ADD COLUMN IF NOT EXISTS last_error TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_workflow_events_fanout
    ON workflow_events (fanned_out_at, failed_at, created_at, id);

-- 2. Runtime metadata, state, and single-use callback token hash columns on workflow_runs.
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS folder VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS action VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS event_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS event_kind VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS target_ref VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS definition_commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS config_file VARCHAR(512) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS template_id VARCHAR(191) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS template_commit_id VARCHAR(80) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS triggered_by VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS triggered_by_kind VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS inputs_json JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS state_json TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS callback_token_hash VARCHAR(80) NULL;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS error_message TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS response_status INT NOT NULL DEFAULT 0;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS queue_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS target_slice_handle VARCHAR(191) NOT NULL DEFAULT '';
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS checkout_prefixes_json JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS pinned_commit_id VARCHAR(80) NOT NULL DEFAULT '';

-- 3. Execution epoch tagging on workflow_run_logs (multi-run replay contract H31).
ALTER TABLE workflow_run_logs ADD COLUMN IF NOT EXISTS execution_epoch INT NOT NULL DEFAULT 1;

-- 4. 24-hour RPC/MCP mutation idempotency deduplication (M5).
CREATE TABLE IF NOT EXISTS workflow_idempotency_keys (
    account_id VARCHAR(64) NOT NULL,
    scope VARCHAR(64) NOT NULL,
    idempotency_key VARCHAR(128) NOT NULL,
    result_run_id VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (account_id, scope, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_workflow_idempotency_exp
    ON workflow_idempotency_keys (expires_at);

-- 5. Drop retired legacy columns on slices and slice_definition_versions.
ALTER TABLE slices DROP COLUMN IF EXISTS ci_daemon_id;
ALTER TABLE slices DROP COLUMN IF EXISTS required_checks;
ALTER TABLE slice_definition_versions DROP COLUMN IF EXISTS required_checks;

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
