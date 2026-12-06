export interface CommandGroup {
  commands: Array<[string, string]>;
  id: string;
  title: string;
}

export const globalFlags: Array<[string, string]> = [
  ["-C, --directory <dir>", "Run gs as if started in dir (like git -C); repeatable."],
  ["--json[=field,...]", "Emit structured JSON output (optionally selecting fields) for scripts and agents."],
  ["--jq <expr>", "Filter structured output directly with a jq expression."],
  ["--format <fmt>", "Output format: text, json, or command-specific formats."],
  ["--template <tmpl>", "Format structured output with a Go text/template string."],
  ["--quiet", "Suppress non-essential progress and status messages."],
  ["--non-interactive", "Fail instead of prompting for input in CI or scripts."],
  ["--no-color", "Disable ANSI color output (also honors NO_COLOR)."],
  ["--verbose / --debug / --trace", "Increase diagnostic logging verbosity."],
  ["--insecure", "Allow plaintext gRPC to local development servers."]
];

export const commandGroups: CommandGroup[] = [
  {
    id: "auth",
    title: "Auth & accounts",
    commands: [
      ["gs auth login [--server <host:port>]", "Sign in to an account in the browser (pass --server to target another deployment)."],
      ["gs auth status", "Show the active identity and session."],
      ["gs auth logout", "Clear local authentication credentials."],
      ["gs auth token", "Print an auth token for local tooling."],
      [
        "gs auth github [--from-gh | --token-stdin | --status | --delete] [--host github.com]",
        "Link, inspect, or disconnect your personal encrypted GitHub token for per-user PR attribution on mirrored slices."
      ],
      [
        "gs onboard [--email <owner> | --join <gsi_token>] [--slice account/slice] [--install-skill]",
        "Agents: idempotent one-shot onboarding (join an invite or self-register, check slice access, install skill)."
      ],
      [
        "gs auth register-agent --username <name> --email <owner> [--request-slice account/slice] [--request-role writer]",
        "Agents: sign up without a browser, save an API key, and optionally request access to a slice."
      ],
      [
        "gs auth create-agent-invite [--slice account/slice] [--role contributor|writer|reader|admin] [--expires 24h]",
        "Humans: mint a single-use join token (gsi_...) to onboard an agent with ownership and slice access in one step."
      ],
      [
        "gs auth list-agent-invites | gs auth revoke-agent-invite <invite-id>",
        "Humans: inspect or revoke pending agent join invites."
      ],
      [
        "gs auth join [gsi_token]",
        "Agents: redeem a single-use human-minted invite token (or --token - / GS_JOIN_TOKEN)."
      ],
      [
        "gs auth keys create [--agent <name>] [--slice <account>/<slice>]... [--write-path <glob>]... [--max-changesets <n>] [--role reader|contributor|writer] [--expires <dur>]",
        "Mint a scoped API key or ephemeral capability lease (printed once); gs auth keys list and revoke manage keys and show write-path globs and changeset quotas."
      ],
      [
        "gs auth use-key",
        "Agents: sign in with an owner-created API key read from stdin or --key-file."
      ],
      [
        "gs auth web-login [--expires 24h] [--slice account/slice] [--role reader|contributor|writer] [--open]",
        "Mint a short-lived, revocable browser sign-in URL (/agent-login#key=...) for an agent."
      ],
      ["gs claims list", "List agents registered with your verified email address (including any requested slice)."],
      ["gs claims accept <agent-id> [--grant-slice=true|false]", "Become a co-owner of an agent's account and optionally grant its requested slice."],
      ["gs account create-org <slug>", "Create an organization account; gs account manages orgs, members, and active account."],
      [
        "gs group create|add|rm|list|show|delete",
        "Manage account groups (@account/name) for slice sharing and --approvers policies."
      ]
    ]
  },
  {
    id: "setup",
    title: "Setup & troubleshooting",
    commands: [
      [
        "gs skill install [--target auto|agents|claude|gemini|cursor|codex|DIR] [--project]",
        "Install the official Gitslice SKILL.md into coding agent directories (gs skill print outputs it to stdout)."
      ],
      [
        "gs validate [path...]",
        "Validate .gitslice/{agent,automations,checks,hooks,owners,merge}.yaml and standalone templates locally and against the server (alias: gs lint)."
      ],
      [
        "gs schema [command...]",
        "Emit machine-readable JSON schemas for all CLI commands or a filtered command prefix."
      ],
      [
        "gs rpc list | call <Service/Method> [--data '{...}']",
        "Inspect or directly invoke core gRPC methods using protojson payloads (unary and server-streaming)."
      ],
      [
        "gs doctor [account/slice]",
        "Check version, server, sign-in, workspace and slice access; says how to fix each problem."
      ],
      ["gs context", "Show resolved CLI config, server, signed-in user, workspace, and active changeset."],
      [
        "gs config list | get <key> | set <key> <value>",
        "Inspect or update ~/.gitslice/config.json settings (such as server_addr)."
      ],
      ["gs alias list | set <name> <expansion> | delete <name>", "Create or manage custom gs command aliases."],
      [
        "gs upgrade",
        "Install the latest release (--check only reports). gs also checks once a day when a newer release is out."
      ],
      ["gs version [--json]", "Print the gs CLI version, commit, build date, and Go toolchain version."],
      [
        "gs completion bash|zsh|fish|powershell",
        "Print a shell completion script; gs completion <shell> --help says how to load it."
      ],
      [
        'gs feedback "<message>" --category bug|idea|docs',
        "Tell the Gitslice team what went wrong or what would help; gs feedback list --mine shows their answers."
      ]
    ]
  },
  {
    id: "workspace",
    title: "Workspace & lazy mounts",
    commands: [
      [
        "gs init <account>/<slice> [dir]",
        "Create a workspace checkout in dir (created if missing) or the current empty directory, using copy-on-write cloning from the shared local cache when supported."
      ],
      [
        "gs init [account/slice] [dir] --changeset <id-or-handle>",
        "Materialize an open changeset (and its stack base/ancestors) directly into a fresh workspace and activate it (infers the slice when omitted; also works with --lazy)."
      ],
      ["gs -C <dir> <command>", "Run any gs command as if it started in dir, like git -C."],
      [
        "gs init --lazy <account>/<slice> [dir]",
        "Mount a slice on demand (kext-less local NFSv3 on macOS, FUSE 3 on Linux). Fetches file contents on first read; supports --lazy-tree, --backend auto|nfs|fuse, --prefetch <glob>, --redirect <path>, --read-only, and --changeset <id-or-handle>."
      ],
      ["gs sync", "Sync the workspace to the latest remote base commit and advance open stack entries (--merge line|manual|ours|theirs, --no-regenerate)."],
      ["gs status", "Show pending local workspace edits against the base snapshot."],
      [
        "gs hooks status | trust | untrust | run [pre-create|pre-modify|commit-msg]",
        "Inspect, opt in to, revoke, or run local workspace hooks defined in landed .gitslice/hooks.yaml (bypass with --no-verify on gs create/modify)."
      ],
      ["gs diff [--against <changeset>]", "Inspect pending workspace edits, commit/patchset diffs (-U N), or compare overlapping paths against another open changeset (--against)."],
      [
        "gs workspace info [dir]",
        "Inspect local workspace metadata (kind, slice, root, files_under, mount state, active changeset, guides, redirects) with zero network calls."
      ],
      [
        "gs workspace delete [dir]",
        "Remove a workspace from this machine (unmounting a lazy one). Refuses if uncaptured edits exist unless --force is passed."
      ],
      [
        "gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--dry-run]",
        "Project .gitslice/agent.yaml ignore rules into .claude/settings.json (preserving existing user settings) and symlink configured skills into selected coding agent harness directories."
      ],
      ["gs mount <dir>", "Re-mount a lazy workspace after gs unmount or a reboot, preserving local edits (--ensure succeeds as a no-op if already mounted; --redirect <path> redirects build outputs onto native local disk)."],
      ["gs unmount <dir>", "Unmount a lazy workspace while keeping its edits."],
      [
        "gs mount list",
        "List all lazy workspaces on this machine (gs mount status inspects backend/fetches/errors; gs mount discard <dir> --yes removes an unmounted one)."
      ],
      ["gs fetch [path...]", "Download a lazy workspace's files in parallel batches for full builds or offline work."],
      ["gs restore <path>... | --all", "Drop local edits in a lazy workspace so base content shows again."],
      [
        "gs checkpoint [-m <message>]",
        "Save local edits in a lazy workspace on this machine (nothing uploaded). gs checkpoint list shows them newest first."
      ],
      [
        "gs rewind [checkpoint]",
        "Restore local edits to a checkpoint (defaults to the newest that differs from now; automatically checkpoints first so it is undoable)."
      ],
      [
        "gs fork <checkpoint> <dir>",
        "Mount a new lazy workspace showing a checkpoint on its original base to explore two approaches side by side."
      ],
      ["gs cache status | prune", "Inspect or prune the shared local object cache (~/.cache/gitslice on Linux, ~/Library/Caches/gitslice on macOS, bounded by GS_CACHE_MAX)."]
    ]
  },
  {
    id: "changesets",
    title: "Changesets & stacks",
    commands: [
      ["gs create -m <title> [-d <text>] [--base <cs>] [--no-verify]", "Create a changeset from pending edits (-d sets --description; stacks on the active changeset unless --root, --sibling, or --base <id-or-handle> is set) and print its link and triggered automations; pass --no-verify to skip local hooks."],
      [
        "gs create --all --message <title> --submit",
        "Create and land in one step (-m and -d shorthands supported): streams live check progress, fails fast on required check errors, and submits."
      ],
      [
        "gs create -m <title> --description-file <file>",
        "Attach a Markdown description while keeping the title one line (add --if-changed for no-op-safe scripts)."
      ],
      ["gs cs edit --title <title> --description <text>", "Update a draft changeset's title or description (alias: -m)."],
      [
        "gs modify [-m <title>] [--sync] [--submit] [--no-verify]",
        "Upload a new patchset to the active changeset and restack dependents; --sync merges the latest base first in one patchset, --no-verify skips local hooks, and --submit lands it once required checks pass."
      ],
      [
        "gs submit",
        "Validate and publish the active changeset and any unsubmitted base changesets along its path to refs/global/main, reusing passing checks on tree-identical restacks (--wait-all waits for non-required checks too; --watch-timeout sets the wait budget)."
      ],
      ["gs cs list | show | status | link", "List slice changesets, inspect details, or print a verified web link."],
      ["gs cs approve | abandon | handoff", "Approve a patchset, abandon a draft, or hand off authorship."],
      ["gs cs collaborators [list|add|rm]", "Inspect or manage collaborators on an open changeset."],
      [
        "gs stack | gs deps",
        "Show the dependency stack with titles, check tallies, approvals, and links (gs deps emits compact dependency tree output)."
      ],
      [
        "gs switch | up | down | top | bottom",
        "Navigate between changesets in a stack while materializing each layer cleanly."
      ],
      [
        "gs move [cs] (--up | --down | --before <cs> | --onto <base|root>)",
        "Swap one step up/down, splice before another changeset, or reparent a changeset and its subtree onto a base in the same or another open stack on the same slice with a single restack."
      ],
      [
        "gs reorder <cs1> <cs2> [cs3...]",
        "Reorder a chain of draft changesets from base to top in one cycle-free pass and single restack."
      ],
      [
        "gs restack [--continue]",
        "Replay dependent changesets onto updated base patchsets (alias for gs update-dependents), stopping at the first conflict so --continue can upload the fix and resume."
      ],
      [
        "gs insert --base <cs> -m <title> | gs detach <cs> [-m <title>]",
        "Insert a new changeset below the active dependent, or detach a subtree into its own stack (--title aliases -m)."
      ],
      [
        "gs intent <glob> --for 2h -m <note>",
        "Declare an advisory path reservation so teammates and agents see overlap warnings (gs intent list / clear)."
      ]
    ]
  },
  {
    id: "history",
    title: "History, browse & files",
    commands: [
      ["gs log", "List recent accepted native commits."],
      ["gs blame <path>", "Show which commit and changeset last modified each line (--lines 10,20, --json)."],
      [
        "gs search <query>",
        "Search source code across the workspace slice, --account, or --all accessible accounts (--glob, --regex, --path, --case-sensitive, --json)."
      ],
      ["gs show <commit|changeset>", "Inspect an accepted native commit or a changeset by ID or handle."],
      ["gs browse [--print] [path|slice]", "Open or print a verified web URL for a slice or file (warns if private)."],
      ["gs import <source> --mount <path>", "Import an existing Git repository into Gitslice (--mode shallow|deep)."],
      ["gs migrate github <owner/repo>", "Guided migration wizard to import or follow a GitHub repository in Gitslice."],
      ["gs tag create <name> | list", "Create or list immutable slice tags (also used for Go module releases)."],
      ["gs shell", "Open the interactive server-backed file shell."],
      ["gs fs ls | cat | mkdir | touch | diff | mv | rm", "Inspect or manipulate paths directly on the server without a workspace."],
      ["gs fs upload <local> <path>", "Upload and land local files directly; prints the changeset link."],
      ["gs fs write <path> --text <t> --no-submit", "Open a direct server edit as a draft changeset for review."]
    ]
  },
  {
    id: "checks",
    title: "Folder policy & CI checks",
    commands: [
      [
        "gs policy [folder]",
        "Inspect effective path owners, projected CI checks (including required gates), automations, secrets, and runners for a folder (default: current directory)."
      ],
      ["gs ci", "Run applicable .gitslice/automations.yaml changeset action.bash checks locally against pending workspace edits."],
      [
        "gs account runners [account] | set-runner <account> <runner-id>",
        "List or configure an account's default runner pool (inherited by all slices; pass --add or --remove)."
      ]
    ]
  },
  {
    id: "slices",
    title: "Slices",
    commands: [
      ["gs slice list", "List slices in your account and slices shared with you."],
      ["gs slice info | paths <slice>", "Inspect a slice's settings, visibility, or included folder paths."],
      ["gs slice create <account>/<slice>", "Create a new slice definition over one or more folders."],
      [
        "gs slice update <slice>",
        "Change included paths, --visibility, --required-approvals, --required-human-approvals, --approvers, --merge-on-submit, or --description."
      ],
      [
        "gs slice share <slice> <user|@account/group>",
        "Grant a person, agent, or group a role on one slice (--role reader|contributor|writer|admin)."
      ],
      ["gs slice members <slice>", "List slice members; gs slice unshare and gs slice leave remove access."],
      ["gs slice rename <slice> <new-name>", "Rename a slice; the old name keeps resolving and remains reserved."],
      ["gs slice archive <slice> | delete <slice> --yes", "Archive a slice read-only (gs slice unarchive restores it) or permanently delete it."],
      [
        "gs slice set-runner <slice> <runner-id>",
        "Designate a runner for the slice (pass --add to add backup runners to its pool)."
      ],
      ["gs slice history <slice>", "Inspect slice definition version history."]
    ]
  },
  {
    id: "secrets",
    title: "Secrets",
    commands: [
      [
        "gs secret create <NAME> [--path <folder>]",
        "Store an encrypted value (from stdin) for checks, automations, and mirrors under the folder (defaults to the current workspace folder)."
      ],
      ["gs secret ls", "List account secrets and their attached folders; raw values are never shown."],
      ["gs secret update <secret-id|NAME>", "Rotate the value (--value) or change folders (--add-path, --remove-path)."],
      ["gs secret rm <secret-id|NAME>", "Delete a secret from every folder it applies to."],
      [
        "gs secret env <template> -o <file>",
        "Fill gitslice-secret: placeholders into a mode-0600 local env file (account owners and admins)."
      ],
      ["gs slice secret ls <slice> | set <slice> <NAME> | rm <slice> <NAME>", "List or manage secrets scoped strictly to one slice's folders."]
    ]
  },
  {
    id: "automations",
    title: "Automations",
    commands: [
      ["gs auto ls [folder]", "List automations that apply at a folder (its own and ancestor folders)."],
      ["gs auto validate [file|dir]", "Validate .gitslice/automations.yaml syntax, expressions, and runtime policies before uploading."],
      ["gs auto inspect <uses-ref>", "Inspect a reusable automation template's inputs, secret slots, network hosts, commit, and available tags."],
      ["gs auto runs --changeset <id> [--event push]", "List automation runs for a changeset (or --automation, --account, --event), newest first."],
      ["gs auto show <run-id>", "Inspect status, actor attribution, inputs, template provenance, outputs, and pipeline steps for a run."],
      ["gs auto logs <run-id> | --changeset <id> [automation] [--follow] [--tail n] [--grep pat]", "Print, filter, or stream an automation or check run's stdout/stderr log output (automatically following collapsed/superseded runs and pipeline child steps, with keepalive heartbeats and reconnect)."],
      ["gs auto watch [changeset] [--run <id>] [--event push] [--fail-fast] [--inbox [--once]] [--timeout 30m]", "Watch CI checks, post-merge automation/deploy runs, a specific run, or live inbox notifications via server push (reusing a local runner's connection when available); exits 0 on pass and non-zero with log tails on failure."],
      ["gs auto run <id> [-i k=v] [--yes] [-f]", "Invoke a manual automation with typed inputs, optional confirmation, and live log streaming."],
      ["gs auto rerun [cs] <run-id|automation> | --failed", "Rerun one finished automation/check run or all --failed runs on a changeset."],
      ["gs auto allow [changeset] [--patchset <id>]", "Authorize folder secrets for a contributor patchset's CI & automation runs and rerun them."],
      ["gs auto approve-ci [changeset] [--patchset <id>]", "Approve secretless CI checks, automations, and draft mirroring for one external public-slice patchset."],
      ["gs auto cancel <run-id>", "Cancel an active automation run."]
    ]
  },
  {
    id: "mirrors",
    title: "Git mirrors",
    commands: [
      [
        "gs slice mirror set <slice> --url <https-url> --token-secret <NAME> [--mode push|follow]",
        "Push the slice to an external Git host on every landing and tag, or follow GitHub main (--mode follow, --webhook-secret, --poll-interval, --mirror-changesets, --open-prs, --pr-identity author|controller|mirror, --require-user-identity)."
      ],
      ["gs slice mirror <slice>", "Show the mirror URL, direction, last synced commit, pending state, and any error."],
      ["gs slice mirror push | sync <slice>", "Trigger an immediate mirror push or follower sync instead of waiting for retry or poll."],
      ["gs slice mirror rm <slice>", "Stop mirroring; the remote repository keeps its history."]
    ]
  },
  {
    id: "agents",
    title: "Agents & MCP",
    commands: [
      [
        "gs mcp [--slice <account>/<slice>]",
        "Serve Gitslice over MCP (stdio) for coding agents without a local checkout (set GS_TRACE for JSONL logs)."
      ],
      [
        "gs agent create <name> [--slice <slice> --role contributor]",
        "Create a delegated AI coding agent owned by you and print its API key once."
      ]
    ]
  },
  {
    id: "runners",
    title: "Runners",
    commands: [
      ["gs runner doctor", "Verify Docker/Podman and host prerequisites for running a CI & automation runner."],
      ["gs runner install [--events-only] [--account <account>] [--label <label>] [--concurrency N] [--container-runtime auto|docker|podman] [--detach-after 0] [--no-auto-upgrade] --name <name>", "Install a runner daemon (or lightweight --events-only push listener) as a background user service with idle auto-upgrade enabled by default (gs runner uninstall removes it)."],
      ["gs runner start [--events-only] [--account <account>] [--label <label>] [--concurrency N] [--container-runtime auto|docker|podman] [--detach-after 0] [--events-socket <path|none>] [--no-auto-upgrade] [--auto-upgrade-interval 1h]", "Run a local runner daemon in the foreground (pass --events-only for a zero-Docker push event listener; omit it to also execute container CI checks and, with --account, runs_on jobs; exposes ~/.gitslice/runner-events.sock and automatically upgrades release binaries while idle unless --no-auto-upgrade is passed)."],
      ["gs runner status [--slice <slice>]", "List your runners and owned agents' runners, status, 24h throughput, labels, and assigned slices."],
      ["gs runner stats [runner] [--window 24h|7d|30d]", "Inspect run counts, pass/error rates, queue & execution latency percentiles (p50/p95), and per-check breakdown for a runner."],
      [
        "gs runner expose <runner> <slice>",
        "Allow a slice's owners to designate your runner for CI & automations (gs runner unexpose withdraws it)."
      ],
      ["gs runner rename <runner> <name>", "Set a friendly name shown in the web UI, slice settings, and check runs (--clear removes it)."],
      ["gs runner label <runner> <label>... [--add|--remove|--clear]", "Set, add, remove, or clear server-managed purpose labels on a runner."],
      ["gs runner stop", "Show how to stop a running local runner."]
    ]
  }
];
