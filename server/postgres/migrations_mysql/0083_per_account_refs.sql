-- Per-account refs (refs/accounts/<account>/main) and ref-scoped path_heads.
-- MySQL/TiDB InnoDB key length: target_ref VARCHAR(191) + path VARCHAR(500) =
-- 691 chars * 4 bytes (utf8mb4) = 2764 bytes <= 3072-byte InnoDB index limit.
-- Rebuild path_heads via create/copy/atomic-swap/drop so TiDB clustered indexes
-- (where ALTER TABLE DROP PRIMARY KEY is unsupported with alter-primary-key=false)
-- and MySQL 8.0 both migrate cleanly with zero missing-table window while
-- preserving all rows, indexes, and FKs.

ALTER TABLE accounts
    ADD COLUMN default_target_ref VARCHAR(191) NOT NULL DEFAULT 'refs/global/main';

CREATE TABLE IF NOT EXISTS path_heads_v2 (
    target_ref VARCHAR(191) NOT NULL DEFAULT 'refs/global/main',
    path VARCHAR(500) NOT NULL,
    `exists` TINYINT(1) NOT NULL,
    entry_fingerprint VARCHAR(255) NOT NULL,
    blob_id VARCHAR(255),
    content_hash VARCHAR(80),
    mode INT,
    size BIGINT,
    accepted_changeset_id VARCHAR(96),
    accepted_patchset_id VARCHAR(255),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (target_ref, path),
    INDEX idx_path_heads_content_hash (content_hash, path),
    INDEX idx_path_heads_path_pattern (path),
    INDEX idx_path_heads_accepted_changeset (accepted_changeset_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT IGNORE INTO path_heads_v2 (
    target_ref,
    path,
    `exists`,
    entry_fingerprint,
    blob_id,
    content_hash,
    mode,
    size,
    accepted_changeset_id,
    accepted_patchset_id,
    updated_at
)
SELECT
    'refs/global/main',
    path,
    `exists`,
    entry_fingerprint,
    blob_id,
    content_hash,
    mode,
    size,
    accepted_changeset_id,
    accepted_patchset_id,
    updated_at
FROM path_heads;

RENAME TABLE path_heads TO path_heads_old, path_heads_v2 TO path_heads;

DROP TABLE path_heads_old;

ALTER TABLE path_heads
    ADD CONSTRAINT path_heads_accepted_changeset_id_fkey
    FOREIGN KEY (accepted_changeset_id) REFERENCES changesets (id);

CREATE INDEX idx_pending_publish_ref_status_sequence
    ON pending_publish (target_ref, status, sequence);

CREATE INDEX idx_outbox_ref_unprocessed
    ON outbox (target_ref, processed_at, failed_at, id);
