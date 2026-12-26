-- Per-account ref migration journal, immutable pre-fork entity baselines,
-- durable post-fork entity allocations, and append-only account mutation log.
-- Composite PKs stay well under InnoDB's 3072-byte index limit.

CREATE TABLE IF NOT EXISTS account_ref_migrations (
    id VARCHAR(128) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    account_slug VARCHAR(128) NOT NULL,
    source_ref VARCHAR(255) NOT NULL,
    target_ref VARCHAR(255) NOT NULL,
    state VARCHAR(32) NOT NULL,
    source_head_commit_id VARCHAR(128) NOT NULL DEFAULT '',
    source_account_tree_id VARCHAR(256) NOT NULL DEFAULT '',
    fork_commit_id VARCHAR(128) NOT NULL DEFAULT '',
    baseline_mutation_id BIGINT NOT NULL DEFAULT 0,
    retargeted_changeset_ids LONGTEXT NOT NULL,
    retargeted_stack_ids LONGTEXT NOT NULL,
    retargeted_git_import_ids LONGTEXT NOT NULL,
    pre_migration_git_heads LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    rolled_back_at DATETIME(6) NULL,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_account_ref_migrations_slug_created
    ON account_ref_migrations (account_slug, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS account_ref_entity_baselines (
    account_id VARCHAR(96) NOT NULL,
    target_ref VARCHAR(255) NOT NULL,
    fork_commit_id VARCHAR(128) NOT NULL,
    payload_gzip LONGBLOB NOT NULL,
    payload_sha256 VARCHAR(128) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, fork_commit_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_account_ref_entity_baselines_ref
    ON account_ref_entity_baselines (target_ref, created_at DESC);

CREATE TABLE IF NOT EXISTS entity_allocations (
    account_id VARCHAR(96) NOT NULL,
    commit_id VARCHAR(100) NOT NULL,
    path VARCHAR(500) NOT NULL,
    kind VARCHAR(32) NOT NULL,
    entity_id VARCHAR(128) NOT NULL,
    parent_account_id VARCHAR(96) NULL,
    parent_entity_id VARCHAR(128) NULL,
    parent_cutoff_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, commit_id, path, kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_entity_allocations_account_commit
    ON entity_allocations (account_id, commit_id);

CREATE TABLE IF NOT EXISTS account_ref_mutations (
    id BIGINT NOT NULL AUTO_INCREMENT,
    account_slug VARCHAR(128) NOT NULL,
    target_ref VARCHAR(255) NOT NULL,
    mutation_kind VARCHAR(64) NOT NULL,
    entity_id VARCHAR(128) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE INDEX idx_account_ref_mutations_slug_id
    ON account_ref_mutations (account_slug, id DESC);
