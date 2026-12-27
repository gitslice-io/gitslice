-- Persist post-cutover verification outcome independently of the cutover
-- transaction so retries never lose verification status or report false-green.

ALTER TABLE account_ref_migrations
    ADD COLUMN IF NOT EXISTS verification_status text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS verification_error text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS verified_at timestamp with time zone;
