-- Stage 1 automation hardening (MySQL 8 / TiDB):
--   - schedule_gen on automation_schedules for deterministic fire identity and
--     non-clobbering conditional schedule claiming/reconciliation.
--   - Historical config_file, claiming runner_daemon_id, rerun_of, and explicit
--     preview provenance columns on automation_runs.
--   - Explicit is_preview flag on check_runs so preview executions never write
--     authoritative check_results or supersede real CI attempts.

ALTER TABLE automation_schedules
    ADD COLUMN schedule_gen BIGINT NOT NULL DEFAULT 1;

ALTER TABLE automation_runs
    ADD COLUMN config_file VARCHAR(512) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN runner_daemon_id VARCHAR(128) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN rerun_of VARCHAR(128) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN is_preview BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE automation_runs
    ADD COLUMN preview_changeset_id VARCHAR(255) NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN preview_patchset_id VARCHAR(255) NOT NULL DEFAULT '';

ALTER TABLE check_runs
    ADD COLUMN is_preview BOOLEAN NOT NULL DEFAULT FALSE;
