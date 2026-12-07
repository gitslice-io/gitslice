-- Scoped per-patchset agent conversation attachments.
-- Stores metadata and content-addressed object-store payload hashes for
-- transcript slices attached by external coding-agent harnesses (Claude Code,
-- Codex CLI, Cursor, OpenCode, Antigravity, etc.).

CREATE TABLE IF NOT EXISTS patchset_conversations (
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    harness text NOT NULL,
    harness_version text DEFAULT ''::text NOT NULL,
    external_session_id text DEFAULT ''::text NOT NULL,
    models_json text DEFAULT '[]'::text NOT NULL,
    turn_count integer DEFAULT 0 NOT NULL,
    mode text DEFAULT 'messages'::text NOT NULL,
    redacted boolean DEFAULT true NOT NULL,
    start_cursor text DEFAULT ''::text NOT NULL,
    end_cursor text DEFAULT ''::text NOT NULL,
    input_tokens bigint DEFAULT 0 NOT NULL,
    output_tokens bigint DEFAULT 0 NOT NULL,
    payload_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    PRIMARY KEY (patchset_id),
    CONSTRAINT patchset_conversations_changeset_id_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets(id) ON DELETE CASCADE,
    CONSTRAINT patchset_conversations_patchset_id_fkey
        FOREIGN KEY (patchset_id) REFERENCES patchsets(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS patchset_conversations_changeset_idx
    ON patchset_conversations USING btree (changeset_id);
