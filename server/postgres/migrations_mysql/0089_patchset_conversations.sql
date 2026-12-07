-- Scoped per-patchset agent conversation attachments.
-- Stores metadata and content-addressed object-store payload hashes for
-- transcript slices attached by external coding-agent harnesses (Claude Code,
-- Codex CLI, Cursor, OpenCode, Antigravity, etc.).

CREATE TABLE IF NOT EXISTS patchset_conversations (
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(255) NOT NULL,
    harness VARCHAR(64) NOT NULL,
    harness_version VARCHAR(64) NOT NULL DEFAULT '',
    external_session_id VARCHAR(255) NOT NULL DEFAULT '',
    models_json LONGTEXT NOT NULL,
    turn_count INT NOT NULL DEFAULT 0,
    mode VARCHAR(32) NOT NULL DEFAULT 'messages',
    redacted BOOLEAN NOT NULL DEFAULT TRUE,
    start_cursor VARCHAR(255) NOT NULL DEFAULT '',
    end_cursor VARCHAR(255) NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    payload_hash VARCHAR(128) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (patchset_id),
    CONSTRAINT patchset_conversations_changeset_id_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    CONSTRAINT patchset_conversations_patchset_id_fkey
        FOREIGN KEY (patchset_id) REFERENCES patchsets (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX patchset_conversations_changeset_idx
    ON patchset_conversations (changeset_id);
