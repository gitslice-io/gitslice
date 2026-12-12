-- RFC 45 Phase 3A: Warm build-cache slices metadata and snapshot retention.

CREATE TABLE IF NOT EXISTS build_cache_snapshots (
    id VARCHAR(96) NOT NULL,
    account VARCHAR(128) NOT NULL,
    slice_id VARCHAR(128) NOT NULL,
    slice_name VARCHAR(128) NOT NULL DEFAULT '',
    mount_name VARCHAR(64) NOT NULL,
    cache_key VARCHAR(256) NOT NULL,
    scope VARCHAR(160) NOT NULL DEFAULT 'main',
    root_tree_id VARCHAR(256) NOT NULL,
    total_bytes BIGINT NOT NULL DEFAULT 0,
    file_count BIGINT NOT NULL DEFAULT 0,
    retention_seconds BIGINT NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL DEFAULT '',
    created_by_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    last_accessed_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    INDEX idx_build_cache_snapshots_resolve (slice_id, mount_name, scope, cache_key, created_at DESC),
    INDEX idx_build_cache_snapshots_scope_created (slice_id, mount_name, scope, created_at DESC, id DESC),
    INDEX idx_build_cache_snapshots_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
