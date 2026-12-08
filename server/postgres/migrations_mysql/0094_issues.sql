-- Slice-scoped issue tracker with labels, assignees, comments, and automatic
-- changeset linking/closing ("Fixes #N").

CREATE TABLE IF NOT EXISTS issues (
    id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL,
    slice_name VARCHAR(255) NOT NULL,
    number BIGINT NOT NULL,
    title VARCHAR(512) NOT NULL,
    body LONGTEXT NOT NULL,
    status VARCHAR(24) NOT NULL DEFAULT 'open',
    author_subject_id VARCHAR(96) NOT NULL,
    labels LONGTEXT NOT NULL,
    assignees LONGTEXT NOT NULL,
    closed_by_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    closed_by_changeset_id VARCHAR(96) NOT NULL DEFAULT '',
    closed_at DATETIME(6) NULL,
    acting_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    key_id VARCHAR(96) NOT NULL DEFAULT '',
    daemon_id VARCHAR(96) NOT NULL DEFAULT '',
    conversation_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_issues_slice_number (slice_id, number),
    INDEX idx_issues_slice_status_updated (slice_id, status, updated_at DESC, id DESC),
    INDEX idx_issues_account_slice_number (account, slice_name, number DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS issue_comments (
    id VARCHAR(96) NOT NULL,
    issue_id VARCHAR(96) NOT NULL,
    author_subject_id VARCHAR(96) NOT NULL,
    body LONGTEXT NOT NULL,
    acting_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    key_id VARCHAR(96) NOT NULL DEFAULT '',
    daemon_id VARCHAR(96) NOT NULL DEFAULT '',
    conversation_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT issue_comments_issue_fkey
        FOREIGN KEY (issue_id) REFERENCES issues (id) ON DELETE CASCADE,
    INDEX idx_issue_comments_issue_created (issue_id, created_at ASC, id ASC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS issue_changeset_links (
    issue_id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    relation VARCHAR(24) NOT NULL DEFAULT 'mentions',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (issue_id, changeset_id),
    CONSTRAINT issue_changeset_links_issue_fkey
        FOREIGN KEY (issue_id) REFERENCES issues (id) ON DELETE CASCADE,
    CONSTRAINT issue_changeset_links_cs_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    INDEX idx_issue_changeset_links_cs (changeset_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
