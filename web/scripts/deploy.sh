#!/usr/bin/env bash
# Build and deploy the Cloudflare Worker web app by hand (break-glass; the
# deploy-web automation normally does this).
#
# Usage: deploy.sh production
#   production -> sources ../.env.prod, wrangler --env production (gitslice.io)
#
# Invoked via the `deploy:production` pnpm script.
set -euo pipefail

ENV="${1:-}"
case "$ENV" in
  production) ENV_FILE_NAME=".env.prod" ;;   # note: prod file is .env.prod
  *) echo "usage: $0 production" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WEB_ROOT="$ROOT/web"
ENV_FILE="$ROOT/$ENV_FILE_NAME"

if [[ ! -f "$ENV_FILE" ]]; then
  echo "missing $ENV_FILE" >&2
  exit 1
fi

set -a
# shellcheck disable=SC1090
. "$ENV_FILE"
set +a

export VITE_API_BASE_URL="${VITE_API_BASE_URL:-${PUBLIC_API_BASE_URL:-}}"
export VITE_GITSLICE_GIT_HTTP_BASE_URL="${VITE_GITSLICE_GIT_HTTP_BASE_URL:-${PUBLIC_GITSLICE_GIT_HTTP_BASE_URL:-}}"
# Tag analytics events with the deploy target (production) unless the
# env file already pins VITE_POSTHOG_ENV explicitly.
export VITE_POSTHOG_ENV="${VITE_POSTHOG_ENV:-$ENV}"

if [[ -z "${VITE_CLERK_PUBLISHABLE_KEY:-}" ]]; then
  echo "VITE_CLERK_PUBLISHABLE_KEY is required in $ENV_FILE" >&2
  exit 1
fi
if [[ -z "${VITE_CLERK_AUTHORIZED_PARTIES:-}" ]]; then
  echo "VITE_CLERK_AUTHORIZED_PARTIES is required in $ENV_FILE" >&2
  exit 1
fi
if [[ -z "${VITE_API_BASE_URL:-}" ]]; then
  echo "VITE_API_BASE_URL or PUBLIC_API_BASE_URL is required in $ENV_FILE" >&2
  exit 1
fi
if [[ -z "${VITE_GITSLICE_GIT_HTTP_BASE_URL:-}" ]]; then
  echo "VITE_GITSLICE_GIT_HTTP_BASE_URL or PUBLIC_GITSLICE_GIT_HTTP_BASE_URL is required in $ENV_FILE" >&2
  exit 1
fi

cd "$WEB_ROOT"
pnpm run build
if [[ -n "${CLERK_SECRET_KEY:-}" ]]; then
  printf '%s' "$CLERK_SECRET_KEY" | pnpm exec wrangler secret put CLERK_SECRET_KEY --env "$ENV"
fi
# Use pnpm exec so the locally-installed wrangler resolves regardless of how
# this script is invoked (bare `wrangler` only works when node_modules/.bin is
# on PATH, e.g. under `pnpm run`).
pnpm exec wrangler deploy --env "$ENV"

if [[ "${SKIP_POST_DEPLOY_SMOKE:-0}" != "1" ]]; then
  SMOKE_URL="${SMOKE_BASE_URL:-https://gitslice.io}"
  node scripts/post-deploy-smoke.mjs "$SMOKE_URL"
fi
