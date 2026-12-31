# Journey 3: Authenticate Through the CLI and Verify the Resulting Changeset in the Browser

Proves the cross-surface identity and review loop end-to-end: sign into Gitslice via Dex OIDC in the browser, approve a real `gs auth login` browser code flow (`/cli-login?code=...`), create and submit a changeset with the approved CLI session, inspect the slice file and changeset diff/comment/submit flow in the browser, verify public anonymous viewing and mobile viewport anchoring, and confirm OIDC logout immediately revokes the session.

## Sub-features

- Single-host reverse-proxy routing parity (`Caddyfile` `h1 h2 h2c` + Helm `ingress.yaml`) for `/dex*`, `/gitslice.*`, `/grpc.*`, `/auth/oidc/*`, `/v1/objects/*`, `/git/*`, `/healthz`, `/readyz`, `/mcp*`, and web SSR fallback.
- Browser OIDC Authorization Code + PKCE sign-in via Dex (`admin@example.com` / `password`), first-login username selection (`Choose your username`), and HttpOnly session cookie → `POST /auth/oidc/token`.
- Real `gs auth login --server <addr> --web-url <url>` opening `/cli-login?code=...`, browser approval (`Authorization complete`), and CLI completion (`gs auth status --json` → `"signed_in": true`).
- Agent browser handoff variant: `gs auth web-login` minting a scoped, revocable `/agent-login?returnTo=...#key=...` link and rejecting unsafe open-redirect `--path` targets.
- CLI slice creation and changeset submission (`gs create --all --message ... --submit --json`) verified in the browser at `/slices/<account>/<slice>` and `/cs/<changeset_id>`.
- Web review interactions: File actions → Edit → Save → `/cs/<id>`, Split/Unified diff toggle (`aria-pressed`), inline diff comment (`button[aria-label^="Comment on line"]`), Submit (`Submitted`), Workflows hub (`/accounts/<account>?tab=workflows`), Pixel 7 mobile Checkout menu bounds, public anonymous `/slices/...` & `/read/...` rendering, and OIDC logout (`POST /auth/oidc/token` returns `401`).

## How to get to it (user POV)

1. Open the self-hosted portal (`http://localhost:8080/`), click **Sign in with SSO**, and sign into Dex (`admin@example.com` / `password`; complete **Choose your username** if the database is fresh).
2. Confirm the account menu trigger (`button[aria-label^="Account menu:"]`) is visible with zero error boundaries.
3. Run `gs auth login --server localhost:8080 --web-url http://localhost:8080` in a clean CLI `HOME`, open the printed `/cli-login?code=...` URL in the signed-in browser, confirm **Authorization complete**, and verify `gs auth status --json` reports `"signed_in": true`.
4. Create an ephemeral slice, edit a file, and submit a changeset with `gs create --all --message "..." --submit --json`.
5. Open `/slices/<account>/<slice>` and `/cs/<changeset_id>` in the browser: verify the file content, changeset title, diff hunks, Split/Unified toggle, inline review comment, web edit + submit, and zero page/console/asset errors.
6. Sign out from the account menu (**Sign out**), confirm redirect to `/login`, and verify `POST /auth/oidc/token` returns HTTP `401`.

## Driving it with `gs auth login` and Playwright (`web/e2e/selfhost-e2e.spec.ts`)

### Fast offline & in-process gates (Target A — no Docker Compose required)

Run these first (or when proving auth/routing on a host without `docker compose` / Chromium):

```bash
# 1. Single-host Caddy/Helm routing parity + in-process OIDC/ConnectRPC/objects/logout E2E
podman run --rm \
  -v "${SRC_DIR}:/src:ro" -v "${VERIFY_GOCACHE}:/gocache" \
  -e GOWORK=off -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod \
  -w /src/server docker.io/library/golang:1.24-bookworm \
  go test -v -count=1 . \
    -run '^(TestSelfHostedDeployRoutingConfigs|TestSelfHostedSingleHostEndToEnd)$' \
  | tee "${EVIDENCE_DIR}/journey3-inprocess-selfhost.log"

# 2. Scoped revocable CLI -> browser login link (gs auth web-login)
podman run --rm \
  -v "${SRC_DIR}:/src:ro" -v "${VERIFY_GOCACHE}:/gocache" \
  -e GOWORK=off -e GOCACHE=/gocache/build -e GOMODCACHE=/gocache/mod \
  -w /src docker.io/library/golang:1.24-bookworm \
  go test -v -count=1 ./tests/climem \
    -run '^TestAuthWebLoginMintsScopedRevocableLink$' \
  | tee "${EVIDENCE_DIR}/journey3-climem-web-login.log"
```

### Full live stack + real Chromium browser drive (Target B — Docker Compose + Playwright)

With Target B booted (`http://localhost:8080/readyz` returning 200 per `src/.agents/skills/verify-gitslice/SKILL.md`):

```bash
# 1. Go + gs CLI + Git smart-HTTP + OIDC + Web SSR/asset E2E (./tests/selfhost)
(
  cd src
  GITSLICE_SELFHOST_BASE_URL=http://localhost:8080 \
  GITSLICE_SELFHOST_DIRECT_GRPC_ADDR=127.0.0.1:50051 \
    go test -v -count=1 ./tests/selfhost
) | tee "${EVIDENCE_DIR}/journey3-selfhost-go.log"

# 2. Playwright real-browser E2E: Dex SSO -> gs auth login -> CLI submit -> Web slice/diff/comment -> logout
(
  cd web
  E2E_BASE_URL=http://localhost:8080 \
  E2E_SERVER_ADDR=localhost:8080 \
  E2E_TARGET=selfhost \
    pnpm run test:e2e:selfhost
) | tee "${EVIDENCE_DIR}/journey3-playwright-selfhost.log"

# Or run both Go + public-smoke + selfhost-e2e via the repo wrapper:
# (cd src/deploy/docker-compose && ./smoke-test.sh --web) | tee "${EVIDENCE_DIR}/journey3-smoke-web.log"
```

Stable UI selectors verified against `web/e2e/selfhost-e2e.spec.ts`:

- SSO login link: `getByRole("link", { name: "Sign in with SSO" })`
- Dex form inputs: `input[name="login"]`, `input[name="password"]`, `button[type="submit"]`
- First-login username heading: `getByRole("heading", { name: "Choose your username" })`
- Authenticated account menu: `button[aria-label^="Account menu:"]` → `getByRole("menuitem", { name: "Sign out" })`
- CLI approval confirmation: `getByText(/Authorization complete/i)`
- File edit & diff review: `getByRole("button", { name: "File actions" })` → `getByRole("menuitem", { name: "Edit" })`, `getByLabel("File content")`, `getByRole("button", { name: /^split$/i })`, `getByRole("button", { name: /^unified$/i })`, `button[aria-label^="Comment on line"]`, `getByLabel("Review comment")`.

### Observable proof

- **Target B (full proof):** `journey3-selfhost-go.log` passes `TestSelfHostHealthAndRouting`, `TestSelfHostWebSSRAndAssets`, and `TestSelfHostOIDCAndCLIEndToEnd`; `journey3-playwright-selfhost.log` passes `web/e2e/selfhost-e2e.spec.ts` with `attachPageHealthGuard` reporting zero `pageErrors`, zero `consoleErrors`, and zero `failedAssets`, and `POST /auth/oidc/token` returning `401` post-logout. Copy any Playwright traces/screenshots from `web/test-results/` into `${EVIDENCE_DIR}` before cleanup.
- **Target A (in-process stand-in):** `journey3-inprocess-selfhost.log` and `journey3-climem-web-login.log` pass `TestSelfHostedDeployRoutingConfigs`, `TestSelfHostedSingleHostEndToEnd`, and `TestAuthWebLoginMintsScopedRevocableLink`. When reporting Target A only, explicitly list the unverified Target B steps (live Docker Compose boot, Dex container login form, real Chromium Playwright SSR/hydration, `/cli-login?code=...` browser approval, and live `web/` diff/comment/logout UI).

## Gotchas

- **Suppress host browser popups during automated `gs auth login`:** `web/e2e/selfhost-e2e.spec.ts:64-69` prepends no-op `open` and `xdg-open` shims to `PATH` and isolates `HOME` while stripping `GS_*` / `GITSLICE_*` / `*_PROXY` env vars so `gs auth login` never opens a desktop tab or mutates `~/.gitslice`.
- **Pre-build `gs` when host `go < 1.24`:** `web/e2e/selfhost-e2e.spec.ts:71-81` compiles `./cmd/gs` using host `go` unless `E2E_GS_BIN` points to an already-compiled Go 1.24 `gs` binary (and `src/tests/selfhost/selfhost_e2e_test.go:73` respects `GITSLICE_SELFHOST_GS_BIN`). Set `E2E_GS_BIN` / `GITSLICE_SELFHOST_GS_BIN` when running on hosts with older Go.
- **`smoke-test.sh --web` assumes sibling `web/` path:** `src/deploy/docker-compose/smoke-test.sh:51` runs `cd "${REPO_ROOT}/web"`. In a `gitslice/home` checkout, `REPO_ROOT` is `src/`, whereas `web/` sits at `../web` (matching `GITSLICE_WEB_CONTEXT:-../../../web` in `docker-compose.yml:174`); invoke Playwright directly from `web/` if `smoke-test.sh --web` cannot find `src/web`.
- **Signed-out `/auth/oidc/token` `401` noise:** Signed-out OIDC pages probe `POST /auth/oidc/token` to detect an HttpOnly cookie; `attachPageHealthGuard` (`web/e2e/helpers.ts:30-32`) intentionally ignores that specific `401` while failing on any other console error, page error, or `/assets/*` `>= 400` response.
- **No concurrent Compose stacks on `:8080`:** Dex's static `issuer` and `redirectURIs` in `src/deploy/docker-compose/dex/config.yaml` are pinned to `http://localhost:8080`. Tear down with `docker compose down -v --remove-orphans` after verification.
