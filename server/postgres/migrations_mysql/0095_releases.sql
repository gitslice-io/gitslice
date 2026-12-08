-- Slice-scoped Releases (tagged version notes, prerelease/draft flags) and
-- downloadable binary/archive Release Assets stored in ObjectStore.

CREATE TABLE IF NOT EXISTS releases (
    id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL,
    slice_name VARCHAR(255) NOT NULL,
    tag_name VARCHAR(255) NOT NULL,
    commit_id VARCHAR(128) NOT NULL DEFAULT '',
    title VARCHAR(512) NOT NULL,
    body LONGTEXT NOT NULL,
    prerelease BOOLEAN NOT NULL DEFAULT FALSE,
    draft BOOLEAN NOT NULL DEFAULT FALSE,
    author_subject_id VARCHAR(96) NOT NULL,
    acting_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    key_id VARCHAR(96) NOT NULL DEFAULT '',
    daemon_id VARCHAR(96) NOT NULL DEFAULT '',
    conversation_id VARCHAR(96) NOT NULL DEFAULT '',
    published_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_releases_slice_tag (slice_id, tag_name),
    INDEX idx_releases_slice_published (slice_id, published_at DESC, created_at DESC, id DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS release_assets (
    id VARCHAR(96) NOT NULL,
    release_id VARCHAR(96) NOT NULL,
    name VARCHAR(255) NOT NULL,
    content_type VARCHAR(255) NOT NULL DEFAULT 'application/octet-stream',
    size_bytes BIGINT NOT NULL DEFAULT 0,
    sha256 VARCHAR(64) NOT NULL,
    object_key VARCHAR(512) NOT NULL,
    download_count BIGINT NOT NULL DEFAULT 0,
    uploaded_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_release_assets_name (release_id, name),
    CONSTRAINT release_assets_release_fkey
        FOREIGN KEY (release_id) REFERENCES releases (id) ON DELETE CASCADE,
    INDEX idx_release_assets_release (release_id, name ASC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
