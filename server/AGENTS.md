# Server Agent Guide (`server/`)

Scoped architecture invariants, storage parity, and test commands for `gitslice.io/gitslice/server`.

## Offline CI & Network Rules

- `src/test` runs with `--network=none`: never use external hostnames (e.g. `github.com`) in unit tests; use loopback (`127.0.0.1`) listeners or fakes.

## Architecture Boundaries (`server/architecture_test.go` + CI `dependency-boundaries`)

- **Wiring-only root (`TestServerPackageWiringOnlyInvariants`):** `server/` holds config, listeners, dependency construction, interceptors, health, and shutdown only — no `database/sql`, no `server/postgres` outside `server.go`, and no global `activity.Default` (inject per-`App` `*activity.Gate`).
- **Service domain isolation:** `server/service/<domain>` must not import parent `server/service` or sibling `server/service/<other>` — share helpers via `server/service/internal/svckit` or narrow injected callbacks/interfaces.
- **Layer boundaries:** `server/service` must not import `server/postgres` or concrete objectstore drivers; `server/storage` (and `storage/memory`) must not import `postgres`, `service`, `internal/events`, or `internal/automations` (and `storage/memory` stays free of `database/sql`).

## Dual Store Parity & Streaming RPCs

- **Dual store parity:** any `server/storage` interface change must update both `server/postgres/` and `server/storage/memory/` (see [postgres/AGENTS.md](postgres/AGENTS.md) for dual Postgres + MySQL/TiDB `0080+` migrations).
- **Streaming RPCs:** regenerate `connect_adapters_gen.go` (`go generate .`) so new streaming procedures enter `streamingProcedures` and stay exempt from unary deadlines in `server/grpc.go` / `server/connect.go` while setting `X-Accel-Buffering: no` and `Cache-Control: no-cache, no-transform`.

## Scoped Test Commands

Run from `gitslice/src/`:

```bash
# Architecture boundaries, wiring-only invariants, and self-hosted deploy routing
(cd server && GOWORK=off go test -count=1 . -run "TestGoBackendArchitectureBoundaries|TestServerPackageWiringOnlyInvariants|TestSelfHostedDeployRoutingConfigs")

# Service unit suite with race detector
(cd server && GOWORK=off go test -race -count=1 ./service/...)
```
