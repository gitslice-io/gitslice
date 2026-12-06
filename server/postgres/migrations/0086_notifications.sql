-- Persistent per-subject notifications for changeset approvals, CI approvals,
-- external CI approval requests, and changeset landings.

CREATE TABLE IF NOT EXISTS notifications (
    id text PRIMARY KEY,
    recipient_subject_id text NOT NULL REFERENCES subjects(id) ON DELETE CASCADE,
    kind text NOT NULL,
    actor_subject_id text DEFAULT ''::text NOT NULL,
    title text NOT NULL,
    body text DEFAULT ''::text NOT NULL,
    href text DEFAULT ''::text NOT NULL,
    changeset_id text DEFAULT ''::text NOT NULL,
    patchset_id text DEFAULT ''::text NOT NULL,
    account text DEFAULT ''::text NOT NULL,
    slice_id text DEFAULT ''::text NOT NULL,
    dedupe_key text DEFAULT ''::text NOT NULL,
    read_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notifications_recipient_created
    ON notifications (recipient_subject_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_notifications_recipient_read
    ON notifications (recipient_subject_id, read_at, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_notifications_recipient_dedupe
    ON notifications (recipient_subject_id, dedupe_key);
