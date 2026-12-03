# Single-VM Production Deployment (`ops/vm`)

Provisioning, runtime configuration, off-site backups, and automated
release activation for running `gitslice-server` and PostgreSQL 16 on a
single Ubuntu 24.04 VM behind a Cloudflare Tunnel (see
`design/41_single_vm_deployment.md`).

## Layout on the VM

```text
/etc/gitslice/
  server.env              # Production server env + secrets (0640 root:gitslice)
  backup.env              # Scoped R2 backup repo + restic password (0600 root:root)
  active-slot             # Active blue/green loopback port ("8081" or "8082")
  upstream-slot.conf      # Managed nginx upstream target for active slot
  tls/loopback.{crt,key}  # Local TLS cert for 127.0.0.1:8443 (cloudflared http2Origin)
/opt/gitslice/
  bin/
    activate.sh           # Zero-downtime migrate -> idle slot warmup -> nginx reload -> drain old slot
    rollback.sh           # Zero-downtime slot switch back to previous/target SHA -> nginx reload
    backup-db.sh          # Retrying encrypted pg_dump -> restic -> off-site object store
    restore-db.sh         # Restore a restic snapshot into a target Postgres DB
  releases/<sha>/gitslice-server
  current -> /opt/gitslice/releases/<sha>
  slot-8081 -> /opt/gitslice/releases/<sha>
  slot-8082 -> /opt/gitslice/releases/<sha>
/var/lib/gitslice/
  git-cache/              # Persistent Git projection cache
```

## Quick Start

1. **Provision the host** (safe to re-run):

   ```bash
   sudo ./ops/vm/provision.sh
   ```

   To also enable `ufw` (default-deny incoming, SSH allowed) and disable SSH
   password login once your SSH key is verified in `/root/.ssh/authorized_keys`:

   ```bash
   sudo ENABLE_SSH_HARDENING=1 ./ops/vm/provision.sh
   ```

2. **Populate secrets** from the templates:
   - Copy `ops/vm/server.env.template` to `/etc/gitslice/server.env` (`0640 root:gitslice`) and fill in production values.
   - Copy `ops/vm/backup.env.template` to `/etc/gitslice/backup.env` (`0600 root:root`) and initialize the restic repo (`set -a; source /etc/gitslice/backup.env; set +a; restic init`).

3. **Attach Cloudflare Tunnel:**
   - Create a tunnel in Cloudflare Zero Trust pointing `api-vm.gitslice.io` (dry-run) and later `api.gitslice.io` to `https://127.0.0.1:8443` with `http2Origin: true` and `noTLSVerify: true`.
   - Enable **Network -> gRPC** on the `gitslice.io` zone.
   - Install the tunnel service: `sudo cloudflared service install <tunnel-token>`.

4. **Register the VM's automation agent** (for automated deploys):
   - Sign in as `gitslice-deployer` (`sudo -u gitslice-deployer -H gs auth register-agent ...` or `gs auth join`).
   - As an owner/admin of `gitslice`:

     ```bash
     gs group create @gitslice/prod-vm-runners
     gs group add @gitslice/prod-vm-runners <vm-agent-username>
     ```

   - Enable the runner: `sudo systemctl enable --now gitslice-automation-runner`.

5. **Activate initial binary & enable timers:**

   ```bash
   sudo /opt/gitslice/bin/activate.sh <commit-sha> /path/to/gitslice-server
   sudo systemctl enable --now gitslice-db-backup.timer
   ```

## GCP Cloud Monitoring (Free Tier)

Monitoring uses GCP Cloud Monitoring in `unified-surfer-486904-i6` and stays strictly within the free tier:

- **Global Uptime Checks:** `https://api.gitslice.io/readyz` (every 1m) and `https://gitslice.io/` (every 5m) — ~311k checks/month (free tier: 1,000,000/month).
- **VM Health Metrics (`ops/vm/monitoring/vm-metrics.py`):** systemd timer pushes 20 fixed, zero-cardinality custom metrics (`custom.googleapis.com/gitslice/vm/*`) every 2 minutes — ~5–10 MiB/month (free tier: 150 MiB/month) and 0 MiB idle RAM:
  - CPU %, 1m load, available RAM (MiB), swap %, root disk %, `git-cache` & deploy cache sizes
  - Service health (`gitslice-server`, `postgresql`, `nginx`, `cloudflared`, `gitslice-automation-runner`) and local `/readyz`
  - PostgreSQL active connections & DB size, hourly backup status/age, and recent OOM kills
- **Alerts & Dashboard (`ops/vm/monitoring/setup-gcp.sh`, `ops/vm/monitoring/dashboard.json`):** 8 alert policies + the `Gitslice Production VM` dashboard.

```bash
# Re-runnable setup (creates/updates SA, uptime checks, alerts, dashboard, and installs /etc/gitslice/gcp-monitoring-sa.json):
./ops/vm/monitoring/setup-gcp.sh --install-sa-key
sudo systemctl enable --now gitslice-vm-metrics.timer

# Dry-run local metric collection without sending to GCP:
sudo /opt/gitslice/bin/vm-metrics.py --dry-run
```

## Manual Rollback

```bash
sudo /opt/gitslice/bin/rollback.sh            # reverts to previous release
sudo /opt/gitslice/bin/rollback.sh <commit>   # switches to a specific release SHA
```
