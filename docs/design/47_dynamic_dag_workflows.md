# 47. Dynamic DAG Workflows & Multi-Agent Orchestration

## Overview & Scope

Gitslice extends its unified **Workflow** primitive ([34_workflows_and_checks.md](34_workflows_and_checks.md)) from a static linear list of steps into a **Dynamic DAG** that agents and evaluators can extend programmatically at runtime—while exposing a concise, high-level product interface so normal teams never hand-author low-level DAG plumbing.

Rather than introducing a parallel orchestration subsystem ("workstreams") or maintaining a separate sidecar state machine for review loops (`ChangesetReviewLoop` driving disconnected top-level workflows), every multi-agent workflow—review-fix-land pipelines, parallel cross-model reviewers, and multi-agent feature decomposition—runs as **one auditable root `WorkflowRun` (`wrun_<id>`)**:

- **Declarative sugar first, full DAG underneath:** Following the same design pattern as `.gitslice/config.yaml` `checks:` sugar, teams enable multi-agent review-fix-land in ~10 lines via **`review_flow:`** with progressive-trust modes (`review_only` | `review_and_fix` [default] | `review_fix_and_land`). Gitslice compiles `review_flow:` 1:1 into a canonical `lifecycle_scope: changeset` Dynamic DAG `Workflow`. Power users and planner agents can also author explicit `needs:` DAGs and call `AppendSteps` directly.
- **Static & dynamic DAG graphs (`needs:` + `AppendSteps`):** Steps declare explicit dependencies (`needs: [step_a, step_b]`) for parallel fan-out and barrier fan-in. Any authorized running step or external CLI/MCP caller can programmatically append new DAG nodes onto an active root `WorkflowRun` strictly within the parent `WorkflowRevision`'s declared security and budget ceilings.
- **Changeset-scoped lifecycle (`lifecycle_scope: changeset`):** Multi-round orchestration workflows bind to a **changeset across patchsets (`v1 -> v2 -> v3`)** so a child fixer step pushing `v2` advances the workflow cleanly instead of canceling its own root run, while `lifecycle_scope: patchset` CI checks retain strict per-patchset supersession.
- **First-class economic & human guardrails:** Root runs enforce real resource budgets (`max_total_agent_turns`, `max_wall_time`, optional `max_estimated_cost_usd`) plus trivial-diff bypasses (`min_changed_lines`, `ignore_paths`). Hitting a budget, disagreement, or approval gate pauses cleanly into a `human_gate` surfaced directly on the **Changeset page (`/cs/<id>`)** and unified **Inbox**—never burying human actions inside `/runs/<id>`.
- **Unified audit, per-step retry, context discipline & SCIP alerts:** Every round, parallel worker, reviewer verdict, human decision, and land attempt shares one `/runs/<root_id>` graph with per-step retry (`RetryChildStep` / `gs wf rerun`), atomic cascading cancellation (`CancelRun`), deterministic `.gs/run-context/` bundles, and automatic SCIP `scip.impact_overlap` alerts over `WatchEvents` / `~/.gitslice/runner-events.sock`.

### Why Extend `Workflow` Instead of Adding a Separate Subsystem

| Existing `WorkflowEngine` Primitive | Reused Directly for Multi-Agent Orchestration |
| --- | --- |
| `WorkflowRevision` + `WorkflowSliceGrant` | Immutable, human-approved security and budget ceiling for dynamic child steps (zero privilege escalation). |
| `WorkflowAgentAction` + ephemeral child `api_keys` | Per-step `write_paths`, `max_changesets`, `harness`, `model`, and automatic key revocation on step completion/cancel (`revokeEphemeralAgentKeyForRun`). |
| `WorkflowExecutionLease` + `execution_epoch` | Atomic claim/fencing for headless runner pools and optional interactive `runs_on: claimable` harnesses. |
| `RetryChildStep` + `ReplaceRootRun` | Bounded auto-retry and 1-click single-step retry (`gs wf rerun --step <id>`) without re-running completed rounds. |
| PK-fenced 5-source Doorbell deadline scheduler | Crash-safe, scale-to-zero timeouts, budget deadlines, and retry backoffs with zero idle DB queries (`server/internal/activity`). |
| `workflow_run_logs`, `workflow_run_outputs`, `workflow_run_artifacts`, `/runs/<id>` | One audit trail, one log stream (`log_after_seq`), and one deep DAG inspector across CI, review loops, and agent teams. |

### Committed Definitions vs. Server-Managed Runtime Graph

Dynamic DAG Workflows preserve the separation between declarative repository policy and runtime execution state:

- **Committed in the repo (`.gitslice/config.yaml` `review_flow:`, `.gitslice/workflows/*.yaml`, `//gitslice/templates/*`, optional `docs/plans/*.md`):** High-level review policies, static DAG definitions, dynamic security/budget ceilings (`dynamic:`), and reusable orchestration templates (`//gitslice/templates/multi-agent-review@v1`). Edits require `.gitslice/**` owner approval ([36_multi_agent_collaboration.md](36_multi_agent_collaboration.md)).
- **Server-managed runtime state (SQL + `domain_events`):** Dynamically appended DAG nodes (`workflow_run_steps`), dependency edges, live step transitions, execution leases, the run `scratchpad` (`workflow_run_scratchpads`), run timeline/alerts (`workflow_run_events`), and human-gate resolutions. Keeping runtime state off the Git tree prevents commit-log noise, follower-PR floods, and self-edited policy escalation while maintaining a complete append-only audit trail.

---

## Product Surface & Authoring Model (`proto/config/v2/`)

### 1. High-Level `review_flow:` Sugar in `.gitslice/config.yaml` (Primary Entry Point)

Most teams want auditable, cross-model review-fix-land without writing low-level DAG steps. Just as `checks:` in `.gitslice/config.yaml` compiles 1:1 into a canonical `Workflow`, `review_flow:` compiles 1:1 into a `lifecycle_scope: changeset` Dynamic DAG `Workflow` backed by `//gitslice/templates/multi-agent-review@v1`:

```yaml
version: 2
review_flow:
  mode: review_and_fix              # review_only | review_and_fix (default) | review_fix_and_land
  reviewers:
    - harness: codex
      model: gpt-5.4
      runs_on: { self_hosted: [review-runners] }
    - harness: claude
      model: claude-opus-4-6
      focus: "security, concurrency, and edge cases"
      runs_on: { self_hosted: [review-runners] }
  fixer:
    harness: claude
    model: neon-2.5-pro
    runs_on: { self_hosted: [builder-runners] }
  skip:
    min_changed_lines: 5            # fast-path trivial edits without burning multi-model reviews
    ignore_paths: ["**/*.md", "docs/**"]
  budgets:
    max_rounds: 5
    max_total_agent_turns: 80
    max_wall_time: 45m
    max_estimated_cost_usd: 15.00   # optional soft ceiling -> pauses at human_gate (budget_exceeded)
```

**Progressive-trust modes:**
- **`review_only`:** Waits for CI, runs configured reviewers in parallel, posts structured `p0..nit` review threads + verdicts, and stops for the human.
- **`review_and_fix` (default):** Iterates parallel reviewers ↔ fixer up to budget caps until blocking threads resolve and `owners.agent_approval` gates pass, then pauses at a `human_gate` (`converged`) for 1-click **Approve & Land** on `/cs/<id>`.
- **`review_fix_and_land`:** Same loop, ending with a `land` step that enqueues `EnqueueLand` automatically once all `owners:`, `agent_approval`, and `CheckRequirementSet` gates pass (still falling back to `human_gate` if any human approval rule remains unsatisfied).

### 2. Full Dynamic DAG Grammar (`WorkflowFile` & `StepSpec`)

For custom multi-agent pipelines (such as parallel feature fan-out or custom evaluators), `WorkflowFile` and `StepSpec` expose four backward-compatible primitives:

1. **DAG dependencies on `StepSpec` (`needs:`):**
   - `repeated string needs`: list of sibling step IDs that must settle before this step becomes runnable.
   - **Backward compatibility:** When every step in `steps:` omits `needs`, step `i` implicitly depends on step `i - 1`, preserving exact linear pipeline semantics.
   - **Parallel fan-out & fan-in:** Steps with `needs: []` start in parallel as soon as the root run enters `phase = 'waiting'`; a downstream step with `needs: [a, b]` starts once both `a` and `b` reach a terminal conclusion satisfying its `condition` (default: all dependencies `success` or `skipped`).
2. **Dynamic append & budget ceilings on `WorkflowFile` (`dynamic:`):**
   ```yaml
   version: 2
   lifecycle_scope: changeset          # "patchset" (default) | "changeset"
   on_external_patchset: pause         # "pause" | "supersede" | "continue" (changeset scope only)
   on_human_comment: pause             # "pause" | "continue" (changeset scope only)
   dynamic:
     enabled: true
     max_nodes: 32                     # hard structural cap on static + appended steps per root run
     max_depth: 12                     # hard cap on longest DAG path
     max_rounds: 5                     # ceiling exposed to review/fix evaluators
     max_total_agent_turns: 80         # cumulative agent turns across all child steps in root run
     max_wall_time: 45m                # wall-clock budget for active root run
     max_estimated_cost_usd: 15.00     # optional cost cap (pauses into human_gate on breach)
     allowed_actions: [agent, bash, human_gate, wait_checks, land]
     allowed_models: []                # optional allowlist; empty inherits account/runner policy
     write_paths_ceiling: ["**"]       # appended agent write_paths must be a strict subset
     require_disjoint_writers: true    # serialize or reject overlapping parallel write_paths
   ```
   When `dynamic.enabled` is omitted or `false`, `AppendSteps` returns `codes.FailedPrecondition`.
3. **Built-in orchestration step bodies on `ExecutionBody` (`oneof`):**
   - `human_gate`: pauses *only* this node (`phase = 'waiting'`, `waiting_reason = 'human_input'`) with a structured `question`, optional `options`, and `reason` (`converged | max_rounds | disagreement | budget_exceeded | human_takeover | decision`). Emits an escalation-category inbox notification (`escalations_only` compatible, [46_multi_agent_review_loops.md](46_multi_agent_review_loops.md)). Sibling parallel branches continue running.
   - `wait_checks`: server-executed barrier (`waiting_reason = 'checks_pending'`) that waits on the active patchset's `CheckRequirementSet` and completes with `success` or `failure` plus structured check summary outputs—zero polling.
   - `land`: server-executed action that validates readiness (`CheckRequirementSet` + `owners:` + `agent_approval` + `require_resolved_p0_p1` + `block_on_changes_requested`) and enqueues `EnqueueLand` on the workflow's changeset. Never bypasses submit validation; returns structured `blocked_reason` output if any gate is unsatisfied.
4. **Optional interactive external worker placement (`runs_on: claimable`):**
   - Power-user escape hatch for hybrid local + cloud teams: sets `execution_target = 'external_claim'` and `waiting_reason = 'external_claim'` until an authenticated human or local coding harness (Claude Code, Codex, Antigravity, OpenCode, River Pilot, T3 Code) atomically claims the step via `gs wf claim <root_run_id>/<step_id>` (or MCP `workflow_claim_step`), acquiring the standard `WorkflowExecutionLease` and narrowed `write_paths` ephemeral key.

---

## Portable Runtime Graph Schema (`server/postgres/migrations*/`)

`workflow_revisions.compiled_spec_json` remains **strictly immutable**. Multi-step and dynamic root `WorkflowRun`s materialize their executable graph, working scratchpad, and timeline into three portable tables (PostgreSQL, MySQL 8.4+, TiDB — zero partial indexes, no nullable columns inside `UNIQUE` constraints):

```sql
-- Materialized static + dynamically appended nodes for one root WorkflowRun.
workflow_run_steps (
  root_run_id          TEXT NOT NULL,
  step_id              TEXT NOT NULL,      -- unique ASCII slug within root_run_id (e.g. "review-r1-gpt", "fix-r1", "land")
  ordinal              INTEGER NOT NULL,   -- insertion order for deterministic UI rendering
  origin               TEXT NOT NULL,      -- "static" | "dynamic"
  appended_by_run_id   TEXT NOT NULL DEFAULT '', -- child run that called AppendSteps (empty for static/external)
  appended_by_subject  TEXT NOT NULL DEFAULT '', -- actor subject_id for full audit attribution
  appended_by_epoch    BIGINT NOT NULL DEFAULT 0,
  step_spec_json       TEXT NOT NULL,      -- validated, ceiling-checked CompiledStep JSON
  context_spec_json    TEXT NOT NULL DEFAULT '{}', -- declarative context bundle & context.mode spec
  depends_on_json      TEXT NOT NULL,      -- JSON array of upstream step_ids in root_run_id
  write_paths_json     TEXT NOT NULL,      -- canonicalized slice-relative globs (for disjointness checks)
  base_step_id         TEXT NOT NULL DEFAULT '', -- optional upstream step whose changeset becomes --base
  changeset_id         TEXT NOT NULL DEFAULT '', -- changeset produced or acted on by this step
  patchset_id          TEXT NOT NULL DEFAULT '', -- patchset evaluated or produced by this step
  current_child_run_id TEXT NOT NULL DEFAULT '', -- active WorkflowRun attempt for this step
  phase                TEXT NOT NULL,      -- pending | ready | queued | running | waiting | completed
  conclusion           TEXT NOT NULL DEFAULT '', -- success | failure | error | canceled | skipped | timed_out
  depth                INTEGER NOT NULL DEFAULT 0, -- cached DAG depth for O(1) max_depth enforcement
  agent_turns_used     INTEGER NOT NULL DEFAULT 0, -- reported agent turns for budget rollup
  estimated_cost_micros BIGINT NOT NULL DEFAULT 0, -- optional USD micro-cents rollup
  created_at           TIMESTAMP NOT NULL,
  updated_at           TIMESTAMP NOT NULL,
  PRIMARY KEY (root_run_id, step_id)
);

-- Single CAS-revision-checked working scratchpad & standing orders for one root WorkflowRun.
workflow_run_scratchpads (
  root_run_id          TEXT PRIMARY KEY,
  standing_orders_md   TEXT NOT NULL DEFAULT '', -- immutable/human-updated run-wide constraints inherited by all steps
  spec_path            TEXT NOT NULL DEFAULT '', -- optional committed plan/spec path
  spec_commit_id       TEXT NOT NULL DEFAULT '', -- landed commit pinning spec_path
  scratchpad_md        TEXT NOT NULL DEFAULT '', -- bounded (<= 16 KiB) working memory: invariants, rejected approaches, contracts
  revision             BIGINT NOT NULL DEFAULT 1, -- optimistic CAS counter (expected_revision on update)
  updated_by_subject   TEXT NOT NULL DEFAULT '',
  updated_by_step_id   TEXT NOT NULL DEFAULT '',
  updated_at           TIMESTAMP NOT NULL
);

-- Append-only system timeline & structured alert feed for one root WorkflowRun.
workflow_run_events (
  id                   TEXT PRIMARY KEY,   -- wre_<hex>
  root_run_id          TEXT NOT NULL,
  seq                  BIGINT NOT NULL,    -- monotonic per-root-run sequence
  step_id              TEXT NOT NULL DEFAULT '',
  child_run_id         TEXT NOT NULL DEFAULT '',
  kind                 TEXT NOT NULL,      -- step.appended | scratchpad.updated | human_gate.opened | human_gate.resolved | budget.exceeded | scip.impact_overlap | patchset.advanced | step.stalled | mention
  actor_subject_id     TEXT NOT NULL,      -- subject_id or "system:gitslice"
  mentions_json        TEXT NOT NULL DEFAULT '[]', -- ["@step_id", "@username"]
  refs_json            TEXT NOT NULL DEFAULT '[]', -- verbatim refs: cs:<id>#v<n>, run:<id>, conv:<id>#<turn>, wre:<seq>
  body_markdown        TEXT NOT NULL DEFAULT '',
  dedupe_key           TEXT NOT NULL DEFAULT '',
  created_at           TIMESTAMP NOT NULL,
  UNIQUE (root_run_id, seq)
);
```

`workflow_runs` adds lightweight root-run tracking columns:
- `lifecycle_scope TEXT NOT NULL DEFAULT 'patchset'` (`patchset` | `changeset`)
- `active_patchset_id TEXT NOT NULL DEFAULT ''` (tracks the current patchset across rounds for `changeset`-scoped runs)

---

## Core Engine Mechanics

### 1. DAG Scheduling, Budgets & Advancement (`WorkflowEngine`)

`advancePipelineOnChildComplete` (`server/service/workflow_engine_finalize.go`) generalizes from index-based progression (`nextIdx := curStepIdx + 1`) to a transactional DAG evaluator (`advanceDAGOnStepSettled`):

1. Lock `workflow_invocations` -> root `workflow_runs` (`FOR UPDATE`), ensuring single-writer serialization with `AppendSteps`, `RetryChildStep`, and `CancelRun`.
2. Update the settled step's `workflow_run_steps.(phase, conclusion, patchset_id, changeset_id, agent_turns_used, estimated_cost_micros)`.
3. **Budget gate:** Sum cumulative `agent_turns_used`, elapsed active wall time, and `estimated_cost_micros` across `root_run_id`. If any configured `budgets:` / `dynamic:` ceiling is exceeded before launching another agent step, append a `human_gate` (`reason: budget_exceeded`, preserving all work produced so far) and emit a `budget.exceeded` event rather than hard-failing the run.
4. Scan all `pending` steps in `workflow_run_steps` for `root_run_id`:
   - If every `dep` in `depends_on_json` is `completed`:
     - Evaluate `step.condition` against upstream conclusions and `workflow_run_outputs` (for example `steps.evaluate-r1.outputs.decision == 'fix'`).
     - If the condition evaluates false (or an upstream dependency failed without `continue_on_error` and the condition does not handle failure), mark the step `completed / skipped` and iterate to propagate skips transitively.
     - Otherwise, check disjointness if `dynamic.require_disjoint_writers` is enabled: if an active (`queued | running | waiting`) sibling step holds overlapping `write_paths`, leave the step `ready` until the conflicting writer completes; otherwise transition it to `queued` and launch its child `WorkflowRun` (fanning out all simultaneously runnable steps in parallel).
5. **Root completion:** When zero steps remain in `pending | ready | queued | running | waiting`, compute the root conclusion from active non-superseded leaf/required step conclusions, call `FinishRunAndPromoteStaged`, and invoke `OnRunFinalized`.

### 2. Programmatic Dynamic Node Appending (`AppendSteps`)

Two RPC entry points write through one shared validation & persistence boundary (`WorkflowEngine.AppendDAGSteps`):

- **`WorkflowRunService.AppendSteps`** (in-workflow callers — agents, bash scripts via `gs-run`, or hosted workers): authenticated strictly with the child step's epoch- and lease-fenced run capability token. The server verifies active lease, current epoch, `root_run.phase == 'waiting'`, and `dynamic.enabled == true`.
- **`WorkflowService.AppendRunSteps`** (external coordinators via CLI `gs wf append` or MCP `workflow_append_steps`): authenticated as a user/agent with `authz.ActionPropose` on the workflow's slice (plus controller/admin checks when appending to another subject's run).

Inside one transaction locking `workflow_invocations` -> root `workflow_runs`:

1. **Idempotency:** Caller passes an `idempotency_key` (or unique `step_id`s); retrying the same `(root_run_id, step_id)` with an identical spec returns the existing node rather than duplicating work.
2. **DAG & budget validation (`contracts/workflowspec`):** Reject duplicate `step_id`s with mismatched specs, missing `needs` targets, or cycles (appended nodes may only depend on already-existing nodes or earlier nodes in the same batch). Enforce `total_nodes <= dynamic.max_nodes` and `node.depth <= dynamic.max_depth`.
3. **Ceiling enforcement (fail-closed):**
   - `action` must be in `dynamic.allowed_actions`.
   - `agent.write_paths` must lie strictly inside `min(slice_paths, workflow.dynamic.write_paths_ceiling, caller_lease_write_paths)`.
   - `agent.role` cannot exceed `min(workflow_role, caller_role)`.
   - `secrets`, `network`, `egress`, `capabilities`, and `timeout` enforce strict intersection ceilings against the parent `WorkflowRevision` ([34_workflows_and_checks.md](34_workflows_and_checks.md) §2.2).
   - If the workflow's `WorkflowSliceGrant` is revoked, `AppendSteps` fails immediately with `codes.PermissionDenied`.
4. **Audit & immediate scheduling:** Insert rows into `workflow_run_steps`, append a `step.appended` event to `workflow_run_events` (and `domain_events` via `eventbus.Bus.RecordTx`), and immediately invoke `advanceDAGOnStepSettled` so ready appended nodes launch right away.

### 3. `lifecycle_scope: changeset` & Patchset Supersession

To support multi-round review-fix-land workflows without weakening CI check isolation:

- **`lifecycle_scope: patchset` (default for all CI checks):** Unchanged. Pushing patchset `v2` calls `CancelOpenRunsForChangesetBeforePatchset` and supersedes all `v1` runs and `ValidationSubject`s.
- **`lifecycle_scope: changeset`:**
  - At most one active root invocation per `(workflow_id, changeset_id)` (enforced via `concurrency_group: "cs:${{ event.changeset_id }}"`).
  - **Internal patchset push:** When a child step inside this root run pushes `v2` using its ephemeral step key (whose `workflow_run_id` belongs to `root_run_id`), `CancelOpenRunsForChangeset` **exempts** `root_run_id` and its non-obsolete siblings, updates `root_run.active_patchset_id = v2`, appends a `patchset.advanced` event, and lets `v2`'s own `scope: patchset` CI checks run cleanly in parallel.
  - **External human push or comment:** When a human (or external agent outside `root_run_id`) pushes a new patchset or posts a review comment on the changeset, `WorkflowEngine` applies `on_external_patchset` / `on_human_comment`:
    - `pause` (default): cancels in-flight agent child steps (revoking their ephemeral keys so they cannot fight human edits), appends a `human_gate` step (`reason: human_takeover`), and surfaces the pause card on `/cs/<id>` and the Inbox.
    - `supersede`: cancels the entire root run and starts a fresh invocation on the new patchset.
  - **Check verdict isolation invariant:** A `lifecycle_scope: changeset` workflow never writes a `CheckVerdict` against a superseded `ValidationSubject`; any check verdict it owns targets `active_patchset_id`'s current `CheckRequirementSet` only.

### 4. Stacked Changesets & SCIP Semantic Overlap Alerts

When a DAG workflow orchestrates multi-agent feature work across multiple changesets on one slice:

- **DAG-to-stack wiring (`base_step_id`):** A step can declare `base_step: schema` (defaulting to its single upstream writer dependency when both target different changesets). When `webhooks` starts, Gitslice passes `--base <schema.changeset_id>` so `webhooks` stacks optimistically onto `schema`'s open changeset without waiting serially on CI.
- **SCIP overlap alerts:** Whenever a child agent step uploads a new patchset, an asynchronous pass invokes `CodeIntelService.AnalyzeChangesetImpact` ([06_indexing.md](06_indexing.md)) against open changesets bound to sibling active steps of the same `root_run_id`. Any signature break or symbol-reference overlap appends a deduplicated `scip.impact_overlap` event to `workflow_run_events` mentioning `@<affected-step-id>` with verbatim `cs:<id>#v<n>` refs, delivered immediately via `WatchEvents` (`run:<root_run_id>`) and `~/.gitslice/runner-events.sock`.

### 5. Unifying Multi-Agent Review-Fix-Land Flows

With Dynamic DAG Workflows, the multi-agent review loop ([46_multi_agent_review_loops.md](46_multi_agent_review_loops.md)) runs on **one changeset-scoped Dynamic DAG `WorkflowRun`** compiled from `review_flow:` (or authored explicitly via `uses: //gitslice/templates/multi-agent-review@v1`):

- **Parallel reviewers without races:** Configured reviewers (`gpt-5.4`, `claude-opus-4-6`) fan out concurrently after `wait_checks` and join cleanly at `evaluate-r<N>` before any fixer spawns.
- **Per-step retry on transient failures:** If one reviewer hits a runner disconnect, rate limit, or timeout, `RetryChildStep` retries *only* that reviewer with exponential backoff—or an engineer clicks **Retry step** on `/cs/<id>` (`gs wf rerun <wrun_...> --step review-r1-gpt`) without re-running sibling reviewers or earlier rounds.
- **Retiring `ChangesetReviewLoop`:** `gs cs loop start | pause | resume` become thin facades over `TriggerWorkflow`, `CancelRun` / `human_gate` pause, and `ResolveHumanGate` on the changeset's active review workflow run, allowing the standalone `changeset_review_loops` sidecar state machine (`server/service/review_loop.go`) to be retired while retaining all review-thread, `review-context`, escalations-only notification, and `owners.agent_approval` capabilities.

---

## Context & Memory Model

Because Gitslice is intentionally harness-agnostic, context engineering splits cleanly across two layers:

- **Intra-step context** (per-turn compaction, tool-result truncation, and provider-native KV-cache breakpoints inside one agent's turn loop) belongs to the **coding harness** (Claude Code, Codex, Antigravity, OpenCode, River Pilot).
- **Inter-step context** (what crosses across Planner -> Parallel Workers -> Reviewers -> Fixers -> Retries -> Next Rounds across different models and harnesses) belongs to **Gitslice**.

### 1. Strict State-Channel Ownership (No Duplicate State)

To prevent agents from splitting or duplicating context across overlapping APIs, each channel has one unambiguous responsibility:

| Channel | Owner & Purpose | Never Used For |
| --- | --- | --- |
| **Changeset Review Threads** (`ReviewThread`) | All code-level review findings (`p0..nit`, `repro_patch`, `open -> addressed -> resolved`). | General workflow planning or non-code status chatter. |
| **Step Outputs** (`workflow_run_outputs`) | Small machine-readable KV handoffs (`decision`, `changeset_id`, `summary`) evaluated by `needs:` conditions and evaluators. | Long-form prose or raw logs. |
| **Run Scratchpad** (`workflow_run_scratchpads`, <= 16 KiB CAS) | Single shared human/agent working memory for run-wide invariants, rejected approaches, and agreed interface contracts (plus immutable `standing_orders_md`). | Raw build logs or per-line code review comments. |
| **Run Timeline** (`workflow_run_events`) | System-generated audit events (`step.appended`, `scip.impact_overlap`, `budget.exceeded`, `human_gate.*`) and explicit cross-step `@mention` alerts with verbatim `refs`. | Casual agent chat or duplicating review thread prose. |

### 2. Declarative Step `context:` Bundles & Handle-Based Offloading

Instead of stuffing giant blobs into `prompt`, `StepSpec` and `AppendSteps` accept a declarative `context:` block:

```yaml
context:
  mode: fresh                       # fresh (default) | handoff_summary | resume_session
  from_steps: [evaluate-r1, schema] # include structured outputs from named upstream steps
  refs: ["cs:92bad78d8c#v2", "run:wrun_abc123"] # resolve verbatim artifact metadata/excerpts
  include_review_context: true      # inject compact GetChangesetReviewContext + interdiff
  include_failure_digest_from: [wait-ci-r1]     # bounded `gs wf logs --failures` stanzas + handle
  max_bytes: 65536                  # hard ceiling per materialized bundle
```

Before launching a child step, Gitslice materializes a compact, size-budgeted **`.gs/run-context/`** directory inside the step's workspace (excluded from `gs status` / changeset diffs, like `.gs/ancestor-guides/`):

- **Bounded previews + handles (never raw 200 KiB stdout):** Failed checks and upstream runs contribute only structured failure stanzas (`gs wf logs --failures` tail) plus a `run:<id>` handle so the agent pages full logs via `gs wf logs` or MCP `get_run_logs` only when needed.
- **Verbatim artifact resolution:** Cited `cs:<id>#v<n>`, `conv:<cs>#<turn>`, and `wre:<seq>` refs are materialized verbatim with author attribution and timestamps to eliminate "game of telephone" drift.
- **Natural "Roll" on retry and next round:** Every `RetryChildStep` attempt and every new round (`fix-r2`, `review-r2`) starts clean from **live ground truth** (`active_patchset_id`, interdiff since last review, open blocking threads, current `scratchpad_md`, and compact failure digest) rather than carrying forward a polluted transcript.

### 3. Cross-Step Conversation Modes (`context.mode`) & Prefix Stability

Gitslice's scrubbed, scoped patchset conversations (`gs push --attach-conversation`, [16_bring_your_own_agent.md](16_bring_your_own_agent.md)) integrate via `AgentSpec.context.mode`:

- **`fresh` (default):** Clean slate seeded only with `.gs/run-context/` (default for disjoint parallel workers and independent adversarial reviewers).
- **`handoff_summary`:** Appends a bounded structured summary plus verbatim `conv:<cs>#<turn>` pointers from an upstream step's attached conversation so a fixer understands *why* a design choice was made without loading 100k tokens.
- **`resume_session` (optional):** Same-harness continuation (for example, re-waking the same reviewer on `v2` with only the interdiff appended); degrades cleanly to `fresh` + `handoff_summary` if the harness or model changes.

To help harnesses preserve provider KV caches, `.gs/run-context/` files render in a **strictly deterministic, append-only order** with zero wall-clock timestamps in static headers:
`00-standing-orders.md` -> `01-spec.md` -> `02-scratchpad.md` -> `03-upstream-outputs.json` -> `04-round-<N>-delta.md`.

### 4. Cross-Run Institutional Memory (Repo-Native "Dreaming")

Long-term memory across unrelated runs lives in versioned repository files (`AGENTS.md`, `.gitslice/config.yaml`) rather than per-machine SQLite stores. Scheduled DAG workflows analyze completed multi-round runs, recurring `p0`/`p1` review threads, and attached conversations to open **human-reviewed draft changesets** updating `AGENTS.md` or check/merge rules.

---

## Security, Authorization & Scale-to-Zero Invariants

- **Zero privilege escalation via `AppendSteps`:** Dynamically appended steps are strictly ceiling-bounded by the immutable `WorkflowRevision`, `dynamic:` ceilings (including `budgets`), and active `WorkflowSliceGrant`.
- **Context confidentiality & scrubbing:** Materialized `.gs/run-context/` files inherit the slice's 4-tier read/artifact authorization, scrub secrets through `contracts/secretmask`, and never expose private-folder logs or untrusted conversations across confidentiality boundaries.
- **All approval gates remain authoritative:** Neither `review_flow:` nor `land` can bypass `owners.agent_approval` (`different_family`, `require_trusted_attestation`), `owners.require_human_review_for_agents`, `owners.protect_agent_harness`, `require_resolved_p0_p1`, `block_on_changes_requested`, or `CheckRequirementSet` validation.
- **Single-slice boundary preserved:** Every step in a root `WorkflowRun` operates within the workflow's target slice; cross-slice changesets remain forbidden ([00_product.md](00_product.md)).
- **Idle-when-unused safe (`server/internal/activity`):** Dynamic DAG advancement is purely event-driven (`OnRunFinalized`, `AppendSteps`, `ResolveHumanGate`, `CheckVerdict` updates). Step timeouts, budget deadlines, claim expiries, and bounded retry backoffs reuse the existing PK-fenced 5-source Doorbell deadline scheduler ([34_workflows_and_checks.md](34_workflows_and_checks.md) §3.3)—introducing zero periodic DB polling while idle.

---

## API, MCP, CLI & Web Surface

### Primary Human Surfaces (`//gitslice/web`)

1. **Changeset Page (`/cs/<id>` — Primary Surface):**
   - Renders a compact **Live Orchestration Strip** directly above the diff whenever a `changeset`-scoped workflow is active (`CI ✓ -> GPT ✓ · Claude ✓ -> Fix r1 ✓ -> Review r2 ⏳`), alongside cumulative turns/duration/cost rollup.
   - Exposes inline **1-click Retry step**, **Pause / Take over**, **+3 Rounds**, and **Approve & Land** controls—linking to `/runs/<root_id>` only for deep logs or full DAG inspection.
2. **Unified Inbox ("Needs You"):**
   - Surfaces `human_gate` escalations (`converged`, `disagreement`, `max_rounds`, `budget_exceeded`, `human_takeover`) alongside path-owner approvals and CI unlocks under Gitslice's `escalations_only` defaults.
3. **Deep DAG Inspector (`RunDetailPage`, `/runs/<root_id>`):**
   - Renders parallel columns and `needs:` edges across static and dynamically appended rounds, current **Standing Orders** + **Run Scratchpad** (with revision history and human edit controls), per-step turn/cost metrics, and `workflow_run_events` (including SCIP `scip.impact_overlap` alerts).

### Protobuf Extensions (`proto/core/v1/workflow.proto`, `proto/core/v1/notification.proto`)

- `WorkflowRunService.AppendSteps` (fenced by run capability token + epoch + lease)
- `WorkflowRunService.GetScratchpad` / `WorkflowRunService.UpdateScratchpad` (16 KiB cap, CAS `expected_revision`)
- `WorkflowRunService.GetStepContextBundle` (returns deterministic `.gs/run-context/` files for runner or CLI hydration)
- `WorkflowRunService.PostRunEvent`
- `WorkflowService.AppendRunSteps`, `WorkflowService.ListRunSteps`, `WorkflowService.ListRunEvents`, `WorkflowService.GetRunScratchpad`, `WorkflowService.UpdateRunScratchpad`
- `WorkflowService.ClaimStep`, `WorkflowService.RenewStepClaim`, `WorkflowService.ReleaseStepClaim` (for optional `runs_on: claimable` workers)
- `WorkflowService.ResolveHumanGate` (answers/approves a `human_gate` step, including `+N` round/budget extensions)
- `WatchEvents`: `run:<root_run_id>` emits `workflow.step_appended`, `workflow.run_event`, `workflow.scratchpad_updated`, `workflow.human_gate_opened`, and `workflow.run_updated`.

### MCP Tools (`contracts/mcpserver/`)

- `workflow_get_dag` (returns materialized `workflow_run_steps`, `needs` edges, outputs, budget usage, scratchpad revision, and bound changesets)
- `workflow_append_steps` (programmatically appends ceiling-checked nodes with declarative `context:` bundles)
- `workflow_get_scratchpad` / `workflow_update_scratchpad` (CAS-checked shared working state)
- `workflow_claim_step` / `workflow_release_step` (for `runs_on: claimable` nodes)
- `workflow_list_events` / `workflow_post_event`

### CLI (`gs wf`, `cli/internal/cmd/workflow/`)

```bash
# Inspect live DAG nodes, budget usage, bound changesets, and pending human gates
gs wf dag <wrun_...> [--json]

# Retry a single failed DAG step or resolve a human gate
gs wf rerun <wrun_...> --step review-r1-gpt
gs wf approve-gate <wrun_...>/human-signoff --choice "add_rounds:3"

# Read or CAS-update the run's shared scratchpad (invariants, rejected approaches)
gs wf scratchpad get <wrun_...>
gs wf scratchpad set <wrun_...> --expected-revision 2 --file notes.md

# Power-user / planner commands: append dynamic nodes or claim an interactive step
gs wf append <wrun_...> --id fix-r1 --needs evaluate-r1 --agent --model claude-opus-4-6 \
  --write-path "server/service/**" --context-mode handoff_summary --include-review-context \
  --prompt "Address open P1 threads from cs/92bad78d8c"
gs wf claim <wrun_...>/webhooks --dir ./work-webhooks
gs wf watch <wrun_...> --events --mentions-only
```

---

## Success Metrics

Product effectiveness of Dynamic DAG Workflows and `review_flow:` is tracked via four operational metrics ([18_analytics.md](18_analytics.md)):

- **Autonomous convergence rate:** Share of `review_flow` changesets reaching green `human_gate` (`converged`) or `land` within configured `max_rounds` and turn/cost budgets without manual intervention.
- **Step-retry recovery rate:** Share of transient reviewer/fixer failures recovered cleanly via `RetryChildStep` auto-retry or 1-click **Retry step** without restarting earlier rounds.
- **Human interruptions per landed changeset:** Target <= 1 notification per converged changeset under `escalations_only` defaults.
- **Cost & latency per converged changeset:** Median cumulative agent turns, estimated USD cost, and wall time compared against single-agent workflows.

---

## Future Work

- **Reusable multi-agent feature templates (`//gitslice/templates/feature-dag@v1`):** Standard planner -> parallel disjoint workers -> parallel cross-model reviewers -> stacked land template parameterized by an input spec/issue.
- **Automated `dream` workflow template (`//gitslice/templates/dream-guardrails@v1`):** Scheduled workflow analyzing completed multi-round DAG runs and recurring `p0`/`p1` threads to propose human-reviewed `AGENTS.md` and `.gitslice/config.yaml` guardrail changesets.
