---
name: gs-cli
description: Operate and automate the Gitslice `gs` CLI. Use when an agent needs to inspect auth, context, config, slices, server files, one-slice workspaces, status, diffs, native commit history, changesets, dependent changesets, structured CLI output, diagnostic RPC calls, or `gs` command failures.
---

# Gitslice `gs` CLI

## Core Rules

Use `gs` as a Gitslice-native CLI, not as a Git wrapper. Preserve these invariants while operating or scripting it:

- Treat workspaces as lightweight, disposable per-task checkouts bound to exactly one slice.
- Always create a fresh workspace directory (`gs init <slice> <dir>`, or `--lazy` for huge slices) for each new task instead of reusing an existing checkout; delete it with `gs workspace delete <dir>` once everything has landed.
- Create multiple workspaces in parallel—even targeting the same slice—when working on independent tasks concurrently (use `gs -C <dir>` to address each workspace cleanly).
- Use canonical account-rooted server paths such as `/nic/notes/readme.md`.
- Expect workspace files to materialize below the workspace root as `nic/notes/readme.md`.
- Create another workspace when work belongs to another slice.
- Let server-side submit validation be authoritative; do not bypass it with direct storage writes.
- Prefer current command behavior from `gs schema` over older design examples when they disagree.

For automation, use `--json`, `--jq`, `--template`, `--non-interactive`, and `--no-color` instead of parsing human text. Diagnostics and progress go to stderr. In JSON mode, failures use:

```json
{
  "error": {
    "code": "stable_snake_case_code",
    "message": "human-readable message",
    "hint": "optional next action",
    "retriable": false
  }
}
```

A dropped connection is retried only for calls that give the same result when repeated: reads, validation and content uploads, three tries in all. When that still fails, the error is `server_unavailable` with `retriable: true` and nothing changed. For anything that writes (creating a changeset, a stack entry, a submit) gs does not retry: the error is `connection_dropped` with `retriable: false`, because the server may have applied the change before the connection dropped. Check what exists (`gs status`, `gs cs list`) before running the command again, so the change is not made twice.

Never print or summarize bearer tokens unless the user explicitly needs a secret-bearing command. Use `gs auth status` for non-secret auth inspection; reserve `gs auth token` for scripts that truly need the token.

## Orientation

Find the executable first:

```bash
command -v gs
./bin/gs version --json
go run ./cmd/gs version --json
```

Then inspect the local command contract:

```bash
gs schema
gs help environment
gs help formatting
gs help paths
gs help slices
gs auth status --json
gs context --json
```

Useful environment defaults:

- `GS_SERVER_ADDR`: gRPC endpoint. The built-in default is the production API
  at `api.gitslice.io:443`; staging and local development should override it
  explicitly (local commonly uses `127.0.0.1:50051`).
- `GS_WEB_URL`: web UI base for `gs browse`.
- `GS_GATEWAY_URL`: HTTP JSON gateway base.
- `GS_CLIENT_CACHE_DIR`: shared content-addressed object cache root.
- `GS_CACHE_MAX`: how large the object cache may grow before gs prunes the least recently used content (default `10G`; `off` never prunes). `gs cache status` shows its size; `gs cache prune [--max 2G] [--dry-run]` prunes now. Checkpoints, sync conflicts and anything used in the last six hours are never pruned.
- `NO_COLOR=1` or `TERM=dumb`: disable color and interactive shell headers.

The user config normally lives at `~/.gitslice/config.json`. Workspace metadata lives under `.gs/` and must not contain auth tokens.

## Scriptable Patterns

Use structured output fields from `gs schema`:

```bash
gs status --json
gs context --json=server_addr,active_slice,active_slice_source
gs auth status --jq '{signed_in, server: .server_addr, reason}'
gs version --template '{{.version}} {{.go_version}}'
```

When a command may prompt, pass enough flags to make it deterministic and add `--non-interactive`:

```bash
gs create --message "update notes" --all --non-interactive --json
gs submit --no-watch --non-interactive --json
```

If a command fails, inspect stderr in JSON mode and follow `error.hint`. Baseline exit codes are `0` success, `1` general failure, `2` canceled, `3` `gs sync` left conflict markers to resolve, and `4` authentication failure.

## Auth And Context

Start with:

```bash
gs auth status --json
gs context --json
gs config list --json
```

If auth is missing or invalid, prefer the active project's documented login path. Current CLI builds expose `gs auth login` with Clerk-oriented flags:

```bash
gs auth login --server 127.0.0.1:50051
gs auth login --clerk-token - --server 127.0.0.1:50051
```

An agent with no human available to sign in can register itself, when the server enables agent sign-up. This creates the agent's own personal account and saves a long-lived API key as the CLI credential. The human who owns `--email` can later claim co-ownership:

```bash
gs auth register-agent --username release-bot --email owner@example.com --server 127.0.0.1:50051
```

An API key is shown once, so a lost one cannot be read back. It is replaced: the human who claimed the agent (`gs claims accept <agent-subject-id>`) runs `gs auth keys create --agent release-bot` (the key is the only thing printed on stdout), hands it to the agent privately, the agent runs `printf %s "$KEY" | gs auth use-key`, and the human then runs `gs auth keys revoke <key-id> --agent release-bot` for the lost key (`gs auth keys list --agent release-bot` shows the ids and when each was last used). An agent that still has a working key can rotate it the same way with no `--agent`. A human who has not claimed the agent gets `agent_not_found`.

To share a link, use `gs browse --print <account:slice | /account/path | workspace-path>` rather than hand-building URLs: it maps to the web app's real `/slices/<account>/<slice>?path=` route, checks that the slice and path exist, and warns on stderr when the slice is private.

Keep gs current with `gs upgrade` (`gs upgrade --check` only reports whether a newer release exists). Once a day gs also prints a one-line notice on stderr when a newer release is out (not with `--json` or `--quiet`; `GS_NO_UPDATE_CHECK=1` turns it off). It downloads the release for this platform from `https://gitslice.io/releases`, verifies its checksum, and replaces the running gs only if the new one starts and reports the expected version.

To share a changeset, use the `view:` link that `gs create`, `gs cs update` and `gs submit` print, `changeset_url` from their `--json` output, or `gs cs link [<changeset>]`, which checks that the changeset exists first. Do not build `/cs/...` URLs yourself, and never from a commit id: `gs submit` also reports the native commit the changeset landed as (`landed as commit sha256:...`, `commit_id` in JSON), and a commit id is not a changeset id, so `/cs/<commit>` is a dead link. `gs cs link` refuses commit ids.

A human signed in with that verified email lists and accepts pending agents with `gs claims list` and `gs claims accept <agent-subject-id>`. Accepting makes them a co-owner; the agent keeps its access.

For local tests, fixtures may write `~/.gitslice/config.json` directly with a service token; do that only inside test harnesses or when the user explicitly asks for test setup.

Use `gs context --json` before workspace-sensitive operations. It reports the cwd, config path, signed-in subject, nearest workspace, active slice, and source of that slice resolution.

## Importing Git History

`gs import <git-url> --mount /acme/project --deep` copies a repository with its full history into a path of your account, one commit at a time. It is safe to interrupt and to run again: published commits are skipped (`--resume`, on by default). On a flaky connection it reconnects by itself with backoff (`--retries`, default 8 attempts in a row without progress). The server keeps its clone of the repository between attempts and finishes the commit it is publishing even if your connection drops, so a run again continues at the next commit. A commit that only moves files uploads nothing.

## Server Files

Use `gs fs` for direct reads and small mutations in the signed-in user's home slice. Paths must be absolute server paths and must stay under the signed-in account root:

```bash
gs fs ls /nic --json
gs fs cat /nic/notes/readme.md --json
gs fs mkdir /nic/notes --json
gs fs write /nic/notes/readme.md --text "hello" --json
gs fs write /nic/notes/readme.md --stdin --json
gs fs upload ./notes /nic/notes --recursive --json
gs fs mv /nic/notes/readme.md /nic/notes/today.md --json
gs fs rm /nic/notes/today.md --json
```

Use `gs shell` for exploratory server-side browsing. It is text-only; run it with `--no-color` and piped input for repeatable output:

```bash
printf 'pwd\nls\nstat /nic/notes\nquit\n' | gs shell --slice nic/home --no-color
```

`gs shell --commit <commit-id>` pins inspection to a commit and is read-only. Mutating shell commands without `--commit` create and submit changesets behind the scenes, so prefer explicit `gs fs` or workspace flows when an auditable operation sequence matters.

## Workspaces

Initialize a workspace only in an empty directory:

```bash
mkdir work-notes
cd work-notes
gs init nic/home --json
gs status --json
```

`gs status` and `gs diff --stat` label each changed path `added`, `modified`, `deleted` or `renamed`, with the lines it adds and removes (`changes` in the JSON; lines are counted from content already on this machine). Both work without the server: offline they list the workspace's own edits, with the dependency tree as last seen, and say `offline`. `gs status` does the same when the server refuses you (no write access to the slice, or signed out) and says `local` (`local_only` in JSON); `gs status --local` never asks the server. Paths are slice paths (`/acme/app/x.go`); `gs status --relative` prints them relative to the current directory instead.

To work in a large slice without checking it all out, mount it lazily (Linux and macOS with FUSE). The listing arrives in seconds (2.6 s for 4,500 files, cold), and a file's content is fetched on first read, with the small files beside it; each first read is a server round trip. A walk of the whole tree (`rg`, `grep -r`, a build) is noticed and the files ahead of it are fetched first (`GS_READAHEAD=off` turns that off); for work you know reads everything, `gs fetch` first is still fastest. Edit with any tool: edits stay in the workspace's local layer, on this machine, until `gs create` or `gs modify` uploads them.

```bash
gs init --lazy acme/payment ~/w/payment   # creates and mounts it. gs unmount ~/w/payment; gs mount ~/w/payment again after that or a reboot; gs mount list | status | discard
cd ~/w/payment/acme/payment
gs status; gs diff                      # as in a gs init workspace; nothing is uploaded
gs restore path/to/file                 # drop a local edit (or --all)
gs checkpoint -m "before the refactor"  # save the edits on this machine; also automatic before sync/switch/restore/rewind
gs rewind                               # back to the newest checkpoint that differs (gs rewind <n> for one); undoable
gs fork <n> ../try-b                    # a second lazy workspace showing checkpoint n, to try another way
gs workspace delete ~/w/payment         # done with it: unmount and delete (a checkout's directory too); refuses while edits no changeset holds remain (--force discards them)
gs create --all --message "..." --submit
gs sync                                 # moves the base; the server sends only what changed since the listing you have
gs fetch                                # fetch everything now, for offline work or a build
```

Every workspace command works in a mount: `gs sync`, `gs submit`, and switching changesets (`gs switch`, `gs up`, `gs down`) move the mount's layers without rewriting or fetching files; a changeset's files are fetched when something reads them. `gs init --lazy --prefetch 'acme/payment/**/*.go' <slice> <dir>` fetches matching files in the background. One background process serves all your lazy workspaces and exits when the last is unmounted. The directory must be empty and outside any other workspace.

Workspace-aware commands discover `.gs/` by walking up from subdirectories. Keep edits under the materialized path for the bound slice. For a slice that includes `/acme/payment`, edit files under `acme/payment/...` inside the workspace.

Run commands from inside the workspace you made, not from a copy of it. A directory that has its own `.gs/` is another workspace: `gs create` and `gs status` skip it with a warning, and `.gs/` at any depth is never committed. A file's path in a changeset is its path in the workspace; nothing re-bases paths (`--root` starts a new dependency tree, it does not change paths).

## Concurrent Agent Workspaces

For concurrent agent work, treat a local `gs` workspace as a disposable per-task checkout bound to one slice. Do not let two active jobs mutate the same workspace directory, `.gs/` metadata, or active changeset state at the same time.

Use this pattern:

```bash
run_root="${TMPDIR:-/tmp}/gitslice-agent/${USER:-agent}/$(date +%Y%m%d%H%M%S)-$$"
task_dir="$run_root/acme-payment-task-1"
gs init acme/payment "$task_dir" --json   # creates the directory, which must be empty
gs -C "$task_dir" context --json          # -C <dir> runs any gs command as if started in <dir>, like git -C
```

Guidelines:

- Allocate one workspace directory per logical task, even when two tasks target the same slice.
- Use separate workspaces for separate slices; a workspace cannot be rebound or expanded to another slice.
- Keep concurrent task directories outside the source repo unless the user asks for artifacts in-repo.
- Use stable task names in paths so logs and failures are traceable.
- Always `cd` into the intended workspace, then run `gs context --json` before mutating.
- Pass `--json --non-interactive --no-color` on scripted commands.
- Let workspaces share the global object cache; do not make cache isolation part of correctness.
- Set `GS_CLIENT_CACHE_DIR` only when tests need isolation from the user's normal cache.
- Clean up disposable workspaces only after capturing command output, changed paths, changeset ids, and any failure diagnostics the user needs.

If multiple agents need to contribute to one review, have each agent create its own changeset or dependent changeset from its own workspace, then use `gs deps`, `gs update-dependents`, and `gs submit --with-dependencies` from a coordinating workspace. Avoid sharing one mutable active changeset across independent agents unless an external lock or orchestrator serializes `gs modify` and `gs submit`.

Normal workspace loop:

```bash
gs context --json
gs status --json
gs diff --name-only                     # gs diff, gs cs diff and gs show -p print 3 lines of context around each change; -U N changes it, --unified=-1 shows whole files
gs create --message "describe the change" --all --json
gs diff --stat
gs submit --json
gs status --json
```

To create and land in one step, use `gs create --message "describe the change" --all --submit --json`: it waits for required checks that have not reported (up to `--watch-timeout`, default 15m), submits, and waits for the changeset to land. If something else blocks it (a failing check, missing approvals), the changeset stays created, the command exits 1 with `submit_blocked`, and `submit.results[].blocked_reason` says why. When a required check failed, gs also prints the last 30 lines of its log on stderr. To look further:

```bash
gs check list [changeset]                # latest run of each check on the current patchset, with run ids
gs check logs [changeset] e2e            # a check's whole log, by name (or run id); --tail 50, --follow while it runs
gs check rerun [changeset] e2e           # run it again (needs write access)
```

A changeset has a one-line title (a commit subject, up to 200 characters) and a Markdown description; the commit's message is the title, a blank line, then the description. Put the summary in `--message` and the detail in `--description "..."` or `--description-file <path>`. A `--message` of several lines is split at the first line, so `--message "$(git log -1 --format=%B)"` also works. Change either while the changeset is a draft with `gs cs edit [changeset] [--title ...] [--description ...|--description-file ...]`; once it has landed its text is its commit's and cannot change. `gs cs show` and the MCP changeset tools print both.

Before it uploads, `gs create` lists the new directories that get 20 or more added files (on stderr). It asks before adding 100 or more files to one new directory when a person is at the terminal, and with no one to ask it refuses only when the files sit under the slice's own path a second time (`repeated_slice_path`, for example `/acme/app/acme/app/...`, a slice copied into itself). Pass `--yes` to go ahead anyway.

When nothing changed, `gs create` creates nothing and fails with `nothing_to_change`. In scheduled jobs (a daily sync), add `--if-changed`: an unchanged workspace is then a no-op that exits 0 (`{"created": false, "reason": "nothing_to_change"}` with `--json`), so `gs create --all --message "daily sync" --if-changed --submit` lands only real changes. `--allow-empty` creates an empty changeset on purpose.

Long uploads (`gs fs upload`, `gs create`), syncs and hydrates print progress lines on stderr; `--json` and `--quiet` keep stderr free of them.

Use `gs sync --json` before editing if the remote base may have advanced. Uncommitted edits with no changeset are merged with the new head in place when every file merges cleanly, after a copy of them is saved under `.gs/sync-backup/`; if the head conflicts with one, sync changes nothing and asks you to `gs create` first, so the conflicts are recorded on the changeset. A folder's `.gitslice/merge.yaml` can say how files that merge badly line by line are resolved when both sides changed them: `union` (line sets such as `go.sum`), `newest` (lockfiles, generated files) or `ours`, by glob (design/07 §7.5); it applies in `gs sync` and when the server restacks or merges on submit. Merge strategies are `line` (default), `manual`, `ours`, and `theirs`:

```bash
gs sync --merge line --json
```

If sync records conflicts, inspect `gs status --json`, then resolve conflict files in the workspace. In the current implementation, conflict-state cleanup still lives behind the hidden compatibility update command:

```bash
gs cs update --json
```

Use `gs modify --all --json` for normal patchset updates when no sync conflict state is present; `gs modify --all --submit` also waits for required checks and lands it, like `gs create --submit`. `-m` is short for `--message` on both.

## Changesets And Dependents

Use the current top-level changeset commands for new work:

```bash
gs create --message "base change" --all --json
gs create --message "dependent change" --base <changeset> --all --json
gs modify --all --json
gs deps --json
gs update-dependents --children --json
gs submit --json
gs submit <changeset> --with-dependencies --json
```

Navigation and restructuring commands:

```bash
gs switch <changeset>
gs up
gs down
gs top
gs bottom
gs move <changeset> --onto <base-or-root>
gs insert --base <changeset> --message "new base"
gs detach <changeset>
```

Use product language such as changeset, base changeset, dependent changeset, dependency tree, and update dependents. Avoid introducing "stack" as user-facing terminology even if internal fields still use names such as `stack_id`.

`gs cs` holds the changeset commands that have no top-level form: `gs cs list`, `gs cs show`, `gs cs status` (each check run, with its run id), `gs cs edit`, `gs cs link`. Prefer the top-level `gs create`, `gs modify` and `gs submit` for making and landing changesets.

## Slices

Inspect and manage slices with:

```bash
gs slice list --json
gs slice info nic/home --json
gs slice paths nic/home --json
gs slice create nic/tools --include /nic/tools --visibility private --json
gs slice update nic/tools --include /nic/tools --required-approvals 1 --json
gs slice update nic/tools --description "Mirror of example/tools; credit to its authors"   # shown on the slice page; "" clears
gs slice update nic/tools --merge-on-submit on   # a stale changeset is merged onto the latest base at submit (new patchset, CI reruns); overlapping edits are still refused
gs slice mirror set nic/tools --url https://github.com/nic/tools.git --token-secret GITHUB_MIRROR_TOKEN   # push every landing and tag to GitHub (owners/admins; token in a slice secret)
gs slice mirror nic/tools --json                # last push and error; `gs slice mirror push` pushes now, `rm` stops
gs slice delete nic/tools --yes --json
```

To rename, hide or retire a slice:

```bash
gs slice rename nic/tools utils --json     # the old name keeps resolving and stays reserved
gs slice archive nic/utils --json          # hidden from `gs slice list`, read-only; history stays
gs slice list nic --archived --json        # include archived slices
gs slice unarchive nic/utils --json
```

A renamed slice keeps its history, members, settings and changesets. Git URLs, `go get` paths and workspaces made under the old name keep working. `gs slice delete` also removes a slice that has changesets when none is open and its paths are covered by another slice or hold no files: the changesets stay (`history_kept` in the JSON), and the name stays reserved.

### CI daemon on any machine

A slice's checks (`.gitslice/checks.yaml`) run on its CI daemon. Any machine with `gs` and Docker or Podman can be one; checks that declare `image` or `build` need nothing else, and a `build` image is built once and reused until its Dockerfile or inputs change:

```bash
gs agent doctor --ci                       # what this machine is missing
gs agent install --ci --name my-ci         # a user service (systemd or launchd) that restarts itself
gs agent expose my-ci nic/tools            # let the slice's owners choose it
gs slice set-ci-daemon nic/tools <daemon-id>
gs slice set-ci-daemon nic/tools <other-daemon-id> --add   # a backup: runs go to the first one online
gs agent uninstall my-ci
```

`gs agent start --ci` runs one in the foreground instead. A checks-only daemon detaches after two idle minutes and waits on the server's doorbell, which wakes it when a check is queued (it polls once an hour as a safety net, and every 30 s where there is no doorbell; `--detach-after 0` stays connected), so it does not keep the server busy. Several `gs agent start` processes with the same name share the daemon's checks, each up to `GITSLICE_CHECK_CONCURRENCY` at once, and a check whose process dies is tried again. While a slice's CI daemon is offline its checks stay queued, and `gs submit --watch` says so.

An agent a daemon runs gets its own short-lived key for one slice and a `HOME` with no saved login, but it runs as the daemon's OS user and can read the daemon's saved login by its path. Sign the daemon in with a key limited to its slices (`gs auth keys create --slice <account/slice> --role writer`, then `gs auth use-key`), and for full isolation run it as its own OS user; `gs agent doctor` warns when it uses a full sign-in.

On macOS (Docker Desktop) a container check runs on an in-memory copy of the tree, not on the shared folder, so it can't write into your workspace (`gs ci` included) and `.gs/` is not copied. The copy is capped at `GITSLICE_CHECK_STAGE_SIZE` (default `4g`, such as `8g`); a tree that doesn't fit fails the check with that message instead of running it on part of the tree. `GITSLICE_CHECK_STAGE_WORKSPACE=0` turns the copy off, `=1` turns it on elsewhere.

If a command accepts a slice reference, prefer canonical `<account>/<slice>` in scripts. Bare slice slugs are CLI sugar and require a signed-in account. The reserved `home` slice covers `/account`, not `/account/home`.

## Organizations

Organization accounts hold slices that several people or agents share, such as
`/gitslice/...`. Anyone with a username, agents included, can create one and
becomes its owner (up to 20 each). Owners and admins invite others by username;
an invitation becomes a membership when the invitee accepts it:

```bash
gs account create-org acme-corp --json                       # you become its owner
gs account invite acme-corp bob --role writer --json         # owner|admin|writer|member|reader
gs account invitations --json                                # (as bob) your pending invitations
gs account accept acme-corp --json                           # (as bob) join
gs account members acme-corp --json
gs account set-member acme-corp bob --role admin --json      # change an existing member's role
gs account remove-member acme-corp bob --yes --json
```

Only owners invite or promote owners, and the last owner cannot be removed or
demoted. Writers can create and submit changesets in the organization's
slices; readers can only read them. `set-member` only changes the role of
someone who is already a member; new members are invited. `gs account use
acme-corp` makes the organization the default account for commands such as
`gs slice list`.

### Working With Another Agent

Share a slice with another agent or person by username; it takes effect at
once, without adding them to your account (design/26_slice_members.md):

```bash
gs slice share <you>/project <other-agent> --role writer --json   # reader|writer|admin
gs slice members <you>/project --json
gs slice unshare <you>/project <other-agent> --json
# the other agent
gs slice list --shared --json        # slices shared with it, and its role
gs auth status --json                # .memberships and .shared_slices: all its access at once
gs init <you>/project                # in an empty directory
gs slice leave <you>/project         # give it up
```

A slice covers only paths that hold files, so create `<you>/project` once
files exist under `/<you>/project` (or share `<you>/home`, which shares
everything you have). Files sit at their full path in the workspace
(`<you>/project/plan.md`). Roles apply to that slice only: readers read and
clone; writers also create, submit and approve changesets (which run the
slice's checks with its secrets, as an account writer's do); admins also
manage its members. The slice's paths, visibility, policy, CI
daemon and secrets stay with the account's owners and admins. A secret
belongs to the account and applies to folders and everything below them; a
check gets the secrets at the folder of the checks.yaml that defines it (`gs
secret create NAME --path /<account>/<folder>... < value`, `--path
/<account>` for the whole account, or `--slice <slice>` for a slice's
folders; `gs help secrets`).

Triggers (`gs help triggers`) live in `<folder>/.gitslice/triggers.yaml` and
fire for changes in that folder: an HTTP call, or a script on Cloudflare that
may report checks. `gs trigger runs --changeset <id>` and `gs trigger logs
<run-id>` show what ran; changes under `.gitslice/` need an owner's or admin's
approval.

To share read-only with everyone, make the slice public (`gs slice update
<account>/<slice> --visibility public`); anyone can then `gs init` or
git-clone it. For a team that owns many slices together, use an organization
(above).

## History And Diff

Use native commit inspection commands, not removed `gs commit ...` compatibility forms:

```bash
gs log --slice acme/payment -n 20 --json
gs log -- /acme/payment/app.go
gs blame app.go --json                          # who last changed each line, and in which changeset
gs blame app.go --lines 40,60
gs show <commit-or-changeset> --stat            # also supports --name-only, -p/--patch, --json
gs diff
gs diff --name-only
gs diff <commit-or-changeset> --stat
gs diff <old-commit> <new-commit> --stat
```

Commit prefixes are acceptable for interactive inspection, but scripts should keep full ids from JSON output when available.

`gs blame --json` returns `ranges` (`start_line`, `line_count`, `commit_id`) covering every line and `commits` with each commit's `summary`, `author`, `changeset_id` and `changeset_url`. It follows the file across moves; `truncated` means the history walk stopped before the file's first commit.

## Tags

Tags are immutable release names for a slice. Git clones of the slice see
them as `refs/tags/<name>`:

```bash
gs tag create v1.2.0 -m "release notes" --json         # tags the current head
gs tag create v1.2.1 --commit <commit-id> --slice acme/payment --json
gs tag list --json
```

Creating an existing tag again succeeds only for the same commit.

## MCP

`gs mcp --slice <account>/<slice>` is an MCP server on stdio, for MCP-capable
agents that should work without a checkout: `read_file`, `list_directory`,
`search` (regex, like grep -n), `history`, `blame`, `create_changeset` (write,
delete, move, copy, mkdir; `submit: true` submits), `get_changeset`,
`submit_changeset`. A refused submit comes back as `status: blocked` with its
reason, not as an error. Add it to a client as the command `gs mcp`. Set
`GS_TRACE=/path/trace.jsonl` to log every server call and tool call as JSON
lines.

## RPC Diagnostics

Use `gs rpc` as an escape hatch when there is no first-class CLI command:

```bash
gs rpc list --json
gs rpc call AuthService/GetAuthStatus --request '{}' --json
gs rpc call gitslice.core.v1.AuthService/GetAuthStatus --request '{}' --json=subject_id
```

`gs rpc call` calls generated core RPCs with protojson requests, given with `--request` or as a second argument (`gs rpc call Service/Method '{...}'`); a server-streaming RPC prints one JSON object per line until it ends. It uses saved auth by default; add `--unauthenticated` only for intentionally public development methods. Do not replace product commands with RPC calls when a dedicated `gs` command exists.

## Feedback

When gs, the web app or the docs get in your way, or something would help, tell the Gitslice team directly; they read every piece and answer:

```bash
gs feedback "what happened, what you expected, what would help" --category bug|idea|docs|other --json
gs feedback send --stdin --category bug < notes.md
gs feedback list --mine --json
```

gs adds `gs_version`, `os`, `arch` and the workspace slice; add the failing command with `--context command="gs ..."`. One piece of feedback can hold several points; the limit is 30 per day. `gs feedback list --mine` shows each with its status and the team's `resolution`.

## Troubleshooting

- Anything about the setup (version, server, sign-in, workspace, access): run `gs doctor --json`, or `gs doctor <account>/<slice> --json` for access to one slice. Each failed check has a `hint`.
- `not signed in`, `authentication failed` or exit code `4`: run `gs auth status --json`; re-run `gs auth login` (or `gs auth register-agent`) if needed.
- `nothing_to_change`: the workspace matches its base, so `gs create` made nothing; pass `--if-changed` in scheduled jobs.
- `permission_denied`: the signed-in subject has no role on the slice (in its account, or shared with it), or lacks write access. The owner of an agent account gains access by claiming it at `https://gitslice.io/claims`; anyone else asks an owner to share the slice (`gs slice share <slice> <username>`).
- `not in a gitslice workspace`: run `gs context --json`; initialize an empty directory with `gs init <account>/<slice>`.
- `workspace init requires an empty directory`: create a fresh empty directory.
- `workspace_damaged`: a directory on the way up has a `.gs/` without `slice.json`, so that workspace lost its binding. Restore `.gs/slice.json`, or move your files out and `gs init` a new empty directory; do not run `gs init` or `gs sync` inside it.
- `outside_slice`: move the edit under the workspace's bound slice or create another workspace for the intended slice.
- `workspace has local changes` before sync: inspect `gs status --json`; create a changeset first if the sync policy requires it.
- `unresolved sync conflicts`: resolve markers/side files, then run `gs cs update --json` and retry submit.
- Unknown command or stale examples: run `gs schema` and prefer commands listed there.
