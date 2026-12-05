export const actionTypeRows: Array<[string, string, string]> = [
  [
    "check",
    "Account CI runner pool",
    "Dispatch checks defined in .gitslice/checks.yaml on custom triggers or schedules."
  ],
  [
    "bash",
    "Cloudflare Container (or self-hosted runs_on)",
    "Shell scripts, builds, deploys, and ops runbooks with sealed HTTP-Gate or direct egress."
  ],
  [
    "worker",
    "Cloudflare Dynamic Worker (JS ES module)",
    "Fast event glue, custom check annotations, and async callbacks without containers."
  ],
  [
    "http",
    "Signed outbound webhook",
    "Trigger external services (with optional wait_for_callback: true to track completion)."
  ],
  [
    "uses",
    "Standalone reusable template",
    "Call a versioned YAML template (such as gitslice/automations/*) with typed inputs."
  ],
  [
    "steps",
    "Sequential pipeline (up to 20 steps)",
    "Chain build, deploy, and notify actions passing outputs via ${{ steps.<id>.outputs.<key> }}."
  ]
];

export const fieldRows: Array<[string, string]> = [
  [
    "description",
    "Short summary shown in the folder policy drawer, Run modal, and CLI."
  ],
  [
    "on",
    "Events that start the automation: push, tag.created, changeset.created, changeset.updated, changeset.approved, changeset.submitted, changeset.abandoned, changeset.mirrored, check_run.completed, or manual."
  ],
  [
    "paths",
    'Globs relative to the folder, "/" for the account root, "!" to exclude. Default: any change under the folder.'
  ],
  [
    "changes",
    "Filter by change kind: added, modified, deleted, moved. Default: any."
  ],
  ["refs", "Target refs such as main. Default: any."],
  [
    "required",
    "Set required: true to gate gs submit directly from automations.yaml. For action.bash automations, omitting checks automatically projects a check named after the automation (queued -> running -> passed/failed)."
  ],
  [
    "defaults / services",
    "Top-level file keys sharing runs_on, image, build, setup, services, cache, env, timeout, and required across automations, plus sidecar containers (such as Postgres or Redis) for self-hosted containerized action.bash runs."
  ],
  [
    "inputs",
    "Typed manual inputs (type: string | choice | boolean | number, description, required, default, options, pattern). Passed as event.inputs (worker) or INPUT_<NAME> env vars (bash)."
  ],
  [
    "manual",
    "Manual invocation policy: roles ([admin, writer] or [admin]), require_human (true blocks agent accounts), confirm (prompt shown before running)."
  ],
  [
    "secrets",
    "Folder secrets the automation may use (list [FOO] or slot mapping { TEMPLATE_SLOT: CALLER_SECRET } for action.uses). Sealed as opaque placeholders by default in worker and http-gate bash runs."
  ],
  [
    "reveal",
    "Subset of secrets exposed in plaintext (via gs.revealSecret(name) in workers, or $NAME and $GITSLICE_SECRETS_DIR/<NAME> in bash). Required for secrets used under egress: direct."
  ],
  [
    "network",
    "Allowlist of public HTTPS hosts (such as api.github.com or *.cloudflare.com) permitted through Gate for worker and http-gate bash automations."
  ],
  [
    "egress",
    "Bash actions only: offline (default when network is empty), http-gate (default when network is set; sealed secrets unwrapped at egress), or direct (full TCP/UDP internet for psql, ssh, aws, gcloud; requires reveal)."
  ],
  [
    "checks",
    "Check names the automation may report. Each becomes <folder>/<name> and can be marked required in checks.yaml or on a slice."
  ],
  [
    "concurrency",
    "cancel-superseded (default when on includes changeset.created, changeset.updated, or changeset.mirrored), serial, collapse-queued, or parallel (default for all other events)."
  ],
  [
    "concurrency_group",
    "Applies to worker, bash, uses, steps, and wait_for_callback HTTP actions: a shared lock name across the account's automations (such as prod-server for deploy and rollback). Pairs with serial (implied when omitted) or collapse-queued."
  ],
  [
    "timeout",
    "Maximum run duration. Default 5m (max 15m) for Cloudflare Container bash actions, up to 1h for self-hosted runner bash jobs (runs_on), and default 1h (max 7d) for worker, check, http, uses, and steps runs."
  ],
  [
    "retry",
    "Retry an interrupted worker or bash run up to 5 times. Default 0 (at most once)."
  ],
  [
    "action",
    "http (url, headers, sign, wait_for_callback), worker (.js/.mjs module under .gitslice/), bash (Cloudflare Container or self-hosted runner shell run/script), check (checks from checks.yaml), uses (call a standalone reusable template YAML file outside .gitslice/), or steps (sequential multi-step pipeline)."
  ]
];

export const bashRuntimeRows: Array<[string, string]> = [
  [
    "base (default)",
    "Debian slim with bash, curl, jq, git, openssh-client, openssl, zstd, and gs-auto."
  ],
  ["node", "base + Node.js 22 LTS, npm, and pnpm."],
  ["python", "base + Python 3.12 and uv."],
  ["go", "base + Go 1.24 toolchain."],
  [
    "cloud",
    "base + gcloud, aws, kubectl, psql, gh, and terraform for deploy and ops runbooks."
  ]
];

export const apiRows: Array<[string, string]> = [
  [
    "onEvent(event, gs)",
    "Entry point called once when the worker automation starts."
  ],
  [
    "onCallback(request, gs)",
    "Called for each HTTP POST to the run's callback URL until the run finishes."
  ],
  [
    "gs.checks.create / .update",
    "Report check runs with status, summary, detailsUrl, and file annotations (path, line or startLine/endLine, level, message)."
  ],
  [
    "gs.files.read(path) / .readText(path) / .list(dir)",
    'Read files at the changeset patchset (default or { ref: "patchset" }), at its base ({ ref: "base" }), or at the current landed target ref ({ ref: "main" }); { at } is accepted as an alias for { ref }.'
  ],
  [
    "gs.changeset.get()",
    "Fetch the changeset, its patchsets, and approvals with resolved usernames and attribution."
  ],
  [
    "gs.changeset.diff(opts?)",
    "Fetch the unified diff for the run's patchset (optional { paths, fromPatchset }, account-scoped, capped at 4 MiB)."
  ],
  [
    "gs.secret(name)",
    "Returns an opaque placeholder that Gate swaps for the real secret value on outbound requests to allowed network hosts. Put it in a URL's path or query, a header, or the body; it cannot be the whole URL, since a secret may never decide where a request goes."
  ],
  [
    "gs.revealSecret(name)",
    "Returns the raw value for a secret listed in reveal when script code must compute with it directly."
  ],
  [
    "gs.runToken()",
    "Returns the scoped token for this run when RUN_TOKEN is listed in reveal."
  ],
  [
    "gs.callbackUrl(data)",
    "Generate a signed callback URL where an external system can POST results back to this run."
  ],
  [
    "gs.waitForCallback()",
    "Keep the run open after the current call returns, until gs.finish(), gs.fail() or the timeout."
  ],
  [
    "gs.finish()",
    "End the run as succeeded (or by its checks' results) once the current call returns."
  ],
  [
    "gs.fail(message)",
    "End the run as failed with your own message, without a stack trace, once the current call returns."
  ],
  [
    "gs.setDetailsUrl(url)",
    "Link the run to an https page outside Gitslice, such as the build it started; gs auto show and --follow print it."
  ],
  [
    "gs.setOutput(key, value)",
    "Emit a named output on the run (secret-masked) for downstream pipeline steps (${{ steps.<id>.outputs.<key> }}) and inspection."
  ],
  [
    "gs.state.get() / .set(value)",
    "Persist up to 64 KiB of JSON state across callbacks within the run."
  ],
  [
    "gs.idempotencyKey(label)",
    "Deterministic key that stays identical across retries of the same run."
  ],
  ["console.log", "Writes to the run's log with secret values masked as ***."]
];
