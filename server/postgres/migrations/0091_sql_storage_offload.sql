-- Offload blame_snapshots bytea blobs, patchsets heavy JSONB payloads, and
-- automation_runs spec/payload/state/outputs to object storage so SQL stores
-- only lightweight relational metadata and indexes.

ALTER TABLE blame_snapshots
    ADD COLUMN IF NOT EXISTS object_key text NOT NULL DEFAULT '';

ALTER TABLE patchsets
    ADD COLUMN IF NOT EXISTS payload_object_key text NOT NULL DEFAULT '';

ALTER TABLE automation_runs
    ADD COLUMN IF NOT EXISTS spec_object_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS data_object_key text NOT NULL DEFAULT '';
