---
title: "Coding Agents in Large Codebases: Building the Harness Into Source Control"
dek: "Anthropic's large-codebase guide nailed it: the harness matters as much as the model. We built ancestor guides, agent.yaml, commit-exact MCP search, and harness governance into Gitslice."
date: 2026-12-04
category: Agents
tags:
  - agents
  - mcp
  - workflows
keywords:
  - Gitslice
  - coding agents large codebases
  - Claude Code monorepo
  - AGENTS.md CLAUDE.md inheritance
  - agent harness configuration
  - MCP code search
  - commit-exact symbol search
  - AI code review governance
  - agent session reflection
imageAlt: "Coding Agents in Large Codebases: Building the Harness Into Source Control — ancestor guides, agent.yaml, commit-exact MCP search, and harness governance in Gitslice"
highlights:
  - Ancestor Guides + agent.yaml
  - Commit-Exact MCP Search
  - Harness Governance + Reflect
---

Anthropic recently published [How Claude Code works in large codebases: Best practices and where to start](https://claude.com/resources/articles/how-claude-code-works-in-large-codebases-best-practices-and-where-to-start). If you run coding agents on a serious repository, it is worth reading cover to cover. Its central point is one every engineering team learns the hard way: **at scale, the harness matters as much as the model.**

RAG-based coding tools try to embed an entire monorepo into a vector index, and at active team velocity that index drifts behind `HEAD` — returning renamed functions or deleted modules with no hint they are stale. Agentic navigation avoids stale indexes by reading the live tree directly, but only works well when the environment is set up for it: scoped directories, lean layered `CLAUDE.md` / `AGENTS.md` files, ignore rules for generated noise, deterministic hooks, on-demand skills, distributable plugins, symbol-level code intelligence, and real review governance.

The catch is that on top of a giant Git repository, teams have to bolt all of that onto the outside. "Initialize in a subdirectory" still carries a full-monorepo clone underneath; every coding harness (Claude Code, Codex, Antigravity, OpenCode, Pi) expects its own settings and skill paths; and nothing in version control itself prevents an agent from editing its own guardrails or forces review rules to follow the codebase structure.

We just shipped a set of features that make that entire large-codebase agent harness **native to Gitslice** — so teams declare it once beside their code, share it across every agent harness, query the live tree at exact commits over MCP, and govern agent edits at submit time.

```compare
title: "Large-Codebase Harness Patterns: Ad-Hoc Setup vs. Native Gitslice"
columns: [Harness Pattern, Ad-Hoc on a Git Monorepo, Built Into Gitslice]
rows:
  - [Scoped navigation + parent guides, "Full repo clone; rely on walking up local folders for `CLAUDE.md`", "Focused **slices** + automatic read-only ancestor `AGENTS.md` / `CLAUDE.md` inheritance"]
  - [Noise exclusion & multi-harness setup, "Hand-maintained `.claude/settings.json` and per-tool skill folders", "Checked-in `.gitslice/agent.yaml` projected with `gs workspace agent-setup --harness all`"]
  - [Distributing skills, hooks & MCP, "Tribal dotfiles or custom internal scripts per team", "Official `plugins/gitslice/` bundle, `gs skill install`, and `.gitslice/hooks.yaml`"]
  - [Codebase maps & symbol search, "Brute-force `grep` or per-language local LSP setup", "Commit-exact MCP tools (`codebase_map`, `search_code`, `find_symbols`) with **zero** stale index"]
  - [Human review & harness protection, "Manual branch protection rules and reviewer checklists", "`.gitslice/owners.yaml` with `require_human_review_for_agents` and `protect_agent_harness`"]
  - [Self-improving guides, "Local stop hooks that edit files ad hoc", "Native reflection hints on `gs submit` / MCP + `SKILL.md` / `Stop` hook opening draft changesets for human review"]
```

## 1. Slice isolation without losing parent context

One of the strongest recommendations in Anthropic's guide is **initializing agents in subdirectories, not at the repository root**, while layering lean `CLAUDE.md` / `AGENTS.md` guides from root to subsystem. That works well until a monorepo hits millions of files — even Anthropic notes that huge directory trees are where simple local hierarchy starts to strain.

In Gitslice, a [slice](/doc/concepts) is already a scoped projection over the exact folders a team or agent owns — say `/acme/payments/checkout` inside a much larger source graph. Whether you check it out with [copy-on-write workspaces](/blogs/cow-shared-storage-workspaces) or mount it on demand as a [lazy workspace](/doc/lazy), your agent literally cannot wander into ten million lines of unrelated code.

The one tradeoff with narrow slices used to be losing parent-level guidance such as `/acme/AGENTS.md` or `/acme/payments/CLAUDE.md` that sat above the slice's root.

Now, **`gs init` and `gs sync` automatically inherit readable ancestor guides** for every nested slice:

```bash
gs init acme/payments-checkout checkout-work && cd checkout-work
# Materializes readable parent guides read-only under .gs/ancestor-guides/
ls .gs/ancestor-guides/
# acme/AGENTS.md
# acme/payments/CLAUDE.md
```

- **Commit-exact and read-only:** Ancestor guides are fetched at the workspace's exact base commit and written read-only under `.gs/ancestor-guides/` so agents can read global and org-wide conventions without accidentally editing files outside their slice.
- **Kept fresh automatically:** Running `gs sync` updates inherited guides to match the new base commit and prunes any guide removed upstream.
- **Permission-aware with zero root overhead:** Only readable parent directories are fetched (unreadable ancestors are skipped cleanly), and root-level slices incur zero extra requests.

## 2. Declare your harness once in `.gitslice/agent.yaml`

Most engineering teams no longer standardize on a single coding agent. One engineer prefers Claude Code, another uses Codex or Antigravity (AGY), and CI scripts or terminal workflows might run OpenCode or Pi. Keeping ignore globs, scoped test commands, skill paths, and MCP settings in sync across five different dotfiles quickly drifts into tribal knowledge.

Slices can now check in a declarative `.gitslice/agent.yaml` right beside `.gitslice/automations.yaml` and `.gitslice/hooks.yaml`:

```yaml title=.gitslice/agent.yaml
version: 1
harnesses: [claude, codex, agy, opencode, pi]
guides:
  - docs/architecture.md
ignore:
  - "**/*.pb.go"
  - "web/src/gen/**"
  - "vendor/**"
verify:
  - name: unit
    run: "go test ./internal/..."
  - name: web-tests
    working_dir: web
    run: "pnpm test"
skills:
  - .agents/skills/proto-change/SKILL.md
  - .agents/skills/sql-migration/SKILL.md
mcp:
  enabled: true
  endpoint: https://gitslice.io/mcp
```

Validate the config locally or in CI, preview the exact workspace projection, and apply it across every harness in one command:

```bash
# Validate schema, globs, and harness names
gs validate --kind agent

# Preview what will be projected without touching disk
gs workspace agent-setup --harness all --dry-run

# Project ignore rules and skill symlinks across all configured harnesses
gs workspace agent-setup --harness all
```

`gs workspace agent-setup` is intentionally non-destructive:
- It merges `ignore` globs into `.claude/settings.json` under `permissions.deny` (`Read(<glob>)`) while preserving every existing user setting and refusing to clobber malformed JSON.
- It creates relative skill symlinks into `.claude/skills/`, `.agents/skills/` and `.codex/skills/`, `.agent/skills/`, `.opencode/skills/`, and `.pi/skills/` without overwriting existing user files.
- It supports `--json` and `gs schema workspace agent-setup` so onboarding scripts and agents can inspect the exact setup deterministically.

## 3. Distribute working setups: official plugin bundle & local hooks

Good harnesses stall when they stay on one staff engineer's laptop. To make day-one onboarding effortless, we added two complementary pieces:

### Official Gitslice agent plugin (`plugins/gitslice/`)

Gitslice now ships a self-contained plugin bundle combining the canonical Gitslice workflow skill, a pre-wired stdio MCP server (`gs mcp`), and lightweight lifecycle hooks:

```bash
# Load the complete Claude Code plugin bundle (skill + MCP + hooks)
claude --plugin-dir ./plugins/gitslice

# Or install the gs CLI and Agent Skill together into detected harnesses
curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh
gs skill install --project
```

The bundled hooks run in milliseconds inside Gitslice workspaces — and act as an instant no-op in non-Gitslice directories:
- **`SessionStart`** surfaces `gs context`, points the agent to any inherited `.gs/ancestor-guides/`, and prints `gs hooks status` when `.gitslice/hooks.yaml` is present.
- **`Stop`** reports offline `gs status --local` so neither humans nor agents wrap up a session leaving forgotten edits behind.

### Deterministic local hooks in `.gitslice/hooks.yaml`

As Anthropic notes, relying on a prompt instruction to "remember to format and run parity tests" is much weaker than enforcing checks deterministically. Gitslice's native [local hooks](/doc/git-users#local-hooks) let a slice declare path-scoped `pre-create`, `pre-modify`, and `commit-msg` hooks right in source:

```yaml title=.gitslice/hooks.yaml
version: 1
hooks:
  - name: format-go
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: 'printf "%s\n" "$GS_CHANGED_FILES" | xargs -r gofmt -w'
    timeout: "30s"
    autofix: true

  - name: migration-parity
    events: [pre-create, pre-modify]
    paths: ["migrations/**"]
    run: "go test -count=1 ./internal/db -run ^TestMigrationsParity$"
    timeout: "60s"
```

Because hooks run across **every** coding agent using `gs create` or `gs modify` — not just one IDE plugin — formatting (`autofix: true`) and fast local invariants stay consistent everywhere. For security, hooks require one-time per-workspace opt-in (`gs hooks trust`) and always execute strictly from the **landed base snapshot**, never from unreviewed local edits.

## 4. Commit-exact MCP code intelligence (zero stale RAG index)

When an agent explores a large codebase without a map or symbol lookup, it burns context window opening dozens of files just to orient itself or disambiguate a common function name. On the other hand, external RAG indexes go stale as soon as a busy team lands new commits.

Gitslice's [MCP server](/doc/agents#mcp) — available both as a zero-checkout hosted Streamable HTTP endpoint (`https://gitslice.io/mcp`) and locally via `gs mcp` — now exposes **14 tools**, including three new **commit-exact** code-intelligence tools that read straight from the slice's live tree at `HEAD` (or any pinned commit ID) with zero disk hydration and zero indexing lag:

1. **`codebase_map`** — returns a structured directory map (configurable `max_depth` up to 8 and `max_entries` up to 2,000) with per-folder file counts, byte totals, language breakdowns, and automatically spotted `AGENTS.md`, `CLAUDE.md`, `README.md`, and `.gitslice/` guide files. An agent gets a live table of contents in one call before reading a single file.
2. **`search_code`** — bounded literal or RE2 regex search returning path, 1-based line and column offsets, matching line text, `commit_id`, and explicit `truncated` + scan statistics. Binary files, huge blobs, and noisy vendored/generated folders (`node_modules`, `vendor`, etc.) are skipped automatically unless `include_ignored: true` is passed, so agents don't flood their context window and always know when to narrow `path_prefix` or `glob`.
3. **`find_symbols`** — symbol declaration lookup across `function`, `method`, `struct`, `interface`, `class`, `type`, and `const` declarations. Go files are parsed with Go's AST parser for exact fidelity, alongside scope-aware matchers for TypeScript, JavaScript, Python, Rust, Java, C#, C/C++, and Protobuf — ranking exact and prefix matches first.

Point any MCP-compatible agent or read-only exploration subagent at a slice in seconds:

```json title=mcp.json
{
  "mcpServers": {
    "gitslice": {
      "url": "https://gitslice.io/mcp?slice=acme/payments",
      "headers": {
        "Authorization": "Bearer gsk_..."
      }
    }
  }
}
```

A read-only subagent can call `codebase_map` to discover the subsystem layout and guides, run `find_symbols` and `search_code` to locate exact definitions and callers at the current commit, and hand a focused plan to an editing agent — without cloning a single byte or risking stale embeddings.

## 5. Human review gates, harness protection, and self-improving context

Once teams roll coding agents out beyond a small pilot, two governance questions show up immediately:

1. **How do you ensure agent-authored changes get human review without slowing down human-to-human workflows?**
2. **How do you keep `AGENTS.md` and `CLAUDE.md` evolving from real failures without letting an agent silently weaken its own rules?**

Gitslice now answers both directly in `.gitslice/owners.yaml` and our native CLI/MCP/plugin reflection loop.

### Agent review gates & harness protection in `.gitslice/owners.yaml`

Two new folder-scoped flags enforce review boundaries natively at `gs submit` time (see [Concepts: Slice roles and approver groups](/doc/concepts#slice-roles)):

```yaml title=.gitslice/owners.yaml
version: 1
require_human_review_for_agents: true
protect_agent_harness: true
owners:
  - paths: ["billing/**"]
    owners: ["@acme/billing", "alice"]
    require: 1
    require_human_review_for_agents: true
```

- **`require_human_review_for_agents: true`** (at the file level or per path rule) requires at least one human approval whenever a changeset is authored or co-authored by an agent identity, while leaving human-authored changesets governed by your normal rules.
- **`protect_agent_harness: true`** automatically protects your agent guides (`AGENTS.md`, `CLAUDE.md`), skill directories (`.claude/**`, `.agents/**`, `.codex/**`, `.agent/**`, `.gemini/**`, `.opencode/**`, `.pi/**`), and harness configs (`.gitslice/hooks.yaml`, `automations.yaml`, `owners.yaml`, `agent.yaml`). Any changeset touching those paths requires human owner approval — agents can propose harness improvements, never self-approve them.

### Closing the loop with active-agent reflection nudges

Anthropic emphasizes two habits for long-lived harnesses: capturing session learnings while context is fresh, and actively reviewing guides so stale rules do not accumulate. Rather than running a separate server-side bot that only sees a truncated CI log and needs its own model API key, Gitslice nudges **the active coding agent** — which already holds the full conversation, human review corrections, and CI fix history — right when a lesson happened:

- **`gs submit` & MCP `submit_changeset` reflection hints:** Whenever a changeset lands after multiple patchsets (`patchset >= 2`), `gs submit` prints a concise `hint:` (and sets `reflection_suggested: true` / `reflection_hint` in `--json` and MCP responses) prompting the agent to reflect on what changed during review or CI and offer a draft `AGENTS.md` or `.gitslice/hooks.yaml` guardrail.
- **`SKILL.md` & plugin `Stop` hook:** Both the canonical Gitslice Agent Skill (`SKILL.md`) and the `plugins/gitslice/` `Stop` hook remind agents inside Gitslice workspaces to turn generalizable human corrections into a **separate draft changeset** (`gs create --all`, never auto-submitted).

```text
submitted changeset b8f0afe938 to refs/global/main
view: https://gitslice.io/cs/b8f0afe938
hint: changeset landed after 2 patchsets; reflect on what changed during review/CI
      and offer to propose any reusable guardrail in AGENTS.md or .gitslice/hooks.yaml
      as a separate draft changeset.
```

Paired with `protect_agent_harness: true`, the agent distills the actual engineering rule from the conversation (not a blind log snippet) into a **draft changeset**, and a human owner inspects the diff, trims or approves the rule if it is worth keeping, or abandons the draft if it is noise.

```mermaid
flowchart LR
  S["Focused Slice\n+ .gs/ancestor-guides/\n+ .gitslice/agent.yaml"] --> M["Commit-Exact MCP\ncodebase_map · find_symbols\nsearch_code"]
  M --> E["Edit + Local Hooks\n.gitslice/hooks.yaml\ngs create"]
  E --> G["Submit Gates\nCI checks + owners.yaml\n(human & harness gates)"]
  G -- "2+ patchsets or review correction" --> R["Active Agent Reflection\ngs submit / MCP hint + Stop hook\nOpens DRAFT changeset for AGENTS.md"]
  R -- "Human owner approves" --> S
```

```callout
type: tip
title: Continuous learning without guardrail drift
body: "Pairing active-agent reflection nudges (`gs submit` / MCP `reflection_suggested` + `SKILL.md` / `Stop` hook, draft changesets only) with `protect_agent_harness: true` in `.gitslice/owners.yaml` gives you a self-improving harness with zero extra API keys — where **every** new agent instruction still passes through human owner review before landing."
```

## 6. Where to start in your codebase today

You don't need to reorganize an entire monorepo on day one. Follow the same incremental playbook Anthropic recommends, backed by Gitslice's native primitives:

1. **Pick one active subsystem.** Carve out a focused slice for it — or follow an existing GitHub repository without migrating your team yet using [Git Mirrors](/doc/mirrors).
2. **Add a lean harness config.** Check in a short `AGENTS.md` / `CLAUDE.md`, a `.gitslice/agent.yaml` with your generated-file `ignore` globs and scoped `verify` commands, and a `.gitslice/owners.yaml` with `protect_agent_harness: true`.
3. **Bootstrap workspaces and MCP in two commands:**

```bash
# Install gs + the official Agent Skill
curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh

# Initialize a focused slice (inherits parent AGENTS.md / CLAUDE.md automatically)
gs init acme/payments-checkout work && cd work

# Project .gitslice/agent.yaml across Claude Code, Codex, AGY, OpenCode, and Pi
gs workspace agent-setup --harness all

# Trust checked-in local hooks once for this workspace
gs hooks trust
```

4. **Connect commit-exact MCP** via `https://gitslice.io/mcp?slice=acme/payments-checkout` or `claude --plugin-dir ./plugins/gitslice` — and let `gs submit` / MCP reflection nudges plus `protect_agent_harness: true` turn real review corrections into human-reviewed `AGENTS.md` draft changesets.

Read the [Agents guide](/doc/agents), [Fail-Safe AST Merge Across 48 Languages](/blogs/ast-merge-for-coding-agents), [Concepts: Slice roles & owners.yaml](/doc/concepts#slice-roles), [Local hooks docs](/doc/git-users#local-hooks), and [Config Reference](/doc/config) for full configuration references — and if anything feels rough in your monorepo, tell us directly with `gs feedback`.
