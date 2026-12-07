-- Offload blame_snapshots bytea blobs, patchsets heavy JSONB payloads, and
-- automation_runs spec/payload/state/outputs to object storage so SQL stores
-- only lightweight relational metadata and indexes.

ALTER TABLE blame_snapshots ADD COLUMN object_key VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE patchsets ADD COLUMN payload_object_key VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE automation_runs ADD COLUMN spec_object_key VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE automation_runs ADD COLUMN data_object_key VARCHAR(255) NOT NULL DEFAULT '';
