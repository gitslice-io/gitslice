-- Persist post-cutover verification outcome independently of the cutover
-- transaction so retries never lose verification status or report false-green.

ALTER TABLE account_ref_migrations
    ADD COLUMN verification_status VARCHAR(32) NOT NULL DEFAULT '';

ALTER TABLE account_ref_migrations
    ADD COLUMN verification_error TEXT NULL;

ALTER TABLE account_ref_migrations
    ADD COLUMN verified_at DATETIME(6) NULL;
