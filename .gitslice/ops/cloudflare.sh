#!/usr/bin/env bash
# Cloudflare runbooks of ../automations.yaml (deploy-dispatcher,
# deploy-doorbell, deploy-web, rollback-web, cloudflare-selftest).
# Executed on the production VM automation runner (@gitslice/prod-vm-runners)
# from a checkout of /gitslice/gitslice at main, reusing lockfile-hashed
# local node_modules and pnpm store caches under $HOME/.cache/gitslice-deploy.
#
# Rebuilding the 5 BashRunner Docker images (changes under cmd/gs-exec/ or
# workers/automation-dispatch/containers/*.Dockerfile) runs via deploy-dispatcher-images
# on Cloud Build, which has a Docker daemon.
set -euo pipefail

op="${OP:?OP names the operation}"
account="02fa014ee5c259f9cb1e01cf224ae197"
export CLOUDFLARE_ACCOUNT_ID="$account" WRANGLER_SEND_METRICS=false CI=1
CACHE_ROOT="${HOME:-/tmp}/.cache/gitslice-deploy"
PNPM_VERSION="11.5.0"
export pnpm_config_store_dir="$CACHE_ROOT/pnpm-store"
export pnpm_config_verify_deps_before_run=false
mkdir -p "$pnpm_config_store_dir"

# Ensure pnpm is on PATH even on a VM that only has Node + npm globally installed.
if ! command -v pnpm >/dev/null 2>&1; then
  pnpm_tool="$CACHE_ROOT/pnpm-tool-$PNPM_VERSION"
  if [ ! -x "$pnpm_tool/node_modules/.bin/pnpm" ]; then
    echo "[cache] installing pnpm@$PNPM_VERSION into $pnpm_tool"
    rm -rf "$pnpm_tool"
    mkdir -p "$pnpm_tool"
    npm --prefix "$pnpm_tool" install --no-audit --no-fund --loglevel=error "pnpm@$PNPM_VERSION"
  fi
  export PATH="$pnpm_tool/node_modules/.bin:$PATH"
fi

# copy_tree <src> <dst> copies directory <src> to <dst> without ever nesting
# <src> inside a partially created <dst>. Prefers hardlinks when <src> and
# <dst> share a filesystem (fast ~0.2s hits) and cleans up <dst> before falling
# back to a regular archive copy across filesystems (e.g. tmpfs <-> disk).
copy_tree() {
  local src="$1" dst="$2"
  local dst_parent src_dev dst_dev
  dst_parent="$(dirname "$dst")"
  mkdir -p "$dst_parent"
  rm -rf "$dst"
  src_dev="$(stat -c '%d' "$src" 2>/dev/null || stat -f '%d' "$src" 2>/dev/null || true)"
  dst_dev="$(stat -c '%d' "$dst_parent" 2>/dev/null || stat -f '%d' "$dst_parent" 2>/dev/null || true)"
  if [ -n "$src_dev" ] && [ "$src_dev" = "$dst_dev" ]; then
    if cp -al "$src" "$dst" 2>/dev/null; then
      return 0
    fi
    rm -rf "$dst"
  fi
  cp -a "$src" "$dst"
}

# ensure_node_modules <dir> <cache_name> populates <dir>/node_modules from a
# lockfile-keyed local cache on the VM runner, falling back to
# `pnpm install --frozen-lockfile --prefer-offline` on a lockfile change or
# invalid cache entry.
ensure_node_modules() {
  local dir="$1" name="$2"
  local lock_hash cache_nm tmp_nm
  lock_hash="$(cat "$dir/pnpm-lock.yaml" "$dir/pnpm-workspace.yaml" 2>/dev/null | sha256sum | awk '{print substr($1,1,16)}')"
  cache_nm="$CACHE_ROOT/nm-${name}-${lock_hash}"
  if [ -d "$cache_nm" ]; then
    if [ -f "$cache_nm/.modules.yaml" ]; then
      echo "[cache] node_modules hit ($name/$lock_hash)"
      if copy_tree "$cache_nm" "$dir/node_modules" && [ -f "$dir/node_modules/.modules.yaml" ]; then
        return 0
      fi
      echo "[cache] node_modules restore failed ($name/$lock_hash); rebuilding"
    else
      echo "[cache] node_modules invalid ($name/$lock_hash); rebuilding"
    fi
    rm -rf "$cache_nm" "$dir/node_modules"
  fi
  echo "[cache] node_modules miss ($name/$lock_hash); running pnpm install"
  (cd "$dir" && pnpm install --frozen-lockfile --prefer-offline)
  tmp_nm="$CACHE_ROOT/.nm-${name}-${lock_hash}.$$"
  if copy_tree "$dir/node_modules" "$tmp_nm" && [ -f "$tmp_nm/.modules.yaml" ]; then
    if [ ! -d "$cache_nm" ]; then
      mv "$tmp_nm" "$cache_nm" || rm -rf "$tmp_nm"
    else
      rm -rf "$tmp_nm"
    fi
    # Keep only the 2 newest cached lockfile versions per app.
    ls -dt "$CACHE_ROOT"/nm-"${name}"-* 2>/dev/null | tail -n +3 | xargs -r rm -rf
  else
    rm -rf "$tmp_nm"
  fi
}

api() {
  local path="$1"
  shift
  curl -fsS --retry 3 --retry-all-errors -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \
    -H 'Content-Type: application/json' "https://api.cloudflare.com/client/v4/accounts/$account/$path" "$@"
}
json() { node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{const v=JSON.parse(s);console.log(eval(process.argv[1])??"")})' "$1"; }

# deploy_config <dir> <node expression editing cfg> writes the Worker's
# wrangler.jsonc, edited, to <dir>/wrangler.automation.json.
deploy_config() {
  node -e '
    const fs = require("fs");
    const [dir, edit] = process.argv.slice(1);
    const src = fs.readFileSync(dir + "/wrangler.jsonc", "utf8").split("\n").filter((l) => !l.trim().startsWith("//")).join("\n");
    const cfg = JSON.parse(src);
    delete cfg["$schema"];
    eval(edit);
    fs.writeFileSync(dir + "/wrangler.automation.json", JSON.stringify(cfg, null, 2));
  ' "$1" "$2"
}

# upload_and_deploy <dir>: a new version of the Worker at 100%.
upload_and_deploy() {
  local dir="$1" out version
  out="$(cd "$dir" && pnpm exec wrangler versions upload -c wrangler.automation.json --message "gitslice automation $op" 2>&1)" || { echo "$out"; return 1; }
  echo "$out" | grep -v -i token | tail -4
  version="$(echo "$out" | sed -n 's/.*Worker Version ID: *\([0-9a-f-]\{36\}\).*/\1/p' | tail -1)"
  [ -n "$version" ] || { echo "no version id in wrangler's output" >&2; return 1; }
  echo "deploying version $version"
  (cd "$dir" && pnpm exec wrangler versions deploy "$version@100%" -c wrangler.automation.json -y 2>&1 | grep -v -i token | tail -3)
}

# deploy_web <env> <site> builds the web app from this checkout and deploys
# it with wrangler to <env> of web/wrangler.jsonc. Its build variables are
# public and live in web/build.<env>.vars; its secrets (CLERK_SECRET_KEY) are
# Worker secrets, which a deploy keeps.
deploy_web() {
  local env="$1" site="$2"
  ensure_node_modules web web
  set -a
  . "web/build.$env.vars"
  set +a
  export NODE_OPTIONS="${NODE_OPTIONS:+$NODE_OPTIONS }--max-old-space-size=1536"
  (cd web && pnpm run build 2>&1 | tail -10)
  (cd web && pnpm exec wrangler deploy --env "$env" --message "gitslice automation $op" 2>&1 | grep -v -i token | tail -6)
  curl -fsS -o /dev/null --retry 3 --retry-all-errors "$site/" && echo "$site/ answers"
}

case "$op" in
  cloudflare-selftest)
    echo "node $(node -v) pnpm $(pnpm -v)"
    n="$(api workers/scripts | json 'v.result.length')"
    echo "the token reaches Cloudflare: $n Workers in the account"
    ;;

  deploy-dispatcher)
    ensure_node_modules workers/automation-dispatch automation-dispatch
    # The images as built and pushed before, pinned by digest: no build.
    deploy_config workers/automation-dispatch '
      const lock = JSON.parse(fs.readFileSync(dir + "/containers/images.lock.json", "utf8"));
      for (const c of cfg.containers ?? []) {
        c.images = Object.fromEntries(Object.keys(c.images ?? {}).map((name) => {
          if (!lock[name]) throw new Error("containers/images.lock.json has no image " + name);
          return [name, { image: lock[name] }];
        }));
      }'
    echo "deploying the dispatcher from VM runner"
    upload_and_deploy workers/automation-dispatch
    ;;

  deploy-doorbell)
    ensure_node_modules workers/doorbell doorbell
    # The Cloudflare CI runners (docs/design/32) stay off: no runner container,
    # no runner daemon, as deployed today.
    deploy_config workers/doorbell 'delete cfg.containers; cfg.vars.RUNNER_DAEMON_ID = "";'
    (cd workers/doorbell && pnpm exec wrangler deploy -c wrangler.automation.json 2>&1 | grep -v -i token | tail -6)
    ;;

  deploy-edge-cache)
    ensure_node_modules workers/edge-cache edge-cache
    (cd workers/edge-cache && pnpm exec wrangler deploy --message "gitslice automation $op" 2>&1 | grep -v -i token | tail -6)
    curl -fsS -o /dev/null --retry 3 --retry-all-errors https://objects.gitslice.io/healthz && echo "https://objects.gitslice.io/healthz answers"
    ;;

  sync-edge-cache-secret)
    if [ ! -x /opt/gitslice/bin/sync-edge-cache-secret.sh ]; then
      echo "missing /opt/gitslice/bin/sync-edge-cache-secret.sh on VM; install it once as root:" >&2
      echo "  sudo install -o root -g root -m 0755 ops/vm/sync-edge-cache-secret.sh /opt/gitslice/bin/sync-edge-cache-secret.sh" >&2
      echo "  sudo install -o root -g root -m 0440 ops/vm/systemd/gitslice-sudoers /etc/sudoers.d/gitslice-deployer" >&2
      exit 1
    fi
    printf '%s\n' "$CLOUDFLARE_API_TOKEN" | sudo -n /opt/gitslice/bin/sync-edge-cache-secret.sh
    status="$(curl -sS -o /dev/null -w '%{http_code}' https://objects.gitslice.io/v1/objects/blobs/sha256:0000000000000000000000000000000000000000000000000000000000000000)"
    [ "$status" = "401" ] || { echo "expected HTTP 401 from objects.gitslice.io after secret sync, got $status" >&2; exit 1; }
    echo "objects.gitslice.io verified active (unauthenticated request returned HTTP 401)"
    ;;

  deploy-web)
    deploy_web production https://gitslice.io
    ;;

  rollback-web)
    version="${INPUT_VERSION:?input version is required}"
    [[ "$version" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]] || { echo "version must be a Worker version id" >&2; exit 1; }
    echo "recent deployments of gitslice-web-production:"
    api workers/scripts/gitslice-web-production/deployments | json 'v.result.deployments.slice(0, 5).map(d => d.created_on + "  " + d.versions.map(x => x.version_id + "@" + x.percentage + "%").join(" ")).join("\n")'
    api workers/scripts/gitslice-web-production/deployments -X POST \
      -d "{\"strategy\":\"percentage\",\"versions\":[{\"version_id\":\"$version\",\"percentage\":100}],\"annotations\":{\"workers/message\":\"gitslice automation rollback-web\"}}" >/dev/null
    echo "gitslice-web-production serves version $version; the next deploy-web or push to main moves it back"
    curl -fsS -o /dev/null https://gitslice.io/ && echo "https://gitslice.io/ answers"
    ;;

  *)
    echo "not an operation: $op" >&2
    exit 1
    ;;
esac
