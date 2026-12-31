# 34. Automations & Continuous Integration

> Consolidates `17_continuous_integration.md`, `31_ci_daemon.md`,
> `32_ci_dispatch_on_cloudflare.md`, `34_triggers.md`,
> `37_automations_and_containers.md`, `38_reusable_automations_and_pipelines.md`,
> and the surviving event/outbound primitives from `24_webhooks.md` (all
> archived in `design/archive/`) into one authoritative specification.

## Goal

One folder-scoped system for CI checks, event-driven workflows, manual
operational runbooks, reusable templates, and multi-step pipelines:

- Any folder can declare `<dir>/.gitslice/config.yaml` (`checks:`,
  `automations:`, `defaults:`, `services:`, `owners:`, and `merge:`),
  self-contained standalone `<dir>/.gitslice/workflows/<name>.{yaml,yml}` files
  (recommended for workflows, runbooks, and scheduled loops), and legacy split
  `<dir>/.gitslice/automations/*.yaml` files. Changes anywhere under that folder
  cascade up to the account root, just like `owners:` and folder-scoped secrets
  ([33_secrets.md](33_secrets.md)).
- Six action types share one engine, run log, and security model: `http`,
  `worker` (Cloudflare Dynamic Workers), `bash` (Cloudflare Containers,
  slice/account CI daemon pools, or `runs_on` automation agents), `agent`
  (Bring-Your-Own-Agent sandboxed runner execution), `uses`
  (standalone reusable template files outside `.gitslice/`), and `steps`
  (multi-step pipelines).
- A materialized, capability-filtered **Account Workflow Catalog** (`0115`),
  canonical live run inspection at `/runs/$runId` guarded by centralized
  `RunAccess`, a transactional cron scheduler (`0114`), per-source live push
  streaming (`WatchEvents`), operational inbox notifications, and explicitly
  authorized multi-folder `slice:` bindings (`0116`) unify CI checks,
  deployment pipelines, manual runbooks, and scheduled agent loops under one
  control plane.
- Patchset **Checks** (`CheckRun`) are the pass/fail verdict and submit gate
  interface produced by changeset-triggered `action.bash` automations (with
  `required: true` or explicit `checks:`), `worker` calls to
  `gs.checks.create`/`.update`, or local `gs cs capture` / `gs cs check`.
- Standalone slice webhooks (`24_webhooks.md`) were replaced by `action.http`,
  while the shared event bus (`server/internal/events`) and outbound SSRF/HMAC
  layer (`server/internal/outbound`) live on underneath automations and Git
  mirrors.

## Configuration (`.gitslice/config.yaml` & `.gitslice/workflows/<name>.yaml`)

```yaml
# services/billing/.gitslice/config.yaml
version: 1

defaults:
  image: golang:1.25
  cache: [/go/pkg/mod]
  timeout: 15m

services:
  postgres:
    image: postgres:16
    env: { POSTGRES_PASSWORD: test }
    ready: pg_isready -U postgres

automations:
  unit-test:                          # id: services/billing/unit-test
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["**/*.go", "go.mod", "go.sum"]
    action:
      bash:
        services: [postgres]
        run: go test ./...

  notify-deploy:                      # id: services/billing/notify-deploy
    description: Notify deployment webhook on Go changes
    on: [push]
    refs: [main]
    paths: ["**/*.go", "!**/*_test.go"]
    secrets: [DEPLOY_TOKEN, DEPLOY_HMAC]
    action:
      http:
        url: https://deploy.example.com/hooks/billing
        headers:
          Authorization: "Bearer ${{ secrets.DEPLOY_TOKEN }}"
        sign: DEPLOY_HMAC

  deploy-prod:
    description: Deploy billing service to production
    on: [manual]
    inputs:
      tag:
        type: string
        required: true
        pattern: "^v[0-9]+\\.[0-9]+\\.[0-9]+$"
    manual:
      roles: [admin, writer]
      require_human: true
      confirm: "Deploy billing to production?"
    secrets: [CLOUDFLARE_API_TOKEN]
    network: [api.cloudflare.com]
    concurrency_group: billing-prod
    timeout: 15m
    action:
      bash:
        runtime: node
        size: standard-1
        checkout: folder
        script: ops/deploy.sh
```

| Field | Req | Meaning |
| --- | --- | --- |
| `version` | yes | Format version (`1`). Unknown majors are refused. |
| `defaults` | no | Folder/file-level defaults inherited by `action.bash` automations (and sibling `.gitslice/automations/*.yaml` split files): `runs_on`, `checkout`, `exclude`, `image`, `build`, `setup`, `services`, `cache`, `env`, `memory`, `cpus`, `network`, `timeout`, `required`. |
| `services` | no | Named sidecar container specs (`image`, `env`, `ports`, `command`, `ready`) referenced by `action.bash.services` (shared with sibling `.gitslice/automations/*.yaml` split files). |
| `automations` | no* | Map of local name (`[a-zA-Z0-9_-]+`) to spec in `.gitslice/config.yaml` (*omit when defining only `owners:`/`checks:` or placing workflows in `.gitslice/workflows/<name>.yaml`). Qualified ID is `<dir>/<name>` (or `<name>` at account root). |
| `display_name` | no | Optional human-friendly title surfaced in the Account Workflows Hub and `ListAutomations`. |
| `description` | no | Human description shown in CLI, Account Workflows Hub, and folder Policy drawer. |
| `slice` | no | Optional same-account target slice handle (`<account>/<slice>`) binding a workflow to a slice's `included_paths` checkout scope (`0116`; privileged cross-folder bindings require an account-admin grant). |
| `enabled` | no | Presence-aware boolean (default `true`). Disabled automations (`enabled: false`) do not fire and never leave unrunnable required check obligations. |
| `on` | yes | Events (`push`, `tag.created`, `changeset.*` including `changeset.mirrored`, `check_run.completed`, `issue.*`), `manual`, `call` (reusable template), `schedule`, or `webhook`. |
| `schedule` | no | Cron schedule (`cron`, `timezone`) evaluated by the transactional scheduler (`0114`) when `schedule` is listed in `on:`. |
| `filter` | no | Optional event filter criteria (`labels`, `slices`, `actor_roles`). |
| `required` | no | Marks a changeset-triggered automation as a required submit gate; defaults `checks: [<name>]` and `checkout: folder` on `action.bash`. |
| `paths` | no | Globs relative to the defining folder or `/`-absolute, with `!` exclusions. Empty ⇒ any change under the folder. |
| `changes` | no | File change kinds (`added`, `modified`, `deleted`, `moved`). Default: all. |
| `refs` | no | Target refs (`main` ⇒ account default ref `refs/accounts/<account>/main`, or legacy `refs/global/main`). Default: slice default target. |
| `inputs` | no | Typed manual/template inputs (`string`, `choice`, `boolean`, `number`, `description`, `required`, `default`, `options`, `pattern`). |
| `manual` | no | Access policy for `manual` runs: `roles` (`[admin]` or `[admin, writer]`), `require_human: true`, `confirm: "..."`. |
| `secrets` | no | List of secret names at the defining folder (`[FOO]`), or mapping `{ TEMPLATE_SLOT: CALLER_SECRET }` for `action.uses`. |
| `reveal` | no | Explicit opt-in list of secrets exposed as plaintext (for local signing or `egress: direct`); always masked in logs. |
| `network` | no | Outbound HTTPS host allowlist (exact hostname or `*.example.com`) for cloud sandboxes, or `true` for daemon container network access. Default: none/offline. |
| `egress` | no | Cloud `bash` only: `offline` (default when `network:` omitted), `http-gate` (default when `network:` set), or `direct` (explicit raw TCP/UDP/TLS opt-in). |
| `checks` | no | Local check names (`<dir>/<name>`) the automation may create/update on a changeset. |
| `concurrency` | no | `cancel-superseded` (default for changeset events), `serial`, `collapse-queued` (latest-only: never cancels running/waiting runs, cancels older queued runs), or `parallel`. |
| `concurrency_group` | no | Account-wide named lock shared across automations (e.g. `prod-server` for deploy + rollback). Runs one at a time; defaults to `serial` (oldest first), or accepts `collapse-queued` (`trigger_runs.concurrency_group`). |
| `timeout` | no | Run deadline. Worker callback wait: default `1h`, max `7d`. Cloud bash: default `5m`, max `15m`. Daemon container bash: default `15m`, max `60m`. |
| `retry` | no | `worker` only: retry interrupted runs up to `N` times (max 5; default 0 = at-most-once). |
| `action` | yes | Exactly one of `http`, `worker`, `bash`, `agent`, `uses`, or `steps`. |

### Standalone Workflows (`.gitslice/workflows/<name>.yaml`)

Non-CI workflows — deployment pipelines, manual ops runbooks, and scheduled
agent loops — can live as self-contained one-file-per-workflow definitions under
`<dir>/.gitslice/workflows/<name>.yaml` (or `.yml`), keeping
`<dir>/.gitslice/config.yaml` focused on folder `owners:`, `merge:`, `defaults:`,
`services:`, and patchset `checks:`:

```yaml
# //gitslice/.gitslice/workflows/daily-security-review.yaml
version: 1
display_name: "Daily Security Review"
description: "Daily security audit via local BYOA host agent"
on: [schedule, manual]
schedule:
  cron: "0 8 * * *"
  timezone: "America/Los_Angeles"
manual:
  roles: [admin, writer]
concurrency_group: daily-security-review
concurrency: serial
timeout: 60m
action:
  agent:
    runs_on: [gitslice-automation]
    harness: agy
    slice: gitslice/home
    role: writer
    prompt_file: loops/prompts/daily-security-review.md
```

- **Deterministic unified folder loader (`contracts/automationspec/folder_loader.go:LoadFolder`):**
  Every folder merges (1) `.gitslice/config.yaml`, (2) legacy split
  `.gitslice/automations/*.{yaml,yml}`, and (3) standalone
  `.gitslice/workflows/*.{yaml,yml}`. The filename stem becomes the local name
  (`<dir>/<name>`, or `<name>` at account root), recording
  `source_origin: "workflow_file"` and canonical `config_file`. Top-level
  wrapper keys (`automations:`, `checks:`, `defaults:`) are rejected inside
  `.gitslice/workflows/`.
- **Self-contained isolation:** Unlike legacy `.gitslice/automations/*.yaml`,
  standalone `.gitslice/workflows/*.yaml` files **never** inherit sibling
  `.gitslice/config.yaml` `defaults:`, `services:`, or neighboring
  `.gitslice/Dockerfile`, and bash shorthand does not default `required: true`.
  Relative `action.worker` and `action.bash.script` paths still resolve from
  `<dir>/.gitslice/`, and `action.agent.prompt_file` resolves from `<dir>/`.
- **Fail-closed duplicate-ID disabling:** If the same local name is defined in
  more than one place in a folder (e.g. `config.yaml` and
  `.gitslice/workflows/<name>.yaml`), **all** colliding definitions are disabled
  (removed from the active set, never first-wins) and recorded as deterministic
  `FolderProblem` diagnostics in `automation_definition_problems`.
- **Account-root placement for cross-folder loops:** Account-wide scheduled
  loops live at `//<account>/.gitslice/workflows/<name>.yaml` rather than inside
  a child folder, preserving canonical IDs, `automation_schedules` identities,
  and cross-folder `write_paths` without polluting child folder policy views.

### Security Boundaries on Definitions

1. **Landed definitions for changeset events.** For `changeset.*` events,
   `.gitslice/config.yaml`, standalone `.gitslice/workflows/*.yaml`, split
   `.gitslice/automations/*.yaml`, and scripts are always read from the
   **target ref's head** (`refs/accounts/<account>/main`), never from the draft
   patchset — preventing unreviewed edits from exfiltrating folder secrets.
2. **`.gitslice/` admin approval (`server/service/automation_submit.go`).** Any
   changeset adding, modifying, or deleting a file under `.gitslice/` requires
   the author to be an account owner/admin, or an approval on the current
   patchset from another account owner/admin (enforced on single, merge, and
   stack submits).
3. **Folder-scoped secrets.** Automations only see secrets bound to their
   defining folder (and ancestors via longest-prefix precedence,
   [33_secrets.md](33_secrets.md)) that they explicitly list in `secrets:`.
   Manual runs additionally require `ActionUseSecrets` when secrets are used.

## Event Bus (`server/internal/events`) & Outbound Guard (`server/internal/outbound`)

### Event Bus (`server/internal/events/`)

Producers append immutable event records to `webhook_events` (thin store
wrappers in `server/internal/events/events.go` plus atomic writes inside the
publisher transaction for `changeset.submitted`):

| Event | Trigger | Matched folders |
| --- | --- | --- |
| `push` | Commit landed touching paths | Ancestor spine of each changed path |
| `tag.created` | New immutable tag created | Tagging slice's included folders and ancestors |
| `changeset.created`, `changeset.updated` | Patchset created/updated | Ancestor spine of patchset's changed paths |
| `changeset.approved`, `changeset.submitted`, `changeset.abandoned` | Changeset lifecycle transition | Ancestor spine of changeset's affected paths |
| `check_run.completed` | Check run reached terminal state | Ancestor spine of changeset's affected paths |

- **Payload envelope (`server/internal/events/payload.go`):** Carries `id`, `event`,
  `created_at`, `slice`, `sender` (`username`, `kind`: `user|agent|automation`),
  `automation` (`id`, `folder`), `changes[]` (`path`, `kind`, `old_path`),
  `definition_commit`, and event-specific `changeset`, `commit`, `tag`, or
  `check_run`.
- **Loop prevention:** Automations ignore events emitted by themselves, and
  dispatch halts past event `depth > 3`.
- **Throttled-host drain (`server/internal/events/dispatcher.go`):** Requests that
  record events drain inline for up to 2 s when automations exist (checked via
  a 30 s cache reset on `.gitslice/config.yaml` landings). A background
  sweep handles retries and timeouts while the server is active, pausing under
  `server/internal/activity` so Cloud Run and Neon scale to zero.
- **Deduplication & claims:** `trigger_runs` enforces uniqueness on
  `(trigger_id, event_id)` (manual reruns synthesize `<event_id>.rerun.<n>`).
  `StartRun` claims queued runs with a conditional update + 2-minute lease;
  expired leases mark `worker` runs `errored` unless `retry > 0`.

### Outbound Guard & Signing (`server/internal/outbound/`)

Used by `action.http` (and shared with external delivery paths):

- **SSRF guard (`server/internal/outbound/guard.go`):** Requires `https://`, rejects
  URL userinfo and lengths > 2048 bytes, and blocks loopback, private,
  link-local (cloud metadata), CGNAT, and reserved IP ranges both at validation
  time and **after DNS resolution** at dial time. Redirects are not followed;
  timeouts are 10 s. (`GITSLICE_WEBHOOK_ALLOW_PRIVATE_TARGETS=1` lifts this for
  local/test environments only.)
- **Headers & HMAC (`server/internal/outbound/post.go`):** Sends `Content-Type:
  application/json`, `X-Gitslice-Event`, `X-Gitslice-Event-ID`,
  `X-Gitslice-Delivery`, `X-Gitslice-Automation`, and (when `sign:` is set)
  `X-Gitslice-Signature-256: sha256=<hex HMAC-SHA256(secret, body)>`.
- **Retries:** `action.http` retries non-2xx / network errors at `1m`, `5m`,
  `30m`, `2h`, `6h`, `12h` (7 attempts total; refused targets fail
  immediately). `${{ secrets.NAME }}` is permitted in `url` and `headers` only.

## Actions & Execution Architecture

### 1. `http`
Executed directly by the Go server (`server/internal/automations/engine.go` +
`server/internal/outbound`). No Cloudflare sandbox needed.

- **Async callbacks (`wait_for_callback: true`):** When `http.wait_for_callback`
  is set, the engine injects `callback_url` into the JSON body (and
  `X-Gitslice-Callback-URL` header) before HMAC signing, allows
  `concurrency_group` serialization, and transitions the run to `waiting` (until
  `timeout`) on a 2xx response instead of immediately succeeding.
- The external endpoint reports progress and completion via `POST` to the
  callback URL (`/automation-callback/<run>/<sig>`, also proxied via
  `triggers.gitslice.io/cb/<run>/<sig>`):
  ```json
  {
    "lines": ["migrating database..."],
    "details_url": "https://ci.example.com/builds/42",
    "outputs": { "release": "v1.4.2" },
    "outcome": "succeeded",
    "error": ""
  }
  ```
  Progress callbacks (no `outcome`) append secret-masked `lines`, record
  `details_url`/`outputs`, and keep the run `waiting`; terminal callbacks
  (`succeeded`, `failed`, `errored`) finish the run and advance any parent
  `action.steps` pipeline. This eliminates boilerplate JS callback workers for
  standard webhook handoffs.

### 2. `worker` (Cloudflare Dynamic Workers — `//gitslice/workers/automation-dispatch/`)

```
Go server (gitslice-server)                   Cloudflare (triggers.gitslice.io)
  fan-out → insert trigger_runs (queued)
     │ POST /run {run_id, ts} (HMAC) ────────►  Worker "automation-dispatch"
     │                                          1. AutomationRunService.StartRun(run_id)
     │                                          2. env.LOADER.get("trigger-" + code_hash)
     │                                             → Dynamic Worker + globalOutbound Gate
     │                                          3. entrypoint.onEvent(event, gs)
     │                                          4. AutomationRunService.FinishRun
  external CI ── POST /cb/<run>/<sig> ────────► StartCallback → onCallback(req, gs)
```

- **Isolate reuse & limits:** Loaded via Cloudflare's Worker Loader binding
  (`env.LOADER`) keyed by `sha256(modules, network)` (max 50 relative ES
  modules under `.gitslice/`, max 1 MiB). One automation run per Worker
  invocation (respecting Cloudflare's 4-concurrent-Dynamic-Workers-per-request
  limit). `console.*` output is captured per call via `AsyncLocalStorage`
  (`nodejs_als`) and masked before `AppendRunLog`. Limits per run: 25 s wall
  time per `onEvent`/`onCallback` call, 50 subrequests, 64 KiB JSON `gs.state`,
  100 callbacks.
- **`gs` RPC stub:** Passed per call (`WorkerEntrypoint`), backed by a
  short-lived HMAC run token (`gstr_<run>.<exp>.<hmac>`):
  - `gs.checks.create` / `.update` (status, Markdown summary, `detailsUrl`,
    line `annotations` up to 200; upserts `check_results` for submit gates)
  - `gs.files.read(path, {at})` / `.list(dir, {at})` (`"event"` or `"base"`)
  - `gs.changeset.get()`
  - `gs.state.get()` / `.set(obj)` (64 KiB)
  - `gs.secret(name)` (sealed placeholder) / `gs.revealSecret(name)` (requires `reveal:`)
  - `gs.callbackUrl(data)` (`https://triggers.gitslice.io/cb/<run>/<hmac>`)
  - `gs.waitForCallback()`, `gs.finish()`, `gs.fail(message)` (ends run as
    `failed` without stack trace), `gs.setDetailsUrl(url)` (`https://`, ≤2048 B),
    `gs.setOutput(key, value)` (for pipelines/inspection), `gs.idempotencyKey(label)`
- **Sealed secrets & `globalOutbound` Gate (`//gitslice/workers/automation-dispatch/src/gate.ts`, `crypto.ts`):**
  - `gs.secret("NAME")` returns an AES-GCM sealed placeholder
    `gs-secret:v1:<sealed>` whose AAD binds it to `code_hash` and the run's
    deadline (`exp`). Plaintext secrets never enter the V8 isolate unless listed
    in `reveal:`.
  - Every `fetch` passes through `globalOutbound` (`prepareGateRequest`), which
    enforces `https://` only, no URL credentials, no IP literals or reserved
    hostnames (`.localhost`, `.internal`, `.local`, `.home.arpa`), and strict
    `network:` allowlist matching.
  - **Whole-URL secrets are rejected:** `prepareGateRequest` validates the URL
    *both before and after* unwrapping placeholders and requires
    `finalUrl.origin === url.origin`. A secret placeholder cannot supply or
    alter the request's scheme, credentials, or origin/host — it may only
    expand inside the path, query, headers (rejecting CR/LF), or textual body
    of an already-allowlisted `https://` origin.

### 3. `bash` (Cloudflare Containers, CI Daemons, or `runs_on` Agents)

`action: { bash: ... }` executes inline `run:` commands or `.gitslice/` scripts
on one of three targets determined by its fields:

- **`runs_on:` set** → self-hosted runner (`gs runner poll` /
  `gs runner start --account`) polling `POST /automation-runner/claim`, with
  optional Docker/Podman `image:`, `build:`, `setup:`, and `services:` execution
  via `cli/internal/checkexec`.
- **`image:` or `build:` set (without `runs_on:`)** → slice or account CI daemon
  pool (`runnerd` / `RunChecks`) via `cli/internal/checkexec`, projecting directly
  onto patchset `CheckRun` rows and logs.
- **Neither set** → single-run Cloudflare Containers
  (`scheduling_policy: "durable_object"`) managed by the `BashRunner` Durable
  Object in `//gitslice/workers/automation-dispatch/src/bash_runner.ts` (falling
  back to slice/account CI daemons on self-hosted servers without a Cloudflare
  dispatcher configured for changeset-scoped runs).

#### Cloudflare Containers (`BashRunner` DO + standalone `gs-exec`)

- **Curated container runtimes (`//gitslice/workers/automation-dispatch/containers/`):** Five
  digest-pinned images declared in `wrangler.jsonc`, each bundling `gs-exec`
  and symlinked `gs-auto`:
  - `base`, `node`, `python`, `go`, and `cloud` (`gcloud`, `aws`, `kubectl`,
    `psql`, `gh`, `terraform`).
  - Container sizes: `lite`, `basic`, `standard-1`, `standard-2`.
- **Bootstrap & privilege drop (`gs-exec` in `//gitslice/workers/automation-dispatch/`):**
  1. `BashRunner` calls `StartRun` and keeps secrets in Worker/DO RAM only
     (never persisted to DO SQLite). Non-revealed secrets are sealed with
     `gs-secret:v1:`.
  2. `BashRunner` registers `interceptOutboundHttp("gitslice.internal",
     GsBridge)` and boots the container with only a single-use 256-bit
     `BOOTSTRAP_NONCE` (no secrets in `envVars`).
  3. `gs-exec` (PID 1) calls `GET http://gitslice.internal/bootstrap` once;
     `GsBridge` atomically burns the nonce so user shell code cannot re-fetch it.
  4. `gs-exec` writes secrets to `/run/secrets/<NAME>` (`mode 0400`, exported
     as `$GITSLICE_SECRETS_DIR`), injects `$<NAME>`, `$INPUT_<UPPER_SNAKE>`,
     and `$GITSLICE_*` env vars.
  5. When `checkout: folder|account` is set, ephemeral containers fetch the
     landed tree archive from `GET http://gitslice.internal/archive` → Go server
     `/automation-archive` (`server/service/automation_archive.go`, capped at
     20,000 files / 256 MiB). Self-hosted `gs runner` agents use the
     content-addressed endpoints `GET /automation-archive/manifest` (up to
     250,000 files, no total byte cap) and `POST /automation-archive/blobs`
     (batched `tar.gz` keyed by `content_hash`), reusing the runner's local
     `ObjectCache` across runs and materializing workspaces via
     `workspace.ConfinedWriter` (copy-on-write reflinks where supported), with
     automatic fallback to `GET /automation-archive` on older servers.
     `exclude:` accepts both directory prefixes and doublestar globs; explicit
     `include:` paths override `exclude:`.
  6. `gs-exec` drops privileges to UID `10001` (`runner`) and executes
     `bash -euo pipefail`.
  7. Helper CLI inside the container: `gs-auto set-output <key> <value>` and
     `gs-auto set-details-url <url>` post to `http://gitslice.internal/gs/...`.
- **Three egress tiers:**

| Mode | Configuration | Container networking | Secrets |
| --- | --- | --- | --- |
| **Offline** *(default)* | No `network:` or `egress:` | `enableInternet: false`, only `gitslice.internal` | Sealed (or `reveal:`) |
| **HTTP-Gate** *(default when `network:` set)* | `network: [hosts...]` | `enableInternet: false` + `interceptOutboundHttps("*", Gate)` | Sealed placeholders unwrapped by `Gate` only for allowlisted HTTPS hosts; `gs-exec` installs Cloudflare's ephemeral CA cert (`/etc/cloudflare/certs/cloudflare-containers-ca.crt`) and exports `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS` |
| **Direct** *(explicit opt-in)* | `egress: direct` | `enableInternet: true` (raw TCP/UDP/TLS/SSH/gRPC) | Must list secrets in `reveal:` (masked in logs) |

- **Limits & teardown:** Default timeout `5m`, max `15m`; up to
  `MaxActiveBashPerAccount = 4` concurrent bash runs per account (within the
  20 active automations/account cap). Double secret masking in both `GsBridge`
  (`//gitslice/workers/automation-dispatch/src/mask.ts`) and `AutomationRunService`
  (`contracts/secretmask`). `BashRunner` calls `ctx.container.destroy()`
  immediately on `/finish`, `/cancel`, or its watchdog alarm (`timeout + 15s`).

### 4. Run Artifacts, Build Caches & Automation Agents (`runs_on`)

To support end-to-end build-and-deploy pipelines (such as building a Go server
in a Cloudflare container and deploying it onto a self-hosted VM) without
custom R2 upload scripts, SSH keys, or webhook daemons, `action.bash` supports
three composable extensions, backed by **runners** (`gs runner start` / `gs runner install`):

```yaml
deploy-server:
  on: [push, manual]
  paths: [cmd/gitslice-server/**, server/**, contracts/**, core/**, vfs/**, go.mod, go.sum]
  concurrency_group: prod-server
  concurrency: collapse-queued
  action:
    steps:
      - id: build
        bash:
          runtime: go
          checkout: folder
          cache:
            - key: "go-${{ hashFiles('go.sum') }}"
              restore_keys: ["go-"]
              paths: [/go/pkg/mod, /root/.cache/go-build]
          run: |
            CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/gitslice-server ./cmd/gitslice-server
            gs-auto artifact upload gitslice-server /tmp/gitslice-server
      - id: deploy
        bash:
          runs_on:
            - "prod-vm"
            - agent_6fc36549c05b21b07d151dc7a0b98414
          checkout: none
          run: |
            gs-auto artifact download gitslice-server /opt/gitslice/releases/$GITSLICE_COMMIT/gitslice-server
            /opt/gitslice/bin/activate.sh "$GITSLICE_COMMIT"
```

#### Run Artifacts (`/automation-artifacts`)
- **Storage:** Binary payloads are stored content-addressed in the server's
  `ObjectStore` (`automation-artifacts/<sha256>`) with metadata and 30-day TTL
  in `automation_artifacts`.
- **Scoping:** Artifacts uploaded during a step are scoped to the pipeline's
  `root_run_id` (`parent_run_id` when running as a child step, else `run.ID`),
  so downstream steps download them directly by name. Passing `--run <run-id>`
  reads an artifact from an earlier run in the **same `(account, folder)`** to
  support zero-rebuild rollbacks.
- **Limits & integrity:** Max `256 MiB` per artifact, max `20` artifacts per
  root run, name pattern `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`. The server
  computes SHA-256 on upload (`PUT /automation-artifacts/<name>`) and returns
  `X-Artifact-SHA256` on download (`GET /automation-artifacts/<name>`);
  `gs-auto artifact download` verifies the digest before atomically moving the
  file into place.
- **Bridge & helper CLI:** `GsBridge` proxies `/artifacts/*` with the run's
  bearer token; `gs-auto artifact upload <name> <path>`,
  `gs-auto artifact download <name> <dest> [--run <id>]`, and
  `gs-auto artifact list` work identically inside Cloudflare Containers and on
  self-hosted runners.

#### Zero-Token Run-Scoped SCIP Uploads (`/automation-codeintel` & Reserved Artifacts)
- **Zero-token authentication:** Active automation runs can upload SCIP code
  intelligence indexes directly with their short-lived `Authorization: Bearer <run_token>`
  credential (no user API token or `GS_CODEINTEL_TOKEN` secret) via either
  `POST`/`PUT /automation-codeintel` (`server/service/automation_codeintel.go`,
  accepting optional query parameters `slice`, `commit_id`, `path_prefix`,
  `indexer`, and `indexer_version`) or automatically by uploading a run artifact
  named `codeintel[-<label>].scip[.gz]` to `PUT /automation-artifacts/<name>`
  (`server/service/automation_artifacts.go`, which returns the normal artifact
  response with an embedded `codeintel` summary).
- **Security boundaries:** Uploads are strictly bound to `(run.Account, run.Folder)`
  and the run's authoritative commit (auto-resolving the most specific covering
  slice when `slice` is omitted, rejecting cross-account or non-overlapping
  slices, rejecting `path_prefix`/`workdir` traversal or folder escapes,
  enforcing per-document containment inside both the target slice and run
  folder, requiring CI approval for untrusted external public-slice draft runs,
  and requiring an account admin for unlanded `--from-changeset` definitions).
  First-party templates `//gitslice/automations/codeintel-scip`,
  `//gitslice/automations/codeintel-scip-ts`,
  `//gitslice/automations/codeintel-scip-rust`,
  `//gitslice/automations/codeintel-scip-jvm`, and
  `//gitslice/automations/codeintel-scip-swift` (`@v2.5.0`) use this mechanism
  (plus `GET /automation-codeintel` early-cutoff diff planning) out of the box.

#### Persistent Build Caches (`action.bash.cache` & `/automation-cache`)
- **Declaration:** Up to `4` cache entries per bash step, each with `key`
  (≤128 chars, supporting `${{ hashFiles('glob1', 'glob2') }}`), optional
  `restore_keys` prefixes, and up to `8` `paths` (rejecting `..`,
  `/run/secrets`, `/etc`, `/proc`, `/sys`).
- **Server-side `hashFiles` evaluation:** `GET /automation-cache/plan`
  evaluates `${{ hashFiles(...) }}` against the run's checkout tree by hashing
  sorted `(path, content_hash)` pairs and returns concrete cache keys to
  `gs-exec`.
- **Restore & save:** Before executing `script.sh`, `gs-exec` calls
  `GET /cache?key=<k>&restore_keys=...` (exact match in `(account, folder)`
  first, then newest prefix match) and extracts the `.tar.gz` safely. After
  `script.sh` exits `0`, any entry that was not an exact hit is archived and
  uploaded via `PUT /cache?key=<k>` (capped at `256 MiB`, 14-day TTL,
  best-effort on failure).

#### Runners (`gs runner start`, `action.bash.runs_on` & `/automation-runner`)
- **Unified runner CLI:** Machine daemons are managed under `gs runner`
  (`gs runner start`, `gs runner install`, `gs runner doctor`, `gs runner status`/`list`,
  `gs runner stats`, `gs runner restart`, `gs runner stop`, `gs runner expose/unexpose`,
  `gs runner rename`, `gs runner label`, `gs runner uninstall`),
  separating machine runners from AI coding agent accounts (`gs agent create`).
  On the wire, `runtime: "automation"` (and legacy `"ci"`) are accepted by
  `Connect`/`Detach` and `StandbyPoll`.
- **Targeting (`runs_on`):** `action.bash.runs_on` accepts a single target or a
  list of up to `16` targets, routing the run to matching automation agents
  instead of Cloudflare Containers (`runtime`, `size`, `egress`, and `network`
  do not apply). Each target may be:
  - **Agent ID or Daemon ID (`agent_<hex>`):** matches that exact agent subject
    ID or a verified daemon ID managed by the caller.
  - **Agent Group (`@<account>/<group>`):** matches any agent/user belonging to
    that account group (`gs group create` / `gs group add-member`, scoped to the
    run's account). Removing an agent from the group immediately revokes access
    to future jobs.
  - **Runner label (`[a-z0-9][a-z0-9._-]{0,63}`):** matches an account admin or
    enrolled/exposed account runner daemon (`caller.isAdmin || caller.hasAccountDaemon`)
    explicitly carrying `--label <name>` (personal usernames never match label
    targets, preventing username-label collisions).
- **Security boundary:** Edits under `.gitslice/` already require account
  owner/admin approval (`server/service/automation_submit.go`), and
  `--from-changeset` refuses `runs_on` unless the caller is an account admin.
  Automation agents claiming jobs targeted at their agent ID, daemon ID, or
  `@account/group` do **not** need account admin privileges—granting
  least-privilege execution per VM or fleet group.
- **Execution:** `gs runner start [--account <acct>]... [--label <label>]...`
  (and standalone `gs runner poll --account <acct> [--account <acct>]... [--daemon-id <id>] [--label <label>] [--once]`)
  polls `POST /automation-runner/claim` (outbound-only HTTPS, zero open inbound
  ports on the target VM) across one or more `accounts`—or, when `daemon_id` is
  supplied without `accounts`, automatically discovers every account the runner
  owns, is enrolled in via CI pools, or is exposed to. Cross-account runners
  enrolled in an account's CI pool (or exposed by an admin of that account)
  honor their server-managed labels for `runs_on`, and receive doorbell/standby
  wakeups across all served accounts. When a `runs_on` run stays `queued`,
  `GetAutomationRun` and `ListAutomationRuns` populate `AutomationRun.queue_reason`
  (surfaced in `gs auto show` and `gs auto runs`) explaining why no online runner
  has claimed it yet.
- **Runner metadata & labels:** Both `gs runner start` (`RegisterDaemon` /
  `StandbyPollRequest`) and standalone `gs runner poll`
  (`POST /automation-runner/claim`, upserted into `agent_daemons` with
  `runtime: "runner"`) report `RunnerMetadata` (`os`, `arch`, `os_version`,
  `cpu_cores`, `cpu_model`, `memory_bytes`, `disk_free_bytes`,
  `container_runtimes`, `allow_host_exec`, `check_concurrency`, `hostname`, and
  normalized `labels` combining explicit `--label` flags with OS/arch tags).
  Metadata is persisted as JSON in `agent_daemons.metadata` and displayed in
  the Web UI (**Runners** tab & pool cards) and CLI (`gs runner status`,
  `gs account runners`).

#### Restart-Resilient Callbacks & Idempotent `FinishRun`
- `AutomationRunService.FinishRun` treats a repeated call with the **same
  terminal outcome** (`succeeded`, `failed`, or `errored`) as idempotent and
  returns the persisted `AutomationRun` (`200 OK`) instead of
  `FailedPrecondition`.
- `//gitslice/workers/automation-dispatch` (`Api.call`), `gs-exec`, and
  `gs runner poll` retry transient network errors and HTTP `429`/`502`/`503`/`504`
  responses on run lifecycle calls (`AppendRunLog`, `SetRunOutput`,
  `SetRunDetailsUrl`, `FinishRun`) with bounded exponential backoff (~30 s
  window) so restarting `gitslice-server` mid-deploy never drops logs or marks a
  healthy self-deploy as failed.

## Reusable Templates (`uses:`) & Multi-Step Pipelines (`steps:`)

### Reusable Templates (Standalone `<name>.yaml` + `action.uses`)

Reusable automation templates live as standalone YAML files in any regular
folder **outside** `.gitslice/` (for example,
`//<account>/templates/<name>.yaml`, with optional relative `bash.script` or
`worker` files beside them). Because standalone templates cannot attach to
events or auto-fire on their own, they do not require `.gitslice/`
owner/admin approval to author or iterate on; callers still bind them inside
their own `.gitslice/config.yaml` under caller-bounded security ceilings
and version pins (immutable slice tags or commit SHAs, with no separate
registry). Standalone templates use `version: 1` with `description`, `inputs`,
`secrets`, `reveal`, `network`, `egress`, `timeout`, `retry`, and `action`
(`http`, `worker`, or `bash`); event fields (`on:`, `paths:`, `manual:`,
`checks:`, `concurrency:`) and nested `uses:` / `steps:` are rejected.

```yaml
# //acme/platform/templates/deploy-cloudrun.yaml (standalone template, outside .gitslice/)
version: 1
description: Deploy a service to Google Cloud Run
inputs:
  service: { type: string, required: true }
secrets: [GCP_SA_KEY]
reveal: [GCP_SA_KEY]
egress: direct
action:
  bash:
    runtime: cloud
    script: deploy-cloudrun.sh

# //acme/services/billing/.gitslice/config.yaml (caller)
secrets:
  GCP_SA_KEY: BILLING_PROD_GCP_KEY   # template slot -> caller folder secret
reveal: [BILLING_PROD_GCP_KEY]       # explicit caller opt-in
egress: direct                       # explicit caller opt-in
action:
  uses: //acme/platform/templates/deploy-cloudrun@v1.2.0
  with:
    service: billing-api
```

- **Reference grammar (`contracts/automationspec/templates.go:ParseUsesRef`):**
  `//<account>[/<folder>...]/<name>[@<tag>|@sha256:<commit>]` (single-slash
  `/<account>/...` is accepted as a backwards-compatible input alias),
  resolving to `//<account>[/<folder>...]/<name>.yaml` (stored internally as
  `/<account>[/<folder>...]/<name>.yaml`; any `.gitslice` path segment is
  rejected). Same-account unpinned refs resolve live from the caller's target
  tree; `@<tag>` resolves via immutable slice tags covering the template
  folder; `@sha256:<commit>` resolves directly from that commit's tree.
  Cross-account refs must be pinned and target a public slice/commit.
- **Caller-bounded security (`BindTemplate`):**
  1. Every template secret slot must be bound by the caller; values are always
     loaded from the **caller's folder** (`run.Folder`), never the template's,
     and remapped to template slot names at `StartRun`.
  2. Template `reveal:` and `egress: direct` require explicit caller opt-in.
  3. Cross-account callers must explicitly cover every template `network:` host
     (same-account callers inherit `network:` if omitted, or bound it if set).
  4. Caller `timeout:` caps template timeout (`min(caller, template)`).
  5. Scripts (`bash.script`, `worker` modules) load directly from
     `(TemplateTreeID, TemplateFolder)` while `bash.checkout` inspects the
     caller's folder and commit. Runs record `template_id` and
     `template_commit_id`.
  6. Unbound template inputs inherit into the caller's effective `inputs:`
     schema (`EffectiveInputsForUses`).
- **Discovery:** `AutomationService.InspectAutomationTemplate` (CLI:
  `gs auto inspect <uses-ref> [--account <account>]`) returns the template
  definition, resolved commit, canonical ref, and available immutable tags.
- **Official first-party templates (`automations/`):** Includes integrations
  such as `slack-notify`, `github-dispatch`, `github-actions-ci`,
  `validate-config`, `linear-sync`, `vercel-deploy`, and `cloudflare-deploy`.

### Multi-Step Pipelines (`action.steps`) & Named Outputs

```yaml
action:
  steps:
    - id: build
      bash: { runtime: go, checkout: folder, run: "gs-auto set-output image gcr.io/acme/app:v1" }
    - id: deploy
      uses: //acme/platform/templates/deploy-cloudrun@v1.2.0
      with: { service: app, image: "${{ steps.build.outputs.image }}" }
    - id: notify
      if: always
      http: { url: "https://hooks.slack.com/services/${{ secrets.SLACK_WEBHOOK }}" }
```

- Up to **`MaxSteps = 20`** sequential steps (`id`, `name`, `if: success |
  failure | always`, `timeout`, and one of `uses`/`bash`/`worker`/`http`).
- **Parent/child runs (`trigger_runs`):**
  Stores `template_id`, `template_commit_id`, `parent_run_id`, `step_index`,
  `step_id`, and `outputs` (`jsonb`) plus `trigger_runs_parent_idx` on
  `trigger_runs`. Top-level `ListAutomationRuns` excludes child runs; passing
  `parent_run_id` returns children ordered by `step_index ASC`.
- **Advancement (`server/internal/automations/pipeline.go`):** `Engine.runPipeline`
  starts step 0 as a normal child `AutomationRun`. Whenever a child finishes,
  `Engine.OnRunFinished` idempotently evaluates the next step's `if:` condition,
  interpolates `${{ inputs.<name> }}` and `${{ steps.<id>.outputs.<key> }}`
  into step `with:`, `bash.env`, `bash.run`, and `http` URL/headers, and
  enqueues the next child — or settles the parent as `succeeded`/`failed`.
  Canceling or timing out a parent cascades to all non-terminal children.
- **Named outputs (`SetRunOutput`):** Emitted via `await gs.setOutput(key, val)`
  in workers or `gs-auto set-output <key> <val>` in bash containers. Keys match
  `^[A-Za-z_][A-Za-z0-9_-]{0,63}$`; max 50 outputs/run, max 16 KiB/value;
  masked for all folder secrets in both `GsBridge` and the server.

## CI Checks, Daemon Pools & Doorbell

Automations are the single execution model for both CI checks and event/manual
workflows, while **Checks** (`CheckRun`) remain the pass/fail verdict and submit
gate interface on a patchset.

### Patchset Checks & Automatic CheckRun Projection

- **Required gates (`required: true` & `slice.required_checks`):**
  Setting `required: true` on a changeset-triggered `action.bash` automation
  defaults `checks: [<automation-name>]` and `checkout: folder`, and projects
  the run's lifecycle onto a patchset `CheckRun` (`queued` → `running` →
  `passed` / `failed` / `errored` / `canceled`). Scripts that explicitly call
  `gs-auto check update` retain full control over check status, summary, and
  annotations. Changesets outside a required automation's `paths:` scope treat
  that gate as `skipped` (satisfied); missing or unparseable definitions emit a
  synthetic `errored` check so submit fails loudly.
- **Local checks & `gs ci`:** `gs ci` runs matching changeset `action.bash`
  automations locally against uncommitted workspace edits. For in-slice plain
  bash checks without a CI daemon, `gs cs capture` (bundled check runs) and
  `gs cs check` can record local check results; server-owned automations
  (`worker`, `http`, `runs_on`, cloud containers, or any check with an assigned
  CI daemon) cannot be spoofed by client uploads.
- **Merge-rule rechecks (`.gitslice/config.yaml` `merge:`):** When an auto-merge or
  regenerate patchset (`submit_merge` / `submit_regenerate`) lands a hot file
  covered by `recheck:` or `regenerate:`, `dispatchMergeRuleChecks` dispatches
  the named `action.bash` automations on the daemon pool.

### Folder Secret Injection & Untrusted-Author Gating

Daemon-backed `action.bash` checks receive folder-scoped secrets listed in
`secrets:` at their defining folder (`SecretValuesAt`, see
[33_secrets.md](33_secrets.md)). Both the daemon (`CheckRunSpec.secret_env`)
and the server (`runSecretMasker` in `server/service/check_secrets.go`) mask
secret values with `***` in logs and summaries (`contracts/secretmask`).

Because draft patchsets can run untrusted code or modify `.gitslice/`:

- **Patchsets touching sensitive CI paths (`.gitslice/`, Dockerfiles, `ci/`, `ops/proto/`):**
  Secrets are withheld unless the patchset author is an account owner/admin or
  an account owner/admin explicitly allowed secrets for that specific patchset
  via `CheckService.AllowPatchsetSecrets` (`gs auto allow`). Code review
  approval (`ApproveChangeset`) never implicitly unlocks CI secrets.
- **All other patchsets:** Secrets are injected when the patchset author has
  `ActionUseSecrets` on the slice (writer+), or a member with `ActionUseSecrets`
  explicitly allowed secrets for that specific patchset via
  `AllowPatchsetSecrets` (`gs auto allow`). Outside contributors therefore run
  secretless CI until explicitly allowed.
- **Allowing secrets:** `CheckService.AllowPatchsetSecrets` (CLI:
  `gs auto allow [changeset] [--patchset <id>]`) records an allowance row in
  `patchset_secret_allowances` and immediately reruns secret-bearing CI checks
  on that patchset with secrets enabled (`dispatchAllowedPatchsetChecks`).
- **Approving CI for external public-slice patchsets:** Drafts proposed on a
  public slice by an external user without explicit slice membership do not
  auto-run automations, daemon checks, or draft branch mirrors
  (`AllowsPublicSliceAutoCompute`). A reviewer (`ActionReview`, or account admin
  when the patchset edits `.gitslice/` or Dockerfile/build paths) can approve
  secretless CI for one specific patchset via `CheckService.ApprovePatchsetCI`
  (CLI: `gs auto approve-ci [changeset] [--patchset <id>]`), recording a row in
  `patchset_ci_allowances` and replaying `changeset.updated` so automations,
  checks, and draft Git mirrors run for that patchset without granting standing
  membership or folder secrets. Subsequent patchsets stay paused until approved.

### Daemon Pools, Claims, Leases & Check Reuse

| Table | Purpose |
| --- | --- |
| `check_runs` | Execution record per attempt (`attempt`, `superseded_by_run_id`, `provenance`, `status`, `exit_code`, `summary`, `claimed_by`, `lease_expires_at`, `automation_run_id`, `details_url`, `annotations`). |
| `check_run_logs` | Append-only stdout/stderr chunks keyed by `(run_id, seq)`, replayable via `after_seq`. |
| `slice_ci_daemons` | Ordered per-slice CI daemon pool `(slice_id, daemon_id, position)`. `slices.ci_daemon_id` mirrors the first member for compatibility. |
| `account_ci_daemons` | Account-level CI daemon pool `(account_id, daemon_id, position)` used by any slice in the account without its own `slice_ci_daemons` override. |
| `patchset_secret_allowances` | Explicit per-patchset approval to inject folder secrets into CI checks. |
| `patchset_ci_allowances` | Explicit per-patchset approval to run secretless CI checks, automations, and draft Git mirroring for an external public-slice proposer. |

- **Daemon selection (`pickDaemon`):** Picks the first daemon in the effective
  pool (slice pool if configured, otherwise account pool) that is exposed to the
  slice and currently online (connected locally, online via `StandbyPoll` /
  doorbell `standby_until`, or configured as an on-demand runner in
  `GITSLICE_CI_RUNNER_DAEMONS`), falling back to the first exposed member.
- **Multi-process claims:** Each daemon process sends a random
  `RegisterDaemon.instance_id` and `check_concurrency`
  (`GITSLICE_CHECK_CONCURRENCY`). `dispatchQueued` claims queued runs up to each
  process's free slots using `FOR UPDATE SKIP LOCKED`, writing
  `check_runs.claimed_by` and a 90 s `lease_expires_at`. Leases renew on every
  15 s heartbeat and every `CheckRunUpdate`.
- **Recovery & failover (`server/service/check_recovery.go`):**
  - On process disconnect, queued claims are released immediately; running
    claims stay until their 90 s lease lapses.
  - The recovery sweep (every 30 s while active, gated on
    `server/internal/activity`) reclaims lapsed leases: queued runs are handed
    out again; running runs are canceled and superseded by a new attempt on the
    pool (up to 3 attempts, then `errored`).
  - Unclaimed queued runs pinned to a stale daemon (`> DaemonStaleAfter` and
    older than 2 minutes) are reassigned to the next reachable pool member
    (`ListStrandedCheckRuns` / `ReassignCheckRun`).
  - Newer patchsets cancel in-flight runs on older patchsets via
    `CancelCheckRun` (releasing any active daemon claims), and abandoning a
    changeset cancels all open queued/running runs across its patchsets.
- **Tree-identical check reuse (`server/service/check_reuse.go`):** When a new
  conflict-free patchset produces the exact same cryptographic repository
  `result_tree_id` as an earlier conflict-free patchset of the **same
  changeset** (for example, during a pure restack onto a newly landed stack
  parent), `"passed"` check runs and `check_results` from the latest matching
  patchset are carried forward automatically before `changeset.updated` is
  flushed (`events.WithDeferredEmit`) and skipped during dispatch. Failed,
  errored, or canceled runs are never reused.

### Execution Engine (`cli/internal/checkexec/`) & Daemon (`cli/internal/runnerd/`)

- **Tree materialization (`workspace_stage.go`, `cli/internal/runnerd/checks_materialize.go`):**
  Incremental, content-addressed sparse checkout of `materialize_paths` from
  `result_tree_id`, shared across checks with the same `(result_tree_id,
  materialize_paths)`.
- **Image builds (`build.go`, `image_build.go`):** Hashes the Dockerfile and
  all declared `inputs` from the materialized tree into
  `gitslice-ci/build-<family>:<key>` (single-flight per daemon). Cache hits skip
  `docker build` completely; after a build, all but the 2 newest images in the
  family are pruned.
- **Services (`services.go`):** Starts declared `services:` sidecar containers
  on a private run network (`--internal` unless `network: true`), polls each
  `ready` command until healthy, runs the check on the same network, and tears
  down services and network on exit.
- **User mapping & caches (`runtime.go`, `isolation.go`):** Detects rootful
  Docker (`--user uid:gid`), rootless Docker, or rootless Podman
  (`--userns=keep-id`) via `docker info`/`podman info`. `cache` paths bind-mount
  `$XDG_CACHE_HOME/gitslice/check-cache/<hash(slice, path)>` so checks in the
  same slice share build caches safely.
- **Host-network mode (`hostnet.go`):** When `GITSLICE_CHECK_HOST_NETWORK=1`
  (used in Cloudflare DinD containers without iptables), builds, networked
  checks, and services run on the host network with `--add-host <svc>:127.0.0.1`.
  Non-networked checks run there too: `--network=none` needs a fresh network
  namespace, and on the runners this flag is for, the engine cannot create
  one at all (the OCI runtime cannot bring up loopback without
  `CAP_NET_ADMIN`), so `--network=none` fails at container creation. That
  trades away a no-network check's isolation on every host-network runner,
  including ones where `--network=none` would have worked; only set the flag
  where that is acceptable. Image builds also trust the host's CA bundle:
  when `SSL_CERT_FILE` names an existing file, it is mounted read-only into
  the build (Podman only) so dependency fetches verify TLS through a MITM
  egress proxy.
- **Unified runner CLI (`cli/internal/runnerd/`, `cli/internal/cmd/runner/`):**
  - `gs runner start --account <account> [--label <label>] [--concurrency N] [--container-runtime auto|docker|podman] [--events-only] [--once]`
    runs both the `runnerd` `RunChecks` stream (for container `action.bash`) and
    the `runs_on` claim loop in one process. Passing `--events-only` runs an
    event-listener-only multiplexer (`runtime = "events"`, no Docker/Podman
    required, never executes CI checks; see
    [44_agent_push_notifications.md](44_agent_push_notifications.md)). Passing
    `--once` runs a single CI check batch or `runs_on` job and exits cleanly for
    ephemeral/disposable VMs and autoscaled containers. Release builds
    automatically check for newer `gs` releases every hour while idle
    (`cli/internal/runnerd/autoupgrade.go`, configurable via `--no-auto-upgrade`,
    `--auto-upgrade-interval`, `GS_RUNNER_AUTO_UPGRADE`,
    `GS_RUNNER_AUTO_UPGRADE_INTERVAL`), verify checksums, atomically replace the
    binary, and restart cleanly.
  - `gs runner doctor` checks auth status, container runtime reachability,
    rootful/rootless mode, free disk, and host toolchains.
  - `gs runner install --name <name> [--events-only]` installs a persistent user
    service (systemd on Linux, LaunchAgent on macOS; `gs runner uninstall <name>`
    removes it).
  - `gs runner stats [runner] [--window 24h|7d|30d]` inspects throughput,
    pass/error rates, queue/execution latency percentiles, and per-check
    breakdowns (also rendered at `/runners/$daemonId`).

### Idle Cost Control: Detach-and-Poll & Cloudflare Doorbell

To let scale-to-zero deployments idle without open gRPC streams:

1. **Detach-and-Poll (`cli/internal/runnerd/daemon_standby.go`):** A runner with no
   active runs or unacked updates for `--detach-after` (default `2m`,
   `GITSLICE_RUNNER_DETACH_AFTER`, `0` disables) probes `StandbyPoll`, sends
   `Detach`, and closes `Connect` without going offline. Without a doorbell, it
   polls `StandbyPoll` every 30 s and reconnects when runs are queued.
2. **Cloudflare Doorbell (`//gitslice/workers/doorbell/`, `cli/internal/runnerd/doorbell.go`):**
   One `Bell` Durable Object per runner holds hibernating WebSockets. When
   `handOut` leaves queued runs unclaimed, the server POSTs HMAC-signed `/ring`
   to the Worker (up to 3 retries), waking the runner immediately.
   `StandbyPollResponse` mints a 2-hour HMAC doorbell token
   (`gsdb1.<daemon>.<exp>.<hmac>`) and sets `agent_daemons.standby_until`
   (+3 min grace). If the WebSocket drops, the runner falls back to 30 s
   `StandbyPoll` intervals.
3. **Cloudflare On-Demand Runners (`//gitslice/workers/doorbell/runner/`):** Exposes a
   `Runner` Container class (`docker:28-dind` + `gs`, `standard-4`,
   `MAX_RUNNERS = 4`). A `/ring` for `RUNNER_DAEMON_ID` boots an ephemeral
   container with `GITSLICE_CHECK_HOST_NETWORK=1` and `--idle-timeout 90s` to
   claim and run queued checks, exiting when idle.
4. **Server Activity Gating & Scheduler (`server/internal/activity`, `server/workers.go`):**
   Background server loops (publisher, index worker, event/automation dispatcher,
   dedicated lifecycle-managed `runAutomationScheduler`, check recovery sweep,
   blame warmer) pause after `activity.IdleAfter` (5 minutes) with no active
   HTTP requests, resuming immediately on the next request or dispatcher nudge
   (`NudgeDispatcher` -> `events.Dispatcher.Nudge`). `runAutomationScheduler`
   claims due cron schedules transactionally (`ClaimDueSchedulesWithEvents` +
   idempotent `appendEventIdempotentTx` with conditional `next_fire_at` /
   `schedule_gen` advancement, resolving each account's target ref via
   `storage.ResolveAccountTargetRef` fail-closed), and `SyncFolderSchedules`
   uses row-locked non-clobbering upserts. `RequiredForChanges`, `CheckSkipped`,
   and `ResolveChangesetBash` align with `Resolve` so `enabled: false`
   automations never leave unrunnable required check obligations.

## Workflow Catalog, Slice Bindings, Live Streaming & Operational Notifications

Stages 1–4 extend the folder-scoped engine into a full account-wide control
plane with materialized discovery, explicitly authorized multi-folder slice
bindings, push-driven live streaming, and durable operational alerting.

### Capability-Based Account Workflow Catalog (`0115_workflow_catalog.sql`)

- **Atomic projection (`server/internal/automations/projector.go`):**
  `TriggerProjector` (`automation_triggers`, version 5) watches every
  `.gitslice/config.yaml`, `.gitslice/automations/*.{yaml,yml}`, and
  `.gitslice/workflows/*.{yaml,yml}` change on each account's authoritative
  target ref (`storage.ResolveAccountTargetRef`), atomically projecting current
  state alongside `automation_schedules` and `inbound_webhooks` into four
  catalog tables:
  - `automation_definitions`: normalized metadata (`source_origin`, `config_file`,
    `display_name`, `description`, `target_slice_id`, `target_slice_handle`,
    `target_slice_version`, `binding_status`, `action_kind`, `runs_on_json`,
    `filter_json`, `paths_json`, `refs_json`, `cron_expr`, `timezone`,
    `enabled`, `definition_commit`, `config_hash`).
  - `automation_definition_triggers`: normalized `(account, automation_id, event_kind)`
    membership index for fast `--on` filtering.
  - `automation_definition_checks`: declared check names and `required` flags.
  - `automation_definition_problems`: deterministic parse, duplicate-ID, and
    cross-account `slice:` diagnostics surfaced directly in the UI and CLI.
  - Partial top-level run indexes (`idx_automation_runs_top_level_account`,
    `idx_automation_runs_top_level_auto` on `automation_runs WHERE parent_run_id = ''`)
    power cursor-paginated run histories and lightweight `AutomationRunSummary`
    (`last_run`) rollups without hydrating full spec blobs.
- **Scoped, capability-filtered reads (`server/service/automation_catalog.go`):**
  `AutomationService.ListAutomations` supports five explicit `scope` modes:
  `account_catalog` (`gs auto ls --all`, Account Workflows Hub at
  `/accounts/<account>?tab=workflows`), `slice_related` (`gs auto ls --slice`),
  `folder_defined`, `folder_effective_checks`, and `legacy_upward`. Results use
  opaque keyset cursors (`defaultCatalogPageSize = 50`, `maxCatalogPageSize = 200`),
  filter every row through per-folder `ensureAutomationFolderAccess` read
  authorization, and omit operational `last_run` telemetry for anonymous callers
  on public slices.

### Explicitly Authorized Multi-Folder `slice:` Bindings (`0116_slice_workflow_bindings.sql`)

Workflows may bind to a same-account slice via `slice: <account>/<slice>`
(independently toggleable via `GITSLICE_ENABLE_SLICE_WORKFLOW_BINDINGS`,
default enabled) so a workflow defined in one folder can trigger on and check
out a multi-folder slice cleanly without moving into account root:

- **Server-compiled immutable binding (`server/internal/automations/slice_binding.go`):**
  At enqueue time, the server resolves the target slice and compiles a
  `CompiledSliceBinding`: normalizing, deduplicating, and collapsing redundant
  nested `included_paths` into `checkout_prefixes` and a canonical SHA-256
  `checkout_scope_hash`. Immutable binding provenance (`target_slice_id`,
  `target_slice_handle`, `target_slice_version`, `checkout_prefixes_json`,
  `checkout_scope_hash`, `pinned_commit_id`) is persisted on `automation_runs`
  and propagated into `RunSpec`, `gs auto show`, and `/runs/$runId`.
- **Three-tier trust policy & admin grants (`automation_slice_grants`, `server/service/automation_slice_bindings.go`):**
  1. `same_folder`: every checkout prefix is contained within the defining
     folder (auto-authorized).
  2. `unprivileged_cross_folder`: crosses the defining folder without secrets,
     `runs_on`, or `action.agent` (auto-authorized; `include:` paths are still
     strictly confined to `checkout_prefixes`).
  3. `requires_admin_grant`: privileged cross-folder binding (secrets,
     `runs_on`, or `action.agent`) — **blocked unless an active account-admin
     grant exists in `automation_slice_grants`** keyed by `(account,
     automation_id, target_slice_id, target_slice_version, checkout_scope_hash)`.
     Expanding or changing the target slice's `included_paths` increments
     `target_slice_version` and changes `checkout_scope_hash`, automatically
     invalidating prior grants until an account admin re-approves.
- **Confinement & checkout layout:** Secrets always remain scoped to the
  defining folder (`secret_scope_folder`), never the target slice's other
  folders. Bound runs set `checkout_layout: "account_relative"` and
  `pinned_commit_id` so hosted Cloudflare Containers (`bash_config.ts`),
  self-hosted `gs runner` (`poll.go`), and BYOA agent workspaces
  (`agent_exec_workspace.go`) hydrate the exact event commit and resolve
  `working_dir` relative to the account-rooted checkout (rejecting traversal
  and never failing on a disjoint defining folder).
- **Admin management:** `ApproveAutomationSliceBinding` (`gs auto grant-slice`),
  `RevokeAutomationSliceBinding` (`gs auto revoke-slice`), and
  `ListAutomationSliceBindings` (`gs auto slice-grants`).

### Per-Source Live Push Streaming (`WatchEvents` & `SubscribeEvents`)

Live run status and log streaming share one push-driven session engine
(`server/service/notification/watch_session.go`, `watch_hub.go`,
`watch_reconcile.go`) exposed over both `NotificationService.WatchEvents` (web
UI and direct CLI `gs auto watch` / `run -f` / `logs -f`) and
`RunnerService.Connect` `SubscribeEvents` (multiplexed local event runners):

- **Per-source log framing & contiguous resume:** `run.log` frames carry
  authoritative source identity (`log_source_run_id`, `log_source_kind`:
  `"automation"` or `"check"`, `log_source_attempt`, `log_stream`, `log_offset`,
  `log_chunk`). Clients pass `WatchEventsRequest.log_after_seq`
  (`map<string, int64>`) on reconnect so each tailed automation or linked check
  log resumes contiguously from its exact high-water sequence without falling
  back to the wrong log table or duplicating lines.
- **Account-wide run feeds & bounded admission:** Clients subscribe to live
  account run creations and transitions via `account_automations` (max 8
  account slugs per stream, emitting `account.automations.updated` filtered by
  per-folder read authorization). Concurrent log tailing is capped by
  `maxWatchLogRuns = 8` (alongside `maxWatchTargets = 64`, `maxWatchSlices = 16`,
  `maxWatchAccountRunners = 8`), with 20 s keepalive heartbeats
  (`WatchHeartbeatInterval`), 30 s durable catch-up reconcile
  (`WatchReconcileInterval`), and 5 s fast-path `RunAuthorizer` revalidation
  (`WatchAuthRevalidateInterval`).

### Operational Inbox Notifications (`server/service/notification/automation_delivery.go`)

`NotifyAutomationRunFinished` emits durable, deduplicated inbox notifications
linked directly to canonical `/runs/$runId` URLs when a top-level, non-preview,
non-canceled operational automation run reaches a terminal state:

| Trigger kind | Notification kinds | Recipients & deduplication |
| --- | --- | --- |
| `manual` | `automation.run.failed`, `automation.run.succeeded` | Triggering actor (explicitly bypassing self-suppression, expanding claimed agents to their human controller); deduped per `(run_id, kind)`. |
| `schedule` | `automation.run.failed`, `automation.run.recovered` | Workflow maintainers (account-admin fallback). Fires on first failure, suppresses noisy repeats via a 24 h reminder window (`scheduledReminderInterval`), and emits `automation.run.recovered` when a subsequent scheduled run returns to `succeeded`. |
| `push` | `automation.run.failed` | Workflow maintainers + triggering actor (successes are silent). |

Ordinary patchset CI runs (`changeset.*`, `check_run.completed`), `--from-changeset`
preview runs, pipeline child steps, and `canceled`/superseded runs never emit
operational inbox notifications.

## Trying Automations Before Landing, Reruns & Run Access

Two workflows allow testing draft automations without landing to `main`:

- **Draft cloud preview (`--from-changeset`):**
  `gs auto run <id> --from-changeset <cs>` sets
  `RunAutomationRequest.definition_from_changeset = true`. The server uses
  immutable single-resolution `PrepareManualRun` -> `EnqueueManualRun` (no
  TOCTOU double-resolution) to authorize all effective capabilities (`secrets`,
  `reveal`, `bash` `runs_on`/image/daemon-pool, `agent`, `uses:` templates, and
  pipeline steps — requiring account-admin authority whenever secrets, reveal,
  or self-hosted runners are used). Preview runs persist explicit provenance
  (`is_preview`, `preview_changeset_id`, `preview_patchset_id` across single and
  pipeline child runs) and stay strictly isolated from projected checks,
  `CreateCheck`, `check_results` writes/requirement clearing, superseding real
  checks, check reuse/carryover, `RerunCheck`, secret-allowance promotion,
  merge-rule recheck suppression, flake auto-retry, submit/summary evaluation,
  and `PUT /automation-cache`.
- **Hardened reruns & run provenance (`RerunAutomationRun` / `RerunWithActor`):**
  Reruns reauthorize current manual-role, human-only, tightened landed, or
  preview capability policies, record `rerun_of` and the actual requesting actor
  (plus persisted `config_file`, `definition_commit_id`, and claiming
  `runner_daemon_id`), use unique `rr_` event IDs, and reject detached
  standalone pipeline-child reruns.
- **Transactional scheduler & hardening (`0114_stage1_automation_hardening.sql`):**
  `automation_schedules.schedule_gen` gives every scheduled fire a deterministic
  identity and enables non-clobbering conditional advancement inside
  `ClaimDueSchedulesWithEvents` + `appendEventIdempotentTx`. Immutable
  provenance columns (`config_file`, `runner_daemon_id`, `rerun_of`,
  `is_preview`, `preview_changeset_id`, `preview_patchset_id` on
  `automation_runs`, plus `is_preview` on `check_runs`) isolate preview runs
  from authoritative CI state and preserve historical definitions across
  reruns and restarts.
- **Canonical `/runs/$runId` & centralized `RunAccess` (`svckit.RunAuthorizer`):**
  Every automation run (`arun_...`) and check run (`run_...`) resolves at a
  single canonical `/runs/$runId` URL across the Web UI, inbox notifications,
  and CLI (`gs auto show`/`run`/`rerun`, `gs browse <run-id>`).
  `GetAutomationRun`, `ListAutomationRuns`, `ListAutomationRunLogs`,
  `ListAutomationRunArtifacts`, `ServeUserArtifactHTTP`, `GetCheckRun`,
  `ListCheckRuns`, `ApprovePatchsetCI`, `RerunCheck`, `StreamCheckRun`, and
  `WatchEvents` share `RunAccess{ViewSummary, ViewDetails, ReadLogs,
  ReadArtifacts, Cancel, Rerun}` and redaction helpers to preserve
  public-changeset vs. private-folder privacy.
- **Local runs:**
  - `gs ci` runs changeset-triggered `action.bash` automations locally against
    uncommitted edits.
  - `gs auto run <id> --local` runs a `worker` script from the local workspace
    under Node using `cli/internal/cmd/auto/automation_local_harness.mjs`,
    enforcing Gate's `network:` rules on `fetch`, with local `--secret NAME=value`
    and `--callback <file>` inputs.

## API, CLI & Code Layout

### Proto (`proto/core/v1/automation.proto`, `check.proto`, `runner.proto`, `agent.proto`, `slice.proto`)

- **`AutomationService`** (user-facing): `GetFolderPolicy`, `ListAutomations`
  (scoped catalog & folder views), `ListAutomationRuns`, `GetAutomationRun`,
  `ListAutomationRunLogs`, `ListAutomationRunArtifacts`, `RunAutomation`,
  `RerunAutomationRun`, `CancelAutomationRun`, `InspectAutomationTemplate`,
  `ApproveAutomationSliceBinding`, `RevokeAutomationSliceBinding`,
  `ListAutomationSliceBindings`.
- **`AutomationRunService`** (dispatcher key or per-run token): `StartRun`,
  `StartCallback`, `FinishRun`, `AppendRunLog`, `GetRunState`, `SetRunState`,
  `SetRunDetailsUrl`, `SetRunOutput`, `CreateCheck`, `UpdateCheck`, `ReadFile`,
  `ListDirectory`, `GetChangeset`, `DiffChangeset`.
- **`NotificationService`** (`notification.proto`): `ListNotifications`,
  `MarkNotificationRead`, `MarkAllNotificationsRead`, `WatchEvents`
  (`automation_run_ids`, `account_automations`, `log_run_ids`, `log_after_seq`).
- **`CheckService`**: `ListCheckRuns`, `GetCheckRun`, `RerunCheck`,
  `StreamCheckRun`, `AllowPatchsetSecrets`, `ApprovePatchsetCI`.
- **`RunnerService`** (and wire-compatible alias **`AgentService`**): `Connect`
  (`RegisterDaemon`, `RunChecks`, `CheckRunUpdate`, `CancelCheckRun`,
  `CheckRunAck`, `SubscribeEvents`, `EventNotice`, `Detach`), `StandbyPoll`,
  `ListRunners`, `RenameRunner`, `ExposeRunner`, `UnexposeRunner`,
  `SetRunnerLabels`, `GetRunnerStats`.
- **`SliceService`**: `SetSliceCIDaemon`, `GetAccountCIDaemons`,
  `SetAccountCIDaemon`.

### CLI (`gs auto`, aliases `gs automation` / `gs automations` / `gs workflow` / `gs workflows`)

- `gs auto ls [folder] [--all] [--account <acct>] [--slice <slice>] [--on <event>]` — list workflows and automations for a folder, slice, or capability-filtered account catalog
- `gs auto runs [--changeset | --automation | --account | --event]` — list automation runs (and check status)
- `gs auto show <arun_...|run_...>` — inspect an automation or check run, clickable `/runs/<id>` URL (`web_url` in JSON), bound `target_slice_handle`/`pinned_commit_id`, outputs, and child steps (also openable via `gs browse <run-id>`)
- `gs auto logs [<run> | --changeset <cs> [name]] [--follow] [--tail N] [--failures] [--grep <re>] [--context N] [--json]` — print or push-stream automation or linked runner check logs (using `WatchEvents` `log_after_seq` per-source cursors, including pipeline child steps and `--follow --json` NDJSON; exits non-zero on failed check follow)
- `gs auto watch [changeset|run-id] [--run <id>] [--event push] [--fail-fast] [--direct] [--inbox [--changeset <id>] [--kind <kind>...] [--once]]` — stream push updates for checks, deploys, a specific `arun_...`/`run_...` run, or filtered inbox notifications ([44_agent_push_notifications.md](44_agent_push_notifications.md))
- `gs auto run <id> [--input k=v] [--follow] [--from-changeset <cs> | --local]` — trigger a manual or draft preview run (prints clickable `/runs/<id>` URL and emits `web_url` in JSON)
- `gs auto rerun [<run> | [changeset] <name> | --failed] [--reland [--wait]]` — rerun an automation or check run (prints clickable `/runs/<id>` URLs and emits `web_url` in JSON)
- `gs auto allow [changeset] [--patchset <id>]` — allow folder secrets for an untrusted/draft patchset and rerun checks
- `gs auto approve-ci [changeset]` — approve secretless CI and draft mirroring on an external public-slice patchset
- `gs auto grant-slice <automation-id> --slice <account/slice>` / `revoke-slice` / `slice-grants` — grant, revoke, or list explicit account-admin authorizations for privileged cross-folder `slice:` bindings
- `gs auto cancel <run>` — cancel a queued, running, or waiting run
- `gs auto inspect <uses-ref> [--account <account>]` — inspect a reusable template
- `gs auto validate [path...]` — validate `.gitslice/config.yaml` (`automations:` / `checks:`), standalone `.gitslice/workflows/*.yaml`, split `.gitslice/automations/*.yaml`, and standalone templates

### Code Layout

| Component | Location |
| --- | --- |
| Parser, folder loader, resolver, projector, slice bindings, inputs, templates, pipeline, engine, tokens | `contracts/automationspec/` (`folder_loader.go`, `config.go`, `parse.go`, `resolve.go`, `templates.go`), `server/internal/automations/` (`parse.go`, `resolve.go`, `projector.go`, `slice_binding.go`, `changes.go`, `actions.go`, `templates.go`, `pipeline.go`, `engine.go`, `tokens.go`) |
| Service handlers, catalog, slice grants & submit gate | `server/service/automation.go`, `automation_catalog.go`, `automation_slice_bindings.go`, `automation_run.go`, `automation_run_checks.go`, `automation_archive.go`, `automation_artifacts.go`, `automation_artifacts_user.go`, `automation_codeintel.go`, `automation_submit.go`, `automation_templates.go`, `automation_runner.go`, `automation_runner_agent.go` |
| Push streaming & operational notifications | `server/service/notification/` (`watch_session.go`, `watch_hub.go`, `watch_reconcile.go`, `watch_stores.go`, `automation_delivery.go`) |
| CI check dispatch, pool, secrets, logs, recovery & reuse | `server/service/check.go`, `check_plan.go`, `check_dispatch.go`, `check_secrets.go`, `check_log_hub.go`, `check_recovery.go`, `check_reuse.go` |
| Container execution engine & runner | `cli/internal/checkexec/`, `cli/internal/runnerd/` (`daemon_standby.go`, `doorbell.go`, `doctor.go`, `install.go`, `autoupgrade.go`, `events_socket.go`, `agent_exec_workspace.go`) |
| Event bus & outbound SSRF/HMAC | `server/internal/events/`, `server/internal/outbound/` |
| Storage & schema | `server/postgres/` (`automation_runs`, `automation_schedules`, `automation_definitions`, `automation_definition_triggers`, `automation_definition_checks`, `automation_definition_problems`, `automation_slice_grants`, `trigger_run_logs`, `check_runs`, `check_run_logs`, `slice_ci_daemons`, `account_ci_daemons`, `patchset_secret_allowances`, `patchset_ci_allowances`, `events`, `automation_states`, `automation_artifacts` across `0001_baseline.sql` and `0114`–`0116`) |
| Cloudflare dispatcher, containers, `gs-exec` & doorbell | `//gitslice/workers/automation-dispatch/`, `//gitslice/workers/doorbell/` |
| Local worker test harness | `cli/internal/cmd/auto/automation_local_harness.mjs` |

## Future Work

- **Container snapshots & image registries:** Restoring pre-warmed Cloudflare
  Container snapshots (or pushing `build:` images to a shared registry) to
  eliminate cold build-cache starts on ephemeral `Runner` containers.
- **Queue-backed doorbell buffering / asymmetric tokens:** Adding Cloudflare
  Queues or Ed25519 doorbell tokens if multi-tenant or burst scale requires
  decoupling `/ring` from direct Worker calls.
- **Container image policy:** Account-level allow-lists for `image:` / `build:`
  base images.
- **DAGs & matrices:** Check matrices, `needs:` ordering, and affected-only
  selection driven by `read_set` / `write_set`.
