-- Workflows & Checks v2 portable schema (PostgreSQL).
-- Implements docs/design/34_workflows_and_checks.md §4 with portable indexes,
-- SQL NULL optional foreign keys, non-null scope_key uniqueness, and PK-fenced
-- scale-to-zero scheduler watermarks/claims.

CREATE TABLE IF NOT EXISTS workflow_revisions (
    revision_digest VARCHAR(80) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    compiled_spec_json JSONB NOT NULL,
    authority_digest VARCHAR(80) NOT NULL,
    template_pins_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    service_digests_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_workflow_revisions_lookup
    ON workflow_revisions (account_id, workflow_id, created_at DESC);

CREATE TABLE IF NOT EXISTS workflow_definitions (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    name VARCHAR(128) NOT NULL DEFAULT '',
    folder VARCHAR(255) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    source_origin VARCHAR(32) NOT NULL DEFAULT 'workflow_file',
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    current_revision_digest VARCHAR(80) NOT NULL REFERENCES workflow_revisions(revision_digest),
    target_slice_id VARCHAR(64) NULL,
    target_slice_handle VARCHAR(191) NULL,
    binding_status VARCHAR(32) NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    has_manual BOOLEAN NOT NULL DEFAULT FALSE,
    has_schedule BOOLEAN NOT NULL DEFAULT FALSE,
    is_check_producer BOOLEAN NOT NULL DEFAULT FALSE,
    source_ref VARCHAR(128) NOT NULL DEFAULT '',
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, workflow_id)
);
CREATE INDEX IF NOT EXISTS idx_workflow_definitions_folder
    ON workflow_definitions (account_id, folder);
CREATE INDEX IF NOT EXISTS idx_workflow_definitions_slice
    ON workflow_definitions (account_id, target_slice_id);

CREATE TABLE IF NOT EXISTS workflow_definition_triggers (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    event_kind VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    PRIMARY KEY (account_id, workflow_id, event_kind)
);
CREATE INDEX IF NOT EXISTS idx_workflow_def_triggers_event
    ON workflow_definition_triggers (account_id, event_kind, folder);

CREATE TABLE IF NOT EXISTS workflow_definition_checks (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    check_key VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    producer_mode VARCHAR(32) NOT NULL DEFAULT 'workflow',
    required BOOLEAN NOT NULL DEFAULT TRUE,
    local_ci VARCHAR(16) NOT NULL DEFAULT 'review',
    PRIMARY KEY (account_id, workflow_id, check_key)
);
CREATE INDEX IF NOT EXISTS idx_workflow_def_checks_folder
    ON workflow_definition_checks (account_id, folder, check_key);

CREATE TABLE IF NOT EXISTS workflow_definition_problems (
    account_id VARCHAR(64) NOT NULL,
    problem_key VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    name VARCHAR(128) NOT NULL DEFAULT '',
    message TEXT NOT NULL,
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, problem_key)
);
CREATE INDEX IF NOT EXISTS idx_workflow_def_problems_folder
    ON workflow_definition_problems (account_id, folder);

CREATE TABLE IF NOT EXISTS workflow_schedules (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    cron_expr VARCHAR(128) NOT NULL,
    timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
    missed_policy VARCHAR(16) NOT NULL DEFAULT 'skip',
    next_fire_at TIMESTAMPTZ NOT NULL,
    last_fired_at TIMESTAMPTZ NULL,
    schedule_gen BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, workflow_id)
);
CREATE INDEX IF NOT EXISTS idx_workflow_schedules_due
    ON workflow_schedules (next_fire_at, account_id, workflow_id);

CREATE TABLE IF NOT EXISTS workflow_inbound_webhooks (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    secret_name VARCHAR(128) NOT NULL,
    signature_header VARCHAR(128) NOT NULL DEFAULT '',
    signature_scheme VARCHAR(32) NOT NULL DEFAULT 'hmac-sha256',
    delivery_id_header VARCHAR(128) NULL,
    require_delivery_id BOOLEAN NOT NULL DEFAULT TRUE,
    dedupe_ttl_sec INT NOT NULL DEFAULT 86400,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, workflow_id)
);

CREATE TABLE IF NOT EXISTS workflow_slice_grants (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    target_slice_id VARCHAR(64) NOT NULL,
    target_slice_version BIGINT NOT NULL,
    checkout_scope_hash VARCHAR(64) NOT NULL,
    authority_digest VARCHAR(72) NOT NULL,
    defining_folder VARCHAR(255) NOT NULL,
    approved_by_subject_id VARCHAR(64) NOT NULL,
    approved_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ NULL,
    PRIMARY KEY (account_id, workflow_id, target_slice_id, target_slice_version, checkout_scope_hash, authority_digest)
);
CREATE INDEX IF NOT EXISTS idx_workflow_slice_grants_slice
    ON workflow_slice_grants (target_slice_id, revoked_at);

CREATE TABLE IF NOT EXISTS workflow_events (
    id VARCHAR(64) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    kind VARCHAR(64) NOT NULL,
    root_event_id VARCHAR(64) NOT NULL,
    causal_depth INT NOT NULL DEFAULT 0,
    trust_level VARCHAR(16) NOT NULL DEFAULT 'trusted',
    changeset_id VARCHAR(64) NULL,
    patchset_id VARCHAR(64) NULL,
    commit_id VARCHAR(80) NULL,
    slice_id VARCHAR(64) NULL,
    issue_id VARCHAR(64) NULL,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    attempts INT NOT NULL DEFAULT 0,
    failed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_workflow_events_acct
    ON workflow_events (account_id, created_at DESC);

CREATE TABLE IF NOT EXISTS workflow_event_dedupes (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    source_kind VARCHAR(32) NOT NULL,
    dedupe_key VARCHAR(128) NOT NULL,
    event_id VARCHAR(64) NOT NULL REFERENCES workflow_events(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (account_id, workflow_id, source_kind, dedupe_key)
);
CREATE INDEX IF NOT EXISTS idx_workflow_event_dedupes_exp
    ON workflow_event_dedupes (expires_at);

CREATE TABLE IF NOT EXISTS scheduler_watermarks (
    singleton_id VARCHAR(32) PRIMARY KEY,
    pruned_through_seq BIGINT NOT NULL DEFAULT 0,
    earliest_deadline_at TIMESTAMPTZ NULL,
    observed_alarm_gen BIGINT NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
INSERT INTO scheduler_watermarks (singleton_id, pruned_through_seq, observed_alarm_gen)
VALUES ('default', 0, 0)
ON CONFLICT (singleton_id) DO NOTHING;

CREATE TABLE IF NOT EXISTS scheduler_alarm_claims (
    pending_seq BIGINT PRIMARY KEY,
    state VARCHAR(16) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_scheduler_alarm_claims_gc
    ON scheduler_alarm_claims (created_at, pending_seq);

CREATE TABLE IF NOT EXISTS runners (
    id VARCHAR(64) PRIMARY KEY,
    subject_id VARCHAR(64) NOT NULL,
    account VARCHAR(64) NOT NULL,
    name VARCHAR(128) NOT NULL,
    display_name VARCHAR(128) NOT NULL DEFAULT '',
    runtime VARCHAR(32) NOT NULL DEFAULT 'runner',
    version VARCHAR(64) NOT NULL DEFAULT '',
    status VARCHAR(16) NOT NULL DEFAULT 'offline',
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    standby_until TIMESTAMPTZ NULL,
    metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    runner_labels_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_runners_account_status
    ON runners (account, status, last_seen_at DESC);

CREATE TABLE IF NOT EXISTS account_runner_pools (
    account_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
    position INT NOT NULL DEFAULT 0,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (account_id, runner_id)
);

CREATE TABLE IF NOT EXISTS slice_runner_pools (
    slice_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
    position INT NOT NULL DEFAULT 0,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (slice_id, runner_id)
);

CREATE TABLE IF NOT EXISTS runner_slice_exposures (
    runner_id VARCHAR(64) NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
    slice_id VARCHAR(64) NOT NULL,
    exposed_by VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (runner_id, slice_id)
);

CREATE TABLE IF NOT EXISTS validation_subjects (
    id VARCHAR(64) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    slice_id VARCHAR(64) NOT NULL,
    subject_kind VARCHAR(32) NOT NULL,
    subject_key VARCHAR(255) NOT NULL,
    changeset_id VARCHAR(64) NULL,
    patchset_id VARCHAR(64) NULL,
    batch_id VARCHAR(64) NULL,
    batch_generation BIGINT NULL,
    ordered_patchsets_hash VARCHAR(80) NULL,
    ordered_patchsets_json JSONB NULL,
    base_commit_id VARCHAR(80) NOT NULL,
    result_tree_id VARCHAR(80) NOT NULL,
    active_generation INT NOT NULL DEFAULT 1,
    active_requirement_set_id VARCHAR(64) NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, subject_kind, subject_key)
);
CREATE INDEX IF NOT EXISTS idx_validation_subjects_ps
    ON validation_subjects (changeset_id, patchset_id);

CREATE TABLE IF NOT EXISTS check_requirement_sets (
    id VARCHAR(64) PRIMARY KEY,
    subject_id VARCHAR(64) NOT NULL REFERENCES validation_subjects(id) ON DELETE CASCADE,
    policy_commit_id VARCHAR(80) NOT NULL,
    policy_digest VARCHAR(80) NOT NULL,
    evaluation_generation INT NOT NULL,
    evaluation_status VARCHAR(24) NOT NULL,
    error_message TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (subject_id, evaluation_generation)
);

CREATE TABLE IF NOT EXISTS check_requirements (
    requirement_set_id VARCHAR(64) NOT NULL REFERENCES check_requirement_sets(id) ON DELETE CASCADE,
    check_key VARCHAR(191) NOT NULL,
    producer_workflow_id VARCHAR(191) NULL,
    producer_revision_digest VARCHAR(80) NULL,
    producer_mode VARCHAR(32) NOT NULL DEFAULT 'workflow',
    producer_step_id VARCHAR(64) NULL,
    required BOOLEAN NOT NULL DEFAULT TRUE,
    local_ci VARCHAR(16) NOT NULL DEFAULT 'review',
    applicability VARCHAR(24) NOT NULL DEFAULT 'applicable',
    applicability_reason TEXT NULL,
    PRIMARY KEY (requirement_set_id, check_key)
);

CREATE TABLE IF NOT EXISTS workflow_invocations (
    id VARCHAR(64) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    event_id VARCHAR(64) NOT NULL REFERENCES workflow_events(id),
    invocation_key VARCHAR(128) NOT NULL DEFAULT 'default',
    revision_digest VARCHAR(80) NOT NULL REFERENCES workflow_revisions(revision_digest),
    subject_id VARCHAR(64) NULL REFERENCES validation_subjects(id),
    requirement_set_id VARCHAR(64) NULL REFERENCES check_requirement_sets(id),
    current_run_id VARCHAR(64) NULL,
    attempts_used INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 1,
    manual_reruns INT NOT NULL DEFAULT 0,
    is_preview BOOLEAN NOT NULL DEFAULT FALSE,
    preview_changeset_id VARCHAR(64) NULL,
    preview_patchset_id VARCHAR(64) NULL,
    trust_level VARCHAR(16) NOT NULL DEFAULT 'trusted',
    status VARCHAR(24) NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, workflow_id, event_id, invocation_key)
);
CREATE INDEX IF NOT EXISTS idx_workflow_invocations_wf
    ON workflow_invocations (account_id, workflow_id, created_at DESC);

CREATE TABLE IF NOT EXISTS workflow_runs (
    id VARCHAR(64) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    invocation_id VARCHAR(64) NOT NULL REFERENCES workflow_invocations(id) ON DELETE CASCADE,
    parent_run_id VARCHAR(64) NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    parent_scope_id VARCHAR(64) NOT NULL,
    root_run_id VARCHAR(64) NOT NULL,
    scope_key VARCHAR(128) NOT NULL,
    step_key VARCHAR(64) NULL,
    step_index INT NOT NULL DEFAULT 0,
    is_root BOOLEAN NOT NULL DEFAULT TRUE,
    attempt INT NOT NULL DEFAULT 1,
    execution_epoch INT NOT NULL DEFAULT 0,
    rerun_of VARCHAR(64) NULL REFERENCES workflow_runs(id),
    superseded_by_run_id VARCHAR(64) NULL REFERENCES workflow_runs(id),
    changeset_id VARCHAR(64) NULL,
    patchset_id VARCHAR(64) NULL,
    subject_id VARCHAR(64) NULL REFERENCES validation_subjects(id),
    phase VARCHAR(16) NOT NULL DEFAULT 'queued',
    waiting_reason VARCHAR(32) NOT NULL DEFAULT 'none',
    conclusion VARCHAR(16) NOT NULL DEFAULT 'none',
    reason VARCHAR(48) NOT NULL DEFAULT 'none',
    execution_target VARCHAR(16) NOT NULL,
    trust_class VARCHAR(16) NOT NULL,
    assigned_runner_id VARCHAR(64) NULL REFERENCES runners(id),
    target_slice_id VARCHAR(64) NULL,
    target_slice_version BIGINT NULL,
    checkout_scope_hash VARCHAR(64) NULL,
    authority_digest VARCHAR(72) NULL,
    next_attempt_at TIMESTAMPTZ NULL,
    deadline TIMESTAMPTZ NULL,
    exit_code INT NULL,
    details_url TEXT NULL,
    metrics_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    log_object_key VARCHAR(255) NULL,
    log_archived_seq BIGINT NOT NULL DEFAULT 0,
    min_retained_seq BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at TIMESTAMPTZ NULL,
    finished_at TIMESTAMPTZ NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (invocation_id, parent_scope_id, scope_key, attempt)
);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_acct_root
    ON workflow_runs (account_id, is_root, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_wf_root
    ON workflow_runs (account_id, workflow_id, is_root, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_patchset
    ON workflow_runs (changeset_id, patchset_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_claim
    ON workflow_runs (execution_target, phase, next_attempt_at, id);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_deadline
    ON workflow_runs (deadline, phase, id);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_runner_stats
    ON workflow_runs (assigned_runner_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS workflow_execution_leases (
    run_id VARCHAR(64) PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    execution_epoch INT NOT NULL,
    lease_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NULL REFERENCES runners(id),
    runner_session_id VARCHAR(64) NULL,
    dispatch_state VARCHAR(16) NOT NULL DEFAULT 'claimed',
    dispatch_expires_at TIMESTAMPTZ NULL,
    lease_state VARCHAR(16) NOT NULL DEFAULT 'active',
    lease_expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_workflow_leases_exp
    ON workflow_execution_leases (lease_state, lease_expires_at, run_id);
CREATE INDEX IF NOT EXISTS idx_workflow_leases_dispatch
    ON workflow_execution_leases (dispatch_state, dispatch_expires_at, run_id);

CREATE TABLE IF NOT EXISTS concurrency_reservations (
    namespace VARCHAR(128) NOT NULL,
    scope_key VARCHAR(255) NOT NULL,
    group_name VARCHAR(128) NOT NULL,
    holder_invocation_id VARCHAR(64) NOT NULL REFERENCES workflow_invocations(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    acquired_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (namespace, scope_key, group_name)
);
CREATE INDEX IF NOT EXISTS idx_concurrency_reservations_exp
    ON concurrency_reservations (expires_at);

CREATE TABLE IF NOT EXISTS workflow_run_outputs (
    run_id VARCHAR(64) NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    output_key VARCHAR(64) NOT NULL,
    output_value TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (run_id, output_key)
);

CREATE TABLE IF NOT EXISTS workflow_run_logs (
    run_id VARCHAR(64) NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    seq BIGINT NOT NULL,
    stream VARCHAR(8) NOT NULL DEFAULT 'stdout',
    chunk TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS workflow_run_artifacts (
    id VARCHAR(64) PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    run_id VARCHAR(64) NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    root_run_id VARCHAR(64) NOT NULL,
    attempt INT NOT NULL DEFAULT 1,
    folder VARCHAR(255) NOT NULL,
    name VARCHAR(128) NOT NULL,
    sha256 VARCHAR(64) NOT NULL,
    size_bytes BIGINT NOT NULL,
    confidential BOOLEAN NOT NULL DEFAULT TRUE,
    state VARCHAR(16) NOT NULL DEFAULT 'staged',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    UNIQUE (run_id, attempt, name)
);
CREATE INDEX IF NOT EXISTS idx_workflow_artifacts_root
    ON workflow_run_artifacts (root_run_id, state);

CREATE TABLE IF NOT EXISTS staged_codeintel_uploads (
    id VARCHAR(64) PRIMARY KEY,
    run_id VARCHAR(64) NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    execution_epoch INT NOT NULL,
    slice_id VARCHAR(64) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    path_prefix VARCHAR(255) NOT NULL DEFAULT '',
    indexer VARCHAR(64) NOT NULL DEFAULT '',
    object_key VARCHAR(255) NOT NULL,
    state VARCHAR(16) NOT NULL DEFAULT 'staged',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_staged_codeintel_run
    ON staged_codeintel_uploads (run_id, execution_epoch, state);

CREATE TABLE IF NOT EXISTS workflow_caches (
    account_id VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    cache_key VARCHAR(128) NOT NULL,
    runtime_arch VARCHAR(64) NOT NULL DEFAULT 'linux/amd64',
    sha256 VARCHAR(64) NOT NULL,
    size_bytes BIGINT NOT NULL,
    confidential BOOLEAN NOT NULL DEFAULT TRUE,
    share_with_untrusted_read BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (account_id, folder, cache_key, runtime_arch)
);
CREATE INDEX IF NOT EXISTS idx_workflow_caches_exp
    ON workflow_caches (expires_at);

CREATE TABLE IF NOT EXISTS check_evidence (
    id VARCHAR(64) PRIMARY KEY,
    subject_id VARCHAR(64) NOT NULL REFERENCES validation_subjects(id) ON DELETE CASCADE,
    requirement_set_id VARCHAR(64) NULL REFERENCES check_requirement_sets(id) ON DELETE CASCADE,
    check_key VARCHAR(191) NOT NULL,
    evidence_kind VARCHAR(32) NOT NULL,
    reported_status VARCHAR(16) NOT NULL,
    conclusion VARCHAR(16) NOT NULL DEFAULT 'none',
    reason VARCHAR(48) NOT NULL DEFAULT 'none',
    invocation_id VARCHAR(64) NULL REFERENCES workflow_invocations(id),
    run_id VARCHAR(64) NULL REFERENCES workflow_runs(id),
    execution_epoch INT NULL,
    summary TEXT NOT NULL DEFAULT '',
    details_url TEXT NULL,
    annotations_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    log_object_key VARCHAR(255) NULL,
    local_proof_json JSONB NULL,
    evidence_fingerprint VARCHAR(80) NOT NULL DEFAULT '',
    reused_from_subject_id VARCHAR(64) NULL,
    actor_subject_id VARCHAR(64) NULL,
    override_reason TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_check_evidence_subject
    ON check_evidence (subject_id, check_key, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_check_evidence_fp
    ON check_evidence (evidence_fingerprint);

CREATE TABLE IF NOT EXISTS check_verdicts (
    requirement_set_id VARCHAR(64) NOT NULL REFERENCES check_requirement_sets(id) ON DELETE CASCADE,
    subject_id VARCHAR(64) NOT NULL REFERENCES validation_subjects(id) ON DELETE CASCADE,
    check_key VARCHAR(191) NOT NULL,
    status VARCHAR(16) NOT NULL,
    verdict_generation INT NOT NULL DEFAULT 1,
    active_evidence_id VARCHAR(64) NULL REFERENCES check_evidence(id),
    override_evidence_id VARCHAR(64) NULL REFERENCES check_evidence(id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (requirement_set_id, check_key)
);
CREATE INDEX IF NOT EXISTS idx_check_verdicts_subject
    ON check_verdicts (subject_id, check_key);

ALTER TABLE build_cache_snapshots
    ADD COLUMN IF NOT EXISTS confidential BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS share_with_untrusted_read BOOLEAN NOT NULL DEFAULT FALSE;
