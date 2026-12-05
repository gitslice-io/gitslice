-- Scaling indexes for failed publish path_head reconciliation and git blob
-- backfill. MySQL 8.0 and TiDB do not support partial indexes (so
-- idx_current_path_entities_automations_yaml is omitted here, with
-- current_path_entities already keyed by (target_ref, path)) and MySQL 8.0
-- does not support DROP INDEX IF EXISTS (so idx_current_path_entities_ref_prefix
-- is left untouched to preserve non-transactional idempotency).

CREATE INDEX idx_path_heads_accepted_changeset ON path_heads (accepted_changeset_id);

CREATE INDEX idx_blobs_missing_git_blob_id ON blobs (state, git_blob_id, created_at, id);
