# Gitslice Product Overview

Gitslice is a source graph platform for teams and AI coding agents that need one
coherent codebase without forcing every workflow through one physical Git
repository.

The product feels familiar to Git users, while treating slices, virtual
workspaces, changesets, folder-level policy/checks/workflow configs, and
server-side submit validation as first-class concepts.

Gitslice ships as a cohesive multi-surface platform backed by one core server:

- **Native CLI (`gs`)**: authentication, full and lazy FUSE workspaces, local
  edit capture, stacked changesets, submit, and an embedded MCP server
  (`gs mcp`) for coding agents.
- **Web App (`web/`)**: TanStack Start SSR interface on Cloudflare Workers for
  browsing slices, reviewing changesets, inspecting blame/history, managing
  approvals/checks/workflows/secrets, and monitoring self-hosted runners and
  scoped patchset conversations.
- **Git Compatibility Gateway (`/git/`)**: Git Smart HTTP clone, fetch,
  push-to-changeset, and outbound Git mirrors.
- **Workflows & Checks**: Unified server-side execution engine (**Workflows run.
  Checks gate.**) with self-hosted runner pools, a capacity-aware Cloudflare
  doorbell + scheduler alarm, hosted Cloudflare Workers & Containers
  (`workers/workflow-dispatch/`), and `version: 2` `.gitslice/` configs for
  owners, checks, merge strategies, and standalone workflows.

## 1. Product Thesis

Modern codebases are often split across many repositories for reasons that are
operational rather than conceptual:

- Git repositories get too large.
- Teams need different visibility and write policies.
- CI, ownership, and submit rules differ by code area or team.
- Developers and agents need only a small working set.
- Cross-repository refactors are hard to review and land safely.

Gitslice provides one native global source graph with repository-like slices at
the boundary. Users and agents work in small, understandable projections, while
the system keeps paths, history, policy, indexing, and submit validation
consistent.

## 2. Target Users

Primary users:

- engineers working in large multi-team codebases
- platform teams that own build, CI, policy, and source infrastructure
- organizations that want monorepo-style consistency without one giant Git repo
- AI coding agents that need scoped, policy-aware workspaces and MCP tools

Secondary users:

- open-source maintainers who want repository-like public slices and Git mirrors
- CI systems and code review tools that need Git-compatible checkouts
- migration teams moving from existing Git repositories toward one source graph

## 3. Product Principles

Gitslice product behavior follows these principles:

- Native source graph first; Git compatibility at the boundary.
- Slices are product views, not storage shards.
- Changesets are the review and submission unit.
- A changeset has exactly one authoring slice; cross-slice changesets are not
  supported.
- Submit requirements are enforced server-side from slice definitions and
  in-tree `.gitslice/` folder configs.
- Workspaces hydrate only what the user or agent needs (eagerly or lazily via
  FUSE).
- Caches and watchers improve performance, but server validation decides
  correctness.
- Git users can be productive without learning the native internals.

## 4. Account And Auth Model

Accounts are both namespace owners and collaboration containers. Every
user-facing depot path root belongs to exactly one account:

```text
//{account}/...
```

An account represents:

- a personal user account, such as `//nicholas`
- an organization account, such as `//acme`

Single-slash `/{account}/...` is accepted as a backwards-compatible input alias
and is the normalized form stored internally in Merkle trees, database rows, and
RPC payloads. Account kind is metadata, not encoded in the path. Gitslice does
not use `/users` or `/orgs` prefixes. Because paths are rooted directly under
account slugs, the auth service maintains a globally unique slug registry.

### 4.1 Identity Types

Gitslice supports:

- human users (authenticated via Clerk / OIDC in web and browser-assisted CLI
  login)
- organization groups (`@account/group`) for slice membership and approver gates
- account-owned agent identities enrolled directly in an account via
  `gs agent enroll` (`AuthService.EnrollAgent`, with no separate `<agent>/home`
  account or `/claims` flow; self-registration via `gs auth register-agent` and
  `/claims` remains available for external/self-service agents)
- scoped API keys (`AuthService.CreateApiKey`) for CI, scripts, and integrations
- centrally minted, epoch- and lease-fenced capability tokens for isolated
  workflow runs (`WorkflowRunService`)

Authorization uses stable `subject_id` and `principal` metadata rather than
display names or email addresses.

### 4.2 CLI And Agent Authentication

Human CLI login uses a browser-backed polling flow:

```bash
gs auth login           # browser-backed CLI login
gs auth status          # show active subject, accounts, and server
gs auth logout          # clear local credentials
gs agent enroll --account acme --name ci-bot --role contributor --slice acme/payment
```

Long-lived credentials are stored outside workspace directories (in the user's
CLI config/credential store). Agents and CI authenticate with scoped capability
API keys minted by `gs agent enroll` or `gs auth keys create`.

### 4.3 Account Memberships And Roles

Users can belong to multiple accounts. A request against a slice resolves:

```text
authenticated principal
  -> account memberships & account groups
  -> slice visibility & slice roles
  -> submit requirements (slice definition + .gitslice/config.yaml)
```

Account roles:

- `owner`: manages account settings, organizations, members, groups, and
  destructive operations
- `admin`: manages slices, members, invitations, runner pools, and secrets
- `member`: can access account-visible resources

Slice roles (assigned directly or via `@account/group`):

- `owner`: manages slice lifecycle, visibility, members, and all settings
- `admin`: manages slice definition, submit settings, members, runner pools, and
  Git mirrors
- `writer`: can push, approve, and land changesets from the slice
- `contributor`: can open changesets and push revisions (CI runs secretless until allowed)
- `reader`: can read the slice and view changesets

### 4.4 Authorization Rules

Read authorization:

- `public` slices can be read without authentication
- `account` slices can be read by members of the owning account
- `private` slices require explicit slice reader (or higher) access
- overlapping slices can expose the same path to different audiences; access is
  evaluated through the slice being read

Write authorization:

- a caller must have `contributor` (for draft revisions) or `writer` (to land)
  access on the authoring slice
- every changed path must be included by the authoring slice
- landing must pass slice submit settings, folder-level `.gitslice/config.yaml`
  (`owners:`, `checks:`, `schemas:`, `merge:`), declared check verdicts from
  `.gitslice/workflows/*.yaml`, and path-head freshness checks

### 4.5 Git Authentication

Git clone/fetch/push authenticates through the `/git/` Smart HTTP gateway using
the same bearer/basic token resolution as the native API. Git authentication
never bypasses changesets or submit validation.

## 5. Core Product Objects

Account
: A globally unique user or organization namespace. User-facing depot paths are
  rooted directly under account slugs, for example `//acme/payment` (with
  single-slash `/acme/payment` accepted as an input alias and used in internal
  storage).

Slice
: A repository-like view over one account's source graph, addressed canonically
  as `account/slice` (for example `acme/payment`; `account:slice` is accepted as
  a backwards-compatible input alias, and bare `<slice>` expands to the active
  or signed-in account). A slice owns visibility, roles, included paths, submit
  settings, runner pool bindings, Git mirror configuration, and Git URL
  identity.

Workspace
: A local working area bound to exactly one slice. Auto-sized `gs init` picks a
  copy-on-write checkout (`--eager`) for small/medium slices or a unified
  on-demand lazy mount (`--lazy`) for large slices. Single-path slices project
  files flat at the workspace root by default (`--preserve-root` restores legacy
  `<account>/<dir>/` nesting, which multi-path slices use automatically).

Changeset
: The unit of review and landing. It contains immutable revisions (`v1`, `v2`,
  …; stored as patchsets), review state, collaborator/handoff metadata, submit
  requirements, and land-queue/submit status. User-facing surfaces identify
  changesets by a shareable handle or short ID (`cs_<hex>`). Multiple dependent
  changesets can be organized into a **Changeset Stack** (single-changeset
  workspaces hide redundant `stk_*` stack headers).

Patchset (Revision)
: An immutable revision (`v1`, `v2`, …) of a changeset's proposed file edits.

Submit settings & `.gitslice/` (`version: 2`)
: Account-root slice manifests (`//<account>/.gitslice/slices/<slice>.yaml`,
  `version: 1`, for `description`, `paths`, and `mirror`; see
  `design/43_file_backed_slice_config.md`) combined with unified hierarchical
  `version: 2` `.gitslice/config.yaml` folder configs (`owners`, `merge`
  including `merge_on_submit`, `cache`, `hooks`, `agent`, `schemas`, `defaults`,
  `services`, and `checks` shorthand) plus standalone
  `.gitslice/workflows/<name>.yaml` files (and reusable `kind: template` files
  outside `.gitslice/`, such as `//gitslice/templates/*`) govern slice
  definitions, approvals, submit-gating checks, auto-merge strategies, and
  event-driven workflows. Legacy `version: 1` configs, `automations:`,
  `.gitslice/automations/*.yaml`, and `.gitslice/checks.yaml` are retired.
  Visibility, RBAC, secrets, runners, slice grants, and lifecycle stay in the
  server database.

Git projection & mirrors
: A Git-compatible repository view generated from a slice for clone, fetch, and
  push-to-changeset workflows, plus optional automated outbound mirroring to
  external Git remotes.

## 6. Primary Workflows

### 6.1 Native CLI Workflow

```bash
gs auth login
gs init acme/payment            # auto-sized (override with --eager or --lazy); flat root for single-path slices
# edit files
gs status                       # shows local edits + automatic peer open-draft overlap warnings
gs diff
gs push -m "Add payment retry"  # creates v1 (or pushes v2 onto active changeset; --new stacks a child)
# iterate after review
gs push
gs sync
gs land --wait                  # enqueues in server land queue; auto-merges when checks & approvals turn green
```

The CLI snapshots local edits into a changeset revision, uploads missing blobs,
and enqueues landing through the server land queue (`EnqueueLand`) with
validation and asynchronous batched commit publication (`gs create`, `gs modify`,
and `gs submit` remain as compatibility aliases).

### 6.2 Agent & MCP Workflow

Coding agents can work through the same native workspace and changeset flow:

- `gs agent enroll --account <acct> --name <name>` enrolls an account-owned
  agent and mints a scoped capability key in one step.
- `gs mcp` (and hosted `/mcp`) exposes workspace-less code exploration, search,
  semantic navigation, changeset, stack, and validation operations over the
  Model Context Protocol.
- Self-hosted runner daemons (`gs runner install --account <acct> --label ci`)
  execute containerized `runs_on: pool` checks and targeted `runs_on: { self_hosted: [...] }`
  workflows across authorized slices, and multiplex real-time push notifications
  (`gs workflow watch` / `gs wf watch`, `NotificationService.WatchEvents`).
- Multi-agent collaboration uses explicit collaborators, handoffs, atomic issue
  claims, and automatic peer open-draft overlap warnings in `gs status`,
  `gs diff`, `gs sync`, `gs push`, and MCP `validate_changeset`.

### 6.3 Git Compatibility Workflow

```bash
git clone https://api.gitslice.io/git/acme/payment.git
# edit files
git commit -m "Add payment retry"
git push origin HEAD:refs/changes/new
```

The Git gateway translates the pushed diff into a native changeset and patchset.
Direct pushes to protected accepted refs are rejected or routed through
changeset creation.

### 6.4 Submit Settings And `.gitslice/` Folder Configs (`version: 2`)

Slice-level approval settings live on the versioned `SliceDefinition`:

```yaml
# SliceDefinition fields
required_approvals: 1
required_human_approvals: 1
approvers: "@acme/payment-owners"
```

In addition to slice-level approval settings, teams place a `version: 2`
`.gitslice/config.yaml` and standalone `.gitslice/workflows/<name>.yaml` files
inside any directory in the source tree. The server walks ancestor directories
from each changed path up to the account root (`contracts/workflowspec`,
`contracts/gitslicecfg`):

- **`owners:`**: path-scoped code owners, approval rules, and agent review
  guardrails (`require_human_review_for_agents`, `protect_agent_harness`).
- **`defaults:`, `services:`, & `checks:`** (plus standalone
  `.gitslice/workflows/<name>.yaml` files): two orthogonal server primitives —
  **Workflows run; Checks gate.** `checks:` in `config.yaml` is concise sugar
  compiling 1:1 into canonical `on: { changeset: {} }` workflows, while
  `.gitslice/workflows/<name>.yaml` defines deploys, schedules, inbound
  webhooks, external CI bridges, multi-step pipelines, BYOA coding agents, and
  reusable template invocations (`uses: //gitslice/templates/...`) with strict
  `runs_on` trust-class separation (`hosted`, `pool`, `self_hosted`).
- **`merge:`**: `merge_on_submit` and per-path merge strategies used during
  server-side merge-on-submit and restack operations.
- **`cache:` / `hooks:` / `agent:` / `schemas:`**: warm build-cache mounts,
  local workspace hooks, coding-agent harness projection, and JSON Schema file
  validation rules.

### 6.5 Land Queue & Submit Workflow

```text
changeset (gs land / EnqueueLand)
  -> resolve changed paths & authoring slice containment
  -> evaluate immutable CheckRequirementSet on ValidationSubject (patchset / speculative_batch / merge_candidate)
  -> wait/verify approvals & requirement-set-bound CheckVerdicts in SQL-backed LandQueue
  -> optional server-side merge_on_submit if path bases drifted
  -> atomic submit transaction (path-head CAS + requirement-set & verdict check + enqueue pending_publish)
  -> async target-ref publisher (3-stage batched tree build & CAS ref update)
  -> outbox -> derived indexes, blame warmer, workflow events, Git mirrors
```

Submit prefers explicit blocked states (`stale_path_base`,
`requirements_changed`, `policy_stale`, `approvals_missing`, `checks_missing`,
`blocked_on_parent`) over implicit best-effort landing.

## 7. Shipped Production Stack

Gitslice runs as a production cloud-native system (and can also be self-hosted via `deploy/` Docker Compose or Kubernetes Helm):

- **Core server**: Single Go binary (`cmd/gitslice-server`) serving gRPC,
  ConnectRPC HTTP, `/git/` Smart HTTP, `/mcp` Streamable HTTP, `/v1/objects/`,
  `/v1/artifacts/`, `/v1/releases/`, `/v1/runs/*` (archive manifest/blobs,
  artifacts, cache, staged codeintel, callbacks), `/v1/webhooks/`,
  `/v1/config/validate`, `/avatars/`, `/og/`, and `/repo-images/` on a managed
  Linux VM (`ops/vm/`, behind Cloudflare Tunnel) with scale-to-zero idle gating
  (`server/internal/activity`) for serverless deployments.
- **Storage**: PostgreSQL 16 (with full MySQL 8.4+ / TiDB 3-database parity
  via `server/internal/sqldb/` for self-hosting) for transactional metadata and
  derived indexes, plus Cloudflare R2 (`GITSLICE_REQUIRE_R2=1`) and packed
  objects (`core/objectstore/packed`) for immutable blobs, tree nodes, and
  stateless code-search shards, backed by an in-process object cache, decoded
  tree-node LRU cache, and Cloudflare `workers/edge-cache/` (`objects.gitslice.io`).
- **Web app**: TanStack Start SSR application deployed on Cloudflare Workers
  (`web/`).
- **Workflows & Checks**: Self-hosted runner pools (`RunnerService.Connect`),
  capacity-aware `workers/doorbell/` Cloudflare Worker with hibernating
  WebSockets and the monotonic-sequence PK-fenced Scheduler Alarm DO, and
  `workers/workflow-dispatch/` (`workflows.gitslice.io`) Cloudflare Dynamic
  Workers + `BashRunner` Durable Object containers (`gs-exec` / `gs-run`).
- **Workspaces & Agents**: Native `gs` CLI, lazy FUSE/NFS workspaces
  (`gs init --lazy` + `gs mountd`), local & hosted `/mcp`, self-hosted runners &
  scoped patchset conversation attachments, scoped secrets, and outbound/follower
  Git mirrors.

## 8. Product Non-Goals

Gitslice intentionally does not:

- expose cross-slice changesets or atomic multi-slice submission
- bind multiple slices into one workspace
- use `/users` or `/orgs` path prefixes
- remap canonical global paths to custom mount aliases inside slices
- make Git object ids the native storage ids
- make client-side file watchers authoritative for correctness
- require users to understand internal storage objects for normal workflows

## 9. Document Map

Living holistic design documents in `docs/design/` (see [AGENTS.md](AGENTS.md) for maintenance rules):

- [00_product.md](00_product.md): product overview, users, workflows, and scope
- [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md): system architecture, binaries, Go modules, edge workers, slice lifecycle, and invariants
- [02_storage.md](02_storage.md): content-addressed object model, PostgreSQL + MySQL/TiDB schema, R2 + packed store + edge cache, and 3-stage publish
- [03_core_api.md](03_core_api.md): gRPC and ConnectRPC API specification across canonical core services (`WorkflowService`, `CheckService`, `WorkflowRunService`, `RunnerService`, etc.) plus HTTP/MCP routes
- [04_cli_design.md](04_cli_design.md): native `gs` CLI, workspaces, onboarding (`gs onboard`/`gs skill`), hooks, feedback, and `gs mcp`
- [05_git_compatibility.md](05_git_compatibility.md): Git Smart HTTP gateway, projections, and push-to-changeset
- [06_indexing.md](06_indexing.md): derived indexes, transactional outbox, `server/internal/derived`, `server/internal/commitgraph`, semantic code intelligence (`codeintel/`, `server/service/codeintel/`), freshness, and rebuilds
- [07_conflict_resolution.md](07_conflict_resolution.md): per-path conflict detection, `merge_on_submit`, `.gitslice/config.yaml` (`merge:`), AST/semantic merge, and batched submit
- [11_web_interface_design.md](11_web_interface_design.md): TanStack Start web app architecture and UI workflows
- [12_account_auth.md](12_account_auth.md): accounts, Clerk/OIDC auth, CLI login, agent registration/claims/join invites, groups, and API keys
- [13_file_identity_and_move_history.md](13_file_identity_and_move_history.md): stable file/directory identity and move-following history
- [15_stacked_changesets.md](15_stacked_changesets.md): changeset stacks, restacking, and ordered stack submission
- [16_bring_your_own_agent.md](16_bring_your_own_agent.md): self-hosted runner daemons (`RunnerService` / `cli/internal/runnerd/`), standby doorbell, and scoped patchset conversation attachments
- [18_analytics.md](18_analytics.md): product analytics and telemetry
- [21_self_hosting.md](21_self_hosting.md): operations, Single-VM production deployment, third-party self-hosting (`deploy/`), releases, and GitHub mirror
- [27_blame.md](27_blame.md): file blame snapshots and background blame warming
- [28_benchmarks.md](28_benchmarks.md): performance benchmark methodology and baselines
- [30_lazy_workspaces.md](30_lazy_workspaces.md): lazy FUSE/NFS workspaces (`gs init --lazy`, `gs mountd`, `client/lazyfs`, `client/fusefs`, `client/nfsfs`)
- [33_secrets.md](33_secrets.md): encrypted secrets, slice/path scoping, and patchset secret allowances
- [34_workflows_and_checks.md](34_workflows_and_checks.md): Workflows & Checks v2 architecture — `version: 2` `.gitslice/config.yaml` (`defaults:`, `services:`, `checks:`), `.gitslice/workflows/*.yaml`, standalone `kind: template` composition (`//gitslice/templates/*`), immutable `ValidationSubject` & `CheckRequirementSet` gating, epoch+lease-fenced execution, PK-fenced deadline scheduler, runner pools, `workers/doorbell/`, `workers/workflow-dispatch/`, and `gs-run`
- [35_git_mirrors.md](35_git_mirrors.md): outbound/follower Git mirrors and GitHub PR mirroring
- [36_multi_agent_collaboration.md](36_multi_agent_collaboration.md): `gs agent enroll`, collaborators, handoffs, `.gitslice/config.yaml` (`owners:`), and automatic peer draft overlap warnings
- [42_stateless_code_search.md](42_stateless_code_search.md): stateless range-read code search shards (`server/internal/searchshard`) and commit delta overlay
- [43_file_backed_slice_config.md](43_file_backed_slice_config.md): `version: 2` `.gitslice/config.yaml` folder policy and `.gitslice/workflows/*.yaml`, account-root file-backed slice manifests (`//<account>/.gitslice/slices/<slice>.yaml`), and custom slice path validation
- [44_agent_push_notifications.md](44_agent_push_notifications.md): push-based notifications (`NotificationService.WatchEvents` with multi-run `log_after_seq` replay & `run.log.gap`), stream keepalives, runner event socket, and `gs workflow watch`
- [45_warm_build_cache_and_gc.md](45_warm_build_cache_and_gc.md): warm build-cache slices (`.gitslice/config.yaml` `cache:`, `CacheService`), hybrid FastCDC chunking, online object-store GC, and local `gs cache` pruning
- [46_agent_native_build_system.md](46_agent_native_build_system.md): agent-native polyglot build system (standalone zero-dependency `build/` module with 11 isolated language plugins, action-level & per-test CAS, public-API early cutoff, definition-level reachability & effect profiles, structured `DiagnosticIR`, VFS dependency tracing, and `BuildAttestation`)
- [46_multi_agent_review_loops.md](46_multi_agent_review_loops.md): multi-agent review loops, model-family `owners.agent_approval` rules, escalations-only notification defaults, structured `p0..nit` review threads, and DAG-backed review-fix-land workflows
- [47_dynamic_dag_workflows.md](47_dynamic_dag_workflows.md): Dynamic DAG Workflows & multi-agent orchestration (`.gitslice/config.yaml` `review_flow:` sugar with progressive-trust modes, `needs:`, programmatic runtime `AppendSteps`, `lifecycle_scope: changeset`, turn/time/cost budgets, `human_gate`/`wait_checks`/`land`, `.gs/run-context/` & CAS `scratchpad`, `runs_on: claimable`, and SCIP overlap alerts)

Historical and operational references:

- [`docs/design/archive/`](archive/): superseded design drafts, proposals, and historical phase plans
- Commit and changeset history (`gs log`, `gs show`, `/cs/<id>`): chronological implementation, verification, and operational record
