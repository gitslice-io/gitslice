# CLI Agent Guide (`internal/cli/`)

Scoped rules, wiring conventions, and test commands for the `gs` CLI.

## Layout

- `cli.go` — `Runner`, `Main`, `Run`, and `rootCommand` (registers top-level command groups only).
- Feature implementations — one file per responsibility: `auth_*.go`, `workspace_*.go`, `changeset_*.go`, `stack*.go`, `slice*.go`, `fs*.go`, `shell*.go`, `hooks.go`, `commit_log.go`, `hydrate*.go`, etc.
- Cobra wiring — `commands_<area>.go` (`commands_auth.go`, `commands_changeset.go`, `commands_fs.go`, `commands_history.go`, `commands_mount.go`, `commands_slice.go`, `commands_stack.go`, `commands_system.go`, `commands_workspace.go`).
- Machine schema & output — `schema.go`, `schema_defaults.go`, `schema_test.go`, `output.go`, `errors.go`, `color.go`.
- Local state & transport — `local_state.go`, `runner_env.go`, `stat_cache.go`, `connection.go`, `tls_roots.go`.

## Adding or Changing a Command / Flag

1. Implement the command behavior in its matching feature file (`<area>_*.go`).
2. Wire flags and Cobra metadata in the matching `commands_<area>.go`.
3. For machine-readable `--json` output, bind output structs via `withSchemaOutput[T]` / `renderCommandOutput[T]` and keep `schema.go` / `schema_defaults.go` consistent (`gs schema` is verified by `schema_test.go`; older `schema_commands_*.go` definitions were consolidated into Cobra annotations + `schema.go`/`schema_defaults.go`).
4. Update `web/src/routes/doc/cliReferenceData.ts` (enforced by `TestPublicCommandsAreDocumentedInCLIReference` in `doc_parity_test.go`), plus the relevant `web/src/routes/doc/` page, `design/04_cli_design.md`, and `web/public/SKILL.md` (see `.agents/skills/doc-and-skill-sync/SKILL.md`).

## Transport, TLS & Runtime Gotchas

- **Plaintext / non-loopback (`connection.go`):** `GS_INSECURE=1` (or `--insecure`) enables plaintext gRPC/HTTP connections to non-loopback hosts. Always clear `GS_INSECURE` via `t.Setenv("GS_INSECURE", "")` in transport security tests.
- **Custom corporate root CAs (`tls_roots.go`):** `gs` explicitly loads `SSL_CERT_FILE`, `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH`, `CURL_CA_BUNDLE`, and `SSL_CERT_DIR` onto both gRPC `tls.Config.RootCAs` and `http.DefaultTransport` because Go's `crypto/x509` ignores `SSL_CERT_FILE` on macOS and Windows. Preserve this when adding new HTTP/gRPC clients.
- **Air-gapped & cache env vars:** `GS_DISABLE_SELF_UPDATE=1`, `GS_NO_UPDATE_CHECK=1`, `GS_RELEASES_BASE_URL`, `GS_CACHE_MAX`.
- **Workspace hooks (`hooks.go`):** hooks run only from the landed base snapshot after explicit `gs hooks trust` — never execute unlanded local `.gitslice/hooks.yaml` edits.
- **Cross-OS build tags:** macOS/Linux-specific code (FUSE, APFS CoW) must keep Windows/stub counterparts compiling cleanly.

## Scoped Test & Build Commands

Run from `gitslice/`:

```bash
# CLI reference doc parity (checks every public command against cliReferenceData.ts)
go test -count=1 ./internal/cli -run TestPublicCommandsAreDocumentedInCLIReference

# Machine schema and JSON output contract checks
go test -count=1 ./internal/cli -run TestSchema

# Full internal/cli unit suite
go test -count=1 ./internal/cli

# Verify cross-OS compilation (catches darwin/linux-only build tag breaks)
for os in darwin windows; do CGO_ENABLED=0 GOOS=$os GOARCH=arm64 go build -o /dev/null ./cmd/gs || exit 1; done
```
