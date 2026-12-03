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
  ["--server <host:port>", "Target a different Gitslice server (or set GS_SERVER_ADDR)."],
  ["--non-interactive", "Fail instead of prompting for input in CI or scripts."]
];

export const commandGroups: CommandGroup[] = [
  {
    id: "auth",
    title: "Auth & accounts",
    commands: [
      ["gs auth login", "Sign in to an account in the browser."],
      ["gs auth status", "Show the active identity and session."],
      ["gs auth logout", "Clear local authentication credentials."],
      ["gs auth token", "Print an auth token for local tooling."],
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
        "gs auth keys create --agent <name>",
        "Owners: mint a new API key for an agent (printed once); gs auth keys list and revoke manage keys."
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
      ["gs account create-org", "Create an organization account; gs account manages orgs, members, and active account."],
      [
        "gs group create|add|rm|list|show",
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
        "gs schema [command...]",
        "Emit machine-readable JSON schemas for all CLI commands or a filtered command prefix."
      ],
      [
        "gs doctor [account/slice]",
        "Check version, server, sign-in, workspace and slice access; says how to fix each problem."
      ],
      ["gs context", "Show resolved CLI config, server, signed-in user, workspace, and active changeset."],
      [
        "gs upgrade",
        "Install the latest release (--check only reports). gs also checks once a day when a newer release is out."
      ],
      [
        "gs completion bash|zsh|fish",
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
        "Create a full workspace checkout in dir (created if missing) or the current empty directory."
      ],
      ["gs -C <dir> <command>", "Run any gs command as if it started in dir, like git -C."],
      [
        "gs init --lazy <account>/<slice> [dir]",
        "Mount a slice on demand with FUSE (Linux and macOS). Fetches the listing up front and file contents on first read; supports --prefetch <glob> and --read-only."
      ],
      ["gs sync", "Sync the workspace to the latest remote base commit and advance open stack entries (--merge line|manual|ours|theirs, --no-regenerate)."],
      ["gs status", "Show pending local workspace edits against the base snapshot."],
      ["gs diff [--against <changeset>]", "Inspect pending workspace edits, commit/patchset diffs (-U N), or compare overlapping paths against another open changeset (--against)."],
      [
        "gs workspace delete [dir]",
        "Remove a workspace from this machine (unmounting a lazy one). Refuses if uncaptured edits exist unless --force is passed."
      ],
      ["gs mount <dir>", "Re-mount a lazy workspace after gs unmount or a reboot, preserving local edits."],
      ["gs unmount <dir>", "Unmount a lazy workspace while keeping its edits."],
      [
        "gs mount list",
        "List all lazy workspaces on this machine (gs mount status inspects fetches/errors; gs mount discard removes an unmounted one)."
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
      ["gs cache status | prune", "Inspect or prune the shared local object cache (~/.cache/gitslice, bounded by GS_CACHE_MAX)."]
    ]
  },
  {
    id: "changesets",
    title: "Changesets & stacks",
    commands: [
      ["gs create -m <title>", "Create a changeset from pending edits (stacking on the active changeset unless --root or --sibling is set) and print its link."],
      [
        "gs create --all --message <title> --submit",
        "Create and land in one step (-m shorthand supported): streams live check progress, fails fast on required check errors, and submits."
      ],
      [
        "gs create -m <title> --description-file <file>",
        "Attach a Markdown description while keeping the title one line (add --if-changed for no-op-safe scripts)."
      ],
      ["gs cs edit --title <title> --description <text>", "Update a draft changeset's title or description (alias: -m)."],
      [
        "gs modify [-m <title>] [--sync] [--submit]",
        "Upload a new patchset to the active changeset and restack dependents; --sync merges the latest base first in one patchset, and --submit lands it once required checks pass."
      ],
      [
        "gs submit",
        "Validate and publish the active changeset and any unsubmitted base changesets along its path to refs/global/main, reusing passing checks on tree-identical restacks."
      ],
      ["gs cs list | show | status | link", "List slice changesets, inspect details, or print a verified web link."],
      ["gs cs approve | abandon | handoff", "Approve a patchset, abandon a draft, or hand off authorship."],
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
        "Swap one step up/down, splice before another changeset, or reparent onto a new base with a single restack."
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
      ["gs show <commit|changeset>", "Inspect an accepted native commit or a changeset by ID or handle."],
      ["gs browse [--print] [path|slice]", "Open or print a verified web URL for a slice or file (warns if private)."],
      ["gs import <source> --mount <path>", "Import an existing Git repository into Gitslice (--mode shallow|deep)."],
      ["gs tag create <name> | list", "Create or list immutable slice tags (also used for Go module releases)."],
      ["gs shell", "Open the interactive server-backed file shell."],
      ["gs fs ls | cat | mkdir", "List, read, or create paths directly on the server without a workspace."],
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
        "Inspect effective path owners, checks (including required gates), automations, secrets, and CI runners for a folder (default: current directory)."
      ],
      ["gs ci", "Run applicable .gitslice/checks.yaml checks locally against pending workspace edits."],
      [
        "gs check list|status | logs [cs] <check> | rerun [cs] <check>",
        "Inspect a changeset's check runs, stream or filter logs (--tail, --grep, --context, --follow), or rerun a check."
      ],
      [
        "gs check allow [changeset]",
        "Allow a contributor patchset's checks to run with secrets and rerun them."
      ],
      [
        "gs account ci-runners [account] | set-ci-daemon <account> <daemon-id>",
        "List or configure an account's default CI runner pool (inherited by all slices; pass --add or --remove)."
      ]
    ]
  },
  {
    id: "slices",
    title: "Slices",
    commands: [
      ["gs slice list", "List slices in your account and slices shared with you."],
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
      ["gs slice archive <slice>", "Make a slice read-only and hide it from listings (gs slice unarchive restores it)."],
      [
        "gs slice set-ci-daemon <slice> <daemon-id>",
        "Designate a CI daemon for the slice (pass --add to add backup daemons to its pool)."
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
      ["gs secret update <secret-id>", "Rotate the value (--value) or change folders (--add-path, --remove-path)."],
      ["gs secret rm <secret-id>", "Delete a secret from every folder it applies to."],
      [
        "gs secret env <template> -o <file>",
        "Fill gitslice-secret: placeholders into a mode-0600 local env file (account owners and admins)."
      ],
      ["gs slice secret ls | set | rm <slice>", "List or manage secrets scoped strictly to one slice's folders."]
    ]
  },
  {
    id: "automations",
    title: "Automations",
    commands: [
      ["gs auto ls [folder]", "List automations that apply at a folder (its own and ancestor folders)."],
      ["gs auto validate [file|dir]", "Validate .gitslice/automations.yaml syntax, expressions, and runtime policies before uploading."],
      ["gs auto inspect <uses-ref>", "Inspect a reusable automation template's inputs, secret slots, network hosts, commit, and available tags."],
      ["gs auto runs --changeset <id>", "List automation runs for a changeset (or --automation, --account), newest first."],
      ["gs auto show <run-id>", "Inspect status, actor attribution, inputs, template provenance, outputs, and pipeline steps for a run."],
      ["gs auto logs <run-id> [--follow]", "Print or stream an automation run's stdout/stderr log output (including pipeline child steps)."],
      ["gs auto run <id> [-i k=v] [--yes] [-f]", "Invoke a manual automation with typed inputs, optional confirmation, and live log streaming."],
      ["gs auto rerun | cancel <run-id>", "Rerun a finished automation for the same event, or cancel an active run."]
    ]
  },
  {
    id: "mirrors",
    title: "Git mirrors",
    commands: [
      [
        "gs slice mirror set <slice> --url <https-url> --token-secret <NAME>",
        "Push the slice to an external Git host after every landing and tag (owners and admins)."
      ],
      ["gs slice mirror <slice>", "Show the mirror URL, last pushed commit, pending state, and any error."],
      ["gs slice mirror push <slice>", "Trigger an immediate push instead of waiting for retry."],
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
        "Create a delegated agent owned by you and print its API key once."
      ],
      ["gs agent doctor --ci", "Verify Docker/Podman and host prerequisites for running a CI daemon."],
      ["gs agent install --ci --name <name>", "Install a CI-only agent daemon as a background user service (gs agent uninstall removes it)."],
      ["gs agent start [--ci]", "Run an agent daemon interactively in an empty directory."],
      ["gs agent status", "List your daemons and owned agents' daemons, status, and assigned slices."],
      [
        "gs agent expose <daemon> <slice>",
        "Allow a slice's owners to designate your daemon as its CI daemon (gs agent unexpose withdraws it)."
      ],
      ["gs agent rename <daemon> <name>", "Set a friendly name shown in the web UI, slice settings, and check runs (--clear removes it)."],
      ["gs agent stop", "Show how to stop a running local daemon."]
    ]
  }
];
