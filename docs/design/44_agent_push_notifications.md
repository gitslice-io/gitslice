# Real-Time Event Streaming & Push Notifications

## Problem

Coding agents, CLI workflows, and web UI views depend on timely server-side state changes:

- Pre-merge CI checks, land queue transitions, and workflow runs on a draft changeset (`gs submit`, `gs land --wait`, `gs workflow watch` / `gs wf watch`).
- Post-merge workflows and deploys triggered by `push` after a changeset lands.
- Review threads, human approvals, and persisted inbox notifications (`changeset.approved`, `changeset.ci_approved`, `changeset.changes_requested`, `changeset.commented` deep-linking to `?file=<path>&thread=<threadID>` or `?tab=discussion[&thread=<threadID>]`, `changeset.submitted`, `changeset.ci_approval_needed`), including read-state updates across tabs (`notification.updated`).
- Slice-level activity (changesets, reviews, issues, releases, Git mirrors) and runner lifecycle/metadata updates.
- Live workflow run logs (`gs workflow logs --follow` and web `RunLogViewer`) where silent build phases exceed Cloudflare's 100-second origin idle timeout and fail with HTTP 524.

Polling unary RPCs wastes agent tokens, increases database load, and introduces multi-second latency. Meanwhile, developer workstations and agent environments running a local runner (`gs runner start` or `gs runner start --events-only`) already maintain an authenticated, keepalive-protected bidirectional stream (`RunnerService.Connect`) to the server, and browser tabs can share a single multiplexed HTTP/2 stream.

## Design Goals

1. **Unified, zero-polling push streaming:** Deliver changeset, check verdict, workflow run, review, issue, release, mirror, runner, inbox, and incremental multi-run log events over one canonical `NotificationService.WatchEvents` protocol across CLI, local runner multiplexing, and web UI.
2. **Authoritative storage + durable monotonic cursors:** Authoritative domain tables (`changesets`, `check_verdicts`, `check_evidence`, `workflow_runs`, `notifications`, `runners`, and `workflow_run_logs`) remain the source of truth, paired with a lightweight SQL `domain_events` log (`seq:<N>` cursors) for exact reconnect catch-up and explicit `"resync"` recovery on gaps or backpressure.
3. **Edge-proxy resilience (no HTTP 524):** Every long-lived server-streaming RPC emits keepalive frames every 20 seconds (well below Cloudflare's 100-second idle timeout) and is exempted from QoS active RPC slot accounting.
4. **Strict authorization & tenant isolation:** Every `WatchEvents` and `SubscribeEvents` target is authorized strictly against the connecting principal's own read permissions (`authz.ActionRead` + uniform 4-tier run/log projection), never elevated via a runner's exposure (`runner_slice_exposures`). Inbox streams are scoped exclusively to `recipient_subject_id == subjectID`, and cross-replica runner control signals (`KindWorkflowRunQueued`, `KindWorkflowRunCancel`) are delivered only to runners authorized for the target account.
5. **No silent event drops:** Server sessions advance `seen*` state only after sink delivery succeeds, `RunnerService.Connect` enforces bounded send-queue backpressure with cursor-preserving retries, live log streams emit explicit `run.log.gap` frames when retention truncates unread log sequences, and the local runner socket evicts overflowing subscribers so clients fail over cleanly from `lastCursor`.

## Architecture

### Layer 1: Durable Event Log (`eventbus`), Storage Reliability & Cross-Replica Signals

- **Durable `domain_events` stream (`server/internal/eventbus/bus.go`, `server/postgres/domain_events.go`):**
  - Persists monotonically ordered domain events in the `domain_events` table (`BIGSERIAL PRIMARY KEY` in PostgreSQL; `BIGINT NOT NULL AUTO_INCREMENT` in MySQL 8.4+/TiDB) with columns `seq`, `id`, `kind`, `account`, `slice_key`, `changeset_id`, `run_id`, `entity_id`, `recipient_subject_id`, `actor_subject_id`, `data`, and `created_at`, plus per-scope `(changeset_id, seq)`, `(slice_key, seq)`, `(recipient_subject_id, seq)`, `(account, seq)`, `(run_id, seq)`, and `(created_at, seq)` indexes.
  - `eventbus.Bus` wraps `storage.DomainEventStore` with context-detached bounded writes (`context.WithoutCancel`, `DefaultRecordTimeout = 5s`) so client disconnects never abort recording, optional transactional recording (`RecordTx` / `TxRecorder`), and monotonic cursor formatting/parsing (`FormatSeqCursor` / `ParseSeqCursor` producing `"seq:<N>"`).
  - Retention is bounded to `DefaultRetention = 7 * 24h`, pruned hourly in batches of 1,000 rows (`pruneDomainEventsBatchSize`) by `server/internal/events/dispatcher.go` under a singleton `event_prune` lease.
- **Race-safe notification deduplication & durable workflow event retries:**
  - `notifications` enforces atomic per-recipient deduplication via portable uniqueness on `(recipient_subject_id, dedupe_key)`, handled with `ON CONFLICT DO NOTHING` (PostgreSQL) and unique-violation lookup (MySQL/TiDB) in `server/postgres/notification_store.go`.
  - `workflow_events` tracks `attempts` and `failed_at` (with deduplicated intake in `workflow_event_dedupes`). Event routing dead-letters poisoned events after bounded retries so transient faults never starve intake capacity.
- **In-process `WatchHub` & store hooks (`server/service/notification/{watch_hub.go,watch_stores.go}`):**
  - `WatchHub` fans out lightweight `WatchSignal` wakeups via `server/internal/pubsub.Hub[WatchSignal]` (per-subscriber buffer `64`), records non-log events to `eventbus.Bus`, and publishes compact cross-replica signals to `clusterbus.Bus`.
  - Seven topic namespaces cover every subscription dimension:
    - `cs:<changeset_id>` — changeset transitions, check verdict/evidence updates (`check.updated`), workflow runs, review updates (`review.updated`), and forced land-queue updates (`NotifyChangeset`, `NotifyChangesetForced`).
    - `run:<run_id>` — a specific unified `WorkflowRun` (`run_...`) and its child pipeline step runs (`workflow.run_updated`).
    - `acctwf:<account>` — account-level workflow catalog and run updates (`account.workflow`).
    - `subj:<subject_id>` — live action changes such as push mirror failures/recovery and persisted inbox notifications (`notification.created`, `notification.updated`, including `MarkNotificationRead` and `MarkAllNotificationsRead`).
    - `slice:<account>/<slice>` — slice-scoped activity (`changeset.updated`, `review.updated`, `issue.updated`, `release.updated`, `mirror.updated`, `workflow.run_updated`, `slice.updated`) (`NotifySlice`).
    - `runners:<account>` — runner registration, online/offline transitions, heartbeats, labels, pool updates, and exposure changes (`NotifyRunner`).
    - `runlog:<run_id>` — incremental live log chunks for `WorkflowRun` executions (`NotifyRunLog`; intentionally excluded from `domain_events`).
- **Cross-replica propagation (`server/internal/clusterbus/bus.go`, `server/service/cluster_bus.go`):**
  - Backed by PostgreSQL `LISTEN/NOTIFY` (`server/internal/clusterbus/postgres.go`, channel `gitslice_cluster`) or Redis Pub/Sub (`server/internal/clusterbus/redis.go`, channel `gitslice:cluster`), with `MemoryNetwork` for multi-replica tests.
  - Carries compact signals (`Kind`, `Target`, `Ref`, `Origin`) across replicas:
    - Workflow & check execution: `KindWorkflowRunQueued` (`workflow.run_queued`), `KindWorkflowRunCancel` (`workflow.run_cancel`), `KindWorkflowRunLog` (`workflow.run_log`), `KindWorkflowRunUpdated` (`workflow.run_updated`), `KindCheckUpdated` (`check.updated`), `KindAccountWorkflowEvent` (`account.workflow`).
    - Collaboration & system wakeups: `KindChangesetEvent`, `KindNotification`, `KindSliceEvent`, `KindRunnerEvent`, `KindCommitPublished`, `KindCLIReleaseReady`, and local `KindBusReconnected`.
  - **Account-scoped runner delivery (`server/service/runner.go`):** `KindWorkflowRunQueued` and `KindWorkflowRunCancel` route strictly to connected runners authorized for the target account (enrolled in pools, exposed to the account/slice, or owned by an account admin), preventing cross-tenant job or cancellation leakage.
  - Async cluster signal handlers in `server/service/cluster_bus.go` run under a bounded semaphore (`clusterSignalConcurrency = 16`, `clusterSignalTimeout = 15s`).

### Layer 2: Unified `WatchEvents` Session Engine & Multi-Run Log Replay Contract

1. **`NotificationService.WatchEvents(WatchEventsRequest) returns (stream WatchEvent)`** (`proto/core/v1/notification.proto`, `server/service/notification/{watch_session.go,watch_reconcile.go}`):
   - **Subscription targets & per-stream caps:**
     - `changeset_ids` + `run_ids` (combined cap `maxWatchTargets = 64`),
     - `slice_refs` (`maxWatchSlices = 16`),
     - `account_runners` (`maxWatchAccountRunners = 8`),
     - `account_workflows` (account-level workflow/run feed),
     - `log_run_ids` (`maxWatchLogRuns = 8`) paired with per-run resume map `log_after_seq` (`map<string, int64>`),
     - `include_inbox`, `include_snapshot`, and `since_cursor`.
   - **Authorization & subscribe-before-load:** Every requested target is authorized upfront strictly against `subjectID` (`authz.ActionRead` and centralized run/log access checks so private-folder run logs never leak to lower-privilege viewers). `RunWatchSession` subscribes to all matching `WatchHub` topics **before** running the initial `reconcile(ctx, true)` pass so no transition between snapshot load and live listening can be missed.
   - **Monotonic `since_cursor` catch-up & `"resync"` recovery:**
     - When `since_cursor` is a `"seq:<N>"` cursor and `eventbus.Bus` is configured, initial reconciliation checks `SeqBounds` (`earliest`, `latest`). If the cursor fell behind retention or ahead of bounds (`sinceSeq < earliest || latest < sinceSeq`), the session emits `{Kind: "resync"}` immediately.
     - Otherwise it queries `AfterSeq(ctx, sinceSeq, filter, domainEventReplayLimit)` (`domainEventReplayLimit = 500`) to replay missed `slice_refs`, `review.updated`, `changeset.updated`, `check.updated`, `workflow.run_updated`, `runner.updated`, and inbox (`notification.created` / `notification.updated`) events. If replay hits `domainEventReplayLimit`, an explicit `{Kind: "resync"}` event is emitted.
     - During live streaming, internal channel overflow or `clusterbus.KindBusReconnected` triggers an explicit `{Kind: "resync"}` frame followed by full storage reconciliation.
   - **Multi-Run Log Replay Contract (replaces retired `CheckService.StreamCheckRun`):**
     - `log_after_seq` tracks independent exclusive per-run resume cursors across up to `maxWatchLogRuns = 8` simultaneously tailed `run_...` executions.
     - Each `run.log` event carries `(run_id, execution_epoch, stream, seq, chunk)` (max 64 KiB/frame; max 16 MiB retained live window in `workflow_run_logs`; archived boundary at `log_archived_seq` served via paginated `WorkflowService.ListRunLogs`).
     - **Gap detection:** If `after_seq + 1 < run.min_retained_seq`, the server emits a `run.log.gap` control frame (`run_id`, `dropped_through_seq`, `truncated_reason`) before resuming live frames. Multi-step pipelines emit separate per-step streams by child `run_id` (deterministic, no nondeterministic interleaving). Local `gs ci` `user_attestation` evidence logs are read separately via `CheckService.GetCheckEvidenceLog`.
   - **Delivery-safe state tracking:** Fingerprints and watermarks (`seenCS`, `seenChecks`, `seenRuns`, `seenNotifs`, `seenRunners`, `logOffsets`, `forceCS`) are updated **only after** `sendEvent` returns `nil`, guaranteeing that a failed or timed-out send never swallows an unacknowledged transition.
   - **Keepalives, safety reconcile & QoS exemption:**
     - Emits `{Kind: "heartbeat"}` frames every 20 seconds (`WatchHeartbeatInterval = 20s`) when `EmitHeartbeats` is true (`WatchEvents`), and runs a periodic safety-net reconcile every 30 seconds (`WatchReconcileInterval = 30s`) even when heartbeats are disabled (such as `RunnerService.Connect`).
     - Exempted from QoS active RPC concurrency accounting in `server/internal/qos/qos.go` alongside `RunnerService/Connect`.

### Layer 3: Reusing `RunnerService.Connect` & Local Unix Socket Multiplexing

- **Protocol extension (`proto/core/v1/runner.proto`, `server/service/runner_connect.go`):**
  - `RunnerMessage.subscribe_events` (`SubscribeEvents`) carries full parity with `WatchEventsRequest` (`changeset_ids`, `run_ids`, `include_inbox`, `slice_refs`, `account_runners`, `account_workflows`, `log_run_ids`, `log_after_seq`, `since_cursor`). An empty message unsubscribes.
  - `ServerMessage.event_notice` (`WatchEvent`) pushes authorized events over the existing `Connect` stream, reusing its 20-second `Ping`/`Heartbeat` keepalive.
  - **Security invariant:** `SubscribeEvents` runs `RunWatchSession` with `SubjectID: subjectID` and `SkipUnauthorized: true`, authorizing strictly against the connecting principal and never elevating access through `runner_slice_exposures`.
  - **Backpressure, cursor carry-forward & selective retry:**
    - `runnerEventSink` waits up to `runnerEventSendTimeout = 500ms` to enqueue onto `conn.Send`, returning `codes.ResourceExhausted` rather than silently dropping events, and records `lastEventCursor` only after enqueue succeeds.
    - When a new `SubscribeEvents` filter replaces an active inbox subscription without an explicit `since_cursor`, `prevCursor` is carried forward into the replacement session so zero inbox notifications are lost across the swap.
    - The session goroutine retries (waiting 250ms, resuming from `lastEventCursor`, and emitting a `"resync"` hint) **only** on `codes.ResourceExhausted`; closed pipes and non-retryable errors exit immediately.
- **Event-listener-only mode (`--events-only`, runtime `"events"`):**
  - `gs runner start --events-only` / `gs runner install --events-only` runs without Docker/Podman (`DetachAfter = 0`).
  - Excluded from runner pool dispatch and Doorbell provisioning, and defensively refuses `AssignRuns` on the client (`cli/internal/runnerd/daemon_events.go`).
- **Local Unix Socket Fan-Out (`cli/internal/runnerd/events_{socket,subscriber,relay,socket_server}.go`):**
  - On Unix, `gs runner start` binds `~/.gitslice/runner-events.sock` (mode `0600` in a `0700` `~/.gitslice` directory; overridable via `--events-socket` / `GITSLICE_RUNNER_EVENTS_SOCK`, or `"none"`/`"off"`/`"false"`/`"0"` to disable; disabled on Windows).
  - Uses a single `*bufio.Reader` with `readBoundedLine` (64 KiB handshake cap, 4 MiB event frame cap) so buffered bytes after newlines are never lost between handshake and event streaming.
  - Verifies normalized `ServerAddr` and constant-time `TokenFingerprint` (SHA-256 prefix) before attaching. If a runner is detached in standby, dialing wakes it via `WakeStandby` (up to `eventsSocketWakeWait = 2s`).
  - `eventRelayHub` supports full `WatchEventsRequest` parity (`ChangesetIDs`, `RunIDs`, `SliceRefs`, `AccountRunners`, `AccountWorkflows`, `LogRunIDs`, `LogAfterSeq`, `SinceCursor`, `IncludeInbox`, `IncludeSnapshot`), computes the sorted union and earliest cursor across attached subscribers, and syncs `SubscribeEvents` upstream (`eventsSocketSyncTimeout = 5s`) **before** writing `{"ok":true}` so early events buffer cleanly in `sub.events` (`eventsSocketSubBuffer = 128`).
  - **Slow-subscriber eviction & liveness:** If a local subscriber's `sub.events` buffer fills, `fanOut` evicts and closes that subscriber (and re-syncs upstream subscriptions) instead of dropping frames, causing the CLI client to observe EOF and fail over from `lastCursor`. The socket writes a local heartbeat frame every 30 seconds (`eventsSocketKeepaliveInterval = 30s`), and `DialEventsSocket` enforces a 95-second read timeout (`eventsSocketReadTimeout = 95s`). While any subscriber is attached, `Daemon.HasEventSubscribers()` keeps idle detach disabled; if the upstream `Connect` stream drops, `disconnectAll` closes all local subscribers immediately.

### Layer 4: CLI Experience

- **Resilient stream client (`cli/internal/events/stream.go`):**
  - `OpenPushEventStream` attempts the local runner Unix socket first (unless `--direct` is set), tracks `lastCursor` and `logAfterSeq` across every non-heartbeat event, and seamlessly fails over to direct `NotificationService.WatchEvents` carrying forward `lastCursor` if the socket is unavailable, times out, or disconnects mid-watch.
  - Direct streams reconnect with exponential backoff (1s → 5s cap) carrying `lastCursor` (and setting `IncludeSnapshot: true` for changeset/run watches), while aborting immediately on non-retryable gRPC status codes (`InvalidArgument`, `Unauthenticated`, `PermissionDenied`, `NotFound`, `Unimplemented`, `FailedPrecondition`).
- **`gs workflow watch [changeset|run-id]` (alias `gs wf watch`, `cli/internal/cmd/workflow/watch.go`):**
  - Watches check verdicts and workflow runs on a changeset (default: current workspace changeset), a specific unified `wrun_...` ID (auto-detecting positional `wrun_...`/`run_...` or `--run <wrun_...>`), post-merge `--event push` runs, or live inbox notifications (`--inbox`, with optional `[changeset]` / `--changeset <id>`, repeatable/comma-separated `--kind <kind>...`, and `--once`).
  - Supports `--fail-fast`, `--timeout <duration>` (default `30m`), `--json` (NDJSON stream or final summary), and `--direct` (bypass local runner socket reuse).
  - Tracks superseded patchsets (`supersededPatchsets`) as `changeset.updated` advances `current_patchset_id` so verdicts or runs from older patchsets never satisfy or fail a watch.
  - Handles `"resync"` frames by refreshing watched changesets, check verdicts (`CheckService.ListChecks`), and workflow runs (`WorkflowService.GetRun`) from storage.
  - `watchInbox` maintains a bounded FIFO set (`maxSeenNotifIDs = 4096`) to deduplicate notification IDs across reconnects or cursor replays.
- **`gs workflow run -f`, `gs workflow logs -f`, and `gs workflow runs --watch` (`cli/internal/cmd/workflow/{follow,runs}.go`):**
  - Replace polling with a unified durable+push follower state machine (`subscribe-before-snapshot`, multi-page >1,000-chunk gap recovery, dynamic single-active-child pipeline subscription, skipped-step rendering, mandatory final child sweep, `--timeout`, `--jsonl` streaming, single-doc `--json`, mid-follow supersession, and `view:` `/runs/<id>` URLs). `gs workflow runs --watch` subscribes to `account_workflows` / `changeset_ids` plus in-flight `run_ids` via `WatchEvents`.
- **`gs submit`, `gs create --submit` & `gs land --wait` (`cli/internal/cmd/changeset/{wait.go,land_watch.go}`):**
  - Use `events.StartChangesetPushWakeup` (waking on `check.updated`, `changeset.updated`, `workflow.run_updated`, and `resync`) to break out of retry and publish-poll sleeps immediately while keeping periodic timers as a fallback.

### Layer 5: Web UI Multiplexing (`//gitslice/web`)

- **`LiveEventsProvider` & `LiveEventsManager` (`src/components/LiveEventsProvider.tsx`, `src/lib/liveEvents/{scope,cachePatchers,eventRouter,manager}.ts`):**
  - Mounts a single per-tab multiplexed `NotificationService.WatchEvents` stream above routes inside the authenticated app shell.
  - Views register declarative watch scopes via `useWatchScope`; `LiveEventsManager` merges and debounces active scopes (`DEFAULT_SCOPE_DEBOUNCE_MS = 100ms`) within server caps (`64` explicit targets, `16` slice refs, `8` account runners, `8` log run IDs with independent `log_after_seq` cursors), tracks `lastCursor` across reconnects (exponential backoff 1s → 30s with jitter) and background tab pauses (`DEFAULT_HIDDEN_PAUSE_MS = 15s`), and exposes connection health via `useLiveEventsStatus` so components disable polling while connected and degrade to `LIVE_EVENTS_FALLBACK_POLL_MS = 15s` polling only when disconnected.
  - Patches TanStack Query caches directly for structured payloads (`notification.created`, `notification.updated`, `check.updated`, `workflow.run_updated`, `runner.updated`, `run.log`, and `run.log.gap` via `useRunLogListener` callbacks), debounces targeted query invalidations (`DEFAULT_INVALIDATION_DEBOUNCE_MS = 150ms`) for `changeset.updated`, `review.updated`, `issue.updated`, `release.updated`, and `mirror.updated`, and invalidates all active watched scopes on `"resync"`.

## Trade-offs & Non-Goals

- **Lightweight SQL `domain_events` log (no external Kafka/NATS broker):** Reconnect catch-up and monotonic `"seq:<N>"` cursors are backed by a single `domain_events` table in the existing PostgreSQL or MySQL 8.4+/TiDB store with a 7-day rolling retention window. This avoids introducing an external message broker for single-VM and self-hosted deployments while preserving exact replay within retention and falling back cleanly to explicit `"resync"` against authoritative tables when a cursor expires or overflows.
- **Run logs stay in the unified `workflow_run_logs` table:** Incremental `run.log` chunks are high-volume and persisted in `workflow_run_logs(run_id, seq)` (with archived overflow in object storage). They are intentionally excluded from `domain_events` and bridged across replicas solely via compact `KindWorkflowRunLog` wakeups so verbose build logs never bloat `domain_events` or evict control-plane cursors.
- **No cross-account elevation on shared runners:** A shared runner pushes `WatchEvents` only for targets its authenticated identity can read (`authz.ActionRead`), and `KindWorkflowRunQueued`/`KindWorkflowRunCancel` signals are filtered strictly to runners authorized for the job's account. Local CLI processes authenticated as a different principal or targeting a different server automatically fall back to direct `NotificationService.WatchEvents` with their own credentials.
