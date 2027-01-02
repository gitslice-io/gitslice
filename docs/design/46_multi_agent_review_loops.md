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

### 3. Structured Review Threads, Context & Autonomous Review Loops

- **Review thread severity & repro patches**: `CreateReviewThread` accepts `severity` (`p0`, `p1`, `p2`, `p3`, `nit`) and `repro_patch` (unified diff).
- **Three-state lifecycle**: `open` → `addressed` (with `addressed_in_patchset_id`) → `resolved`. Reopening an `addressed`/`resolved` thread increments `reopen_count`.
- **Compact review context**: `GetChangesetReviewContext` returns open threads, addressed threads, compact resolved summaries, interdiff baseline patchset, loop status, and `waiting_on` turn state.
- **Loop guardrails**: `StartReviewLoop`, `PauseReviewLoop`, `ResumeReviewLoop`, `GetReviewLoop` enforce `max_rounds` escalation, disagreement escalation (`reopen_count >= 2`), convergence escalation (only when blocking threads are resolved and configured `agent_approval` / `changes_requested` gates are satisfied), and automatic pause when a human joins the thread.

### 4. Example Two-Agent Workflow Pair

Reviewer workflow (`.gitslice/workflows/gpt-reviewer.yaml`):

```yaml
version: 2
name: GPT Reviewer
on:
  changeset: {}
runs_on:
  self_hosted: [review-runners]
agent:
  harness: codex
  model: gpt-5.4
  prompt: |
    Run `gs cs review-context --json` and inspect the interdiff since the last reviewed patchset.
    File inline findings with `gs cs comment --severity p1` (and `--repro-patch` where helpful),
    then finish with `gs cs review --approve` or `gs cs review --request-changes`.
```

Fixer workflow (`.gitslice/workflows/neon-fixer.yaml`):

```yaml
version: 2
name: Neon Fixer
on:
  changeset.reviewed:
    filter:
      verdicts: [changes_requested]
      severities: [p0, p1]
runs_on:
  self_hosted: [builder-runners]
agent:
  harness: claude
  model: neon-2.5-pro
  prompt: |
    Run `gs cs review-context --json`, apply any repro patches via `gs cs apply-repro <thread-id>`,
    fix open P0/P1 threads, push a new patchset with `gs cs update`, and mark each fixed thread
    with `gs cs thread <thread-id> --status addressed`.
```

## CLI Quick Reference

```bash
gs agent enroll --account <acct> --name gpt-reviewer --model gpt-5.4 --role writer
gs cs loop start [cs] --max-rounds 5 --severity-gate p1
gs cs review-context [cs] --json
gs cs comment [cs] --file path/to/file.go --line 42 --severity p1 --repro-patch repro.diff -m "Fix panic"
gs cs apply-repro [cs] <thread-id>
gs cs thread [cs] <thread-id> --status addressed --patchset <ps-id>
gs cs review [cs] --approve -m "Verified on v2"
gs cs loop pause [cs]
gs cs loop resume [cs] --add-rounds 3
```
