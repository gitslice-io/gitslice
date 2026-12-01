#!/usr/bin/env bash
# End-to-end smoke test against a running self-hosted Docker Compose stack.
# Verifies:
#   1. /healthz and /readyz on gitslice-server (via Caddy single-host proxy)
#   2. Local Dex OIDC discovery endpoint
#   3. Full OIDC browser Authorization Code + PKCE login (Dex -> /auth/oidc/callback -> /auth/oidc/token)
#   4. Containerized Web UI SSR rendering in self-hosted OIDC mode (no Clerk script)
#   5. Authenticated Connect RPC (GetAuthStatus) using the OIDC-minted session token
#   6. OIDC logout + immediate session revocation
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

step "6. Logout via POST /auth/oidc/logout and verify immediate revocation"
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
  echo "FAIL: revoked session token still returned HTTP 200" >&2
  exit 1
fi
echo "Session revocation verified (HTTP $REVOKED_CODE)"
echo ""
echo "ALL SELF-HOSTED SMOKE CHECKS PASSED!"
