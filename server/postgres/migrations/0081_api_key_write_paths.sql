-- Ephemeral task-scoped capability leases: write-path globs, changeset quotas,
-- and delegator attribution on API keys.

ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS write_path_globs text[] NOT NULL DEFAULT '{}'::text[],
    ADD COLUMN IF NOT EXISTS max_changesets integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS changesets_used integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS delegator_subject_id text NOT NULL DEFAULT '';
