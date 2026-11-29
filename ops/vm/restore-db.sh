#!/usr/bin/env bash
# Restore an encrypted PostgreSQL backup snapshot from Cloudflare R2 via restic.
#
# Usage:
#   sudo /opt/gitslice/bin/restore-db.sh <target-db-name> [snapshot-id|latest]
#
# Example (DR drill into a scratch DB without touching production):
#   sudo /opt/gitslice/bin/restore-db.sh gitslice_restore_test latest
set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "usage: $0 <target-db-name> [snapshot-id|latest]" >&2
  exit 2
fi

TARGET_DB="$1"
SNAPSHOT="${2:-latest}"
ENV_FILE="${GITSLICE_BACKUP_ENV:-/etc/gitslice/backup.env}"

if [[ ! "$TARGET_DB" =~ ^[a-z][a-z0-9_]{0,62}$ ]]; then
  echo "invalid target database name: $TARGET_DB" >&2
  exit 2
fi

if [ ! -r "$ENV_FILE" ]; then
  echo "missing backup env file: $ENV_FILE" >&2
  exit 1
fi

set -a
# shellcheck source=/dev/null
source "$ENV_FILE"
set +a

: "${PGDATABASE:=gitslice}"
: "${PGUSER:=postgres}"
: "${RESTIC_REPOSITORY:?set RESTIC_REPOSITORY in $ENV_FILE}"
: "${RESTIC_PASSWORD:?set RESTIC_PASSWORD in $ENV_FILE}"

echo "==> ensuring target database $TARGET_DB exists"
if ! sudo -u "$PGUSER" psql -tAc "SELECT 1 FROM pg_database WHERE datname = '$TARGET_DB'" | grep -q 1; then
  sudo -u "$PGUSER" createdb -O gitslice "$TARGET_DB"
fi

echo "==> restoring snapshot $SNAPSHOT (${PGDATABASE}.dump) into $TARGET_DB"
restic dump "$SNAPSHOT" "/${PGDATABASE}.dump" \
  | sudo -u "$PGUSER" pg_restore --clean --if-exists --no-owner --no-privileges --role=gitslice -d "$TARGET_DB"

echo "==> verifying restored database $TARGET_DB"
sudo -u "$PGUSER" psql -d "$TARGET_DB" -c "SELECT count(*) AS commits, max(created_at) AS latest_commit FROM commits;"
echo "==> restore complete"
