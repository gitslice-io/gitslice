-- Stage 1 automation hardening:
--   - schedule_gen on automation_schedules for deterministic fire identity and
--     non-clobbering conditional schedule claiming/reconciliation.
--   - Historical config_file, claiming runner_daemon_id, rerun_of, and explicit
--     preview provenance columns on automation_runs.
--   - Explicit is_preview flag on check_runs so preview executions never write
--     authoritative check_results or supersede real CI attempts.

ALTER TABLE automation_schedules
    ADD COLUMN IF NOT EXISTS schedule_gen bigint NOT NULL DEFAULT 1;

ALTER TABLE automation_runs
    ADD COLUMN IF NOT EXISTS config_file text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS runner_daemon_id text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS rerun_of text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS is_preview boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS preview_changeset_id text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS preview_patchset_id text NOT NULL DEFAULT ''::text;

ALTER TABLE check_runs
    ADD COLUMN IF NOT EXISTS is_preview boolean NOT NULL DEFAULT false;
