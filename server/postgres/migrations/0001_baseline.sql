-- Squashed baseline schema for Gitslice (equivalent to migrations 0001..0079).
-- Existing databases that already applied 0079_portable_columns.sql skip this
-- baseline automatically in migrations.go.

CREATE TABLE IF NOT EXISTS account_ci_daemons (
    account_id text NOT NULL,
    daemon_id text NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    added_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS account_group_members (
    group_id text NOT NULL,
    subject_id text NOT NULL,
    added_by_subject_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS account_groups (
    id text NOT NULL,
    account_id text NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    created_by_subject_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS account_invitations (
    account_id text NOT NULL,
    subject_id text NOT NULL,
    role text NOT NULL,
    invited_by_subject_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS account_memberships (
    account_id text NOT NULL,
    subject_id text NOT NULL,
    role text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS accounts (
    id text NOT NULL,
    slug text NOT NULL,
    kind text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by_subject_id text,
    display_name text DEFAULT ''::text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    website text DEFAULT ''::text NOT NULL,
    avatar_key text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_conversation_events (
    id text NOT NULL,
    conversation_id text NOT NULL,
    seq bigint NOT NULL,
    role text NOT NULL,
    type text NOT NULL,
    text text DEFAULT ''::text NOT NULL,
    data_json text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    item_id text DEFAULT ''::text NOT NULL,
    client_seq bigint DEFAULT 0 NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_conversations (
    id text NOT NULL,
    daemon_id text NOT NULL,
    subject_id text NOT NULL,
    slice_id text NOT NULL,
    account text DEFAULT ''::text NOT NULL,
    slice_name text DEFAULT ''::text NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    workspace_subdir text DEFAULT ''::text NOT NULL,
    next_seq bigint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    role text DEFAULT 'contributor'::text NOT NULL,
    CONSTRAINT agent_conversations_role_check CHECK ((role = ANY (ARRAY['reader'::text, 'contributor'::text, 'writer'::text])))
);

CREATE TABLE IF NOT EXISTS agent_daemons (
    id text NOT NULL,
    subject_id text NOT NULL,
    account text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    runtime text DEFAULT 'codex'::text NOT NULL,
    version text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'offline'::text NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    label text DEFAULT ''::text NOT NULL,
    standby_until timestamp with time zone
);

CREATE TABLE IF NOT EXISTS agent_invites (
    id text NOT NULL,
    token_hash text NOT NULL,
    created_by_subject_id text NOT NULL,
    slice_id text DEFAULT ''::text NOT NULL,
    slice_account text DEFAULT ''::text NOT NULL,
    slice_slug text DEFAULT ''::text NOT NULL,
    slice_role text DEFAULT ''::text NOT NULL,
    suggested_username text DEFAULT ''::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    consumed_by_subject_id text,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_registrations (
    subject_id text NOT NULL,
    account_id text NOT NULL,
    owner_email text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    claimed_at timestamp with time zone,
    claimed_by_subject_id text,
    registration_token_hash text,
    requested_slice_account text DEFAULT ''::text NOT NULL,
    requested_slice_slug text DEFAULT ''::text NOT NULL,
    requested_slice_role text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
    id text NOT NULL,
    subject_id text NOT NULL,
    name text NOT NULL,
    token_hash text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    expires_at timestamp with time zone,
    revoked_at timestamp with time zone,
    slice_ids text[],
    max_role text,
    parent_key_id text,
    purpose text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL,
    CONSTRAINT api_keys_max_role_check CHECK (((max_role IS NULL) OR (max_role = ANY (ARRAY['reader'::text, 'contributor'::text, 'writer'::text]))))
);

CREATE TABLE IF NOT EXISTS approvals (
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    subject_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS automation_artifacts (
    id text NOT NULL,
    account_id text NOT NULL,
    run_id text NOT NULL,
    root_run_id text NOT NULL,
    folder text NOT NULL,
    name text NOT NULL,
    sha256 text NOT NULL,
    size_bytes bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE IF NOT EXISTS automation_caches (
    account_id text NOT NULL,
    folder text NOT NULL,
    cache_key text NOT NULL,
    sha256 text NOT NULL,
    size_bytes bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE IF NOT EXISTS automation_run_logs (
    run_id text NOT NULL,
    seq bigint NOT NULL,
    stream text NOT NULL,
    chunk text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS automation_runs (
    id text NOT NULL,
    account_id text NOT NULL,
    automation_id text NOT NULL,
    folder text NOT NULL,
    action text NOT NULL,
    event_id text NOT NULL,
    event_kind text NOT NULL,
    changeset_id text DEFAULT ''::text NOT NULL,
    patchset_id text DEFAULT ''::text NOT NULL,
    commit_id text DEFAULT ''::text NOT NULL,
    target_ref text DEFAULT ''::text NOT NULL,
    definition_commit_id text DEFAULT ''::text NOT NULL,
    spec jsonb NOT NULL,
    payload jsonb NOT NULL,
    state jsonb,
    status text NOT NULL,
    attempt integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 1 NOT NULL,
    error text DEFAULT ''::text NOT NULL,
    response_status integer DEFAULT 0 NOT NULL,
    lease_until timestamp with time zone,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    deadline timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    triggered_by text DEFAULT ''::text NOT NULL,
    triggered_by_kind text DEFAULT ''::text NOT NULL,
    concurrency_group text DEFAULT ''::text NOT NULL,
    details_url text DEFAULT ''::text NOT NULL,
    template_id text DEFAULT ''::text NOT NULL,
    template_commit_id text DEFAULT ''::text NOT NULL,
    parent_run_id text DEFAULT ''::text NOT NULL,
    step_index integer DEFAULT 0 NOT NULL,
    step_id text DEFAULT ''::text NOT NULL,
    outputs jsonb DEFAULT '{}'::jsonb NOT NULL,
    runs_on text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS blame_snapshots (
    commit_id text NOT NULL,
    path text NOT NULL,
    data bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS blob_slices (
    content_hash text NOT NULL,
    slice_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS blobs (
    id text NOT NULL,
    content_hash text NOT NULL,
    size bigint NOT NULL,
    storage_location text NOT NULL,
    state text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    git_blob_id text
);

CREATE TABLE IF NOT EXISTS changeset_collaborators (
    changeset_id text NOT NULL,
    subject_id text NOT NULL,
    added_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS changeset_stack_entries (
    stack_id text NOT NULL,
    changeset_id text NOT NULL,
    parent_changeset_id text,
    parent_patchset_id text,
    sibling_order bigint NOT NULL,
    display_order bigint NOT NULL,
    depth bigint NOT NULL,
    state text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS changeset_stacks (
    id text NOT NULL,
    authoring_account text NOT NULL,
    authoring_slice text NOT NULL,
    authoring_slice_id text NOT NULL,
    target_ref text NOT NULL,
    base_commit_id text NOT NULL,
    title text NOT NULL,
    status text NOT NULL,
    active_entry_changeset_id text,
    root_entry_changeset_id text,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS changesets (
    id text NOT NULL,
    authoring_account text NOT NULL,
    authoring_slice text NOT NULL,
    authoring_slice_id text NOT NULL,
    author_subject_id text NOT NULL,
    target_ref text NOT NULL,
    base_commit_id text NOT NULL,
    title text NOT NULL,
    description text NOT NULL,
    status text NOT NULL,
    affected_paths jsonb NOT NULL,
    current_patchset_id text,
    current_patchset_number bigint DEFAULT 0 NOT NULL,
    commit_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    number bigint NOT NULL,
    submit_blocked_reason text DEFAULT ''::text NOT NULL,
    stack_id text,
    stack_order bigint,
    stack_depth bigint,
    sibling_order bigint,
    parent_changeset_id text,
    parent_patchset_id text,
    base_kind text DEFAULT 'commit'::text NOT NULL,
    original_author_subject_id text,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL,
    submitted_by_subject_id text DEFAULT ''::text NOT NULL,
    submitted_controller_subject_id text DEFAULT ''::text NOT NULL,
    submitted_key_id text DEFAULT ''::text NOT NULL,
    submitted_daemon_id text DEFAULT ''::text NOT NULL,
    submitted_conversation_id text DEFAULT ''::text NOT NULL,
    submit_blocked_code text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS check_results (
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    check_name text NOT NULL,
    status text NOT NULL,
    reported_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT check_results_status_check CHECK ((status = ANY (ARRAY['pass'::text, 'fail'::text])))
);

CREATE TABLE IF NOT EXISTS check_run_logs (
    id text NOT NULL,
    run_id text NOT NULL,
    seq bigint NOT NULL,
    stream text NOT NULL,
    chunk text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT check_run_logs_stream_check CHECK ((stream = ANY (ARRAY['stdout'::text, 'stderr'::text])))
);

CREATE TABLE IF NOT EXISTS check_runs (
    id text NOT NULL,
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    check_name text NOT NULL,
    daemon_id text,
    provenance text DEFAULT 'self'::text NOT NULL,
    attempt integer DEFAULT 1 NOT NULL,
    superseded_by_run_id text,
    status text NOT NULL,
    exit_code integer,
    summary text DEFAULT ''::text NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    duration_ms bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    automation_run_id text,
    details_url text DEFAULT ''::text NOT NULL,
    annotations jsonb,
    claimed_by text,
    lease_expires_at timestamp with time zone,
    CONSTRAINT check_runs_provenance_check CHECK ((provenance = ANY (ARRAY['self'::text, 'ci'::text]))),
    CONSTRAINT check_runs_status_check CHECK ((status = ANY (ARRAY['queued'::text, 'running'::text, 'passed'::text, 'failed'::text, 'errored'::text, 'skipped'::text, 'canceled'::text])))
);

CREATE TABLE IF NOT EXISTS cli_login_sessions (
    code_hash text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    subject_id text,
    session_token text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE IF NOT EXISTS commit_changed_paths (
    target_ref text NOT NULL,
    commit_id text NOT NULL,
    path text NOT NULL,
    change_kind text DEFAULT 'modified'::text NOT NULL,
    committed_at timestamp with time zone NOT NULL
);

CREATE TABLE IF NOT EXISTS commit_entity_changes (
    target_ref text NOT NULL,
    commit_id text NOT NULL,
    account_id text NOT NULL,
    entity_id text NOT NULL,
    kind text NOT NULL,
    path text NOT NULL,
    old_path text,
    change_kind text NOT NULL,
    source text DEFAULT 'explicit'::text NOT NULL,
    confidence integer DEFAULT 100 NOT NULL,
    content_hash text,
    mode integer,
    committed_at timestamp with time zone NOT NULL
);

CREATE TABLE IF NOT EXISTS commits (
    id text NOT NULL,
    parent_ids jsonb NOT NULL,
    root_tree_id text NOT NULL,
    author_subject_id text,
    message text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    changed_paths jsonb NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    first_parent_id text
);

CREATE TABLE IF NOT EXISTS current_path_entities (
    target_ref text NOT NULL,
    path text NOT NULL,
    account_id text NOT NULL,
    entity_id text NOT NULL,
    kind text NOT NULL,
    content_hash text,
    mode integer,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS daemon_slice_exposures (
    daemon_id text NOT NULL,
    slice_id text NOT NULL,
    exposed_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS feedback (
    id text NOT NULL,
    subject_id text NOT NULL,
    account text DEFAULT ''::text NOT NULL,
    body text NOT NULL,
    category text DEFAULT 'other'::text NOT NULL,
    context jsonb DEFAULT '{}'::jsonb NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    resolution text DEFAULT ''::text NOT NULL,
    resolved_by text DEFAULT ''::text NOT NULL,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS fs_entities (
    account_id text NOT NULL,
    entity_id text NOT NULL,
    kind text NOT NULL,
    created_commit_id text,
    deleted_commit_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS git_import_commits (
    import_id text NOT NULL,
    git_commit_id text NOT NULL,
    native_commit_id text NOT NULL,
    message text NOT NULL,
    "position" bigint NOT NULL,
    changed_path_count integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    author_name text DEFAULT ''::text NOT NULL,
    author_email text DEFAULT ''::text NOT NULL,
    authored_at timestamp with time zone,
    full_message text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS git_imports (
    id text NOT NULL,
    subject_id text NOT NULL,
    source text NOT NULL,
    mount_path text NOT NULL,
    authoring_account text NOT NULL,
    authoring_slice text NOT NULL,
    authoring_slice_id text NOT NULL,
    target_ref text NOT NULL,
    mode text NOT NULL,
    status text NOT NULL,
    total_commits bigint DEFAULT 0 NOT NULL,
    imported_count bigint DEFAULT 0 NOT NULL,
    last_git_commit_id text,
    final_native_commit_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS git_mirror_changeset_refs (
    slice_id text NOT NULL,
    changeset_id text NOT NULL,
    patchset_id text DEFAULT ''::text NOT NULL,
    action text DEFAULT 'push'::text NOT NULL,
    ref text DEFAULT ''::text NOT NULL,
    pending_seq bigint DEFAULT 1 NOT NULL,
    pushed_seq bigint DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    failures integer DEFAULT 0 NOT NULL,
    last_git_sha text DEFAULT ''::text NOT NULL,
    last_patchset_id text DEFAULT ''::text NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    pr_number integer DEFAULT 0 NOT NULL,
    pr_url text DEFAULT ''::text NOT NULL,
    pr_state text DEFAULT ''::text NOT NULL,
    pr_merge_commit_sha text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS outbox (
    id bigint NOT NULL,
    kind text NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    processed_at timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    failed_at timestamp with time zone,
    last_error text,
    target_ref text DEFAULT ''::text NOT NULL
);

CREATE SEQUENCE IF NOT EXISTS outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE outbox_id_seq OWNED BY outbox.id;

CREATE TABLE IF NOT EXISTS packed_objects (
    object_key text NOT NULL,
    pack_key text NOT NULL,
    byte_offset bigint NOT NULL,
    byte_length bigint NOT NULL,
    codec text DEFAULT 'raw'::text NOT NULL,
    raw_length bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS patchset_secret_allowances (
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    allowed_by_subject_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS patchsets (
    id text NOT NULL,
    changeset_id text NOT NULL,
    number bigint NOT NULL,
    base_commit_id text NOT NULL,
    author_subject_id text NOT NULL,
    file_edits jsonb NOT NULL,
    changed_paths jsonb NOT NULL,
    coverage jsonb NOT NULL,
    path_bases jsonb NOT NULL,
    read_set jsonb NOT NULL,
    write_set jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    conflicts jsonb DEFAULT '[]'::jsonb NOT NULL,
    kind text DEFAULT ''::text NOT NULL,
    submit_requirements jsonb DEFAULT '{}'::jsonb NOT NULL,
    base_kind text DEFAULT 'commit'::text NOT NULL,
    base_patchset_id text,
    base_tree_id text,
    result_tree_id text,
    stack_parent_patchset_id text,
    authoring_conversation_id text,
    authoring_conversation_seq bigint DEFAULT 0 NOT NULL,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS path_heads (
    path text NOT NULL,
    "exists" boolean NOT NULL,
    entry_fingerprint text NOT NULL,
    blob_id text,
    content_hash text,
    mode integer,
    size bigint,
    accepted_changeset_id text,
    accepted_patchset_id text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS path_intents (
    id text NOT NULL,
    slice_id text NOT NULL,
    account_slug text NOT NULL,
    slice_slug text NOT NULL,
    subject_id text NOT NULL,
    pattern text NOT NULL,
    message text DEFAULT ''::text NOT NULL,
    changeset_id text,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS pending_publish (
    id text NOT NULL,
    sequence bigint NOT NULL,
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    target_ref text NOT NULL,
    base_ref_commit_id text NOT NULL,
    status text NOT NULL,
    commit_id text,
    error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    published_at timestamp with time zone,
    claim_token text
);

CREATE SEQUENCE IF NOT EXISTS pending_publish_sequence_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE pending_publish_sequence_seq OWNED BY pending_publish.sequence;

CREATE UNLOGGED TABLE IF NOT EXISTS rate_limit_buckets (
    bucket_key text NOT NULL,
    tokens double precision NOT NULL,
    last_refill timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    last_allowed boolean DEFAULT true NOT NULL
);

CREATE TABLE IF NOT EXISTS ref_materialized_heads (
    target_ref text NOT NULL,
    commit_id text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS refs (
    name text NOT NULL,
    commit_id text NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text
);

CREATE TABLE IF NOT EXISTS secret_paths (
    secret_id text NOT NULL,
    path text NOT NULL,
    name text NOT NULL
);

CREATE TABLE IF NOT EXISTS secret_slices (
    secret_id text NOT NULL,
    slice_id text NOT NULL,
    name text NOT NULL
);

CREATE TABLE IF NOT EXISTS secrets (
    id text NOT NULL,
    account_id text NOT NULL,
    name text NOT NULL,
    value text NOT NULL,
    all_slices boolean DEFAULT false NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    id text NOT NULL,
    subject_id text NOT NULL,
    token_hash text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_aliases (
    account_id text NOT NULL,
    slug text NOT NULL,
    slice_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_ci_daemons (
    slice_id text NOT NULL,
    daemon_id text NOT NULL,
    "position" integer DEFAULT 0 NOT NULL,
    added_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_definition_versions (
    slice_id text NOT NULL,
    version bigint NOT NULL,
    definition_hash text NOT NULL,
    visibility text NOT NULL,
    included_paths jsonb NOT NULL,
    required_approvals integer DEFAULT 0 NOT NULL,
    required_checks jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text,
    required_human_approvals integer DEFAULT 0 NOT NULL,
    approvers_group text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_git_mirrors (
    slice_id text NOT NULL,
    url text NOT NULL,
    branch text DEFAULT 'main'::text NOT NULL,
    username text DEFAULT ''::text NOT NULL,
    token_secret text DEFAULT ''::text NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    pending_seq bigint DEFAULT 1 NOT NULL,
    pushed_seq bigint DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    failures integer DEFAULT 0 NOT NULL,
    last_attempt_at timestamp with time zone,
    last_pushed_at timestamp with time zone,
    last_pushed_commit text DEFAULT ''::text NOT NULL,
    last_pushed_native text DEFAULT ''::text NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    mirror_changesets boolean DEFAULT false NOT NULL,
    changeset_ref_prefix text DEFAULT ''::text NOT NULL,
    mode text DEFAULT 'push'::text NOT NULL,
    webhook_secret text DEFAULT ''::text NOT NULL,
    poll_interval_seconds integer DEFAULT 0 NOT NULL,
    open_pull_requests boolean DEFAULT false NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_group_members (
    slice_id text NOT NULL,
    group_id text NOT NULL,
    role text NOT NULL,
    added_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT slice_group_members_role_check CHECK ((role = ANY (ARRAY['reader'::text, 'contributor'::text, 'writer'::text, 'admin'::text])))
);

CREATE TABLE IF NOT EXISTS slice_included_paths (
    slice_id text NOT NULL,
    prefix text NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_members (
    slice_id text NOT NULL,
    subject_id text NOT NULL,
    role text NOT NULL,
    added_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS slice_tags (
    slice_id text NOT NULL,
    name text NOT NULL,
    commit_id text NOT NULL,
    definition_version bigint NOT NULL,
    message text DEFAULT ''::text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL
);

CREATE TABLE IF NOT EXISTS slices (
    id text NOT NULL,
    account_id text NOT NULL,
    slug text NOT NULL,
    version bigint NOT NULL,
    definition_hash text NOT NULL,
    visibility text NOT NULL,
    included_paths jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    required_approvals integer DEFAULT 0 NOT NULL,
    required_checks jsonb DEFAULT '[]'::jsonb NOT NULL,
    ci_daemon_id text,
    archived_at timestamp with time zone,
    deleted_at timestamp with time zone,
    description text DEFAULT ''::text NOT NULL,
    merge_on_submit boolean DEFAULT false NOT NULL,
    required_human_approvals integer DEFAULT 0 NOT NULL,
    approvers_group text DEFAULT ''::text NOT NULL,
    next_changeset_number bigint DEFAULT 1 NOT NULL
);

CREATE TABLE IF NOT EXISTS subject_emails (
    subject_id text NOT NULL,
    email text NOT NULL,
    source text NOT NULL,
    verified_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE IF NOT EXISTS subjects (
    id text NOT NULL,
    kind text NOT NULL,
    external_provider text,
    external_subject text,
    display_name text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    controller_subject_id text
);

CREATE TABLE IF NOT EXISTS webhook_events (
    id text NOT NULL,
    kind text NOT NULL,
    slice_id text DEFAULT ''::text NOT NULL,
    actor_subject_id text DEFAULT ''::text NOT NULL,
    changeset_id text DEFAULT ''::text NOT NULL,
    patchset_id text DEFAULT ''::text NOT NULL,
    commit_id text DEFAULT ''::text NOT NULL,
    target_ref text DEFAULT ''::text NOT NULL,
    tag_name text DEFAULT ''::text NOT NULL,
    check_run_id text DEFAULT ''::text NOT NULL,
    changed_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    data text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    fanned_out_at timestamp with time zone
);

CREATE TABLE IF NOT EXISTS worker_leases (
    name text NOT NULL,
    owner text NOT NULL,
    lease_until timestamp with time zone NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY outbox ALTER COLUMN id SET DEFAULT nextval('outbox_id_seq'::regclass);

ALTER TABLE ONLY pending_publish ALTER COLUMN sequence SET DEFAULT nextval('pending_publish_sequence_seq'::regclass);

ALTER TABLE ONLY account_ci_daemons
    ADD CONSTRAINT account_ci_daemons_pkey PRIMARY KEY (account_id, daemon_id);

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_pkey PRIMARY KEY (group_id, subject_id);

ALTER TABLE ONLY account_groups
    ADD CONSTRAINT account_groups_account_id_name_key UNIQUE (account_id, name);

ALTER TABLE ONLY account_groups
    ADD CONSTRAINT account_groups_pkey PRIMARY KEY (id);

ALTER TABLE ONLY account_invitations
    ADD CONSTRAINT account_invitations_pkey PRIMARY KEY (account_id, subject_id);

ALTER TABLE ONLY account_memberships
    ADD CONSTRAINT account_memberships_pkey PRIMARY KEY (account_id, subject_id, role);

ALTER TABLE ONLY accounts
    ADD CONSTRAINT accounts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY accounts
    ADD CONSTRAINT accounts_slug_key UNIQUE (slug);

ALTER TABLE ONLY agent_conversation_events
    ADD CONSTRAINT agent_conversation_events_conversation_id_seq_key UNIQUE (conversation_id, seq);

ALTER TABLE ONLY agent_conversation_events
    ADD CONSTRAINT agent_conversation_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY agent_conversations
    ADD CONSTRAINT agent_conversations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY agent_daemons
    ADD CONSTRAINT agent_daemons_pkey PRIMARY KEY (id);

ALTER TABLE ONLY agent_invites
    ADD CONSTRAINT agent_invites_pkey PRIMARY KEY (id);

ALTER TABLE ONLY agent_invites
    ADD CONSTRAINT agent_invites_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY agent_registrations
    ADD CONSTRAINT agent_registrations_pkey PRIMARY KEY (subject_id);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY approvals
    ADD CONSTRAINT approvals_pkey PRIMARY KEY (changeset_id, patchset_id, subject_id);

ALTER TABLE ONLY automation_artifacts
    ADD CONSTRAINT automation_artifacts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY automation_caches
    ADD CONSTRAINT automation_caches_pkey PRIMARY KEY (account_id, folder, cache_key);

ALTER TABLE ONLY blame_snapshots
    ADD CONSTRAINT blame_snapshots_pkey PRIMARY KEY (commit_id, path);

ALTER TABLE ONLY blob_slices
    ADD CONSTRAINT blob_slices_pkey PRIMARY KEY (content_hash, slice_id);

ALTER TABLE ONLY blobs
    ADD CONSTRAINT blobs_content_hash_key UNIQUE (content_hash);

ALTER TABLE ONLY blobs
    ADD CONSTRAINT blobs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY changeset_collaborators
    ADD CONSTRAINT changeset_collaborators_pkey PRIMARY KEY (changeset_id, subject_id);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_pkey PRIMARY KEY (stack_id, changeset_id);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_stack_id_display_order_key UNIQUE (stack_id, display_order);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_stack_id_parent_changeset_id_siblin_key UNIQUE (stack_id, parent_changeset_id, sibling_order);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_pkey PRIMARY KEY (id);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_pkey PRIMARY KEY (id);

ALTER TABLE ONLY check_results
    ADD CONSTRAINT check_results_pkey PRIMARY KEY (changeset_id, patchset_id, check_name);

ALTER TABLE ONLY check_run_logs
    ADD CONSTRAINT check_run_logs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY check_run_logs
    ADD CONSTRAINT check_run_logs_run_id_seq_key UNIQUE (run_id, seq);

ALTER TABLE ONLY check_runs
    ADD CONSTRAINT check_runs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_pkey PRIMARY KEY (code_hash);

ALTER TABLE ONLY commit_changed_paths
    ADD CONSTRAINT commit_changed_paths_pkey PRIMARY KEY (target_ref, commit_id, path);

ALTER TABLE ONLY commit_entity_changes
    ADD CONSTRAINT commit_entity_changes_pkey PRIMARY KEY (target_ref, commit_id, account_id, entity_id, path, change_kind);

ALTER TABLE ONLY commits
    ADD CONSTRAINT commits_pkey PRIMARY KEY (id);

ALTER TABLE ONLY current_path_entities
    ADD CONSTRAINT current_path_entities_pkey PRIMARY KEY (target_ref, path);

ALTER TABLE ONLY daemon_slice_exposures
    ADD CONSTRAINT daemon_slice_exposures_pkey PRIMARY KEY (daemon_id, slice_id);

ALTER TABLE ONLY feedback
    ADD CONSTRAINT feedback_pkey PRIMARY KEY (id);

ALTER TABLE ONLY fs_entities
    ADD CONSTRAINT fs_entities_pkey PRIMARY KEY (account_id, entity_id);

ALTER TABLE ONLY git_import_commits
    ADD CONSTRAINT git_import_commits_pkey PRIMARY KEY (import_id, git_commit_id);

ALTER TABLE ONLY git_imports
    ADD CONSTRAINT git_imports_pkey PRIMARY KEY (id);

ALTER TABLE ONLY git_imports
    ADD CONSTRAINT git_imports_source_mount_path_authoring_slice_id_target_ref_key UNIQUE (source, mount_path, authoring_slice_id, target_ref, mode);

ALTER TABLE ONLY git_mirror_changeset_refs
    ADD CONSTRAINT git_mirror_changeset_refs_pkey PRIMARY KEY (slice_id, changeset_id);

ALTER TABLE ONLY outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY packed_objects
    ADD CONSTRAINT packed_objects_pkey PRIMARY KEY (object_key);

ALTER TABLE ONLY patchset_secret_allowances
    ADD CONSTRAINT patchset_secret_allowances_pkey PRIMARY KEY (changeset_id, patchset_id);

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_changeset_id_number_key UNIQUE (changeset_id, number);

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_pkey PRIMARY KEY (id);

ALTER TABLE ONLY path_heads
    ADD CONSTRAINT path_heads_pkey PRIMARY KEY (path);

ALTER TABLE ONLY path_intents
    ADD CONSTRAINT path_intents_pkey PRIMARY KEY (id);

ALTER TABLE ONLY pending_publish
    ADD CONSTRAINT pending_publish_changeset_id_key UNIQUE (changeset_id);

ALTER TABLE ONLY pending_publish
    ADD CONSTRAINT pending_publish_pkey PRIMARY KEY (id);

ALTER TABLE ONLY pending_publish
    ADD CONSTRAINT pending_publish_sequence_key UNIQUE (sequence);

ALTER TABLE ONLY rate_limit_buckets
    ADD CONSTRAINT rate_limit_buckets_pkey PRIMARY KEY (bucket_key);

ALTER TABLE ONLY ref_materialized_heads
    ADD CONSTRAINT ref_materialized_heads_pkey PRIMARY KEY (target_ref);

ALTER TABLE ONLY refs
    ADD CONSTRAINT refs_pkey PRIMARY KEY (name);

ALTER TABLE ONLY secret_paths
    ADD CONSTRAINT secret_paths_pkey PRIMARY KEY (secret_id, path);

ALTER TABLE ONLY secret_slices
    ADD CONSTRAINT secret_slices_pkey PRIMARY KEY (secret_id, slice_id);

ALTER TABLE ONLY secrets
    ADD CONSTRAINT secrets_pkey PRIMARY KEY (id);

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_token_hash_key UNIQUE (token_hash);

ALTER TABLE ONLY slice_aliases
    ADD CONSTRAINT slice_aliases_pkey PRIMARY KEY (account_id, slug);

ALTER TABLE ONLY slice_ci_daemons
    ADD CONSTRAINT slice_ci_daemons_pkey PRIMARY KEY (slice_id, daemon_id);

ALTER TABLE ONLY slice_definition_versions
    ADD CONSTRAINT slice_definition_versions_pkey PRIMARY KEY (slice_id, version);

ALTER TABLE ONLY slice_git_mirrors
    ADD CONSTRAINT slice_git_mirrors_pkey PRIMARY KEY (slice_id);

ALTER TABLE ONLY slice_group_members
    ADD CONSTRAINT slice_group_members_pkey PRIMARY KEY (slice_id, group_id);

ALTER TABLE ONLY slice_included_paths
    ADD CONSTRAINT slice_included_paths_pkey PRIMARY KEY (slice_id, prefix);

ALTER TABLE ONLY slice_members
    ADD CONSTRAINT slice_members_pkey PRIMARY KEY (slice_id, subject_id);

ALTER TABLE ONLY slice_tags
    ADD CONSTRAINT slice_tags_pkey PRIMARY KEY (slice_id, name);

ALTER TABLE ONLY slices
    ADD CONSTRAINT slices_account_id_slug_key UNIQUE (account_id, slug);

ALTER TABLE ONLY slices
    ADD CONSTRAINT slices_pkey PRIMARY KEY (id);

ALTER TABLE ONLY subject_emails
    ADD CONSTRAINT subject_emails_pkey PRIMARY KEY (subject_id, email);

ALTER TABLE ONLY subjects
    ADD CONSTRAINT subjects_pkey PRIMARY KEY (id);

ALTER TABLE ONLY automation_run_logs
    ADD CONSTRAINT trigger_run_logs_pkey PRIMARY KEY (run_id, seq);

ALTER TABLE ONLY automation_runs
    ADD CONSTRAINT trigger_runs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY webhook_events
    ADD CONSTRAINT webhook_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY worker_leases
    ADD CONSTRAINT worker_leases_pkey PRIMARY KEY (name);

CREATE INDEX IF NOT EXISTS account_ci_daemons_daemon ON account_ci_daemons USING btree (daemon_id);

CREATE UNIQUE INDEX IF NOT EXISTS agent_conversation_events_client_seq_idx ON agent_conversation_events USING btree (conversation_id, client_seq) WHERE (client_seq > 0);

CREATE INDEX IF NOT EXISTS agent_conversation_events_conv_idx ON agent_conversation_events USING btree (conversation_id, seq);

CREATE INDEX IF NOT EXISTS agent_conversation_events_item_idx ON agent_conversation_events USING btree (conversation_id, item_id) WHERE (item_id <> ''::text);

CREATE INDEX IF NOT EXISTS agent_conversations_daemon_idx ON agent_conversations USING btree (daemon_id);

CREATE INDEX IF NOT EXISTS agent_conversations_slice_idx ON agent_conversations USING btree (slice_id);

CREATE INDEX IF NOT EXISTS agent_daemons_subject_idx ON agent_daemons USING btree (subject_id);

CREATE UNIQUE INDEX IF NOT EXISTS agent_registrations_token_idx ON agent_registrations USING btree (registration_token_hash) WHERE (registration_token_hash IS NOT NULL);

CREATE INDEX IF NOT EXISTS agent_registrations_unclaimed_email_idx ON agent_registrations USING btree (owner_email) WHERE (claimed_at IS NULL);

CREATE INDEX IF NOT EXISTS api_keys_subject_idx ON api_keys USING btree (subject_id);

CREATE INDEX IF NOT EXISTS automation_artifacts_expires ON automation_artifacts USING btree (expires_at);

CREATE INDEX IF NOT EXISTS automation_artifacts_folder_lookup ON automation_artifacts USING btree (account_id, folder, name, created_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS automation_artifacts_root_name ON automation_artifacts USING btree (root_run_id, name);

CREATE INDEX IF NOT EXISTS automation_caches_expires ON automation_caches USING btree (expires_at);

CREATE INDEX IF NOT EXISTS automation_caches_lookup ON automation_caches USING btree (account_id, folder, updated_at DESC);

CREATE INDEX IF NOT EXISTS automation_runs_active ON automation_runs USING btree (account_id, status) WHERE (status = ANY (ARRAY['running'::text, 'waiting'::text]));

CREATE INDEX IF NOT EXISTS automation_runs_automation ON automation_runs USING btree (account_id, automation_id, created_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS automation_runs_automation_event ON automation_runs USING btree (account_id, automation_id, event_id);

CREATE INDEX IF NOT EXISTS automation_runs_changeset ON automation_runs USING btree (changeset_id) WHERE (changeset_id <> ''::text);

CREATE INDEX IF NOT EXISTS automation_runs_due ON automation_runs USING btree (next_attempt_at) WHERE (status = 'queued'::text);

CREATE INDEX IF NOT EXISTS automation_runs_open_group_idx ON automation_runs USING btree (account_id, concurrency_group, created_at) WHERE ((concurrency_group <> ''::text) AND (status = ANY (ARRAY['queued'::text, 'running'::text, 'waiting'::text])));

CREATE INDEX IF NOT EXISTS automation_runs_parent_idx ON automation_runs USING btree (parent_run_id, step_index) WHERE (parent_run_id <> ''::text);

CREATE INDEX IF NOT EXISTS automation_runs_runs_on_queued_idx ON automation_runs USING btree (account_id, created_at) WHERE ((status = 'queued'::text) AND (runs_on <> ''::text));

CREATE INDEX IF NOT EXISTS blob_slices_slice_id ON blob_slices USING btree (slice_id);

CREATE INDEX IF NOT EXISTS changesets_slice_landed ON changesets USING btree (authoring_slice_id, updated_at) WHERE (status = 'submitted'::text);

CREATE INDEX IF NOT EXISTS check_runs_changeset_idx ON check_runs USING btree (changeset_id);

CREATE INDEX IF NOT EXISTS check_runs_claims ON check_runs USING btree (claimed_by) WHERE ((claimed_by IS NOT NULL) AND (status = ANY (ARRAY['queued'::text, 'running'::text])));

CREATE INDEX IF NOT EXISTS check_runs_daemon_status_idx ON check_runs USING btree (daemon_id, status) WHERE ((superseded_by_run_id IS NULL) AND (daemon_id IS NOT NULL));

CREATE INDEX IF NOT EXISTS check_runs_leases ON check_runs USING btree (lease_expires_at) WHERE ((lease_expires_at IS NOT NULL) AND (status = ANY (ARRAY['queued'::text, 'running'::text])));

CREATE INDEX IF NOT EXISTS check_runs_patchset_check_idx ON check_runs USING btree (patchset_id, check_name);

CREATE INDEX IF NOT EXISTS daemon_slice_exposures_slice_idx ON daemon_slice_exposures USING btree (slice_id);

CREATE INDEX IF NOT EXISTS git_mirror_changeset_refs_changeset_idx ON git_mirror_changeset_refs USING btree (changeset_id);

CREATE INDEX IF NOT EXISTS git_mirror_changeset_refs_due ON git_mirror_changeset_refs USING btree (next_attempt_at, lease_until) WHERE (pending_seq > pushed_seq);

CREATE INDEX IF NOT EXISTS idx_account_group_members_subject ON account_group_members USING btree (subject_id);

CREATE INDEX IF NOT EXISTS idx_account_groups_account ON account_groups USING btree (account_id);

CREATE INDEX IF NOT EXISTS idx_account_invitations_subject ON account_invitations USING btree (subject_id);

CREATE INDEX IF NOT EXISTS idx_account_memberships_subject_account ON account_memberships USING btree (subject_id, account_id);

CREATE INDEX IF NOT EXISTS idx_accounts_created_by ON accounts USING btree (created_by_subject_id) WHERE (created_by_subject_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_agent_invites_creator_created ON agent_invites USING btree (created_by_subject_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_agent_registrations_account_id ON agent_registrations USING btree (account_id);

CREATE INDEX IF NOT EXISTS idx_api_keys_parent_key_id ON api_keys USING btree (parent_key_id);

CREATE INDEX IF NOT EXISTS idx_approvals_current_patchset ON approvals USING btree (changeset_id, patchset_id);

CREATE INDEX IF NOT EXISTS idx_blobs_git_blob_id ON blobs USING btree (git_blob_id) WHERE (git_blob_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_changeset_collaborators_subject ON changeset_collaborators USING btree (subject_id);

CREATE INDEX IF NOT EXISTS idx_changeset_stack_entries_order ON changeset_stack_entries USING btree (stack_id, display_order);

CREATE INDEX IF NOT EXISTS idx_changeset_stack_entries_parent ON changeset_stack_entries USING btree (parent_changeset_id);

CREATE INDEX IF NOT EXISTS idx_changeset_stack_entries_parent_patchset ON changeset_stack_entries USING btree (parent_patchset_id);

CREATE UNIQUE INDEX IF NOT EXISTS idx_changeset_stack_root_sibling_order ON changeset_stack_entries USING btree (stack_id, sibling_order) WHERE (parent_changeset_id IS NULL);

CREATE UNIQUE INDEX IF NOT EXISTS idx_changesets_authoring_slice_number ON changesets USING btree (authoring_slice_id, number);

CREATE INDEX IF NOT EXISTS idx_changesets_commit_id ON changesets USING btree (commit_id) WHERE (commit_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_changesets_commit_id_prefix ON changesets USING btree (commit_id text_pattern_ops) WHERE (commit_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_changesets_slice_updated ON changesets USING btree (authoring_account, authoring_slice, updated_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_changesets_target_status ON changesets USING btree (target_ref, status);

CREATE INDEX IF NOT EXISTS idx_check_results_current_patchset ON check_results USING btree (changeset_id, patchset_id);

CREATE INDEX IF NOT EXISTS idx_commit_changed_paths_path_time ON commit_changed_paths USING btree (path, committed_at DESC, commit_id);

CREATE INDEX IF NOT EXISTS idx_commit_changed_paths_ref_path_pattern ON commit_changed_paths USING btree (target_ref, path text_pattern_ops, committed_at DESC);

CREATE INDEX IF NOT EXISTS idx_commit_changed_paths_ref_path_time ON commit_changed_paths USING btree (target_ref, path, committed_at DESC, commit_id);

CREATE INDEX IF NOT EXISTS idx_commit_entity_changes_ref_entity_time ON commit_entity_changes USING btree (target_ref, account_id, entity_id, committed_at DESC, commit_id);

CREATE INDEX IF NOT EXISTS idx_commit_entity_changes_ref_path_time ON commit_entity_changes USING btree (target_ref, path, committed_at DESC, commit_id);

CREATE INDEX IF NOT EXISTS idx_commits_id_prefix ON commits USING btree (id text_pattern_ops);

CREATE INDEX IF NOT EXISTS idx_commits_root_tree_id ON commits USING btree (root_tree_id);

CREATE INDEX IF NOT EXISTS idx_current_path_entities_ref_entity ON current_path_entities USING btree (target_ref, account_id, entity_id);

CREATE INDEX IF NOT EXISTS idx_current_path_entities_ref_path_pattern ON current_path_entities USING btree (target_ref, path text_pattern_ops);

CREATE INDEX IF NOT EXISTS idx_current_path_entities_ref_prefix ON current_path_entities USING btree (target_ref, path);

CREATE INDEX IF NOT EXISTS idx_current_path_entities_triggers_yaml ON current_path_entities USING btree (target_ref, path) WHERE (path ~~ '%/.gitslice/triggers.yaml'::text);

CREATE INDEX IF NOT EXISTS idx_feedback_created ON feedback USING btree (created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_feedback_status_created ON feedback USING btree (status, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_feedback_subject_created ON feedback USING btree (subject_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_git_import_commits_native ON git_import_commits USING btree (native_commit_id);

CREATE INDEX IF NOT EXISTS idx_git_import_commits_position ON git_import_commits USING btree (import_id, "position");

CREATE INDEX IF NOT EXISTS idx_outbox_target_ref_pending ON outbox USING btree (target_ref, id);

CREATE INDEX IF NOT EXISTS idx_outbox_unprocessed ON outbox USING btree (id) WHERE (processed_at IS NULL);

CREATE INDEX IF NOT EXISTS idx_packed_objects_pack_key ON packed_objects USING btree (pack_key);

CREATE INDEX IF NOT EXISTS idx_patchsets_base_tree_id ON patchsets USING btree (base_tree_id) WHERE (base_tree_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_patchsets_changeset_number ON patchsets USING btree (changeset_id, number DESC);

CREATE INDEX IF NOT EXISTS idx_patchsets_result_tree_id ON patchsets USING btree (result_tree_id) WHERE (result_tree_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_path_heads_content_hash ON path_heads USING btree (content_hash, path) WHERE (content_hash IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_path_heads_path_pattern ON path_heads USING btree (path text_pattern_ops);

CREATE INDEX IF NOT EXISTS idx_pending_publish_pending_sequence ON pending_publish USING btree (sequence) WHERE (status = 'pending'::text);

CREATE INDEX IF NOT EXISTS idx_pending_publish_status_sequence ON pending_publish USING btree (status, sequence);

CREATE INDEX IF NOT EXISTS idx_rate_limit_buckets_expires_at ON rate_limit_buckets USING btree (expires_at);

CREATE INDEX IF NOT EXISTS idx_secrets_account ON secrets USING btree (account_id, name);

CREATE INDEX IF NOT EXISTS idx_sessions_subject_id ON sessions USING btree (subject_id);

CREATE INDEX IF NOT EXISTS idx_sessions_token_hash ON sessions USING btree (token_hash) WHERE (revoked_at IS NULL);

CREATE INDEX IF NOT EXISTS idx_slice_aliases_slice ON slice_aliases USING btree (slice_id);

CREATE INDEX IF NOT EXISTS idx_slice_definition_versions_newest ON slice_definition_versions USING btree (slice_id, version DESC);

CREATE INDEX IF NOT EXISTS idx_slice_group_members_group ON slice_group_members USING btree (group_id);

CREATE INDEX IF NOT EXISTS idx_slice_included_paths_prefix ON slice_included_paths USING btree (prefix);

CREATE INDEX IF NOT EXISTS idx_slice_members_subject ON slice_members USING btree (subject_id);

CREATE INDEX IF NOT EXISTS idx_subjects_controller_subject_id ON subjects USING btree (controller_subject_id) WHERE (controller_subject_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS idx_webhook_events_pending ON webhook_events USING btree (created_at) WHERE (fanned_out_at IS NULL);

CREATE INDEX IF NOT EXISTS patchsets_conversation_idx ON patchsets USING btree (authoring_conversation_id);

CREATE INDEX IF NOT EXISTS path_intents_changeset_idx ON path_intents USING btree (changeset_id) WHERE (changeset_id IS NOT NULL);

CREATE INDEX IF NOT EXISTS path_intents_slice_expires_idx ON path_intents USING btree (slice_id, expires_at);

CREATE UNIQUE INDEX IF NOT EXISTS secret_paths_path_name ON secret_paths USING btree (path, name);

CREATE UNIQUE INDEX IF NOT EXISTS secret_slices_slice_name ON secret_slices USING btree (slice_id, name);

CREATE UNIQUE INDEX IF NOT EXISTS secrets_account_all_slices_name ON secrets USING btree (account_id, name) WHERE all_slices;

CREATE INDEX IF NOT EXISTS slice_ci_daemons_daemon ON slice_ci_daemons USING btree (daemon_id);

CREATE INDEX IF NOT EXISTS slice_git_mirrors_due ON slice_git_mirrors USING btree (next_attempt_at) WHERE (pending_seq > pushed_seq);

CREATE INDEX IF NOT EXISTS subject_emails_email_idx ON subject_emails USING btree (email);

ALTER TABLE ONLY account_ci_daemons
    ADD CONSTRAINT account_ci_daemons_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_added_by_subject_id_fkey FOREIGN KEY (added_by_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES account_groups(id) ON DELETE CASCADE;

ALTER TABLE ONLY account_group_members
    ADD CONSTRAINT account_group_members_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id) ON DELETE CASCADE;

ALTER TABLE ONLY account_groups
    ADD CONSTRAINT account_groups_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY account_groups
    ADD CONSTRAINT account_groups_created_by_subject_id_fkey FOREIGN KEY (created_by_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY account_invitations
    ADD CONSTRAINT account_invitations_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY account_invitations
    ADD CONSTRAINT account_invitations_invited_by_subject_id_fkey FOREIGN KEY (invited_by_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY account_invitations
    ADD CONSTRAINT account_invitations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY account_memberships
    ADD CONSTRAINT account_memberships_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY account_memberships
    ADD CONSTRAINT account_memberships_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY agent_conversation_events
    ADD CONSTRAINT agent_conversation_events_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES agent_conversations(id);

ALTER TABLE ONLY agent_conversations
    ADD CONSTRAINT agent_conversations_daemon_id_fkey FOREIGN KEY (daemon_id) REFERENCES agent_daemons(id);

ALTER TABLE ONLY agent_conversations
    ADD CONSTRAINT agent_conversations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY agent_daemons
    ADD CONSTRAINT agent_daemons_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY agent_invites
    ADD CONSTRAINT agent_invites_created_by_subject_id_fkey FOREIGN KEY (created_by_subject_id) REFERENCES subjects(id) ON DELETE CASCADE;

ALTER TABLE ONLY agent_registrations
    ADD CONSTRAINT agent_registrations_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY agent_registrations
    ADD CONSTRAINT agent_registrations_claimed_by_subject_id_fkey FOREIGN KEY (claimed_by_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY agent_registrations
    ADD CONSTRAINT agent_registrations_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_parent_key_id_fkey FOREIGN KEY (parent_key_id) REFERENCES api_keys(id) ON DELETE CASCADE;

ALTER TABLE ONLY api_keys
    ADD CONSTRAINT api_keys_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY approvals
    ADD CONSTRAINT approvals_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY approvals
    ADD CONSTRAINT approvals_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY approvals
    ADD CONSTRAINT approvals_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY automation_artifacts
    ADD CONSTRAINT automation_artifacts_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY automation_caches
    ADD CONSTRAINT automation_caches_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY changeset_collaborators
    ADD CONSTRAINT changeset_collaborators_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id) ON DELETE CASCADE;

ALTER TABLE ONLY changeset_collaborators
    ADD CONSTRAINT changeset_collaborators_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id) ON DELETE CASCADE;

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_parent_changeset_id_fkey FOREIGN KEY (parent_changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_parent_patchset_id_fkey FOREIGN KEY (parent_patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY changeset_stack_entries
    ADD CONSTRAINT changeset_stack_entries_stack_id_fkey FOREIGN KEY (stack_id) REFERENCES changeset_stacks(id);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_active_entry_changeset_id_fkey FOREIGN KEY (active_entry_changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_authoring_slice_id_fkey FOREIGN KEY (authoring_slice_id) REFERENCES slices(id);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_created_by_fkey FOREIGN KEY (created_by) REFERENCES subjects(id);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_root_entry_changeset_id_fkey FOREIGN KEY (root_entry_changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY changeset_stacks
    ADD CONSTRAINT changeset_stacks_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_author_subject_id_fkey FOREIGN KEY (author_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_original_author_subject_id_fkey FOREIGN KEY (original_author_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_parent_changeset_id_fkey FOREIGN KEY (parent_changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_parent_patchset_id_fkey FOREIGN KEY (parent_patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY changesets
    ADD CONSTRAINT changesets_stack_id_fkey FOREIGN KEY (stack_id) REFERENCES changeset_stacks(id);

ALTER TABLE ONLY check_results
    ADD CONSTRAINT check_results_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY check_results
    ADD CONSTRAINT check_results_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY check_results
    ADD CONSTRAINT check_results_reported_by_fkey FOREIGN KEY (reported_by) REFERENCES subjects(id);

ALTER TABLE ONLY check_run_logs
    ADD CONSTRAINT check_run_logs_run_id_fkey FOREIGN KEY (run_id) REFERENCES check_runs(id);

ALTER TABLE ONLY check_runs
    ADD CONSTRAINT check_runs_superseded_by_run_id_fkey FOREIGN KEY (superseded_by_run_id) REFERENCES check_runs(id);

ALTER TABLE ONLY cli_login_sessions
    ADD CONSTRAINT cli_login_sessions_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY commit_changed_paths
    ADD CONSTRAINT commit_changed_paths_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits(id);

ALTER TABLE ONLY commit_changed_paths
    ADD CONSTRAINT commit_changed_paths_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY commit_entity_changes
    ADD CONSTRAINT commit_entity_changes_account_id_entity_id_fkey FOREIGN KEY (account_id, entity_id) REFERENCES fs_entities(account_id, entity_id);

ALTER TABLE ONLY commit_entity_changes
    ADD CONSTRAINT commit_entity_changes_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits(id);

ALTER TABLE ONLY commit_entity_changes
    ADD CONSTRAINT commit_entity_changes_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY current_path_entities
    ADD CONSTRAINT current_path_entities_account_id_entity_id_fkey FOREIGN KEY (account_id, entity_id) REFERENCES fs_entities(account_id, entity_id);

ALTER TABLE ONLY current_path_entities
    ADD CONSTRAINT current_path_entities_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY daemon_slice_exposures
    ADD CONSTRAINT daemon_slice_exposures_daemon_id_fkey FOREIGN KEY (daemon_id) REFERENCES agent_daemons(id) ON DELETE CASCADE;

ALTER TABLE ONLY daemon_slice_exposures
    ADD CONSTRAINT daemon_slice_exposures_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY fs_entities
    ADD CONSTRAINT fs_entities_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY fs_entities
    ADD CONSTRAINT fs_entities_created_commit_id_fkey FOREIGN KEY (created_commit_id) REFERENCES commits(id);

ALTER TABLE ONLY fs_entities
    ADD CONSTRAINT fs_entities_deleted_commit_id_fkey FOREIGN KEY (deleted_commit_id) REFERENCES commits(id);

ALTER TABLE ONLY git_import_commits
    ADD CONSTRAINT git_import_commits_import_id_fkey FOREIGN KEY (import_id) REFERENCES git_imports(id);

ALTER TABLE ONLY git_imports
    ADD CONSTRAINT git_imports_authoring_slice_id_fkey FOREIGN KEY (authoring_slice_id) REFERENCES slices(id);

ALTER TABLE ONLY git_imports
    ADD CONSTRAINT git_imports_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY git_imports
    ADD CONSTRAINT git_imports_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY git_mirror_changeset_refs
    ADD CONSTRAINT git_mirror_changeset_refs_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slice_git_mirrors(slice_id) ON DELETE CASCADE;

ALTER TABLE ONLY patchset_secret_allowances
    ADD CONSTRAINT patchset_secret_allowances_allowed_by_subject_id_fkey FOREIGN KEY (allowed_by_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY patchset_secret_allowances
    ADD CONSTRAINT patchset_secret_allowances_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id) ON DELETE CASCADE;

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_author_subject_id_fkey FOREIGN KEY (author_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_base_patchset_id_fkey FOREIGN KEY (base_patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY patchsets
    ADD CONSTRAINT patchsets_stack_parent_patchset_id_fkey FOREIGN KEY (stack_parent_patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY path_heads
    ADD CONSTRAINT path_heads_accepted_changeset_id_fkey FOREIGN KEY (accepted_changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY path_intents
    ADD CONSTRAINT path_intents_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id) ON DELETE SET NULL;

ALTER TABLE ONLY path_intents
    ADD CONSTRAINT path_intents_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY path_intents
    ADD CONSTRAINT path_intents_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id) ON DELETE CASCADE;

ALTER TABLE ONLY pending_publish
    ADD CONSTRAINT pending_publish_changeset_id_fkey FOREIGN KEY (changeset_id) REFERENCES changesets(id);

ALTER TABLE ONLY pending_publish
    ADD CONSTRAINT pending_publish_patchset_id_fkey FOREIGN KEY (patchset_id) REFERENCES patchsets(id);

ALTER TABLE ONLY ref_materialized_heads
    ADD CONSTRAINT ref_materialized_heads_target_ref_fkey FOREIGN KEY (target_ref) REFERENCES refs(name);

ALTER TABLE ONLY secret_paths
    ADD CONSTRAINT secret_paths_secret_id_fkey FOREIGN KEY (secret_id) REFERENCES secrets(id) ON DELETE CASCADE;

ALTER TABLE ONLY secret_slices
    ADD CONSTRAINT secret_slices_secret_id_fkey FOREIGN KEY (secret_id) REFERENCES secrets(id) ON DELETE CASCADE;

ALTER TABLE ONLY secret_slices
    ADD CONSTRAINT secret_slices_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY secrets
    ADD CONSTRAINT secrets_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY sessions
    ADD CONSTRAINT sessions_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY slice_aliases
    ADD CONSTRAINT slice_aliases_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY slice_aliases
    ADD CONSTRAINT slice_aliases_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id);

ALTER TABLE ONLY slice_ci_daemons
    ADD CONSTRAINT slice_ci_daemons_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_definition_versions
    ADD CONSTRAINT slice_definition_versions_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_git_mirrors
    ADD CONSTRAINT slice_git_mirrors_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_group_members
    ADD CONSTRAINT slice_group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES account_groups(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_group_members
    ADD CONSTRAINT slice_group_members_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_included_paths
    ADD CONSTRAINT slice_included_paths_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_members
    ADD CONSTRAINT slice_members_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_members
    ADD CONSTRAINT slice_members_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id) ON DELETE CASCADE;

ALTER TABLE ONLY slice_tags
    ADD CONSTRAINT slice_tags_commit_id_fkey FOREIGN KEY (commit_id) REFERENCES commits(id);

ALTER TABLE ONLY slice_tags
    ADD CONSTRAINT slice_tags_slice_id_fkey FOREIGN KEY (slice_id) REFERENCES slices(id);

ALTER TABLE ONLY slices
    ADD CONSTRAINT slices_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY subject_emails
    ADD CONSTRAINT subject_emails_subject_id_fkey FOREIGN KEY (subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY subjects
    ADD CONSTRAINT subjects_controller_subject_id_fkey FOREIGN KEY (controller_subject_id) REFERENCES subjects(id);

ALTER TABLE ONLY automation_run_logs
    ADD CONSTRAINT trigger_run_logs_run_id_fkey FOREIGN KEY (run_id) REFERENCES automation_runs(id) ON DELETE CASCADE;

ALTER TABLE ONLY automation_runs
    ADD CONSTRAINT trigger_runs_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts(id);
