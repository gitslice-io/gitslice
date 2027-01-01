# CLI Agent Guide (`cli/`)

Scoped rules, wiring conventions, and test commands for the `gs` CLI (`gitslice.io/gitslice/cli`).

## Layout

- `cli.go` — `Runner`, `Main`, `Run`, and `rootCommand` (registers top-level command groups only).
- Domain command packages — `cli/internal/cmd/<domain>/` (`account`, `agent`, `alias`, `auth`, `blame`, `browse`, `cache`, `changeset`, `claims`, `codeintel`, `completion`, `configcmd`, `contextcmd`, `doctor`, `feedback`, `fs`, `group`, `history`, `hooks`, `importcmd`, `intent`, `issue`, `mcp`, `mount`, `policy`, `rpc`, `runner`, `schema`, `search`, `secret`, `shell`, `skill`, `slice`, `stack`, `tag`, `upgrade`, `workflow`, `workspace`).
- Shared CLI-private engines — `cli/internal/workspace/` (local `.gs/` metadata, CoW cloning, stat cache, ignore, confinement), `cli/internal/worktree/` (workspace scanning, hydration, sync, conflicts), `cli/internal/transfer/` (batched & streaming blob/file transfers), `cli/internal/transcripts/` (scoped coding-agent conversation parsing & cursor watermarks), `cli/internal/runnerd/` & `cli/internal/checkexec/` (runner daemon, auto-upgrade, container execution, local Unix-socket check delegation), `cli/internal/events/` (push event client), `cli/internal/friction/`, `cli/internal/warmcache/`, `cli/internal/selfupdate/`, `cli/internal/remoteshell/`.
- Base helpers, mount daemon & entrypoint — `cli/clibase/` (output, structured errors, schema annotations, consolidated overlap warnings, changeset/stack/edit selectors, and workspace error/path helpers), `cli/mountd/` (FUSE/NFSv3 daemon), `cli/cmd/gs/` (standalone binary).
- Local state & transport — `local_state.go`, `runner_env.go`, `connection.go`, `tls_roots.go`, `errors.go`, `trace.go`.

## Adding or Changing a Command / Flag

1. Implement the command behavior and Cobra wiring in its matching `cli/internal/cmd/<domain>/` package, and register it from `cli.go` if adding a new top-level command.
2. For machine-readable `--json` output, bind output structs via `clibase` schema helpers (`schema_test.go` verifies `gs schema` coverage).
3. Update `web/src/routes/doc/cliReferenceData.ts` in the sibling `gitslice/web` slice (enforced by `TestPublicCommandsAreDocumentedInCLIReference` in `cli/doc_parity_test.go` when `//gitslice/web` is present), plus the relevant `web/src/routes/doc/` page, `docs/design/04_cli_design.md`, and `web/public/SKILL.md` (see `.agents/skills/doc-and-skill-sync/SKILL.md`).

## Transport, TLS & Runtime Gotchas

- **Plaintext / non-loopback (`connection.go`):** `GS_INSECURE=1` (or `--insecure`) enables plaintext gRPC/HTTP connections to non-loopback hosts. Always clear `GS_INSECURE` via `t.Setenv("GS_INSECURE", "")` in transport security tests.
- **Custom corporate root CAs (`tls_roots.go`):** `gs` explicitly loads `SSL_CERT_FILE`, `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH`, `CURL_CA_BUNDLE`, and `SSL_CERT_DIR` onto both gRPC `tls.Config.RootCAs` and `http.DefaultTransport` because Go's `crypto/x509` ignores `SSL_CERT_FILE` on macOS and Windows. Preserve this when adding new HTTP/gRPC clients.
- **Air-gapped & cache env vars:** `GS_DISABLE_SELF_UPDATE=1`, `GS_NO_UPDATE_CHECK=1`, `GS_RELEASES_BASE_URL`, `GS_CACHE_MAX`.
- **Workspace hooks (`cli/internal/cmd/hooks/`):** hooks run only from the landed base snapshot after explicit `gs hooks trust` (or `gs hooks trust --slice <account/slice>`) — never execute unlanded local `.gitslice/config.yaml` hook edits.
- **Cross-OS build tags:** macOS/Linux-specific code (FUSE, APFS CoW, Unix sockets) must keep Windows/stub counterparts compiling cleanly.
- **Subprocess timeouts (`runnerd`/`checkexec`):** set `cmd.WaitDelay` (and treat `exec.ErrWaitDelay` on exit 0 as benign) on container-runtime subprocesses so inherited rootless-Podman pipes cannot hang `os/exec`; isolate `runnerd` unit tests from host `docker`/`podman` via `t.Setenv("PATH", t.TempDir())`.
- **`gs runner doctor` contract:** keep the `container runtime` check `Status: "ok"` whenever Docker/Podman is usable (put advisory hints in `Detail` only); `src/runner-cross-os` asserts `status == "ok"`.
- **CLI boundaries (`cli/boundary_test.go`):** use `clibase` JSON helpers (`app.WriteJSONOutput` / `clibase.WriteSchemaOutput`, no direct `writeJSON`), require subcommands on Cobra groups, never add `.go` files to flat `cli/` root (file-count ratchet), and never import `server/` or `vfs/`.
- **Root `cli` & doc-parity tests:** always run `(cd cli && GOWORK=off go test -count=1 .)` when changing RPC calls or flags (updates fake servers); `doc_parity_test.go` skips when sibling `../web` is absent in a narrow `gitslice/cli` checkout.

## Scoped Test & Build Commands

Run from `gitslice/src/`:

```bash
# CLI reference doc parity (checks every public command against cliReferenceData.ts)
(cd cli && GOWORK=off go test -count=1 . -run TestPublicCommandsAreDocumentedInCLIReference)

# Machine schema and JSON output contract checks
(cd cli && GOWORK=off go test -count=1 . -run TestSchema)

# Full cli module unit suite
(cd cli && GOWORK=off go test -count=1 ./...)

# Verify cross-OS compilation (catches darwin/linux-only build tag breaks)
for os in darwin windows; do CGO_ENABLED=0 GOOS=$os GOARCH=arm64 go build -o /dev/null ./cmd/gs || exit 1; done
```
