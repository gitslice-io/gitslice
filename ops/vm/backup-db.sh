#!/usr/bin/env bash
# Encrypted off-site PostgreSQL backup to Cloudflare R2 via restic.
# Streams pg_dump directly into restic stdin (no unencrypted dump written to disk).
#
# Reads /etc/gitslice/backup.env (0600 root:root).
set -euo pipefail

ENV_FILE="${GITSLICE_BACKUP_ENV:-/etc/gitslice/backup.env}"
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
case "$RESTIC_REPOSITORY" in
  s3:*)
    : "${AWS_ACCESS_KEY_ID:?set AWS_ACCESS_KEY_ID in $ENV_FILE}"
    : "${AWS_SECRET_ACCESS_KEY:?set AWS_SECRET_ACCESS_KEY in $ENV_FILE}"
    ;;
  gs:*)
    : "${GOOGLE_APPLICATION_CREDENTIALS:?set GOOGLE_APPLICATION_CREDENTIALS in $ENV_FILE}"
    ;;
esac

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
echo "==> backing up database $PGDATABASE at $STAMP"

retry_cmd() {
  local max_attempts="$1"
  shift
  local attempt=1
  local delay=15
  while true; do
    if "$@"; then
      return 0
    fi
    if [ "$attempt" -ge "$max_attempts" ]; then
      echo "ERROR: command failed after $attempt attempts: $*" >&2
      return 1
    fi
    echo "WARN: attempt $attempt/$max_attempts failed; retrying in ${delay}s..." >&2
    sleep "$delay"
    attempt=$((attempt + 1))
    delay=$((delay * 3))
  done
}

run_dump_and_backup() {
  # Stream custom-format pg_dump directly into restic (encrypted client-side).
  sudo -u "$PGUSER" pg_dump --format=custom --no-owner --no-privileges "$PGDATABASE" \
    | restic backup --retry-lock 2m --stdin --stdin-filename "${PGDATABASE}.dump" --tag gitslice-pg
}

run_retention() {
  restic forget --retry-lock 2m \
    --tag gitslice-pg \
    --keep-hourly 24 \
    --keep-daily 14 \
    --keep-weekly 4 \
    --keep-monthly 6 \
    --prune
}

retry_cmd 3 run_dump_and_backup

echo "==> applying retention policy"
retry_cmd 3 run_retention

if [ -n "${HEALTHCHECK_PING_URL:-}" ]; then
  curl -fsS --max-time 10 --retry 3 "$HEALTHCHECK_PING_URL" >/dev/null || true
fi

echo "==> backup complete ($STAMP)"
