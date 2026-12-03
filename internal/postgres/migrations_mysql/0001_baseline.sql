-- Canonical squashed Gitslice baseline schema for MySQL 8.0+ and TiDB.
-- Equivalent to PostgreSQL 0001_baseline.sql (all 64 application tables).
-- Future incremental migrations should start at 0080_<name>.sql.

CREATE TABLE IF NOT EXISTS account_ci_daemons (
    account_id VARCHAR(96) NOT NULL,
    daemon_id VARCHAR(255) NOT NULL,
    position INT NOT NULL DEFAULT 0,
    added_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, daemon_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_group_members (
    group_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    added_by_subject_id VARCHAR(96),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (group_id, subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_groups (
    id VARCHAR(96) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    name VARCHAR(255) NOT NULL,
    description LONGTEXT,
    created_by_subject_id VARCHAR(96),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT account_groups_account_id_name_key UNIQUE (account_id, name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_invitations (
    account_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    role VARCHAR(255) NOT NULL,
    invited_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_memberships (
    account_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    role VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, subject_id, role)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS accounts (
    id VARCHAR(96) NOT NULL,
    slug VARCHAR(255) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    created_by_subject_id VARCHAR(255),
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    description LONGTEXT,
    website VARCHAR(1024) NOT NULL DEFAULT '',
    avatar_key VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (id),
    CONSTRAINT accounts_slug_key UNIQUE (slug)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_conversation_events (
    id VARCHAR(255) NOT NULL,
    conversation_id VARCHAR(96) NOT NULL,
    seq BIGINT NOT NULL,
    role VARCHAR(255) NOT NULL,
    type VARCHAR(255) NOT NULL,
    text LONGTEXT,
    data_json LONGTEXT,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    item_id VARCHAR(255) NOT NULL DEFAULT '',
    client_seq BIGINT NOT NULL DEFAULT 0,
    client_seq_unique BIGINT GENERATED ALWAYS AS (CASE WHEN client_seq > 0 THEN client_seq ELSE NULL END) STORED,
    PRIMARY KEY (id),
    CONSTRAINT agent_conversation_events_conversation_id_seq_key UNIQUE (conversation_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_conversations (
    id VARCHAR(96) NOT NULL,
    daemon_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL DEFAULT '',
    slice_name VARCHAR(255) NOT NULL DEFAULT '',
    title VARCHAR(1024) NOT NULL DEFAULT '',
    status VARCHAR(255) NOT NULL DEFAULT 'active',
    workspace_subdir VARCHAR(255) NOT NULL DEFAULT '',
    next_seq BIGINT NOT NULL DEFAULT 1,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    role VARCHAR(255) NOT NULL DEFAULT 'contributor',
    PRIMARY KEY (id),
    CONSTRAINT agent_conversations_role_check CHECK ((role IN ('reader', 'contributor', 'writer')))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_daemons (
    id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    account VARCHAR(255) NOT NULL,
    name VARCHAR(255) NOT NULL DEFAULT '',
    runtime VARCHAR(255) NOT NULL DEFAULT 'codex',
    version VARCHAR(255) NOT NULL DEFAULT '',
    status VARCHAR(255) NOT NULL DEFAULT 'offline',
    last_seen_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    label VARCHAR(255) NOT NULL DEFAULT '',
    standby_until DATETIME(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_invites (
    id VARCHAR(255) NOT NULL,
    token_hash VARCHAR(255) NOT NULL,
    created_by_subject_id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(255) NOT NULL DEFAULT '',
    slice_account VARCHAR(255) NOT NULL DEFAULT '',
    slice_slug VARCHAR(255) NOT NULL DEFAULT '',
    slice_role VARCHAR(255) NOT NULL DEFAULT '',
    suggested_username VARCHAR(255) NOT NULL DEFAULT '',
    expires_at DATETIME(6) NOT NULL,
    consumed_at DATETIME(6),
    consumed_by_subject_id VARCHAR(255),
    revoked_at DATETIME(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT agent_invites_token_hash_key UNIQUE (token_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_registrations (
    subject_id VARCHAR(96) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    owner_email VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    claimed_at DATETIME(6),
    claimed_by_subject_id VARCHAR(96),
    registration_token_hash VARCHAR(255),
    requested_slice_account VARCHAR(255) NOT NULL DEFAULT '',
    requested_slice_slug VARCHAR(255) NOT NULL DEFAULT '',
    requested_slice_role VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS api_keys (
    id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    name VARCHAR(255) NOT NULL,
    token_hash VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    last_used_at DATETIME(6),
    expires_at DATETIME(6),
    revoked_at DATETIME(6),
    slice_ids JSON,
    max_role VARCHAR(255),
    parent_key_id VARCHAR(96),
    purpose VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (id),
    CONSTRAINT api_keys_token_hash_key UNIQUE (token_hash),
    CONSTRAINT api_keys_max_role_check CHECK (((max_role IS NULL) OR (max_role IN ('reader', 'contributor', 'writer'))))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS approvals (
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (changeset_id, patchset_id, subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_artifacts (
    id VARCHAR(255) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    run_id VARCHAR(255) NOT NULL,
    root_run_id VARCHAR(255) NOT NULL,
    folder VARCHAR(191) NOT NULL,
    name VARCHAR(191) NOT NULL,
    sha256 VARCHAR(255) NOT NULL,
    size_bytes BIGINT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_caches (
    account_id VARCHAR(96) NOT NULL,
    folder VARCHAR(191) NOT NULL,
    cache_key VARCHAR(440) NOT NULL,
    sha256 VARCHAR(255) NOT NULL,
    size_bytes BIGINT NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (account_id, folder, cache_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_run_logs (
    run_id VARCHAR(96) NOT NULL,
    seq BIGINT NOT NULL,
    stream VARCHAR(255) NOT NULL,
    chunk VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (run_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS automation_runs (
    id VARCHAR(96) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    automation_id VARCHAR(191) NOT NULL,
    folder VARCHAR(191) NOT NULL,
    action VARCHAR(255) NOT NULL,
    event_id VARCHAR(255) NOT NULL,
    event_kind VARCHAR(255) NOT NULL,
    changeset_id VARCHAR(255) NOT NULL DEFAULT '',
    patchset_id VARCHAR(255) NOT NULL DEFAULT '',
    commit_id VARCHAR(80) NOT NULL DEFAULT '',
    target_ref VARCHAR(128) NOT NULL DEFAULT '',
    definition_commit_id VARCHAR(80) NOT NULL DEFAULT '',
    spec JSON NOT NULL,
    payload JSON NOT NULL,
    state JSON,
    status VARCHAR(255) NOT NULL,
    attempt INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 1,
    error LONGTEXT,
    response_status INT NOT NULL DEFAULT 0,
    lease_until DATETIME(6),
    next_attempt_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    deadline DATETIME(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    started_at DATETIME(6),
    finished_at DATETIME(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    triggered_by VARCHAR(255) NOT NULL DEFAULT '',
    triggered_by_kind VARCHAR(255) NOT NULL DEFAULT '',
    concurrency_group VARCHAR(191) NOT NULL DEFAULT '',
    details_url VARCHAR(1024) NOT NULL DEFAULT '',
    template_id VARCHAR(255) NOT NULL DEFAULT '',
    template_commit_id VARCHAR(80) NOT NULL DEFAULT '',
    parent_run_id VARCHAR(128) NOT NULL DEFAULT '',
    step_index INT NOT NULL DEFAULT 0,
    step_id VARCHAR(255) NOT NULL DEFAULT '',
    outputs JSON,
    runs_on VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS blame_snapshots (
    commit_id VARCHAR(80) NOT NULL,
    path VARCHAR(500) NOT NULL,
    data LONGBLOB NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (commit_id, path)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS blob_slices (
    content_hash VARCHAR(80) NOT NULL,
    slice_id VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (content_hash, slice_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS blobs (
    id VARCHAR(80) NOT NULL,
    content_hash VARCHAR(80) NOT NULL,
    size BIGINT NOT NULL,
    storage_location VARCHAR(1024) NOT NULL,
    state VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    git_blob_id VARCHAR(80),
    PRIMARY KEY (id),
    CONSTRAINT blobs_content_hash_key UNIQUE (content_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changeset_collaborators (
    changeset_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    added_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (changeset_id, subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changeset_stack_entries (
    stack_id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    parent_changeset_id VARCHAR(96),
    parent_patchset_id VARCHAR(96),
    sibling_order BIGINT NOT NULL,
    display_order BIGINT NOT NULL,
    depth BIGINT NOT NULL,
    state VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    root_sibling_order INT GENERATED ALWAYS AS (CASE WHEN parent_changeset_id IS NULL THEN sibling_order ELSE NULL END) STORED,
    PRIMARY KEY (stack_id, changeset_id),
    CONSTRAINT changeset_stack_entries_stack_id_display_order_key UNIQUE (stack_id, display_order),
    CONSTRAINT changeset_stack_entries_stack_id_parent_changeset_id_siblin_key UNIQUE (stack_id, parent_changeset_id, sibling_order)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changeset_stacks (
    id VARCHAR(96) NOT NULL,
    authoring_account VARCHAR(255) NOT NULL,
    authoring_slice VARCHAR(255) NOT NULL,
    authoring_slice_id VARCHAR(96) NOT NULL,
    target_ref VARCHAR(128) NOT NULL,
    base_commit_id VARCHAR(255) NOT NULL,
    title VARCHAR(255) NOT NULL,
    status VARCHAR(255) NOT NULL,
    active_entry_changeset_id VARCHAR(96),
    root_entry_changeset_id VARCHAR(96),
    created_by VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS changesets (
    id VARCHAR(96) NOT NULL,
    authoring_account VARCHAR(255) NOT NULL,
    authoring_slice VARCHAR(255) NOT NULL,
    authoring_slice_id VARCHAR(255) NOT NULL,
    author_subject_id VARCHAR(96) NOT NULL,
    target_ref VARCHAR(128) NOT NULL,
    base_commit_id VARCHAR(80) NOT NULL,
    title VARCHAR(1024) NOT NULL,
    description LONGTEXT NOT NULL,
    status VARCHAR(255) NOT NULL,
    affected_paths JSON NOT NULL,
    current_patchset_id VARCHAR(255),
    current_patchset_number BIGINT NOT NULL DEFAULT 0,
    commit_id VARCHAR(80),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    number BIGINT NOT NULL,
    submit_blocked_reason LONGTEXT,
    stack_id VARCHAR(96),
    stack_order BIGINT,
    stack_depth BIGINT,
    sibling_order BIGINT,
    parent_changeset_id VARCHAR(96),
    parent_patchset_id VARCHAR(96),
    base_kind VARCHAR(255) NOT NULL DEFAULT 'commit',
    original_author_subject_id VARCHAR(96),
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    submitted_by_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    submitted_controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    submitted_key_id VARCHAR(255) NOT NULL DEFAULT '',
    submitted_daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    submitted_conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    submit_blocked_code VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_results (
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(96) NOT NULL,
    check_name VARCHAR(255) NOT NULL,
    status VARCHAR(255) NOT NULL,
    reported_by VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (changeset_id, patchset_id, check_name),
    CONSTRAINT check_results_status_check CHECK ((status IN ('pass', 'fail')))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_run_logs (
    id VARCHAR(255) NOT NULL,
    run_id VARCHAR(96) NOT NULL,
    seq BIGINT NOT NULL,
    stream VARCHAR(255) NOT NULL,
    chunk VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT check_run_logs_run_id_seq_key UNIQUE (run_id, seq),
    CONSTRAINT check_run_logs_stream_check CHECK ((stream IN ('stdout', 'stderr')))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_runs (
    id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(255) NOT NULL,
    patchset_id VARCHAR(255) NOT NULL,
    check_name VARCHAR(255) NOT NULL,
    daemon_id VARCHAR(255),
    provenance VARCHAR(255) NOT NULL DEFAULT 'self',
    attempt INT NOT NULL DEFAULT 1,
    superseded_by_run_id VARCHAR(96),
    status VARCHAR(255) NOT NULL,
    exit_code INT,
    summary LONGTEXT,
    started_at DATETIME(6),
    finished_at DATETIME(6),
    duration_ms BIGINT,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    automation_run_id VARCHAR(255),
    details_url VARCHAR(1024) NOT NULL DEFAULT '',
    annotations JSON,
    claimed_by VARCHAR(255),
    lease_expires_at DATETIME(6),
    PRIMARY KEY (id),
    CONSTRAINT check_runs_provenance_check CHECK ((provenance IN ('self', 'ci'))),
    CONSTRAINT check_runs_status_check CHECK ((status IN ('queued', 'running', 'passed', 'failed', 'errored', 'skipped', 'canceled')))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS cli_login_sessions (
    code_hash VARCHAR(255) NOT NULL,
    status VARCHAR(255) NOT NULL DEFAULT 'pending',
    subject_id VARCHAR(96),
    session_token VARCHAR(255),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (code_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS commit_changed_paths (
    target_ref VARCHAR(128) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    path VARCHAR(500) NOT NULL,
    change_kind VARCHAR(255) NOT NULL DEFAULT 'modified',
    committed_at DATETIME(6) NOT NULL,
    PRIMARY KEY (target_ref, commit_id, path)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS commit_entity_changes (
    target_ref VARCHAR(128) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    entity_id VARCHAR(80) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    path VARCHAR(340) NOT NULL,
    old_path VARCHAR(255),
    change_kind VARCHAR(32) NOT NULL,
    source VARCHAR(255) NOT NULL DEFAULT 'explicit',
    confidence INT NOT NULL DEFAULT 100,
    content_hash VARCHAR(255),
    mode INT,
    committed_at DATETIME(6) NOT NULL,
    PRIMARY KEY (target_ref, commit_id, account_id, entity_id, path, change_kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS commits (
    id VARCHAR(80) NOT NULL,
    parent_ids JSON NOT NULL,
    root_tree_id VARCHAR(255) NOT NULL,
    author_subject_id VARCHAR(255),
    message LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL,
    changed_paths JSON NOT NULL,
    metadata JSON,
    first_parent_id VARCHAR(255),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS current_path_entities (
    target_ref VARCHAR(128) NOT NULL,
    path VARCHAR(500) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    entity_id VARCHAR(80) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    content_hash VARCHAR(255),
    mode INT,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (target_ref, path)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS daemon_slice_exposures (
    daemon_id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(96) NOT NULL,
    exposed_by VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (daemon_id, slice_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS feedback (
    id VARCHAR(255) NOT NULL,
    subject_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL DEFAULT '',
    body LONGTEXT NOT NULL,
    category VARCHAR(255) NOT NULL DEFAULT 'other',
    context JSON,
    status VARCHAR(255) NOT NULL DEFAULT 'open',
    resolution LONGTEXT,
    resolved_by VARCHAR(255) NOT NULL DEFAULT '',
    resolved_at DATETIME(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS fs_entities (
    account_id VARCHAR(96) NOT NULL,
    entity_id VARCHAR(80) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    created_commit_id VARCHAR(80),
    deleted_commit_id VARCHAR(80),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, entity_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS git_import_commits (
    import_id VARCHAR(96) NOT NULL,
    git_commit_id VARCHAR(80) NOT NULL,
    native_commit_id VARCHAR(80) NOT NULL,
    message LONGTEXT NOT NULL,
    position BIGINT NOT NULL,
    changed_path_count INT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    author_name VARCHAR(255) NOT NULL DEFAULT '',
    author_email VARCHAR(255) NOT NULL DEFAULT '',
    authored_at DATETIME(6),
    full_message LONGTEXT,
    PRIMARY KEY (import_id, git_commit_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS git_imports (
    id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    source VARCHAR(240) NOT NULL,
    mount_path VARCHAR(255) NOT NULL,
    authoring_account VARCHAR(255) NOT NULL,
    authoring_slice VARCHAR(255) NOT NULL,
    authoring_slice_id VARCHAR(96) NOT NULL,
    target_ref VARCHAR(128) NOT NULL,
    mode VARCHAR(32) NOT NULL,
    status VARCHAR(255) NOT NULL,
    total_commits BIGINT NOT NULL DEFAULT 0,
    imported_count BIGINT NOT NULL DEFAULT 0,
    last_git_commit_id VARCHAR(80),
    final_native_commit_id VARCHAR(255),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT git_imports_source_mount_path_authoring_slice_id_target_ref_key UNIQUE (source, mount_path, authoring_slice_id, target_ref, mode)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS git_mirror_changeset_refs (
    slice_id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(255) NOT NULL,
    patchset_id VARCHAR(255) NOT NULL DEFAULT '',
    action VARCHAR(255) NOT NULL DEFAULT 'push',
    ref VARCHAR(255) NOT NULL DEFAULT '',
    pending_seq BIGINT NOT NULL DEFAULT 1,
    pushed_seq BIGINT NOT NULL DEFAULT 0,
    next_attempt_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    lease_until DATETIME(6),
    failures INT NOT NULL DEFAULT 0,
    last_git_sha VARCHAR(255) NOT NULL DEFAULT '',
    last_patchset_id VARCHAR(255) NOT NULL DEFAULT '',
    last_error LONGTEXT,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    pr_number INT NOT NULL DEFAULT 0,
    pr_url VARCHAR(1024) NOT NULL DEFAULT '',
    pr_state VARCHAR(255) NOT NULL DEFAULT '',
    pr_merge_commit_sha VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (slice_id, changeset_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS outbox (
    id BIGINT NOT NULL AUTO_INCREMENT,
    kind VARCHAR(255) NOT NULL,
    payload JSON NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    processed_at DATETIME(6),
    attempts INT NOT NULL DEFAULT 0,
    failed_at DATETIME(6),
    last_error VARCHAR(255),
    target_ref VARCHAR(128) NOT NULL DEFAULT '',
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS packed_objects (
    object_key VARCHAR(500) NOT NULL,
    pack_key VARCHAR(500) NOT NULL,
    byte_offset BIGINT NOT NULL,
    byte_length BIGINT NOT NULL,
    codec VARCHAR(255) NOT NULL DEFAULT 'raw',
    raw_length BIGINT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (object_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS patchset_secret_allowances (
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(255) NOT NULL,
    allowed_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (changeset_id, patchset_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS patchsets (
    id VARCHAR(96) NOT NULL,
    changeset_id VARCHAR(96) NOT NULL,
    number BIGINT NOT NULL,
    base_commit_id VARCHAR(80) NOT NULL,
    author_subject_id VARCHAR(96) NOT NULL,
    file_edits JSON NOT NULL,
    changed_paths JSON NOT NULL,
    coverage JSON NOT NULL,
    path_bases JSON NOT NULL,
    read_set JSON NOT NULL,
    write_set JSON NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    conflicts JSON,
    kind VARCHAR(255) NOT NULL DEFAULT '',
    submit_requirements JSON,
    base_kind VARCHAR(255) NOT NULL DEFAULT 'commit',
    base_patchset_id VARCHAR(96),
    base_tree_id VARCHAR(80),
    result_tree_id VARCHAR(80),
    stack_parent_patchset_id VARCHAR(96),
    authoring_conversation_id VARCHAR(255),
    authoring_conversation_seq BIGINT NOT NULL DEFAULT 0,
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (id),
    CONSTRAINT patchsets_changeset_id_number_key UNIQUE (changeset_id, number)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS path_heads (
    path VARCHAR(500) NOT NULL,
    `exists` TINYINT(1) NOT NULL,
    entry_fingerprint VARCHAR(255) NOT NULL,
    blob_id VARCHAR(255),
    content_hash VARCHAR(80),
    mode INT,
    size BIGINT,
    accepted_changeset_id VARCHAR(96),
    accepted_patchset_id VARCHAR(255),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (path)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS path_intents (
    id VARCHAR(255) NOT NULL,
    slice_id VARCHAR(96) NOT NULL,
    account_slug VARCHAR(255) NOT NULL,
    slice_slug VARCHAR(255) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    pattern VARCHAR(500) NOT NULL,
    message LONGTEXT,
    changeset_id VARCHAR(96),
    expires_at DATETIME(6) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS pending_publish (
    id VARCHAR(255) NOT NULL,
    sequence BIGINT NOT NULL AUTO_INCREMENT,
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(96) NOT NULL,
    target_ref VARCHAR(128) NOT NULL,
    base_ref_commit_id VARCHAR(80) NOT NULL,
    status VARCHAR(255) NOT NULL,
    commit_id VARCHAR(80),
    error VARCHAR(255),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    published_at DATETIME(6),
    claim_token VARCHAR(255),
    PRIMARY KEY (id),
    CONSTRAINT pending_publish_changeset_id_key UNIQUE (changeset_id),
    CONSTRAINT pending_publish_sequence_key UNIQUE (sequence)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS rate_limit_buckets (
    bucket_key VARCHAR(500) NOT NULL,
    tokens DOUBLE NOT NULL,
    last_refill DATETIME(6) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    last_allowed TINYINT(1) NOT NULL DEFAULT 1,
    PRIMARY KEY (bucket_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS ref_materialized_heads (
    target_ref VARCHAR(128) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (target_ref)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS refs (
    name VARCHAR(128) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    version BIGINT NOT NULL DEFAULT 0,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_by VARCHAR(255),
    PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS secret_paths (
    secret_id VARCHAR(96) NOT NULL,
    path VARCHAR(500) NOT NULL,
    name VARCHAR(191) NOT NULL,
    PRIMARY KEY (secret_id, path)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS secret_slices (
    secret_id VARCHAR(96) NOT NULL,
    slice_id VARCHAR(96) NOT NULL,
    name VARCHAR(191) NOT NULL,
    PRIMARY KEY (secret_id, slice_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS secrets (
    id VARCHAR(96) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    name VARCHAR(191) NOT NULL,
    value VARCHAR(255) NOT NULL,
    all_slices TINYINT(1) NOT NULL DEFAULT 0,
    created_by VARCHAR(255) NOT NULL DEFAULT '',
    updated_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    all_slices_name VARCHAR(191) GENERATED ALWAYS AS (CASE WHEN all_slices = 1 THEN name ELSE NULL END) STORED,
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS sessions (
    id VARCHAR(255) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    token_hash VARCHAR(255) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    revoked_at DATETIME(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    CONSTRAINT sessions_token_hash_key UNIQUE (token_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_aliases (
    account_id VARCHAR(96) NOT NULL,
    slug VARCHAR(255) NOT NULL,
    slice_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, slug)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_ci_daemons (
    slice_id VARCHAR(96) NOT NULL,
    daemon_id VARCHAR(255) NOT NULL,
    position INT NOT NULL DEFAULT 0,
    added_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (slice_id, daemon_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_definition_versions (
    slice_id VARCHAR(96) NOT NULL,
    version BIGINT NOT NULL,
    definition_hash VARCHAR(255) NOT NULL,
    visibility VARCHAR(255) NOT NULL,
    included_paths JSON NOT NULL,
    required_approvals INT NOT NULL DEFAULT 0,
    required_checks JSON,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    created_by VARCHAR(255),
    required_human_approvals INT NOT NULL DEFAULT 0,
    approvers_group VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (slice_id, version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_git_mirrors (
    slice_id VARCHAR(96) NOT NULL,
    url VARCHAR(1024) NOT NULL,
    branch VARCHAR(255) NOT NULL DEFAULT 'main',
    username VARCHAR(255) NOT NULL DEFAULT '',
    token_secret VARCHAR(255) NOT NULL DEFAULT '',
    created_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    pending_seq BIGINT NOT NULL DEFAULT 1,
    pushed_seq BIGINT NOT NULL DEFAULT 0,
    next_attempt_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    lease_until DATETIME(6),
    failures INT NOT NULL DEFAULT 0,
    last_attempt_at DATETIME(6),
    last_pushed_at DATETIME(6),
    last_pushed_commit VARCHAR(255) NOT NULL DEFAULT '',
    last_pushed_native VARCHAR(255) NOT NULL DEFAULT '',
    last_error LONGTEXT,
    mirror_changesets TINYINT(1) NOT NULL DEFAULT 0,
    changeset_ref_prefix VARCHAR(255) NOT NULL DEFAULT '',
    mode VARCHAR(255) NOT NULL DEFAULT 'push',
    webhook_secret VARCHAR(255) NOT NULL DEFAULT '',
    poll_interval_seconds INT NOT NULL DEFAULT 0,
    open_pull_requests TINYINT(1) NOT NULL DEFAULT 0,
    PRIMARY KEY (slice_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_group_members (
    slice_id VARCHAR(96) NOT NULL,
    group_id VARCHAR(96) NOT NULL,
    role VARCHAR(255) NOT NULL,
    added_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (slice_id, group_id),
    CONSTRAINT slice_group_members_role_check CHECK ((role IN ('reader', 'contributor', 'writer', 'admin')))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_included_paths (
    slice_id VARCHAR(96) NOT NULL,
    prefix VARCHAR(500) NOT NULL,
    PRIMARY KEY (slice_id, prefix)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_members (
    slice_id VARCHAR(96) NOT NULL,
    subject_id VARCHAR(96) NOT NULL,
    role VARCHAR(255) NOT NULL,
    added_by VARCHAR(255) NOT NULL DEFAULT '',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (slice_id, subject_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_tags (
    slice_id VARCHAR(96) NOT NULL,
    name VARCHAR(255) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    definition_version BIGINT NOT NULL,
    message LONGTEXT,
    created_by VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (slice_id, name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slices (
    id VARCHAR(96) NOT NULL,
    account_id VARCHAR(96) NOT NULL,
    slug VARCHAR(255) NOT NULL,
    version BIGINT NOT NULL,
    definition_hash VARCHAR(255) NOT NULL,
    visibility VARCHAR(255) NOT NULL,
    included_paths JSON NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    required_approvals INT NOT NULL DEFAULT 0,
    required_checks JSON,
    ci_daemon_id VARCHAR(255),
    archived_at DATETIME(6),
    deleted_at DATETIME(6),
    description LONGTEXT,
    merge_on_submit TINYINT(1) NOT NULL DEFAULT 0,
    required_human_approvals INT NOT NULL DEFAULT 0,
    approvers_group VARCHAR(255) NOT NULL DEFAULT '',
    next_changeset_number BIGINT NOT NULL DEFAULT 1,
    PRIMARY KEY (id),
    CONSTRAINT slices_account_id_slug_key UNIQUE (account_id, slug)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS subject_emails (
    subject_id VARCHAR(96) NOT NULL,
    email VARCHAR(255) NOT NULL,
    source VARCHAR(255) NOT NULL,
    verified_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (subject_id, email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS subjects (
    id VARCHAR(96) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    external_provider VARCHAR(255),
    external_subject VARCHAR(255),
    display_name VARCHAR(255) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    controller_subject_id VARCHAR(96),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS webhook_events (
    id VARCHAR(255) NOT NULL,
    kind VARCHAR(255) NOT NULL,
    slice_id VARCHAR(255) NOT NULL DEFAULT '',
    actor_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    changeset_id VARCHAR(255) NOT NULL DEFAULT '',
    patchset_id VARCHAR(255) NOT NULL DEFAULT '',
    commit_id VARCHAR(80) NOT NULL DEFAULT '',
    target_ref VARCHAR(128) NOT NULL DEFAULT '',
    tag_name VARCHAR(255) NOT NULL DEFAULT '',
    check_run_id VARCHAR(255) NOT NULL DEFAULT '',
    changed_paths JSON,
    data LONGTEXT,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    lease_until DATETIME(6),
    fanned_out_at DATETIME(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS worker_leases (
    name VARCHAR(255) NOT NULL,
    owner VARCHAR(255) NOT NULL,
    lease_until DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Secondary and partial-unique-equivalent indexes
CREATE INDEX account_ci_daemons_daemon ON account_ci_daemons (daemon_id);
CREATE UNIQUE INDEX agent_conversation_events_client_seq_idx ON agent_conversation_events (conversation_id, client_seq_unique);
CREATE INDEX agent_conversation_events_conv_idx ON agent_conversation_events (conversation_id, seq);
CREATE INDEX agent_conversation_events_item_idx ON agent_conversation_events (conversation_id, item_id);
CREATE INDEX agent_conversations_daemon_idx ON agent_conversations (daemon_id);
CREATE INDEX agent_conversations_slice_idx ON agent_conversations (slice_id);
CREATE INDEX agent_daemons_subject_idx ON agent_daemons (subject_id);
CREATE UNIQUE INDEX agent_registrations_token_idx ON agent_registrations (registration_token_hash);
CREATE INDEX agent_registrations_unclaimed_email_idx ON agent_registrations (owner_email);
CREATE INDEX api_keys_subject_idx ON api_keys (subject_id);
CREATE INDEX automation_artifacts_expires ON automation_artifacts (expires_at);
CREATE INDEX automation_artifacts_folder_lookup ON automation_artifacts (account_id, folder, name, created_at DESC);
CREATE UNIQUE INDEX automation_artifacts_root_name ON automation_artifacts (root_run_id, name);
CREATE INDEX automation_caches_expires ON automation_caches (expires_at);
CREATE INDEX automation_caches_lookup ON automation_caches (account_id, folder, updated_at DESC);
CREATE INDEX automation_runs_active ON automation_runs (account_id, status);
CREATE INDEX automation_runs_automation ON automation_runs (account_id, automation_id, created_at DESC);
CREATE UNIQUE INDEX automation_runs_automation_event ON automation_runs (account_id, automation_id, event_id);
CREATE INDEX automation_runs_changeset ON automation_runs (changeset_id);
CREATE INDEX automation_runs_due ON automation_runs (next_attempt_at);
CREATE INDEX automation_runs_open_group_idx ON automation_runs (account_id, concurrency_group, created_at);
CREATE INDEX automation_runs_parent_idx ON automation_runs (parent_run_id, step_index);
CREATE INDEX automation_runs_runs_on_queued_idx ON automation_runs (account_id, created_at);
CREATE INDEX blob_slices_slice_id ON blob_slices (slice_id);
CREATE INDEX changesets_slice_landed ON changesets (authoring_slice_id, updated_at);
CREATE INDEX check_runs_changeset_idx ON check_runs (changeset_id);
CREATE INDEX check_runs_claims ON check_runs (claimed_by);
CREATE INDEX check_runs_daemon_status_idx ON check_runs (daemon_id, status);
CREATE INDEX check_runs_leases ON check_runs (lease_expires_at);
CREATE INDEX check_runs_patchset_check_idx ON check_runs (patchset_id, check_name);
CREATE INDEX daemon_slice_exposures_slice_idx ON daemon_slice_exposures (slice_id);
CREATE INDEX git_mirror_changeset_refs_changeset_idx ON git_mirror_changeset_refs (changeset_id);
CREATE INDEX git_mirror_changeset_refs_due ON git_mirror_changeset_refs (next_attempt_at, lease_until);
CREATE INDEX idx_account_group_members_subject ON account_group_members (subject_id);
CREATE INDEX idx_account_groups_account ON account_groups (account_id);
CREATE INDEX idx_account_invitations_subject ON account_invitations (subject_id);
CREATE INDEX idx_account_memberships_subject_account ON account_memberships (subject_id, account_id);
CREATE INDEX idx_accounts_created_by ON accounts (created_by_subject_id);
CREATE INDEX idx_agent_invites_creator_created ON agent_invites (created_by_subject_id, created_at DESC);
CREATE INDEX idx_agent_registrations_account_id ON agent_registrations (account_id);
CREATE INDEX idx_api_keys_parent_key_id ON api_keys (parent_key_id);
CREATE INDEX idx_approvals_current_patchset ON approvals (changeset_id, patchset_id);
CREATE INDEX idx_blobs_git_blob_id ON blobs (git_blob_id);
CREATE INDEX idx_changeset_collaborators_subject ON changeset_collaborators (subject_id);
CREATE INDEX idx_changeset_stack_entries_order ON changeset_stack_entries (stack_id, display_order);
CREATE INDEX idx_changeset_stack_entries_parent ON changeset_stack_entries (parent_changeset_id);
CREATE INDEX idx_changeset_stack_entries_parent_patchset ON changeset_stack_entries (parent_patchset_id);
CREATE UNIQUE INDEX idx_changeset_stack_root_sibling_order ON changeset_stack_entries (stack_id, root_sibling_order);
CREATE UNIQUE INDEX idx_changesets_authoring_slice_number ON changesets (authoring_slice_id, number);
CREATE INDEX idx_changesets_commit_id ON changesets (commit_id);
CREATE INDEX idx_changesets_commit_id_prefix ON changesets (commit_id);
CREATE INDEX idx_changesets_slice_updated ON changesets (authoring_account, authoring_slice, updated_at DESC, id DESC);
CREATE INDEX idx_changesets_target_status ON changesets (target_ref, status);
CREATE INDEX idx_check_results_current_patchset ON check_results (changeset_id, patchset_id);
CREATE INDEX idx_commit_changed_paths_path_time ON commit_changed_paths (path, committed_at DESC, commit_id);
CREATE INDEX idx_commit_changed_paths_ref_path_pattern ON commit_changed_paths (target_ref, path, committed_at DESC);
CREATE INDEX idx_commit_changed_paths_ref_path_time ON commit_changed_paths (target_ref, path, committed_at DESC, commit_id);
CREATE INDEX idx_commit_entity_changes_ref_entity_time ON commit_entity_changes (target_ref, account_id, entity_id, committed_at DESC, commit_id);
CREATE INDEX idx_commit_entity_changes_ref_path_time ON commit_entity_changes (target_ref, path, committed_at DESC, commit_id);
CREATE INDEX idx_commits_id_prefix ON commits (id);
CREATE INDEX idx_commits_root_tree_id ON commits (root_tree_id);
CREATE INDEX idx_current_path_entities_ref_entity ON current_path_entities (target_ref, account_id, entity_id);
CREATE INDEX idx_current_path_entities_ref_path_pattern ON current_path_entities (target_ref, path);
CREATE INDEX idx_current_path_entities_ref_prefix ON current_path_entities (target_ref, path);
CREATE INDEX idx_current_path_entities_triggers_yaml ON current_path_entities (target_ref, path);
CREATE INDEX idx_feedback_created ON feedback (created_at DESC, id DESC);
CREATE INDEX idx_feedback_status_created ON feedback (status, created_at DESC, id DESC);
CREATE INDEX idx_feedback_subject_created ON feedback (subject_id, created_at DESC, id DESC);
CREATE INDEX idx_git_import_commits_native ON git_import_commits (native_commit_id);
CREATE INDEX idx_git_import_commits_position ON git_import_commits (import_id, position);
CREATE INDEX idx_outbox_target_ref_pending ON outbox (target_ref, id);
CREATE INDEX idx_outbox_unprocessed ON outbox (id);
CREATE INDEX idx_packed_objects_pack_key ON packed_objects (pack_key);
CREATE INDEX idx_patchsets_base_tree_id ON patchsets (base_tree_id);
CREATE INDEX idx_patchsets_changeset_number ON patchsets (changeset_id, number DESC);
CREATE INDEX idx_patchsets_result_tree_id ON patchsets (result_tree_id);
CREATE INDEX idx_path_heads_content_hash ON path_heads (content_hash, path);
CREATE INDEX idx_path_heads_path_pattern ON path_heads (path);
CREATE INDEX idx_pending_publish_pending_sequence ON pending_publish (sequence);
CREATE INDEX idx_pending_publish_status_sequence ON pending_publish (status, sequence);
CREATE INDEX idx_rate_limit_buckets_expires_at ON rate_limit_buckets (expires_at);
CREATE INDEX idx_secrets_account ON secrets (account_id, name);
CREATE INDEX idx_sessions_subject_id ON sessions (subject_id);
CREATE INDEX idx_sessions_token_hash ON sessions (token_hash);
CREATE INDEX idx_slice_aliases_slice ON slice_aliases (slice_id);
CREATE INDEX idx_slice_definition_versions_newest ON slice_definition_versions (slice_id, version DESC);
CREATE INDEX idx_slice_group_members_group ON slice_group_members (group_id);
CREATE INDEX idx_slice_included_paths_prefix ON slice_included_paths (prefix);
CREATE INDEX idx_slice_members_subject ON slice_members (subject_id);
CREATE INDEX idx_subjects_controller_subject_id ON subjects (controller_subject_id);
CREATE INDEX idx_webhook_events_pending ON webhook_events (created_at);
CREATE INDEX patchsets_conversation_idx ON patchsets (authoring_conversation_id);
CREATE INDEX path_intents_changeset_idx ON path_intents (changeset_id);
CREATE INDEX path_intents_slice_expires_idx ON path_intents (slice_id, expires_at);
CREATE UNIQUE INDEX secret_paths_path_name ON secret_paths (path, name);
CREATE UNIQUE INDEX secret_slices_slice_name ON secret_slices (slice_id, name);
CREATE UNIQUE INDEX secrets_account_all_slices_name ON secrets (account_id, all_slices_name);
CREATE INDEX slice_ci_daemons_daemon ON slice_ci_daemons (daemon_id);
CREATE INDEX slice_git_mirrors_due ON slice_git_mirrors (next_attempt_at);
CREATE INDEX subject_emails_email_idx ON subject_emails (email);

-- Foreign key constraints
ALTER TABLE account_ci_daemons ADD CONSTRAINT account_ci_daemons_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id) ON DELETE CASCADE;
ALTER TABLE account_group_members ADD CONSTRAINT account_group_members_added_by_subject_id_fkey FOREIGN KEY (added_by_subject_id) REFERENCES subjects (id);
ALTER TABLE account_group_members ADD CONSTRAINT account_group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES account_groups (id) ON DELETE CASCADE;
ALTER TABLE account_group_members ADD CONSTRAINT account_group_members_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id) ON DELETE CASCADE;
ALTER TABLE account_groups ADD CONSTRAINT account_groups_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id) ON DELETE CASCADE;
ALTER TABLE account_groups ADD CONSTRAINT account_groups_created_by_subject_id_fkey FOREIGN KEY (created_by_subject_id) REFERENCES subjects (id);
ALTER TABLE account_invitations ADD CONSTRAINT account_invitations_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE account_invitations ADD CONSTRAINT account_invitations_invited_by_subject_id_fkey FOREIGN KEY (invited_by_subject_id) REFERENCES subjects (id);
ALTER TABLE account_invitations ADD CONSTRAINT account_invitations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE account_memberships ADD CONSTRAINT account_memberships_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE account_memberships ADD CONSTRAINT account_memberships_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE agent_conversation_events ADD CONSTRAINT agent_conversation_events_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES agent_conversations (id);
ALTER TABLE agent_conversations ADD CONSTRAINT agent_conversations_daemon_id_fkey FOREIGN KEY (daemon_id) REFERENCES agent_daemons (id);
ALTER TABLE agent_conversations ADD CONSTRAINT agent_conversations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE agent_daemons ADD CONSTRAINT agent_daemons_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE agent_invites ADD CONSTRAINT agent_invites_created_by_subject_id_fkey FOREIGN KEY (created_by_subject_id) REFERENCES subjects (id) ON DELETE CASCADE;
ALTER TABLE agent_registrations ADD CONSTRAINT agent_registrations_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE agent_registrations ADD CONSTRAINT agent_registrations_claimed_by_subject_id_fkey FOREIGN KEY (claimed_by_subject_id) REFERENCES subjects (id);
ALTER TABLE agent_registrations ADD CONSTRAINT agent_registrations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE api_keys ADD CONSTRAINT api_keys_parent_key_id_fkey FOREIGN KEY (parent_key_id) REFERENCES api_keys (id) ON DELETE CASCADE;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE approvals ADD CONSTRAINT approvals_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id);
ALTER TABLE approvals ADD CONSTRAINT approvals_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets (id);
ALTER TABLE approvals ADD CONSTRAINT approvals_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE automation_artifacts ADD CONSTRAINT automation_artifacts_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE automation_caches ADD CONSTRAINT automation_caches_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE changeset_collaborators ADD CONSTRAINT changeset_collaborators_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE;
ALTER TABLE changeset_collaborators ADD CONSTRAINT changeset_collaborators_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id) ON DELETE CASCADE;
ALTER TABLE changeset_stack_entries ADD CONSTRAINT changeset_stack_entries_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id);
ALTER TABLE changeset_stack_entries ADD CONSTRAINT changeset_stack_entries_parent_changeset_id_fkey FOREIGN KEY (parent_changeset_id) REFERENCES changesets (id);
ALTER TABLE changeset_stack_entries ADD CONSTRAINT changeset_stack_entries_parent_patchset_id_fkey FOREIGN KEY (parent_patchset_id) REFERENCES patchsets (id);
ALTER TABLE changeset_stack_entries ADD CONSTRAINT changeset_stack_entries_stack_id_fkey FOREIGN KEY (stack_id) REFERENCES changeset_stacks (id);
ALTER TABLE changeset_stacks ADD CONSTRAINT changeset_stacks_active_entry_changeset_id_fkey FOREIGN KEY (active_entry_changeset_id) REFERENCES changesets (id);
ALTER TABLE changeset_stacks ADD CONSTRAINT changeset_stacks_authoring_slice_id_fkey FOREIGN KEY (authoring_slice_id) REFERENCES slices (id);
ALTER TABLE changeset_stacks ADD CONSTRAINT changeset_stacks_created_by_fkey FOREIGN KEY (created_by) REFERENCES subjects (id);
ALTER TABLE changeset_stacks ADD CONSTRAINT changeset_stacks_root_entry_changeset_id_fkey FOREIGN KEY (root_entry_changeset_id) REFERENCES changesets (id);
ALTER TABLE changeset_stacks ADD CONSTRAINT changeset_stacks_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE changesets ADD CONSTRAINT changesets_author_subject_id_fkey FOREIGN KEY (author_subject_id) REFERENCES subjects (id);
ALTER TABLE changesets ADD CONSTRAINT changesets_original_author_subject_id_fkey FOREIGN KEY (original_author_subject_id) REFERENCES subjects (id);
ALTER TABLE changesets ADD CONSTRAINT changesets_parent_changeset_id_fkey FOREIGN KEY (parent_changeset_id) REFERENCES changesets (id);
ALTER TABLE changesets ADD CONSTRAINT changesets_parent_patchset_id_fkey FOREIGN KEY (parent_patchset_id) REFERENCES patchsets (id);
ALTER TABLE changesets ADD CONSTRAINT changesets_stack_id_fkey FOREIGN KEY (stack_id) REFERENCES changeset_stacks (id);
ALTER TABLE check_results ADD CONSTRAINT check_results_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id);
ALTER TABLE check_results ADD CONSTRAINT check_results_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets (id);
ALTER TABLE check_results ADD CONSTRAINT check_results_reported_by_fkey FOREIGN KEY (reported_by) REFERENCES subjects (id);
ALTER TABLE check_run_logs ADD CONSTRAINT check_run_logs_run_id_fkey FOREIGN KEY (run_id) REFERENCES check_runs (id);
ALTER TABLE check_runs ADD CONSTRAINT check_runs_superseded_by_run_id_fkey FOREIGN KEY (superseded_by_run_id) REFERENCES check_runs (id);
ALTER TABLE cli_login_sessions ADD CONSTRAINT cli_login_sessions_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE commit_changed_paths ADD CONSTRAINT commit_changed_paths_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits (id);
ALTER TABLE commit_changed_paths ADD CONSTRAINT commit_changed_paths_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE commit_entity_changes ADD CONSTRAINT commit_entity_changes_account_id_entity_id_fkey FOREIGN KEY (account_id, entity_id) REFERENCES fs_entities (account_id, entity_id);
ALTER TABLE commit_entity_changes ADD CONSTRAINT commit_entity_changes_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits (id);
ALTER TABLE commit_entity_changes ADD CONSTRAINT commit_entity_changes_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE current_path_entities ADD CONSTRAINT current_path_entities_account_id_entity_id_fkey FOREIGN KEY (account_id, entity_id) REFERENCES fs_entities (account_id, entity_id);
ALTER TABLE current_path_entities ADD CONSTRAINT current_path_entities_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE daemon_slice_exposures ADD CONSTRAINT daemon_slice_exposures_daemon_id_fkey FOREIGN KEY (daemon_id) REFERENCES agent_daemons (id) ON DELETE CASCADE;
ALTER TABLE daemon_slice_exposures ADD CONSTRAINT daemon_slice_exposures_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE fs_entities ADD CONSTRAINT fs_entities_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE fs_entities ADD CONSTRAINT fs_entities_created_commit_id_fkey FOREIGN KEY (created_commit_id) REFERENCES commits (id);
ALTER TABLE fs_entities ADD CONSTRAINT fs_entities_deleted_commit_id_fkey FOREIGN KEY (deleted_commit_id) REFERENCES commits (id);
ALTER TABLE git_import_commits ADD CONSTRAINT git_import_commits_import_id_fkey FOREIGN KEY (import_id) REFERENCES git_imports (id);
ALTER TABLE git_imports ADD CONSTRAINT git_imports_authoring_slice_id_fkey FOREIGN KEY (authoring_slice_id) REFERENCES slices (id);
ALTER TABLE git_imports ADD CONSTRAINT git_imports_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE git_imports ADD CONSTRAINT git_imports_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE git_mirror_changeset_refs ADD CONSTRAINT git_mirror_changeset_refs_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slice_git_mirrors (slice_id) ON DELETE CASCADE;
ALTER TABLE patchset_secret_allowances ADD CONSTRAINT patchset_secret_allowances_allowed_by_subject_id_fkey FOREIGN KEY (allowed_by_subject_id) REFERENCES subjects (id);
ALTER TABLE patchset_secret_allowances ADD CONSTRAINT patchset_secret_allowances_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE;
ALTER TABLE patchsets ADD CONSTRAINT patchsets_author_subject_id_fkey FOREIGN KEY (author_subject_id) REFERENCES subjects (id);
ALTER TABLE patchsets ADD CONSTRAINT patchsets_base_patchset_id_fkey FOREIGN KEY (base_patchset_id) REFERENCES patchsets (id);
ALTER TABLE patchsets ADD CONSTRAINT patchsets_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id);
ALTER TABLE patchsets ADD CONSTRAINT patchsets_stack_parent_patchset_id_fkey FOREIGN KEY (stack_parent_patchset_id) REFERENCES patchsets (id);
ALTER TABLE path_heads ADD CONSTRAINT path_heads_accepted_changeset_id_fkey FOREIGN KEY (accepted_changeset_id) REFERENCES changesets (id);
ALTER TABLE path_intents ADD CONSTRAINT path_intents_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE SET NULL;
ALTER TABLE path_intents ADD CONSTRAINT path_intents_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE path_intents ADD CONSTRAINT path_intents_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id) ON DELETE CASCADE;
ALTER TABLE pending_publish ADD CONSTRAINT pending_publish_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets (id);
ALTER TABLE pending_publish ADD CONSTRAINT pending_publish_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets (id);
ALTER TABLE ref_materialized_heads ADD CONSTRAINT ref_materialized_heads_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs (name);
ALTER TABLE secret_paths ADD CONSTRAINT secret_paths_secret_id_fkey FOREIGN KEY (secret_id) REFERENCES secrets (id) ON DELETE CASCADE;
ALTER TABLE secret_slices ADD CONSTRAINT secret_slices_secret_id_fkey FOREIGN KEY (secret_id) REFERENCES secrets (id) ON DELETE CASCADE;
ALTER TABLE secret_slices ADD CONSTRAINT secret_slices_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE secrets ADD CONSTRAINT secrets_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE sessions ADD CONSTRAINT sessions_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE slice_aliases ADD CONSTRAINT slice_aliases_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE slice_aliases ADD CONSTRAINT slice_aliases_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id);
ALTER TABLE slice_ci_daemons ADD CONSTRAINT slice_ci_daemons_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_definition_versions ADD CONSTRAINT slice_definition_versions_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_git_mirrors ADD CONSTRAINT slice_git_mirrors_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_group_members ADD CONSTRAINT slice_group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES account_groups (id) ON DELETE CASCADE;
ALTER TABLE slice_group_members ADD CONSTRAINT slice_group_members_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_included_paths ADD CONSTRAINT slice_included_paths_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_members ADD CONSTRAINT slice_members_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id) ON DELETE CASCADE;
ALTER TABLE slice_members ADD CONSTRAINT slice_members_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id) ON DELETE CASCADE;
ALTER TABLE slice_tags ADD CONSTRAINT slice_tags_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits (id);
ALTER TABLE slice_tags ADD CONSTRAINT slice_tags_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices (id);
ALTER TABLE slices ADD CONSTRAINT slices_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
ALTER TABLE subject_emails ADD CONSTRAINT subject_emails_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects (id);
ALTER TABLE subjects ADD CONSTRAINT subjects_controller_subject_id_fkey FOREIGN KEY (controller_subject_id) REFERENCES subjects (id);
ALTER TABLE automation_run_logs ADD CONSTRAINT trigger_run_logs_run_id_fkey FOREIGN KEY (run_id) REFERENCES automation_runs (id) ON DELETE CASCADE;
ALTER TABLE automation_runs ADD CONSTRAINT trigger_runs_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id);
