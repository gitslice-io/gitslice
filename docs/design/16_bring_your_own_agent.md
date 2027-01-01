# 16. Self-Hosted Runner Daemons, BYOA Agents & Patchset Conversations

This document describes three closely related host-machine capabilities:

1. **Self-hosted runner daemons (`gs runner`, `RunnerService`, `cli/internal/runnerd/`)** that execute containerized `runs_on: pool` checks/workflows, targeted `runs_on: { self_hosted: [...] }` jobs (containerized or explicit `host_exec: true`), and merge regenerators on user-owned machines behind NAT.
2. **Bring-Your-Own-Agent (BYOA) workflow execution (`agent:` body)** that dispatches local coding-agent harnesses (`claude`, `codex`, `opencode`, `agy`, `custom`) with trusted-ref prompt loading, least-privilege MCP tool allowlists, narrow `write_paths`, and instant ephemeral key revocation.
3. **Scoped patchset conversation attachments (`ChangesetService`, `cli/internal/transcripts/`)** that let external coding-agent harnesses attach strictly the conversation slice that produced a specific patchset.

For agents connecting to Gitslice as an MCP tool server, see `gs mcp` (`contracts/mcpserver/`, [03_core_api.md](03_core_api.md)) and [04_cli_design.md](04_cli_design.md). For `version: 2` `.gitslice/config.yaml` (`checks:`, `defaults:`, `services:`) and `.gitslice/workflows/*.yaml` execution, placement trust classes, and submit gating, see [34_workflows_and_checks.md](34_workflows_and_checks.md).

---

## 1. Self-Hosted Runner Daemons

### Architecture, Placement Trust Classes & Outbound Relay

A runner daemon (`gs runner start`) runs on a laptop, build host, or VM behind NAT with no inbound network ports. It holds an outbound bidirectional gRPC stream (`RunnerService.Connect`) to the central Gitslice server, or detaches into zero-idle standby via `StandbyPoll` and the capacity-aware Cloudflare Doorbell Worker (`//gitslice/workers/doorbell/`).

All workflow runs (CI checks, pipelines, regenerators, BYOA agents) and local push event subscriptions for a runner multiplex over that single `RunnerService.Connect` connection, keyed by unified `run_...` IDs and strictly fenced by `(run_id, execution_epoch, lease_id)`.

Placement trust classes (`runs_on:`) never silently degrade:

- **`runs_on: hosted`**: isolated hosted runtime (`workers/workflow-dispatch/`). If unconfigured on a self-hosted installation, fails explicitly with `hosted_unavailable` — never falls back to self-hosted runners.
- **`runs_on: pool`** (or `{ pool, labels, os, arch }`): slice or account container runner pool (`container_sandbox` trust class only; isolated OCI container execution is mandatory and bare host execution is forbidden).
- **`runs_on: { self_hosted: [label | @account/group | runner_id], host_exec: false|true }`**: targeted self-hosted runners. Labels are scheduling selectors ONLY — never authorization grants; pool membership, slice exposure, `@group` membership, and runner capabilities (`--allow-host-exec` for `host_exec: true`) are verified independently before claim. `host_exec: true` is forbidden for untrusted/contributor changeset CI.

### Proto Surface (`proto/core/v1/runner.proto` & `runner_types.proto`)

`RunnerService` is the sole canonical runner service (legacy `AgentService`, `POST /automation-runner/claim`, and `gs runner poll` are retired):

- **Unified execution & standby transport:**
  - `rpc Connect(stream RunnerMessage) returns (stream ServerMessage)` — registers the runner (`RegisterRunner{name, runtime, version, labels, capabilities, active_runs, active_runs_reported, ...}` -> `RunnerRegistered{runner_id, ...}`), streams `Heartbeat` (also carrying `active_runs` / `active_runs_reported`), `Detach`, `SubscribeEvents` / `WatchEvent`, `CliUpdateAvailable` (idle auto-upgrade), sequenced execution assignments (`AssignRuns` carrying `WorkflowRunAssignment` / `RunnerAgentAssignment`), monotonic sequenced updates (`WorkflowRunUpdate` + `WorkflowRunAck` with reconnect replay), epoch-fenced `CancelAssignedRun`, and `Ping`.
  - `rpc StandbyPoll(StandbyPollRequest) returns (StandbyPollResponse)` — keeps detached runners online without holding an open gRPC stream so serverless deployments can scale to zero.
- **Management & pool RPCs (unary, exposed over gRPC and ConnectRPC):**
  - `ListRunners`
  - `RenameRunner`
  - `ExposeRunner` / `UnexposeRunner`
  - `SetRunnerLabels`
  - `GetRunnerStats` (tracks all unified workflow runs with clickable `/runs/<run_id>` links)
  - `GetAccountRunnerPool` / `SetAccountRunnerPool` / `SetSliceRunnerPool`

### Server Hub, Portable Claim & Capacity-Aware Doorbell (`server/service/runner*.go`, `server/service/doorbell.go`)

- **Registry & Portable Claim Transaction:**
  - `Connect` authenticates the calling subject, upserts the runner row in `runners` (`status = online`), atomically restores active execution leases and occupied capacity slots reported in `active_runs` before publishing the live `DaemonConn` or dispatching queued work (canceling stale/expired runs reported on reconnect), bounds runner-reported `active_runs`, and verifies runner ownership (`verifyRunnerOwnsRun`: `execution_target == 'runner' && assigned_runner_id == runner_id`) before tracking/renewing leases on heartbeats or reconnect fallbacks and on incoming run updates. On stream end, the runner is marked `offline` unless it detached cleanly into `StandbyPoll`.
  - Runs targeting `execution_target = 'runner'` transition `queued -> running` exclusively via the Portable Claim Transaction (`WHERE execution_target = 'runner' AND phase = 'queued' AND execution_epoch = ?`), pre-arming the PK-fenced deadline alarm and recording durable dispatch intent (`workflow_execution_leases`: `claimed -> dispatched -> acked`) before pushing `AssignRuns`. `runnerd` emits a running acknowledgment immediately in `handleAssignedRun` before waiting on local `CheckSlots` so dispatch deadlines do not expire while local slots drain, and transactional `ExpireLeaseIfStale` locks and revalidates lease state/expiry before expiring runs (routing `dispatch_timeout` / queue-full expirations through `WorkflowEngine.OnRunFinalized`).
  - Long-lived `Connect` streams are exempt from idle-activity gating (`activity.RunnerConnectPath`), and idle heartbeats throttle DB writes.
- **StandbyPoll & Capacity-Aware Cloudflare Doorbell (`cli/internal/runnerd/doorbell.go`, `daemon_standby.go`, `server/service/doorbell.go`):**
  - After `--detach-after` (env `GITSLICE_RUNNER_DETACH_AFTER`; `0` disables detaching), an idle runner closes `Connect` cleanly and enters `StandbyPoll`.
  - `StandbyPollResponse` returns a signed `doorbell_url` / token (3-hour HMAC-signed lifetime) for `//gitslice/workers/doorbell/`.
  - The runner holds a lightweight WebSocket open to the hibernating `Bell` Durable Object and issues only a safety `StandbyPoll` once per hour. When an eligible run is queued (excluding waiting pipeline parents, blocked approvals/grants, future delayed retries, concurrency-capped runs, canceled runs, and trust-class-incompatible jobs), the server rings the Doorbell Worker to wake the runner or provision on-demand container capacity immediately.

### Data Model (`server/postgres/`, PostgreSQL + MySQL 8.4+ + TiDB parity)

- `runners(id pk, subject_id, account, name, label, runtime, version, status, capabilities, last_seen_at, created_at, ...)`
- `runner_slice_exposures(runner_id, slice_id, exposed_by)`
- `slice_runner_pools`, `account_runner_pools` (slice- and account-level container runner pool assignments)
- `workflow_execution_leases(run_id pk, execution_epoch, lease_id, runner_id, runner_session_id, dispatch_state, dispatch_expires_at, lease_state, lease_expires_at, updated_at)`

### Runner Package (`cli/internal/runnerd/`) & CLI (`cli/internal/cmd/runner/`)

The runner daemon implementation lives in `cli/internal/runnerd/` (with container execution in `cli/internal/checkexec/`):

- `daemon.go`, `daemon_events.go`, `daemon_watch.go`, `daemon_maintenance.go`: core runner loop, push event multiplexing, host telemetry, and periodic workspace maintenance.
- `daemon_standby.go`, `doorbell.go`: detached standby polling and Cloudflare Doorbell WebSocket listener.
- `checks*.go`, `daemon_checks*.go`, `daemon_checks_outbox.go`, `local_check_socket.go`: unified content-addressed tree materialization (`/v1/runs/archive/manifest` + `/v1/runs/archive/blobs`, immutable read-only bases cached by `(tree_id, checkout_scope_hash)` with isolated per-run writable CoW workspaces and `ConfinedWriter` symlink/traversal confinement), confidentiality-tiered cache restore/save, sequenced log/status outbox with `WorkflowRunAck` reconnect replay, and local Unix-socket `gs ci` capacity-slot delegation.
- `events_socket.go`, `events_subscriber.go`, `events_relay.go`, `events_socket_server.go`: local Unix socket (`~/.gitslice/runner-events.sock`) protocol, subscriber matching, upstream relay hub, and server forwarding push notifications to co-located CLI watchers (`gs workflow watch`; see [44_agent_push_notifications.md](44_agent_push_notifications.md)).
- `doctor.go`, `install.go`, `autoupgrade*.go`: auth/container-runtime/disk diagnostics, OS service installation (`systemd` / `launchd`), and idle auto-upgrade via `CliUpdateAvailable`.

CLI commands (`gs runner`):

- `gs runner start [--name N] [--account ACCOUNT]... [--label L]... [--container-runtime auto|docker|podman|container] [--concurrency N] [--detach-after D] [--allow-host-exec] [--events-only] [--agent-harness ...] [--agent-sandbox container|host] [--agent-skip-permissions]` — starts the unified workflow & check runner daemon (repeatable or comma-separated `--account`, or omit `--account` to auto-serve every enrolled/exposed account). `--allow-host-exec` opts a self-hosted runner into executing `runs_on: { self_hosted: [...], host_exec: true }` jobs. `--agent-skip-permissions` (env `GITSLICE_AGENT_SKIP_PERMISSIONS`, also available on `gs runner install`) passes harness-native permission bypass flags (`agy --dangerously-skip-permissions`, `codex --dangerously-bypass-approvals-and-sandbox`) for trusted headless agent runs (always enabled for `agy` inside `--agent-sandbox container`).
- `gs runner status [--account ACCOUNT] [--slice account/slice]` / `gs runner stop [NAME]` / `gs runner restart [NAME]` — inspect, stop, or restart runners.
- `gs runner stats [runner]` — view run history and throughput across all workflow runs.
- `gs runner rename <runner> [new-name] [--clear]` — set or clear the runner's display name (`runners.label`).
- `gs runner label <runner> [label...] [--add|--remove|--clear]` — manage scheduling labels on a runner.
- `gs runner expose <runner> <account|slice> [--label L]...` / `unexpose <runner> <account|slice>` — manage cross-account or per-slice runner exposure (passing a bare `<account>` targets `<account>/home`; `--label` attaches labels in the same command).
- `gs runner doctor` — verifies auth, container runtime availability, disk space, and host toolchains.
- `gs runner install [--name N] [--account ACCOUNT]... [--label L]... [--events-only] [--print]` / `gs runner uninstall [NAME]` — install or remove a background OS service.

Delegated AI coding agent accounts are managed separately under `gs agent` (`cli/internal/cmd/agent/`, [12_account_auth.md](12_account_auth.md)).

### Naming, Visibility & Slice Exposure

- **Registered name vs. display name:** A runner registers under the name passed to `gs runner start --name` and the account of the identity that started it; restarting with the same name reuses the same `runners` row. A mutable **display name** (`runners.label`, 1–64 non-control characters, case-insensitively unique per account against both registered names and display names) is set via `RenameRunner`.
- **Visibility:** `ListRunners` returns runners registered by the caller (`mine`) and runners registered under accounts the caller owns or administers. Passing `for_slice` or `for_account` (when the caller administers that account) also returns cross-account runners exposed to that slice/account or enrolled in its runner pools. Unauthorized callers receive `NotFound` to prevent ID enumeration.
- **Exposure (`runner_slice_exposures`):** A runner's owner explicitly exposes it to slices or accounts (`gs runner expose <runner> <account|slice>`, where `<account>` resolves to `<account>/home`) and withdraws it with `unexpose`. `SetSliceRunnerPool` and `SetAccountRunnerPool` require account admin authority and either management of the runner (which auto-exposes it) or an existing exposure. Dispatch re-checks exposure and active `workflow_slice_grants` before every claim so a withdrawn runner or revoked grant immediately cuts off access.

### Implementation Notes

- **Shutdown drain:** gRPC is multiplexed over the HTTP listener via `grpcServer.ServeHTTP`, whose `serverHandlerTransport` does not implement `Drain()`. Shutdown bounds HTTP drain (`serverShutdownTimeout`) and then calls `grpcServer.Stop()`.

---

## 2. BYOA Coding Agent Workflows (`agent:`)

Workflows in `.gitslice/workflows/<name>.yaml` may declare an `agent:` execution body alongside `runs_on: { self_hosted: [...] }` to dispatch local coding-agent harnesses (`auto`, `claude`, `codex`, `opencode`, `agy`, `custom`) in response to issues, schedules, pushes, or manual triggers:

- **Trusted landed definition:** Workflow specs and `prompt_file` contents are always loaded from the **trusted landed target ref** (never untrusted draft edits unless an account admin explicitly runs a preview).
- **Least-privilege delegation & fail-fast guards:** The server mints a short-lived, revocable ephemeral API key scoped strictly to the target `slice:`, non-admin `role:` (`reader`, `contributor`, or `writer`), narrow `write_paths:` globs, `max_changesets`, and an explicit MCP `allowed_tools:` allowlist (defaulting to read/codeintel/changeset tools only). `runnerd` fails fast if `ephemeral_token` is empty, honors explicit falsy `GITSLICE_LOCAL_CI` (`0`/`false`/`no`/`off`) in `agent.env` (without clobbering it in isolated `GS_CONFIG_DIR/config.json`), coalesces streamed `agy` `text_delta` logs and tool/error diagnostics via `HarnessStreamFormatter`, and inspects the workspace on exit `0` without a changeset — failing the run whenever uncommitted edits would be silently discarded during cleanup (and surfacing `agy` idle-wait warnings).
- **Symlink-safe cleanup:** Disposable check/agent workspaces, `checkHome`, and build contexts are removed via `checkexec.RemoveAllWritable`, making owned read-only directories (such as Go module caches) writable without following symlinks.
- **Immediate revocation:** Ephemeral agent keys and active execution leases are atomically revoked on run completion, cancellation, supersession, or `RevokeSliceBinding`.
- **Human gating:** `on.manual.require_human: true` is enforced strictly against the authenticated server principal identity (`human`) — never satisfiable by an agent-supplied flag.

---

## 3. Scoped Patchset Conversation Attachments

External coding-agent harnesses (**Claude Code**, **Codex CLI**, **Cursor**, **OpenCode**, and **Antigravity (`agy`)**) can attach **strictly the conversation slice** that generated a specific changeset patchset—never an entire multi-feature session.

### Storage & RPCs (`ChangesetService`)

- `rpc AttachPatchsetConversation(AttachPatchsetConversationRequest) returns (PatchsetConversationSummary)`
- `rpc GetPatchsetConversation(GetPatchsetConversationRequest) returns (GetPatchsetConversationResponse)`
- `Patchset.conversation_summary` carries lightweight metadata (`harness`, `harness_version`, `external_session_id`, distinct `models`, `turn_count`, `mode`, `redacted`, `start_cursor`, `end_cursor`, `input_tokens`, `output_tokens`) hydrated alongside `GetChangeset`.
- Full redacted turns (each assistant reply recording its exact `model`, `provider`, optional `thinking`, `tool_calls`, and token counts) are persisted as a gzipped protobuf payload in `ObjectStore` under `conversations/v1/<sha256>.pb.gz`, referenced by the `patchset_conversations` table (PostgreSQL and MySQL/TiDB).
- Both CLI (`cli/internal/transcripts/`) and server run `contracts/secretmask.RedactCommonSecrets` as defense-in-depth before persistence.

### Multi-Feature Session Isolation

- Workspace-local cursor watermarks in `.gs/transcript_cursor.json` record per-session `floor` (advanced automatically on `gs push`, `gs create`, `gs modify`, `gs cs update`, and `gs cs attach-conversation`), `latest_prompt`, and `changeset_start` (pinned by `gs workspace agent-hook <harness> <event>` on first edit inside the workspace).
- Zero-hook fallback discovers the active session transcript matching the workspace and starts at the user prompt immediately preceding the earliest edit touching a file in the patchset's `changed_paths` after `floor`, dropping interleaved turns that only edit files outside the workspace.
