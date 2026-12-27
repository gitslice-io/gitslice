-- Unified durable domain_events stream, race-safe notification deduplication,
-- and webhook_events dead-letter tracking.

CREATE TABLE IF NOT EXISTS domain_events (
    seq BIGSERIAL PRIMARY KEY,
    id text NOT NULL UNIQUE,
    kind text NOT NULL,
    account text DEFAULT ''::text NOT NULL,
    slice_key text DEFAULT ''::text NOT NULL,
    changeset_id text DEFAULT ''::text NOT NULL,
    run_id text DEFAULT ''::text NOT NULL,
    entity_id text DEFAULT ''::text NOT NULL,
    recipient_subject_id text DEFAULT ''::text NOT NULL,
    actor_subject_id text DEFAULT ''::text NOT NULL,
    data text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_domain_events_changeset_seq
    ON domain_events (changeset_id, seq)
    WHERE changeset_id <> '';

CREATE INDEX IF NOT EXISTS idx_domain_events_slice_seq
    ON domain_events (slice_key, seq)
    WHERE slice_key <> '';

CREATE INDEX IF NOT EXISTS idx_domain_events_recipient_seq
    ON domain_events (recipient_subject_id, seq)
    WHERE recipient_subject_id <> '';

CREATE INDEX IF NOT EXISTS idx_domain_events_account_seq
    ON domain_events (account, seq)
    WHERE account <> '';

CREATE INDEX IF NOT EXISTS idx_domain_events_run_seq
    ON domain_events (run_id, seq)
    WHERE run_id <> '';

CREATE INDEX IF NOT EXISTS idx_domain_events_created_at
    ON domain_events (created_at, seq);

-- Remove any pre-existing duplicate notifications with the same non-empty dedupe_key
-- before enforcing uniqueness atomically.
DELETE FROM notifications
WHERE id IN (
    SELECT id FROM (
        SELECT id,
               ROW_NUMBER() OVER (
                   PARTITION BY recipient_subject_id, dedupe_key
                   ORDER BY created_at ASC, id ASC
               ) AS rn
        FROM notifications
        WHERE dedupe_key <> ''
    ) dup
    WHERE dup.rn > 1
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_notifications_recipient_dedupe
    ON notifications (recipient_subject_id, dedupe_key)
    WHERE dedupe_key <> '';

ALTER TABLE webhook_events
    ADD COLUMN IF NOT EXISTS attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS failed_at timestamp with time zone;

CREATE INDEX IF NOT EXISTS idx_webhook_events_failed_at
    ON webhook_events (failed_at)
    WHERE failed_at IS NOT NULL;
