# Self-Hosting Gitslice

Gitslice can be self-hosted inside a private VPC or air-gapped network with **zero external SaaS dependencies** (no Clerk, no Cloudflare Workers, no Cloudflare R2, no outbound telemetry).

## Architecture

- **`gitslice-server`** (`Dockerfile`): Single static Go binary serving gRPC + Connect HTTP/2, immutable object reads (`/v1/objects/*`), Git smart-HTTP (`/git/*`), server-owned OIDC browser auth (`/auth/oidc/*`), `/healthz`, `/readyz`, and `/metrics`.
- **`gitslice-web`** (`web/Dockerfile`): Containerized TanStack Start / Nitro Node SSR frontend configured entirely via runtime environment variables (`PUBLIC_API_BASE_URL`, `INTERNAL_API_BASE_URL`, `PUBLIC_AUTH_PROVIDER=oidc`, `PUBLIC_SELF_HOSTED=1`).
- **PostgreSQL 16+**: Source-of-truth metadata, revocable sessions, HA `LISTEN/NOTIFY` cluster bus (`GITSLICE_CLUSTER_BUS=postgres`), singleton worker leases, and distributed rate limiting (`GITSLICE_RATELIMIT_BACKEND=postgres`).
- **S3-Compatible Object Storage**: AWS S3 (with IRSA / EKS Pod Identity / EC2 IAM roles), MinIO, Ceph, GCS S3-interop, or Cloudflare R2 (`OBJECT_STORE_TYPE=s3`, `GITSLICE_REQUIRE_DURABLE_STORE=1`).
- **OIDC Identity Provider**: Any OIDC-compliant IdP (Okta, Entra ID, Keycloak, Dex, Google Workspace, Authentik).

---

## Quick Start: Local / PoC with Docker Compose

The bundled Docker Compose stack starts PostgreSQL 16, VersityGW (S3-compatible object storage), Dex (local OIDC IdP), `gitslice-server`, `gitslice-web`, and Caddy on `http://localhost:8080`:

```bash
cd deploy/docker-compose
cp .env.example .env
docker compose up -d --build
```

Open `http://localhost:8080` and click **Sign in with SSO**:
- Pre-seeded Dex users: `admin@example.com` or `dev@example.com`, password `password`.

Run the automated end-to-end suite (`gs` CLI, Git smart-HTTP, OIDC, `/v1/objects/*`, and Web SSR/asset checks):

```bash
./smoke-test.sh
# Also run the Playwright real-browser E2E suite (OIDC SSO, gs auth login approval,
# slice/diff viewing, stale-chunk recovery, and logout):
./smoke-test.sh --web
```

Connect the `gs` CLI to your local self-hosted instance (either through Caddy's single-host `h2c` endpoint on `:8080` or directly on `:50051`):

```bash
export GS_SERVER_ADDR=localhost:8080   # or 127.0.0.1:50051
export GS_INSECURE=1
export GS_WEB_URL=http://localhost:8080
export GS_DISABLE_SELF_UPDATE=1
gs auth login
```

---

## Production Kubernetes Deployment (Helm)

The starter chart lives at `deploy/helm/gitslice/`. It assumes external PostgreSQL (RDS / Cloud SQL / Patroni), external S3-compatible object storage, and your corporate OIDC IdP.

### 1. Create Kubernetes Secrets

```bash
kubectl create secret generic gitslice-db \
  --from-literal=database-url='postgres://user:pass@postgres.internal:5432/gitslice?sslmode=require'

kubectl create secret generic gitslice-app-secrets \
  --from-literal=secrets-key="$(openssl rand -base64 32)" \
  --from-literal=oidc-cookie-secret="$(openssl rand -base64 32)" \
  --from-literal=metrics-token="$(openssl rand -hex 24)"

kubectl create secret generic gitslice-oidc \
  --from-literal=oidc-client-secret='<client-secret-from-idp>'
```

If you use AWS IRSA / EKS Pod Identity, omit `objectStore.existingSecret` and annotate `serviceAccount.annotations` with `eks.amazonaws.com/role-arn`. Otherwise, create an `objectStore.existingSecret` containing `s3-access-key-id` and `s3-secret-access-key`.

### 2. Configure Your OIDC IdP

Register an OIDC Web Application with:
- **Redirect URI:** `https://gitslice.corp.example.com/auth/oidc/callback`
- **Grant type:** Authorization Code with PKCE (`S256`)
- **Scopes:** `openid profile email` (plus `groups` if using `OIDC_REQUIRED_GROUP`)

### 3. Install with Helm

```bash
helm upgrade --install gitslice ./deploy/helm/gitslice \
  --namespace gitslice --create-namespace \
  --set global.publicUrl=https://gitslice.corp.example.com \
  --set objectStore.bucket=my-gitslice-objects \
  --set objectStore.region=us-west-2 \
  --set oidc.issuerUrl=https://corp.okta.com/oauth2/default \
  --set oidc.clientId=0oa... \
  --set oidc.allowedDomains=corp.example.com
```

Helm runs `gitslice-server -migrate-only` as a `pre-install` / `pre-upgrade` Job before rolling out new server pods.

---

## Enterprise Networking & Air-Gapped Configuration

- **Internal Git Mirrors & Webhooks:** Set `GITSLICE_OUTBOUND_ALLOWLIST="git.corp.internal,*.ghe.corp.com,10.20.0.0/16"` to allow internal targets while **always** blocking link-local and cloud metadata IPs (`169.254.169.254`, `fe80::/10`, `fd00:ec2::254`). HTTPS is required unless `GITSLICE_OUTBOUND_ALLOW_INSECURE_HTTP=1`.
- **Corporate Proxies & Root CAs:** Mount your corporate CA bundle and set `SSL_CERT_FILE=/etc/ssl/certs/corp-ca.pem` on `gitslice-server` and `gs` clients. Set `GITSLICE_OUTBOUND_USE_PROXY=1` along with `HTTPS_PROXY`/`NO_PROXY` if outbound webhooks/mirrors must traverse a corporate proxy.
- **Air-Gapped CLI (`gs`):** Set `GS_DISABLE_SELF_UPDATE=1` to disable all `gs upgrade` and background release/skill lookups, or set `GS_RELEASES_BASE_URL=https://artifacts.corp.internal/gitslice/releases` to point `gs upgrade` at an internal mirror.
- **High Availability:** The Helm chart and Docker Compose stack default to `GITSLICE_IDLE_SLEEP=0`, `GITSLICE_CLUSTER_BUS=postgres`, `GITSLICE_RATELIMIT_BACKEND=postgres`, `GITSLICE_READYZ_CHECK_DB=1`, and `GITSLICE_SHUTDOWN_DRAIN_DELAY=5s`. If PostgreSQL sits behind PgBouncer in transaction pooling mode, set `database.clusterBusUrlKey` (`GITSLICE_CLUSTER_BUS_DATABASE_URL`) to a direct non-pooled PostgreSQL URL for `LISTEN/NOTIFY`.
