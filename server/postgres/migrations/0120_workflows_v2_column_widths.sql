-- Widen sha256 digest columns in Workflows & Checks v2 tables from VARCHAR(64)/VARCHAR(72)
-- to VARCHAR(80) so full "sha256:<64-hex>" digests (71 chars) fit cleanly across all dialects.

ALTER TABLE workflow_slice_grants
    ALTER COLUMN checkout_scope_hash TYPE VARCHAR(80),
    ALTER COLUMN authority_digest TYPE VARCHAR(80);

ALTER TABLE workflow_runs
    ALTER COLUMN checkout_scope_hash TYPE VARCHAR(80),
    ALTER COLUMN authority_digest TYPE VARCHAR(80);

ALTER TABLE workflow_run_artifacts
    ALTER COLUMN sha256 TYPE VARCHAR(80);

ALTER TABLE workflow_caches
    ALTER COLUMN sha256 TYPE VARCHAR(80);
