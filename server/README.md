# Gitslice Server (`gitslice:server`)

The standalone Go backend for Gitslice — serving gRPC, ConnectRPC, Git smart-HTTP (`/git/*`), immutable object reads (`/v1/objects/*`), OIDC/Clerk authentication, parallel changeset landing, automation dispatch, and runner coordination.

- **Public slice:** [`gitslice:server`](https://gitslice.io/slices/gitslice/server)
- **Go module:** `gitslice.io/gitslice/server` (builds and tests standalone with `GOWORK=off`, no CLI or frontend code)

## Slice Composition

The `gitslice:server` slice includes only the 3 Go modules needed to build and test the backend standalone (consuming released `gitslice.io/gitslice/core` and `gitslice.io/gitslice/vfs` modules from their standalone slices):

| Path | Module | Responsibility |
| --- | --- | --- |
| `/gitslice/src/proto` | `gitslice.io/gitslice/proto` | Protobuf API (`proto/core/v1`) and `.gitslice/*.yaml` config schemas (`proto/config/v1`) |
| `/gitslice/src/contracts` | `gitslice.io/gitslice/contracts` | Shared config validators, automation/merge/hook/owner parsers, `edgefetch`, `mcpserver`, `model`, `qoswire`, `servicetoken`, `workspace` |
| `/gitslice/src/server` | `gitslice.io/gitslice/server` | Process wiring, RPC services, Postgres/MySQL/TiDB stores (implementing `vfs.MetaStore`/`TxStore`), Git compat/mirror, and server-private subsystems |

## Quick Start

Check out only the narrow server slice:

```bash
gs init gitslice:server ./gitslice-server
cd gitslice-server/gitslice/src/server
```

Build and run unit tests standalone (no root `go.mod` or `go.work` needed):

```bash
GOWORK=off go build -o ./gitslice-server ./cmd/gitslice-server
GOWORK=off go build -o ./gitslice-admin ./cmd/gitslice-admin
GOWORK=off go vet ./...
GOWORK=off go test ./...
```

Run real-database storage conformance tests (PostgreSQL 16 or MySQL 8.0 / TiDB):

```bash
GITSLICE_TEST_DATABASE_URL="postgres://postgres@localhost:5432/postgres?sslmode=disable" \
  GOWORK=off go test -count=1 ./postgres

GITSLICE_TEST_MYSQL_URL="mysql://root:gitslice@127.0.0.1:3306/gitslice_test" \
  GOWORK=off go test -count=1 ./postgres -run "TestNormalizeMySQLDSN|TestMySQL"
```

## Package Map (`server/`)

| Package | Responsibility |
| --- | --- |
| `server/` | Process wiring, HTTP/gRPC/h2c listeners, Connect adapters (`connect_adapters_gen.go`), interceptors, health & readiness |
| `server/cmd/{gitslice-server,gitslice-admin}` | Standalone server and admin binary entrypoints |
| `server/service/` | Canonical gRPC/Connect service implementations (`RepositoryService`, `SliceService`, `ChangesetService`, `RunnerService`, `AutomationService`, `AuthService`, `SecretService`, etc.) |
| `server/postgres/` | PostgreSQL + MySQL/TiDB stores (including SQL `vfs.MetaStore`/`vfs.TxStore` in `vfs_store.go`) and dual SQL migrations (`migrations/`, `migrations_mysql/`) |
| `server/storage/` | Storage interfaces, conformance test suite (`storagetest/`), and in-memory test mirrors (`memory/`) |
| `server/gitcompat/`, `server/gitmirror/` | Git smart-HTTP projection, LFS/submodule support, and push/follow GitHub mirrors |
| `server/authctx/` | Principal & request authentication context helpers |
| `server/internal/*` | Server-private packages (`auth/{clerk,oidc}`, `authz`, `automations`, `clusterbus`, `commitgraph`, `indexworker`, `objectstore/r2`, `pubsub`, `qos`, `ratelimit`, `runnerhub`, `searchshard`, `secretbox`, `socialcard`, `sqldb`) |

## Enforced Architecture Rules

`architecture_test.go` enforces clean layering inside `server/` and `contracts/`:
- `server/` never imports `gitslice.io/gitslice/cli` or `gitslice.io/gitslice/client` (including tests).
- `contracts/` never imports `gitslice.io/gitslice/server`, `gitslice.io/gitslice/cli`, `gitslice.io/gitslice/client`, or `gitslice.io/gitslice/vfs` (including tests).
- `server/service` never imports `server` (process wiring) or `server/postgres` directly.
- Pure leaf runtime primitives (`internal/pubsub`, `internal/runnerhub`) stay free of storage, database, and service dependencies.
- Regenerate Connect adapters after adding RPCs with `GOWORK=off go generate .`.

## Related Public Slices

- [`gitslice:gitslice`](https://gitslice.io/slices/gitslice/gitslice) — Full Go core repository (includes cross-boundary E2E suites `tests/cli`, `tests/rpc`, `tests/selfhost`)
- [`gitslice:core`](https://gitslice.io/slices/gitslice/core) — Standalone Go storage primitives (`gitslice.io/gitslice/core`)
- [`gitslice:vfs`](https://gitslice.io/slices/gitslice/vfs) — Standalone Versioned File System library (`gitslice.io/gitslice/vfs`)
- [`gitslice:cli`](https://gitslice.io/slices/gitslice/cli) — Narrow standalone `gs` CLI slice
- [`gitslice:deploy`](https://gitslice.io/slices/gitslice/deploy) — Self-hosted Docker Compose + Caddy and Kubernetes Helm chart
- [`gitslice:web`](https://gitslice.io/slices/gitslice/web) — TanStack Start / React web app
