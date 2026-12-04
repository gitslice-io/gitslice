#!/usr/bin/env bash
# Syncs the derived 32-byte HMAC-SHA256 edge read token key (EDGE_TOKEN_KEY_B64)
# from /etc/gitslice/server.env to the gitslice-edge-cache Cloudflare Worker.
#
# Runs as root (invoked via narrow sudoers by gitslice-deployer, or directly by
# root). The master GITSLICE_SECRETS_KEY never leaves the VM; only the domain-
# separated subkey ("gitslice edge read tokens v1") is uploaded to Cloudflare.
#
# Usage:
#   printf '%s\n' "$CLOUDFLARE_API_TOKEN" | sudo /opt/gitslice/bin/sync-edge-cache-secret.sh
set -euo pipefail

ENV_FILE="${GITSLICE_ENV_FILE:-/etc/gitslice/server.env}"
CF_ACCOUNT_ID="02fa014ee5c259f9cb1e01cf224ae197"
CF_WORKER_NAME="gitslice-edge-cache"
SECRET_NAME="EDGE_TOKEN_KEY_B64"

if [ "$#" -ne 0 ]; then
  echo "usage: printf '%s\\n' \"\$CLOUDFLARE_API_TOKEN\" | sudo $0" >&2
  exit 2
fi

if [ ! -r "$ENV_FILE" ]; then
  echo "missing server env file: $ENV_FILE" >&2
  exit 1
fi

IFS= read -r CF_API_TOKEN || true
CF_API_TOKEN="$(printf '%s' "$CF_API_TOKEN" | tr -d '\r\n')"
if [ -z "$CF_API_TOKEN" ]; then
  echo "CLOUDFLARE_API_TOKEN must be passed on stdin" >&2
  exit 2
fi

# Extract GITSLICE_SECRETS_KEY without executing arbitrary code or printing secrets.
set -a
# shellcheck source=/dev/null
source "$ENV_FILE"
set +a

if [ -z "${GITSLICE_SECRETS_KEY:-}" ]; then
  echo "GITSLICE_SECRETS_KEY is empty in $ENV_FILE" >&2
  exit 1
fi

export CF_API_TOKEN CF_ACCOUNT_ID CF_WORKER_NAME SECRET_NAME
python3 - <<'PY'
import base64
import hashlib
import hmac
import json
import os
import sys
import urllib.error
import urllib.request

secrets_key = os.environ["GITSLICE_SECRETS_KEY"].strip()
if not secrets_key:
    sys.stderr.write("GITSLICE_SECRETS_KEY is blank\n")
    sys.exit(1)

derived = hmac.new(
    secrets_key.encode("utf-8"),
    b"gitslice edge read tokens v1",
    hashlib.sha256,
).digest()
derived_b64 = base64.b64encode(derived).decode("ascii")

account = os.environ["CF_ACCOUNT_ID"]
worker = os.environ["CF_WORKER_NAME"]
secret_name = os.environ["SECRET_NAME"]
token = os.environ["CF_API_TOKEN"]

url = f"https://api.cloudflare.com/client/v4/accounts/{account}/workers/scripts/{worker}/secrets"
payload = json.dumps({
    "name": secret_name,
    "type": "secret_text",
    "text": derived_b64,
}).encode("utf-8")

req = urllib.request.Request(
    url,
    data=payload,
    method="PUT",
    headers={
        "Authorization": f"Bearer {token}",
        "Content-Type": "application/json",
        "User-Agent": "gitslice-edge-secret-sync/1.0",
    },
)

try:
    with urllib.request.urlopen(req, timeout=20) as resp:
        body = json.loads(resp.read().decode("utf-8"))
except urllib.error.HTTPError as exc:
    sys.stderr.write(f"Cloudflare API error: HTTP {exc.code}\n")
    try:
        err_body = json.loads(exc.read().decode("utf-8"))
        for err in err_body.get("errors", []):
            sys.stderr.write(f"  code={err.get('code')} message={err.get('message')}\n")
    except Exception:
        pass
    sys.exit(1)

if not body.get("success"):
    sys.stderr.write("Cloudflare API returned success=false\n")
    for err in body.get("errors", []):
        sys.stderr.write(f"  code={err.get('code')} message={err.get('message')}\n")
    sys.exit(1)

print(f"synced {secret_name} (32-byte derived HMAC-SHA256 subkey) to {worker}")
PY
