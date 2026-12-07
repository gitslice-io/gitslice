# Gitslice CLI (`gitslice:cli`)

The standalone `gs` command-line client, local workspace engine, FUSE/NFS mount daemon (`mountd`), MCP stdio server (`gs mcp`), and local CI & automation runner daemon (`gs runner`).

- **Public slice:** [`gitslice:cli`](https://gitslice.io/slices/gitslice/cli)
- **Go module:** `gitslice.io/gitslice/cli` (builds and tests standalone with `GOWORK=off`, zero server/DB/cloud dependencies)

## Slice Composition

The `gitslice:cli` slice includes only the 3 Go modules required to build and test `gs` standalone (consuming released `gitslice.io/gitslice/core` and `gitslice.io/gitslice/client` modules from their standalone slices) — no `server/`, `vfs/`, `web/`, `workers/`, `ops/`, or database drivers:

| Path | Module | Responsibility |
| --- | --- | --- |
| `/gitslice/src/proto` | `gitslice.io/gitslice/proto` | Protobuf API (`proto/core/v1`) and `.gitslice/*.yaml` config schemas (`proto/config/v1`) |
| `/gitslice/src/contracts` | `gitslice.io/gitslice/contracts` | Shared wire/config contracts (`configvalidate`, `automationspec`, `edgefetch`, `hooks`, `owners`, `mergerules`, `mcpserver`, `qoswire`, `servicetoken`, `workspace`) |
| `/gitslice/src/cli` | `gitslice.io/gitslice/cli` | Cobra CLI, `mountd`, `clibase`, subcommands (`cmd/*`), and runner/check execution (`internal/*`) |

## Quick Start

Check out only the narrow CLI slice:

```bash
gs init gitslice:cli ./gitslice-cli
cd gitslice-cli/gitslice/src/cli
```

Build and test standalone (without the root `go.mod` or `go.work`):

```bash
GOWORK=off go build -o ./gs ./cmd/gs
GOWORK=off go vet ./...
GOWORK=off go test ./...
```

Or install the prebuilt binary directly:

```bash
curl -fsSL https://gitslice.io/install.sh | sh
```

## Package Map (`cli/`)

| Package | Responsibility |
| --- | --- |
| `cli/` | Root Cobra commands (`init`, `status`, `diff`, `create`, `modify`, `submit`, `sync`, `stack`, `slice`, `auto`, `runner`, `mcp`, `onboard`, `validate`) |
| `cli/cmd/gs` | Standalone `gs` binary entrypoint |
| `cli/cmd/{account,configcmd,feedback,secret}` | Focused subcommand packages |
| `cli/clibase/` | Shared CLI app interfaces, output formatting, and ANSI diff rendering |
| `cli/mountd/` | Background lazy-workspace mount daemon |
| `cli/internal/runnerd/` | Persistent CI & events runner daemon (`gs runner start`, `gs runner install`, standby & auto-upgrade) |
| `cli/internal/checkexec/` | Containerized check & automation execution engine (Docker, sidecar services, cache pruning) |
| `cli/internal/remoteshell/` | Interactive remote shell bridge |
| `cli/internal/selfupdate/` | Checksum-verified release self-updater |

## Enforced Boundary Invariants

`boundary_test.go` verifies via `go list -deps gitslice.io/gitslice/cli/cmd/gs` that the `gs` binary never links `gitslice.io/gitslice/server`, `gitslice.io/gitslice/vfs`, `github.com/jackc/pgx`, `github.com/aws/aws-sdk-go-v2`, or server storage packages.

## Related Public Slices

- [`gitslice:gitslice`](https://gitslice.io/slices/gitslice/gitslice) — Full Go core repository (includes cross-boundary `tests/cli`, `tests/climem`, `tests/rpc`)
- [`gitslice:core`](https://gitslice.io/slices/gitslice/core) — Standalone Go storage primitives (`gitslice.io/gitslice/core`)
- [`gitslice:client`](https://gitslice.io/slices/gitslice/client) — Standalone Go client/workspace/lazyfs/FUSE/NFS libraries (`gitslice.io/gitslice/client`)
- [`gitslice:server`](https://gitslice.io/slices/gitslice/server) — Narrow standalone Go server slice
- [`gitslice:plugins`](https://gitslice.io/slices/gitslice/plugins) — Coding-agent plugin bundle & `SKILL.md`
