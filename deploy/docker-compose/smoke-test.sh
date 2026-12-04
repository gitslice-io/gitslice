#!/usr/bin/env bash
# End-to-end test runner against a running self-hosted Docker Compose stack.
#
# Usage:
#   ./smoke-test.sh [BASE_URL] [--web]
#
# Runs:
#   1. Go + gs CLI + Git + OIDC + Web SSR/asset E2E suite (./tests/selfhost)
#   2. Optional (--web or RUN_WEB_E2E=1): Playwright real-browser E2E suite
#      (web/e2e/public-smoke.spec.ts + web/e2e/selfhost-e2e.spec.ts)
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
RUN_WEB_E2E="${RUN_WEB_E2E:-0}"

for arg in "$@"; do
  case "$arg" in
    --web)
      RUN_WEB_E2E="1"
      ;;
    http://*|https://*)
      BASE_URL="$arg"
      ;;
    *)
      echo "usage: $0 [BASE_URL] [--web]" >&2
      exit 2
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
  echo "FAIL: go toolchain is required to run ./tests/selfhost E2E suite" >&2
  exit 1
fi

echo "==> Running self-hosted Go + gs CLI + Git + SSR/asset E2E suite against ${BASE_URL}"
(
  cd "${REPO_ROOT}"
  GITSLICE_SELFHOST_BASE_URL="${BASE_URL}" \
  GITSLICE_SELFHOST_DIRECT_GRPC_ADDR="${GITSLICE_SELFHOST_DIRECT_GRPC_ADDR:-127.0.0.1:${GITSLICE_GRPC_PORT:-50051}}" \
    go test -count=1 -v ./tests/selfhost
)

if [ "${RUN_WEB_E2E}" = "1" ]; then
  echo ""
  echo "==> Running Playwright real-browser E2E suite against ${BASE_URL}"
  (
    cd "${REPO_ROOT}/web"
    E2E_BASE_URL="${BASE_URL}" \
    E2E_SERVER_ADDR="${GITSLICE_SELFHOST_GRPC_ADDR:-localhost:${GITSLICE_PORT:-8080}}" \
    E2E_TARGET="selfhost" \
      pnpm run test:e2e:public
    E2E_BASE_URL="${BASE_URL}" \
    E2E_SERVER_ADDR="${GITSLICE_SELFHOST_GRPC_ADDR:-localhost:${GITSLICE_PORT:-8080}}" \
    E2E_TARGET="selfhost" \
      pnpm run test:e2e:selfhost
  )
fi

echo ""
echo "ALL SELF-HOSTED E2E CHECKS PASSED!"
