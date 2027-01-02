# Workflows & Checks Architecture (v2)

> **Core Principle:** **Workflows run. Checks gate.** (Supersedes `34_automations.md`.)

This document specifies Gitslice's unified Workflows & Checks platform architecture across YAML configuration (`version: 2`), protobuf/RPC contracts, portable multi-database persistence (PostgreSQL, MySQL 8.4+, TiDB), distributed execution, submit validation, self-hosted & hosted runners, CLI, MCP, and Web UI.

---

## 1. Conceptual Model

Gitslice retires `Automation` and `Trigger` completely and exposes **two orthogonal server primitives** (distinct from local workspace `hooks:` and coding-agent `agent:` hints):

1. **Workflow (`WorkflowDefinition` / `WorkflowRevision` / `WorkflowInvocation` / `WorkflowRun`):**
   The single server-side executable unit (CI tests, linters, external CI bridges, multi-step deploy pipelines, cron jobs, inbound webhooks, manual ops runbooks, BYOA coding agents). Every execution attempt produces a `WorkflowRun` (`wrun_<id>`, with `run_<id>` compatibility) with one log store, one artifact model, one lease/fencing protocol, and one `/runs/<run_id>` inspection view.
2. **Check (`ValidationSubject` / `CheckRequirementSet` / `CheckRequirement` / `CheckVerdict` / `CheckEvidence`):**
   A pure, versioned submit gate attached to a `ValidationSubject` (`patchset`, `speculative_batch`, or `merge_candidate`), backed by append-only `CheckEvidence` with strict provenance (`platform_execution`, `runner_execution`, `user_attestation`, `external_attestation`, `administrative_override`). Checks are **not** a second execution engine or log store.

### Five Non-Negotiable Invariants

1. **Distinct execution identities & epoch + lease fencing:** `WorkflowDefinition` -> immutable `WorkflowRevision` -> deduplicated `WorkflowInvocation` -> numbered `WorkflowRun` attempts (and child step executions via non-null `(invocation_id, parent_scope_id, scope_key, attempt)` uniqueness) -> revocable, epoch-fenced `WorkflowExecutionLease`.
2. **Single authorized producer per check & immutable evidence:** Every check uses a canonical folder-qualified key (`<rel_folder>/<name>`, or `<name>` at account root), declares exactly one producer (`workflow`, `steps.<id>`, `explicit`, or registered external namespace), and records append-only `CheckEvidence` with immutable `reported_status` and `evidence_kind`. Local `gs ci` uploads create `user_attestation` evidence only—never `WorkflowRun` records.
3. **Immutable requirement snapshots & atomic submit:** Every `ValidationSubject` captures a versioned `CheckRequirementSet` separating `applicability` (`applicable | not_applicable`) from execution `conclusion`. `check_verdicts` binds to `PRIMARY KEY (requirement_set_id, check_key)` so policy updates never inherit stale passing verdicts.
4. **Separated placement, environment, and authority:** `runs_on` (`hosted`, `pool`, `self_hosted`) never silently degrades across trust classes (`hosted` unavailable fails explicitly with `hosted_unavailable`). Privileged operations validate centrally minted, operation-scoped capability tokens; revoking a slice grant atomically revokes active leases and cancels bound runs.
5. **3-database portability & crash-safe scale-to-zero scheduling:** Zero PostgreSQL-only partial indexes, SQL `NULL` for all optional FKs, no nullable columns inside `UNIQUE` constraints, and a monotonic-sequence PK-fenced two-phase deadline alarm protocol (`scheduler_watermarks` + `scheduler_alarm_claims`) using `FOR SHARE` on PostgreSQL/MySQL 8.4+ and pessimistic `FOR UPDATE` on TiDB, with zero periodic DB queries when idle.

---

## 2. YAML Authoring Model (`version: 2`)

### 2.1 File Layout & Canonical Identifiers

- **`<folder>/.gitslice/config.yaml`** (`version: 2`): Folder policy (`owners`, `merge`, `cache` warm mounts, `hooks`, `agent`, `schemas`), shared folder workflow resources (`defaults:`, `services:`), **`checks:`** (syntactic sugar compiling 1:1 into a canonical `Workflow` with `on: { changeset: {} }`, `inherit_defaults: true`, `checkout: folder`, and `checks.<name>: { required: true, from: workflow }`), and **`review_flow:`** (syntactic sugar compiling 1:1 into a `lifecycle_scope: changeset` Dynamic DAG review-fix-land `Workflow`; see [47_dynamic_dag_workflows.md](47_dynamic_dag_workflows.md)). Legacy `automations:`, `.gitslice/automations/*.yaml`, and implicit `.gitslice/Dockerfile` auto-wiring are removed.
- **`<folder>/.gitslice/workflows/<name>.yaml`** (`version: 2`): Full workflows. Canonical IDs for workflows and checks are `<rel_folder>/<name>` (lowercase ASCII `[a-z0-9][a-z0-9._-]{0,63}` per segment, binary collation).
- **Standalone Templates (`//<account>/<dir>/<name>.yaml`, outside `.gitslice/`):** Explicit `version: 2` + `kind: template`. First-party templates live under `//gitslice/templates/*`. Supports transitive composition up to `max_template_depth = 4` with cycle detection, per-hop read/execute authorization (private cross-account templates unconditionally denied unless granted; public cross-account templates must be immutably pinned), caller-bounded security ceilings across the entire call graph, and separate template source vs. caller checkout roots.

### 2.2 Canonical Grammar, Placement & Inheritance

- **`runs_on:`** always sits directly on the Workflow, Step, or Template (never nested inside `bash:` or `agent:`):
  - `hosted`: isolated hosted runtime (`hosted_unavailable` if unconfigured; never falls back to self-hosted).
  - `pool` / `{ pool, labels }`: slice/account container runner pool (`container_sandbox` only; bare host forbidden).
  - `{ self_hosted: [label | @account/group | runner_id], host_exec: false|true }`: targeted self-hosted runners (`host_exec: true` forbidden for untrusted/contributor changeset CI; labels are scheduling selectors only).
- **Network & Egress:** `egress: offline | http-gate | direct` + `network: [hosts...]` (boolean `container.network` removed).
- **Execution Body (`oneof` directly on Workflow/Step/Template; no `action:` wrapper):** `bash` (`run` inline OR `script` relative path), `steps` (static linear or DAG via `needs:`, plus opt-in runtime `AppendSteps` within `dynamic:` revision ceilings — see [47_dynamic_dag_workflows.md](47_dynamic_dag_workflows.md)), `worker`, `http`, `agent`, `uses` (`+ with`), or orchestration server steps (`human_gate`, `wait_checks`, `land`). `runs_on: claimable` additionally allows interactive external harnesses to claim a DAG step using the same `WorkflowExecutionLease` and narrowed `write_paths` ephemeral key.
- **Lifecycle Scope (`lifecycle_scope:`):** Defaults to `patchset` (new patchsets supersede and cancel earlier runs). Multi-round orchestration workflows (such as review-fix-land) may opt into `lifecycle_scope: changeset` so patchsets pushed by child steps advance `active_patchset_id` within one root `WorkflowRun`, while external human pushes/comments follow `on_external_patchset` / `on_human_comment` (default `pause`).
- **Triggers (`on:`):** Parameterless shorthand list allowed only for parameterless triggers; `schedule` and `webhook` require structured maps. `required: true` checks require `on.changeset` (covering both created and updated patchsets) or `on.changeset.mirrored` with `mirror_required: true`. Shared `paths`/`changes`/`refs`/`filter` intersect with trigger-specific filters. Completion events (`workflow.completed`, `check.completed`) emit only on final logical invocation settlement (never previews or local attestations), propagate `trust_level = min(parent, producer)`, and block downstream privileged workflows when `trust_level != trusted`. Hard caps: `max_depth = 3`, `max_fanout = 32`, compile-time direct-cycle check.
- **Inheritance & Ceilings:** Folder `services:` are available by name across `checks:` and `.gitslice/workflows/*.yaml` with full container security validation (default-deny privileged, host mounts, container sockets, host networking, implicit secrets). Folder `defaults:` apply automatically to `checks:` and opt-in (`inherit_defaults: true`) to `.gitslice/workflows/*.yaml`:
  - `env`: key merge (`KEY: null` deletes).
  - `runs_on` / `container` / `runtime`: atomic replacement + trust re-validation.
  - `services` / `caches` / `warm_caches`: explicit replacement (`[]` clears).
  - `timeout`: `min(child, parent, folder_ceiling, platform_max)`.
  - `check.local_ci`: inherited from `defaults.check.local_ci` (default `review`).
  - `secrets` / `reveal` / `network` / `egress` / `capabilities`: never inherited from `defaults:`; workflow->step and caller->template enforce strict intersection ceilings.

---

## 3. Execution, Validation & Fencing Contracts

### 3.1 Structured Run Lifecycle

- `phase`: `queued | running | waiting | completed`
- `waiting_reason`: `none | runner_capacity | external_callback | pipeline_children | ci_approval | secret_approval | slice_grant | concurrency_slot | human_input | external_claim | checks_pending`
- `conclusion`: `none | success | failure | error | canceled | skipped | timed_out`
- `reason`: typed diagnostic code (`exit_nonzero`, `runner_lost`, `stale_epoch`, `grant_revoked`, `container_startup`, `container_lock_contention`, `hosted_unavailable`, `config_invalid`, `permission_denied`, `missing_required_report`, `dependency_failed`, `superseded`, `user_canceled`, `callback_timeout`, `transient_network`, `mirror_unavailable`)

### 3.2 Validation Subjects, Ownership, Evidence & Atomic Submit

- **`ValidationSubject`:** `patchset` (`ps:<cs>:<ps>`), `speculative_batch` (`batch:<slice>:<batch>:<gen>`), `merge_candidate` (`mc:<slice>:<cs>:<ps>:<base>`).
- **Evidence-kind reporting:**
  - `platform_execution` / `runner_execution`: validated via scoped run token `(subject_id, active_requirement_set_id, invocation_id, run_id, execution_epoch, check_key)` + active lease + current attempt against single producer (`workflow | steps.<id> | explicit`). Missing required explicit report on workflow success records `errored (missing_required_report)`.
  - `user_attestation`: uploaded via `UpdateChangeset.local_checks` (no `WorkflowRun` created; rejected on untrusted authors, sensitive CI edits, secret/self-hosted/hosted/unverified-service checks, non-container runtime, `local_ci: off`, digest mismatch, or tree mismatch). `local_ci: review` requires independent reviewer approval.
  - `external_attestation`: authorized external namespace principal.
  - `administrative_override`: account admin decision preserving failed evidence without canceling sibling checks.
- **Atomic Submit Transaction:** Locks `changesets` + `validation_subjects` (`FOR UPDATE`), verifies current patchset + active generation + `evaluation_status == 'ok'` + current policy commit + all required `applicable` checks satisfied in `active_requirement_set_id` + current approvals + path-head freshness before landing.
- **Semantic Evidence Fingerprint:** `sha256(result_tree_id, base_commit_id_if_base_sensitive, producer_revision_digest, resolved_event_inputs_json, resolved_service_image_digests, container_spec_digest, checkout_scope_hash, runner_trust_class, effective_security_policy_digest, invalidation_inputs_hash)`. Path-disjoint rebase reuse is disabled by default (`reuse_on_rebase: false`) and requires `base_sensitive == false` plus an explicit closed `dependency_paths:` manifest.

### 3.3 Distributed Transitions & PK-Fenced Deadline Scheduler

- **Mutually exclusive start transitions:** `execution_target = 'runner'` starts exclusively via Portable Claim Transaction; `execution_target = 'hosted'` starts exclusively via `StartRun`; `execution_target = 'server'` starts exclusively inside the Go engine; waiting callbacks reacquire leases via `StartCallback`.
- **Active-run fencing (all reads & writes):** Atomically checks `execution_epoch`, `phase IN ('running', 'waiting')`, active root/child attempt (`workflow_invocations.current_run_id == run_id` for root; `workflow_invocations.current_run_id == parent_run_id AND parent_run.phase == 'waiting' AND superseded_by_run_id IS NULL` for child), `lease_state == 'active' AND lease_expires_at > NOW()`, and active slice grant (`revoked_at IS NULL`).
- **Root vs. child retry, bounded auto-retry & cancellation:** `LaunchWorkflowForEvent` initializes `AttemptsUsed = 0` so `CreateRootRun` increments attempt 1 cleanly. On transient `infra_error` or `timed_out` completions matching `retry.on` (excluding deterministic non-retryable reasons `config_error`, `hosted_unavailable`, `assignment_error`, `invalid_working_dir`, `invalid_build_context`, `missing_agent_spec`, `grant_required`, `superseded`, `canceled_by_user`/`user_canceled`, and superseded subjects/patchsets), `WorkflowEngine.OnRunFinalized` schedules bounded exponential-backoff retries (5s–60s) via `ReplaceRootRun` or `RetryChildStep` before recording terminal verdicts or finalizing the invocation/pipeline, pre-arming scheduler alarms and dispatching due delayed retries in `HandleSchedulerTick`. Root replacement locks `workflow_invocations` + old root, atomically cancels all non-terminal children (`queued|running|waiting`) and revokes their leases, advances `current_run_id`. Child step retry locks `workflow_invocations` -> parent `workflow_runs`, preserves `current_run_id`, and advances only the child attempt (skipping superseded child runs when concluding the parent). Child creation locks `workflow_invocations` -> parent `workflow_runs` verifying `parent_run.phase == 'waiting'`.
- **Isolated concurrency namespaces:** `trusted`, `untrusted:<changeset_id>`, `preview:<changeset_id>` in `concurrency_reservations`.
- **Monotonic-sequence PK-fenced two-phase deadline scheduler:**
  - Tracks all 5 deadline sources (`lease_expires_at`, `dispatch_expires_at` for `claimed|dispatched`, `workflow_schedules.next_fire_at`, `workflow_runs.next_attempt_at`/`deadline`, `concurrency_reservations.expires_at`).
  - Phase 1: Writer pre-arms Doorbell DO (`POST /alarm/pending`), receiving monotonic `pending_seq` with `hold_until = DO_now + 20s` and incrementing `alarm_gen`.
  - Phase 2: Inside the DB commit transaction, writer checks `scheduler_watermarks.pruned_through_seq` (`FOR SHARE` on PostgreSQL/MySQL 8.4+; `BEGIN PESSIMISTIC` + `FOR UPDATE` on TiDB), aborts if `pending_seq <= pruned_through_seq`, and inserts `scheduler_alarm_claims(pending_seq, 'committed')`.
  - Phase 3: Post-commit `POST /alarm/resolve` increments `alarm_gen`, removes `pending_seq`, and arms `MIN(armed_wake_at, wake_at)`.
  - Phase 4: Tick fences expired holds as `'aborted'` (`ON CONFLICT DO NOTHING` / `INSERT IGNORE`) BEFORE scanning deadlines, performs bounded GC advancing `pruned_through_seq` under `FOR UPDATE`, and disarms DO only via CAS (`DO.alarm_gen == observed_gen`) when `armed_wake_at == NULL` AND `pending_holds` is empty.

---

## 4. Database, RPC, Infrastructure, CLI, MCP & Web Contracts

- **Portable Schema (PostgreSQL, MySQL 8.4+, TiDB):** `workflow_revisions`, `workflow_definitions`, `workflow_definition_triggers`, `workflow_definition_checks`, `workflow_definition_problems`, `workflow_schedules`, `workflow_inbound_webhooks`, `workflow_slice_grants`, `workflow_events`, `workflow_event_dedupes` (time-bucket-free stable dedupe key), `scheduler_watermarks`, `scheduler_alarm_claims`, `workflow_invocations`, `workflow_runs`, `workflow_execution_leases`, `concurrency_reservations`, `workflow_run_outputs`, `workflow_run_logs`, `workflow_run_artifacts`, `staged_codeintel_uploads` (promoted ONLY on fenced `success`), `workflow_caches`, `validation_subjects`, `check_requirement_sets`, `check_requirements`, `check_verdicts`, `check_evidence`, `patchset_secret_allowances`, `patchset_ci_allowances`, `runners`, `account_runner_pools`, `slice_runner_pools`, `runner_slice_exposures`, `build_cache_snapshots`.
- **RPC Services:** `WorkflowService`, `CheckService`, `WorkflowRunService`, `RunnerService`, `NotificationService` (with multi-run `log_after_seq`, `after_seq + 1 < min_retained_seq` `run.log.gap` frames, and uniform 4-tier authz projections + server-computed `allowed_actions` on all read RPCs).
- **Infrastructure Preserved:** Unified `RunnerService.Connect` (registration, idle auto-upgrade, sequenced `daemon_checks_outbox` + `RunAck`, `runner-events.sock`, `gs ci` capacity-slot delegation), capacity-aware Cloudflare Doorbell, immutable base + per-run writable CoW materializer, confidentiality-tiered caches & artifacts, `workers/workflow-dispatch` with generated Connect TS client + `Gate`, `gs-run` helper CLI, `gs workflow`/`gs wf`, `gs cs checks|allow-secrets|approve-ci`, 7 safety-gated MCP tools (`idempotency_key`, server-enforced `require_human`, two-step `confirm_token`), and single-view Web UI (`RunDetailPage`, `ChangesetChecksPanel`, Slice `Workflows` tab, Slice Grants & Template Inspector).

---

## 5. Release-Blocking Acceptance Matrix

Implementation is complete only when all 24 release-blocking scenarios pass across PostgreSQL, MySQL 8.4+, and TiDB and across 6 representative hosted project archetypes (small library, large monorepo with colliding check names, public contributor fork, private deployment repo, external-CI-only repo, self-hosted without Cloudflare):
1. Simultaneous runner claims -> single `(run_id, execution_epoch)` authority.
2. Stale runner finish after lease reassignment or cancellation -> rejected atomically.
3. Pipeline parent succeeds after child step check fails -> step check remains failed.
4. Unrelated workflow reports required check -> rejected.
5. Patchset superseded mid-run -> old subject finalized; no verdict written to newer subject; old run canceled.
6. Required workflow removed/renamed during evaluation -> snapshotted requirement preserved; re-eval never inherits stale verdicts.
7. Local `gs ci` proof with matching Dockerfile hash but wrong tree/scope -> rejected; no server authority.
8. `runs_on: hosted` when hosted dispatcher unavailable -> `hosted_unavailable`; zero fallback to self-hosted.
9. Template/service/secret/placement change or mid-run slice grant revocation -> invalidates grant, revokes leases, cancels runs, cuts off reads & writes.
10. Preview or failing run uploads SCIP / writes cache/check -> preview denied by token; failing staged SCIP discarded.
11. Speculative land batch membership/base changes mid-validation -> old batch subject invalidated; never leaks to patchsets.
12. Regeneration returns unauthorized file or symlink -> entire writeback rejected atomically.
13. Duplicate webhook or cron delivery across any timestamp boundary -> single `WorkflowInvocation`.
14. Auto flake retry, lease recovery, and manual rerun race -> single winner via `workflow_invocations` lock.
15. Concurrent manual reruns -> deterministic `current_run_id` and supersession chain.
16. External callback arrives after cancellation -> no state mutation; token invalidated.
17. Runner disconnects mid-log -> contiguous replay via `RunAck`/`seq` + `run.log.gap` when truncated.
18. Doorbell rings with no active sockets -> eligible runner wakes/provisions; zero scale-up for waiting parents.
19. Idle platform with active deadlines -> 5-source deadline scheduler wakes & recovers across restart/scale-to-zero.
20. Tick fires after `POST /alarm/pending` and before DB commit -> unexpired hold prevents disarm.
21. `/alarm/resolve` runs between tick scan and DO reconciliation, or writer stalls past `hold_until` -> `alarm_gen` fences stale tick; stalled writer hits PK abort.
22. Stalled writer resumes after `scheduler_alarm_claims` GC -> watermark lock (`FOR SHARE` on PG/MySQL; pessimistic `FOR UPDATE` on TiDB) aborts unconditionally.
23. Platform completely idle -> zero periodic database queries.
24. Shared tree concurrency & cache confidentiality -> isolated writable CoW workspaces, no cross-tenant blob oracle, untrusted fork blocked from confidential caches & trusted writes; identical contention results across PostgreSQL, MySQL 8.4+, and TiDB.
