-- Offload completed check_run_logs and automation_run_logs to object storage
-- so SQL retains only active streaming chunks and stays compact.

ALTER TABLE check_runs
    ADD COLUMN IF NOT EXISTS log_object_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS log_archived_seq bigint NOT NULL DEFAULT 0;

ALTER TABLE automation_runs
    ADD COLUMN IF NOT EXISTS log_object_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS log_archived_seq bigint NOT NULL DEFAULT 0;
