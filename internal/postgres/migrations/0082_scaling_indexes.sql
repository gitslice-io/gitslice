-- Scaling indexes for automations discovery, failed publish path_head
-- reconciliation, git blob backfill, and dropping redundant PK duplicate.

CREATE INDEX IF NOT EXISTS idx_current_path_entities_automations_yaml
    ON current_path_entities (target_ref, path)
    WHERE path LIKE '%/.gitslice/automations.yaml';

CREATE INDEX IF NOT EXISTS idx_path_heads_accepted_changeset
    ON path_heads (accepted_changeset_id)
    WHERE accepted_changeset_id IS NOT NULL AND accepted_changeset_id <> '';

CREATE INDEX IF NOT EXISTS idx_blobs_missing_git_blob_id
    ON blobs (created_at, id)
    WHERE git_blob_id IS NULL AND state = 'available';

DROP INDEX IF EXISTS idx_current_path_entities_ref_prefix;
