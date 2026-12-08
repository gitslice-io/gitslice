-- Slice-scoped Code Intelligence (SCIP) index metadata pointing to
-- content-addressed ObjectStore shards.

CREATE TABLE IF NOT EXISTS codeintel_indexes (
    id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL DEFAULT '',
    slice_name VARCHAR(255) NOT NULL DEFAULT '',
    commit_id VARCHAR(128) NOT NULL,
    indexer_name VARCHAR(255) NOT NULL DEFAULT '',
    indexer_version VARCHAR(128) NOT NULL DEFAULT '',
    root_object_key VARCHAR(512) NOT NULL,
    document_count INT NOT NULL DEFAULT 0,
    symbol_count INT NOT NULL DEFAULT 0,
    occurrence_count INT NOT NULL DEFAULT 0,
    size_bytes BIGINT NOT NULL DEFAULT 0,
    uploaded_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    INDEX idx_codeintel_indexes_slice_commit (slice_id, commit_id, created_at DESC, id DESC),
    INDEX idx_codeintel_indexes_slice_created (slice_id, created_at DESC, id DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
