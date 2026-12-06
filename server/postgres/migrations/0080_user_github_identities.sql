-- Per-user encrypted GitHub credentials for PR attribution, plus per-mirror
-- PR identity policy (design/35_git_mirrors.md).

CREATE TABLE IF NOT EXISTS user_github_identities (
    subject_id text NOT NULL REFERENCES subjects(id) ON DELETE CASCADE,
    host text NOT NULL DEFAULT 'github.com',
    github_user_id bigint NOT NULL DEFAULT 0,
    github_login text NOT NULL DEFAULT '',
    github_email text NOT NULL DEFAULT '',
    auth_kind text NOT NULL DEFAULT 'pat',
    encrypted_token text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (subject_id, host)
);

ALTER TABLE slice_git_mirrors
    ADD COLUMN IF NOT EXISTS pr_identity text NOT NULL DEFAULT 'author',
    ADD COLUMN IF NOT EXISTS require_user_identity boolean NOT NULL DEFAULT false;
