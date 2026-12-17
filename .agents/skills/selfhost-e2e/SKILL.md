---
name: selfhost-e2e
description: Run and debug self-hosted Docker Compose, single-host routing parity, Go selfhost E2E, and Playwright real-browser E2E tests.
---

# Self-Hosted E2E Runbook

Use this skill when changing self-hosted deployment configs (`deploy/`), OIDC auth, single-host reverse-proxy routing, or web SSR/Playwright smoke flows.

## 1. Fast Offline Gates (Run First)

```bash
# Verifies Caddyfile (h2c + all server routes) and Helm ingress.yaml parity
(cd server && GOWORK=off go test -count=1 . -run TestSelfHostedDeployRoutingConfigs)

# In-process single-host topology E2E (mock Dex OIDC, ConnectRPC, /v1/objects/*, logout)
(cd server && GOWORK=off go test -count=1 . -run TestSelfHostedSingleHostEndToEnd)
```

## 2. Start Local Docker Compose Stack

```bash
cd deploy/docker-compose
cp -n .env.example .env
docker compose up -d --build
```

- Single-host URL: `http://localhost:8080` (Caddy with `protocols h1 h2 h2c`, Dex OIDC, VersityGW S3, PostgreSQL 16, `gitslice-server`, `gitslice-web`).
- Pre-seeded Dex test accounts: `admin@example.com` and `dev@example.com` (password: `password`).

## 3. Run Automated Smoke & Browser E2E Suites

From `deploy/docker-compose/`:

```bash
# Go + gs CLI + Git smart-HTTP + OIDC + Web SSR/asset suite (./tests/selfhost)
./smoke-test.sh

# Full suite including Playwright real-browser tests (public-smoke + selfhost-e2e)
./smoke-test.sh --web
```

Or run individual Playwright suites from `gitslice/web/`:

```bash
E2E_BASE_URL=http://localhost:8080 E2E_SERVER_ADDR=localhost:8080 E2E_TARGET=selfhost pnpm run test:e2e:public
E2E_BASE_URL=http://localhost:8080 E2E_SERVER_ADDR=localhost:8080 E2E_TARGET=selfhost pnpm run test:e2e:selfhost
```

## 4. Manual `gs` CLI Verification Against Local Stack

```bash
export GS_SERVER_ADDR=localhost:8080   # or 127.0.0.1:50051
export GS_INSECURE=1
export GS_WEB_URL=http://localhost:8080
export GS_DISABLE_SELF_UPDATE=1
gs auth login
```

## 5. Teardown & Troubleshooting

- Clean up volumes after testing: `docker compose down -v`.
- If `gs` fails over `:8080` but works over `:50051`, verify `protocols h1 h2 h2c` in `deploy/docker-compose/caddy/Caddyfile`.
- If browser SSR logs React `#418`/`#422` errors, check `web/AGENTS.md` hydration rules (`OidcAppAuthProvider`, `rootData?.oidcSession`).
