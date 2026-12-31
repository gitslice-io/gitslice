---
name: verify-gitslice
description: End-to-end verification entry point for Gitslice (gs CLI, gitslice-server, runnerd workflows/artifacts, and TanStack Start web UI). Use when proving real user behavior across changesets, runner jobs, OIDC/CLI auth, or browser views, capturing durable evidence before cleanup.
---

# Verify Gitslice

Cold-start verification runbook for proving Gitslice end-to-end the way a user drives it across its three primary surfaces:

- **`gs` CLI & changeset lifecycle** (`src/cli/`, `src/tests/cli/`, `src/tests/climem/`)
- **`runnerd` & Workflows v2** (`src/cli/internal/runnerd/`, `src/tests/cli/runnerd_e2e_test.go`)
- **Web UI + OIDC + single-host proxy** (`src/deploy/docker-compose/`, `src/tests/selfhost/`, `web/e2e/selfhost-e2e.spec.ts`)

Path note: paths below are written from a `gitslice/home` checkout (`src/...`, `web/...`). In a flat `gitslice/gitslice` checkout, drop the leading `src/` prefix (`deploy/...`, `docs/verification/...`, `tests/...`).

## Launch

Choose the smallest isolated target that exercises the real boundary your change touches. Always set an explicit persistent `EVIDENCE_DIR` **outside** any disposable workspace or container scratch directory before launching:

```bash
set -o pipefail
export VERIFY_RUN_ID="verify-$(date -u +%Y%m%dT%H%M%SZ)-$$"
export EVIDENCE_DIR="/tmp/gitslice-verify-evidence-${VERIFY_RUN_ID}"
export SRC_DIR="$(pwd)/src"   # or "$(pwd)" in a flat gitslice/gitslice checkout
test -f "${SRC_DIR}/go.mod"
mkdir -p "${EVIDENCE_DIR}"
```

### Target A: Isolated Postgres + Go 1.24 Container (CLI, Server & Runnerd E2E)

Use this target for Journeys 1 & 2 and whenever `docker compose` is unavailable or host `go` is `< 1.24` (e.g. `t420` has Go 1.19.1 on host). Multiple runs isolate cleanly side-by-side via unique Podman pod names, ephemeral loopback server ports, and per-test cloned Postgres databases.

```bash
export VERIFY_POD="gs-${VERIFY_RUN_ID}"
export VERIFY_PG="${VERIFY_POD}-pg"
export VERIFY_GOCACHE="/tmp/gocache-${VERIFY_RUN_ID}"
mkdir -p "${VERIFY_GOCACHE}"

podman pod create --name "${VERIFY_POD}"
podman run -d --pod "${VERIFY_POD}" --name "${VERIFY_PG}" \
  -e POSTGRES_HOST_AUTH_METHOD=trust \
  docker.io/library/postgres:16

# Wait until Postgres accepts SQL connections (not merely container Up)
for i in $(seq 1 30); do
  if podman exec "${VERIFY_PG}" pg_isready -U postgres -d postgres -h 127.0.0.1 >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
```

### Target B: Full Self-Hosted Stack (Caddy + Dex OIDC + Server + Web SSR)

Use this target for Journey 3 and full browser verification (see also `src/.agents/skills/selfhost-e2e/SKILL.md`):

```bash
(cd src/deploy/docker-compose && cp -n .env.example .env && docker compose up -d --build)

# Wait until migrations, gitslice-server, Dex, and Caddy all report usable readiness
for i in $(seq 1 60); do
  if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1 \
     && curl -fsS http://127.0.0.1:8080/dex/.well-known/openid-configuration >/dev/null 2>&1; then
    echo "selfhost stack ready at http://localhost:8080"
    break
  fi
  sleep 2
done
```

**Isolation warning (Target B):** `src/deploy/docker-compose/dex/config.yaml` hardcodes `issuer: http://localhost:8080/dex` and `redirectURIs: http://localhost:8080/auth/oidc/callback`, and binds `:8080` and `127.0.0.1:50051`. Refuse to double-drive a second Compose instance on the same host unless both `.env` ports and `dex/config.yaml` are isolated.

## Doctor

Run these read-only checks before driving any journey (and save output to `${EVIDENCE_DIR}/doctor.log`):

```bash
{
  echo "=== Host tools ==="
  gs version
  go version 2>/dev/null || echo "host go: missing"
  node -v 2>/dev/null || echo "node: missing"
  podman --version 2>/dev/null || docker --version 2>/dev/null || echo "container runtime: missing"
  podman compose version 2>/dev/null || docker compose version 2>/dev/null || echo "compose: unavailable"

  echo "=== Runner doctor ==="
  gs runner doctor || true

  echo "=== Target A (Podman Postgres + Go 1.24 image) ==="
  if [ -n "${VERIFY_PG:-}" ]; then
    podman exec "${VERIFY_PG}" pg_isready -U postgres -d postgres -h 127.0.0.1
    podman exec "${VERIFY_PG}" psql -U postgres -d postgres -tAc "SELECT version();"
    podman run --rm --pod "${VERIFY_POD}" docker.io/library/golang:1.24-bookworm go version
  fi

  echo "=== Target B (Live self-hosted stack on :8080) ==="
  if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1; then
    echo "readyz: ok"
    curl -fsS http://127.0.0.1:8080/dex/.well-known/openid-configuration | grep -o '"issuer":"[^"]*"'
    GS_SERVER_ADDR=localhost:8080 GS_INSECURE=1 GS_WEB_URL=http://localhost:8080 \
      GS_DISABLE_SELF_UPDATE=1 gs auth status --json || true
  else
    echo "selfhost :8080: not running (expected when verifying with Target A only)"
  fi
} | tee "${EVIDENCE_DIR}/doctor.log"
```

When driving Target A from a FUSE/lazyfs Gitslice workspace (`gs init --lazy`), verify that rootless Podman can read the mounted `src/` tree (use `--security-opt label=disable` if SELinux blocks bind mounts, or copy `src/` to a local temp dir if FUSE mount permissions prevent container access).

## Drive

Always run fast offline gates first, then drive the mapped journey matching your change:

```bash
# Fast offline routing + single-host topology parity (inside Go 1.24 container)
# Optional: add -v "$(go env GOMODCACHE):/gocache/mod" to reuse the host Go module cache.
podman run --rm --pod "${VERIFY_POD}" \
  -v "${SRC_DIR}:/src:ro" -v "${VERIFY_GOCACHE}:/gocache" \
  -e GOWORK=off -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod \
  -w /src/server docker.io/library/golang:1.24-bookworm \
  go test -v -count=1 . -run 'TestSelfHostedDeployRoutingConfigs|TestSelfHostedSingleHostEndToEnd' \
  | tee "${EVIDENCE_DIR}/offline-selfhost-gates.log"
```

| Journey | Primary Harness | Feature Map Doc |
| --- | --- | --- |
| 1. Create, modify, check, and land a changeset | `gs` CLI + `src/tests/cli/{changeset_workflow_test.go,check_command_test.go}` | [`01-changeset-lifecycle.md`](../../../docs/verification/01-changeset-lifecycle.md) |
| 2. Dispatch a runner job, inspect evidence/artifacts, and recover from failure | `gs runner` / `gs workflow` + `src/tests/cli/runnerd_e2e_test.go` | [`02-runner-evidence-recovery.md`](../../../docs/verification/02-runner-evidence-recovery.md) |
| 3. Authenticate through the CLI and verify the resulting changeset in the browser | `gs auth login` + `src/tests/selfhost/selfhost_e2e_test.go` + `web/e2e/selfhost-e2e.spec.ts` | [`03-cli-auth-browser-verify.md`](../../../docs/verification/03-cli-auth-browser-verify.md) |

Full feature map index: [`src/docs/verification/README.md`](../../../docs/verification/README.md).

## Evidence

Store all proof artifacts in `${EVIDENCE_DIR}` (never inside disposable workspaces, container volumes, or `/tmp/gs-work-*` scratch directories that Cleanup deletes).

Proof standards:

1. **Real user path:** Drive the compiled `gs` binary, real Postgres-backed `gitslice-server`, real `gs runner start`, or real Playwright Chromium browser — not internal test setters or mocked RPC handlers (except where a production boundary already isolates an external IdP, such as `TestSelfHostedSingleHostEndToEnd`).
2. **Action + resulting state + side effects:** Capture both the command/UI action and the observable state after it (JSON outputs, `gs cs status` / `gs cs checks`, `gs wf runs` / `gs wf logs`, HTTP `200` artifact download payload, Playwright page health guard / screenshot on browser flows).
3. **Structured transcripts:** Save `go test -v -json` or command stdout/stderr logs plus a manifest (`sha256sum`) in `${EVIDENCE_DIR}`.
4. **Honest stand-in caveats:** If you prove a journey on Target A (container Postgres + in-process server) instead of Target B (full Docker Compose + live Playwright browser), list every unverified Compose/browser step explicitly in your report. Never weaken a journey to make it pass.

## Cleanup

Tear down **only** the resources this run created. Never run `pkill`/`killall` by process name (other agents or runners on the host may own sibling `postgres`, `gs`, or `gitslice-server` processes).

```bash
# Target A teardown (Podman pod + Postgres + scratch build/mod cache)
if [ -n "${VERIFY_POD:-}" ]; then
  podman pod rm -f "${VERIFY_POD}"
fi
if [ -n "${VERIFY_GOCACHE:-}" ]; then
  # Go marks downloaded module files read-only (0444/0555); make writable before removal.
  chmod -R u+w "${VERIFY_GOCACHE}" 2>/dev/null || true
  rm -rf "${VERIFY_GOCACHE}"
fi

# Target B teardown (only if this run launched Compose)
# (cd src/deploy/docker-compose && docker compose down -v --remove-orphans)

# Verify zero containers remain from this run AND evidence survived cleanup
podman ps -a --filter "name=${VERIFY_POD}"
ls -la "${EVIDENCE_DIR}"
test -s "${EVIDENCE_DIR}/doctor.log"
```

## Feature Map & Maintenance

- Journey index: [`src/docs/verification/README.md`](../../../docs/verification/README.md) (placed under `src/docs/verification/` rather than `src/.agents/skills/verify-gitslice/features/` so `gs workspace agent-setup` single-file `SKILL.md` symlinks in `.claude/skills/`, `.codex/skills/`, `.agent/skills/`, `.opencode/skills/`, and `.pi/skills/` resolve `../../../docs/verification/...` without breaking, and `.gitslice/workflows/daily-docs-consistency.yaml` already covers `src/docs/**` and `src/**/SKILL.md`).
- When CLI commands, runner endpoints, or web routes change, update the matching journey file and re-prove it before landing (see `src/.agents/skills/doc-and-skill-sync/SKILL.md`).
