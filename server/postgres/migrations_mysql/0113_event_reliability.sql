-- Unified durable domain_events stream, race-safe notification deduplication,
-- and webhook_events dead-letter tracking (MySQL 8 / TiDB).

CREATE TABLE IF NOT EXISTS domain_events (
    seq BIGINT NOT NULL AUTO_INCREMENT,
    id VARCHAR(128) NOT NULL,
    kind VARCHAR(96) NOT NULL,
    account VARCHAR(128) NOT NULL DEFAULT '',
    slice_key VARCHAR(255) NOT NULL DEFAULT '',
    changeset_id VARCHAR(96) NOT NULL DEFAULT '',
    run_id VARCHAR(128) NOT NULL DEFAULT '',
    entity_id VARCHAR(128) NOT NULL DEFAULT '',
    recipient_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    actor_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    data LONGTEXT,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (seq),
    UNIQUE KEY uq_domain_events_id (id),
    INDEX idx_domain_events_changeset_seq (changeset_id, seq),
    INDEX idx_domain_events_slice_seq (slice_key, seq),
    INDEX idx_domain_events_recipient_seq (recipient_subject_id, seq),
    INDEX idx_domain_events_account_seq (account, seq),
    INDEX idx_domain_events_run_seq (run_id, seq),
    INDEX idx_domain_events_created_at (created_at, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

DELETE n1 FROM notifications n1
INNER JOIN notifications n2
    ON n1.recipient_subject_id = n2.recipient_subject_id
   AND n1.dedupe_key = n2.dedupe_key
   AND n1.dedupe_key <> ''
   AND (n1.created_at > n2.created_at OR (n1.created_at = n2.created_at AND n1.id > n2.id));

ALTER TABLE notifications
    ADD COLUMN dedupe_key_unique VARCHAR(255)
    GENERATED ALWAYS AS (CASE WHEN dedupe_key <> '' THEN dedupe_key ELSE NULL END) VIRTUAL;

CREATE UNIQUE INDEX uq_notifications_recipient_dedupe
    ON notifications (recipient_subject_id, dedupe_key_unique);

ALTER TABLE webhook_events
    ADD COLUMN attempts INT NOT NULL DEFAULT 0;

ALTER TABLE webhook_events
    ADD COLUMN last_error TEXT NULL;

ALTER TABLE webhook_events
    ADD COLUMN failed_at DATETIME(6) NULL;

CREATE INDEX idx_webhook_events_failed_at
    ON webhook_events (failed_at, id);
