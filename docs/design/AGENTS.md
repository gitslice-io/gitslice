# Design Documents Agent Guide (`docs/design/`)

Scoped rules for maintaining `docs/design/` as **living, holistic technical design documents** rather than an append-only specification log.

## Core Rule: Holistic Living Specs, Never Append-Only

Every active file in `docs/design/` must describe the **current, end-to-end architecture** of one major subsystem in present tense.

- **Edit in place, never append history.** When a subsystem evolves, rewrite the affected sections so the document reads as one coherent design. Do **not** tack on `## Phase N (YYYY-MM-DD)`, `## Rollout Status`, `## Decisions (YYYY-MM-DD)`, or dated addenda at the bottom.
- **No point-in-time status banners or release revisions.** Do not keep `Status: proposed / deployed 2026-XX-XX`, Cloud Run revision names (`gitslice-prod-00131`), CLI versions (`gs v0.4.25`), hostnames, or one-time migration cutover plans in active docs.
- **Put chronological rationale in changeset descriptions.** Goals, rollout steps, tradeoffs, verification findings, and historical context belong in Gitslice changeset descriptions (`gs create --description ...`) and commit history (`gs log`), not inside `docs/design/`.
- **Do not create a new numbered file for incremental features.** Fold enhancements into the owning domain doc below. Only add a new numbered document for a genuinely orthogonal major subsystem that does not fit any existing domain, and register it in `00_product.md`, root `AGENTS.md`, and this file in the same changeset.

## Canonical Domain Ownership

Update the owning document when changing behavior, invariants, data models, or architecture in its domain:

| Domain | Owning Document |
| --- | --- |
| Product thesis, core objects, workflows, Document Map | `00_product.md` |
| System topology, binaries (`cmd/`), Go modules, Workers, invariants | `01_gitslice_architecture_design.md` |
| Content-addressed objects, PostgreSQL + MySQL/TiDB storage, R2, packed store, edge cache, 3-stage publish | `02_storage.md` |
| `gitslice.core.v1` gRPC/ConnectRPC services, auth middleware, HTTP routes (`/git/`, `/mcp`, `/v1/objects/`) | `03_core_api.md` |
| `gs` CLI UX, workspaces, object cache, `gs mcp`, onboarding & hooks | `04_cli_design.md` |
| Git Smart HTTP gateway, projections, push-to-changeset | `05_git_compatibility.md` |
| Derived indexes, transactional outbox, `server/internal/derived`, `server/internal/commitgraph` | `06_indexing.md` |
| Per-path CAS, conflict detection, batched submit, `merge_on_submit`, `.gitslice/config.yaml` (`merge:`), AST/semantic merge | `07_conflict_resolution.md` |
| Web app (`//gitslice/web`), TanStack Start SSR, routing, design system | `11_web_interface_design.md` |
| Accounts, Clerk/OIDC auth, agent registration/claims/invites, API keys, orgs, `server/internal/authz` | `12_account_auth.md` |
| Stable file/directory identity and move-following history | `13_file_identity_and_move_history.md` |
| Stacked / dependent changesets, restacking, ordered stack submit | `15_stacked_changesets.md` |
| Self-hosted runner daemons (`RunnerService` / `cli/internal/runnerd/`), standby doorbell, and scoped patchset conversation attachments | `16_bring_your_own_agent.md` |
| Product analytics (PostHog) | `18_analytics.md` |
| Self-hosting, production deployment (Single-VM `//gitslice/ops/vm/`, `deploy/` Compose/Helm), releases, ops | `21_self_hosting.md` |
| Line-level blame snapshots and warmer | `27_blame.md` |
| Benchmark methodology and latest baselines | `28_benchmarks.md` |
| Lazy workspaces (`gs init --lazy`, `client/lazyfs`, `client/fusefs`, `client/nfsfs`, `cli/mountd`) | `30_lazy_workspaces.md` |
| Encrypted secrets, scoping, masking, check/automation injection | `33_secrets.md` |
| `.gitslice/config.yaml` (`version: 2`, `checks:` / `defaults:` / `services:`), `.gitslice/workflows/*.yaml`, `CheckVerdict`/`CheckEvidence`, runner pools (`cli/internal/runnerd/`), `//gitslice/workers/{workflow-dispatch,doorbell}/`, pipelines & `//gitslice/templates/*` | `34_workflows_and_checks.md` |
| Outbound/follower Git mirrors and GitHub PR mirroring | `35_git_mirrors.md` |
| Multi-agent collaboration, collaborators, handoffs, owners, implicit draft overlap warnings | `36_multi_agent_collaboration.md` |
| Stateless range-read code search shards (`server/internal/searchshard`) and commit delta overlay | `42_stateless_code_search.md` |
| Account-root file-backed slice manifests (`//<account>/.gitslice/slices/<slice>.yaml`) and custom slice path rules | `43_file_backed_slice_config.md` |
| Real-time event streaming (`NotificationService.WatchEvents`), durable `eventbus`/`domain_events` cursors, stream keepalives, runner event socket, `gs workflow watch`, web `LiveEventsProvider` | `44_agent_push_notifications.md` |
| Warm build-cache slices (`.gitslice/config.yaml` `cache:`, `CacheService`), hybrid FastCDC chunking, online object-store GC, and local `gs cache` pruning | `45_warm_build_cache_and_gc.md` |
| Agent-native polyglot build system (`build/` standalone zero-dependency module: `build/graph`, `build/earlycutoff`, `build/symgraph`, `build/diag`, `build/cache`, `build/workspace`, `build/exec`, `build/lang/*`, `build/engine`, plus `cli/internal/buildadapter`, `cli/internal/cmd/build`, `BuildService`, action CAS, per-test reachability, effect profiles, `DiagnosticIR`, `BuildAttestation`) | `46_agent_native_build_system.md` |
| Multi-agent review loops, model-family `owners.agent_approval` rules, escalations-only notification defaults, and structured review threads (`p0..nit`, `repro_patch`) | `46_multi_agent_review_loops.md` |
| Dynamic DAG Workflows (`review_flow:` sugar, `needs:`, runtime `AppendSteps`, `lifecycle_scope: changeset`, budgets, `human_gate`/`wait_checks`/`land`, `.gs/run-context/` & `scratchpad`, `runs_on: claimable`, SCIP overlap alerts) | `47_dynamic_dag_workflows.md` |

## Document Structure & Reference Hygiene

- **Recommended sections:** brief overview & scope → architecture / data model → key invariants & tradeoffs → API / CLI / config surface pointers → concise `## Future Work` (only genuinely unbuilt items).
- **Use stable references:** cite logical table names, package paths, and current module/worker directories (`core/`, `vfs/`, `client/`, `workers/workflow-dispatch/`, `workers/doorbell/`, `workers/edge-cache/`). Avoid citing ephemeral SQL migration numbers (legacy migrations get squashed into `0001_baseline.sql`).
- **Keep paths accurate:** link sibling design docs with relative links (`[02_storage.md](02_storage.md)`) and refer to this directory as `docs/design/` from outside it.

## Consolidating & Archiving

When a document is superseded, removed, or folded into a holistic owning doc:

1. Ensure every still-relevant invariant, schema detail, or behavior is integrated into the owning doc before removing the old file.
2. Move the retired file to `docs/design/archive/` and add a row to `docs/design/archive/README.md` naming its replacement.
3. Update `docs/design/00_product.md` (Document Map), root `AGENTS.md`, this file, and any broken links in the same changeset.
