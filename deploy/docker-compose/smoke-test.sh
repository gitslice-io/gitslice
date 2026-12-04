#!/usr/bin/env bash
# End-to-end smoke test against a running self-hosted Docker Compose stack.
# Verifies:
#   1. /healthz and /readyz on gitslice-server (via Caddy single-host proxy)
#   2. Local Dex OIDC discovery endpoint
#   3. Full OIDC browser Authorization Code + PKCE login (Dex -> /auth/oidc/callback -> /auth/oidc/token)
#   4. Containerized Web UI SSR rendering in self-hosted OIDC mode (no Clerk script)
#   5. Authenticated Connect RPC (GetAuthStatus) using the OIDC-minted session token
#   6. Core Gitslice operations (account, slice, blob upload, changeset create/update/diff/submit, ReadFile, ListDirectory, ReadTrees)
#   7. Single-host /v1/objects/* routing, token minting, and immutable blob fetch through Caddy
#   8. OIDC logout + immediate session revocation across Connect RPC and /v1/objects/token
set -euo pipefail

BASE_URL="${1:-${BASE_URL:-http://localhost:8080}}"
EMAIL="${OIDC_TEST_EMAIL:-admin@example.com}"
PASSWORD="${OIDC_TEST_PASSWORD:-password}"
COOKIE_JAR="$(mktemp)"
trap 'rm -f "$COOKIE_JAR"' EXIT

step() { printf '\n==> %s\n' "$*"; }

step "1. Verify /healthz and /readyz"
curl -fsS "${BASE_URL}/healthz" | grep -qx "ok"
curl -fsS "${BASE_URL}/readyz" | grep -qx "ok"
echo "healthz + readyz OK"

step "2. Verify local Dex OIDC discovery"
curl -fsS "${BASE_URL}/dex/.well-known/openid-configuration" | grep -q '"authorization_endpoint"'
echo "Dex OIDC discovery OK"

step "3. Verify self-hosted Web UI SSR (no Clerk script, SSO button present)"
HOME_HTML="$(curl -fsS "${BASE_URL}/")"
echo "$HOME_HTML" | grep -q "Sign in with SSO"
if echo "$HOME_HTML" | grep -q "clerk.browser.js"; then
  echo "FAIL: Clerk script should not be present in OIDC self-hosted mode" >&2
  exit 1
fi
echo "Web UI SSR OK"

step "4. Execute full OIDC PKCE login against Dex"
# 4a. Start OIDC login -> redirects to Dex authorization URL (follows redirect to Dex password form)
DEX_FORM_URL="$(curl -sS -c "$COOKIE_JAR" -b "$COOKIE_JAR" -L -o /tmp/gs-dex-form.html -w '%{url_effective}' "${BASE_URL}/auth/oidc/login?return_to=/")"
FORM_ACTION="$(grep -oE 'action="[^"]+"' /tmp/gs-dex-form.html | head -n1 | sed -E 's/^action="|"$//g' | sed 's/&amp;/\&/g')"
rm -f /tmp/gs-dex-form.html
if [ -z "$FORM_ACTION" ]; then
  echo "FAIL: could not extract Dex login form action from $DEX_FORM_URL" >&2
  exit 1
fi
case "$FORM_ACTION" in
  http://*|https://*) POST_URL="$FORM_ACTION" ;;
  *) POST_URL="${BASE_URL}${FORM_ACTION}" ;;
esac

# 4b. Submit credentials to Dex -> redirects to /auth/oidc/callback -> sets gs_oidc_session cookie
FINAL_URL="$(curl -sS -c "$COOKIE_JAR" -b "$COOKIE_JAR" -L -o /dev/null -w '%{url_effective}' \
  --data-urlencode "login=${EMAIL}" \
  --data-urlencode "password=${PASSWORD}" \
  "$POST_URL")"
if ! grep -q "gs_oidc_session" "$COOKIE_JAR"; then
  echo "FAIL: gs_oidc_session cookie was not set (final URL: $FINAL_URL)" >&2
  exit 1
fi
echo "OIDC callback set HttpOnly session cookie (redirected to $FINAL_URL)"

step "5. Exchange HttpOnly session cookie via POST /auth/oidc/token and call GetAuthStatus"
TOKEN_JSON="$(curl -fsS -c "$COOKIE_JAR" -b "$COOKIE_JAR" -X POST \
  -H "X-Gitslice-OIDC-Auth: 1" \
  "${BASE_URL}/auth/oidc/token")"
SESSION_TOKEN="$(printf '%s' "$TOKEN_JSON" | sed -nE 's/.*"token":"([^"]+)".*/\1/p')"
if [ -z "$SESSION_TOKEN" ]; then
  echo "FAIL: empty token in $TOKEN_JSON" >&2
  exit 1
fi
AUTH_STATUS="$(curl -fsS -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Connect-Protocol-Version: 1" \
  -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/gitslice.core.v1.AuthService/GetAuthStatus")"
echo "GetAuthStatus: $AUTH_STATUS"
echo "$AUTH_STATUS" | grep -q '"subjectId"'

step "6. Exercise core Gitslice operations (account, slice, blob, changeset, submit, read)"
connect_rpc() {
  local method="$1"
  local body="$2"
  curl -fsS -X POST \
    -H "Authorization: Bearer ${SESSION_TOKEN}" \
    -H "Connect-Protocol-Version: 1" \
    -H "Content-Type: application/json" \
    -d "$body" \
    "${BASE_URL}${method}"
}

ACCOUNT="$(printf '%s' "$AUTH_STATUS" | sed -nE 's/.*"accounts":\["([^"]+)".*/\1/p')"
if [ -z "$ACCOUNT" ]; then
  CHOOSE_JSON="$(connect_rpc "/gitslice.core.v1.AuthService/ChooseUsername" '{"username":"smoke-admin"}')"
  ACCOUNT="$(printf '%s' "$CHOOSE_JSON" | sed -nE 's/.*"account":"([^"]+)".*/\1/p')"
  if [ -z "$ACCOUNT" ]; then
    echo "FAIL: ChooseUsername did not return an account: $CHOOSE_JSON" >&2
    exit 1
  fi
fi

SMOKE_SLICE="smoke"
RESOLVE_CODE="$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Connect-Protocol-Version: 1" \
  -H "Content-Type: application/json" \
  -d "{\"ref\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"}}" \
  "${BASE_URL}/gitslice.core.v1.SliceService/ResolveSlice")"
if [ "$RESOLVE_CODE" != "200" ]; then
  connect_rpc "/gitslice.core.v1.SliceService/CreateSlice" \
    "{\"ref\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"includedPaths\":[\"/${ACCOUNT}/${SMOKE_SLICE}\"],\"visibility\":\"private\",\"description\":\"Self-hosted smoke test slice\"}" >/dev/null
fi

REF_JSON="$(connect_rpc "/gitslice.core.v1.RepositoryService/GetRef" '{}')"
BASE_COMMIT_ID="$(printf '%s' "$REF_JSON" | sed -nE 's/.*"commitId":"([^"]+)".*/\1/p')"
if [ -z "$BASE_COMMIT_ID" ]; then
  echo "FAIL: GetRef did not return commitId: $REF_JSON" >&2
  exit 1
fi

RUN_ID="$(date +%s)-$$"
SMOKE_FILE="smoke-${RUN_ID}.txt"
SMOKE_PATH="/${ACCOUNT}/${SMOKE_SLICE}/${SMOKE_FILE}"
PAYLOAD="hello from self-hosted gitslice smoke test ${RUN_ID}"
PAYLOAD_B64="$(printf '%s' "$PAYLOAD" | base64 | tr -d '\r\n')"

UPLOAD_JSON="$(connect_rpc "/gitslice.core.v1.BlobService/UploadBlob" \
  "{\"slice\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"data\":\"${PAYLOAD_B64}\"}")"
BLOB_ID="$(printf '%s' "$UPLOAD_JSON" | sed -nE 's/.*"blobId":"([^"]+)".*/\1/p')"
CONTENT_HASH="$(printf '%s' "$UPLOAD_JSON" | sed -nE 's/.*"contentHash":"([^"]+)".*/\1/p')"
if [ -z "$BLOB_ID" ] || [ -z "$CONTENT_HASH" ]; then
  echo "FAIL: UploadBlob missing blobId/contentHash: $UPLOAD_JSON" >&2
  exit 1
fi

CS_JSON="$(connect_rpc "/gitslice.core.v1.ChangesetService/CreateChangeset" \
  "{\"authoringSlice\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"baseCommitId\":\"${BASE_COMMIT_ID}\",\"title\":\"Smoke test ${RUN_ID}\"}")"
CS_ID="$(printf '%s' "$CS_JSON" | sed -nE 's/.*"id":"([^"]+)".*/\1/p')"
if [ -z "$CS_ID" ]; then
  echo "FAIL: CreateChangeset missing id: $CS_JSON" >&2
  exit 1
fi

PS_JSON="$(connect_rpc "/gitslice.core.v1.ChangesetService/UpdateChangeset" \
  "{\"changesetId\":\"${CS_ID}\",\"baseCommitId\":\"${BASE_COMMIT_ID}\",\"fileEdits\":[{\"op\":\"upsert\",\"path\":\"${SMOKE_PATH}\",\"blobId\":\"${BLOB_ID}\",\"contentHash\":\"${CONTENT_HASH}\",\"mode\":33188}]}")"
PS_ID="$(printf '%s' "$PS_JSON" | sed -nE 's/.*"id":"([^"]+)".*/\1/p')"
if [ -z "$PS_ID" ]; then
  echo "FAIL: UpdateChangeset missing patchset id: $PS_JSON" >&2
  exit 1
fi

DIFF_JSON="$(connect_rpc "/gitslice.core.v1.ChangesetService/DiffChangeset" "{\"changesetId\":\"${CS_ID}\"}")"
echo "$DIFF_JSON" | grep -q "\"${SMOKE_PATH}\""

connect_rpc "/gitslice.core.v1.ChangesetService/SubmitChangeset" \
  "{\"changesetId\":\"${CS_ID}\",\"expectedCurrentPatchsetId\":\"${PS_ID}\"}" >/dev/null

LANDED_COMMIT_ID=""
for _ in $(seq 1 30); do
  GET_CS_JSON="$(connect_rpc "/gitslice.core.v1.ChangesetService/GetChangeset" "{\"changesetId\":\"${CS_ID}\"}")"
  if printf '%s' "$GET_CS_JSON" | grep -q '"status":"submitted"'; then
    LANDED_COMMIT_ID="$(printf '%s' "$GET_CS_JSON" | sed -nE 's/.*"commitId":"([^"]+)".*/\1/p')"
    if [ -n "$LANDED_COMMIT_ID" ]; then
      break
    fi
  fi
  sleep 0.5
done
if [ -z "$LANDED_COMMIT_ID" ]; then
  echo "FAIL: changeset ${CS_ID} did not finish publishing within 15s" >&2
  exit 1
fi

READ_JSON="$(connect_rpc "/gitslice.core.v1.RepositoryService/ReadFile" \
  "{\"slice\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"commitId\":\"${LANDED_COMMIT_ID}\",\"path\":\"${SMOKE_PATH}\"}")"
echo "$READ_JSON" | grep -q "\"data\":\"${PAYLOAD_B64}\""
echo "$READ_JSON" | grep -q "\"contentHash\":\"${CONTENT_HASH}\""

LS_JSON="$(connect_rpc "/gitslice.core.v1.RepositoryService/ListDirectory" \
  "{\"slice\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"commitId\":\"${LANDED_COMMIT_ID}\",\"path\":\"/${ACCOUNT}/${SMOKE_SLICE}\"}")"
echo "$LS_JSON" | grep -q "\"${SMOKE_FILE}\""

TREES_JSON="$(curl -fsS -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Connect-Protocol-Version: 1" \
  -H "Content-Type: application/json" \
  -H "x-gitslice-priority: interactive" \
  -d "{\"slice\":{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\"},\"commitId\":\"${LANDED_COMMIT_ID}\",\"path\":\"/${ACCOUNT}/${SMOKE_SLICE}\",\"maxDepth\":2}" \
  "${BASE_URL}/gitslice.core.v1.RepositoryService/ReadTrees")"
echo "$TREES_JSON" | grep -q '"treeId"'
echo "Core Gitslice operations OK (${ACCOUNT}:${SMOKE_SLICE} landed ${LANDED_COMMIT_ID})"

step "7. Verify single-host /v1/objects/* routing, token minting, and immutable blob fetch"
OBJ_UNAUTH_BODY="$(mktemp)"
OBJ_UNAUTH_CODE="$(curl -sS -o "$OBJ_UNAUTH_BODY" -w '%{http_code}' \
  "${BASE_URL}/v1/objects/blobs/${CONTENT_HASH}")"
if [ "$OBJ_UNAUTH_CODE" != "401" ] || ! grep -q '"error"' "$OBJ_UNAUTH_BODY"; then
  echo "FAIL: expected HTTP 401 JSON from /v1/objects/blobs/*, got HTTP $OBJ_UNAUTH_CODE ($(cat "$OBJ_UNAUTH_BODY"))" >&2
  rm -f "$OBJ_UNAUTH_BODY"
  exit 1
fi
rm -f "$OBJ_UNAUTH_BODY"

TOKEN_UNAUTH_CODE="$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
  -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/v1/objects/token")"
if [ "$TOKEN_UNAUTH_CODE" != "401" ]; then
  echo "FAIL: expected HTTP 401 from unauthenticated /v1/objects/token, got HTTP $TOKEN_UNAUTH_CODE" >&2
  exit 1
fi

EDGE_MINT_JSON="$(curl -fsS -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"account\":\"${ACCOUNT}\",\"slice\":\"${SMOKE_SLICE}\",\"commitId\":\"${LANDED_COMMIT_ID}\"}" \
  "${BASE_URL}/v1/objects/token")"
EDGE_TOKEN="$(printf '%s' "$EDGE_MINT_JSON" | sed -nE 's/.*"token":"([^"]+)".*/\1/p')"
if [ -z "$EDGE_TOKEN" ]; then
  echo "FAIL: POST /v1/objects/token missing token: $EDGE_MINT_JSON" >&2
  exit 1
fi

OBJ_HEADERS="$(mktemp)"
OBJ_BODY="$(mktemp)"
OBJ_CODE="$(curl -sS -D "$OBJ_HEADERS" -o "$OBJ_BODY" -w '%{http_code}' \
  -H "Authorization: Bearer ${EDGE_TOKEN}" \
  "${BASE_URL}/v1/objects/blobs/${CONTENT_HASH}")"
if [ "$OBJ_CODE" != "200" ] || ! grep -qi 'cache-control:.*immutable' "$OBJ_HEADERS" || [ "$(cat "$OBJ_BODY")" != "$PAYLOAD" ]; then
  echo "FAIL: GET /v1/objects/blobs/${CONTENT_HASH} = HTTP $OBJ_CODE, headers=$(tr '\r\n' ' ' < "$OBJ_HEADERS"), body=$(cat "$OBJ_BODY")" >&2
  rm -f "$OBJ_HEADERS" "$OBJ_BODY"
  exit 1
fi
rm -f "$OBJ_HEADERS" "$OBJ_BODY"
echo "/v1/objects/* single-host routing, token mint, & immutable blob fetch OK"

step "8. Logout via POST /auth/oidc/logout and verify immediate revocation"
curl -fsS -c "$COOKIE_JAR" -b "$COOKIE_JAR" -X POST \
  -H "X-Gitslice-OIDC-Auth: 1" \
  "${BASE_URL}/auth/oidc/logout" | grep -q '"ok":true'
REVOKED_CODE="$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Connect-Protocol-Version: 1" \
  -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/gitslice.core.v1.AuthService/GetAuthStatus")"
if [ "$REVOKED_CODE" = "200" ]; then
  echo "FAIL: revoked session token still returned HTTP 200 on Connect RPC" >&2
  exit 1
fi
REVOKED_EDGE_CODE="$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer ${SESSION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/v1/objects/token")"
if [ "$REVOKED_EDGE_CODE" != "401" ]; then
  echo "FAIL: revoked session token returned HTTP $REVOKED_EDGE_CODE on /v1/objects/token (expected 401)" >&2
  exit 1
fi
echo "Session revocation verified (Connect HTTP $REVOKED_CODE, /v1/objects/token HTTP $REVOKED_EDGE_CODE)"
echo ""
echo "ALL SELF-HOSTED SMOKE CHECKS PASSED!"
