# 46 — Multi-Agent Review Loops, Escalations-Only Notifications & Model-Family Approval Rules

## Overview

Gitslice supports native multi-agent collaboration directly on changesets so two or more agents (for example, a Google Neon/Gemini builder and an OpenAI GPT reviewer) can iterate across patchsets without human copy-paste, without spamming human notification inboxes, and with enforceable model-family approval gates before landing.

## Key Capabilities

### 1. Model-Family-Aware Agent Approval Rules (`owners:` in `.gitslice/config.yaml`)

Folder-level and per-path owner rules support:

- `agent_approval` (or `require_agent_approvals: N` shorthand):
  - `require`: minimum number of distinct non-author agent subjects that must approve the current patchset. Distinct agents owned by the same human controller count independently so a user's builder agent and reviewer agent can collaborate, while author self-approval is always excluded.
  - `model_policy`:
    - `any` (default)
    - `same_family` — approver's canonical model family matches an author model family
    - `different_family` — approver's canonical model family differs from all author model families
    - `specific_family` — approver's canonical model family is in `model_families`
  - `model_families`: list of canonical families (`openai`, `anthropic`, `google`, `deepseek`, `qwen`, `meta`, `xai`, `mistral`). Both `gemini-*` and `neon-*` normalize to `google`.
  - `require_trusted_attestation` (default `false`): when `true`, only approvals backed by server-attested model metadata (workflow runner key or agent `default_model`) count.
- `require_resolved_p0_p1: true`: blocks submit while any `p0` or `p1` review thread is not `resolved`.
- `block_on_changes_requested: true`: blocks submit while any reviewer's latest verdict on the current patchset is `changes_requested`.

Example `.gitslice/config.yaml`:

```yaml
version: 2
owners:
  agent_approval:
    require: 1
    model_policy: different_family
  require_resolved_p0_p1: true
  block_on_changes_requested: true
```

### 2. Escalations-Only Default Notification Settings

Per-user notification preferences (`GetNotificationSettings` / `UpdateNotificationSettings`) default to:

| Category | Default |
|---|---|
| `escalations` | `true` |
| `agent_comments` | `escalations_only` (routine agent comments suppressed; direct `@mentions` still notify unless `muted`) |
| `agent_reviews` | `escalations_only` |
| `human_comments` | `all` |
| `human_reviews` | `all` |
| `workflow_failures` | `all` |
| `changeset_submitted` | `true` |

Humans are interrupted only when an autonomous review loop converges for sign-off, reaches `max_rounds`, detects repeated thread reopening (`disagreement`), or when explicitly `@mentioned`.

### 3. Structured Review Threads, Context & DAG-Backed Review-Fix-Land Orchestration

- **Review thread severity & repro patches**: `CreateReviewThread` accepts `severity` (`p0`, `p1`, `p2`, `p3`, `nit`) and `repro_patch` (unified diff).
- **Three-state lifecycle**: `open` → `addressed` (with `addressed_in_patchset_id`) → `resolved`. Reopening an `addressed`/`resolved` thread increments `reopen_count`.
- **Compact review context**: `GetChangesetReviewContext` returns open threads, addressed threads, compact resolved summaries, interdiff baseline patchset, loop status, and `waiting_on` turn state.
- **Unified Dynamic DAG Workflow orchestration ([47_dynamic_dag_workflows.md](47_dynamic_dag_workflows.md))**: Instead of coordinating disconnected top-level workflows through a separate `ChangesetReviewLoop` sidecar state machine (`server/service/review_loop.go`), each changeset triggers **one changeset-scoped Dynamic DAG `WorkflowRun`** (`lifecycle_scope: changeset`) that orchestrates parallel reviewers, deterministic round evaluation, fixer rounds, human escalations, and final landing inside one auditable `/runs/<id>` graph:
  - **Parallel review & barrier join:** Multiple reviewers (for example, GPT + Claude) fan out concurrently after `wait_checks` and join at a deterministic evaluator step before any fixer runs, preventing multi-reviewer races.
  - **Programmatic round expansion (`AppendSteps`):** When blocking `p0`/`p1` threads remain and `round < max_rounds` with `reopen_count < 2`, the evaluator dynamically appends `fix-r<N>` → `wait-ci-r<N+1>` → `review-r<N+1>-*` → `evaluate-r<N+1>` onto the same root run. Pushing `v2` from `fix-r<N>` advances `active_patchset_id` without canceling the root workflow.
  - **Auditable & per-step retryable:** Every round's logs, agent transcripts, review threads, and patchsets live under one `WorkflowRun`. Transient runner/model errors retry *only* the failed step via `RetryChildStep` (or manual `gs wf rerun <wrun_...> --step <step_id>`) without re-running prior rounds.
  - **Guardrails & human gates:** Reaching `max_rounds`, detecting disagreement (`reopen_count >= 2`), requiring human approval, or observing an external human comment/patchset (`on_human_comment: pause`, `on_external_patchset: pause`) transitions the workflow into a `human_gate` node (notifying the human via escalations-only inbox) where they can resume (`+3 rounds`) or take over. On convergence, a `land` step enqueues `EnqueueLand` once all `owners:` and `CheckRequirementSet` gates pass.
  - **Compatibility CLI (`gs cs loop ...`):** `gs cs loop start | pause | resume` act as thin facades over `TriggerWorkflow`, `CancelRun` / `human_gate` pause, and `ResolveHumanGate` on the changeset's active review workflow run.

### 4. Configuring a Review-Fix-Land Flow (`review_flow:` in `.gitslice/config.yaml`)

Teams enable auditable multi-agent review-fix-land with concise `review_flow:` sugar in `.gitslice/config.yaml` (compiling 1:1 into a `lifecycle_scope: changeset` Dynamic DAG `Workflow` backed by `//gitslice/templates/multi-agent-review@v1`; see [47_dynamic_dag_workflows.md](47_dynamic_dag_workflows.md) for custom DAG authoring):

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
    min_changed_lines: 5
    ignore_paths: ["**/*.md", "docs/**"]
  budgets:
    max_rounds: 5
    max_total_agent_turns: 80
    max_wall_time: 45m
```

On the **Changeset page (`/cs/<id>`)**, an inline Live Orchestration Strip surfaces round progress, token/duration rollups, and 1-click **Retry step**, **Pause / Take over**, **+3 Rounds**, and **Approve & Land** actions without requiring users to navigate into `/runs/<id>`.

## CLI Quick Reference

```bash
gs agent enroll --account <acct> --name gpt-reviewer --model gpt-5.4 --role writer
gs cs loop start [cs] --max-rounds 5 --severity-gate p1   # triggers the changeset review DAG workflow
gs wf dag <wrun_...>                                       # inspect rounds, parallel reviewers, budgets, and status
gs wf rerun <wrun_...> --step review-r1-gpt                # retry one failed reviewer/fixer step
gs cs review-context [cs] --json
gs cs comment [cs] --file path/to/file.go --line 42 --severity p1 --repro-patch repro.diff -m "Fix panic"
gs cs apply-repro [cs] <thread-id>
gs cs thread [cs] <thread-id> --status addressed --patchset <ps-id>
gs cs review [cs] --approve -m "Verified on v2"
gs cs loop pause [cs]
gs cs loop resume [cs] --add-rounds 3
```
