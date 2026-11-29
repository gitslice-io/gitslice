#!/usr/bin/env bash
# Roll back gitslice-server on the VM to the previous release or a named SHA.
# Runs as root (invoked via narrow sudoers by gitslice-deployer).
#
# Usage:
#   sudo /opt/gitslice/bin/rollback.sh [previous|<commit-sha>]
set -euo pipefail

TARGET_ARG="${1:-previous}"
RELEASES_DIR="${GITSLICE_RELEASES_DIR:-/opt/gitslice/releases}"
CURRENT_LINK="${GITSLICE_CURRENT_LINK:-/opt/gitslice/current}"
PREVIOUS_LINK="${GITSLICE_PREVIOUS_LINK:-/opt/gitslice/previous}"
SERVICE_NAME="${GITSLICE_SERVICE_NAME:-gitslice-server}"
READYZ_URL="${GITSLICE_READYZ_URL:-http://127.0.0.1:8080/readyz}"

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

OLD_CURRENT=""
if [ -L "$CURRENT_LINK" ]; then
  OLD_CURRENT="$(readlink -f "$CURRENT_LINK" || true)"
fi

if [ -n "$OLD_CURRENT" ] && [ "$OLD_CURRENT" != "$TARGET_DIR" ]; then
  ln -sfn "$OLD_CURRENT" "$PREVIOUS_LINK"
fi

echo "==> switching $CURRENT_LINK -> $TARGET_DIR"
ln -sfn "$TARGET_DIR" "$CURRENT_LINK"
systemctl restart "$SERVICE_NAME"

for _ in $(seq 1 60); do
  if curl -fsS --max-time 2 "$READYZ_URL" >/dev/null 2>&1; then
    NEW_PID="$(systemctl show -p MainPID --value "$SERVICE_NAME")"
    echo "==> rollback complete ($SERVICE_NAME ready, release=$(basename "$TARGET_DIR"), pid=$NEW_PID)"
    exit 0
  fi
  sleep 0.5
done

echo "ERROR: $SERVICE_NAME did not become ready at $READYZ_URL after rollback to $TARGET_DIR" >&2
exit 1
