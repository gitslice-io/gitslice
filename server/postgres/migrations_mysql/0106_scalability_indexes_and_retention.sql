-- Standard non-partial composite indexes matching the PostgreSQL partial
-- indexes in 0106_scalability_indexes_and_retention.sql for SQL offload
-- compaction and retention pruning. Every indexed column is bounded
-- VARCHAR/BIGINT/DATETIME(6) within the 3072-byte InnoDB index limit.
-- Note: idx_outbox_ref_unprocessed was created in 0083_per_account_refs.sql,
-- and idx_check_runs_finished_at was created in 0105_sql_pruning_indexes.sql.

CREATE INDEX idx_blame_snapshots_unoffloaded
    ON blame_snapshots (object_key, commit_id);

CREATE INDEX idx_patchsets_unoffloaded_payload
    ON patchsets (payload_object_key, created_at, id);

CREATE INDEX idx_automation_runs_unoffloaded_spec
    ON automation_runs (spec_object_key, created_at, id);

CREATE INDEX idx_automation_runs_unoffloaded_data
    ON automation_runs (data_object_key, status, created_at, id);

CREATE INDEX idx_automation_runs_finished_at
    ON automation_runs (finished_at, status, id);

CREATE INDEX idx_pending_publish_finished_updated_at
    ON pending_publish (status, updated_at);

CREATE INDEX idx_webhook_events_fanned_out_at
    ON webhook_events (fanned_out_at, id);

CREATE INDEX idx_outbox_processed_at
    ON outbox (processed_at, id);

CREATE INDEX idx_outbox_failed_at
    ON outbox (failed_at, id);
