-- Widen sha256 digest columns in Workflows & Checks v2 tables from VARCHAR(64)/VARCHAR(72)
-- to VARCHAR(80) so full "sha256:<64-hex>" digests (71 chars) fit cleanly across all dialects.

ALTER TABLE workflow_slice_grants
    MODIFY COLUMN checkout_scope_hash VARCHAR(80) NOT NULL,
    MODIFY COLUMN authority_digest VARCHAR(80) NOT NULL;

ALTER TABLE workflow_runs
    MODIFY COLUMN checkout_scope_hash VARCHAR(80) NULL,
    MODIFY COLUMN authority_digest VARCHAR(80) NULL;

ALTER TABLE workflow_run_artifacts
    MODIFY COLUMN sha256 VARCHAR(80) NOT NULL;

ALTER TABLE workflow_caches
    MODIFY COLUMN sha256 VARCHAR(80) NOT NULL;
