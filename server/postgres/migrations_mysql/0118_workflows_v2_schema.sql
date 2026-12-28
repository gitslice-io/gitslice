-- Workflows & Checks v2 portable schema (MySQL 8.0/8.4 & TiDB v8.5.1).
-- Zero partial indexes, SQL NULL optional foreign keys, inline KEY definitions,
-- utf8mb4_bin binary collation, and composite index key lengths under 3072 bytes.

CREATE TABLE IF NOT EXISTS workflow_revisions (
    revision_digest VARCHAR(80) NOT NULL,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    compiled_spec_json LONGTEXT NOT NULL,
    authority_digest VARCHAR(80) NOT NULL,
    template_pins_json LONGTEXT NOT NULL,
    service_digests_json LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (revision_digest),
    KEY idx_workflow_revisions_lookup (account_id, workflow_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_definitions (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    name VARCHAR(128) NOT NULL DEFAULT '',
    folder VARCHAR(255) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    source_origin VARCHAR(32) NOT NULL DEFAULT 'workflow_file',
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    description LONGTEXT NOT NULL,
    current_revision_digest VARCHAR(80) NOT NULL,
    target_slice_id VARCHAR(64) NULL,
    target_slice_handle VARCHAR(191) NULL,
    binding_status VARCHAR(32) NOT NULL DEFAULT '',
    enabled TINYINT(1) NOT NULL DEFAULT 1,
    has_manual TINYINT(1) NOT NULL DEFAULT 0,
    has_schedule TINYINT(1) NOT NULL DEFAULT 0,
    is_check_producer TINYINT(1) NOT NULL DEFAULT 0,
    source_ref VARCHAR(128) NOT NULL DEFAULT '',
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, workflow_id),
    KEY idx_workflow_definitions_folder (account_id, folder),
    KEY idx_workflow_definitions_slice (account_id, target_slice_id),
    CONSTRAINT fk_workflow_defs_rev FOREIGN KEY (current_revision_digest) REFERENCES workflow_revisions(revision_digest)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_definition_triggers (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    event_kind VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    PRIMARY KEY (account_id, workflow_id, event_kind),
    KEY idx_workflow_def_triggers_event (account_id, event_kind, folder)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_definition_checks (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    check_key VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    producer_mode VARCHAR(32) NOT NULL DEFAULT 'workflow',
    required TINYINT(1) NOT NULL DEFAULT 1,
    local_ci VARCHAR(16) NOT NULL DEFAULT 'review',
    PRIMARY KEY (account_id, workflow_id, check_key),
    KEY idx_workflow_def_checks_folder (account_id, folder, check_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_definition_problems (
    account_id VARCHAR(64) NOT NULL,
    problem_key VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    config_file VARCHAR(512) NOT NULL DEFAULT '',
    name VARCHAR(128) NOT NULL DEFAULT '',
    message LONGTEXT NOT NULL,
    definition_commit VARCHAR(128) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, problem_key),
    KEY idx_workflow_def_problems_folder (account_id, folder)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_schedules (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    cron_expr VARCHAR(128) NOT NULL,
    timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
    missed_policy VARCHAR(16) NOT NULL DEFAULT 'skip',
    next_fire_at DATETIME(6) NOT NULL,
    last_fired_at DATETIME(6) NULL,
    schedule_gen BIGINT NOT NULL DEFAULT 0,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, workflow_id),
    KEY idx_workflow_schedules_due (next_fire_at, account_id, workflow_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_inbound_webhooks (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    secret_name VARCHAR(128) NOT NULL,
    signature_header VARCHAR(128) NOT NULL DEFAULT '',
    signature_scheme VARCHAR(32) NOT NULL DEFAULT 'hmac-sha256',
    delivery_id_header VARCHAR(128) NULL,
    require_delivery_id TINYINT(1) NOT NULL DEFAULT 1,
    dedupe_ttl_sec INT NOT NULL DEFAULT 86400,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, workflow_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_slice_grants (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    target_slice_id VARCHAR(64) NOT NULL,
    target_slice_version BIGINT NOT NULL,
    checkout_scope_hash VARCHAR(64) NOT NULL,
    authority_digest VARCHAR(72) NOT NULL,
    defining_folder VARCHAR(255) NOT NULL,
    approved_by_subject_id VARCHAR(64) NOT NULL,
    approved_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    revoked_at DATETIME(6) NULL,
    PRIMARY KEY (account_id, workflow_id, target_slice_id, target_slice_version, checkout_scope_hash, authority_digest),
    KEY idx_workflow_slice_grants_slice (target_slice_id, revoked_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_events (
    id VARCHAR(64) NOT NULL,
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
    payload_json LONGTEXT NOT NULL,
    attempts INT NOT NULL DEFAULT 0,
    failed_at DATETIME(6) NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    KEY idx_workflow_events_acct (account_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_event_dedupes (
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    source_kind VARCHAR(32) NOT NULL,
    dedupe_key VARCHAR(128) NOT NULL,
    event_id VARCHAR(64) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (account_id, workflow_id, source_kind, dedupe_key),
    KEY idx_workflow_event_dedupes_exp (expires_at),
    CONSTRAINT fk_workflow_event_dedupes_ev FOREIGN KEY (event_id) REFERENCES workflow_events(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS scheduler_watermarks (
    singleton_id VARCHAR(32) NOT NULL,
    pruned_through_seq BIGINT NOT NULL DEFAULT 0,
    earliest_deadline_at DATETIME(6) NULL,
    observed_alarm_gen BIGINT NOT NULL DEFAULT 0,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (singleton_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT IGNORE INTO scheduler_watermarks (singleton_id, pruned_through_seq, observed_alarm_gen)
VALUES ('default', 0, 0);

CREATE TABLE IF NOT EXISTS scheduler_alarm_claims (
    pending_seq BIGINT NOT NULL,
    state VARCHAR(16) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (pending_seq),
    KEY idx_scheduler_alarm_claims_gc (created_at, pending_seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS runners (
    id VARCHAR(64) NOT NULL,
    subject_id VARCHAR(64) NOT NULL,
    account VARCHAR(64) NOT NULL,
    name VARCHAR(128) NOT NULL,
    display_name VARCHAR(128) NOT NULL DEFAULT '',
    runtime VARCHAR(32) NOT NULL DEFAULT 'runner',
    version VARCHAR(64) NOT NULL DEFAULT '',
    status VARCHAR(16) NOT NULL DEFAULT 'offline',
    last_seen_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    standby_until DATETIME(6) NULL,
    metadata_json LONGTEXT NOT NULL,
    runner_labels_json LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    KEY idx_runners_account_status (account, status, last_seen_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_runner_pools (
    account_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NOT NULL,
    position INT NOT NULL DEFAULT 0,
    added_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account_id, runner_id),
    CONSTRAINT fk_account_runner_pools_r FOREIGN KEY (runner_id) REFERENCES runners(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS slice_runner_pools (
    slice_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NOT NULL,
    position INT NOT NULL DEFAULT 0,
    added_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (slice_id, runner_id),
    CONSTRAINT fk_slice_runner_pools_r FOREIGN KEY (runner_id) REFERENCES runners(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS runner_slice_exposures (
    runner_id VARCHAR(64) NOT NULL,
    slice_id VARCHAR(64) NOT NULL,
    exposed_by VARCHAR(64) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (runner_id, slice_id),
    CONSTRAINT fk_runner_slice_exposures_r FOREIGN KEY (runner_id) REFERENCES runners(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS validation_subjects (
    id VARCHAR(64) NOT NULL,
    account_id VARCHAR(64) NOT NULL,
    slice_id VARCHAR(64) NOT NULL,
    subject_kind VARCHAR(32) NOT NULL,
    subject_key VARCHAR(255) NOT NULL,
    changeset_id VARCHAR(64) NULL,
    patchset_id VARCHAR(64) NULL,
    batch_id VARCHAR(64) NULL,
    batch_generation BIGINT NULL,
    ordered_patchsets_hash VARCHAR(80) NULL,
    ordered_patchsets_json LONGTEXT NULL,
    base_commit_id VARCHAR(80) NOT NULL,
    result_tree_id VARCHAR(80) NOT NULL,
    active_generation INT NOT NULL DEFAULT 1,
    active_requirement_set_id VARCHAR(64) NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'active',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_validation_subjects_key (account_id, subject_kind, subject_key),
    KEY idx_validation_subjects_ps (changeset_id, patchset_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_requirement_sets (
    id VARCHAR(64) NOT NULL,
    subject_id VARCHAR(64) NOT NULL,
    policy_commit_id VARCHAR(80) NOT NULL,
    policy_digest VARCHAR(80) NOT NULL,
    evaluation_generation INT NOT NULL,
    evaluation_status VARCHAR(24) NOT NULL,
    error_message LONGTEXT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_check_req_sets_gen (subject_id, evaluation_generation),
    CONSTRAINT fk_check_req_sets_subj FOREIGN KEY (subject_id) REFERENCES validation_subjects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_requirements (
    requirement_set_id VARCHAR(64) NOT NULL,
    check_key VARCHAR(191) NOT NULL,
    producer_workflow_id VARCHAR(191) NULL,
    producer_revision_digest VARCHAR(80) NULL,
    producer_mode VARCHAR(32) NOT NULL DEFAULT 'workflow',
    producer_step_id VARCHAR(64) NULL,
    required TINYINT(1) NOT NULL DEFAULT 1,
    local_ci VARCHAR(16) NOT NULL DEFAULT 'review',
    applicability VARCHAR(24) NOT NULL DEFAULT 'applicable',
    applicability_reason LONGTEXT NULL,
    PRIMARY KEY (requirement_set_id, check_key),
    CONSTRAINT fk_check_reqs_set FOREIGN KEY (requirement_set_id) REFERENCES check_requirement_sets(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_invocations (
    id VARCHAR(64) NOT NULL,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    event_id VARCHAR(64) NOT NULL,
    invocation_key VARCHAR(128) NOT NULL DEFAULT 'default',
    revision_digest VARCHAR(80) NOT NULL,
    subject_id VARCHAR(64) NULL,
    requirement_set_id VARCHAR(64) NULL,
    current_run_id VARCHAR(64) NULL,
    attempts_used INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 1,
    manual_reruns INT NOT NULL DEFAULT 0,
    is_preview TINYINT(1) NOT NULL DEFAULT 0,
    preview_changeset_id VARCHAR(64) NULL,
    preview_patchset_id VARCHAR(64) NULL,
    trust_level VARCHAR(16) NOT NULL DEFAULT 'trusted',
    status VARCHAR(24) NOT NULL DEFAULT 'active',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_workflow_invocations_ev (account_id, workflow_id, event_id, invocation_key),
    KEY idx_workflow_invocations_wf (account_id, workflow_id, created_at),
    CONSTRAINT fk_wf_inv_event FOREIGN KEY (event_id) REFERENCES workflow_events(id),
    CONSTRAINT fk_wf_inv_rev FOREIGN KEY (revision_digest) REFERENCES workflow_revisions(revision_digest),
    CONSTRAINT fk_wf_inv_subj FOREIGN KEY (subject_id) REFERENCES validation_subjects(id),
    CONSTRAINT fk_wf_inv_reqset FOREIGN KEY (requirement_set_id) REFERENCES check_requirement_sets(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_runs (
    id VARCHAR(64) NOT NULL,
    account_id VARCHAR(64) NOT NULL,
    workflow_id VARCHAR(191) NOT NULL,
    invocation_id VARCHAR(64) NOT NULL,
    parent_run_id VARCHAR(64) NULL,
    parent_scope_id VARCHAR(64) NOT NULL,
    root_run_id VARCHAR(64) NOT NULL,
    scope_key VARCHAR(128) NOT NULL,
    step_key VARCHAR(64) NULL,
    step_index INT NOT NULL DEFAULT 0,
    is_root TINYINT(1) NOT NULL DEFAULT 1,
    attempt INT NOT NULL DEFAULT 1,
    execution_epoch INT NOT NULL DEFAULT 0,
    rerun_of VARCHAR(64) NULL,
    superseded_by_run_id VARCHAR(64) NULL,
    changeset_id VARCHAR(64) NULL,
    patchset_id VARCHAR(64) NULL,
    subject_id VARCHAR(64) NULL,
    phase VARCHAR(16) NOT NULL DEFAULT 'queued',
    waiting_reason VARCHAR(32) NOT NULL DEFAULT 'none',
    conclusion VARCHAR(16) NOT NULL DEFAULT 'none',
    reason VARCHAR(48) NOT NULL DEFAULT 'none',
    execution_target VARCHAR(16) NOT NULL,
    trust_class VARCHAR(16) NOT NULL,
    assigned_runner_id VARCHAR(64) NULL,
    target_slice_id VARCHAR(64) NULL,
    target_slice_version BIGINT NULL,
    checkout_scope_hash VARCHAR(64) NULL,
    authority_digest VARCHAR(72) NULL,
    next_attempt_at DATETIME(6) NULL,
    deadline DATETIME(6) NULL,
    exit_code INT NULL,
    details_url LONGTEXT NULL,
    metrics_json LONGTEXT NOT NULL,
    log_object_key VARCHAR(255) NULL,
    log_archived_seq BIGINT NOT NULL DEFAULT 0,
    min_retained_seq BIGINT NOT NULL DEFAULT 1,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    started_at DATETIME(6) NULL,
    finished_at DATETIME(6) NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    UNIQUE KEY uq_workflow_runs_scope (invocation_id, parent_scope_id, scope_key, attempt),
    KEY idx_workflow_runs_acct_root (account_id, is_root, created_at, id),
    KEY idx_workflow_runs_wf_root (account_id, workflow_id, is_root, created_at, id),
    KEY idx_workflow_runs_patchset (changeset_id, patchset_id, created_at, id),
    KEY idx_workflow_runs_claim (execution_target, phase, next_attempt_at, id),
    KEY idx_workflow_runs_deadline (deadline, phase, id),
    KEY idx_workflow_runs_runner_stats (assigned_runner_id, created_at, id),
    CONSTRAINT fk_wf_runs_inv FOREIGN KEY (invocation_id) REFERENCES workflow_invocations(id) ON DELETE CASCADE,
    CONSTRAINT fk_wf_runs_parent FOREIGN KEY (parent_run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE,
    CONSTRAINT fk_wf_runs_rerun FOREIGN KEY (rerun_of) REFERENCES workflow_runs(id),
    CONSTRAINT fk_wf_runs_sup FOREIGN KEY (superseded_by_run_id) REFERENCES workflow_runs(id),
    CONSTRAINT fk_wf_runs_subj FOREIGN KEY (subject_id) REFERENCES validation_subjects(id),
    CONSTRAINT fk_wf_runs_runner FOREIGN KEY (assigned_runner_id) REFERENCES runners(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_execution_leases (
    run_id VARCHAR(64) NOT NULL,
    execution_epoch INT NOT NULL,
    lease_id VARCHAR(64) NOT NULL,
    runner_id VARCHAR(64) NULL,
    runner_session_id VARCHAR(64) NULL,
    dispatch_state VARCHAR(16) NOT NULL DEFAULT 'claimed',
    dispatch_expires_at DATETIME(6) NULL,
    lease_state VARCHAR(16) NOT NULL DEFAULT 'active',
    lease_expires_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (run_id),
    KEY idx_workflow_leases_exp (lease_state, lease_expires_at, run_id),
    KEY idx_workflow_leases_dispatch (dispatch_state, dispatch_expires_at, run_id),
    CONSTRAINT fk_wf_leases_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE,
    CONSTRAINT fk_wf_leases_runner FOREIGN KEY (runner_id) REFERENCES runners(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS concurrency_reservations (
    namespace VARCHAR(128) NOT NULL,
    scope_key VARCHAR(255) NOT NULL,
    group_name VARCHAR(128) NOT NULL,
    holder_invocation_id VARCHAR(64) NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    acquired_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (namespace, scope_key, group_name),
    KEY idx_concurrency_reservations_exp (expires_at),
    CONSTRAINT fk_concurrency_res_inv FOREIGN KEY (holder_invocation_id) REFERENCES workflow_invocations(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_run_outputs (
    run_id VARCHAR(64) NOT NULL,
    output_key VARCHAR(64) NOT NULL,
    output_value LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (run_id, output_key),
    CONSTRAINT fk_wf_outputs_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_run_logs (
    run_id VARCHAR(64) NOT NULL,
    seq BIGINT NOT NULL,
    stream VARCHAR(8) NOT NULL DEFAULT 'stdout',
    chunk LONGTEXT NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (run_id, seq),
    CONSTRAINT fk_wf_logs_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_run_artifacts (
    id VARCHAR(64) NOT NULL,
    account_id VARCHAR(64) NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    root_run_id VARCHAR(64) NOT NULL,
    attempt INT NOT NULL DEFAULT 1,
    folder VARCHAR(255) NOT NULL,
    name VARCHAR(128) NOT NULL,
    sha256 VARCHAR(64) NOT NULL,
    size_bytes BIGINT NOT NULL,
    confidential TINYINT(1) NOT NULL DEFAULT 1,
    state VARCHAR(16) NOT NULL DEFAULT 'staged',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_workflow_artifacts_run (run_id, attempt, name),
    KEY idx_workflow_artifacts_root (root_run_id, state),
    CONSTRAINT fk_wf_artifacts_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS staged_codeintel_uploads (
    id VARCHAR(64) NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    execution_epoch INT NOT NULL,
    slice_id VARCHAR(64) NOT NULL,
    commit_id VARCHAR(80) NOT NULL,
    path_prefix VARCHAR(255) NOT NULL DEFAULT '',
    indexer VARCHAR(64) NOT NULL DEFAULT '',
    object_key VARCHAR(255) NOT NULL,
    state VARCHAR(16) NOT NULL DEFAULT 'staged',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    KEY idx_staged_codeintel_run (run_id, execution_epoch, state),
    CONSTRAINT fk_staged_ci_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_caches (
    account_id VARCHAR(64) NOT NULL,
    folder VARCHAR(255) NOT NULL,
    cache_key VARCHAR(128) NOT NULL,
    runtime_arch VARCHAR(64) NOT NULL DEFAULT 'linux/amd64',
    sha256 VARCHAR(64) NOT NULL,
    size_bytes BIGINT NOT NULL,
    confidential TINYINT(1) NOT NULL DEFAULT 1,
    share_with_untrusted_read TINYINT(1) NOT NULL DEFAULT 0,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    expires_at DATETIME(6) NOT NULL,
    PRIMARY KEY (account_id, folder, cache_key, runtime_arch),
    KEY idx_workflow_caches_exp (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_evidence (
    id VARCHAR(64) NOT NULL,
    subject_id VARCHAR(64) NOT NULL,
    requirement_set_id VARCHAR(64) NULL,
    check_key VARCHAR(191) NOT NULL,
    evidence_kind VARCHAR(32) NOT NULL,
    reported_status VARCHAR(16) NOT NULL,
    conclusion VARCHAR(16) NOT NULL DEFAULT 'none',
    reason VARCHAR(48) NOT NULL DEFAULT 'none',
    invocation_id VARCHAR(64) NULL,
    run_id VARCHAR(64) NULL,
    execution_epoch INT NULL,
    summary LONGTEXT NOT NULL,
    details_url LONGTEXT NULL,
    annotations_json LONGTEXT NOT NULL,
    log_object_key VARCHAR(255) NULL,
    local_proof_json LONGTEXT NULL,
    evidence_fingerprint VARCHAR(80) NOT NULL DEFAULT '',
    reused_from_subject_id VARCHAR(64) NULL,
    actor_subject_id VARCHAR(64) NULL,
    override_reason LONGTEXT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id),
    KEY idx_check_evidence_subject (subject_id, check_key, created_at),
    KEY idx_check_evidence_fp (evidence_fingerprint),
    CONSTRAINT fk_check_ev_subj FOREIGN KEY (subject_id) REFERENCES validation_subjects(id) ON DELETE CASCADE,
    CONSTRAINT fk_check_ev_reqset FOREIGN KEY (requirement_set_id) REFERENCES check_requirement_sets(id) ON DELETE CASCADE,
    CONSTRAINT fk_check_ev_inv FOREIGN KEY (invocation_id) REFERENCES workflow_invocations(id),
    CONSTRAINT fk_check_ev_run FOREIGN KEY (run_id) REFERENCES workflow_runs(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS check_verdicts (
    requirement_set_id VARCHAR(64) NOT NULL,
    subject_id VARCHAR(64) NOT NULL,
    check_key VARCHAR(191) NOT NULL,
    status VARCHAR(16) NOT NULL,
    verdict_generation INT NOT NULL DEFAULT 1,
    active_evidence_id VARCHAR(64) NULL,
    override_evidence_id VARCHAR(64) NULL,
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (requirement_set_id, check_key),
    KEY idx_check_verdicts_subject (subject_id, check_key),
    CONSTRAINT fk_check_verd_reqset FOREIGN KEY (requirement_set_id) REFERENCES check_requirement_sets(id) ON DELETE CASCADE,
    CONSTRAINT fk_check_verd_subj FOREIGN KEY (subject_id) REFERENCES validation_subjects(id) ON DELETE CASCADE,
    CONSTRAINT fk_check_verd_ev FOREIGN KEY (active_evidence_id) REFERENCES check_evidence(id),
    CONSTRAINT fk_check_verd_ovr FOREIGN KEY (override_evidence_id) REFERENCES check_evidence(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE build_cache_snapshots ADD COLUMN confidential TINYINT(1) NOT NULL DEFAULT 1;
ALTER TABLE build_cache_snapshots ADD COLUMN share_with_untrusted_read TINYINT(1) NOT NULL DEFAULT 0;
