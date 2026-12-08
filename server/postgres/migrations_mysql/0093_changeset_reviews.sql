-- Inline and general changeset review threads, comments (with optional
-- suggested edits), and formal review verdicts (approved / changes_requested /
-- commented).

CREATE TABLE IF NOT EXISTS changeset_review_threads (
    id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(96) NOT NULL DEFAULT '',
    path VARCHAR(1024) NOT NULL DEFAULT '',
    side VARCHAR(16) NOT NULL DEFAULT '',
    start_line INT NOT NULL DEFAULT 0,
    end_line INT NOT NULL DEFAULT 0,
    status VARCHAR(24) NOT NULL DEFAULT 'open',
    resolved_by_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    resolved_at DATETIME(6) NULL,
    created_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT changeset_review_threads_cs_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    INDEX idx_changeset_review_threads_cs_updated (changeset_id, updated_at ASC, id ASC),
    INDEX idx_changeset_review_threads_cs_status (changeset_id, status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changeset_review_comments (
    id VARCHAR(96) NOT NULL,
    thread_id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    author_subject_id VARCHAR(96) NOT NULL,
    body LONGTEXT NOT NULL,
    suggestion LONGTEXT NOT NULL,
    acting_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    key_id VARCHAR(96) NOT NULL DEFAULT '',
    daemon_id VARCHAR(96) NOT NULL DEFAULT '',
    conversation_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT changeset_review_comments_thread_fkey
        FOREIGN KEY (thread_id) REFERENCES changeset_review_threads (id) ON DELETE CASCADE,
    CONSTRAINT changeset_review_comments_cs_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    INDEX idx_changeset_review_comments_thread (thread_id, created_at ASC, id ASC),
    INDEX idx_changeset_review_comments_cs (changeset_id, created_at ASC, id ASC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changeset_reviews (
    id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(96) NOT NULL DEFAULT '',
    subject_id VARCHAR(96) NOT NULL,
    verdict VARCHAR(32) NOT NULL,
    body LONGTEXT NOT NULL,
    acting_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    key_id VARCHAR(96) NOT NULL DEFAULT '',
    daemon_id VARCHAR(96) NOT NULL DEFAULT '',
    conversation_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT changeset_reviews_cs_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    INDEX idx_changeset_reviews_cs_ps_created (changeset_id, patchset_id, created_at ASC, id ASC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
