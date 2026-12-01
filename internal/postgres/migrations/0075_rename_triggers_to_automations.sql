-- Rename legacy trigger_* tables, columns, and indexes to automation_*.
-- Each statement is semicolon-separated for internal/postgres/migrations.go.
alter table if exists trigger_runs rename to automation_runs;

alter table automation_runs rename column trigger_id to automation_id;

alter table if exists trigger_run_logs rename to automation_run_logs;

alter table check_runs rename column trigger_run_id to automation_run_id;

alter index if exists trigger_runs_trigger_event rename to automation_runs_automation_event;

alter index if exists trigger_runs_due rename to automation_runs_due;

alter index if exists trigger_runs_active rename to automation_runs_active;

alter index if exists trigger_runs_changeset rename to automation_runs_changeset;

alter index if exists trigger_runs_trigger rename to automation_runs_automation;

alter index if exists trigger_runs_open_group_idx rename to automation_runs_open_group_idx;

alter index if exists trigger_runs_parent_idx rename to automation_runs_parent_idx;

alter index if exists trigger_runs_runs_on_queued_idx rename to automation_runs_runs_on_queued_idx;
