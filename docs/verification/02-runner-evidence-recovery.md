# Journey 2: Dispatch a Runner Job, Inspect Evidence/Artifacts, and Recover from Failure

Proves the Workflows v2 + `runnerd` execution path end-to-end: register a self-hosted runner daemon, dispatch manual workflows, enforce scoped agent `write_paths` and ephemeral token revocation, upload/promote/download workflow artifacts and caches, and recover cleanly from mid-run cancellation and server restarts.

## Sub-features

- Runner preflight (`gs runner doctor`) and foreground runner daemon registration (`gs runner start --account ... --label ... --name ...`, `gs runner status --json`).
- Manual workflow catalog projection (`gs wf ls`) and dispatch (`gs wf run` / `WorkflowService/TriggerWorkflow`).
- Artifact bridge upload/read (`${GITSLICE_BRIDGE_URL}/artifacts/<name>`), promotion, listing (`ListRunArtifacts`), and authenticated user-facing HTTP download (`GET /v1/artifacts/{run_id}/{name}`).
- Workflow cache miss → async Postgres persistence (`workflow_caches`) → exact cache hit on the subsequent run.
- Scoped BYOA agent execution: minted ephemeral `GS_TOKEN`, `PermissionDenied` enforcement outside `write_paths`, allowed changeset creation inside `write_paths`, and post-completion token revocation (`Unauthenticated`).
- Failure & recovery controls: mid-run cancellation (`gs wf cancel` / `CancelRun` → `conclusion=canceled` within 20s) and mid-run server restart recovery (buffered outbox log/completion flush + post-restart job acceptance).

## How to get to it (user POV)

1. Run `gs runner doctor` to confirm credentials, container runtime, disk space, and host toolchains.
2. Commit a v2 workflow under `<slice>/.gitslice/workflows/<name>.yaml` targeting a dedicated runner label (e.g. `runs_on: { self_hosted: [art-cache-e2e], host_exec: true }`) and confirm it appears in `gs wf ls /<account>/<slice>`.
3. Start an isolated runner with `gs runner start --account <account> --label <label> --name <runner-name>` and wait until `gs runner status --json` shows `"status": "online"`.
4. Dispatch a run (`gs wf run <workflow> --follow` or `WorkflowService/TriggerWorkflow`), inspect run logs (`gs wf logs <wrun_...>`), verify promoted artifacts via `ListRunArtifacts` + `GET /v1/artifacts/{run_id}/{name}`, and dispatch a second run to confirm cache hit.
5. Exercise failure recovery: start a long-running job, cancel it mid-flight (`gs wf cancel <wrun_...>`) and verify terminal `canceled` conclusion; restart the server while a job is actively running and verify the runner reconnects, flushes buffered logs, completes the in-flight run, and executes a new job afterward.

## Driving it with `gs runner` / `gs workflow` and `runnerd_e2e_test.go`

### Automated real-Postgres E2E (Target A — Podman Postgres + Go 1.24)

With `${VERIFY_POD}` and `${EVIDENCE_DIR}` prepared per `src/.agents/skills/verify-gitslice/SKILL.md`:

```bash
podman run --rm --pod "${VERIFY_POD}" \
  -v "${SRC_DIR}:/src:ro" -v "${VERIFY_GOCACHE}:/gocache" \
  -e GOWORK=off -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod \
  -e GITSLICE_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable" \
  -w /src docker.io/library/golang:1.24-bookworm \
  go test -v -count=1 -timeout 10m ./tests/cli \
    -run '^(TestRunnerdBYOAAgentWritePathsAndRevocationE2E|TestRunnerdArtifactAndCacheHTTPRoundTripE2E|TestRunnerdMidRunCancelAndServerRestartRecoveryE2E)$' \
  | tee "${EVIDENCE_DIR}/journey2-runnerd-e2e.log"
```

What each test proves against real PostgreSQL + real `gitslice-server` + real `gs runner start` + real compiled `cmd/gs`:

1. **`TestRunnerdBYOAAgentWritePathsAndRevocationE2E`** (`src/tests/cli/runnerd_e2e_test.go:137-312`):
   - Compiles the real `cmd/gs` binary and runs a custom agent harness via `gs runner start --agent-harness custom`.
   - Verifies an edit to `/acme/payment/secret/blocked.txt` (outside `write_paths: ["/acme/payment/src/**"]`) fails with `PermissionDenied` / `write_paths`.
   - Verifies an edit to `/acme/payment/src/allowed.txt` succeeds and creates a real changeset containing `/acme/payment/src/allowed.txt`.
   - Verifies the minted ephemeral `GS_TOKEN` returns `codes.Unauthenticated` on `AuthService/GetAuthStatus` after run completion.
2. **`TestRunnerdArtifactAndCacheHTTPRoundTripE2E`** (`src/tests/cli/runnerd_e2e_test.go:318-456`):
   - Run 1 records `CACHE_STATE=MISS`, uploads `build-report.txt` via `PUT ${GITSLICE_BRIDGE_URL}/artifacts/build-report.txt`, and reads it back via bridge `GET`.
   - Verifies `ListRunArtifacts` lists `build-report.txt` and `GET http://<httpAddr>/v1/artifacts/{run_id}/build-report.txt` with bearer auth returns `200 OK` and exact payload `artifact-for-{run_id}`.
   - Queries Postgres `workflow_caches` for `cache_key = 'e2e-tool-cache-v1'` and runs a second execution confirming `workflow cache hit (exact, key=e2e-tool-cache-v1` and `CACHE_STATE=HIT:cached-payload-99`.
3. **`TestRunnerdMidRunCancelAndServerRestartRecoveryE2E`** (`src/tests/cli/runnerd_e2e_test.go:462-626`):
   - Starts a gated run (`mode=cancel`), issues `CancelRun`, and asserts `phase=completed` + `conclusion=canceled` within 20 seconds.
   - Starts a second gated run (`mode=restart`), restarts the Postgres-backed `gitslice-server` mid-run (`ts.restart(t)`), releases the job, and asserts the runner reconnects, flushes buffered outbox logs (`AFTER_RESTART_OK`), finishes with `conclusion=success`, and claims/completes a fresh post-restart run (`mode=quick`).

### Live runner inspection commands (when driving against a running server)

```bash
gs runner doctor | tee "${EVIDENCE_DIR}/j2-runner-doctor.txt"
gs runner status --json | tee "${EVIDENCE_DIR}/j2-runner-status.json"
gs wf ls /<account>/<slice> | tee "${EVIDENCE_DIR}/j2-wf-ls.txt"
gs wf run <workflow-id> --follow | tee "${EVIDENCE_DIR}/j2-wf-run.log"
gs wf runs --workflow <workflow-id> --json | tee "${EVIDENCE_DIR}/j2-wf-runs.json"
gs wf logs <wrun_...> | tee "${EVIDENCE_DIR}/j2-wf-logs.txt"
gs wf cancel <wrun_...>          # mid-run cancellation
gs wf rerun <wrun_...>           # recovery rerun after fixing failure
```

### Observable proof

- `journey2-runnerd-e2e.log` contains `--- PASS:` for all three `TestRunnerd*` tests (no `SKIP`), confirming real artifact promotion + HTTP `200` download, cache miss→hit, `write_paths` denial + revocation, mid-run cancellation, and mid-run server restart recovery.
- No `runnerd` child processes remain after test/runner shutdown.

## Gotchas

- **Failed-run artifact promotion caveat:** Verify your server revision when testing failed-run diagnostics — historically `PromoteArtifacts` in `src/server/postgres/workflow_v2_store.go` only promoted staged artifacts on succeeded runs; if testing failed-run diagnostic artifacts, confirm the run's `ListRunArtifacts` response explicitly rather than assuming staged uploads were promoted.
- **Label isolation:** Never reuse production runner labels (such as `prod-vm` or `gitslice-automation`) in verification workflows or test daemons; always use ephemeral run-specific labels (`art-cache-e2e`, `recovery-e2e`, or `verify-<run-id>`).
- **Bridge `curl` requirement:** `TestRunnerdArtifactAndCacheHTTPRoundTripE2E` invokes `curl` inside the bash workflow step; `docker.io/library/golang:1.24-bookworm` includes `curl`, whereas minimal Alpine containers may not.
- **Graceful runner stop:** Always stop test runners via context cancellation / `SIGINT` (`gs runner stop` for installed services), never `killall gs`, so runnerd flushes outbox buffers and cleans up its disposable workspace.
- **Ephemeral worktree cleanup:** `runnerd` deletes its disposable agent workspace on exit (`src/cli/internal/runnerd/agent_exec.go:147-151`); any proof you want to keep must be uploaded as a workflow artifact or written to `${EVIDENCE_DIR}` before exit.
