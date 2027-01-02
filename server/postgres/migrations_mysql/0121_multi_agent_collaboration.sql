-- Native multi-agent collaboration (MySQL 8.0/8.4 & TiDB v8.5.1):
-- 1. Model-family identity & attestation on subjects, api_keys, patchsets,
--    approvals, review comments, and formal reviews.
-- 2. Per-user notification preferences (defaulting agent comments/reviews to
--    escalations_only).
-- 3. Structured review threads (severity, addressed_in_patchset_id,
--    reopen_count, repro_patch).
-- 4. Turn-taking state (changesets.waiting_on, requested_reviewers) and
--    autonomous review loops (changeset_review_loops).

ALTER TABLE subjects ADD COLUMN default_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE subjects ADD COLUMN default_model_family VARCHAR(64) NOT NULL DEFAULT '';

ALTER TABLE api_keys ADD COLUMN attested_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE api_keys ADD COLUMN attested_model_family VARCHAR(64) NOT NULL DEFAULT '';

ALTER TABLE patchsets ADD COLUMN actor_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE patchsets ADD COLUMN actor_model_family VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE patchsets ADD COLUMN actor_model_attested TINYINT(1) NOT NULL DEFAULT 0;

ALTER TABLE approvals ADD COLUMN actor_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN actor_model_family VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN actor_model_attested TINYINT(1) NOT NULL DEFAULT 0;

ALTER TABLE changeset_review_comments ADD COLUMN actor_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE changeset_review_comments ADD COLUMN actor_model_family VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE changeset_review_comments ADD COLUMN actor_model_attested TINYINT(1) NOT NULL DEFAULT 0;

ALTER TABLE changeset_reviews ADD COLUMN actor_model VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE changeset_reviews ADD COLUMN actor_model_family VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE changeset_reviews ADD COLUMN actor_model_attested TINYINT(1) NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS notification_preferences (
    subject_id VARCHAR(96) NOT NULL,
    agent_comments VARCHAR(32) NOT NULL DEFAULT 'escalations_only',
    agent_reviews VARCHAR(32) NOT NULL DEFAULT 'escalations_only',
    human_comments VARCHAR(32) NOT NULL DEFAULT 'all',
    human_reviews VARCHAR(32) NOT NULL DEFAULT 'all',
    escalations TINYINT(1) NOT NULL DEFAULT 1,
    workflow_failures VARCHAR(32) NOT NULL DEFAULT 'all',
    changeset_submitted TINYINT(1) NOT NULL DEFAULT 1,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE changeset_review_threads ADD COLUMN severity VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE changeset_review_threads ADD COLUMN addressed_in_patchset_id VARCHAR(96) NOT NULL DEFAULT '';
ALTER TABLE changeset_review_threads ADD COLUMN reopen_count INT NOT NULL DEFAULT 0;
ALTER TABLE changeset_review_threads ADD COLUMN repro_patch MEDIUMTEXT NULL;

ALTER TABLE changesets ADD COLUMN waiting_on VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE changesets ADD COLUMN requested_reviewers JSON NULL;

CREATE TABLE IF NOT EXISTS changeset_review_loops (
    changeset_id VARCHAR(96) NOT NULL,
    status VARCHAR(32) NOT NULL DEFAULT 'active',
    round INT NOT NULL DEFAULT 0,
    max_rounds INT NOT NULL DEFAULT 5,
    severity_gate VARCHAR(16) NOT NULL DEFAULT 'p1',
    last_reviewed_patchset_id VARCHAR(96) NOT NULL DEFAULT '',
    author_workflow_id VARCHAR(191) NOT NULL DEFAULT '',
    reviewer_workflow_ids JSON NOT NULL,
    escalation_reason VARCHAR(64) NOT NULL DEFAULT '',
    started_by_subject_id VARCHAR(96) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (changeset_id),
    CONSTRAINT changeset_review_loops_cs_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE,
    INDEX idx_changeset_review_loops_status_updated (status, updated_at DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
