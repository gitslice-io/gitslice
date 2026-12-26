-- Per-account ref migration journal, immutable pre-fork entity baselines,
-- durable post-fork entity allocations, and append-only account mutation log.

CREATE TABLE IF NOT EXISTS account_ref_migrations (
    id text PRIMARY KEY,
    account_id text NOT NULL,
    account_slug text NOT NULL,
    source_ref text NOT NULL,
    target_ref text NOT NULL,
    state text NOT NULL,
    source_head_commit_id text NOT NULL DEFAULT ''::text,
    source_account_tree_id text NOT NULL DEFAULT ''::text,
    fork_commit_id text NOT NULL DEFAULT ''::text,
    baseline_mutation_id bigint NOT NULL DEFAULT 0,
    retargeted_changeset_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    retargeted_stack_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    retargeted_git_import_ids jsonb NOT NULL DEFAULT '[]'::jsonb,
    pre_migration_git_heads jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    rolled_back_at timestamp with time zone
);

CREATE INDEX IF NOT EXISTS idx_account_ref_migrations_slug_created
    ON account_ref_migrations (account_slug, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS account_ref_entity_baselines (
    account_id text NOT NULL,
    target_ref text NOT NULL,
    fork_commit_id text NOT NULL,
    payload_gzip bytea NOT NULL,
    payload_sha256 text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, fork_commit_id)
);

CREATE INDEX IF NOT EXISTS idx_account_ref_entity_baselines_ref
    ON account_ref_entity_baselines (target_ref, created_at DESC);

CREATE TABLE IF NOT EXISTS entity_allocations (
    account_id text NOT NULL,
    commit_id text NOT NULL,
    path text NOT NULL,
    kind text NOT NULL,
    entity_id text NOT NULL,
    parent_account_id text,
    parent_entity_id text,
    parent_cutoff_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, commit_id, path, kind)
);

CREATE INDEX IF NOT EXISTS idx_entity_allocations_account_commit
    ON entity_allocations (account_id, commit_id);

CREATE TABLE IF NOT EXISTS account_ref_mutations (
    id bigserial PRIMARY KEY,
    account_slug text NOT NULL,
    target_ref text NOT NULL,
    mutation_kind text NOT NULL,
    entity_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_account_ref_mutations_slug_id
    ON account_ref_mutations (account_slug, id DESC);
