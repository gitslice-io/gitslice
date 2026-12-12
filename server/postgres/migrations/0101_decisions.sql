-- Phase 5 Software Factory: first-class Human-in-the-Loop (HITL) decisions.

CREATE TABLE IF NOT EXISTS decisions (
    id text PRIMARY KEY,
    account text NOT NULL,
    slice_id text NOT NULL DEFAULT ''::text,
    slice_name text NOT NULL DEFAULT ''::text,
    title text NOT NULL,
    question text NOT NULL,
    options jsonb NOT NULL DEFAULT '[]'::jsonb,
    status text NOT NULL DEFAULT 'pending'::text,
    chosen_option text NOT NULL DEFAULT ''::text,
    resolution_comment text NOT NULL DEFAULT ''::text,
    issue_id text NOT NULL DEFAULT ''::text,
    changeset_id text NOT NULL DEFAULT ''::text,
    run_id text NOT NULL DEFAULT ''::text,
    context_links jsonb NOT NULL DEFAULT '[]'::jsonb,
    risk_level text NOT NULL DEFAULT ''::text,
    estimated_cost text NOT NULL DEFAULT ''::text,
    commit_to_path text NOT NULL DEFAULT ''::text,
    committed_commit_id text NOT NULL DEFAULT ''::text,
    created_by_subject_id text NOT NULL,
    resolved_by_subject_id text NOT NULL DEFAULT ''::text,
    resolved_at timestamp with time zone,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_decisions_account_status_created
    ON decisions (account, status, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_decisions_slice_status_created
    ON decisions (slice_id, status, created_at DESC, id DESC);
