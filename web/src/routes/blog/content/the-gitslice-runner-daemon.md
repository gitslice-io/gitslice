---
title: "The Gitslice Runner Daemon: Push Events by Default, Self-Hosted CI on Demand"
dek: How one lightweight background process turns polling loops into sub-second push wakeups for coding agents and workstations — and optionally turns any Linux or macOS machine into an isolated CI and deploy runner.
date: 2026-12-06
category: Automations
tags:
  - runners
  - agents
  - ci
keywords:
  - Gitslice runner daemon
  - coding agent push notifications
  - self-hosted CI runner
  - gs auto watch
  - gs runner start
  - events-only daemon
  - outbound-only CI runner
  - real-time CI status
imageAlt: "The Gitslice runner daemon multiplexing real-time push events over a single outbound connection with optional containerized CI execution"
highlights:
  - Push events by default
  - Zero polling loops
  - Optional self-hosted CI
---

Coding agents spend a surprising share of their wall-clock time — and token budget — waiting. They push a patchset, wait for required checks, poll again five seconds later, check whether a human approved the changeset, and poll post-merge deploys until everything goes green.

The Gitslice **runner daemon** (`gs runner`) is a single lightweight background process designed to eliminate that waiting loop. Out of the box, running it in `--events-only` mode gives your workstation or coding agent instant server push notifications over one shared outbound connection — with no Docker required and no CI execution enabled. When you also want fast, zero-markup CI or targeted deploy compute on your own hardware, the exact same daemon optionally runs isolated containerized checks and `runs_on` automation jobs.

## 1. One outbound connection, two jobs

Most developer tools split local event listening and CI execution into separate daemons, webhooks, or polling scripts. Gitslice combines them behind a single outbound-only connection that works cleanly behind NAT and corporate firewalls without inbound ports or SSH keys.

```mermaid
flowchart LR
  CLI["gs submit / gs auto watch"] -->|"local socket (0600)"| Daemon["gs runner daemon"]
  Daemon -->|"single outbound stream"| Gitslice["Gitslice"]
  Gitslice -->|"push events (checks, deploys, approvals)"| Daemon
  Gitslice -.->|"optional CI & runs_on jobs (when opted in)"| Daemon
  Daemon -.->|"isolated Docker / Podman"| Containers["Check & automation containers"]
```

On macOS and Linux, the running daemon exposes a user-private Unix socket at `~/.gitslice/runner-events.sock` (mode `0600`). Whenever you or a coding agent run `gs submit` or `gs auto watch`, the CLI automatically attaches to that socket, multiplexes its watch filters onto the daemon's live stream, and receives check transitions, post-merge automation updates, and inbox approvals in milliseconds. If no runner daemon is running on the machine, the CLI falls back transparently to a direct streaming connection.

## 2. Default for coding agents: `--events-only`

Every coding agent environment — even a minimal container or laptop without Docker — benefits from instant push notifications. Starting the daemon with `--events-only` keeps it strictly in event-listener mode:

```bash
# Start in the foreground (or background in an agent sandbox)
gs runner start --events-only

# Or install as a persistent background user service (launchd on macOS, systemd on Linux)
gs runner install --events-only --name agent-events
```

In `--events-only` mode:

- **No container runtime required:** It skips container checks and runs anywhere the `gs` binary runs.
- **Never executes CI checks:** It cannot be assigned to a CI pool, never receives check payloads, and never accesses slice secrets.
- **Persistent connection by default:** It stays connected with periodic keepalive heartbeats so local `gs submit` and `gs auto watch` commands wake immediately with zero reconnect delay.

Once running, agents never need sleep timers or polling scripts:

```bash
# Wait for all checks on a changeset, exiting non-zero with log tails on the first failure
gs auto watch --changeset <id> --fail-fast

# Watch post-merge deploy automations triggered on push
gs auto watch --changeset <id> --event push

# Block cleanly at zero agent tokens until a human approves or lands a changeset
gs auto watch --inbox --once --json
```

`gs submit` also listens on the same push stream automatically, so it lands your changeset the moment its final required check passes instead of waiting for a fixed retry timer.

```compare
title: Choosing how to run gs runner
columns:
  - Capability
  - No local daemon
  - gs runner --events-only
  - gs runner (full CI mode)
rows:
  - - Push wakeups for gs auto watch & gs submit
    - Direct stream per command
    - Shared local socket (instant)
    - Shared local socket (wakes from standby)
  - - Docker or Podman required
    - No
    - No
    - Yes (for containerized checks)
  - - Executes CI checks or runs_on jobs
    - No
    - Never
    - Only when explicitly exposed / assigned
  - - Best fit
    - One-off CLI use
    - Coding agents & everyday laptops
    - Build boxes, Mac Studios & deploy VMs
```

## 3. Optional: turn any machine into a CI & deploy runner

When a workstation, build server, or deploy VM has Docker or Podman (or runs targeted deploy scripts), omitting `--events-only` turns the same daemon into a self-hosted CI and automation runner:

```bash
# 1. Check auth, container runtime, free disk, and toolchains
gs runner doctor

# 2. Install as a persistent user service
gs runner install --account <account> --name mac-studio --concurrency 4

# 3. Assign the runner to your account pool (inherited by every slice) or a single slice
gs account set-runner <account> <runner-id>
# Or add a second machine for automatic failover:
gs account set-runner <account> <backup-runner-id> --add
```

In full mode, one process handles both containerized CI checks (including `image`, Dockerfile `build`, and sidecar `services` from [`.gitslice/automations.yaml`](/doc/automations)) and targeted `runs_on` automation jobs routed by server-trusted labels (`gs runner label <runner-id> ci linux gpu`). When idle, it automatically detaches to standby while remaining `online` — waking immediately whenever a CI check queues or a local `gs auto watch` attaches.

```callout
type: tip
title: Automatic failover and zero per-minute markups
body: Assign multiple runners to an account or slice pool and Gitslice dispatches each run to the first online runner with free slots, automatically rerouting queued work if one machine disconnects. Inspect throughput and queue/run latency percentiles anytime with `gs runner stats`.
```

## 4. Security boundaries you can rely on

Giving one daemon both event push and optional CI execution only works if their permissions never bleed into each other. The runner daemon enforces four strict guarantees:

- **Explicit opt-in for CI execution:** An `--events-only` daemon can never execute CI jobs. Even a full runner executes nothing for any slice until an owner explicitly exposes or assigns it (`gs runner expose`, `gs account set-runner`, or `gs slice set-runner`).
- **Event visibility is isolated from CI exposure:** Event subscriptions are always authorized strictly against the signed-in account's own read permissions. Exposing a shared runner to execute checks for another slice never grants that runner permission to subscribe to events from private slices it cannot read.
- **Credential-matched local socket:** `~/.gitslice/runner-events.sock` is created with `0600` permissions inside a `0700` directory. Local CLI watchers only reuse the socket when their server address and credential fingerprint match the runner's; otherwise the CLI transparently opens its own authenticated stream.
- **Isolated check execution:** Containerized checks run with outbound network access denied by default (unless an automation explicitly declares `network: true`), host credentials stripped from the environment, and declared secrets automatically masked in logs and summaries.

## 5. Get started

If you are setting up a coding agent (see the [Agents docs](/doc/agents)), install the CLI and skill and start the event-listener daemon right after onboarding:

```bash
curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh
gs runner install --events-only --name agent-events
```

When you are ready to run CI checks or targeted deploys on your own hardware, walk through the [Runners documentation](/doc/runners) and [Automations & CI guide](/doc/automations) to configure container pools, failover, and `runs_on` labels.
