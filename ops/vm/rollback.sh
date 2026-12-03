#!/usr/bin/env bash
# Zero-downtime blue/green rollback for single-VM gitslice-server.
# Runs as root (invoked via narrow sudoers by gitslice-deployer).
#
# Usage:
#   sudo /opt/gitslice/bin/rollback.sh [previous|<commit-sha>]
set -euo pipefail

TARGET_ARG="${1:-previous}"
RELEASES_DIR="${GITSLICE_RELEASES_DIR:-/opt/gitslice/releases}"
CURRENT_LINK="${GITSLICE_CURRENT_LINK:-/opt/gitslice/current}"
PREVIOUS_LINK="${GITSLICE_PREVIOUS_LINK:-/opt/gitslice/previous}"
ACTIVE_SLOT_FILE="${GITSLICE_ACTIVE_SLOT_FILE:-/etc/gitslice/active-slot}"
UPSTREAM_CONF="${GITSLICE_UPSTREAM_CONF:-/etc/gitslice/upstream-slot.conf}"
PROXY_READYZ_URL="${GITSLICE_READYZ_URL:-http://127.0.0.1:8080/readyz}"

if [ "$TARGET_ARG" = "previous" ]; then
  if [ ! -L "$PREVIOUS_LINK" ]; then
    echo "no previous release symlink found at $PREVIOUS_LINK" >&2
    ls -1t "$RELEASES_DIR" 2>/dev/null || true
    exit 1
  fi
  TARGET_DIR="$(readlink -f "$PREVIOUS_LINK")"
else
  SHA="${TARGET_ARG#sha256:}"
  if [[ ! "$SHA" =~ ^[0-9a-f]{7,64}$ ]]; then
    echo "invalid release sha: $TARGET_ARG" >&2
    exit 2
  fi
  TARGET_DIR="$RELEASES_DIR/$SHA"
fi

if [ ! -x "$TARGET_DIR/gitslice-server" ]; then
  echo "release binary not found: $TARGET_DIR/gitslice-server" >&2
  echo "available releases:" >&2
  ls -1t "$RELEASES_DIR" 2>/dev/null >&2 || true
  exit 1
fi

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

echo "==> starting rollback candidate on slot ${NEXT_SLOT} ($TARGET_DIR)"
systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
ln -sfn "$TARGET_DIR" "$CANDIDATE_LINK"
systemctl start "$CANDIDATE_UNIT"

if ! wait_url_ready "$CANDIDATE_READYZ"; then
  echo "ERROR: rollback candidate $CANDIDATE_UNIT failed readiness check at $CANDIDATE_READYZ; live slot ${ACTIVE_SLOT:-none} untouched" >&2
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

OLD_CURRENT=""
if [ -L "$CURRENT_LINK" ]; then
  OLD_CURRENT="$(readlink -f "$CURRENT_LINK" || true)"
fi

echo "==> switching nginx upstream -> 127.0.0.1:${NEXT_SLOT}"
write_slot_state "$NEXT_SLOT"
nginx -t >/dev/null
systemctl reload nginx

if ! wait_url_ready "$PROXY_READYZ_URL"; then
  echo "ERROR: proxy readiness check failed at $PROXY_READYZ_URL after rollback switch" >&2
  if [ -n "$ACTIVE_SLOT" ]; then
    write_slot_state "$ACTIVE_SLOT"
    systemctl reload nginx || true
  fi
  systemctl stop "$CANDIDATE_UNIT" 2>/dev/null || true
  exit 1
fi

if [ -n "$OLD_CURRENT" ] && [ "$OLD_CURRENT" != "$TARGET_DIR" ]; then
  ln -sfn "$OLD_CURRENT" "$PREVIOUS_LINK"
fi
ln -sfn "$TARGET_DIR" "$CURRENT_LINK"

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
echo "==> rollback complete (slot=$NEXT_SLOT release=$(basename "$TARGET_DIR") pid=$NEW_PID)"
