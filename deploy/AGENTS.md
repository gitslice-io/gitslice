# Self-Hosted Deployment Agent Guide (`deploy/`)

Scoped rules, routing parity invariants, and smoke-test commands for self-hosted Gitslice deployments (zero external SaaS dependencies).

## Layout

- `deploy/docker-compose/` — single-host PoC stack: `docker-compose.yml` (Postgres 16, VersityGW S3, Dex OIDC, `gitslice-server`, `gitslice-web`, Caddy on `:8080`), `caddy/Caddyfile`, `dex/`, `.env.example`, and `smoke-test.sh`.
- `deploy/helm/gitslice/` — production Kubernetes chart (`values.yaml`, `templates/ingress.yaml`, pre-install/pre-upgrade `-migrate-only` Job, HA defaults).
- `deploy/README.md` — operator quick-start and air-gapped networking reference.

## Single-Host Routing Parity (Critical Invariant)

Every server-owned path must route to `gitslice-server` and never fall through to `gitslice-web`, and both reverse-proxy configs must stay in sync:

1. **Docker Compose Caddyfile (`deploy/docker-compose/caddy/Caddyfile`):**
   - Must keep `servers { protocols h1 h2 h2c }` so `gs` CLI gRPC/h2c works directly against the single-host `:8080` endpoint (as well as `:50051`).
   - Must route `/dex*`, `/gitslice.*`, `/grpc.*`, `/auth/oidc/*`, `/v1/objects/*`, `/git/*`, `/healthz`, `/readyz`, `/metrics`, `/mcp*`, `/og/*`, `/avatars/*` to their backends before falling through to `reverse_proxy gitslice-web:3000`.
2. **Helm Ingress (`deploy/helm/gitslice/templates/ingress.yaml`):**
   - Single-host block (`{{- if not $apiHost }}` .. `{{- if .Values.web.enabled }}`) must include `/gitslice.`, `/auth/oidc/`, `/v1/objects/`, `/git/`, `/mcp`.
   - Must preserve the split-host (`{{- if $apiHost }}`) routing block.
3. **Parity test:** `TestSelfHostedDeployRoutingConfigs` in `server/selfhost_e2e_test.go` fails immediately if either config drops a required handler or `h2c`.

## Self-Hosted Runtime Defaults

- HA & air-gapped defaults: `GITSLICE_IDLE_SLEEP=0`, `GITSLICE_CLUSTER_BUS=postgres`, `GITSLICE_RATELIMIT_BACKEND=postgres`, `GITSLICE_READYZ_CHECK_DB=1`, `GITSLICE_SHUTDOWN_DRAIN_DELAY=5s`, `OBJECT_STORE_TYPE=s3`, `GITSLICE_REQUIRE_DURABLE_STORE=1`.
- Web SSR container runs without Clerk: `PUBLIC_AUTH_PROVIDER=oidc`, `PUBLIC_SELF_HOSTED=1`, `PUBLIC_API_BASE_URL`, `INTERNAL_API_BASE_URL`.
- If PostgreSQL is behind PgBouncer transaction pooling, configure `GITSLICE_CLUSTER_BUS_DATABASE_URL` (`database.clusterBusUrlKey`) to a direct PostgreSQL URL for `LISTEN/NOTIFY`.

## Scoped Validation & E2E Commands

Run from `gitslice/src/` (flat checkout root `./`):

```bash
# Fast offline check of Caddyfile (h2c + routes) and Helm ingress.yaml parity
(cd server && GOWORK=off go test -count=1 . -run TestSelfHostedDeployRoutingConfigs)

# In-process single-host end-to-end test (OIDC, ConnectRPC, /v1/objects/*, logout)
(cd server && GOWORK=off go test -count=1 . -run TestSelfHostedSingleHostEndToEnd)
```

Against a running Docker Compose stack (`cd deploy/docker-compose && cp -n .env.example .env && docker compose up -d --build`):

```bash
# Go + gs CLI + Git smart-HTTP + OIDC + Web SSR/asset E2E (./tests/selfhost)
./smoke-test.sh

# Same suite plus Playwright real-browser E2E (public-smoke + selfhost-e2e)
./smoke-test.sh --web
```

See `.agents/skills/selfhost-e2e/SKILL.md` for full runbook and troubleshooting steps.
