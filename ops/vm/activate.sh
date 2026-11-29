#!/usr/bin/env bash
# Atomic release activator for single-VM gitslice-server deployments.
# Runs as root (invoked via narrow sudoers by gitslice-deployer).
#
# Usage:
#   sudo /opt/gitslice/bin/activate.sh <commit-sha> <path-to-binary>
#
# Steps:
#   1. Validate commit SHA and staged ELF binary.
#   2. Install binary into /opt/gitslice/releases/<sha>/gitslice-server.
#   3. Run database migrations (-migrate-only) as user gitslice before swapping.
#   4. Atomically update /opt/gitslice/current symlink and restart gitslice-server.
#   5. Poll http://127.0.0.1:8080/readyz; auto-rollback to previous release if unhealthy.
#   6. Prune older releases, keeping the newest KEEP_RELEASES (default 5).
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
SERVICE_NAME="${GITSLICE_SERVICE_NAME:-gitslice-server}"
READYZ_URL="${GITSLICE_READYZ_URL:-http://127.0.0.1:8080/readyz}"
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

PREV_TARGET=""
if [ -L "$CURRENT_LINK" ]; then
  PREV_TARGET="$(readlink -f "$CURRENT_LINK" || true)"
fi

if [ -n "$PREV_TARGET" ] && [ "$PREV_TARGET" != "$RELEASE_DIR" ]; then
  ln -sfn "$PREV_TARGET" "$PREVIOUS_LINK"
fi

echo "==> activating $RELEASE_DIR"
ln -sfn "$RELEASE_DIR" "$CURRENT_LINK"

wait_ready() {
  for _ in $(seq 1 60); do
    if curl -fsS --max-time 2 "$READYZ_URL" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

systemctl enable "$SERVICE_NAME" >/dev/null 2>&1 || true
systemctl restart "$SERVICE_NAME"

if ! wait_ready; then
  echo "ERROR: $SERVICE_NAME failed readiness check at $READYZ_URL after activating $SHA" >&2
  if [ -n "$PREV_TARGET" ] && [ -d "$PREV_TARGET" ] && [ "$PREV_TARGET" != "$RELEASE_DIR" ]; then
    echo "==> rolling back to $PREV_TARGET" >&2
    ln -sfn "$PREV_TARGET" "$CURRENT_LINK"
    systemctl restart "$SERVICE_NAME" || true
    if wait_ready; then
      echo "==> rollback to $PREV_TARGET succeeded" >&2
    else
      echo "CRITICAL: rollback to $PREV_TARGET also failed readiness check" >&2
    fi
  fi
  exit 1
fi

NEW_PID="$(systemctl show -p MainPID --value "$SERVICE_NAME")"
echo "==> $SERVICE_NAME ready (release=$SHA pid=$NEW_PID)"

# Prune old releases beyond KEEP_RELEASES while never deleting current/previous.
CURRENT_REAL="$(readlink -f "$CURRENT_LINK" || true)"
PREVIOUS_REAL="$(readlink -f "$PREVIOUS_LINK" 2>/dev/null || true)"
mapfile -t ALL_RELEASES < <(ls -1dt "$RELEASES_DIR"/* 2>/dev/null || true)
if [ "${#ALL_RELEASES[@]}" -gt "$KEEP_RELEASES" ]; then
  for dir in "${ALL_RELEASES[@]:$KEEP_RELEASES}"; do
    real="$(readlink -f "$dir" || true)"
    if [ "$real" = "$CURRENT_REAL" ] || [ "$real" = "$PREVIOUS_REAL" ]; then
      continue
    fi
    rm -rf "$dir"
  done
fi
