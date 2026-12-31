# Gitslice Verification Map & Receipt Standard

Concise mapping from change area to minimum targeted verification commands, plus the standard `## Verification` receipt format for changeset descriptions. Maintained alongside `AGENTS.md` (stale paths or commands are pruned by `weekly-agents-md-review`).

> On Linux hosts where host `go version` < 1.24 (e.g., `t420`), run `go` and `buf` inside the cached `golang:1.24*-bookworm` or `localhost/gitslice-ci/*` Podman container with `GOWORK=off` and a mounted build cache.

## Per-Area Minimum Targeted Verification

| Change Area | Minimum Targeted Verification |
| --- | --- |
| **Runner connect, leases & scheduler** (`server/internal/runnerhub/`, `server/service/runner*.go`, `server/service/workflow_engine*`, `cli/internal/runnerd/`) | `(cd server && GOWORK=off go test -race -count=1 ./internal/runnerhub ./storage/memory ./service -run "TestRunner\|TestDisconnectedRunner\|TestSupersededRootRun\|TestWorkflow")` and `(cd cli && GOWORK=off go test -race -count=1 ./internal/runnerd)` |
| **Storage & Postgres/MySQL/TiDB** (`server/storage/`, `server/postgres/`) | `(cd server && GOWORK=off go test -race -count=1 ./storage/memory)` + with Postgres (`GITSLICE_TEST_DATABASE_URL`): `(cd server && GOWORK=off go test -count=1 ./postgres -run "TestPostgresStorageConformance\|TestWorkflowV2AcceptancePostgres")` |
| **SQL migrations** (`server/postgres/migrations*/`) | Follow `.agents/skills/sql-migration/SKILL.md` and run `(cd server && GOWORK=off go test -count=1 ./postgres -run ^TestPostgresAndMySQLMigrationsParity$)` |
| **Submit, merge & land queue** (`server/service/changeset*`, `server/service/land_queue*`, `contracts/merge/`) | `(cd contracts && GOWORK=off go test -race -count=1 ./merge/...)` + `(cd server && GOWORK=off go test -race -count=1 ./service -run "TestLandQueue\|TestSubmit\|TestChangeset")` + `GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/cli ./tests/rpc` |
| **Authorization, RBAC & scoped API keys** (`server/authctx/`, `server/internal/authz/`, `server/service/auth*`, `server/service/owners*`) | `(cd server && GOWORK=off go test -race -count=1 ./internal/authz/... ./service -run "Test.*Auth\|Test.*Scoped\|Test.*Owner\|Test.*Permission")` (must cover both allowed and denied cases) |
| **CLI commands, flags & cross-OS builds** (`cli/`) | `(cd cli && GOWORK=off go test -race -count=1 ./...)` + `(cd cli && GOWORK=off go test -count=1 . -run "TestPublicCommandsAreDocumentedInCLIReference\|TestSchema\|TestDistributableGitslicePluginBundleValidAndSynced")` + `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs` & `GOOS=windows` |
| **Protobuf & `.gitslice/*.yaml` schemas** (`proto/`, `contracts/configvalidate/`) | Follow `.agents/skills/proto-change/SKILL.md`: `buf format --diff --exit-code && buf lint` + `(cd contracts && GOWORK=off go test -count=1 ./configvalidate/...)` + `gs validate --local` |
| **Architecture & module boundaries** (`go.mod`, `server/`, `codeintel/`, `contracts/`) | `(cd server && GOWORK=off go test -count=1 . -run "TestGoBackendArchitectureBoundaries\|TestServerPackageWiringOnlyInvariants\|TestSelfHostedDeployRoutingConfigs")` + `GOWORK=off go test -count=1 ./tests/modules` |
| **Idle-when-unused / background loops** (`server/internal/activity/`, `server/workers*`, `server/service/runner_connect.go`) | Targeted `Test.*ActivityGate\|Test.*Idle` unit tests; confirm no timer queries the DB while `activity.Gate` is asleep (`pg_stat_database.xact_commit` stays flat when idle) |
| **Web app, docs & blog** (`../web` in `gitslice/web`) | `(cd web && corepack pnpm exec tsc --noEmit && TZ=UTC corepack pnpm exec vitest run --maxWorkers=2 && corepack pnpm run build)` |
| **Cloudflare Workers** (`../workers/<name>` in `gitslice/workers`) | `./node_modules/.bin/tsc --noEmit` and `node --experimental-strip-types --test test/*.test.ts` (use `--experimental-transform-types` for `workers/edge-cache`) |

## Structured Verification Receipt

Include this compact block in the changeset description (`gs push --description ...` / `gs create --description ...`) for bug fixes, concurrency/storage/authz changes, and autonomous loop changesets. Populate objectively measurable fields from actual executed commands — never invent results.

```markdown
## Verification
- **Reproduced before fix:** yes | no | n/a (brief command or symptom)
- **Root cause:** <one-line invariant/cause>
- **Regression test:** <TestName(s) or n/a>
- **Checks executed:** `<exact command(s)>` -> pass/fail
- **Unverified:** <environments/paths not run locally, or none>
- **Residual risk:** <remaining edge case or none>
```
