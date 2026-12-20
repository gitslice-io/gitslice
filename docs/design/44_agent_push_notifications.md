# Agent Push Notifications & Event Watching

## Problem

Coding agents and CLI users frequently wait on asynchronous server-side work:

- Pre-merge CI checks and required folder automations on a draft changeset (`gs submit`, `gs auto runs`).
- Post-merge automations and deploys triggered by `push` after a changeset lands.
- Human review actions and inbox events (`changeset.approved`, `changeset.ci_approved`, `changeset.submitted`, `changeset.ci_approval_needed`).
- Live build logs (`gs auto logs --follow`) where silent compilation periods exceed Cloudflare's 100-second origin idle timeout and fail with HTTP 524.

Previously, agents had to poll unary RPCs or schedule external timers to detect state changes, burning tokens and adding multi-second latency (`submitRetryInterval = 5s`). Meanwhile, machines running a local runner (`gs runner start`) already maintain an authenticated, keepalive-protected bidirectional stream (`RunnerService.Connect`) to the server.

## Design Goals

1. **Zero-polling push wakeups:** Deliver check run transitions, automation run transitions, changeset status changes, and inbox notifications immediately across single- and multi-replica servers.
2. **Storage remains the source of truth:** Like `CheckService.StreamCheckRun` and `server/internal/clusterbus`, push channels carry lightweight wakeups and snapshots. Reconnects and cluster bus recoveries reconcile cleanly from durable storage without lost terminal states.
3. **Edge-proxy resilience (no HTTP 524):** Every long-lived server-streaming RPC emits keepalive heartbeat frames every 20 seconds (matching `agentDaemonPingInterval`), well below Cloudflare's 100-second idle timeout, and is exempted from QoS active RPC slot holding.
4. **Strict authorization separation:** Reusing a runner's long connection for event push MUST NEVER grant access to events on slices merely because the runner is exposed to them for CI execution (`exposed_to`). Every subscription target is authorized strictly against the connecting principal's own read permissions (`authz.ActionRead`), and inbox notifications are strictly scoped to `recipient_subject_id == subjectID`.
5. **Single ergonomic CLI primitive for agents and humans:** `gs auto watch` blocks cleanly at zero agent tokens until watched checks/automations finish (or an inbox notification arrives), exits `0` on success, exits non-zero with failing log tails on failure, and supports `--json` streaming.

## Architecture

### Layer 1: Server Push Hub & Cross-Replica Wakeups

- **In-process wakeup hub (`server/service/watch.go`):** Built on `server/internal/pubsub.Hub[watchSignal]` with three topic namespaces:
  - `cs:<changeset_id>` — wakes watchers of check runs, automation runs, and changeset transitions for that changeset.
  - `arun:<run_id>` — wakes watchers of a specific automation run and its child pipeline steps.
  - `subj:<subject_id>` — wakes watchers of persisted inbox notifications for that principal.
- **Cross-replica propagation (`server/internal/clusterbus`):** Adds three compact signal kinds alongside `KindCheckLog` and `KindCommitPublished`:
  - `KindChangesetEvent` (`Target = changeset_id`, `Ref = kind`)
  - `KindAutomationRun` (`Target = run_id`, `Ref = changeset_id`)
  - `KindNotification` (`Target = recipient_subject_id`, `Ref = notification_id`)
  - `KindBusReconnected` wakes all active watch subscribers via `PublishAll` so they reconcile from durable storage.
- **Emission points:** Every server mutation that updates check runs (`check_recovery.go`, `check_dispatch.go`, `automation_run_checks.go`), creates/updates automation runs (`automations.Engine` change hook + `automation_run.go`, `automation.go`), updates/approves/lands changesets (`changeset*.go`), or delivers inbox notifications (`notifications.go`) publishes to both the local watch hub and `clusterbus`.

### Layer 2: Unified Push RPC & Stream Keepalives

1. **`NotificationService.WatchEvents(WatchEventsRequest) returns (stream WatchEvent)`** (`proto/core/v1/notification.proto`):
   - Accepts `changeset_ids`, `automation_run_ids`, `include_inbox`, and `include_snapshot`.
   - Authorizes every requested `changeset_id` (`authz.ActionRead` on its authoring slice) and `automation_run_id` (`authz.ActionRead` on the run's folder/account) upfront before subscribing.
   - Emits an initial snapshot when `include_snapshot` is true, diffs subsequent durable state on every wakeup, and emits `"heartbeat"` frames every 20 seconds during quiet periods.
   - Exempted from QoS active RPC slot accounting in `server/internal/qos/qos.go` alongside `RunnerService/Connect` and `CheckService/StreamCheckRun`.
2. **`CheckService.StreamCheckRun` keepalive (`server/service/check.go`):**
   - Emits a keepalive `CheckRunLog{RunId: runID, Stream: "heartbeat"}` every 20 seconds while waiting for logs on a non-terminal check run.
   - Both the CLI (`gs auto logs --follow`) and the web UI (`CheckRunLogTail.tsx`) ignore heartbeat frames without inflating chunk counts or output.
   - The CLI reconnects transparently from `lastSeq` on transient stream errors while the run is non-terminal.

### Layer 3: Reusing the Runner Long Connection (`RunnerService.Connect`)

- **Protocol extension (`proto/core/v1/runner.proto`):**
  - `DaemonMessage.subscribe_events` (`SubscribeEvents`): Replaces the daemon connection's active event watch filters (`changeset_ids`, `automation_run_ids`, `include_inbox`). An empty message unsubscribes.
  - `ServerMessage.event_notice` (`WatchEvent`): Pushes authorized `WatchEvent` messages over the existing `RunnerService.Connect` stream, reusing the runner's already-open connection and 20-second `Ping`/`Heartbeat` keepalive.
  - **Security invariant:** In `server/service/runner_connect.go`, `SubscribeEvents` authorizes every target exclusively with `subjectID` (the authenticated identity of the `Connect` stream), never via `daemon.ExposedTo`. Unauthorized targets are silently excluded or rejected without leaking existence.
- **Event-listener-only mode (`--events-only`, runtime `"events"`):**
  - Coding agents and developer workstations can run `gs runner start --events-only` (or `gs runner install --events-only`) without Docker/Podman.
  - Registers with `runtime = "events"` and `DetachAfter = 0`, is excluded from the server's CI dispatch hub (`runnerhub`) and `pickDaemonForTargets`, and defensively refuses `RunChecks` on the client — providing a lightweight, persistent local push event multiplexer while keeping CI execution strictly opt-in.
- **Local Unix Socket Fan-Out (`cli/internal/runnerd/events_socket.go`):**
  - When `gs runner start` runs on Unix, it binds a user-private Unix domain socket (`~/.gitslice/runner-events.sock` by default, mode `0600`, inside a `0700` directory, configurable via `--events-socket` / `GITSLICE_RUNNER_EVENTS_SOCK`, or `none` to disable).
  - Local CLI watchers (`gs auto watch`, `gs submit`) connect to the socket when it matches the active server address and token fingerprint (compared in constant time). If a CI runner is detached in standby, dialing the socket wakes it automatically (`WakeStandby`). The runner computes the serialized union of all local subscribers' filters, sends a single `SubscribeEvents` update over `RunnerService.Connect`, and fans received `ServerMessage.event_notice` frames back out to matching local clients (delivering per-subscriber snapshots without bleeding inbox history).
  - While local event subscribers are attached, `Daemon.ChecksIdle()` returns `false` so `DetachAfter` does not detach the connection mid-watch; if the upstream `Connect` stream drops, active local socket connections are closed immediately so the CLI falls back transparently to direct `NotificationService.WatchEvents`.

### Layer 4: CLI Experience

- **`gs auto watch [changeset]`** (`cli/internal/cmd/auto/watch.go`):
  - Watches check runs and/or automation runs on a changeset (default: current workspace changeset), a specific `--run <arun_...|run_...>`, post-merge `--event push` runs, or live inbox notifications (`--inbox`, with optional `[changeset]` / `--changeset <id>`, repeatable/comma-separated `--kind <kind>...` such as `changeset.approved,changeset.ci_approved`, and `--once`).
  - Supports `--fail-fast` (exit non-zero immediately on first failed run and print its log tail), `--timeout <duration>` (default `30m`), and `--json` (NDJSON events or final JSON summary).
  - Automatically reconnects with backoff on transient network interruptions and reconciles state from storage.
- **`gs submit` / `gs create --submit` (`cli/internal/cmd/changeset/wait.go`):**
  - Uses a background push wakeup listener (preferring the local runner socket, falling back to `WatchEvents`) to wake `retrySubmitWhileChecksPending` immediately when a check finishes, keeping the 5-second retry timer purely as a safety net for older servers.

## Trade-offs & Non-Goals

- **No durable event cursor/replay table:** Rather than introducing a new event-offset log table and retention pipeline, watch streams reconcile against existing authoritative tables (`check_runs`, `automation_runs`, `changesets`, `notifications`). This keeps schema migrations at zero and makes reconnect semantics trivial.
- **No cross-account elevation on shared runners:** A shared CI runner authenticated as `agent-ci` will only push events for targets `agent-ci` itself can read. Local CLI processes running as a different user or against a different server fall back to direct `WatchEvents` authenticated with that CLI's own token.
