-- Stage 4 slice-bound workflow execution grants and immutable run provenance (PostgreSQL):
--   - automation_slice_grants: explicit account-admin approvals for privileged cross-folder
--     slice bindings keyed by (account, automation_id, target_slice_id, target_slice_version,
--     checkout_scope_hash).
--   - immutable binding provenance columns on automation_runs.

CREATE TABLE IF NOT EXISTS automation_slice_grants (
    account text NOT NULL,
    automation_id text NOT NULL,
    defining_folder text NOT NULL,
    target_slice_id text NOT NULL,
    target_slice_version bigint NOT NULL,
    checkout_scope_hash text NOT NULL,
    approved_by text NOT NULL,
    approved_at timestamp with time zone NOT NULL DEFAULT now(),
    revoked_at timestamp with time zone,
    PRIMARY KEY (account, automation_id, target_slice_id, target_slice_version, checkout_scope_hash)
);

CREATE INDEX IF NOT EXISTS idx_automation_slice_grants_active
    ON automation_slice_grants (account, automation_id, target_slice_id)
    WHERE (revoked_at IS NULL);

CREATE INDEX IF NOT EXISTS idx_automation_slice_grants_slice
    ON automation_slice_grants (account, target_slice_id);

ALTER TABLE automation_runs
    ADD COLUMN IF NOT EXISTS target_slice_id text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS target_slice_handle text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS target_slice_version bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS checkout_prefixes_json text NOT NULL DEFAULT '[]'::text,
    ADD COLUMN IF NOT EXISTS checkout_scope_hash text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS pinned_commit_id text NOT NULL DEFAULT ''::text;
