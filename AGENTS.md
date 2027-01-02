# Gitslice Agent Guide

Project-level architecture, invariants, and verification commands for coding agents working in this repository.

## Project Overview & Folder Map

Gitslice is a Git-compatible source graph system built around native slices, changesets, patchsets, and a global content-addressed object model (Go backend + TanStack Start/React web app).

| Path | Responsibility | Local Guide |
| --- | --- | --- |
| `cmd/gitslice-server`, `cmd/gs`, `cmd/gitslice-admin` | Thin root binary shims preserving `go install gitslice.io/gitslice/cmd/gs@latest` | — |
| `proto/` (`gitslice.io/gitslice/proto`) | Canonical protobuf API (`proto/core/v1`) & `.gitslice/*.yaml` config schemas (`proto/config/v1`, `proto/config/v2`) | [proto/AGENTS.md](proto/AGENTS.md), `.agents/skills/proto-change/SKILL.md` |
| `build/` (`gitslice.io/gitslice/build`) | Standalone zero-dependency native-toolchain build orchestrator: target DAG, `gs-action-v2` keys & centralized cache-reuse policy (`build/graph`), normalized Diagnostic IR (`build/diag`), pluggable `Store` + human-readable artifact bundles (`build/cache`), `Workspace` + `vfstrace` (`build/workspace`), `Executor` + Linux `strace` tracer (`build/exec`), 11 isolated language plugins (`build/lang/*`), and neutral orchestrator (`build/engine`) | — |
| `contracts/` (`gitslice.io/gitslice/contracts`) | Pure shared contracts, YAML config parsers (`configvalidate`, `workflowspec`, `cachecfg`, `owners`, `mergerules`, `hooks`, `agentconfig`, `fileschema`, `slicemanifest`), `clientversion`, `codesearch`, `edgeclient`, `gitslicecfg`, `grpccomp`, `intents`, `keylock`, `mcpserver`, `merge`, `mergehunks`, `model`, `qoswire`, `rpclimits`, `secretmask`, `servicetoken`, `usernames` | [contracts/AGENTS.md](contracts/AGENTS.md) |
| `codeintel/` (`gitslice.io/gitslice/codeintel`) | Standalone pure-Go CodeIntel engine: streaming SCIP codec, content-addressed Zstd binary shards & O(changed) deltas, 11-language semantic impact/code-map & early-cutoff fingerprinting, tree-scoped draft overlays, Patience diff-mapping, and Tier-1 heuristic fallback | — |
| `server/` (`gitslice.io/gitslice/server`) | Backend wiring (`server/`), RPC services (`server/service/`, `server/service/cache/`, `server/service/codeintel/`, `server/service/issue/`, `server/service/notification/`, `server/service/release/`, `server/service/secret/`, `server/service/internal/svckit/`), storage/Postgres (`server/postgres/`, `server/storage/`), and server-private packages under `server/internal/` (including `derived`, `logging`, `projector`, `searchshard`) | [server/AGENTS.md](server/AGENTS.md), [server/postgres/AGENTS.md](server/postgres/AGENTS.md) |
| `cli/` (`gitslice.io/gitslice/cli`) | Cobra CLI (`cli/`), `cli/mountd/`, standalone `cli/cmd/gs`, and CLI-private daemon packages under `cli/internal/` (including the thin `cli/internal/buildadapter` bridging `.gs/` snapshots to `build/workspace.Provider`) | [cli/AGENTS.md](cli/AGENTS.md) |
| `deploy/` | Self-hosted Docker Compose + Caddy (`h2c`) and Kubernetes Helm chart (`gitslice/deploy`) | [deploy/AGENTS.md](deploy/AGENTS.md) |
| `ci/` | Path filter (`ci/gh-path-filter`) and pinned `buf`/protoc installers (`ci/proto`); Go CI container image lives at `.gitslice/Dockerfile` | — |
| `tests/` | Real-Postgres CLI/RPC e2e (`tests/cli`, `tests/rpc`), in-memory CLI↔Server integration (`tests/climem`), self-hosted e2e (`tests/selfhost`), opt-in `-tags load` tests, and benchmarks | `.agents/skills/selfhost-e2e/SKILL.md` |
| `docs/design/` | Holistic living technical design specs (one owning doc per major subsystem; never append-only) | [docs/design/AGENTS.md](docs/design/AGENTS.md) |

Sibling domains and independently released Go library slices live outside `//gitslice/src` under the `gitslice/home` umbrella slice (`//gitslice`) with their own disjoint slices declared in `//gitslice/.gitslice/slices/`:
- `//gitslice/core` (`gitslice/core`) — Independently released Go storage kernel (`gitslice.io/gitslice/core`).
- `//gitslice/vfs` (`gitslice/vfs`) — Independently released Go Versioned File System library (`gitslice.io/gitslice/vfs`).
- `//gitslice/client` (`gitslice/client`) — Independently released Go client/workspace/lazyfs/FUSE/NFS libraries (`gitslice.io/gitslice/client`, `client/fusefs`, `client/nfsfs`).
- `//gitslice/web` (`gitslice/web`) — TanStack Start / React web app, docs, and blog (**uses `pnpm`**).
- `//gitslice/workers` (`gitslice/workers`) — Hosted Cloudflare Workers (`workflow-dispatch` + standalone `gs-exec`, `doorbell`, `edge-cache`).
- `//gitslice/templates` (`gitslice/templates`) — Official first-party reusable v2 workflow templates (`kind: template`).
- `//gitslice/ops` (`gitslice/ops`) — Production VM runbooks, Cloud Build pipelines, release scripts, and `ops/mirror`.
- `//gitslice/loops` (`gitslice/loops`) — Private slice housing prompts, state ledgers, and daily reports for autonomous self-improvement engineering loops (separate from production `//gitslice/ops`).
- `//gitslice/plugins` (`gitslice/plugins`) — First-party Gitslice IDE/agent plugins.
- Narrow Go slices inside `//gitslice/src`: `gitslice/codeintel` (`proto`, `contracts`, `codeintel`), `gitslice/server` (`proto`, `contracts`, `codeintel`, `server`), and `gitslice/cli` (`proto`, `build`, `contracts`, `cli`). `build/` is a pure-stdlib leaf module with zero external or Gitslice dependencies; `codeintel/` stays pure (depends only on `core/` and `contracts/codesearch`); `server/` consumes `codeintel/`, `contracts/`, `proto/`, and released `core`/`vfs`; `cli/` consumes `build/`, `contracts/`, `proto/`, and released `core`/`client*` (and may consume `codeintel/` without pulling `server/` or `vfs/`).

Keep packages split into one focused file per feature or responsibility (aim for <600 lines; split by responsibility, not size) with tests beside what they test. Design source of truth lives under `docs/design/` — follow [docs/design/AGENTS.md](docs/design/AGENTS.md) when updating or consolidating design specs (rewrite existing sections in place rather than appending dated phases or creating one-off numbered proposals).

### On-Demand Procedural Skills

Canonical skills live in `.agents/skills/` and are symlinked into `.claude/skills/`, `.codex/skills/`, `.agent/skills/`, `.gemini/skills/`, `.opencode/skills/`, and `.pi/skills/`. Load them only when your task matches:
- `.agents/skills/bug-fix/SKILL.md` — repro-first root-cause bug fixes and regression tests.
- `.agents/skills/investigation/SKILL.md` — evidence-first incident/root-cause analysis before editing code.
- `.agents/skills/shipping/SKILL.md` — verification receipts, `gs land` babysit policy, and post-land deploy checks.
- `.agents/skills/proto-change/SKILL.md` — editing `proto/**/*.proto`, regenerating Go + Connect + web TS stubs.
- `.agents/skills/sql-migration/SKILL.md` — adding dual PostgreSQL + MySQL/TiDB migrations (`0080+`).
- `.agents/skills/doc-and-skill-sync/SKILL.md` — updating CLI reference, web docs, TOC, `SKILL.md`, and blog posts.
- `.agents/skills/selfhost-e2e/SKILL.md` — running Docker Compose + Caddy + Playwright self-hosted E2E.
- `.agents/skills/verify-gitslice/SKILL.md` — cold-start end-to-end user-journey verification runbook (`docs/verification/`).

## Source Of Truth

The canonical source is the public slice `gitslice/gitslice` on Gitslice (`docs/design/21_self_hosting.md`). GitHub is a read-only mirror — never push to it or open pull requests there.

1. Work in a dedicated workspace: `gs init gitslice/gitslice` in an empty directory (single-path checkout puts repo root flat at `./`, or `gitslice/src/` with `--preserve-root` / inside `gitslice/home`).
2. Run slice checks with `gs ci` (local hooks live in `.gitslice/config.yaml`; trust once with `gs hooks trust` or `gs hooks trust --slice gitslice/gitslice`).
3. Run `gs sync` before submitting when the base may have moved, then land changes via `gs push` / `gs land --wait` (or `gs create` / `gs submit`).

## Architecture Rules

- Preserve the native storage model; Git is a compatibility layer, not the internal source of truth.
- Keep workspaces bound to exactly one slice and never introduce cross-slice changesets.
- Use PostgreSQL as metadata source of truth; store commit tree payloads in object storage (commit rows store the root tree hash, not per-commit file snapshots).
- Treat filesystem object storage as prototype-only.
- Keep `server/` wiring-only (config, listeners, dependency construction, interceptors, health, shutdown). Put service behavior in `server/service/` and shared primitives in `core/`, `vfs/`, `contracts/`, `server/internal/`, or `cli/internal/`.
- Put SQL schema changes in `server/postgres/migrations/` and `server/postgres/migrations_mysql/`, never embedded Go string literals.
- Keep path validation/canonicalization in `core/paths` and object ID rules in `core/objectid`.
- Never bypass changeset submit validation for user-visible writes.

## Idle When Unused

The database (Neon) and server (Cloud Run) must be able to go idle and scale to zero when unused so an idle Gitslice costs nothing.

- Nothing may query the database on a timer while idle. All background loops (publisher, index worker, event dispatch, check sweeps, blame warming, or anything new) must wait on `server/internal/activity` and run only while a request is in flight or within `activity.IdleAfter`.
- Record background work in the database so it resumes on the next request; never rely on a loop running while idle.
- Clients, Workers, Durable Object alarms, daemons, and dashboards must not poll the API on fixed intervals; wait on zero-cost triggers (CI doorbell, automations) and keep any safety-net poll rare (hourly, not seconds).
- Long-lived streams are not activity: runner Connect streams are exempt (`activity.RunnerConnectPath` and legacy `activity.DaemonConnectPath`), and idle heartbeats write to the DB once an hour, not every 20 seconds.
- Verify new periodic work by watching `pg_stat_database.xact_commit` with no HTTP traffic: it must stay flat.

## Execution Rules

- Read the relevant `docs/design/*.md`, nearby code, and subdirectory `AGENTS.md` before changing behavior.
- Keep changes scoped to the requested behavior. Never revert unrelated user changes or touch untracked files (including `.antigravitycli/`).
- Run `gofmt` on edited Go files. Always use `pnpm` (never `npm`) inside `web/`.
- Do not hand-edit or grep generated/vendored files (`proto/**/*.pb.go`, `proto/**/*.connect.go`, `web/src/gen/**`, `workers/edge-cache/src/gen/**`, `web/public/vendor/**`, `web/.output/**`); read `proto/**/*.proto` instead.
- Prefer generated protobuf stubs from `proto/core/v1/*.proto`; never reintroduce hand-written gRPC bindings.
- Prefer type-safe Go tools backed by compiled `proto/config/v1` schemas and `contracts/` packages (such as `contracts/configvalidate` and `contracts/checks`) over ad-hoc Python/shell text parsers when reading `.gitslice/*.yaml` configs in CI or ops tooling.
- If host `go version` < 1.24 (e.g. `t420`), run `go`/`buf` inside the cached `golang:1.24.1-bookworm` or `localhost/gitslice-ci/*` container with `GOWORK=off`.
- After changing CLI default output/roles, authz/visibility, or submit/merge semantics, grep and update `tests/cli/` and `tests/rpc/` (skipped without `GITSLICE_TEST_DATABASE_URL`), and run `GOWORK=off go test -count=1 ./tests/modules` after cross-module or `go.mod` edits.

## Feature Surface Checklist

Update every affected surface in the same changeset (see `.agents/skills/doc-and-skill-sync/SKILL.md` for full checklists; `web/` lives in the sibling `gitslice/web` slice under `//gitslice/web` and `plugins/` under `//gitslice/plugins`):

- **CLI command or flag (`cli/`, `cli/internal/cmd/`):** update `web/src/routes/doc/cliReferenceData.ts`, relevant `web/src/routes/doc/` + `docData.ts`, `docs/design/04_cli_design.md`, `web/public/SKILL.md` (and `plugins/gitslice/skills/gitslice/SKILL.md`), and `web/public/llms.txt`.
- **`.gitslice/*.yaml` config:** update `proto/config/v2/` (or `proto/config/v1/`), `contracts/configvalidate/`, `web/src/routes/doc/`, `web/public/SKILL.md` (and `plugins/gitslice/skills/gitslice/SKILL.md`), `web/public/llms.txt`, and matching `docs/design/*.md`.
- **Protobuf RPC or message (`proto/**/*.proto`):** follow `.agents/skills/proto-change/SKILL.md` (`make proto`, `go generate ./server`, `web/src/gen/**`, `workers/edge-cache/src/gen/**`, `web/src/api/types.ts`, `docs/design/*.md`).
- **SQL schema migration:** follow `.agents/skills/sql-migration/SKILL.md` (matching `0080+` files in both `server/postgres/migrations/` and `server/postgres/migrations_mysql/`).
- **Major workflow or feature launch:** update relevant `web/src/routes/blog/content/` posts (user-facing language; every `<slug>.md` must include a matching `1200x630` PNG OG card at `web/public/blog/og/<slug>.png`, enforced by `web/src/routes/blog/renderPost.test.ts`) and keep landing/trust pages (`web/src/routes/LandingPage.tsx`, `PricingPage.tsx`, `SecurityPage.tsx`, `ChangelogPage.tsx`) in sync.

## Changeset Descriptions

Record the goal, key decisions/tradeoffs, and a compact `## Verification` receipt (template in [docs/verification/verification-map.md](docs/verification/verification-map.md)) in the **changeset description** (`gs push --description ...` / `gs create --description ...`) for changes affecting architecture, data model, validation, concurrency, API shape, bug fixes, or test coverage, and update the relevant `docs/design/*.md` when architecture or invariants change. Do not maintain a shared append-only execution log file, which serializes parallel changesets on base conflicts.

## Production Deployment & Rollback

Coding agents with `writer` or `admin` role on `gitslice/gitslice` can inspect rollout status and trigger production deployments or rollbacks directly through `gs workflow` (alias `gs wf`, defined in `.gitslice/config.yaml` and `.gitslice/workflows/*.yaml` across sibling slices `//gitslice/ops`, `//gitslice/web`, and `//gitslice/workers`) without holding local GCP or Cloudflare credentials — deployment secrets stay inside the runner and platform tokens.

- **Inspect rollout status & logs:** `gs wf ls`, `gs wf runs`, `gs wf logs <wrun_...>`
- **Automatic on push to `main`:**
  - `deploy-server-vm` (`gitslice/gitslice`, `runs_on: { self_hosted: [prod-vm], host_exec: true }`): builds a static Linux amd64 `gitslice-server` binary and runs `/opt/gitslice/bin/activate.sh` (migrations -> blue/green slot warmup -> nginx switch -> drain old slot).
  - `auto-release-cli` / `release` (`gitslice/gitslice`, requires `GS_RELEASE_BOT_TOKEN`): `auto-release-cli` enforces a 6-hour cooldown after CLI-affecting landings and cuts the next `vX.Y.Z` tag on `gitslice/cli`, triggering `src/release` on `prod-vm` to cross-compile `gs` and publish directly to `gitslice/cli` Releases (`ReleaseService`).
  - `deploy-web` (`gitslice/web`): builds and deploys `gitslice.io` via Cloudflare Workers.
  - `deploy-dispatcher` / `deploy-dispatcher-images` (`gitslice/workers`): deploys `workflow-dispatch` Worker or rebuilds its BashRunner container images.
- **Manual deploy & rollback runbooks (`gs wf run <name> --follow`):**
  - `deploy-server-vm` / `rollback-server-vm` (`gitslice/gitslice`) — single-VM production backend (`rollback-server-vm` accepts `release=previous|<sha>`).
  - `release` (`gitslice/gitslice`, accepts `tag=vX.Y.Z` for manual rebuilds), plus sibling-slice runbooks `deploy-web` / `rollback-web` (`gitslice/web`), `deploy-doorbell` / `deploy-edge-cache` (`gitslice/workers`), and `deploy-server` / `rollback-server` / `rollback-server-vm` / `sync-edge-cache-secret` / `ops-selftest` / `cloudflare-selftest` (`gitslice/ops`).
- **Safety:** Always confirm user intent before running manual production deploys or rollbacks, and verify the live result with `gs wf runs` and `gs wf logs <wrun_...>`.

## Verification

For per-area targeted commands and the `## Verification` receipt template, see [docs/verification/verification-map.md](docs/verification/verification-map.md). Default local gate (root `go test ./...` silently skips all 6 sub-modules — always run `make test` or the multi-module loop):

```bash
gofmt -l .
make vet
make test  # for dir in proto build contracts codeintel server cli .; do (cd "$dir" && GOWORK=off go test ./...); done
go build ./cmd/...
gs validate --local
```

Fast parity gates (also enforced locally by `.gitslice/config.yaml` hooks):

```bash
(cd server && GOWORK=off go test -count=1 ./postgres -run TestPostgresAndMySQLMigrationsParity)
(cd cli && GOWORK=off go test -count=1 . -run TestPublicCommandsAreDocumentedInCLIReference)
(cd contracts && GOWORK=off go test -count=1 ./configvalidate -run TestSupportedConfigsAreDocumentedInWebDocs)
(cd server && GOWORK=off go test -count=1 . -run TestSelfHostedDeployRoutingConfigs)
```

Real PostgreSQL e2e gate (run when touching submit, conflict detection, concurrency, storage, or Git projection):

```bash
GITSLICE_TEST_DATABASE_URL="postgres://..." go test -count=1 ./tests/cli ./tests/rpc -v
```

Opt-in load gate (run on contention or performance-sensitive changes):

```bash
GITSLICE_TEST_DATABASE_URL="postgres://..." GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

`make cli`, `make rpc`, `make functional`, and `make load` load `env.local` automatically (avoid quoted values in `env.local`).
