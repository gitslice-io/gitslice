---
title: "Disjoint Slices, Real Boundaries: Escaping the Git Monorepo vs. Polyrepo Trap"
dek: "We split Gitslice's own codebase into ten standalone Go modules and disjoint sibling slices—keeping private ops out of our public mirror while preserving atomic cross-layer changes under one source graph."
date: 2026-12-06
category: Architecture
tags: [Architecture, Slices, Go Modules, Monorepo]
keywords:
  - Gitslice disjoint slices
  - monorepo vs polyrepo vs slices
  - Go multi-module architecture
  - coding agent blast radius
  - public and private slices
  - declarative slice manifests
  - folder-scoped governance
imageAlt: "Disjoint Slices, Real Boundaries — enforcing compile-time, permission, and deploy boundaries without polyrepo overhead"
highlights:
  - 10 Standalone Go Modules
  - Public OSS + Private Ops in One Graph
  - Atomic Cross-Layer Landings
---

Every growing engineering organization eventually hits the same architectural wall in Git: you have to choose between a **monorepo** and **polyrepos**, and both choices fail in opposite ways.

In a **Git monorepo**, cross-layer refactors are atomic—you can update a protobuf schema, implement the server handler, add a CLI flag, and document it in the web app in one commit. But the repository itself offers almost no real boundaries. Internal packages bleed across layers, frontend or ops agents check out and reason over the entire backend, public and private directories cannot cleanly share one history, and every CI pipeline tends to accrete into one giant root workflow.

In **Git polyrepos**, you get hard compile, visibility, and deploy boundaries. You also inherit a tax on every cross-cutting change: four pull requests across four repositories, version-bump choreography, skew between clients and servers, and broken intermediate states whenever an interface evolves.

Gitslice was designed to eliminate that false binary. Because we self-host Gitslice on Gitslice itself, we recently reorganized our own account (`/gitslice`) into **disjoint directories, ten standalone Go modules, and declarative domain slices**—without giving up atomic cross-layer commits. Here is why we did it, how we executed it, and how it compares to Git.

```metrics
title: Gitslice's Own Boundary Split
items:
  - label: Go Modules
    value: "10"
    detail: proto, contracts, core, vfs, client (+2), server, cli, root
    accent: emerald
  - label: Server-Private Packages
    value: "30"
    detail: Locked under server/internal/ — compiler-blocked from CLI
    accent: sky
  - label: Disjoint Root Slices
    value: "8+"
    detail: web, workers, ops (private), plugins, automations, server, cli, src
    accent: violet
  - label: Cross-Slice Tax
    value: "0 PRs"
    detail: One atomic changeset via gitslice:home when layers move together
    accent: amber
```

---

## 1. Why We Broke Up Our Own Monolith

Even though our storage kernel (`core/`, `vfs/`, `client/`) was already split into reusable Go modules, the rest of `/gitslice/src` had grown into a classic single-folder monolith:

1. **A 60-package flat `internal/` soup.** Because Go's `internal/` visibility rule applies at the parent directory, placing all 60 packages directly under `src/internal/` meant *any* package in the repository could import *any* other package. When we traced the actual import graph, 30 packages were strictly server-only (`postgres`, `storage`, `gitcompat`, `secretbox`, `automations`) and 6 were strictly CLI/daemon-only (`cli`, `agentd`, `checkexec`, `mountd`, `remoteshell`, `selfupdate`). Worse, a single accidental import—`mountd` importing `internal/qos` for a priority header constant—transitively pulled server-side metrics and auth context into the `gs` CLI binary.
2. **Public open-source code mixed with private production ops.** Our public slice `gitslice:gitslice` mirrors `/gitslice/src` to GitHub. Yet production VM activation scripts, release pipelines, edge-worker configs, the web app, and coding-agent plugin bundles were all living under that same `/gitslice/src` root alongside the open-source Go server and CLI.
3. **Over-broad agent blast radius.** Coding agents working on web documentation, edge workers, or CLI ergonomics should not have database migrations, production deploy scripts, or unrelated subsystems sitting in their workspace—even when those subsystems live in the same source graph.

We wanted **three real boundaries at once**:

- **Compile-time boundaries:** The Go compiler and module resolver physically reject server↔CLI cross-imports, and narrow slices compile and test standalone (`GOWORK=off go test ./...`).
- **Visibility, RBAC, and secret boundaries:** Production ops live in a private directory and slice that never touches the public mirror, while folder-scoped [secrets](/doc/secrets) and `owners.yaml` stay bound to the directories they govern.
- **Independent CI and deploy units:** Each domain owns its own `.gitslice/automations.yaml` and ships on its own cadence without dragging unrelated builds.

---

## 2. How We Structured `/gitslice`

Instead of stuffing everything under one root or fracturing into disconnected Git repositories, we promoted independent runtimes to **disjoint sibling directories directly under `/gitslice/`**, split the Go core into **independent modules with a strict DAG**, and layered **declarative slices** over them via `/gitslice/.gitslice/slices/*.yaml`.

```mermaid
flowchart TB
  Home["gitslice:home (private umbrella · /gitslice)"]
  OSS["gitslice:gitslice (public OSS mirror · /gitslice/src)"]

  subgraph Account["Account Root (/gitslice)"]
    Ops["/gitslice/ops\n(gitslice:ops · private)"]
    Web["/gitslice/web\n(gitslice:web)"]
    Workers["/gitslice/workers\n(gitslice:workers + gs-exec)"]
    Plugins["/gitslice/plugins\n(gitslice:plugins)"]
    Autos["/gitslice/automations\n(gitslice:automations)"]

    subgraph Src["/gitslice/src (Go Core + Self-Host Deploy)"]
      Proto["proto/ (go.mod)"]
      Core["core/ · vfs/ · client/ (go.mod)"]
      Contracts["contracts/ (go.mod)"]
      Server["server/ (go.mod + server/internal/*)"]
      CLI["cli/ (go.mod + cli/internal/*)"]
      Deploy["deploy/"]
    end
  end

  Home -. "atomic cross-domain changesets" .-> Account
  OSS -. "public Git mirror" .-> Src
  Contracts --> Proto
  Contracts --> Core
  Server --> Contracts
  CLI --> Contracts
  CLI --> Core
```

### Step 1: Untangle leaks and enforce Go module walls

Before moving a single directory out of `src/`, we cleaned up the Go dependency graph:

- **Extracted pure wire contracts.** We moved the priority header constants and gRPC metadata context helpers out of `internal/qos` into `contracts/qoswire`, and moved `auth/servicetoken` into `contracts/servicetoken`. The server-side load-shedding controller (`server/internal/qos`) simply re-exports those wire types.
- **Split `internal/` into four new Go modules alongside `core/`, `vfs/`, and `client/`:**
  - `proto/` (`gitslice.io/gitslice/proto`) — canonical protobuf API & `.gitslice/*.yaml` config schemas. Zero internal deps.
  - `contracts/` (`gitslice.io/gitslice/contracts`) — pure YAML config parsers, `configvalidate`, `model`, `mcpserver`, `qoswire`, `servicetoken`, and shared domain primitives. Zero database, HTTP server, or CLI framework deps.
  - `server/` (`gitslice.io/gitslice/server`) — backend server wiring, `server/service/`, storage/Postgres drivers, standalone `server/cmd/{gitslice-server,gitslice-admin}`, and **30 server-only packages locked inside `server/internal/`**.
  - `cli/` (`gitslice.io/gitslice/cli`) — Cobra commands, `cli/mountd/`, standalone `cli/cmd/gs`, and local daemon packages locked inside `cli/internal/`. Zero imports of `server`, `pgx`, or cloud storage SDKs—not even in unit tests (the 19 in-memory CLI↔Server integration tests moved to the umbrella `tests/climem/` suite).
- **Wired a root `go.work` plus thin `cmd/` shims.** Full-stack developers get seamless cross-module editing via `go.work` and external users keep `go install gitslice.io/gitslice/cmd/gs@latest`, while CI runs `GOWORK=off go test ./...` inside every module individually to guarantee standalone builds never silently regress.

### Step 2: Lift independent runtimes out of `/gitslice/src`

Next, using `gitslice:home` (`/gitslice`) as the private maintainer umbrella, we moved independent runtimes to disjoint sibling directories under `/gitslice/`:

- **`/gitslice/ops` (`gitslice:ops`, private):** Production VM activation scripts, release pipelines, and deployment runbooks moved out of the public OSS tree into a private slice.
- **`/gitslice/web` (`gitslice:web`):** The TanStack Start web app, documentation, and blog—with its own `.gitslice/automations.yaml` for tests and deployment.
- **`/gitslice/workers` (`gitslice:workers`):** All four edge workers—absorbing the tiny stdlib-only `gs-exec` helper directly into `workers/automation-dispatch/gs-exec/` so container builds are completely self-contained.
- **`/gitslice/plugins` (`gitslice:plugins`):** The distributable coding-agent plugin bundle, mirroring how `/gitslice/automations` already lives as a sibling slice.
- **`/gitslice/src` (`gitslice:gitslice`, public):** Stays focused on the open-source Go core, protobuf contracts, self-hosted `deploy/` stack, and cross-module integration tests—mirrored cleanly to GitHub.

### Step 3: Codify narrow slices with file-backed manifests

With disjoint directories in place, we declared narrow slices in `/gitslice/.gitslice/slices/*.yaml` (documented in [Config Reference](/doc/config)):

```yaml title=/gitslice/.gitslice/slices/cli.yaml
version: 1
description: Gitslice CLI, local FUSE/NFS mountd, and shared contracts
paths:
  - /gitslice/src/proto
  - /gitslice/src/contracts
  - /gitslice/src/core
  - /gitslice/src/vfs
  - /gitslice/src/client
  - /gitslice/src/cli
```

```yaml title=/gitslice/.gitslice/slices/server.yaml
version: 1
description: Gitslice backend server, storage drivers, and shared contracts
paths:
  - /gitslice/src/proto
  - /gitslice/src/contracts
  - /gitslice/src/core
  - /gitslice/src/client
  - /gitslice/src/server
```

Because **every Gitslice workspace preserves canonical `/<account>/<dir>` paths**, a relative `replace` directive like `gitslice.io/gitslice/core => ../core` in `cli/go.mod` resolves to the **exact same filesystem path** whether you checked out `gitslice:cli`, `gitslice:gitslice`, or `gitslice:home`. No path remapping, no submodule SHA pinning, no `git subtree` hacks.

And because **policies attach to directories, not slices**, `owners.yaml`, `automations.yaml`, and folder secrets apply identically no matter which slice opens a changeset. A CLI agent checked out on `gitslice:cli` gets read access to `proto/` and `contracts/` so it can compile locally, while `proto/.gitslice/owners.yaml` still enforces API-owner review if it proposes a schema change.

---

## 3. How This Compares to the Git Model

```comparison
title: Git Monorepo vs. Git Polyrepos vs. Gitslice Disjoint Slices
columns: [Dimension, Git Monorepo, Git Polyrepos, Gitslice Disjoint Slices]
rows:
  - [Cross-layer changes (proto + server + CLI + web), "Atomic in 1 commit", "Multi-PR dance + version bumps + skew", "Atomic in 1 changeset via umbrella slice (gitslice:home)"]
  - [Public + private code in one graph, "Not possible (whole repo is public or private)", "Separate repos; hard to coordinate changes", "Native: private /gitslice/ops beside public /gitslice/src"]
  - [Compile-time & dependency isolation, "Easy to leak via shared root go.mod / internal/", "Hard isolation per repo", "Hard isolation via per-dir go.mod + nested internal/ + GOWORK=off CI"]
  - [Permission & agent blast radius, "Everyone & every agent sees the whole repo", "Per-repo RBAC, but breaks shared-contract dev", "Narrow multi-path slices (gitslice:web, gitslice:cli, gitslice:server)"]
  - [Partial checkouts & relative paths, "git sparse-checkout still downloads repo history & breaks assumptions", "Each repo roots at / — relative links break across repos", "Account-rooted canonical paths (/gitslice/<dir>) keep ../core identical everywhere"]
  - [Policy, secrets & CI ownership, "Centralized root workflows; secrets scoped to whole repo", "Duplicated CI & secret sprawl across repos", "Folder-scoped .gitslice/{owners,automations,merge}.yaml + folder secrets"]
```

### Why `git sparse-checkout` and submodules don't get you here

Teams often ask whether `git sparse-checkout` or `git submodule` achieves the same result in Git:

- **`git sparse-checkout` is purely a client-side working-tree filter.** It does not enforce server-side visibility or RBAC (you still cannot keep `/gitslice/ops` private inside a public Git repo), it does not give you per-folder secret isolation, and every checkout still operates against the same repo-wide permissions and mirror boundary.
- **`git submodule` / `git subtree` give you repo isolation at the cost of atomicity.** Changing a shared contract requires landing and tagging the upstream repo, bumping a commit pointer in each downstream repo, and living with version skew between them.

In Gitslice, **directories are the unit of policy and compilation, while slices are composable views over those directories**. You can give a frontend agent `gitslice:web`, give a backend agent `gitslice:server`, mirror `gitslice:gitslice` publicly to GitHub, lock `gitslice:ops` to private maintainer access, and still land a single atomic changeset across all of them from `gitslice:home` whenever a system-wide refactor calls for it.

---

## Explore It Yourself

Every pattern in this post is live on Gitslice's own public configuration and documentation:

- Read the [Concepts](/doc/concepts) guide for how slices, changesets, and folder ownership work together.
- Browse the auto-generated [Config Reference](/doc/config) for `.gitslice/{owners,automations,merge,hooks,agent}.yaml` syntax.
- See [Git Mirrors](/doc/mirrors) and [Automations](/doc/automations) to connect public slices to GitHub while keeping private ops isolated.
