-- Offload completed check_run_logs and automation_run_logs to object storage
-- so SQL retains only active streaming chunks and stays compact.

ALTER TABLE check_runs ADD COLUMN log_object_key VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE check_runs ADD COLUMN log_archived_seq BIGINT NOT NULL DEFAULT 0;
ALTER TABLE automation_runs ADD COLUMN log_object_key VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE automation_runs ADD COLUMN log_archived_seq BIGINT NOT NULL DEFAULT 0;
