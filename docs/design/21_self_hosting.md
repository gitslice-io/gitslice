# 21. Operations, Deployment & Self-Hosting

Gitslice is self-hosted in the public slice `gitslice/gitslice` (canonical depot
path `//gitslice/src`), runs production on a single managed Linux VM
(`//gitslice/ops/vm/`) backed by Cloudflare R2 and Cloudflare Workers (`//gitslice/workers/`), and
also ships zero-SaaS third-party self-hosting distributions (`deploy/` Docker
Compose and Kubernetes Helm chart).

## Canonical Source & Daily Loop

- **Organization & slice:** Organization `gitslice`, public slice
  `gitslice/gitslice` (depot path `//gitslice/src`).
- **Workspace:** `gs init gitslice/gitslice` checks out flat at `./` by default
  (pass `--preserve-root` for `gitslice/src/`).
- **CI checks:** Defined directly in `.gitslice/config.yaml` (and sibling
  `//gitslice/web/.gitslice/config.yaml`, `//gitslice/workers/.gitslice/config.yaml`) as
  `version: 2` `checks:` on the account's container runner pool
  ([34_workflows_and_checks.md](34_workflows_and_checks.md)). Required checks gate submit
  (`gofmt`, `vet`, `test`, `build`, `proto`, `e2e-postgres`, `e2e-cli`,
  `e2e-rpc`, `e2e-mysql`, `e2e-tidb`, `github-ci`, and web/worker checks on
  touched subtrees).
- **Public URLs:** All public names live under `gitslice.io` — web & docs
  (`https://gitslice.io`), API (`https://api.gitslice.io`), edge object cache
  (`https://objects.gitslice.io`), Go import path (`gitslice.io/gitslice`),
  install script (`https://gitslice.io/install.sh`), agent skill
  (`https://gitslice.io/SKILL.md`), and release downloads
  (`https://gitslice.io/releases/...`).

## Production Architecture (Single-VM Backend + Cloudflare Edge)

Production runs `cmd/gitslice-server` and PostgreSQL 16 on a single hardened
Ubuntu 24.04 Linux VM (`ops/vm/`), while durable objects, edge caching, web SSR,
and serverless automation/CI dispatch run on Cloudflare:

```text
  gs CLI / git / Web Worker (gitslice.io) / Doorbell / Workflow Dispatch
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
  │                                  ▼ (h2c: gRPC + Connect + MCP + Git) │
  │                         gitslice-server (127.0.0.1:8080, systemd)    │
  │                            │           │              │              │
  │               ┌────────────┘           │              └────────┐     │
  │               ▼                        ▼                       ▼     │
  │     PostgreSQL 16             /var/lib/gitslice/        Cloudflare   │
  │    (127.0.0.1:5432)              git-cache                  R2       │
  │               │              (persistent disk)       (blobs & trees) │
  │               ▼                                                      │
  │    Encrypted off-site backups ──────────────────────► Cloudflare R2  │
  └──────────────────────────────────────────────────────────────────────┘
```

### Ingress, Isolation & Sizing

- **Zero public origin ports:** `cloudflared` maintains outbound-only tunnels to
  Cloudflare Edge; a local TLS proxy on `127.0.0.1:8443` terminates HTTP/2 for
  `http2Origin: true` gRPC traffic and forwards `CF-Connecting-IP` as
  `X-Forwarded-For` to `gitslice-server` on `127.0.0.1:8080` (trusted loopback
  proxy).
- **Database isolation:** PostgreSQL 16 listens strictly on `127.0.0.1:5432`
  (`scram-sha-256`) with a least-privilege `gitslice` role and
  `OOMScoreAdjust=-500`.
- **Service isolation & memory caps:** `gitslice-server` runs under an
  unprivileged `gitslice` system user (`NoNewPrivileges=true`,
  `ProtectSystem=strict`, `PrivateTmp=true`, `MemoryMax=2G`,
  `GOMEMLIMIT=1536MiB`, `GITSLICE_OBJECT_CACHE_BYTES=268435456`,
  `/etc/gitslice/server.env` mode `0640`). Persistent Git projections live under
  `/var/lib/gitslice/git-cache` (`GITSLICE_GIT_CACHE_ROOT`).
- **Off-site durability & DR:** Blobs, tree nodes, packed bundles, and search
  shards live durably in Cloudflare R2 (`GITSLICE_REQUIRE_R2=1`). PostgreSQL
  takes encrypted off-site backups to a dedicated R2 backup bucket with
  out-of-band encryption keys and ~15-minute VM rebuild RTO.

### Automated Deploys From Gitslice (`.gitslice/config.yaml` & `.gitslice/workflows/*.yaml`)

Production deployments, manual operational runbooks (`//gitslice/ops/.gitslice/workflows/*.yaml`), web deploy/rollback workflows (`//gitslice/web/.gitslice/workflows/*.yaml`), and scheduled engineering loops (`//gitslice/.gitslice/workflows/*.yaml`) run directly from `gitslice/gitslice` `main` on the production VM runner (`runs_on: { self_hosted: [prod-vm], host_exec: true }`):

- **Server (`deploy-server-vm`, `rollback-server-vm`, `concurrency: { group: prod-vm-server, scope: workflow, policy: serial }`):**
  1. Triggered automatically on landings touching Go/ops paths (`on: { push: ..., manual: ... }`).
  2. Compiles a static `linux/amd64` `gitslice-server` binary using the persistent
     deploy cache at `/var/lib/gitslice-deployer/.cache/gitslice-deploy`
     (overridable via `GITSLICE_DEPLOY_CACHE_ROOT`, coordinated with scheduled
     `ops/vm/prune-deploy-cache.sh` via shared/exclusive `flock` on
     `$CACHE_ROOT/.prune.lock`, `GOMAXPROCS=2`) and invokes
     `/opt/gitslice/bin/activate.sh`, which stages
     `/opt/gitslice/releases/<sha>/gitslice-server`, runs `-migrate-only` before
     swapping, atomically updates `/opt/gitslice/current`, recycles blue/green
     slots, and verifies ConnectRPC `ResolveSlice` + external HTTPS health probes
     with automatic nginx rollback on failure.
  3. `rollback-server-vm` re-points `/opt/gitslice/current` to a previous
     release SHA and restarts `gitslice-server` (migrations stay forward-only
     and expand-and-contract).
- **Web App & Cloudflare Workers (`web/`, `workers/workflow-dispatch/`, `workers/doorbell/`, `workers/edge-cache/`):**
  - `deploy-web` (`on: { push, manual }`, `paths: [web/**]`), `rollback-web`,
    `deploy-dispatcher`, `deploy-dispatcher-images`, `deploy-doorbell`,
    `deploy-edge-cache`, `sync-edge-cache-secret`, and `cloudflare-selftest` run
    on `runs_on: { self_hosted: [prod-vm], host_exec: true }` with
    `CLOUDFLARE_API_TOKEN`, shared persistent deploy cache + `.prune.lock`
    coordination, and per-worker concurrency groups so unrelated
    deploys never block each other. Post-deploy smoke probes verify Worker
    health/rollout convergence and VM activation verifies ConnectRPC
    `ResolveSlice` + external HTTPS health with automatic nginx rollback on
    failure.
- **Per-account ref migration, rehearsal & freeze (`ops/account-ref-rehearsal`, `ops/account-ref-migrate`, `ops/apply-vm-config`):**
  - `gitslice-server` exposes `-migrate-account-refs`, `-rollback-account-ref`,
    and `-fail-stale-git-imports` (`-min-stale-import-age`, plus
    `-migrate-account`, `-migrate-all`, `-migrate-exclude`, `-dry-run`/`-apply`,
    `-verify`, `-verify-rebuild`, `-expected-database`, `-allow-skipped-slices`,
    `-staging-object-overlay`, `-json`) to migrate legacy `refs/global/main`
    accounts onto `refs/accounts/<account>/main` with pre==post Git HEAD SHA
    verification and zero-write staging rehearsals against restored R2 backups
    (orchestrated via `//gitslice/ops/vm/account-ref-migration.sh`).
  - `ops/vm/server.env.template` and `ops/vm/apply-vm-config.sh` manage
    `GITSLICE_FREEZE_GLOBAL_REF` (enabled for Phase 3B freeze), local SSD
    object caching (`GITSLICE_OBJECT_DISK_CACHE_DIR=/var/lib/gitslice/object-cache`,
    `GITSLICE_OBJECT_DISK_CACHE_BYTES=4GiB`), and `--force-recycle` for
    same-release blue/green slot recycling with active slot health and live
    environment parity checks on slots `8081` and `8082`. R2 lifecycle rules
    expire v2 workflow caches (14d), staged CodeIntel uploads (3d), workflow
    artifacts (30d), and workflow/check logs (90d).

## Third-Party Self-Hosting (`deploy/`)

Gitslice can also be deployed fully self-hosted with zero external SaaS
dependencies (see `deploy/AGENTS.md` and `deploy/README.md`):

- **Docker Compose (`deploy/docker-compose/`):** Single-host stack bundling
  PostgreSQL 16 (or MySQL 8 / TiDB), VersityGW S3-compatible object store, Dex
  OIDC provider (`PUBLIC_AUTH_PROVIDER=oidc`), `gitslice-server`, `gitslice-web`,
  and Caddy on `:8080` (`h1 h2 h2c`) routing server-owned paths (`/gitslice.*`,
  `/grpc.*`, `/auth/oidc/*`, `/v1/objects/*`, `/git/*`, `/mcp*`, `/og/*`,
  `/avatars/*`, `/healthz`, `/readyz`, `/metrics`) to `gitslice-server` before
  falling through to `gitslice-web`.
- **Kubernetes Helm Chart (`deploy/helm/gitslice/`):** Production HA chart with
  pre-install/pre-upgrade `-migrate-only` Job, `GITSLICE_CLUSTER_BUS=postgres`
  (with optional direct `GITSLICE_CLUSTER_BUS_DATABASE_URL` when behind
  PgBouncer), `GITSLICE_RATELIMIT_BACKEND=postgres`, `GITSLICE_IDLE_SLEEP=0`,
  and single-host or split-host Ingress parity (enforced by
  `TestSelfHostedDeployRoutingConfigs`).

## Native CLI Releases

CLI releases are built directly on Gitslice from `gitslice/cli` tags and served
through Gitslice's native `ReleaseService` (with transparent R2 fallback for
historical pre-`v0.4.47` releases):

1. **Tag natively:** `auto-release-cli` (or `gs tag create vX.Y.Z --slice gitslice/cli -m "..."`) creates a `vX.Y.Z` tag on `gitslice/cli`.
2. **Automated build (`src/release`):**
   - `tag.created` (or a manual run with `tag=vX.Y.Z`) triggers `release` in
     `.gitslice/workflows/release.yaml` on `runs_on: { self_hosted: [prod-vm], host_exec: true }`
     (`concurrency: { group: releases }`, using the shared persistent deploy cache
     and `.prune.lock` flock).
   - Cross-compiles all 6 OS/arch targets from `./cli` (`./cmd/gs`), smoke-tests
     `gs_linux_amd64`, fetches `install.sh`, computes `checksums.txt`, creates
     or reuses the release on `gitslice/cli` via `ReleaseService/CreateRelease`,
     and uploads all assets via `PUT /v1/releases/{id}/assets/{name}` (uploading
     `checksums.txt` last for atomic `/releases/latest` visibility).
3. **Serving (`web/src/server/releases.ts`):** `gitslice.io/releases/latest`,
   `/releases/tag/<tag>`, `/releases/download/<tag>/<asset>`, and
   `/releases/latest/download/<asset>` serve directly from `gitslice/cli`'s
   `ReleaseService`, falling back to the `RELEASES` R2 bucket for pre-migration
   tags. `install.sh` and `gs upgrade` download directly from `gitslice.io`,
   with `go install` fallback.

## Go Vanity Imports

The web Worker (`web/src/lib/goImport.ts`) serves `go-import` meta tags for both
Gitslice itself and any single-path slice hosted on Gitslice:

- **`gitslice.io/gitslice`:** Serves subdirectory-aware `go-import` pointing to
  `https://gitslice.io/git/gitslice/gitslice.git` with subdirectory
  `gitslice/gitslice`, paired with subdirectory-prefixed semver tags
  (`gitslice/gitslice/vX.Y.Z`).
- **Any hosted single-path slice:** Resolves `<account>/<slice>` via
  `ResolveSlice` and serves `gitslice.io/<account>/<slice>`. Multi-path and
  whole-account slices return 404. Private slices authenticate via `~/.netrc`
  with `GOPRIVATE=gitslice.io/<account>/*`.

## GitHub Read-Only Mirror

GitHub (`gitslice-io/gitslice`) is a one-way, read-only mirror of
`gitslice/gitslice` fed by Gitslice's native outbound Git mirror
([35_git_mirrors.md](35_git_mirrors.md)). Do not push directly to GitHub or open
PRs there.

- **Fallback exporter (`ops/mirror/`):** `.github/workflows/mirror-export.yml`
  remains available as a manual fallback (`GITSLICE_EXPORT_ENABLED=false`,
  `GITSLICE_IMPORT_ENABLED=false`) sharing one concurrency group with
  `mirror-import.yml` to prevent echo loops.
- **Draft CI gate:** Mirrored draft branches (`gitslice/cs-*`) run
  `.github/workflows/ci.yml` and report back through the `github-ci` workflow;
  `.github/workflows/flaky-test-check.yml` runs daily `-race -shuffle=on` stress
  checks across all Go modules.

## Break-Glass & Recovery

The deploy path remains operable even if Gitslice production is unavailable:

- **Server hotfix:** Build `cmd/gitslice-server` from any local checkout and
  run `/opt/gitslice/bin/activate.sh` (or `/opt/gitslice/bin/rollback.sh`) over
  SSH on the production VM.
- **Web / Worker hotfix:** Run `wrangler deploy` locally from `web/`,
  `workers/workflow-dispatch/`, `workers/doorbell/`, or `workers/edge-cache/`
  with operator credentials or a local `.env.prod`.
- **Reconciliation:** After any break-glass change, land the same change as a
  normal Gitslice changeset so `gitslice/gitslice` stays the canonical source of
  truth.
