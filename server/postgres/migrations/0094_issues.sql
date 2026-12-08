-- Slice-scoped issue tracker with labels, assignees, comments, and automatic
-- changeset linking/closing ("Fixes #N").

CREATE TABLE IF NOT EXISTS issues (
    id text PRIMARY KEY,
    slice_id text NOT NULL,
    account text NOT NULL,
    slice_name text NOT NULL,
    number bigint NOT NULL,
    title text NOT NULL,
    body text NOT NULL DEFAULT ''::text,
    status text NOT NULL DEFAULT 'open'::text,
    author_subject_id text NOT NULL,
    labels jsonb NOT NULL DEFAULT '[]'::jsonb,
    assignees jsonb NOT NULL DEFAULT '[]'::jsonb,
    closed_by_subject_id text NOT NULL DEFAULT ''::text,
    closed_by_changeset_id text NOT NULL DEFAULT ''::text,
    closed_at timestamp with time zone,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    UNIQUE (slice_id, number)
);

CREATE INDEX IF NOT EXISTS idx_issues_slice_status_updated
    ON issues (slice_id, status, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_issues_account_slice_number
    ON issues (account, slice_name, number DESC);

CREATE TABLE IF NOT EXISTS issue_comments (
    id text PRIMARY KEY,
    issue_id text NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    author_subject_id text NOT NULL,
    body text NOT NULL,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_issue_comments_issue_created
    ON issue_comments (issue_id, created_at ASC, id ASC);

CREATE TABLE IF NOT EXISTS issue_changeset_links (
    issue_id text NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    changeset_id text NOT NULL REFERENCES changesets(id) ON DELETE CASCADE,
    relation text NOT NULL DEFAULT 'mentions'::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, changeset_id)
);

CREATE INDEX IF NOT EXISTS idx_issue_changeset_links_cs
    ON issue_changeset_links (changeset_id);
