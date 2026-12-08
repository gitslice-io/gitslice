-- Inline and general changeset review threads, comments (with optional
-- suggested edits), and formal review verdicts (approved / changes_requested /
-- commented).

CREATE TABLE IF NOT EXISTS changeset_review_threads (
    id text PRIMARY KEY,
    changeset_id text NOT NULL REFERENCES changesets(id) ON DELETE CASCADE,
    patchset_id text NOT NULL DEFAULT ''::text,
    path text NOT NULL DEFAULT ''::text,
    side text NOT NULL DEFAULT ''::text,
    start_line integer NOT NULL DEFAULT 0,
    end_line integer NOT NULL DEFAULT 0,
    status text NOT NULL DEFAULT 'open'::text,
    resolved_by_subject_id text NOT NULL DEFAULT ''::text,
    resolved_at timestamp with time zone,
    created_by_subject_id text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_changeset_review_threads_cs_updated
    ON changeset_review_threads (changeset_id, updated_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_changeset_review_threads_cs_status
    ON changeset_review_threads (changeset_id, status);

CREATE TABLE IF NOT EXISTS changeset_review_comments (
    id text PRIMARY KEY,
    thread_id text NOT NULL REFERENCES changeset_review_threads(id) ON DELETE CASCADE,
    changeset_id text NOT NULL REFERENCES changesets(id) ON DELETE CASCADE,
    author_subject_id text NOT NULL,
    body text NOT NULL,
    suggestion text NOT NULL DEFAULT ''::text,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_changeset_review_comments_thread
    ON changeset_review_comments (thread_id, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_changeset_review_comments_cs
    ON changeset_review_comments (changeset_id, created_at ASC, id ASC);

CREATE TABLE IF NOT EXISTS changeset_reviews (
    id text PRIMARY KEY,
    changeset_id text NOT NULL REFERENCES changesets(id) ON DELETE CASCADE,
    patchset_id text NOT NULL DEFAULT ''::text,
    subject_id text NOT NULL,
    verdict text NOT NULL,
    body text NOT NULL DEFAULT ''::text,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_changeset_reviews_cs_ps_created
    ON changeset_reviews (changeset_id, patchset_id, created_at ASC, id ASC);
