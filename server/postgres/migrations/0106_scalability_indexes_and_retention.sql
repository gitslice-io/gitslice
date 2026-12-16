-- Partial indexes eliminating 5-minute full-table compaction scans in
-- sql_offload.go and hourly pruning scans across outbox, pending_publish,
-- webhook_events, and automation_runs.
-- Note: idx_check_runs_finished_at was added in 0105_sql_pruning_indexes.sql.

CREATE INDEX IF NOT EXISTS idx_blame_snapshots_inline_data
    ON blame_snapshots (commit_id, path)
    WHERE octet_length(data) > 0;

CREATE INDEX IF NOT EXISTS idx_patchsets_unoffloaded_payload
    ON patchsets (created_at, id)
    WHERE payload_object_key = '';

CREATE INDEX IF NOT EXISTS idx_automation_runs_unoffloaded_spec
    ON automation_runs (created_at, id)
    WHERE spec_object_key = '';

CREATE INDEX IF NOT EXISTS idx_automation_runs_unoffloaded_data
    ON automation_runs (created_at, id)
    WHERE data_object_key = ''
      AND status IN ('succeeded', 'failed', 'errored', 'canceled', 'timed_out');

CREATE INDEX IF NOT EXISTS idx_automation_runs_finished_at
    ON automation_runs (finished_at)
    WHERE finished_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_pending_publish_finished_updated_at
    ON pending_publish (updated_at)
    WHERE status IN ('published', 'failed');

CREATE INDEX IF NOT EXISTS idx_webhook_events_fanned_out_at
    ON webhook_events (fanned_out_at)
    WHERE fanned_out_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_ref_unprocessed
    ON outbox (target_ref, id)
    WHERE processed_at IS NULL AND failed_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_processed_at
    ON outbox (processed_at, id)
    WHERE processed_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_outbox_failed_at
    ON outbox (failed_at, id)
    WHERE failed_at IS NOT NULL;
