-- Persistent per-subject notifications for changeset approvals, CI approvals,
-- external CI approval requests, and changeset landings.

CREATE TABLE IF NOT EXISTS notifications (
    id VARCHAR(96) NOT NULL,
    recipient_subject_id VARCHAR(96) NOT NULL,
    kind VARCHAR(64) NOT NULL,
    actor_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    title VARCHAR(512) NOT NULL,
    body TEXT NOT NULL,
    href VARCHAR(512) NOT NULL DEFAULT '',
    changeset_id VARCHAR(96) NOT NULL DEFAULT '',
    patchset_id VARCHAR(255) NOT NULL DEFAULT '',
    account VARCHAR(128) NOT NULL DEFAULT '',
    slice_id VARCHAR(255) NOT NULL DEFAULT '',
    dedupe_key VARCHAR(255) NOT NULL DEFAULT '',
    read_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT notifications_recipient_subject_id_fkey
        FOREIGN KEY (recipient_subject_id) REFERENCES subjects (id) ON DELETE CASCADE,
    INDEX idx_notifications_recipient_created (recipient_subject_id, created_at DESC, id DESC),
    INDEX idx_notifications_recipient_read (recipient_subject_id, read_at, created_at DESC),
    INDEX idx_notifications_recipient_dedupe (recipient_subject_id, dedupe_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
