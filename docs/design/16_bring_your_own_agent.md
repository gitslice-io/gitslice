# 16. Self-Hosted Runner Daemons & Patchset Conversations

This document describes two closely related host-machine capabilities:

1. **Self-hosted runner daemons (`gs runner`, `RunnerService`, `cli/internal/runnerd/`)** that execute folder-scoped CI checks, regenerators, and `runs_on` automations on user-owned machines behind NAT.
2. **Scoped patchset conversation attachments (`ChangesetService`, `cli/internal/transcripts/`)** that let external coding-agent harnesses attach strictly the conversation slice that produced a specific patchset.

For agents connecting to Gitslice as an MCP tool server, see `gs mcp` (`contracts/mcpserver/`, [03_core_api.md](03_core_api.md)) and [04_cli_design.md](04_cli_design.md). For `.gitslice/config.yaml` (`automations:` / `checks:`) execution, check dispatch, and `runs_on` targeting, see [34_automations.md](34_automations.md).

---

## 1. Self-Hosted Runner Daemons

### Architecture & Outbound Relay

A runner daemon (`gs runner start`) runs on a laptop, build host, or VM behind NAT with no inbound network ports. It holds an outbound bidirectional gRPC stream (`RunnerService.Connect`) to the central Gitslice server, or detaches into zero-idle standby via `StandbyPoll` and the Cloudflare Doorbell Worker (`//gitslice/workers/doorbell/`).

All check runs, automation jobs, and local push event subscriptions for a runner multiplex over that runner's connection, keyed by run ID.

### Proto Surface (`proto/core/v1/runner.proto`, `runner_types.proto` & `proto/core/v1/agent.proto`)

`RunnerService` is the canonical service (`AgentDaemon`, `RunnerMetadata`, and `RunnerStatsSummary` live in `runner_types.proto` for sharing with `notification.proto`); `AgentService` (`server/service/agent_compat.go`) is kept as a wire-compatible compatibility alias:

- **Stream & standby:**
  - `rpc Connect(stream DaemonMessage) returns (stream ServerMessage)` — first message registers the runner (`RegisterDaemon{name, runtime, version, labels, ...}`); server replies `DaemonRegistered{daemon_id}`. Subsequent traffic carries `Heartbeat`, check/automation dispatch, streaming logs, and `Ping`.
  - `rpc StandbyPoll(StandbyPollRequest) returns (StandbyPollResponse)` — keeps detached runners online without holding an open gRPC stream so serverless deployments can scale to zero.
- **Management RPCs (unary, exposed over gRPC and ConnectRPC):**
  - `ListRunners` (`AgentService.ListDaemons`)
  - `RenameRunner` (`AgentService.RenameDaemon`)
  - `ExposeRunner` (`AgentService.ExposeDaemon`)
  - `UnexposeRunner` (`AgentService.UnexposeDaemon`)
  - `SetRunnerLabels` (`AgentService.SetDaemonLabels`)
  - `GetRunnerStats` (`AgentService.GetDaemonStats`)

### Server Hub & Standby Doorbell (`server/service/runner*.go`, `server/service/doorbell.go`)

- **Registry (`server/service/runner.go`, `runner_connect.go`, `runner_manage.go`, `runner_standby.go`):**
  - `Connect` authenticates the calling subject, upserts the runner row in `agent_daemons` (`status = online`), and registers the live send channel in the hub. On stream end, the runner is marked `offline` unless it detached cleanly into `StandbyPoll`.
  - Long-lived `Connect` streams are exempt from idle-activity gating (`activity.RunnerConnectPath` and legacy `activity.DaemonConnectPath`), and idle heartbeats write to PostgreSQL once an hour rather than every 20 seconds.
- **StandbyPoll & Cloudflare Doorbell (`cli/internal/runnerd/doorbell.go`, `daemon_standby.go`, `server/service/doorbell.go`):**
  - After `--detach-after` (env `GITSLICE_RUNNER_DETACH_AFTER`; `0` disables detaching), an idle runner closes `Connect` cleanly and enters `StandbyPoll`.
  - `StandbyPollResponse` returns a signed `doorbell_url` / token (3-hour HMAC-signed lifetime) for `//gitslice/workers/doorbell/`.
  - The runner holds a lightweight WebSocket open to the Doorbell Worker and only issues a safety `StandbyPoll` once per hour. When a check or automation job is queued for that runner, the server rings the Doorbell Worker (`server/service/doorbell.go`), waking the runner to reconnect `Connect` and claim the work immediately. Because PostgreSQL remains the durable queue, a lost ring only delays pickup until the next safety poll.

### Data Model (`server/postgres/`)

- `agent_daemons(id pk, subject_id, account, name, label, runtime, version, status, last_seen_at, created_at, ...)`
- `daemon_slice_exposures(daemon_id, slice_id, exposed_by)`
- `slice_ci_daemons`, `account_ci_daemons` (slice and account-level CI runner assignments)

### Runner Package (`cli/internal/runnerd/`) & CLI (`cli/internal/cmd/runner/`)

The runner daemon implementation lives in `cli/internal/runnerd/` (with container execution in `cli/internal/checkexec/`):

- `daemon.go`, `daemon_events.go`, `daemon_watch.go`, `daemon_maintenance.go`: core runner loop, push event multiplexing, host telemetry, and periodic workspace maintenance.
- `daemon_standby.go`, `doorbell.go`: detached standby polling and Cloudflare Doorbell WebSocket listener.
- `checks*.go`, `daemon_checks*.go`, `local_check_socket.go`: CI check materialization, streaming logs, outbox reporting, and local Unix-socket check delegation. Sidecar services (`cli/internal/checkexec/services.go`) default to `ready_timeout: 90s` with a `15s` probe timeout and bounded exponential probe backoff (`500ms -> 1s -> 2s`), and transient service readiness, OCI/setns, and container runtime lock-contention errors are classified as `container_startup` flakes for bounded auto-retry.
- `agent_runner.go` / `cmd/runner/poll.go`: slice-bound workflows (`checkout_layout == "account_relative"`) compute working directories relative to the workspace/account root (rejecting traversal/symlink escapes), hydrate BYOA workspaces via `gs init --at <pinned_commit_id>` exporting `GITSLICE_PINNED_COMMIT`, and pass `GITSLICE_SUPPRESS_FRICTION=1` to internal runnerd `gs` bootstrap commands (stripped from child agent environments).
- `events_socket.go`: local Unix socket forwarding push notifications to co-located CLI watchers (`gs auto watch`; see [44_agent_push_notifications.md](44_agent_push_notifications.md)).
- `doctor.go`, `install.go`, `autoupgrade*.go`: auth/container-runtime/disk diagnostics, OS service installation (`systemd` / `launchd`), and auto-upgrade.

CLI commands (`gs runner`):

- `gs runner start [--name N] [--account ACCOUNT]... [--label L]... [--container-runtime auto|docker|podman|container] [--concurrency N] [--detach-after D] [--agent-harness ...] [--agent-sandbox host|container] [--agent-skip-permissions]` — starts the CI & automation runner daemon (repeatable or comma-separated `--account`, or omit `--account` to auto-serve every enrolled/exposed account). `--agent-skip-permissions` (env `GITSLICE_AGENT_SKIP_PERMISSIONS`, also available on `gs runner install` and `gs runner poll`) passes harness-native permission bypass flags (`agy --dangerously-skip-permissions`, `codex --dangerously-bypass-approvals-and-sandbox`) for trusted headless host agent runs (always enabled for `agy` inside `--agent-sandbox container`), and `cli/internal/runnerd/agent_harnesses.go` detects `agy: no output produced` (and legacy `jetski: no output produced`) aborts cleanly.
- `gs runner status [--account ACCOUNT] [--slice account/slice]` / `gs runner stop` — inspect or stop runners (`--account` lists org-owned, CI-pool-enrolled, and exposed runners for that account).
- `gs runner rename <runner> [new-name] [--clear]` — set or clear the runner's display name (`agent_daemons.label`).
- `gs runner label <runner> [label...] [--add|--remove|--clear]` — manage server-trusted purpose labels on a runner.
- `gs runner expose <runner> <account|slice> [--label L]...` / `unexpose <runner> <account|slice>` — manage cross-account or per-slice runner exposure (passing a bare `<account>` targets `<account>/home`; `--label` attaches labels in the same command).
- `gs runner doctor` — verifies auth, container runtime availability, disk space, and host toolchains.
- `gs runner install [--name N] [--account ACCOUNT]... [--label L]... [--print]` / `gs runner uninstall [NAME]` — install or remove a background OS service.

Delegated AI coding agent accounts are managed separately under `gs agent` (`cli/internal/cmd/agent/`, [12_account_auth.md](12_account_auth.md)).

### Naming, Visibility & Slice Exposure

- **Registered name vs. display name:** A runner registers under the name passed to `gs runner start --name` and the account of the identity that started it; restarting with the same name reuses the same `agent_daemons` row. A mutable **display name** (`agent_daemons.label`, 1–64 non-control characters, case-insensitively unique per account against both registered names and display names) is set via `RenameRunner` and joined onto slice/run reads (`Slice.ci_daemon_name`, `CheckRun.daemon_name`).
- **Visibility:** `ListRunners` returns runners registered by the caller (`mine`) and runners registered under accounts the caller owns or administers (for example, a human controller managing a claimed agent's runners). Passing `for_slice` or `for_account` (when the caller administers that account) also returns cross-account runners exposed to that slice/account or enrolled in its CI pools. Unauthorized callers receive `NotFound` to prevent ID enumeration.
- **Exposure (`daemon_slice_exposures`):** A runner's owner explicitly exposes it to slices or accounts (`gs runner expose <runner> <account|slice>`, where `<account>` resolves to `<account>/home`) and withdraws it with `unexpose`. `SetSliceCIDaemon` and `SetAccountCIDaemon` require account admin authority and either management of the runner (which auto-exposes it) or an existing slice/account-home exposure. Dispatch re-checks exposure on every new patchset, rerun, and reconnect so a withdrawn runner never receives secrets.

### Implementation Notes

- **Shutdown drain:** gRPC is multiplexed over the HTTP listener via `grpcServer.ServeHTTP`, whose `serverHandlerTransport` does not implement `Drain()`. Shutdown bounds HTTP drain (`serverShutdownTimeout`) and then calls `grpcServer.Stop()`.

---

## 2. Scoped Patchset Conversation Attachments

External coding-agent harnesses (**Claude Code**, **Codex CLI**, **Cursor**, **OpenCode**, and **Antigravity (`agy`)**) can attach **strictly the conversation slice** that generated a specific changeset patchset—never an entire multi-feature session.

### Storage & RPCs (`ChangesetService`)

- `rpc AttachPatchsetConversation(AttachPatchsetConversationRequest) returns (PatchsetConversationSummary)`
- `rpc GetPatchsetConversation(GetPatchsetConversationRequest) returns (GetPatchsetConversationResponse)`
- `Patchset.conversation_summary` carries lightweight metadata (`harness`, `harness_version`, `external_session_id`, distinct `models`, `turn_count`, `mode`, `redacted`, `start_cursor`, `end_cursor`, `input_tokens`, `output_tokens`) hydrated alongside `GetChangeset`.
- Full redacted turns (each assistant reply recording its exact `model`, `provider`, optional `thinking`, `tool_calls`, and token counts) are persisted as a gzipped protobuf payload in `ObjectStore` under `conversations/v1/<sha256>.pb.gz`, referenced by the `patchset_conversations` table (PostgreSQL and MySQL/TiDB).
- Both CLI (`cli/internal/transcripts/`) and server run `contracts/secretmask.RedactCommonSecrets` as defense-in-depth before persistence.

### Multi-Feature Session Isolation

- Workspace-local cursor watermarks in `.gs/transcript_cursor.json` record per-session `floor` (advanced automatically on `gs create`, `gs modify`, `gs cs update`, and `gs cs attach-conversation`), `latest_prompt`, and `changeset_start` (pinned by `gs workspace agent-hook <harness> <event>` on first edit inside the workspace).
- Zero-hook fallback discovers the active session transcript matching the workspace and starts at the user prompt immediately preceding the earliest edit touching a file in the patchset's `changed_paths` after `floor`, dropping interleaved turns that only edit files outside the workspace.
