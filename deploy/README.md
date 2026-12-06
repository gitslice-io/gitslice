# Self-Hosting Gitslice (`gitslice:deploy`)

Gitslice can be self-hosted inside a private VPC or air-gapped network with **zero external SaaS dependencies** (no Clerk, no Cloudflare Workers, no Cloudflare R2, no outbound telemetry).

- **Public slice:** [`gitslice:deploy`](https://gitslice.io/slices/gitslice/deploy) (`/gitslice/src/deploy`) — check out with `gs init gitslice:deploy ./gitslice-deploy`
- **Sibling web slice:** [`gitslice:web`](https://gitslice.io/slices/gitslice/web) (`/gitslice/web`) — override `GITSLICE_WEB_CONTEXT` when running Docker Compose outside a full `/gitslice` checkout.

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

### 4. Upgrading through Migration `0083_per_account_refs.sql`

Migration `0083_per_account_refs.sql` introduces per-account refs (`refs/accounts/<account>/main`) and changes `path_heads`'s primary key from `(path)` to `(target_ref, path)`:

- **PostgreSQL:** Older `gitslice-server` pods execute `INSERT INTO path_heads (...) ON CONFLICT (path) DO UPDATE ...`, which fails once `path_heads_pkey` changes to `(target_ref, path)`. Drain or scale down pre-`0083` server pods before or alongside running `-migrate-only` / Helm `pre-upgrade`, then roll out the new pods.
- **MySQL / TiDB:** `0083_per_account_refs.sql` rebuilds `path_heads` using an atomic multi-table swap (`RENAME TABLE path_heads TO path_heads_old, path_heads_v2 TO path_heads; DROP TABLE path_heads_old;`) so there is zero missing-table window; draining pre-`0083` pods during the brief copy/swap still avoids concurrent writes against the legacy schema.
- Existing accounts remain on `refs/global/main` after migration until `GITSLICE_PER_ACCOUNT_REFS=1` (`server.storage.perAccountRefs=true` in Helm) is enabled for newly created accounts or individual accounts are migrated.

---

## Horizontal Scaling & Storage Tuning

All scaling knobs default to safe values matching `server/config.go` and are exposed in both `deploy/helm/gitslice/values.yaml` and `deploy/docker-compose/`:

| Environment Variable | Helm Value | Default | Purpose |
| --- | --- | --- | --- |
| `GITSLICE_READ_DATABASE_URL` | `database.readUrlKey` (Secret key) | unset (primary DB) | Optional read replica URL for lag-tolerant read-only queries (`GetCommit`, tree/diff/blame/search metadata, packed object location lookups). |
| `GITSLICE_READ_DB_MAX_OPEN_CONNS` | `database.readMaxOpenConns` | `0` (backend default) | Max open connections on the read-replica pool. |
| `GITSLICE_OBJECT_CACHE_BYTES` | `server.storage.objectCacheBytes` | `268435456` (256 MiB) | In-memory object store LRU budget (bytes; `0` disables). |
| `GITSLICE_TREE_FORMAT` | `server.storage.treeFormat` | `auto` | Merkle tree format written on mutations: `auto` (v1 flat <= threshold, chunked binary `gitslice.tree.v2` Prolly-tree above), `v1`, or `v2`. All modes read both v1 and v2 transparently. |
| `GITSLICE_TREE_MAX_FLAT_ENTRIES` | `server.storage.treeMaxFlatEntries` | `1024` | Directory entry count above which `auto` and `v2` write chunked binary Prolly-tree nodes. |
| `GITSLICE_PACKED_LOC_CACHE_SIZE` | `server.storage.packedLocCacheSize` | `524288` | Entry capacity of the 64-way lock-striped packed object location LRU cache. |
| `GITSLICE_PER_ACCOUNT_REFS` | `server.storage.perAccountRefs` | `0` (`false`) | When `1`/`true`, newly created accounts initialize an isolated `refs/accounts/<account>/main` ref instead of sharing `refs/global/main`, eliminating cross-account commit serialization. |

---

## Enterprise Networking & Air-Gapped Configuration

- **Internal Git Mirrors & Webhooks:** Set `GITSLICE_OUTBOUND_ALLOWLIST="git.corp.internal,*.ghe.corp.com,10.20.0.0/16"` to allow internal targets while **always** blocking link-local and cloud metadata IPs (`169.254.169.254`, `fe80::/10`, `fd00:ec2::254`). HTTPS is required unless `GITSLICE_OUTBOUND_ALLOW_INSECURE_HTTP=1`.
- **Corporate Proxies & Root CAs:** Mount your corporate CA bundle and set `SSL_CERT_FILE=/etc/ssl/certs/corp-ca.pem` on `gitslice-server` and `gs` clients. Set `GITSLICE_OUTBOUND_USE_PROXY=1` along with `HTTPS_PROXY`/`NO_PROXY` if outbound webhooks/mirrors must traverse a corporate proxy.
- **Air-Gapped CLI (`gs`):** Set `GS_DISABLE_SELF_UPDATE=1` to disable all `gs upgrade` and background release/skill lookups, or set `GS_RELEASES_BASE_URL=https://artifacts.corp.internal/gitslice/releases` to point `gs upgrade` at an internal mirror.
- **High Availability:** The Helm chart and Docker Compose stack default to `GITSLICE_IDLE_SLEEP=0`, `GITSLICE_CLUSTER_BUS=postgres`, `GITSLICE_RATELIMIT_BACKEND=postgres`, `GITSLICE_READYZ_CHECK_DB=1`, and `GITSLICE_SHUTDOWN_DRAIN_DELAY=5s`. If PostgreSQL sits behind PgBouncer in transaction pooling mode, set `database.clusterBusUrlKey` (`GITSLICE_CLUSTER_BUS_DATABASE_URL`) to a direct non-pooled PostgreSQL URL for `LISTEN/NOTIFY`.
