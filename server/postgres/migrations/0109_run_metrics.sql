-- Execution timing and cache telemetry (RunMetrics JSON) on check_runs and automation_runs.

ALTER TABLE check_runs
    ADD COLUMN IF NOT EXISTS metrics JSONB;

ALTER TABLE automation_runs
    ADD COLUMN IF NOT EXISTS metrics JSONB;
