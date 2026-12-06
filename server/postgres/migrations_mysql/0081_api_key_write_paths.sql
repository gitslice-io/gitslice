-- Ephemeral task-scoped capability leases: write-path globs, changeset quotas,
-- and delegator attribution on API keys.

ALTER TABLE api_keys ADD COLUMN write_path_globs JSON;
ALTER TABLE api_keys ADD COLUMN max_changesets INT NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN changesets_used INT NOT NULL DEFAULT 0;
ALTER TABLE api_keys ADD COLUMN delegator_subject_id VARCHAR(96) NOT NULL DEFAULT '';
