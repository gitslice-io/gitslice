#!/usr/bin/env bash
# Idempotent Ubuntu 24.04 provisioning script for single-VM Gitslice deployment
# (design/41_single_vm_deployment.md).
#
# Usage:
#   sudo ./ops/vm/provision.sh
#
# Optional environment variables:
#   ENABLE_SSH_HARDENING=1  Enable ufw default-deny (allowing SSH) and disable
#                           SSH password auth, ONLY if an authorized_keys file
#                           with at least one key is present.
#   PG_VERSION=16           PostgreSQL major version (default 16).
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root (sudo $0)" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PG_VERSION="${PG_VERSION:-16}"
ENABLE_SSH_HARDENING="${ENABLE_SSH_HARDENING:-0}"
export DEBIAN_FRONTEND=noninteractive

step() { printf '\n==> %s\n' "$*"; }

step "Installing base packages (PostgreSQL $PG_VERSION, nginx, restic, git, security tools)"
apt-get update -qq
apt-get install -y -qq \
  ca-certificates \
  curl \
  fail2ban \
  git \
  gnupg \
  nginx \
  openssl \
  "postgresql-${PG_VERSION}" \
  postgresql-client \
  restic \
  sudo \
  ufw \
  unattended-upgrades

if ! command -v cloudflared >/dev/null 2>&1; then
  step "Installing cloudflared from official Cloudflare apt repository"
  install -d -m 0755 /usr/share/keyrings
  curl -fsSL https://pkg.cloudflare.com/cloudflare-main.gpg \
    | tee /usr/share/keyrings/cloudflare-main.gpg >/dev/null
  echo "deb [signed-by=/usr/share/keyrings/cloudflare-main.gpg] https://pkg.cloudflare.com/cloudflared any main" \
    > /etc/apt/sources.list.d/cloudflared.list
  apt-get update -qq
  apt-get install -y -qq cloudflared
fi

step "Creating system users and directories"
id -u gitslice >/dev/null 2>&1 || useradd --system --home-dir /var/lib/gitslice --shell /usr/sbin/nologin gitslice
id -u gitslice-deployer >/dev/null 2>&1 || useradd --system --create-home --home-dir /var/lib/gitslice-deployer --shell /bin/bash gitslice-deployer

install -d -o root -g root -m 0755 /opt/gitslice /opt/gitslice/bin /opt/gitslice/releases
install -d -o gitslice -g gitslice -m 0750 /var/lib/gitslice /var/lib/gitslice/git-cache
install -d -o root -g gitslice -m 0750 /etc/gitslice
install -d -o root -g root -m 0700 /etc/gitslice/backup
install -d -o root -g www-data -m 0750 /etc/gitslice/tls

step "Tuning PostgreSQL $PG_VERSION (loopback-only, 3.8 GiB RAM budget)"
PG_CONF_DIR="/etc/postgresql/${PG_VERSION}/main/conf.d"
install -d -o postgres -g postgres -m 0755 "$PG_CONF_DIR"
cat > "$PG_CONF_DIR/99-gitslice.conf" <<'EOF'
# Managed by ops/vm/provision.sh (design/41_single_vm_deployment.md).
listen_addresses = 'localhost'
max_connections = 64
shared_buffers = 1GB
effective_cache_size = 2GB
work_mem = 16MB
maintenance_work_mem = 128MB
wal_level = replica
password_encryption = scram-sha-256
EOF
chown postgres:postgres "$PG_CONF_DIR/99-gitslice.conf"

# Protect PostgreSQL from the OOM killer relative to git/server workloads.
install -d -m 0755 /etc/systemd/system/postgresql@.service.d
cat > /etc/systemd/system/postgresql@.service.d/oom.conf <<'EOF'
[Service]
OOMScoreAdjust=-500
EOF

systemctl daemon-reload
systemctl enable --now postgresql
systemctl reload-or-restart postgresql

step "Ensuring PostgreSQL role 'gitslice' and database 'gitslice'"
sudo -u postgres psql -tAc "SELECT 1 FROM pg_roles WHERE rolname = 'gitslice'" | grep -q 1 \
  || sudo -u postgres psql -c "CREATE ROLE gitslice LOGIN;"
sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname = 'gitslice'" | grep -q 1 \
  || sudo -u postgres createdb -O gitslice gitslice

step "Configuring loopback TLS certificate and nginx HTTP/2 proxy (127.0.0.1:8443)"
if [ ! -f /etc/gitslice/tls/loopback.crt ] || [ ! -f /etc/gitslice/tls/loopback.key ]; then
  openssl req -x509 -newkey rsa:2048 -nodes \
    -keyout /etc/gitslice/tls/loopback.key \
    -out /etc/gitslice/tls/loopback.crt \
    -days 3650 \
    -subj "/CN=api.gitslice.io" \
    -addext "subjectAltName=DNS:api.gitslice.io,DNS:api-vm.gitslice.io,IP:127.0.0.1"
  chown root:www-data /etc/gitslice/tls/loopback.key /etc/gitslice/tls/loopback.crt
  chmod 0640 /etc/gitslice/tls/loopback.key
  chmod 0644 /etc/gitslice/tls/loopback.crt
fi

if [ ! -f /etc/gitslice/active-slot ]; then
  echo "8081" > /etc/gitslice/active-slot
  chmod 0644 /etc/gitslice/active-slot
fi
if [ ! -f /etc/gitslice/upstream-slot.conf ]; then
  echo "server 127.0.0.1:8081 max_fails=0;" > /etc/gitslice/upstream-slot.conf
  chmod 0644 /etc/gitslice/upstream-slot.conf
fi

install -o root -g root -m 0644 "$SCRIPT_DIR/nginx-loopback.conf" /etc/nginx/sites-available/gitslice-loopback.conf
ln -sfn /etc/nginx/sites-available/gitslice-loopback.conf /etc/nginx/sites-enabled/gitslice-loopback.conf
rm -f /etc/nginx/sites-enabled/default
nginx -t
systemctl enable --now nginx
systemctl reload nginx

step "Installing release, rollback, backup, monitoring, systemd, and sudoers files"
install -o root -g root -m 0755 "$SCRIPT_DIR/activate.sh" /opt/gitslice/bin/activate.sh
install -o root -g root -m 0755 "$SCRIPT_DIR/rollback.sh" /opt/gitslice/bin/rollback.sh
install -o root -g root -m 0755 "$SCRIPT_DIR/sync-edge-cache-secret.sh" /opt/gitslice/bin/sync-edge-cache-secret.sh
install -o root -g root -m 0755 "$SCRIPT_DIR/backup-db.sh" /opt/gitslice/bin/backup-db.sh
install -o root -g root -m 0755 "$SCRIPT_DIR/restore-db.sh" /opt/gitslice/bin/restore-db.sh
install -o root -g root -m 0755 "$SCRIPT_DIR/monitoring/vm-metrics.py" /opt/gitslice/bin/vm-metrics.py

install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-server@.service" /etc/systemd/system/gitslice-server@.service
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-server.service" /etc/systemd/system/gitslice-server.service
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-automation-runner.service" /etc/systemd/system/gitslice-automation-runner.service
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-db-backup.service" /etc/systemd/system/gitslice-db-backup.service
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-db-backup.timer" /etc/systemd/system/gitslice-db-backup.timer
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-vm-metrics.service" /etc/systemd/system/gitslice-vm-metrics.service
install -o root -g root -m 0644 "$SCRIPT_DIR/systemd/gitslice-vm-metrics.timer" /etc/systemd/system/gitslice-vm-metrics.timer
install -o root -g root -m 0440 "$SCRIPT_DIR/systemd/gitslice-sudoers" /etc/sudoers.d/gitslice-deployer
visudo -cf /etc/sudoers.d/gitslice-deployer

step "Applying DNS stub cache, WAN TCP BBR tuning, and needrestart daemon exclusions"
install -d -m 0755 /etc/systemd/resolved.conf.d /etc/needrestart/conf.d /etc/modules-load.d /etc/sysctl.d
install -o root -g root -m 0644 "$SCRIPT_DIR/resolved-gitslice.conf" /etc/systemd/resolved.conf.d/99-gitslice.conf
systemctl restart systemd-resolved
ln -sfn /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf
sed -i 's/^#precedence ::ffff:0:0\/96  100/precedence ::ffff:0:0\/96  100/' /etc/gai.conf || true

install -o root -g root -m 0644 "$SCRIPT_DIR/needrestart-gitslice.conf" /etc/needrestart/conf.d/99-gitslice.conf
install -o root -g root -m 0644 "$SCRIPT_DIR/modules-gitslice.conf" /etc/modules-load.d/99-gitslice.conf
install -o root -g root -m 0644 "$SCRIPT_DIR/sysctl-gitslice.conf" /etc/sysctl.d/99-gitslice-network.conf
modprobe tcp_bbr || true
sysctl --system >/dev/null

step "Capping systemd-journald disk usage (500M) and enabling fail2ban"
install -d -m 0755 /etc/systemd/journald.conf.d
cat > /etc/systemd/journald.conf.d/99-gitslice.conf <<'EOF'
[Journal]
SystemMaxUse=500M
EOF
systemctl restart systemd-journald
systemctl enable --now fail2ban

if [ "$ENABLE_SSH_HARDENING" = "1" ]; then
  step "Applying firewall (ufw) and SSH key-only hardening"
  if [ ! -s /root/.ssh/authorized_keys ]; then
    echo "Refusing to disable SSH password auth: /root/.ssh/authorized_keys is missing or empty" >&2
    exit 1
  fi
  install -d -m 0755 /etc/ssh/sshd_config.d
  cat > /etc/ssh/sshd_config.d/99-gitslice-hardening.conf <<'EOF'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
EOF
  sshd -t
  systemctl reload ssh || systemctl reload sshd || true

  ufw default deny incoming
  ufw default allow outgoing
  ufw allow OpenSSH
  ufw --force enable
else
  echo "Skipping ufw/SSH hardening (set ENABLE_SSH_HARDENING=1 once your SSH key is verified)."
fi

systemctl daemon-reload

cat <<'DONE'

Provisioning complete. Next steps:
  1. Set local PostgreSQL password for role 'gitslice':
       sudo -u postgres psql -c "ALTER ROLE gitslice WITH PASSWORD '<strong-password>';"
  2. Populate /etc/gitslice/server.env (0640 root:gitslice) from ops/vm/server.env.template.
  3. Populate /etc/gitslice/backup.env (0600 root:root) from ops/vm/backup.env.template and run:
       set -a; source /etc/gitslice/backup.env; set +a; restic init
       systemctl enable --now gitslice-db-backup.timer
  4. Install Cloudflare Tunnel:
       cloudflared service install <tunnel-token>
  5. Sign in gitslice-deployer with gs, add it to @gitslice/prod-vm-runners, and run:
       systemctl enable --now gitslice-automation-runner
  6. Provision GCP Cloud Monitoring (free-tier uptime checks, dashboard, alerts, SA key):
       ./ops/vm/monitoring/setup-gcp.sh --install-sa-key
       systemctl enable --now gitslice-vm-metrics.timer
DONE
