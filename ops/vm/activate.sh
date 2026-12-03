#!/usr/bin/env bash
# Zero-downtime blue/green release activator for single-VM gitslice-server.
# Runs as root (invoked via narrow sudoers by gitslice-deployer).
#
# Usage:
#   sudo /opt/gitslice/bin/activate.sh <commit-sha> <path-to-binary>
#
# Steps:
#   1. Validate commit SHA and staged ELF binary.
#   2. Install binary into /opt/gitslice/releases/<sha>/gitslice-server.
#   3. Run database migrations (-migrate-only) as user gitslice before swapping.
#   4. Start the candidate release on the idle loopback slot (:8081 or :8082)
#      while the live slot continues serving all traffic uninterrupted.
#   5. Poll candidate /readyz; if unhealthy, stop the idle slot without ever
#      touching live traffic.
#   6. Atomically update /etc/gitslice/upstream-slot.conf, reload nginx, verify
#      /readyz through nginx (:8080), and gracefully drain the old slot.
#   7. Prune older releases, keeping the newest KEEP_RELEASES (default 5).
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 <commit-sha> <staged-binary-path>" >&2
  exit 2
fi

RAW_SHA="$1"
STAGED_BIN="$2"
RELEASES_DIR="${GITSLICE_RELEASES_DIR:-/opt/gitslice/releases}"
CURRENT_LINK="${GITSLICE_CURRENT_LINK:-/opt/gitslice/current}"
PREVIOUS_LINK="${GITSLICE_PREVIOUS_LINK:-/opt/gitslice/previous}"
ENV_FILE="${GITSLICE_ENV_FILE:-/etc/gitslice/server.env}"
ACTIVE_SLOT_FILE="${GITSLICE_ACTIVE_SLOT_FILE:-/etc/gitslice/active-slot}"
UPSTREAM_CONF="${GITSLICE_UPSTREAM_CONF:-/etc/gitslice/upstream-slot.conf}"
PROXY_READYZ_URL="${GITSLICE_READYZ_URL:-http://127.0.0.1:8080/readyz}"
KEEP_RELEASES="${GITSLICE_KEEP_RELEASES:-5}"

# Normalize optional "sha256:" prefix from GITSLICE_COMMIT.
SHA="${RAW_SHA#sha256:}"
if [[ ! "$SHA" =~ ^[0-9a-f]{7,64}$ ]]; then
  echo "invalid commit sha: $RAW_SHA" >&2
  exit 2
fi

if [ ! -f "$STAGED_BIN" ] || [ ! -r "$STAGED_BIN" ]; then
  echo "staged binary not found or unreadable: $STAGED_BIN" >&2
  exit 2
fi

# Verify ELF header before installing.
if [ "$(head -c 4 "$STAGED_BIN" | od -An -tx1 | tr -d ' \n')" != "7f454c46" ]; then
  echo "staged file is not a valid Linux ELF binary: $STAGED_BIN" >&2
  exit 2
fi

if [ ! -r "$ENV_FILE" ]; then
  echo "missing server env file: $ENV_FILE" >&2
  exit 1
fi

RELEASE_DIR="$RELEASES_DIR/$SHA"
TARGET_BIN="$RELEASE_DIR/gitslice-server"

mkdir -p "$RELEASE_DIR"
TMP_BIN="$RELEASE_DIR/.gitslice-server.tmp.$$"
install -o root -g root -m 0755 "$STAGED_BIN" "$TMP_BIN"
mv -f "$TMP_BIN" "$TARGET_BIN"

echo "==> running migrations for $SHA"
set -a
# shellcheck source=/dev/null
source "$ENV_FILE"
set +a
sudo -u gitslice --preserve-env "$TARGET_BIN" -migrate-only

wait_url_ready() {
  local url="$1"
  for _ in $(seq 1 60); do
    if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

ACTIVE_SLOT=""
if [ -f "$ACTIVE_SLOT_FILE" ]; then
  ACTIVE_SLOT="$(tr -d ' \t\r\n' < "$ACTIVE_SLOT_FILE" || true)"
fi
if [ "$ACTIVE_SLOT" != "8081" ] && [ "$ACTIVE_SLOT" != "8082" ]; then
  if systemctl is-active --quiet gitslice-server@8081.service; then
    ACTIVE_SLOT="8081"
  elif systemctl is-active --quiet gitslice-server@8082.service; then
    ACTIVE_SLOT="8082"
  else
    ACTIVE_SLOT=""
  fi
fi

if [ "$ACTIVE_SLOT" = "8081" ]; then
  NEXT_SLOT="8082"
else
  NEXT_SLOT="8081"
fi

CANDIDATE_LINK="/opt/gitslice/slot-${NEXT_SLOT}"
CANDIDATE_UNIT="gitslice-server@${NEXT_SLOT}.service"
CANDIDATE_READYZ="http://127.0.0.1:${NEXT_SLOT}/readyz"

echo "==> starting candidate slot ${NEXT_SLOT} (live slot=${ACTIVE_SLOT:-none}) for $SHA"
systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
ln -sfn "$RELEASE_DIR" "$CANDIDATE_LINK"
systemctl start "$CANDIDATE_UNIT"

if ! wait_url_ready "$CANDIDATE_READYZ"; then
  echo "ERROR: candidate $CANDIDATE_UNIT failed readiness check at $CANDIDATE_READYZ; live slot ${ACTIVE_SLOT:-none} untouched" >&2
  systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
  exit 1
fi

write_slot_state() {
  local slot="$1"
  local tmp_up="${UPSTREAM_CONF}.tmp.$$"
  local tmp_slot="${ACTIVE_SLOT_FILE}.tmp.$$"
  printf 'server 127.0.0.1:%s max_fails=0;\n' "$slot" > "$tmp_up"
  chmod 0644 "$tmp_up"
  mv -f "$tmp_up" "$UPSTREAM_CONF"
  printf '%s\n' "$slot" > "$tmp_slot"
  chmod 0644 "$tmp_slot"
  mv -f "$tmp_slot" "$ACTIVE_SLOT_FILE"
}

PREV_TARGET=""
if [ -L "$CURRENT_LINK" ]; then
  PREV_TARGET="$(readlink -f "$CURRENT_LINK" || true)"
fi

echo "==> switching nginx upstream -> 127.0.0.1:${NEXT_SLOT}"
write_slot_state "$NEXT_SLOT"
if ! (nginx -t >/dev/null && systemctl reload nginx); then
  echo "ERROR: nginx reload failed while switching to slot ${NEXT_SLOT}; reverting" >&2
  if [ -n "$ACTIVE_SLOT" ]; then
    write_slot_state "$ACTIVE_SLOT"
    systemctl reload nginx || true
  fi
  systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
  exit 1
fi

if ! wait_url_ready "$PROXY_READYZ_URL"; then
  echo "ERROR: proxy readiness check failed at $PROXY_READYZ_URL after switching to slot ${NEXT_SLOT}; reverting" >&2
  if [ -n "$ACTIVE_SLOT" ]; then
    write_slot_state "$ACTIVE_SLOT"
    systemctl reload nginx || true
  fi
  systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
  exit 1
fi

if [ -n "$PREV_TARGET" ] && [ "$PREV_TARGET" != "$RELEASE_DIR" ]; then
  ln -sfn "$PREV_TARGET" "$PREVIOUS_LINK"
fi
ln -sfn "$RELEASE_DIR" "$CURRENT_LINK"

systemctl enable "gitslice-server@${NEXT_SLOT}.service" >/dev/null 2>&1 || true
systemctl enable gitslice-server.service >/dev/null 2>&1 || true
systemctl start gitslice-server.service >/dev/null 2>&1 || true

if [ -n "$ACTIVE_SLOT" ] && [ "$ACTIVE_SLOT" != "$NEXT_SLOT" ]; then
  systemctl disable "gitslice-server@${ACTIVE_SLOT}.service" >/dev/null 2>&1 || true
  sleep 2
  echo "==> draining previous slot ${ACTIVE_SLOT}"
  systemctl stop "gitslice-server@${ACTIVE_SLOT}.service" || true
fi

NEW_PID="$(systemctl show -p MainPID --value "$CANDIDATE_UNIT")"
echo "==> gitslice-server ready (slot=$NEXT_SLOT release=$SHA pid=$NEW_PID)"

# Prune old releases beyond KEEP_RELEASES while never deleting referenced slots.
CURRENT_REAL="$(readlink -f "$CURRENT_LINK" 2>/dev/null || true)"
PREVIOUS_REAL="$(readlink -f "$PREVIOUS_LINK" 2>/dev/null || true)"
SLOT_8081_REAL="$(readlink -f /opt/gitslice/slot-8081 2>/dev/null || true)"
SLOT_8082_REAL="$(readlink -f /opt/gitslice/slot-8082 2>/dev/null || true)"
mapfile -t ALL_RELEASES < <(ls -1dt "$RELEASES_DIR"/* 2>/dev/null || true)
if [ "${#ALL_RELEASES[@]}" -gt "$KEEP_RELEASES" ]; then
  for dir in "${ALL_RELEASES[@]:$KEEP_RELEASES}"; do
    real="$(readlink -f "$dir" || true)"
    if [ "$real" = "$CURRENT_REAL" ] || [ "$real" = "$PREVIOUS_REAL" ] || [ "$real" = "$SLOT_8081_REAL" ] || [ "$real" = "$SLOT_8082_REAL" ]; then
      continue
    fi
    rm -rf "$dir"
  done
fi
