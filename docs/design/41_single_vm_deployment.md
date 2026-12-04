# 41. Single-VM Backend & PostgreSQL Deployment

Status: proposed (2026-11-26).

## Goal

Move the production `gitslice-server` API backend (currently Cloud Run `gitslice-prod` in `us-west1`) and PostgreSQL metadata store (currently Neon) onto a single self-managed Linux VM, while keeping durable object storage on Cloudflare R2 and edge services on Cloudflare Workers.

Specifically, this design aims to:

1. **Eliminate cold starts and remote DB latency.** Running `gitslice-server` and PostgreSQL on the same host removes Neon scale-to-zero wakeups, Cloud Run cold starts, and cross-region network round trips on submit/publish transactions.
2. **Simplify runtime workarounds.** Remove Cloud Run CPU-throttling workarounds (`GITSLICE_SELF_URL` self-requests for Git cover compaction and mirror pushes) and keep the Git projection cache warm on persistent local disk.
3. **Expose zero database ports and zero public origin ports.** Keep PostgreSQL strictly on `127.0.0.1:5432` and route `api.gitslice.io` exclusively through Cloudflare.
4. **Survive complete VM destruction.** Maintain encrypted off-site PostgreSQL backups in Cloudflare R2 (with continuous WAL archiving for point-in-time recovery) and a repeatable rebuild runbook with a ~15-minute RTO.

### Non-Goals

- Moving the web app (`gitslice.io`), CI doorbell (`doorbell.gitslice.io`), automation dispatcher (`triggers.gitslice.io`), or object store (`R2`) off Cloudflare.
- Multi-region HA or active-active PostgreSQL replication (a single-VM deployment explicitly trades multi-AZ automatic failover for low fixed cost, simplicity, and fast local I/O).
- Running heavy CI builds on the same VM that serves production traffic.

---

## Target Host Baseline

The target VM (`racknerd-a2989bf`) has the following specifications:

| Resource | Spec |
| --- | --- |
| OS / Kernel | Ubuntu 24.04 LTS (`x86_64`, Linux 6.8) |
| Virtualization | KVM (full virtualization) |
| CPU | 4 vCPUs (Intel Xeon Gold 6152 @ 2.10 GHz) |
| Memory | 3.8 GiB RAM + 2.0 GiB swap |
| Storage | 60 GB virtual disk (`ext4`, ~52 GB free) |

For reference, `gitslice-prod` on Cloud Run currently runs with `1 vCPU`, `1 GiB` RAM (`GOMEMLIMIT=768MiB`), and a `256 MiB` in-process object cache (`cloudbuild.yaml`), so this VM provides comfortable headroom for both `gitslice-server` and PostgreSQL when memory limits are explicitly configured.

---

## Architecture

```text
  gs CLI / git / Web Worker (gitslice.io) / Doorbell / Triggers
                             │
                             ▼ (HTTPS / HTTP/2 / gRPC)
                  ┌──────────────────────┐
                  │   Cloudflare Edge    │  api.gitslice.io (gRPC enabled)
                  └──────────┬───────────┘
                             │ outbound encrypted tunnel (no open VM ports)
  ┌──────────────────────────┼───────────────────────────────────────────┐
  │ Production VM (Ubuntu 24.04, ufw default-deny)                       │
  │                          ▼                                           │
  │   cloudflared (systemd) ─► local TLS proxy (127.0.0.1:8443, h2)      │
  │                                  │                                   │
  │                                  ▼ (h2c: gRPC + Connect + REST + Git)│
  │                         gitslice-server (127.0.0.1:8080, systemd)    │
  │                            │           │              │              │
  │               ┌────────────┘           │              └────────┐     │
  │               ▼                        ▼                       ▼     │
  │     PostgreSQL 16             /var/lib/gitslice/        Cloudflare   │
  │    (127.0.0.1:5432)              git-cache                  R2       │
  │               │              (persistent disk)       (blobs & trees) │
  │               ▼                                                      │
  │    WAL-G / pgBackRest ────────────────────────────► Cloudflare R2    │
  │    (encrypted WAL + base backups)                   (db-backups)     │
  └──────────────────────────────────────────────────────────────────────┘
```

### What Stays Off-VM

- **Cloudflare R2 (object store):** Keep `OBJECT_STORE_TYPE=r2` and `GITSLICE_REQUIRE_R2=1`. Blobs, commit trees, and packed objects stay durable outside the VM and do not grow the 52 GB root disk.
- **Cloudflare Workers:** `gitslice.io` (web SSR), `doorbell.gitslice.io`, and `triggers.gitslice.io` remain unchanged; they continue calling `https://api.gitslice.io`.
- **Clerk & PostHog:** Auth verification (JWKS + Backend API for verified agent-claim emails) and analytics remain unchanged.

---

## Ingress: Cloudflare-Only Exposure

`gitslice-server` multiplexes **native gRPC (HTTP/2)**, **Connect**, **JSON/REST**, **Streamable HTTP MCP (`/mcp`)**, **Git smart HTTP (`/git/`)**, and operational endpoints (`/healthz`, `/readyz`, `/metrics`) on a single `h2c` listener (`server/server.go`).

### Recommended: Option A — Cloudflare Tunnel (`cloudflared`)

- **Zero open inbound ports:** `cloudflared` maintains outbound-only encrypted connections from the VM to Cloudflare's edge. `ufw` remains default-deny for all incoming traffic (except SSH, or zero public ports if SSH is moved behind Tailscale).
- **Local HTTP/2 termination for native gRPC:** `cloudflared` requires an HTTPS local origin to use `http2Origin: true` (which native gRPC traffic needs). Run a lightweight local reverse proxy (nginx or Caddy) listening on `127.0.0.1:8443` with a local TLS certificate (or Cloudflare Origin CA cert) that forwards:
  - gRPC paths (`application/grpc` / HTTP/2) via `grpc_pass` (or h2c upstream in Caddy), and
  - Connect, REST, `/mcp`, `/git/`, `/healthz`, `/readyz`, `/metrics` via HTTP proxy with streaming/buffering disabled for `/git/` and Connect streams (`proxy_buffering off`, `proxy_request_buffering off`, 30m stream timeouts).
- **Cloudflare zone requirements:**
  - Enable **Network → gRPC** on the `gitslice.io` zone.
  - Point `api.gitslice.io` CNAME to `<tunnel-id>.cfargotunnel.com` (proxied).
- **Real client IP forwarding:** The local proxy sets `X-Forwarded-For` from `CF-Connecting-IP`. Because `gitslice-server` trusts loopback proxies by default when `GITSLICE_TRUSTED_PROXIES` is empty (`server/config.go`), per-IP HTTP rate limiting and agent-signup rate limiting see the true client IP without allowing external spoofing.

### Alternative: Option B — Direct Cloudflare Proxy + nginx (Origin CA + mTLS)

If a direct origin connection is preferred over `cloudflared`:

1. Adapt `ops/nginx.conf` (which already includes Cloudflare `set_real_ip_from` ranges, Origin CA TLS on `:443`, and gRPC/Git routing) to also proxy all current routes (`/mcp`, `/healthz`, `/readyz`, `/metrics`, Connect JSON/protobuf requests, avatar/social images, and all `gitslice.core.v1.*` services).
2. Restrict `ufw` port `443` strictly to Cloudflare's published IPv4/IPv6 ranges, refreshed automatically via a weekly `systemd` timer.
3. Enable **Cloudflare Authenticated Origin Pulls (mTLS)** in nginx (`ssl_verify_client on` with Cloudflare's Origin Pull CA) so direct requests to the VM's public IP are rejected even if an attacker originates from Cloudflare infrastructure.

### Cloudflare Proxy Caveat

Cloudflare Free/Pro plans cap single HTTP request bodies at **100 MB**. Normal `gs` CLI operations stream and chunk blobs over gRPC/Connect and are unaffected; only a single `git push` exceeding 100 MB would hit the proxy limit.

---

## Host & Database Security

1. **OS hardening:**
   - SSH: key-only authentication (`PasswordAuthentication no`, `PermitRootLogin prohibit-password` or dedicated sudo user), plus `fail2ban` on `sshd`.
   - Firewall: `ufw default deny incoming`, `ufw default allow outgoing`, allow SSH only (or restrict SSH to Tailscale/static IP).
   - Updates: enable `unattended-upgrades` for security patches.
2. **PostgreSQL isolation:**
   - Bind strictly to `listen_addresses = 'localhost'` (and local Unix domain socket); never listen on `0.0.0.0` or the public interface.
   - `pg_hba.conf`: require `scram-sha-256` on `127.0.0.1/32` and `::1/128`.
   - Create a dedicated least-privilege application role `gitslice` owning the `gitslice` database; reserve `postgres` superuser for administration and backups.
3. **Service isolation & secrets:**
   - Run `gitslice-server` as a dedicated unprivileged system user `gitslice` (no login shell).
   - Store runtime environment variables and secrets in `/etc/gitslice/server.env` (`chown root:gitslice`, `chmod 0640`). Never commit it or store plaintext copies in `/root/workspace`.
   - Harden the `systemd` unit with `NoNewPrivileges=true`, `PrivateTmp=true`, `ProtectSystem=strict`, `ProtectHome=true`, and `ReadWritePaths=/var/lib/gitslice`.
   - Ensure `git` and `ca-certificates` are installed on the host (required by `internal/gitcompat` and TLS to R2/Clerk).

---

## Resource Sizing & Backend Configuration

### Memory Budget (3.8 GiB RAM + 2.0 GiB Swap)

| Component | Target Budget | Settings |
| --- | --- | --- |
| PostgreSQL 16 | ~1.2 GiB | `shared_buffers = 1GB`, `effective_cache_size = 2GB`, `work_mem = 16MB`, `maintenance_work_mem = 128MB`, `max_connections = 64` |
| `gitslice-server` | ~1.5 GiB ceiling | `GOMEMLIMIT=1536MiB`, `GITSLICE_OBJECT_CACHE_BYTES=268435456` (256 MiB) |
| `cloudflared` + proxy + OS + `git` | ~1.1 GiB headroom | OS page cache, `git http-backend` subprocesses, backup workers |

Notes:
- `internal/postgres/db.go` configures `SetMaxOpenConns(32)` and `SetMaxIdleConns(32)`. Setting PostgreSQL `max_connections = 64` leaves ample headroom for `-migrate-only` runs, WAL backups, and operator `psql` sessions without risking memory exhaustion from idle backends.
- Set `MemoryMax=2G` on `gitslice-server.service` and `OOMScoreAdjust=-500` on `postgresql.service` so an unexpected memory spike in a Git pack operation cannot OOM-kill PostgreSQL.

### Disk Hygiene (52 GB Free)

- PostgreSQL data directory: `/var/lib/postgresql/16/main` (metadata only; blobs live in R2).
- Git projection cache: `/var/lib/gitslice/git-cache` via `GITSLICE_GIT_CACHE_ROOT` (survives restarts so `git clone` and mirrors stay fast). Monitor size and prune stale mirror/projection caches if disk usage crosses 70%.
- `systemd-journald`: cap disk usage in `/etc/systemd/journald.conf` (`SystemMaxUse=500M`).

### Backend Environment Deltas from Cloud Run (`cloudbuild.yaml`)

Keep all production security flags from `cloudbuild.yaml` (`GITSLICE_REQUIRE_R2=1`, `GITSLICE_REQUIRE_SECRETS_KEY=1`, `GITSLICE_REQUIRE_METRICS_TOKEN=1`, `GITSLICE_REQUIRE_STRICT_CORS=1`, `AUTH_PROVIDER=clerk`, Clerk/R2/Doorbell/Trigger vars), with these VM-specific changes:

| Variable | Cloud Run Value | Single-VM Value | Why |
| --- | --- | --- | --- |
| `GITSLICE_GRPC_ADDR` | `0.0.0.0:8080` | `127.0.0.1:8080` | Only local proxy / tunnel reaches the server. |
| `GITSLICE_DATABASE_URL` | Neon pooled URL | `postgres://gitslice:***@127.0.0.1:5432/gitslice?sslmode=disable` | Local loopback Postgres; zero WAN latency. |
| `GITSLICE_GIT_CACHE_ROOT` | *(unset → `/tmp`)* | `/var/lib/gitslice/git-cache` | Persist Git projections across restarts. |
| `GITSLICE_SELF_URL` | `https://gitslice-prod-...run.app` | *(unset)* | Always-on VM runs Git cover compaction and mirror pushes in-process (`server/server.go`). |
| `GITSLICE_PUBLISH_INTERVAL_MS` | `30000` | `1000` (or default) | No Neon wake-cost penalty; nudges still drain immediately. |
| `GITSLICE_RUN_MIGRATIONS` | `0` | `0` | Keep migrations explicit via `-migrate-only` before restarting the service. |
| `GOMEMLIMIT` | `768MiB` | `1536MiB` | More memory available on VM while capping Go heap below OOM. |

---

## Off-Site Backups & Disaster Recovery

Because the VM's local disk is ephemeral if the VPS host fails or is destroyed, PostgreSQL durability depends on **encrypted off-site backups** stored outside the VM.

### Backup Destination

Create a dedicated private Cloudflare R2 bucket (e.g., `gitslice-db-backups`) with its own scoped R2 API token (Object Read & Write on `gitslice-db-backups` only—never reuse the production object-store credentials with delete privileges on blobs).

### Recommended Strategy: Continuous PITR (`WAL-G` or `pgBackRest`)

1. **Continuous WAL archiving:** Configure PostgreSQL `archive_mode = on` and `archive_command` to encrypt and push every completed 16 MB WAL segment to `r2://gitslice-db-backups/wal/` (with `archive_timeout = 300` so even low-write periods flush WAL at least every 5 minutes).
2. **Scheduled base backups:** Run a daily `systemd` timer (`03:15 UTC`) taking a full encrypted physical base backup to R2, and prune backups older than the retention window.
3. **Client-side encryption:** Encrypt all WAL and base backups on the VM before upload (e.g., libsodium / AES-256-GCM key in `WAL-G` or `pgBackRest` `repo1-cipher-pass`).
4. **Retention policy:** Keep 14 daily base backups + continuous WAL covering the last 7–14 days, plus 4 weekly and 6 monthly logical `pg_dump` archives (via `restic`) as an independent format-agnostic safety net across Postgres major upgrades.

*(Simpler fallback if 1-hour RPO is acceptable instead of 5-minute PITR: run an hourly `systemd` timer that pipes `pg_dump --format=custom` directly into an encrypted `restic` repository backed by `gitslice-db-backups` on R2.)*

### Key Management & Monitoring

- **Out-of-band secrets:** Store the backup encryption key, R2 backup credentials, and `/etc/gitslice/server.env` values in the operator's password manager (and Gitslice secrets where appropriate). Losing the backup encryption key along with the VM makes backups unrecoverable.
- **Dead-man's-switch alerting:** At the end of every daily base backup (and hourly dump/check), ping a free monitor (e.g., Healthchecks.io). Alert immediately if a backup fails or stops reporting.
- **Disk & WAL health check:** Alert if root disk usage exceeds 75% or `pg_stat_archiver.failed_count` increases (a broken `archive_command` causes unarchived WAL files to accumulate on local disk).

### Disaster Recovery Runbook (VM Destroyed, ~15 min RTO)

1. Provision a fresh Ubuntu 24.04 VM and run the base hardening + package install (`postgresql-16`, `git`, `ca-certificates`, `cloudflared`, local proxy, `wal-g`/`pgbackrest`).
2. Restore `/etc/gitslice/server.env` and backup credentials from the operator's password manager.
3. Restore the latest base backup and replay WAL from `r2://gitslice-db-backups` into PostgreSQL 16; start PostgreSQL and verify the latest commit timestamp in `commits`.
4. Install the `gitslice-server` binary, run `gitslice-server -migrate-only` (no-op if schema matches), and start `gitslice-server.service`.
5. Authenticate/attach the Cloudflare Tunnel token (or update the `api.gitslice.io` DNS record if using Option B).
6. Run the production verification suite (`StartCliLogin`, `GetAuthStatus`, `https://gitslice.io/`, `gs status`, `git clone`).

Test this restore procedure at least once before cutover (into a temporary local Postgres instance or container) and quarterly thereafter.

---

## Deployment & Rollback Workflow

Moving off Cloud Run replaces `cloudbuild.yaml` image pushes with versioned static Go binaries managed by `systemd`:

```text
/opt/gitslice/
  releases/
    <commit-sha-1>/gitslice-server
    <commit-sha-2>/gitslice-server
  current -> /opt/gitslice/releases/<commit-sha-2>
```

### Deploy Sequence

1. **Build:** Compile the static binary (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o gitslice-server ./cmd/gitslice-server`). Prefer building on a separate build host/runner and transferring the binary, or if building on the VM, run with `GOMAXPROCS=2 nice -n 10` so compilation cannot starve live traffic or PostgreSQL.
2. **Stage:** Place the binary at `/opt/gitslice/releases/<sha>/gitslice-server` (`chmod 0755`).
3. **Migrate:** Run `/opt/gitslice/releases/<sha>/gitslice-server -migrate-only` using `/etc/gitslice/server.env`. Abort before swapping if migration fails.
4. **Activate:** Atomically update symlink `ln -sfn /opt/gitslice/releases/<sha> /opt/gitslice/current` and run `systemctl restart gitslice-server`.
5. **Verify:** Check `http://127.0.0.1:8080/readyz` and public `https://api.gitslice.io/gitslice.core.v1.AuthService/StartCliLogin`. Keep the last 5 releases on disk.

### Rollback

Re-point `/opt/gitslice/current` to the previous release directory and run `systemctl restart gitslice-server`. Because database migrations run forward-only, keep schema changes expand-and-contract (backward compatible with the previous binary).

### Automation Follow-Up

Once the VM is stable and Cloud Run is retired, update `.gitslice/automations.yaml` (`deploy-server` / `rollback-server`) and `skills/deployment/SKILL.md` so operator deploys target the VM workflow instead of Cloud Build / Cloud Run.

---

## Migration Cutover Plan (Neon + Cloud Run → Single VM)

### Phase 1: Provision & Harden

- Harden SSH, `ufw`, `fail2ban`, `unattended-upgrades`, and `journald` caps on the VM.
- Install PostgreSQL 16 (tuned for 3.8 GiB RAM), `git`, `ca-certificates`, local TLS proxy, `cloudflared`, and backup tooling (`WAL-G`/`pgBackRest` or `restic`).
- Create the `gitslice-db-backups` R2 bucket and verify backup write + restore round-trip.

### Phase 2: Dry Run on Staging Hostname

- Take a snapshot dump of Neon (`pg_dump --format=custom --no-owner --no-privileges`) and restore it into local PostgreSQL.
- Deploy `gitslice-server` on the VM and expose it temporarily on a test hostname (e.g., `api-vm.gitslice.io`) through the Cloudflare Tunnel.
- Verify:
  - `gitslice-server -migrate-only` succeeds cleanly.
  - Native gRPC (`gs auth status`, `gs init`, `gs fs cat`) works through Cloudflare Tunnel + local HTTP/2 proxy.
  - Connect/REST (`StartCliLogin`, `GetAuthStatus`, CORS preflight for `https://gitslice.io`), `/mcp`, `/git/` clone, and `/metrics` (with bearer token) all pass.
  - Confirm `X-Forwarded-For` / `CF-Connecting-IP` logs the real client IP.

### Phase 3: Production Cutover (~1–2 Minute Maintenance Window)

1. Announce brief maintenance and pause incoming writes (e.g., route `api.gitslice.io` to a maintenance response or scale Cloud Run to 0 / pause traffic so Neon stops accepting new commits).
2. Run final dump from Neon (`pg_dump --format=custom`) and restore into a fresh local `gitslice` database (`pg_restore --clean --if-exists` or fresh DB swap).
3. Verify row counts and the latest commit hash in `commits` match Neon.
4. Start `gitslice-server.service` and confirm local `/readyz` is 200.
5. Switch `api.gitslice.io` DNS from Cloud Run (`ghs.googlehosted.com`) to the Cloudflare Tunnel (`<tunnel-id>.cfargotunnel.com`).
6. Run full production verification:
   - `curl -sS -i -X POST https://api.gitslice.io/gitslice.core.v1.AuthService/StartCliLogin -H 'Content-Type: application/json' --data '{}'`
   - `curl -sS -i -X OPTIONS https://api.gitslice.io/gitslice.core.v1.AuthService/GetAuthStatus -H 'Origin: https://gitslice.io' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization,content-type'`
   - `curl -sS -i https://gitslice.io/` (verifies web Worker SSR against the new API origin)
   - `gs auth status` and `git ls-remote https://gitslice.io/git/gitslice/gitslice.git`
7. Trigger an immediate post-cutover base backup to R2 and verify it completes cleanly.

### Phase 4: Soak & Decommission (7 Days)

- Keep Neon intact (suspended/read-only) and Cloud Run paused (disable the `gitslice-prod-daily-build` Cloud Scheduler job) for 7 days as an emergency fallback.
- Monitor server logs, memory usage, `pg_stat_archiver`, and backup alerts.
- After 7 clean days and one verified restore drill from the new R2 backups, delete the Cloud Run service, Cloud Scheduler job, and Neon project.

---

## Risks & Open Decisions

| Risk | Mitigation |
| --- | --- |
| Single-host outage or disk loss | Off-site R2 object store + continuous encrypted WAL/base backups to R2; ~15-minute rebuild runbook. |
| OOM kill during large Git pack or build | Strict `GOMEMLIMIT=1536MiB`, `MemoryMax=2G`, `OOMScoreAdjust=-500` on Postgres, avoid unthrottled on-VM builds. |
| Disk full from unarchived WAL or Git cache | Disk usage alert at 75%, `pg_stat_archiver` failure alerts, `journald` cap at 500 MB, periodic Git cache pruning. |
| Large `git push` hitting Cloudflare 100 MB body cap | Documented limitation of Cloudflare Free/Pro proxy; `gs` CLI chunks blobs and is unaffected. |

### Decisions to Confirm Before Execution

1. **Ingress mode:** Cloudflare Tunnel (`cloudflared` + local HTTP/2 proxy, zero open ports) vs. direct Cloudflare Proxy + `ops/nginx.conf` (Origin CA + mTLS + Cloudflare IP allowlist).
2. **Backup granularity:** Continuous PITR (`WAL-G` or `pgBackRest` to R2) vs. hourly encrypted `pg_dump` + `restic` to R2.
3. **Binary build location:** Build `gitslice-server` off-VM (CI/operator machine) vs. on-VM with `GOMAXPROCS=2`.
