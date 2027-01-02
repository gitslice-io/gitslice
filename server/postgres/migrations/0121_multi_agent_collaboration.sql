-- Native multi-agent collaboration:
-- 1. Model-family identity & attestation on subjects, api_keys, patchsets,
--    approvals, review comments, and formal reviews.
-- 2. Per-user notification preferences (defaulting agent comments/reviews to
--    escalations_only).
-- 3. Structured review threads (severity, addressed_in_patchset_id,
--    reopen_count, repro_patch).
-- 4. Turn-taking state (changesets.waiting_on, requested_reviewers) and
--    autonomous review loops (changeset_review_loops).

ALTER TABLE subjects
    ADD COLUMN IF NOT EXISTS default_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS default_model_family text NOT NULL DEFAULT ''::text;

ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS attested_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS attested_model_family text NOT NULL DEFAULT ''::text;

ALTER TABLE patchsets
    ADD COLUMN IF NOT EXISTS actor_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_family text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_attested boolean NOT NULL DEFAULT false;

ALTER TABLE approvals
    ADD COLUMN IF NOT EXISTS actor_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_family text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_attested boolean NOT NULL DEFAULT false;

ALTER TABLE changeset_review_comments
    ADD COLUMN IF NOT EXISTS actor_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_family text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_attested boolean NOT NULL DEFAULT false;

ALTER TABLE changeset_reviews
    ADD COLUMN IF NOT EXISTS actor_model text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_family text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS actor_model_attested boolean NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS notification_preferences (
    subject_id text PRIMARY KEY,
    agent_comments text NOT NULL DEFAULT 'escalations_only'::text,
    agent_reviews text NOT NULL DEFAULT 'escalations_only'::text,
    human_comments text NOT NULL DEFAULT 'all'::text,
    human_reviews text NOT NULL DEFAULT 'all'::text,
    escalations boolean NOT NULL DEFAULT true,
    workflow_failures text NOT NULL DEFAULT 'all'::text,
    changeset_submitted boolean NOT NULL DEFAULT true,
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

ALTER TABLE changeset_review_threads
    ADD COLUMN IF NOT EXISTS severity text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS addressed_in_patchset_id text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS reopen_count integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS repro_patch text NOT NULL DEFAULT ''::text;

ALTER TABLE changesets
    ADD COLUMN IF NOT EXISTS waiting_on text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS requested_reviewers jsonb NOT NULL DEFAULT '[]'::jsonb;

CREATE TABLE IF NOT EXISTS changeset_review_loops (
    changeset_id text PRIMARY KEY REFERENCES changesets(id) ON DELETE CASCADE,
    status text NOT NULL DEFAULT 'active'::text,
    round integer NOT NULL DEFAULT 0,
    max_rounds integer NOT NULL DEFAULT 5,
    severity_gate text NOT NULL DEFAULT 'p1'::text,
    last_reviewed_patchset_id text NOT NULL DEFAULT ''::text,
    author_workflow_id text NOT NULL DEFAULT ''::text,
    reviewer_workflow_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    escalation_reason text NOT NULL DEFAULT ''::text,
    started_by_subject_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_changeset_review_loops_status_updated
    ON changeset_review_loops (status, updated_at DESC);
