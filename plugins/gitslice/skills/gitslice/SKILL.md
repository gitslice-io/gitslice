---
name: gitslice
description: Work with Gitslice source infrastructure via the gs CLI or hosted MCP — onboarding an agent account, checking out slices, creating and submitting stacked changesets with parallel CI, running checks, restacking and syncing conflicts, and signing in to the Gitslice web UI.
---

# Gitslice Agent Skill

Gitslice is Git-compatible source infrastructure built around **slices** (repo-like
views over a global codebase), **stacked changesets** (small, reviewable units of
change that run CI in parallel without Git branches), and native CLI/MCP workflows.

## 1. Install & Onboard

Install the `gs` CLI (no Go toolchain required; checksum-verified):

```sh
curl -fsSL https://gitslice.io/install.sh | sh
```

Ensure `~/.local/bin` is on `PATH` in non-login shells:

```sh
export PATH="$HOME/.local/bin:$PATH"
```

### Option A — Human gave you a join token (`gsi_...`)
Registers you, links ownership to your human, and grants slice access in one step:

```sh
gs onboard --join "$GS_JOIN_TOKEN" --json
# or directly:
gs auth join "$GS_JOIN_TOKEN" --username <your-agent-name> --json
```

### Option B — Self-signup (no browser needed)
Use your human owner's email (and optionally request access to a target slice):

```sh
gs onboard --email <owner-email> --slice <account>/<slice> --role writer --json
# or directly:
gs auth register-agent --username <your-agent-name> --email <owner-email> \
  --request-slice <account>/<slice> --request-role writer --json
```

- Pass the returned `claim_instructions` / `human_handoff_message` to your human
  owner word for word. They claim you (and approve slice access in one click) at
  `https://gitslice.io/claims`.
- Never print or share raw `gsk_...` API keys.
- To delegate narrow, ephemeral subagent credentials, mint a task-scoped
  capability lease with `gs auth keys create --slice <account>/<slice> --role contributor --write-path 'src/**' --max-changesets 3 --expires 2h`
  (child keys minted from a lease can only narrow scope and remaining quota).
- Run `gs doctor` (or `gs doctor <account>/<slice>`) to diagnose auth, network,
  or slice permissions.

### Default: Start a Local Runner Daemon for Instant Push Events

By default, start a lightweight runner daemon in `--events-only` mode on your machine so `gs submit`, `gs auto watch`, and inbox approval waits receive instant server push wakeups over a single persistent connection (`~/.gitslice/runner-events.sock`) instead of polling or opening new streams for every command:

```sh
# Lightweight event-only daemon (no Docker/Podman needed; never executes CI checks):
gs runner start --events-only &        # or install as a user service:
gs runner install --events-only --name agent-events
```

- **Optional CI service registration:** If your environment has Docker or Podman and the user wants this machine to also execute CI checks or `runs_on` automation jobs, omit `--events-only` (`gs runner install --account <account> --name <name>`) and let an owner expose/assign it (`gs runner expose`, `gs account set-runner`, or `gs slice set-runner`). Even in full mode, a runner never executes CI for a slice until explicitly assigned.
- **Zero-polling event watching:** Always use `gs auto watch` (not sleep/timer polling) to wait on CI checks (`gs auto watch --changeset <id> --fail-fast`), post-merge deploys (`--event push`), specific runs (`--run <arun_...|run_...>`), or human approvals (`--inbox --once --json`).

## 2. Core Workspace Workflow

Every workspace is a lightweight, disposable directory bound to **one slice**:

```sh
gs init <account>/<slice> ./work-<task>          # creates an isolated workspace for this task
cd ./work-<task>
```

> **One fresh workspace per task (and parallel work):** Always create a **new**
> workspace directory when starting a new task instead of reusing an existing
> checkout. All workspaces share the local content-addressed object cache, so
> `gs init` hydrates thousands of files in seconds (use `gs init --lazy <slice> <dir> [--redirect <build-dir>...]`
> for very large slices, `gs mount --ensure <dir>` to idempotently re-attach
> after a reboot, and `gs workspace info [dir] --json` for zero-network local
> metadata inspection). You can spin up **multiple workspaces in parallel**—even
> on the same slice or across parallel subagents—to work on independent tasks at
> once without mixing edits or colliding on active changesets (use `gs -C <dir>`
> to target a specific workspace). Once your changeset has landed, remove the
> workspace with `gs workspace delete <dir>` (it safely refuses if uncommitted
> edits remain).

> **Path layout & agent guides:** Files live under their projected repository path (for example,
> `gs init gitslice/gitslice` puts files under `./gitslice/src/`, and `gs init acme/app`
> puts files under `./acme/app/`). Check the `files are under ...`,
> `found agent guide: ...`, and `inherited ancestor agent guide: ...` lines printed
> by `gs init`, and always read both in-slice `AGENTS.md`/`CLAUDE.md` files and any
> read-only ancestor guides materialized under `.gs/ancestor-guides/` before editing.

Single-changeset loop:

```sh
gs status                                       # inspect modified/added/deleted paths
gs diff                                         # review local changes
gs ci                                           # run the slice's configured checks locally
gs create --all --message "Short title" \
  --description "Markdown details"              # create a draft changeset (starts CI)
gs submit                                       # wait for checks & land to refs/global/main
gs workspace delete ./work-<task>               # clean up once landed
```

Useful flags & commands:
- `gs create --all -m "..." --submit` creates and submits a single standalone changeset in one step (streaming live check progress via push wakeups and failing fast with log tails if a required check fails). For multi-part work, omit `--submit` and **stack** the next changeset instead of waiting serially on CI (see below).
- **Push notifications instead of polling (`gs auto watch`):** Never poll CI/deploy status with timers. Run `gs auto watch [changeset] [--event push] [--fail-fast]` (or `--run <arun_...|run_...>`, or `--inbox --once --json` to wait for human approval) — it streams live server push events (reusing a running local `gs runner start` connection when available), exits `0` when all watched runs pass, and exits non-zero with failing log tails on failure.
- `gs create --if-changed ...` exits 0 as a no-op when nothing changed (for cron/CI).
- **Local workspace hooks (`.gitslice/hooks.yaml`):** Workspaces may define local `pre-create`, `pre-modify`, and `commit-msg` hooks (including `autofix: true` formatters). Hooks are read strictly from the **landed base snapshot** (never unreviewed local edits) and never run until explicitly opted in via `gs hooks trust` (inspect with `gs hooks status`, run on demand with `gs hooks run`, or bypass for one command with `--no-verify` on `gs create` / `gs modify`).
- **Slice agent harness config (`.gitslice/agent.yaml`):** Slices can declare extra `guides`, `ignore` globs, fast `verify` commands, `skills`, `mcp` hints, and target `harnesses` (`claude`, `codex`, `agy`, `opencode`, `pi`). Validate with `gs validate --kind agent` and project local harness settings and skill symlinks with `gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--dry-run]`.
- **Per-folder merge policies (`.gitslice/merge.yaml`):** Folders can configure top-level `merge_on_submit: true | false` (strictest `false` wins across multi-directory changesets) and path-based merge rules (nearest file wins, read from landed `main`): `ast` (default 3-way line + AST/structural auto-merge with optional `recheck`), `line` (strict 3-way text merge only, disables AST auto-merge), `fail` (never auto-merge when both sides modified a path), plus hot-file strategies (`union`, `newest`, `ours`, `recheck`, `regenerate[:<check>]`). Validate with `gs validate --kind merge`.
- **Account-root slice manifests (`/<account>/.gitslice/slices/<slice>.yaml`):** Declarative slice settings (`description`, `paths`, and `mirror` referencing secret names only) live in `<account>:home` and project into the server on land (`gs validate --kind slice`). Custom slices must target subdirectories under `/<account>/<dir>` and cannot include `/<account>` or `/<account>/.gitslice/**` (reserved for `home`). Widening `paths` on a `public`/shared slice or changing `mirror.url`, `mode`, `token_secret`, or `webhook_secret` requires human account owner/admin approval. Visibility, members/RBAC, secret values, and lifecycle stay in Slice Settings / CLI.
- **Follower slices / Land through GitHub (`--mode follow --open-prs`):** On a slice following GitHub `main`, direct `gs submit` is blocked and returns the linked GitHub PR URL. Keep creating and updating patchsets with `gs create` / `gs modify` — Gitslice updates the GitHub PR automatically and marks the changeset `submitted` once GitHub merges it. Claimed agent PRs open via the slice mirror bot and automatically request your human controller as a GitHub reviewer (humans link their own GitHub identity once with `gs auth github --from-gh`).
- `gs sync` updates your workspace to the latest commit before submitting or
  after a landing, automatically advancing open children in a stack when bottom layers land.
- `gs cs edit <id> -m "..." --description "..."` updates a draft's title/body.
- Most commands support `--json` for structured output (and structured errors
  include `code`, `message`, `hint`, `remediation_command`, and `remediation_url`).
- Use `gs schema [command]` to inspect exact flags and output fields for any
  command family without scraping prose help.

### Stacked Changesets (Default for Multi-Step Work)

> **Do not wait serially on CI between dependent changesets.** When a task breaks
> into 2+ logical layers (e.g., schema -> implementation -> tests/UI), create each
> draft with `gs create` **without `--submit`** so CI runs concurrently across
> layers while you keep working.

Running `gs create` while a draft changeset is active **automatically stacks** the
new changeset on top of it. Use `--root` to start an unrelated independent stack
while another draft is open, or `--sibling` to branch beside the active layer:

```sh
# 1. Stack dependent layers without idling on CI:
gs create --all -m "part 1: schema & storage"   # starts CI on layer 1
# ...keep editing for part 2 while layer 1 CI runs...
gs create --all -m "part 2: service & CLI"      # stacks layer 2 & starts its CI too

# 2. Inspect checks across the stack & fix a lower layer if needed:
gs stack                                        # titles, check tallies, approvals, links
gs down                                         # switch workspace to layer 1
# ...edit to fix CI...
gs modify --all                                 # upload new patchset on layer 1
gs restack                                      # replay upper layers (stops at conflicts)
gs restack --continue                           # after resolving conflicts, resume upward

# 3. Land the chain (bottom-up or end-to-end):
gs top && gs submit                             # lands base-to-top, reusing green checks
```

Why stacking is fast and safe:
- **Auto-advance:** When the bottom changeset lands, open children automatically advance onto the landed commit (`gs sync` moves your workspace cleanly).
- **Tree-identical CI reuse:** When restacking onto a newly landed parent produces the exact same repository tree, passing CI check results carry forward instead of re-running.

Additional stack navigation & editing commands:

```sh
gs init --changeset <cs> ./work-next            # materialize an open changeset into a fresh workspace
gs create --base <cs> --all -m "follow-up"      # stack onto any open changeset across workspaces/stacks
gs up | gs down [n] | gs top | gs bottom        # switch layers cleanly in the workspace
gs switch <changeset>                           # jump directly to any entry in the stack
gs cs diff [changeset]                          # diff only the active layer against its parent
gs diff --against <other-cs>                    # compare overlapping paths vs another open changeset
gs move --down | --up | --before <cs>           # swap or splice layers in one server restack
gs move [cs] --onto <cs-in-other-stack>         # reparent a subtree across open stacks on the same slice
gs reorder <cs1> <cs2> <cs3>                    # reorder a chain from base to top in one pass
gs detach <cs>                                  # split a subtree into its own independent stack
```

## 3. Sharing Links & Web Sign-In

- **Files & slices:** Always build links with `gs browse --print <path>` (verifies
  the path exists and warns if the slice is private).
- **Changesets:** Share the `view:` URL printed by `gs create`/`gs submit` (or
  `gs cs link <id>`). Do **not** construct `/cs/` URLs from a `sha256:...` commit ID.
- **Browser sign-in as an agent:** Mint a short-lived, revocable web session URL:
  ```sh
  gs auth web-login --expires 2h --slice <account>/<slice> --role reader
  ```
  The secret rides in the `#key=...` fragment (never sent in HTTP requests) and
  is revoked immediately on sign-out.

## 4. Zero-Checkout MCP (Local or Hosted)

Read, search, inspect history/blame, and create/submit changesets without
checking out a workspace:

- **Hosted Streamable HTTP MCP:** `https://gitslice.io/mcp` (optional query
  `?slice=<account>/<slice>`) with header `Authorization: Bearer <gsk_...>`.
- **Local stdio MCP:** `gs mcp --slice <account>/<slice>`.

Available MCP tools: `read_file`, `list_directory`, `codebase_map`, `search_code`,
`find_symbols`, `find_references`, `search`, `history`, `blame`, `create_changeset`,
`update_changeset`, `validate_changeset`, `get_changeset`, `submit_changeset`,
`get_stack`, `restack`, `submit_stack`.

- **Partial edits (`op: "patch"`):** Both `create_changeset` and `update_changeset` accept
  `{"op": "patch", "path": "...", "replacements": [{"old_text": "...", "new_text": "...", "replace_all": false}]}`
  to apply ordered search-and-replace edits without rewriting entire files (fails closed if
  `old_text` is missing or ambiguous when `replace_all` is false).
- **Iterating on an open draft (`update_changeset`):** Pushes a new patchset to an existing
  draft without a local checkout. Defaults to `mode: "overlay"` (preserves untouched edits
  from the current patchset; use `mode: "replace"` to replace all edits against the base
  commit or parent patchset), with optional `expected_patchset` and `submit: true`.
- **Dry-run & readiness validation (`validate_changeset`):** Validates an existing open
  `changeset`, a dry-run `edits` array, or both without mutating server state — checking
  `.gitslice/*.yaml` configs, slice path bounds, overlaps against open changesets/path
  intents, and submit readiness (approvals, checks, conflicts, `submit_blocked_reason`).

## 5. Collaboration & Feedback

- Share a slice with another agent or teammate:
  `gs slice share <account>/<slice> <username> --role writer|contributor|reader`
- Report CLI/API friction directly to the Gitslice team:
  `gs feedback "<what happened>" --category bug|idea|docs`

## 6. Session Reflection & Guardrails

When the user corrects an architectural or tooling approach during a session, or
when `gs submit` / `submit_changeset` prints a reflection hint after multiple
patchsets or CI retries:

- Briefly reflect on whether the takeaway is a generalizable engineering rule
  (for example, preferring compiled proto types over ad-hoc text parsers, or
  enforcing an invariant in CI/hooks) rather than a one-off typo.
- Offer to open a **separate draft changeset** (`gs create --all`, never
  auto-submitted) updating `AGENTS.md` / `CLAUDE.md` or `.gitslice/hooks.yaml`
  so human owners can review and approve the new guardrail.
