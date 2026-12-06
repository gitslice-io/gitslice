-- Per-account refs (refs/accounts/<account>/main) and ref-scoped path_heads.

ALTER TABLE accounts
    ADD COLUMN IF NOT EXISTS default_target_ref TEXT NOT NULL DEFAULT 'refs/global/main';

ALTER TABLE path_heads
    ADD COLUMN IF NOT EXISTS target_ref TEXT NOT NULL DEFAULT 'refs/global/main';

ALTER TABLE path_heads
    DROP CONSTRAINT IF EXISTS path_heads_pkey;

ALTER TABLE path_heads
    ADD CONSTRAINT path_heads_pkey PRIMARY KEY (target_ref, path);

CREATE INDEX IF NOT EXISTS idx_path_heads_ref_path_pattern
    ON path_heads USING btree (target_ref, path text_pattern_ops);

CREATE INDEX IF NOT EXISTS idx_pending_publish_ref_status_sequence
    ON pending_publish (target_ref, status, sequence);

CREATE INDEX IF NOT EXISTS idx_outbox_ref_unprocessed
    ON outbox (target_ref, id)
    WHERE processed_at IS NULL AND failed_at IS NULL;
