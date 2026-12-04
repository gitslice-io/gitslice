# Gitslice Agent Guide

This file gives coding agents the project-level context and execution rules for
working in this repository.

## Project Overview

Gitslice is a Git-compatible source graph system built around native slices,
changesets, patchsets, and a global content-addressed object model.

The current MVP prototype is Go-based and uses:

- `cmd/gitslice-server`: one server binary for fake account auth, core gRPC
  services, and optional Git smart HTTP read compatibility.
- `cmd/gs`: native CLI for login, single-slice workspaces, server file shell,
  status, changesets, submit, and changeset status.
- `proto/core/v1`: protobuf API contract and generated Go gRPC stubs.
- `server/`: process wiring only. Keep product rules out of this package.
- `service/`: public gRPC service implementations and fake account service.
- `internal/postgres`: PostgreSQL metadata store, SQL migrations, and seed data.
- `internal/objectstore/filesystem`: prototype-only filesystem object store.
- `internal/treestore`: immutable tree-node storage on top of the object store.
- `internal/gitcompat`: Git read compatibility layer and projection cache.
- `internal/lazyfs`: the two-layer model of a lazy workspace (read-only base,
  local layer of the user's changes) behind `gs mount`
  (`design/30_lazy_workspaces.md`). No FUSE in it; its reference-model and
  crash tests set the file system semantics. `internal/lazyfs/fusefs` serves it
  over FUSE (go-fuse) for `gs mount`, Linux and macOS only.
- `tests/cli`: real server plus CLI e2e tests.
- `tests/rpc`: real server plus direct RPC e2e tests.
- `tests/load`: opt-in load and contention tests behind the `load` build tag.
- `ops/mirror`: exporter that mirrors the Gitslice-hosted source to GitHub
  (`design/21_self_hosting.md`).

## Code Layout

Packages are split into one file per feature or responsibility, so a change
usually touches a few small files. Keep new code that way (aim for under about
600 lines a file; split by what the code does, not by size).

- `internal/cli`: `cli.go` holds `Runner`, `Main`, `Run` and `rootCommand`,
  which only registers commands. Each command's implementation lives in a
  file named for the feature (`auth_*.go`, `workspace_*.go`, `changeset_*.go`,
  `stack*.go`, `slice*.go`, `fs*.go`, `shell*.go`, `commit_log.go`, ...).
  Cobra wiring is in `commands_<area>.go`, one builder per command group
  (`authCommand`, `sliceCommand`, `stackCommands`, ...). To add a command:
  implement it in its feature file, build it in the matching `commands_*.go`,
  and describe it in `schema_commands_*.go` (`gs schema` is checked by tests).
  Local state, config and the stat cache are in `local_state.go`,
  `runner_env.go` and `stat_cache.go`; output helpers in `output.go`,
  `errors.go` and `color.go`.
- `internal/postgres`: one file per store (`auth_store.go`, `slice_store.go`,
  `check_store.go`, ...). The changeset store is `changeset_store.go`
  (create, read, list) with `changeset_submit.go`, `changeset_publish*.go`,
  `changeset_patchset.go`, `changeset_requirements.go`, `stack_*.go`,
  `path_heads.go`, `path_bases.go` and `entity_*.go` beside it. The
  repository store is `repository_store.go` with `commit_*.go`,
  `materialized_heads.go` and `tree_reads.go`. `internal/storage/memory`
  mirrors the same files for the in-memory stores used by service tests.
- `service/`: `repository*.go` (reads, listing, access control, commits and
  history), `git_*.go` (Git import), `changeset*.go`, `diff_validator.go`,
  `check*.go`, `slice*.go`, `agent*.go`.
- `web/src`: `routes/` holds pages (`routes/doc/` the docs sections,
  `routes/changeset-detail/` the changeset page parts), `components/` shared
  UI, `api/types.ts` re-exports `api/types/*.ts`, which hold the API types by
  domain.
- Tests sit beside what they test, split the same way; shared test servers,
  fixtures and helpers are in `*_helpers_test.go`, `testserver_test.go` and
  similar files.

The design source of truth is under `design/`, especially:

- `design/00_product.md`
- `design/01_gitslice_architecture_design.md`
- `design/02_storage.md`
- `design/03_core_api.md`
- `design/04_cli_design.md`
- `design/05_git_compatibility.md`
- `design/07_conflict_resolution.md`
- `design/11_web_interface_design.md`
- `design/12_account_auth.md`
- `design/16_bring_your_own_agent.md`
- `design/17_continuous_integration.md`
- `design/21_self_hosting.md`
- `design/30_lazy_workspaces.md`
- `design/33_secrets.md`
- `design/34_automations.md`
- `design/36_multi_agent_collaboration.md`
- `docs/execution_log.md`

## Source Of Truth

The canonical source is the public slice `gitslice/gitslice` on Gitslice
(`design/21_self_hosting.md`). GitHub is a read-only mirror, so do not push to
it or open pull requests there.

1. Work in a workspace: `gs init gitslice/gitslice` in an empty directory. The
   module root is `gitslice/` inside it.
2. Run the slice's checks with `gs ci`. The slice's CI daemon also runs the
   required checks on every patchset.
3. Land changes as changesets with `gs create` and `gs submit`.
4. Run `gs sync` before submitting when the base may have moved.

## Architecture Rules

- Preserve the native storage model. Git is a compatibility layer, not the
  internal source of truth.
- Keep workspaces bound to exactly one slice.
- Do not introduce cross-slice changesets.
- Use PostgreSQL as metadata source of truth.
- Store commit tree payloads in object storage; PostgreSQL commit rows should
  store the root tree hash, not per-commit file snapshots.
- Treat filesystem object storage as prototype-only.
- Keep `server/` wiring-only: config, listeners, dependency construction,
  interceptors, health, and shutdown.
- Put service behavior in `service/` and shared primitives in `internal/...`.
- Put SQL schema changes in `internal/postgres/migrations/`, not embedded Go
  string literals.
- Keep path validation and canonicalization in `internal/paths`.
- Keep object id rules in `internal/objectid`.
- Do not bypass changeset submit validation for user-visible writes.

## Idle When Unused

The database (Neon) and the server (Cloud Run) must be able to go idle and
scale to zero when no one is making requests. An idle Gitslice should cost
nothing.

- Nothing may query the database on a timer while the server is unused.
  Background loops (publisher, index worker, event dispatch to triggers and mirrors,
  check sweeps, blame warming, anything new) wait on `internal/activity`
  before each pass; they run only while a request is in flight or ended
  within `activity.IdleAfter`. Cloud Run throttles CPU between requests but
  does not stop goroutines, so a bare ticker keeps Neon awake.
- Background work is recorded in the database and resumes when the next
  request wakes the loops; never rely on a loop running while idle.
- Clients must not poll the server. Wait on something that costs nothing
  while idle and is told when there is work (the CI doorbell,
  design/17_continuous_integration.md, or an automation), and keep
  any safety-net poll rare (an hour, not seconds).
- The same holds for our own services around the server (Workers, Durable
  Object alarms, daemons, dashboards): no fixed-interval calls to the API.
- A long-lived stream is not activity. Agent daemons' Connect streams are
  exempt from the gate (`activity.DaemonConnectPath`); only the work they
  carry counts, and an idle connected daemon's heartbeats write to the
  database once an hour, not every 20 seconds.
- When adding anything periodic, check it against this rule. To verify, watch
  `pg_stat_database.xact_commit` while there are no HTTP requests: it should
  stay flat.

## Execution Rules

- Before changing behavior, read the relevant design doc and nearby code.
- Keep changes scoped to the requested behavior.
- Do not revert or modify unrelated user changes. Leave unrelated untracked
  files alone, including `.antigravitycli/`.
- Use `apply_patch` for manual edits.
- Run `gofmt` on edited Go files.
- Prefer generated protobuf stubs from `proto/core/v1/*.proto`; do not
  reintroduce hand-written gRPC bindings.
- If changing generated protobuf output, regenerate with:

```bash
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
protoc --connect-go_out=. --connect-go_opt=paths=source_relative proto/core/v1/*.proto
```

## Feature Surface Checklist

Whenever a change adds or alters user-facing behavior, update every affected surface in the same changeset (not as an afterthought):

- **CLI command or flag (`internal/cli/`):**
  - Update `web/src/routes/doc/cliReferenceData.ts` (checked by `internal/cli/doc_parity_test.go`).
  - Update the relevant doc page under `web/src/routes/doc/` and its TOC entries in `web/src/routes/doc/docData.ts` (checked by `web/src/routes/DocPage.test.tsx`).
  - Update `design/04_cli_design.md` (and any feature-specific `design/*.md`).
  - Update `web/public/SKILL.md` if the command/flag changes how agents work with Gitslice.
- **`.gitslice/*.yaml` config file:**
  - Update `proto/config/v1/` and `internal/configvalidate/` (checked by `internal/configvalidate/doc_parity_test.go`).
  - Document the schema and commands in `web/src/routes/doc/` (and `web/public/SKILL.md` when agent-relevant) and the matching `design/*.md`.
- **Protobuf RPC or message (`proto/core/v1/*.proto`):**
  - Regenerate Go stubs (`protoc` + `go generate ./server`) and web TypeScript stubs (`protoc-gen-es` into `web/src/gen/proto/core/v1/`), and export aliases in `web/src/api/types.ts`.
  - Update the corresponding `design/*.md`.
- **SQL schema migration:**
  - Add matching migration files (numbered `0080+`) to **both** `internal/postgres/migrations/` and `internal/postgres/migrations_mysql/` (checked by `TestPostgresAndMySQLMigrationsParity` in `internal/postgres/migrations_test.go`).
- **Major workflow or feature launch:**
  - Update any relevant blog post under `web/src/routes/blog/content/` (keeping user-facing language; validated by `web/src/routes/blog/renderPost.test.ts`).

## Logging Rule

Append important implementation decisions, tradeoffs, test findings, and
surprising behavior to `docs/execution_log.md`.

When updating the log:

- Add a dated section.
- Include the request or goal.
- Record meaningful decisions and why they were made.
- Record important learnings or bugs found during verification.
- Record the exact verification commands that matter.

Small mechanical edits do not need long entries, but anything that changes
architecture, data model, validation, concurrency behavior, API shape, or test
coverage should be logged.

## Verification

Default local gate:

```bash
go test ./...
go build ./cmd/...
```

Real PostgreSQL e2e gate:

```bash
cp env.example env.local
# edit env.local and set GITSLICE_TEST_DATABASE_URL for your machine
set -a
. ./env.local
set +a
go test -count=1 ./tests/cli ./tests/rpc -v
```

The `make cli`, `make rpc`, `make functional`, and `make load` targets load
`env.local` automatically.

Opt-in load gate:

```bash
set -a
. ./env.local
set +a
GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

If a change touches submit, conflict detection, concurrency, storage, or the Git
projection layer, prefer running the real PostgreSQL e2e gate. Run the
load gate when changing contention or performance-sensitive paths.
