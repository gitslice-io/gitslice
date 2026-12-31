# Journey 1: Create, Modify, Check, and Land a Changeset

Proves the core Gitslice authoring loop end-to-end: initialize an isolated slice workspace, create a draft changeset, upload a second patchset revision, run and inspect required checks (including failing-check log tail surfacing and rerun), and land/submit cleanly to `main`.

## Sub-features

- Isolated slice checkout (`gs init` / `gs workspace init`) and local dirty-tree inspection (`gs status`, `gs diff`, `gs diff --stat`, `gs diff --name-only`).
- Changeset creation (`gs cs create` / `gs push --all --message ...`) and duplicate-create guard prompting patchset revision update.
- Multi-revision patchset updates (`gs cs update` / `gs push`) and server-side revision inspection (`gs cs show`, `gs cs versions`, `gs cs diff --from 1 --to 2`, `gs cs explain`).
- Required v2 checks configured in `.gitslice/config.yaml`, check verdict & log inspection (`gs cs checks`, `gs wf runs --changeset ...`, `gs wf logs <check>`, `gs wf rerun <check>`), and failing-check log tail on blocked submit.
- Landing / submitting (`gs cs submit` or `gs land --wait`) plus post-land clean workspace state and abandon lifecycle (`gs cs abandon`).

## How to get to it (user POV)

1. Authenticate `gs` against the target Gitslice server (`gs auth status --json` shows `"signed_in": true`).
2. Initialize a clean isolated workspace for a writable slice (e.g. `gs init acme/payment <ws-dir>` or a dedicated test slice `<account>/verify-<run-id>`).
3. Edit a file inside the slice root, create a draft changeset (`gs cs create --title "..." --json` or `gs push --all --message "..." --json`), inspect it with `gs cs show` and `gs cs explain`, modify the file again, and upload patchset v2 (`gs cs update --json` or `gs push --all`).
4. Inspect check verdicts and run logs (`gs cs checks`, `gs wf runs --changeset <cs-id>`, `gs wf logs <check>`). If a required check fails, observe the blocked submit log tail, fix the change or rerun the check (`gs wf rerun <check>`), and land with `gs cs submit` / `gs land --wait`.
5. Confirm `gs cs status <cs-id>` reports `status: submitted` and `gs status` reports `status: clean`.

## Driving it with `gs` CLI and real-Postgres `tests/cli`

### Automated real-Postgres E2E (Target A — Podman Postgres + Go 1.24)

With `${VERIFY_POD}` and `${EVIDENCE_DIR}` prepared per `src/.agents/skills/verify-gitslice/SKILL.md`:

```bash
podman run --rm --pod "${VERIFY_POD}" \
  -v "${SRC_DIR}:/src:ro" -v "${VERIFY_GOCACHE}:/gocache" \
  -e GOWORK=off -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod \
  -e GITSLICE_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable" \
  -w /src docker.io/library/golang:1.24-bookworm \
  go test -v -count=1 -timeout 10m ./tests/cli \
    -run '^(TestChangesetWorkflowCommandsAndServerDiff|TestChangesetStatusWatchAfterNoWatchSubmit|TestCheckCommandsAndFailingSubmitTail)$' \
  | tee "${EVIDENCE_DIR}/journey1-changeset-lifecycle.log"
```

What this exercises on real PostgreSQL + real in-process `gitslice-server` + compiled `gs` CLI logic:

- `TestChangesetWorkflowCommandsAndServerDiff` (`src/tests/cli/changeset_workflow_test.go`): `workspace init` → local `diff` (`--name-only`, `--stat`) → `cs create --json` → duplicate-create rejection → `cs show` / `cs list --status draft` / `cs versions` → file edit → `cs update --json` (patchset v2) → `cs diff --from 1 --to 2` → `cs explain` (`validation`, `submit_requirements`, `read_set`, `write_set`) → `cs submit` → `cs status` (`status: submitted`) → `cs abandon` (`status: abandoned`).
- `TestChangesetStatusWatchAfterNoWatchSubmit` (`src/tests/cli/changeset_workflow_test.go`): non-blocking `cs submit --no-watch --json` followed by `cs status --watch --watch-timeout 5s` reaching `status: submitted`.
- `TestCheckCommandsAndFailingSubmitTail` (`src/tests/cli/check_command_test.go`): seeds a required v2 check in `.gitslice/config.yaml`, starts a real `gs runner start` daemon, binds it via `gs slice set-runner`, attempts submit on a failing check (asserting `last lines of payment/unit` and `check-log-marker` surface on stderr), inspects `gs workflow runs --changeset`, `gs workflow logs unit`, `gs workflow logs payment/unit --tail 1`, `gs rpc call gitslice.core.v1.WorkflowService/ListRuns|ListRunLogs`, and triggers `gs workflow rerun unit`.

### Live interactive CLI drive (against Target B `:8080` or any isolated test slice)

```bash
export GS_SERVER_ADDR=localhost:8080 GS_INSECURE=1 GS_WEB_URL=http://localhost:8080 GS_DISABLE_SELF_UPDATE=1
WS_DIR="$(mktemp -d /tmp/gs-j1-ws-XXXXXX)"
SLICE_REF="<account>/verify-${VERIFY_RUN_ID}"

gs slice create "${SLICE_REF}" --include "/${SLICE_REF}" --visibility private
gs init "${SLICE_REF}" "${WS_DIR}"
printf 'v1\n' > "${WS_DIR}/hello.txt"
gs -C "${WS_DIR}" push --all --no-local-ci --message "verify j1 v1" --json | tee "${EVIDENCE_DIR}/j1-push-v1.json"
printf 'v2\n' > "${WS_DIR}/hello.txt"
gs -C "${WS_DIR}" push --all --no-local-ci --message "verify j1 v2" --json | tee "${EVIDENCE_DIR}/j1-push-v2.json"
gs -C "${WS_DIR}" cs diff --from 1 --to 2 | tee "${EVIDENCE_DIR}/j1-diff-1-2.patch"
gs -C "${WS_DIR}" cs explain | tee "${EVIDENCE_DIR}/j1-explain.txt"
gs -C "${WS_DIR}" cs checks --json | tee "${EVIDENCE_DIR}/j1-checks.json"
gs -C "${WS_DIR}" land --wait --json | tee "${EVIDENCE_DIR}/j1-land.json"
gs -C "${WS_DIR}" status | tee "${EVIDENCE_DIR}/j1-post-land-status.txt"
rm -rf "${WS_DIR}"
gs slice delete "${SLICE_REF}" --yes
```

### Observable proof

- `journey1-changeset-lifecycle.log` contains `--- PASS: TestChangesetWorkflowCommandsAndServerDiff`, `--- PASS: TestChangesetStatusWatchAfterNoWatchSubmit`, `--- PASS: TestCheckCommandsAndFailingSubmitTail`, and `PASS`.
- On a live drive: `j1-diff-1-2.patch` shows `-v1` / `+v2`, `j1-land.json` reports terminal landed/submitted status, and `j1-post-land-status.txt` shows `status: clean`.

## Gotchas

- **Missing `GITSLICE_TEST_DATABASE_URL` silently skips:** `startTestServer` (`src/tests/cli/testserver_test.go:61-64`) calls `t.Skip` when `GITSLICE_TEST_DATABASE_URL` is unset. Always confirm `--- PASS:` (never `--- SKIP:`) in the saved log.
- **Host Go version on `t420`:** Host `go` is `1.19.1`; running `go test` on the host fails to compile Go 1.24 syntax. Always run inside `docker.io/library/golang:1.24-bookworm` with `GOWORK=off`.
- **Running `go test ./...` at root skips sub-modules:** `src/tests/cli` belongs to the root `src/go.mod`, while `src/server` and `src/cli` are separate Go modules (`GOWORK=off`). Run `./tests/cli` from `src/`.
- **Duplicate `gs cs create` vs `gs push`:** Calling `gs cs create` twice in a workspace with an active draft intentionally errors and directs you to `gs cs update`; `gs push` automatically creates v1 when no draft is active and uploads v2+ when one is active.
- **Local CI hooks on non-container hosts:** Pass `--no-local-ci` when pushing verification drafts if `.gitslice/Dockerfile` local CI is not intended to execute during the push.
