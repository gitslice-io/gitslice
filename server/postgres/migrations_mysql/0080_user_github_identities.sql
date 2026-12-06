-- Per-user encrypted GitHub credentials for PR attribution, plus per-mirror
-- PR identity policy (design/35_git_mirrors.md).

CREATE TABLE IF NOT EXISTS user_github_identities (
    subject_id VARCHAR(96) NOT NULL,
    host VARCHAR(255) NOT NULL DEFAULT 'github.com',
    github_user_id BIGINT NOT NULL DEFAULT 0,
    github_login VARCHAR(255) NOT NULL DEFAULT '',
    github_email VARCHAR(320) NOT NULL DEFAULT '',
    auth_kind VARCHAR(32) NOT NULL DEFAULT 'pat',
    encrypted_token MEDIUMTEXT NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (subject_id, host),
    CONSTRAINT user_github_identities_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE slice_git_mirrors ADD COLUMN pr_identity VARCHAR(32) NOT NULL DEFAULT 'author';
ALTER TABLE slice_git_mirrors ADD COLUMN require_user_identity TINYINT(1) NOT NULL DEFAULT 0;
