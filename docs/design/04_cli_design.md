# Gitslice CLI Design

This document defines the native `gs` command-line experience and the backend
capabilities it depends on.

Related documents:

- [00_product.md](00_product.md): product overview and primary workflows
- [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md): top-level architecture
- [03_core_api.md](03_core_api.md): gRPC APIs used by the CLI
- [05_git_compatibility.md](05_git_compatibility.md): Git gateway and projection
- [07_conflict_resolution.md](07_conflict_resolution.md): path-level conflicts and batched submit
- [12_account_auth.md](12_account_auth.md): auth, agent registration/claims, and join invites
- [13_file_identity_and_move_history.md](13_file_identity_and_move_history.md): entity identity and move-following history
- [15_stacked_changesets.md](15_stacked_changesets.md): dependent changesets workflow
- [27_blame.md](27_blame.md): line-level blame
- [28_benchmarks.md](28_benchmarks.md): stat cache and batched blob uploads
- [30_lazy_workspaces.md](30_lazy_workspaces.md): FUSE/NFS-backed lazy workspaces

## 1. Positioning

`gs` is the primary Gitslice CLI.

The CLI is Gitslice-native, not a thin wrapper around Git. Gitslice has
first-class concepts that Git does not own:

- account-rooted global depot paths (`//account/path`, with single-slash `/account/path` accepted as an alias; projected flat at the workspace root for single-path slices by default, with `--preserve-root` available for legacy nesting)
- slices (`account/slice` canonical, with `account:slice` accepted as a backwards-compatible alias)
- changesets and revisions (`v1`, `v2`, …; stored as patchsets)
- queue-first server-side landing (`gs land`) with validation, required checks, and approvals
- Git projection as a boundary compatibility layer
- auto-sized workspaces (`--eager` CoW checkouts and unified `--lazy` FUSE/NFS mounts)
- unified `version: 2` `.gitslice/config.yaml` folder configuration and `.gitslice/workflows/*.yaml` workflows
- conflict state as explicit patchset data

## 2. Core UX Rules

1. The user works in a sparse Gitslice workspace (auto-sized CoW checkout or unified `--lazy` FUSE/NFS mount), not a full global checkout.
2. Each workspace is bound to exactly one slice.
3. The bound workspace slice is the authoring slice for changesets created from that workspace.
4. If local edits are not fully contained by the bound slice, the CLI stops and asks the user to move that work to another workspace.
5. The CLI does not expose direct user-facing commit creation.
6. The CLI does not expose a Git-style staging area.
7. Submitted work is authoritative only after server validation and target-ref CAS.

## 3. Command Tree

The implemented CLI (`cli/cli.go`, `cli/internal/cmd/<domain>/`) organizes commands into a Git-familiar top-level workflow plus Gitslice-native resource groups:

### 3.1 Workspace, Changeset, and History Workflow (Top-Level)

```text
gs init [slice|account/slice] [dir] [--at <commit>] [--eager | --lazy] [--preserve-root] [--changeset <id-or-handle>] [--warm-cache] [--trust-hooks] [--backend auto|fuse|nfs] [--read-only] [--prefetch <glob>] [--redirect <path>]
gs status [--local] [--relative]                  # alias: st (prints automatic peer draft overlap warnings)
gs diff [commit-or-changeset] [commit] [--against <other-cs>] [--from ps --to ps] [--name-only] [--stat] [-U n]
gs cs diff [changeset] [--patchset ps] [--from ps --to ps] [--name-only] [--stat] [-U n]
gs sync [--merge line|manual|ours|theirs]
gs push [-m <title>] [-d <text>] [--new] [--land] [--all] [--if-changed] [--yes] [--no-verify] [--no-local-ci]
gs land [changeset] [--wait] [--status] [--list] [--cancel] [--no-push] [--auto-merge] [--override-check <name>] [--override-reason <text>]
gs stack [dependency-tree]
gs deps [dependency-tree]
gs update-dependents [changeset] [--children|--all|--continue]   # alias: gs restack
gs switch <changeset>
gs up [changeset]
gs down [steps]
gs top
gs bottom
gs move [changeset] [--onto <base|root> | --before <cs> | --up | --down] [--order n]
gs reorder <changeset> <changeset> [changeset...]
gs insert --base <changeset> -m|--message <title>
gs detach <changeset> [-m|--message <title>]
gs log [-- <path>] [--slice s] [--limit n] [--page-token t] [--follow|--no-follow-moves] [--all] [--full] [--oneline] [--name-only] [--stat] [-p]
gs show <commit-id-or-prefix|changeset> [--full] [--name-only] [--stat] [-p] [-U n]
gs blame <path> [--lines start,end] [--slice s]
gs ci [--stream] [--cpus <n>] [--memory <size>]      # run workspace checks locally (records user_attestation evidence; prints failure tails)
gs ci logs [check] [--all] [--tail n]                # print saved logs from the last local gs ci run
gs build [targets...] [--tier 0|1|2] [--affected] [--strict] [--sandbox] [--trace-deps] [--cross-os] [--no-cache] [--json] # native-toolchain orchestrator backed by Action CAS and readable artifact bundles
gs build graph [targets...] [--affected] [--strict] [--sandbox] [--trace-deps] [--tier 0|1|2] [--json]                     # inspect inferred build graph, required checks, and reuse policy plan
gs build explain <action-id|target> [--diff-inputs] [--logs] [--json]                                                      # inspect diagnostics, reuse reason, trace counts, artifact path, and input diffs
gs build artifacts <action-id|target> [--file SUMMARY.md|output.log|inputs.json|trace.json|...] [--json]                   # read human-readable intermediate result bundles
gs build stats|prune [--max-gb N] [--dry-run] [--json]                                                                     # inspect or prune local Action CAS and artifact bundles
gs verify [targets...] [--tier 0|1|2] [--affected] [--strict] [--sandbox] [--trace-deps] [--audit-spec] [--json]           # tiered agent verification (--strict auto-enables Linux sandbox for full coverage)
gs test [targets...] [--affected] [--strict] [--sandbox] [--trace-deps] [--failed] [--last] [--slowest N] [--json]         # full polyglot unit tests backed by Action CAS, Linux sandbox, and live tracing
```

(`gs create`, `gs modify`, and `gs submit` remain available as compatibility aliases for `gs push` and `gs land`.)

### 3.2 Lazy Workspaces & Local Cache

```text
gs mount <dir> | <slice> <dir> [--workspace id] [--ensure] [--foreground] [--preserve-root] [--read-only] [--prefetch <glob>] [--redirect <path>]
gs mount list | status [dir|id] | discard <dir|id> --yes | redirect add|list|remove|fixup
gs unmount <dir|id>
gs fetch [path...] [--workspace id|dir]
gs restore <path>... | --all                     # drop local edits in eager or lazy workspaces
gs cache [stats | status | prune [--max-size SIZE] [--older-than DURATION] [--dry-run] | mount [--name <name>] [--scope main|draft:<id>] | push [--name <name>] [--scope main|draft:<id>] [--changeset <id>] [--force] | list [--name <name>] [--scope <scope>] [--slice <slice>] [--limit <n>] [--include-expired] | delete <snapshot-id> [--slice <slice>]]
```

### 3.3 Native Resource & Platform Commands

```text
gs auth ...            # login, status, token, logout, register-agent, keys, gen-service-key, mint-service-token
gs claims ...          # list, accept (co-ownership of self-registered agents)
gs account ...         # create-org, members, set-member, remove-member, invite, invitations, accept, decline, cancel-invite, use, current, profile, set-profile, runners, set-runner
gs group ...           # create, list, show, delete, add, rm
gs slice ...           # alias: slices; create, list, info, paths, history, update [--merge-queue-mode], set-runner, secret, delete, rename, archive, unarchive, member, mirror
gs workspace ...       # alias: ws; info, hydrate, sync, delete, agent-setup (init is hidden compatibility)
gs cs ...              # alias: changeset; list, show, status, checks, check, allow-secrets, approve-ci, edit, attach-conversation [--from-stdin], detach-conversation, collaborators, handoff, link, explain [--impact [--no-conflicts] [--previews]], versions/patchsets, approve, abandon (create/update/submit/diff also exist under cs)
gs codeintel ...       # upload, list, delete, resolve, search, map [path] [--signatures] [--docs] [--public-only]
gs fs ...              # alias: file; ls, cat, mkdir, touch, write, upload, mv, rm
gs shell               # interactive remote file shell
gs import <source>     # shallow or deep Git repository import into a mounted path
gs tag ...             # create, list (immutable slice tags)
gs issue ...           # list, view, claim, release (slice issues and atomic agent lease claims)
gs runner ...          # start [--account --label|--events-only|--once|--allow-host-exec|--agent-harness|--agent-sandbox|--agent-runtime|--agent-proxy], status, stats, expose (cross-account), unexpose, stop, restart, rename, label, doctor, install [--account --label|--events-only], uninstall
gs agent ...           # enroll (primary account-owned agent onboarding), create (compatibility)
gs policy ...          # [folder] [--ref <ref>] inspect resolved owners, checks, merge policy, file schemas, and secrets
gs secret ...          # ls/list, create, update, rm/delete/remove, env
gs workflow ...        # aliases: wf, workflows; ls/list, runs, show, logs, watch, run, rerun, cancel, inspect, validate/lint, grant-slice, revoke-slice, slice-grants
gs validate ...        # validate version: 2 .gitslice/config.yaml, .gitslice/workflows/*.yaml, .gitslice/slices/*.yaml, and standalone kind: template files
gs mcp                 # stdio Model Context Protocol server
```

### 3.4 Diagnostics, Config, and System Commands

```text
gs context             # alias: ctx
gs config ...          # alias: cfg; list, get, set (server_addr, attach_conversation, conversation_mode, local_ci, local_ci_cpus, local_ci_memory; explicit falsy GITSLICE_LOCAL_CI=0/false/no/off overrides config local_ci=true while --local-ci/--no-local-ci flags win)
gs alias ...           # list, set, delete/remove/rm
gs rpc ...             # list, call (unary and server-streaming NDJSON)
gs browse [target]     # open or print validated web UI links
gs doctor [slice]      # end-to-end environment, auth, workspace, and slice checks
gs upgrade             # self-update from gitslice.io releases
gs feedback ...        # submit, list, resolve product feedback
gs version             # CLI version and build metadata
gs schema              # machine-readable CLI schema for agents
gs completion <shell>  # bash, zsh, fish, powershell completion scripts
gs help [cmd|topic]    # command and topic help
```

Global persistent flags apply across commands:

- `-C, --directory <dir>`: run as if `gs` was started in `<dir>` (repeatable, like `git -C`)
- `--format text|json|medium`, `--json[=field,field]`, `--jq <expr>`, `--template <tmpl>`
- `--quiet`, `--non-interactive`, `--no-color`, `--verbose`, `--debug`, `--trace`, `--insecure`

End-to-end quickstart workflow:

```bash
gs auth login
gs init nico/home ./home
cd home
gs status
gs push -m "update notes"
gs diff
gs land --wait
```

## 4. Auth, Accounts, and Context

### 4.1 Auth Commands (`gs auth`)

```bash
gs auth login [--server <addr>] [--clerk | --clerk-token <JWT|->] [--web-url <url>]
gs auth register-agent --username <name> --email <owner-email> [--display-name <name>] [--server <addr>] [--web-url <url>]
gs auth web-login [--expires 24h] [--slice <account>/<slice>]... [--role reader|contributor|writer] [--path /...] [--open]
gs auth keys list | create | revoke <key-id> | use-key
gs auth gen-service-key [--out-dir <dir>]
gs auth mint-service-token --key <priv.pem> --subject <id> [--email <e>] [--issuer <i>] [--ttl 24h]
gs auth status
gs auth token
gs auth logout
```

`gs auth web-login` mints a short-lived, revocable child API key
(`purpose = "web"`, default `--expires 24h`) via `AuthService.CreateApiKey` and
prints a browser sign-in URL (`<web-url>/agent-login[?returnTo=<path>]#key=<secret>`)
on stdout, with session metadata and the `gs auth keys revoke <key-id>` command
on stderr. Because the credential rides in the URL fragment (`#key=...`), it is
never sent in HTTP requests or server logs, and `/agent-login` strips it from
browser history immediately before exchanging it for an `HttpOnly`
`gs_agent_session` cookie. Owners may pass `--agent <username>` to mint a
scoped web link for an agent they own; `--slice` and `--role` further attenuate
the browser session; `--open` launches the URL in the local browser; `--json`
returns `{account, agent_subject_id, key, expires_at, url, revoke_command}`.

- `gs auth login` authenticates via the browser-based Clerk device/callback flow by default (`--clerk`), or non-interactively with `--clerk-token` (passing `-` reads the JWT from stdin). Legacy dev-only `--dev-user` and `gs auth signup` commands have been removed.
- `gs auth register-agent` registers an autonomous agent with its own personal account, `<username>/home` slice, and long-lived API key without a browser. The key is saved directly to `~/.gitslice/config.json` and never printed. `--email` designates a human who can later claim co-ownership via `gs claims list` / `gs claims accept` or `<web-url>/claims`. Interrupted registrations resume cleanly on retry.
- `gs auth keys` manages scoped API keys and ephemeral task-scoped capability leases (`list`, `create`, `revoke`, `use-key`). `gs auth keys create` accepts `--slice` (repeatable), `--role`, `--write-path <glob>` (repeatable canonical or single-slice-relative doublestar globs), `--max-changesets <n>` (`0` = unlimited), `--expires`, and `--purpose`. `gs auth keys list` prints `WRITE PATHS` and `QUOTA` (`used/max`) alongside slice scope, role, parent, and expiry, and exposes `write_paths`, `max_changesets`, `changesets_used`, and `delegator_subject_id` in `--json` output.
- `gs auth gen-service-key` and `gs auth mint-service-token` generate Ed25519 keypairs and short-lived service JWTs for automated testing and service accounts without Clerk.
- `gs auth status` validates the saved credential against `AuthService.GetAuthStatus` and prints non-secret status (`signed_in`, `server_addr`, `subject_id`, `reason`). It never prints the token.
- `gs auth token` validates the saved credential with the server and prints the raw bearer token for scripts and Git credential helpers.
- `gs auth logout` clears saved credentials while preserving `server_addr` and local aliases.

Authenticated commands that fail with an unauthenticated or permission-denied error never print the token; they emit structured errors with actionable recovery hints pointing to `gs auth login`, `gs auth register-agent`, `/claims`, and `gs doctor`.

### 4.2 Context (`gs context`)

```bash
gs context
gs context --json
```

`gs context` reports the resolved `cwd`, config path, `server_addr`, auth state, nearest workspace (walking upward to `.gs/`), and active slice.

Slice resolution precedence for slice-aware commands:

```text
1. explicit command flag (--slice <slice|account/slice>)
2. current workspace slice (nearest ancestor containing .gs/slice.json)
3. active/personal default (<account>/home)
```

Slice references use `account/slice` as the canonical form (e.g. `acme/payment`, `nic/home`) and accept `account:slice` as a backwards-compatible CLI alias. A bare `<slice>` slug expands to the active or signed-in account (e.g. `tools` -> `nic/tools`). User-facing depot paths use `//account/path` (e.g. `//acme/payment`, `//nic` for the account root) and accept single-slash `/account/path` as a backwards-compatible input alias.

### 4.3 Config & Environment (`gs config`)

```bash
gs config list
gs config get server_addr
gs config get token_present
gs config set server_addr api.gitslice.io:443
```

`gs config` reads and updates non-secret local CLI configuration in `~/.gitslice/config.json`. `gs config get token` is rejected with a hint to use `gs auth token` or `gs auth status`.

Supported environment variables (`GS_*` preferred, `GITSLICE_*` compatibility aliases):

```text
GS_SERVER_ADDR / GITSLICE_GRPC_ADDR / GITSLICE_SERVER_ADDR   default: api.gitslice.io:443
GS_WEB_URL / GITSLICE_WEB_URL                                default: https://gitslice.io
GS_CONFIG_DIR / GITSLICE_CONFIG_DIR                          config directory override (default: ~/.gitslice)
GS_CLIENT_CACHE_DIR / GITSLICE_CLIENT_CACHE_DIR              global object cache root
GS_CACHE_MAX                                                 cache pruning limit (default 10G; "off" disables)
GS_TOKEN                                                     explicit bearer token override (preserves non-credential config fields)
GS_NO_UPDATE_CHECK=1                                         disable daily release notice
GS_DOWNLOAD_BASE                                             override release download base for gs upgrade
GS_READAHEAD=off                                             disable FUSE tree-walk readahead
GS_TRACE=<file>                                              append NDJSON RPC & MCP tool timing traces
GITSLICE_SUPPRESS_FRICTION=1                                 suppress local CLI friction logging (used by runnerd bootstrap)
GITSLICE_PINNED_COMMIT                                       pinned commit ID exported to slice-bound BYOA agent runs
NO_COLOR, TERM=dumb                                          disable color and terminal controls
```

### 4.4 Aliases (`gs alias`)

```bash
gs alias list
gs alias set mine "cs list --status open"
gs alias delete mine
```

User aliases expand the first command token once before Cobra flag parsing (no shell execution) and cannot shadow built-in commands or aliases.

## 5. Workspaces, Object Cache, and Upload Batching

### 5.1 Auto-Sized Checkouts, Flat Single-Path Layout & Unified Lazy Workspaces

```bash
gs init <slice|account/slice> [dir] [--at <commit>] [--eager | --lazy] [--preserve-root]
gs init [slice|account/slice] [dir] --changeset <id-or-handle>
gs init --lazy <slice|account/slice> [dir] [--preserve-root] [--changeset <id-or-handle>] [--read-only] [--prefetch <glob>]
gs workspace hydrate <path> [path...]
gs workspace delete [dir] [--force]
gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--config <path>] [--dry-run]
gs sync [--merge line|manual|ours|theirs]
gs restore <path>... | --all
```

- **Auto-sized `gs init` (`--eager` / `--lazy`) & pinned commits (`--at <commit>`)**: requires an empty target directory (creating `[dir]` if provided) and binds the workspace to one slice. When neither `--eager` nor `--lazy` is passed, `gs init` inspects `Slice.estimated_file_count` / `estimated_total_bytes` to choose a copy-on-write shared-cache checkout for small/medium slices or a unified `--lazy` mount for large slices. Passing `--at <commit>` pins an eager checkout to an exact commit ID instead of slice head (rejects conflicting `--changeset` and `--lazy`).
- **Flat single-path layout (`--preserve-root`)**: when a slice has a single included folder (`len(included_paths) == 1 && included_paths[0] != "/"`), new workspaces default to flat layout (`Layout: "flat"`, `RootPrefix: included_paths[0]` in `.gs/slice.json` / `mount.json`), projecting files directly at the workspace root (`README.md` instead of `acme/app/README.md`). Pass `--preserve-root` to opt into the legacy account-rooted layout; multi-path slices and existing on-disk workspaces (`Layout: ""`) keep account-rooted paths automatically.
- **Materialize an open changeset (`gs init --changeset <id-or-handle>`)**: initializes a fresh workspace directly at the changeset's base commit (inferring the slice when omitted), hydrates its base plus effective edits through the changeset, and records `ActiveStackID`, `CurrentChangesetID`, and `CurrentPatchsetID` in `.gs/state.json` (also works with `--eager` / `--lazy` / `--preserve-root`).
- **Unified lazy workspace (`gs init --lazy`)**: mounts the slice via kext-less local NFSv3 on macOS or FUSE 3 on Linux (see [30_lazy_workspaces.md](30_lazy_workspaces.md)). Directory listings and file contents load on demand (no separate `--lazy-tree` flag) with tree-walk readahead and a shared object cache. Local edits stay in the workspace's local overlay until `gs push` (or `gs create` / `gs modify`). A single background supervisor (`gs mountd`) serves all lazy workspaces for the user and exits when the last is unmounted. `gs mount`, `gs unmount`, and `gs fetch` manage lazy mounts; `gs restore` drops local edits in both eager and lazy workspaces.

Workspace metadata under `.gs/`:

```text
.gs/
  slice.json          # bound slice ref, slice_id, layout, root_prefix, definition hash
  state.json          # base commit, active changeset/stack state
  base_snapshot.json  # hydrated file manifest for the base commit
  stat_cache.json     # path -> (size, mtime, mode, content_hash) to skip rehashing unchanged files
  conflicts.json      # present only while sync conflicts are unresolved
  ancestor-guides/    # read-only (0444) AGENTS.md / CLAUDE.md inherited from parent folders of nested slices
```

When a slice's `included_paths` are nested under parent folders (e.g., `//acme/payments/checkout`), `gs init` best-effort reads ancestor `AGENTS.md` and `CLAUDE.md` files via `RepositoryService.ReadFile` (skipping `NotFound` / `PermissionDenied`, with zero extra RPCs for root-level slices), materializes them read-only (`0444`) under `.gs/ancestor-guides/<relpath>`, and refreshes them on `gs sync`.

`gs workspace agent-setup` parses `.gitslice/config.yaml` (`agent:` section; validated by `gs validate`) and projects `ignore` globs and MCP hints into `.claude/settings.json` while preserving existing user settings, and symlinks configured `skills` into the selected coding agent harness directories (`claude`, `codex`, `agy`, `opencode`, `pi`, or `all`). Supports `--dry-run` and `--json`.

Auth credentials are never written under `.gs/`.

### 5.2 Global Object Cache & `UploadBlobs` Batching

All workspaces and lazy mounts for a local user share a content-addressed object cache (`~/.cache/gitslice/objects/sha256/<2>/<2>/<digest>`, overridable via `GITSLICE_CACHE_DIR` / `GS_CLIENT_CACHE_DIR`). `gs cache stats` and `gs cache prune [--max-size SIZE] [--older-than DURATION] [--dry-run]` inspect and LRU-evict unpinned entries above `GITSLICE_CACHE_MAX_BYTES` / `GS_CACHE_MAX` (default 10 GiB) using CoW/hardlink-safe `os.Remove` while preserving pinned objects (sync conflicts, active lazy mounts) and in-progress `.tmp`/`.partial` files. Warm build-cache mounts declared in `.gitslice/config.yaml` (`cache:` section) are managed via `gs init --warm-cache` and `gs cache mount|push|list|delete` ([45_warm_build_cache_and_gc.md](45_warm_build_cache_and_gc.md)).

When scanning and uploading workspace edits (`gs push`, `gs create`, `gs modify`, `gs fs upload`):

1. **Stat cache**: `.gs/stat_cache.json` records each path's size, mtime, mode, and SHA-256 content hash so unchanged files are not re-read on every scan (see [28_benchmarks.md](28_benchmarks.md)).
2. **Bounded hashing**: changed files are hashed with a bounded worker pool into the global object cache.
3. **Batch availability check**: `BlobService.GetBlobStatus` checks which content hashes the server already has for the slice.
4. **Batched & streaming upload** (`cli/internal/transfer/upload.go`): missing small blobs are grouped into gzip-compressed `BlobService.UploadBlobs` batches (up to 256 blobs or 4 MiB per call) and uploaded concurrently (default `min(max(4, 2*NumCPU), 16)` workers). Blobs larger than the stream threshold use `BlobService.UploadBlobStream`. If a server returns `Unimplemented` for `UploadBlobs`, the CLI falls back transparently to individual `UploadBlob` calls.

### 5.3 Workspace Sync (`gs sync`) & Automatic Draft Overlap Warnings

`gs sync` advances the workspace to the latest accepted `refs/accounts/<account>/main` head (or restacks the workspace's dependency tree via `ChangesetStackService.Restack` when an active draft changeset is part of a dependency tree).

Sync compares base `B`, local `L`, and remote `R`, defaulting to `--merge line` (with `manual`, `ours`, and `theirs` also supported) and applying `.gitslice/config.yaml` (`merge:` rules, including local `merge: regenerate` commands unless `--no-regenerate` is passed; see [07_conflict_resolution.md](07_conflict_resolution.md#75-per-folder-merge-policies--hot-file-rules-gitsliceconfigyaml-merge)):

- Non-conflicting remote updates are applied in place; non-conflicting local edits are preserved; non-overlapping text edits are three-way merged.
- Remaining conflicts are materialized (conflict markers for text files, preserved local content plus side metadata in `.gs/conflicts.json` for binary/delete-modify/directory conflicts) and `gs sync` exits with code `3`.
- When an active draft changeset exists, `gs sync` records a new sync/rebase revision on the server (marked as a `conflict` patchset if unresolved conflicts remain). After resolving conflicts locally, `gs push` creates a clean revision and clears `.gs/conflicts.json`.
- **Automatic peer draft overlap warnings**: `gs status`, `gs diff`, `gs sync`, and `gs push` automatically query open draft changesets on the slice (`ChangesetService.ListChangesets`) and warn non-blockingly whenever local edits overlap another author's open draft (replacing manual `gs intent`).

## 6. Slice Commands (`gs slice`)

```bash
gs slice create <slice|account/slice> [--include //account/path] [--visibility private|public] \
  [--required-approvals n] [--required-human-approvals n] \
  [--approvers @account/group] [--description text]
gs slice list [account] [--shared] [--archived]
gs slice info <slice|account/slice>
gs slice paths <slice|account/slice>
gs slice history <slice|account/slice> [--page-size n]
gs slice update <slice|account/slice> [--include ...] [--visibility private|public] \
  [--required-approvals n] [--required-human-approvals n] \
  [--approvers @account/group] [--description text] \
  [--merge-on-submit on|off]
gs slice set-runner <slice|account/slice> <runner-id> [--add|--remove]
gs slice secret set|rm|ls <slice|account/slice> ...
gs slice member ...
gs slice mirror ...
gs slice rename <slice|account/slice> <new-name>
gs slice archive <slice|account/slice>
gs slice unarchive <slice|account/slice>
gs slice delete <slice|account/slice> --yes
```

- Visibility is `private` (default) or `public`.
- If `--include` is omitted on create, it defaults to `//<account>/<slice>` (or `//<account>` for the reserved `home` slice).
- Slice lifecycle operations (`rename`, `archive`, `unarchive`, `delete`) are specified in [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md) (`gs slice rename` inside a workspace also updates `.gs/slice.json`); outbound/follower Git mirrors (`gs slice mirror`) are in [35_git_mirrors.md](35_git_mirrors.md).

## 7. Changeset & Dependency Commands

Top-level verbs are the primary day-to-day workflow (`gs push`, `gs land`, `gs stack`, `gs deps`, `gs update-dependents`, `gs switch`, `gs up`, `gs down`, `gs top`, `gs bottom`, `gs move`, `gs reorder`, `gs insert`, `gs detach`), complemented by `gs cs` subcommands for inspection, editing metadata, collaboration, approval, and administration (with `gs create`, `gs modify`, and `gs submit` kept as compatibility aliases):

```bash
gs cs list [--slice <slice>] [--status all|draft|pending_publish|submitted|abandoned] [--limit n]
gs cs show [changeset]
gs cs status [changeset] [--watch] [--watch-timeout 5m]
gs cs link [changeset]
gs cs explain [changeset]
gs cs versions [changeset]           # alias: patchsets
gs cs edit [changeset] [--title <title>] [--description <text> | --description-file <path>]
gs cs approve <changeset>
gs cs checks [changeset]             # list snapshotted check requirements, verdicts, and evidence
gs cs check [changeset] <check-key> --status pass|fail | --override --reason "..."
gs cs allow-secrets [changeset]      # allow secret injection for an untrusted/contributor patchset
gs cs approve-ci [changeset]         # approve secretless CI execution for an untrusted/contributor patchset
gs cs collaborators ...
gs cs handoff ...
gs cs abandon [changeset] [--reason <reason>]
```

(`gs cs create`, `gs cs update`, `gs cs submit`, and `gs cs diff` also remain available under `gs cs`.)

### 7.1 Changeset Display IDs (`ShortChangesetID`) & Revision Labels (`v1`, `v2`)

User-facing text output, web links, and Git push messages identify changesets by their **10-character hex prefix** (`model.ShortChangesetID`, i.e. the first 10 hex characters after `cs_`, such as `97048df407`). Revisions (patchsets) are displayed as `v1`, `v2`, … (and `<short-id>.<number>` when addressed explicitly). Single-changeset workspaces omit redundant `dependencies: stk_*` / `stack: stk_*` lines until a second stacked changeset exists.

- Canonical `cs_...` and `ps_...` IDs remain API/storage identifiers and are accepted anywhere a changeset or patchset selector is expected.
- Every command that creates or lands a changeset prints the short changeset ID and its web link (`view: https://gitslice.io/cs/<short-id>`). When a commit is created, the commit ID is printed separately and labelled as a commit, not a changeset ID.
- `gs cs link` and server changeset lookups also resolve a landed commit's ID (full or 12-char prefix) to the changeset that landed it.

### 7.2 `gs push` and Queue-First `gs land` Behavior

- **Unified `gs push`**: creates a new changeset (`v1`) when no active changeset is checked out, or pushes a new revision (`v2`, `v3`, …) onto the active changeset and restacks dependents. Fails fast before blob upload with a structured `conflict_markers` error if edited text files contain complete column-0 VCS conflict marker blocks (`cli/internal/worktree/conflicts.go`; pass `--allow-conflict-markers` on `gs push` / `gs create` / `gs modify` / `gs cs create` / `gs cs update` for intentional test fixtures), and automatically abandons empty `v0` drafts if initial patchset upload fails. Pass `--new` to stack a new child changeset onto the active draft, `--land` to enqueue landing immediately, or `--if-changed` to exit 0 cleanly when there are no pending edits.
- **Queue-first `gs land`**: pushes dirty local edits first (unless `--no-push`), optionally reruns failed checks (`--retry-failed`), then calls `ChangesetService.EnqueueLand` so the SQL-backed `LandQueue` lands the changeset onto `refs/accounts/<account>/main` as soon as required checks and approvals turn green. Fast enqueue (`--no-watch`) is the default; passing `--wait` or an explicit `--watch-timeout` (e.g. `--watch-timeout 25m`) blocks with live check progress and failing-check log tails until `landed` or `evicted` (and fails fast after a 30s settle window with remediation commands when no checks are running/queued and only static manual blockers remain, matching `gs create --submit` UX). Also supports `--status` / `--list` / `--cancel` for queue management, `--auto-merge`, `--override-check` / `--override-reason` for account admins, and graceful fallback to `SubmitChangeset` on older servers. For flaky-check recovery, `gs workflow rerun [--changeset <id>] (--failed | <check-or-workflow>) --reland [--wait]` (alias `gs wf rerun`) reruns failed checks by name without requiring `run_...` IDs or a local workspace and re-enqueues landing automatically.
- **Compatibility aliases (`gs create`, `gs modify`, `gs submit`)**: remain supported for existing scripts and workflow hooks (`gs submit` watches by default and accepts `--wait`, `--no-watch`, and `--watch-timeout`).
- **Dependent changesets**: see [15_stacked_changesets.md](15_stacked_changesets.md) for the full base/dependent workflow (`--new`, `--base`, `--root`, `--sibling`, `gs stack`, `gs deps`, `gs update-dependents`, `gs move`, `gs reorder`, `gs insert`, `gs detach`).

## 8. Remote Files (`gs fs`, `gs shell`) & Import (`gs import`)

### 8.1 `gs fs`

```bash
gs fs ls [remote-path]
gs fs cat <depot-path>
gs fs mkdir <depot-path>
gs fs touch <depot-path>
gs fs write <depot-path> (--text <text> | --stdin)
gs fs upload <local-path> <remote-depot-path> [--recursive] [--concurrency n]
gs fs mv <old-depot-path> <new-depot-path>
gs fs rm <depot-path>
```

`gs fs` operates on canonical depot paths (`//account/path`, with single-slash `/account/path` accepted as an alias) in the signed-in user's personal home slice. Each mutation creates and submits a changeset immediately; `--no-submit` leaves the changeset open for review. Deleting the last file under a directory also removes the now-empty directory and any emptied ancestors.

### 8.2 `gs shell`

```bash
gs shell [--slice <slice|account/slice>] [--commit <commit-id>]
```

Interactive shell for inspecting and making single-file edits against server-side files (`pwd`, `ls`, `cd`, `cat`, `stat`, `mkdir`, `write`, `touch`, `mv`, `rm`, `ref`, `help`, `exit`/`quit`). Runs without a local workspace, defaults to the workspace slice or personal home slice, and is read-only when pinned with `--commit`.

### 8.3 `gs import`

```bash
gs import <source> --mount //account/path [--slice <slice>] [--mode shallow|deep] [--deep] [--max-commits n] [--resume] [--retries n] [--follow]
gs import sync <slice|mount> [--dry-run] [--source <url>] [--follow] [--cache-dir <dir>] [--no-cache]
```

Server-side and local batched Git repository import (`shallow` imports `HEAD` as one commit; `deep` replays commits chronologically using tree diffs). Accepts URLs, SSH sources, local paths, or GitHub `owner/repo` shorthand. Streams progress to stderr in text mode, supports automatic reconnect/resume (`--retries`), and incrementally syncs existing imports with `gs import sync`.

## 9. History, Blame, and Diff (`gs log`, `gs show`, `gs diff`, `gs blame`)

```bash
gs log [-- <path>] [--slice <slice>] [--limit 20] [--page-token <t>] [--follow|--no-follow-moves] [--all] [--full] [--oneline] [--name-only] [--stat] [-p]
gs show <commit-id-or-prefix|changeset> [--full] [--name-only] [--stat] [-p] [-U n]
gs diff [commit] [commit] [--from <ps> --to <ps>] [--name-only] [--stat] [-U n]
gs blame <path> [--lines start,end] [--slice <slice>]
```

- Native commit IDs (`sha256:<hex>`) are displayed as 12-char hex prefixes by default (`--full` prints canonical IDs). Prefixes of at least 8 hex characters are resolved server-side within the caller's authorized scope.
- `gs log` defaults to the workspace slice (or personal home slice outside a workspace; `--all` lists all readable history). For a single path, move-following is on by default (`--no-follow-moves` requests literal path history). Each commit entry names the changeset (`ShortChangesetID`) that landed it.
- `gs show` accepts either a commit ID/prefix or a changeset ID/handle (falling back to changeset lookup if no commit matches or the ID starts with `cs_`).
- `gs diff` with no arguments diffs local workspace edits against the base snapshot; with `--from`/`--to` diffs server-side patchsets; with 1 or 2 commit args diffs a commit against its parent or two commits against each other.
- `gs blame` returns line-level commit and changeset attribution following moves (see [27_blame.md](27_blame.md)).

## 10. Diagnostic, Integration, and System Commands

### 10.1 RPC Escape Hatch (`gs rpc`)

```bash
gs rpc list
gs rpc call <service>/<method> ['{...}' | --request '{...}'] [--server <addr>] [--unauthenticated]
```

`gs rpc` uses protobuf descriptors linked into the CLI to list and invoke generated core gRPC methods with protojson request bodies. `gs rpc call` supports both **unary** and **server-streaming** RPCs: a server-streaming RPC prints one JSON object per line (NDJSON) as messages arrive. Client-streaming and bidirectional-streaming RPCs remain out of scope for the generic escape hatch.

### 10.2 Browser Handoff (`gs browse`)

```bash
gs browse [account/slice | //account/path | workspace/path | run_... | web-page] [--path <path>] [--web-url <url>] [--print]
```

`gs browse` resolves a target (current workspace slice, `account/slice`, canonical `//account/path`, workspace-relative path, bare workflow run IDs `run_...`, or web page such as `cs/<id>`, `runs/<id>`, `slices/...`, `doc/...`, `claims`, `changesets`) and opens it in the browser (or prints the URL with `--print`). `--path` opens a specific file or directory inside a slice.

When signed in, `gs browse` validates targets against the server before opening or printing:

- Slice and `--path` targets are checked for existence; private slices emit a warning on stderr noting that only signed-in members can open the link.
- `cs/<id>` targets verify the changeset exists and resolve landed commit IDs to the corresponding changeset URL.
- `runs/<id>` and bare `run_...` IDs open `/runs/<id>` (matching the clickable `view:` links and JSON `web_url` fields printed by `gs workflow run`, `gs workflow show`, and `gs workflow rerun`).

### 10.3 MCP Server (`gs mcp` & Hosted `/mcp`)

```bash
gs mcp [--slice account/slice]
```

Stdio Model Context Protocol server (JSON-RPC 2.0, protocol versions `2025-06-18`, `2025-03-26`, `2024-11-05`) — and mirrored remotely as a stateless Streamable HTTP endpoint at `POST https://gitslice.io/mcp` (see [03_core_api.md](03_core_api.md)) — exposing `read_file`, `list_directory`, `codebase_map`, `search_code`, `find_symbols`, `go_to_definition`, `symbol_hover`, `find_references`, `changeset_impact`, `code_map`, `search`, `history`, `blame`, `create_changeset`, `update_changeset`, `validate_changeset`, `get_changeset` (enriched with `check_verdicts`), `land_changeset`, `submit_changeset`, `get_stack`, `restack`, `submit_stack`, and 7 safety-gated workflow tools (`list_workflows`, `list_runs`, `get_run`, `get_run_logs`, `trigger_workflow`, `rerun`, `cancel_run`, enforcing typed `InputSpec` validation, explicit `idempotency_key` deduplication, server-verified `require_human`, and two-step `confirm_token` verification for destructive or privileged operations) so MCP-capable agents can map, search, inspect symbols, operate workflows, and edit slices at exact commits without a local workspace.

### 10.4 Agent Onboarding (`gs onboard`, `gs skill`, Workspace Orientation & Remediation)

- **`gs onboard --email <owner-email> | --join <gsi_...> [--slice <account>/<slice>] [--role writer] [--install-skill] [--json]`**: idempotent one-shot agent bootstrap that reuses an existing authenticated identity (unless `--join` is passed), auto-derives a username if omitted, checks slice access, optionally installs `SKILL.md`, and returns structured handoff instructions (using an opaque `?claim=<subject_id>` `claim_url` rather than exposing owner emails in URLs, plus `human_handoff_message` and `next_commands`).
- **`gs skill print | install [--target auto|agents|claude|gemini|cursor|codex|<path>] [--project]`**: fetches the canonical Agent Skill directly from `<web-url>/SKILL.md` (`https://gitslice.io/SKILL.md`) and installs it into detected harness directories (also supported via `install.sh --with-skill` / `GS_INSTALL_SKILL=1`).
- **Workspace orientation & remediation:** `gs init` scans hydrated root paths for `AGENTS.md`/`CLAUDE.md`/`GEMINI.md` and reports them alongside projected paths (`found agent guide: ...` and `agent_guides` in `--json`). Structured CLI and MCP errors (`cli/errors.go`) include machine-readable `remediation_command` and `remediation_url` fields.
- **`gs schema [command...]`**: emits the machine-readable command and output schema (full catalog or scoped to a command family).

### 10.5 Doctor (`gs doctor`), Upgrade (`gs upgrade`), Version, Feedback, Completion

- `gs doctor [account/slice] [--json]`: checks version, config, server gRPC health & latency, auth token kind/validity, workspace conflict/staleness state, FUSE availability, and slice visibility/access. Exits `1` if any check fails.
- `gs upgrade [--check] [--version <tag>] [--force] [--path <gs>]`: downloads release archives from `https://gitslice.io/releases/`, verifies SHA-256 checksums, smoke-tests `gs version --json`, and atomically swaps the binary. Daily background release checks print a one-line notice on stderr when a newer version is available (skipped for `--json`, `--quiet`, source builds, and `GS_NO_UPDATE_CHECK=1`).
- `gs version [--json]`: prints version, commit, build date, Go version, and dirty state.
- `gs feedback [message] [--title ...] [--category bug|idea|docs|other] [--context k=v] [--attach-friction] [--slice account/slice] [--stdin] | list [--mine] [--status all] | resolve <number-or-id> --note "..." [--reopen]`: creates, lists, and resolves product feedback as slice issues on `gitslice/gitslice` (labeled `feedback` + category, overridable via `--slice` or `GITSLICE_FEEDBACK_SLICE`) with automatic `gs_version`/`os`/`arch`/`workspace` context and optional sanitized friction signals (`IssueService` in [03_core_api.md](03_core_api.md)).
- `gs completion bash|zsh|fish|powershell`: Cobra shell completion with dynamic server-backed completion (3s timeout) for changeset and slice arguments.

### 10.6 Per-User GitHub Identity (`gs auth github`) & Native Local Hooks (`gs hooks`)

- **`gs auth github [--from-gh | --token TOKEN | --token-stdin | --status | --delete] [--host github.com]`**: links, inspects, or disconnects a user's encrypted, host-bound GitHub personal access token for per-user PR attribution on mirrored slices (`--pr-identity` / `--require-user-identity` on `gs slice mirror set`; see [35_git_mirrors.md](35_git_mirrors.md)).
- **`gs hooks status | trust [--slice <account/slice>] | untrust [--slice <account/slice>] | run [pre-create|pre-modify|commit-msg]`**: manages local workspace hooks defined under `hooks:` in `version: 2` `.gitslice/config.yaml` (validated by `gs validate`, `contracts/hooks`, `proto/config/v2/`).
  - Hooks are always loaded from the workspace's **landed base snapshot** (never unreviewed local working-tree edits) and never run until explicitly opted in per workspace via `gs hooks trust` (stored by canonical workspace root + SHA-256 hash in `trusted_hooks.json`).
  - Matching trusted hooks run during `gs push` (and compatibility aliases `gs create` / `gs modify`) with `GS_HOOK_EVENT`, `GS_HOOK_NAME`, `GS_WORKSPACE_ROOT`, `GS_CHANGED_FILES`, and `GS_MESSAGE`.
  - Hooks with `autofix: true` trigger an automatic edit re-scan after exiting 0 so formatted files are included in the uploaded revision. Pass `--no-verify` on `gs push` / `gs create` / `gs modify` to bypass local hooks.

## 11. Output Formatting, Help Topics, and Exit Codes

- Text output is human-oriented; `--json` / `--format json` emits stable JSON on stdout while progress, warnings, and errors go to stderr.
- `--json=field,field` projects top-level fields; `--jq <expr>` filters JSON; `--template <tmpl>` formats with Go `text/template` (including a `json` helper).
- Long operations show live progress on stderr (rewriting a line on TTYs, printing every 5s on non-TTYs; suppressed by `--json` and `--quiet`).
- `gs help` provides topic pages: `environment`, `formatting`, `exit-codes`, `paths`, `slices`.

Stable exit codes:

```text
0  success
1  general command failure
2  command canceled
3  gs sync left files with unresolved conflict markers
4  authentication missing, invalid, or rejected by the server
```

## 12. Future Work

The following commands and capabilities are planned or deferred and are **not** part of the currently implemented CLI:

- **Local operation log & undo (`gs op log|show|undo|restore`)**: durable local operation log for workspaces.
- **History-rewriting & conflict helpers (`gs split`, `gs squash`, `gs rebase`, `gs describe`, `gs resolve`, `gs diff --conflicts`)**: dedicated commands beyond `gs sync`, `gs push`, `gs cs edit`, and dependency-tree operations.
- **Structured query language**: revset/fileset filter expressions such as `gs cs list -r 'touches(//acme/payment/**)'` or `gs diff -f '//acme/payment/**/*.go'`.
- **Workspace helpers**: `gs workspace status`, `gs workspace dehydrate`, `gs workspace root`.
- **Filesystem watcher & background pre-upload**: continuous daemon/CLI watching for pre-uploading blobs during edits (see `design/archive/18_agent_workspace_preupload.md`).
