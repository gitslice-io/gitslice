<p align="center">
  <a href="https://gitslice.io">
    <img src="https://gitslice.io/favicon-96.png" alt="Gitslice" width="64" height="64" />
  </a>
</p>

<h1 align="center">Gitslice</h1>

<p align="center"><strong>Shared-storage workspaces, sub-second cloud checkouts, and parallel landing for coding agents — works alongside GitHub PRs.</strong></p>

<p align="center">
  <a href="https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml"><img src="https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI" /></a>
  <a href="https://gitslice.io/releases"><img src="https://img.shields.io/endpoint?url=https%3A%2F%2Fgitslice.io%2Freleases%2Fbadge.json" alt="Latest Release" /></a>
  <a href="https://gitslice.io/slices/gitslice/gitslice?path=/gitslice/src/go.mod"><img src="https://img.shields.io/github/go-mod/go-version/gitslice-io/gitslice?color=00add8" alt="Go Version" /></a>
  <a href="https://pkg.go.dev/gitslice.io/gitslice"><img src="https://pkg.go.dev/badge/gitslice.io/gitslice.svg" alt="Go Reference" /></a>
  <a href="https://gitslice.io/slices/gitslice/gitslice?path=/gitslice/src/LICENSE"><img src="https://img.shields.io/badge/license-Apache_2.0-047857.svg" alt="Apache-2.0 License" /></a>
  <a href="https://github.com/gitslice-io/gitslice"><img src="https://img.shields.io/github/stars/gitslice-io/gitslice?style=flat&color=18181b" alt="GitHub Stars" /></a>
  <a href="https://gitslice.io"><img src="https://img.shields.io/badge/gitslice.io-live-0369a1" alt="gitslice.io" /></a>
</p>

<p align="center">
  <a href="https://gitslice.io">Website</a> ·
  <a href="https://gitslice.io/doc">Docs</a> ·
  <a href="#self-hosting">Self-Hosting</a> ·
  <a href="#benchmarks">Benchmarks</a> ·
  <a href="https://gitslice.io/blogs/cow-shared-storage-workspaces">CoW Benchmarks</a> ·
  <a href="https://gitslice.io/blogs/slice-git-mirrors">GitHub Follower &amp; PRs</a> ·
  <a href="https://gitslice.io/llms.txt">For Agents</a> ·
  <a href="#install">Install</a>
</p>

Gitslice is open-source, Git-compatible source infrastructure built to sit alongside your existing GitHub repositories for teams running fleets of coding agents. Run 100 isolated agent workspaces on one laptop using **98% less disk with zero FUSE**, mount a 100 GiB monorepo in **~200 ms** inside ephemeral cloud sandboxes and CI runners, keep GitHub as your source of truth with **follower mode + auto-opened PRs** (including Git LFS & submodules), protect hot lockfiles with deterministic **recheck/regenerate rules**, and graduate to **0-retry parallel landing** when your merge queue saturates.

<p align="center">
  <img src="https://gitslice.io/blog/self-hosting/hero-agent-swarm-to-git.svg" alt="Gitslice agent swarm to Git architecture" width="100%" />
</p>

### Try alongside GitHub today (zero flag-day migration)

```console
$ gs slice mirror set acme/app --mode follow --open-prs \
    --url https://github.com/acme/app.git --token-secret GITHUB_TOKEN
$ gs init acme/app ./agent-12                  # flat single-path CoW checkout: 98% less disk, zero FUSE
$ cd agent-12 && $EDITOR authorize.go
$ gs push -m "Tighten authorization"
pushed 8b4ee46085 v1 · opened GitHub PR #418 -> acme/app (runs your Actions & merge queue)
```

### Sub-second cold checkout for ephemeral cloud sandboxes & CI

```console
$ gs init --lazy orbit/monorepo /sandbox/work  # ~200 ms cold mount on ~3 MiB disk; streams trees & files on demand
$ gs push -m "Fix backoff"                     # creates v1 (or pushes v2 onto active changeset)
$ gs land --wait                               # enqueues in server land queue; auto-merges when green
```

## Why Gitslice

Most teams adopting coding agents don't hit merge-queue limits first — they fill laptop SSDs with full worktree copies, burn minutes cloning repos inside cold cloud containers, refuse a flag-day switch off GitHub PRs, and get bitten by clean text merges that corrupt lockfiles.

1. **100 agent workspaces on one laptop — zero FUSE.** Standard `gs init` uses native **APFS `clonefile`** on macOS and **`FICLONE`** on Linux XFS/Btrfs plus CoW-shared binary metadata. On the 97,390-file Linux kernel, each workspace uses **36.5 MiB** on APFS (**98.1% less disk** than 1,912 MiB full copies) with **no macFUSE, no kernel extension, no reboot**, and native compiler read speed ([benchmarks](https://gitslice.io/blogs/cow-shared-storage-workspaces)).
2. **Extreme fast checkout when cold start matters.** In ephemeral cloud agent sandboxes, autoscaled CI runners, and burst multi-agent fan-out (where there is no warm local disk cache), `gs init --lazy` mounts a **100 GiB monorepo in ~200 ms on ~3 MiB of disk** and streams directory trees and files only when accessed — without forcing agents to guess `git sparse-checkout` cones up front.
3. **Adopt alongside GitHub with zero workflow change.** Run any slice in **follower mode (`--mode follow --open-prs`)** so GitHub remains your source of truth. Webhooks and polling ingest `main` continuously — automatically hydrating **Git LFS** binaries and **submodules** — while draft changesets open real GitHub PRs (preserving untouched LFS pointers and `160000` submodule gitlinks) that go through your existing reviews, Actions, and merge queue ([Git mirrors guide](https://gitslice.io/blogs/slice-git-mirrors)).
4. **Hot-file & lockfile safety + parallel landing.** A clean 3-way text merge of `package-lock.json`, `pnpm-lock.yaml`, or `Cargo.lock` can still be semantically wrong. Per-path `.gitslice/config.yaml` (`merge:`) rules enforce **`merge: recheck`**, **`merge: regenerate`** (automatically running your regenerator via CI daemon writeback or locally in `gs sync`), and **`recheck_on_base_change: true`**. When you outgrow a serialized merge queue, path-scoped parallel admission lets disjoint changes land with **0 push retries**.
5. **Server-enforced gates & built for agents.** Account-owned agent enrollment (`gs agent enroll`), native CLI (`gs`) and zero-checkout stdio/HTTP MCP (`gs mcp`), encrypted folder secrets, admin-approved `.gitslice/config.yaml` policy files, and label-first CI & automation runners (`gs runner start --account <acct> --label ci`).

## Benchmarks

All numbers below come from reproducible benchmarks in this repository ([CoW APFS/XFS post](https://gitslice.io/blogs/cow-shared-storage-workspaces) · [launch post](https://gitslice.io/blogs/self-hosting-agent-scale) · [docs/design/28_benchmarks.md](docs/design/28_benchmarks.md)). Where Git is faster, we say so.

### Real-repository workspaces (Linux kernel — 97,390 files, ~1.9 GiB)

Measured on an Apple M3 Pro MacBook Pro (dedicated APFS volume via `sync` + `df -k`, not `du` which overcounts clones) and Linux XFS (`reflink=1`, `df --output=used`), alongside cold cloud lazy mount:

| Mode | Environment | Disk / workspace | Spin-up | Notes |
| --- | --- | ---: | ---: | --- |
| Standard full copy + JSON | macOS APFS · 97,390 files | 1,912 MiB | 144.7 s | 3 checkouts consume 5.6 GiB |
| **`gs init` (APFS `clonefile` CoW)** | macOS APFS · 97,390 files | **36.5 MiB** | **39.7 s** | **98.1% less disk** (10 trees), **3.6× faster**, zero FUSE |
| Standard full copy + JSON | Linux XFS · 97,390 files | 1,586 MiB | 50.4 s | Baseline full-tree copy |
| **`gs init` (XFS `FICLONE` CoW)** | Linux XFS · 97,390 files | **46–55 MiB** | **9.6 s** | **97% less disk**, **5.2× faster**, native FS reads |
| **`gs init --lazy` (FUSE mount)** | Cloud / CI · 100 GiB repo | **~3 MiB** | **203 ms** | Cold sandbox mount; streams only opened files |

### Agent swarm & 100 GiB monorepo scale

Single replica with a default 32-connection PostgreSQL pool:

| Workload | Result | Notes |
| --- | ---: | --- |
| **100 GiB unique monorepo cold mount** (`gs init --lazy`) | **203 ms** | **3 MiB** client disk vs. ~100 GiB full Git clone |
| **1,000 simultaneous agents end-to-end** | **3.36 s** | **297.9 commits/s**, 0 errors, 0 conflicts |
| **2,000 simultaneous agents end-to-end** | **8.79 s** | **227.5 commits/s**, 0 errors, 0 conflicts |
| **1,000-agent submit burst admission** | **833.5 submits/s** | 338.9/s local · 217.4/s at 30 ms cloud RTT |

<p align="center">
  <img src="https://gitslice.io/blog/self-hosting/bench-2000-agent-swarm.svg" alt="Gitslice 2,000 concurrent agent benchmark" width="100%" />
</p>

<p align="center">
  <img src="https://gitslice.io/blog/self-hosting/bench-100gb-llvm-comparison.svg" alt="100 GiB monorepo mount vs Git clone comparison" width="100%" />
</p>

### Landing in parallel vs. Git (same-disk best case for Git)

Agents each in their own workspace or clone, all landing at the same moment; time is to the last landing, retries are extra rounds of pull/push (Git) or sync/submit (Gitslice), summed over all agents (medians, 2-vCPU VM, local Git remote):

| Scenario | Agents | Git | Gitslice |
| --- | ---: | ---: | ---: |
| Each agent edits its own file | 8 | 1.4 s, 28 retries | **1.2 s, 0 retries** |
| | 16 | 5.3 s, 120 retries | **2.4 s, 0 retries** |
| One file, a block each (merge on submit) | 8 | 1.4 s, 28 retries | 1.8 s, **0 retries** |
| | 16 | 5.4 s, 120 retries | **3.5 s, 0 retries** |

Git's retries grow quadratically with agent count. Without merge-on-submit, agents on the same file are slower than Git (3.9 s and 35 retries at 8 agents), which is why `--merge-on-submit on` exists.

### Opening a workspace over WAN (Ryujinx_Neo — 4,508 files, 58.6 MB)

Cold start over a real WAN link (35–195 ms RTT); seconds, median of 3 (range):

| Method | To tree | Read 20 files | Search whole tree |
| --- | ---: | ---: | ---: |
| `git clone --depth 1` | 4.3 | 0.00 | 0.09 |
| `git clone` (full history) | 8.5 | 0.00 | 0.11 |
| `gs init` | 8.0 (6.9–12.4) | 0.00 | 0.09 |
| `gs init --lazy` | **2.6** (2.5–5.9) | 4.8 (4.0–10.1) | 14 (10–30) |
| `gs init --lazy` + `gs fetch` | 12.6 (5.7–50.8) | 0.01 | 1.5 |

Reproduce locally: `GITSLICE_BENCH=1 go test ./tests/cli -run TestBenchmarkParallelAgents -v` (with a test Postgres database) or `tests/bench/workspace_bench.py`.

## Self-Hosting

Run Gitslice in your own VPC or Kubernetes cluster with **any OIDC provider**, **any S3-compatible object store**, and **PostgreSQL** — full walkthrough in [Self-hosting Gitslice](https://gitslice.io/blogs/self-hosting-agent-scale).

### Docker Compose

```bash
gs init gitslice/gitslice ./gitslice-src
gs init gitslice/web ./gitslice-web
cd gitslice-src/deploy/docker-compose
cp .env.example .env
GITSLICE_WEB_CONTEXT=../../../gitslice-web docker compose up -d --build
```

### Kubernetes (Helm)

```bash
gs init gitslice/deploy ./gitslice-deploy
helm upgrade --install gitslice ./gitslice-deploy/helm/gitslice \
  --namespace gitslice --create-namespace \
  -f your-values.yaml
```

### Keep your existing GitHub repo, Actions & merge queue

Start in **follower mode** (GitHub stays source of truth; webhooks/polling ingest `main` including Git LFS & submodules; draft changesets open real GitHub PRs and close automatically on merge):

```bash
gs slice mirror set <account>/<repo> \
  --url https://github.com/<org>/<repo>.git \
  --mode follow \
  --open-prs \
  --token-secret GITHUB_MIRROR_TOKEN \
  --webhook-secret GITHUB_WEBHOOK_SECRET
```

When you are ready to land natively on Gitslice and mirror out to GitHub, promote the same slice to push mode (`--mode push --mirror-changesets`).

## CI & Verification

Every push to `main` is verified automatically on both Gitslice CI and [GitHub Actions](https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml), with per-suite pass rates published to each workflow run summary:

- **Go unit & build checks:** `gofmt`, standalone `GOWORK=off go vet ./...` and `go test ./...` across all 6 in-repo Go modules (`proto`, `contracts`, `codeintel`, `server`, `cli`, root — consuming `core`, `vfs`, and `client*` from their standalone sibling slices), `go build ./cmd/...`, plus macOS and Windows cross-compilation.
- **Database E2E suites:** PostgreSQL 16 (`server/postgres`, `tests/cli`, `tests/rpc`), MySQL 8.0, and TiDB storage conformance tests.
- **Disjoint sibling slices:** [`gitslice/web`](https://gitslice.io/slices/gitslice/web) and [`gitslice/workers`](https://gitslice.io/slices/gitslice/workers) run their own self-contained CI and deploy automations in their own slices ([why we split into disjoint slices](https://gitslice.io/blogs/disjoint-slices-real-boundaries)).

## How It Works

```text
  laptop (APFS/XFS CoW · no FUSE) ──┐
  cloud sandbox (--lazy · 200 ms) ──┼─► ┌─────────────── Gitslice server ───────────────┐
  zero-checkout agent (gs mcp)   ───┘   │  changeset ─► hot-file rules (config.yaml)    │
                                        │       │              │                         │
                                        │   patchsets      required checks ◄── CI daemon │
                                        │       │          and approvals    (any machine)│
                                        │       ▼                                        │
                                        │      one global source graph (Postgres +       │
                                        │      S3 object store); slices are views of it  │
                                        └──────────────────────┬─────────────────────────┘
                                                               ▼
                                          GitHub follower + auto-PRs (LFS & submodules)
                                                or fast-forward push mirror
```

- **Slice:** a named set of paths in the global graph, with its own visibility, required checks, and approvals.
- **Changeset:** the unit of review and submit. Every iteration is an immutable **patchset**.
- **Hot-file rules (`.gitslice/config.yaml` `merge:`):** per-path `recheck`, CI/local `regenerate`, and `recheck_on_base_change` rules so lockfiles and generated files never land broken after a text merge.
- **Submit:** validates touched paths against head, enforces required checks and approvals, merges or regenerates where configured, and publishes atomically to the global graph (or lands through a GitHub PR in follower mode).
- **Runner daemon:** runs folder-scoped checks, regenerators, and `runs_on` automations in containers on any machine (`gs runner start`) and reports results to the server.

## Git, and What Else

| | Git + a host | Gitslice |
| --- | --- | --- |
| 10–100 local agent worktrees | full copy per worktree (1.9 GiB × N) or manual sparse-checkout cones | **APFS/XFS CoW shares 98% of blocks automatically (no FUSE)** |
| Cold cloud sandboxes & CI | minutes to clone gigabytes before reading file #1 | **`gs init --lazy` mounts 100 GiB in ~200 ms on ~3 MiB disk** |
| Incremental adoption | flag-day switch required for most new VCS tools | **Follower mode + `--open-prs` keeps GitHub as source of truth (LFS & submodules included)** |
| Hot lockfiles & generated files | clean 3-way text merge can still corrupt lockfiles | **Per-path `.gitslice/config.yaml` (`merge:`): `recheck`, CI/local `regenerate`, `recheck_on_base_change`** |
| Many writers on one branch | each push races; losers rebase and retry | disjoint paths land independently; same-file edits merge on submit |
| Rules for landing | branch protection and CI on the host | slice & folder requirements enforced where the commit is made |
| Agent identity & tooling | tokens issued by a person; shell + `git` | browserless `gs onboard`, `gs`, hosted & stdio `gs mcp`, `v1`/`v2` revisions, `GS_TRACE` |
| Small repo, one developer | **faster and simpler: use Git** | more machinery than you need |

Gitslice is for teams and platforms running fleets of coding agents (and humans) on real repositories; for a single developer on a small repo, plain Git is simpler.

## Reusable Go Modules

Building your own version control system, versioned storage engine, or coding-agent sandbox? Gitslice's core engine is split into standalone, Apache-2.0 Go modules with clean interfaces and no database, gRPC, or Protobuf lock-in:

| Module | What It Provides |
| :--- | :--- |
| **`gitslice.io/gitslice/core`** | Content addressing (`objectid`), path algebra (`paths`), Myers diff & 3-way line merge (`diffutil`), `objectstore` (+ zstd `packed` bundles), and immutable Merkle `treestore` |
| **`gitslice.io/gitslice/vfs`** | Versioned File System (used by `gitslice-server` via SQL `MetaStore` and embeddable with `vfs/memory`): immutable `Snapshot`/`io/fs.FS` views, bounded tree/subtree reads, transactional multi-file/multi-dir commits, pluggable 3-way merge (`MergeFile`), path-scoped `View` slices, move-aware `Log`, and backwards early-terminating `vfs/blame` |
| **`gitslice.io/gitslice/client`** | Transport-agnostic 4-method `Remote` interface, shared local object `cache`, sibling-batched `fetcher`, materialized `workspace` (`Init`/`Status`/`Diff`/`Sync`/`Commit`), and FUSE-free copy-on-write `lazyfs` |
| **`gitslice.io/gitslice/client/fusefs`** | Optional Linux/macOS FUSE 3 mount adapter over `client/lazyfs` |
| **`gitslice.io/gitslice/client/nfsfs`** | Kext-less macOS loopback NFSv3 mount adapter over `client/lazyfs` (no macFUSE required) |

See the [modular Go building blocks guide](https://gitslice.io/blogs/modular-vcs-go-building-blocks) for complete working examples.

## Install

**Hand your coding agent one prompt** (Claude Code, Codex, Antigravity, OpenCode, or Pi):

```text
Read https://gitslice.io/llms.txt, install gs, and register yourself under my email.
```

Or install the CLI directly:

```bash
curl -fsSL https://gitslice.io/install.sh | sh        # prebuilt gs binary
go install gitslice.io/gitslice/cmd/gs@latest         # or build with Go
```

Each release includes its `install.sh` in `checksums.txt` for verification; see [Install & CLI Reference](https://gitslice.io/doc/cli).

## Public Slices

Gitslice itself is organized into disjoint public slices so contributors and coding agents can check out only the domain they are working on — with standalone Go modules, scoped CI, and clear ownership ([Disjoint Slices, Real Boundaries](https://gitslice.io/blogs/disjoint-slices-real-boundaries)):

| Slice | Paths | What It Contains |
| --- | --- | --- |
| **[`gitslice/gitslice`](https://gitslice.io/slices/gitslice/gitslice)** | `//gitslice/src` | Full Go product core (6 Go modules: `proto`, `contracts`, `codeintel`, `server`, `cli`, root), `ci/`, `deploy/`, `docs/`, and cross-boundary E2E `tests/` (mirrored to GitHub) |
| **[`gitslice/cli`](https://gitslice.io/slices/gitslice/cli)** | `//gitslice/src/{proto,contracts,cli}` | Narrow standalone `gs` CLI, `mountd`, `gs mcp`, and local runner daemon (zero server/VFS/DB deps) |
| **[`gitslice/server`](https://gitslice.io/slices/gitslice/server)** | `//gitslice/src/{proto,contracts,codeintel,server}` | Narrow standalone Go server, RPC services, Postgres/MySQL/TiDB stores, and Git mirror |
| **[`gitslice/codeintel`](https://gitslice.io/slices/gitslice/codeintel)** | `//gitslice/src/{proto,contracts,codeintel}` | Pure-Go CodeIntel v3 engine (streaming SCIP codec, CAS Zstd shards/catalogs, early-cutoff fingerprinting) |
| **[`gitslice/core`](https://gitslice.io/slices/gitslice/core)** | `//gitslice/core` | Independently released Go storage kernel (`gitslice.io/gitslice/core`) |
| **[`gitslice/vfs`](https://gitslice.io/slices/gitslice/vfs)** | `//gitslice/vfs` | Independently released Go Versioned File System library (`gitslice.io/gitslice/vfs`) |
| **[`gitslice/client`](https://gitslice.io/slices/gitslice/client)** | `//gitslice/client` | Independently released Go client/workspace/lazyfs/FUSE/NFS libraries (`gitslice.io/gitslice/client*`) |
| **[`gitslice/web`](https://gitslice.io/slices/gitslice/web)** | `//gitslice/web` | TanStack Start / React / Vite web app, `/doc`, and `/blogs` |
| **[`gitslice/workers`](https://gitslice.io/slices/gitslice/workers)** | `//gitslice/workers` | Hosted edge Workers (`agents`, `automation-dispatch` + pure-stdlib `gs-exec`, `doorbell`, `edge-cache`) |
| **[`gitslice/plugins`](https://gitslice.io/slices/gitslice/plugins)** | `//gitslice/plugins` | Official coding-agent plugin bundle (Claude Code, Codex, Antigravity, OpenCode, Pi) |
| **[`gitslice/deploy`](https://gitslice.io/slices/gitslice/deploy)** | `//gitslice/src/deploy` | Self-hosted Docker Compose + Caddy and Kubernetes Helm chart |
| **[`gitslice/automations`](https://gitslice.io/slices/gitslice/automations)** | `//gitslice/automations` | Official first-party reusable automation templates (Slack, GitHub Actions, Linear, Vercel, Cloudflare) |

## Where the Source Lives

**This GitHub repository is a read-only mirror.** The canonical source is the public slice `gitslice/gitslice` on Gitslice itself:

- Browse: https://gitslice.io/slices/gitslice/gitslice
- Clone: `git clone https://gitslice.io/git/gitslice/gitslice.git` (clones keep the account-rooted layout, so the module is under `gitslice/src/`).
- Contribute: `gs init gitslice/gitslice`, then `gs push` and `gs land --wait` (or `gs init --lazy gitslice/gitslice <dir>` using macOS loopback NFSv3 or Linux FUSE 3). Git users can also push `HEAD:refs/changes/new` to create a changeset.

Every change lands on Gitslice first and is continuously mirrored onto `main` here. Do not push or merge directly to `main` on GitHub: the mirror is fast-forward only and refuses to overwrite unmirrored commits ([docs/design/21_self_hosting.md](docs/design/21_self_hosting.md)).

## Learn More

- **Start:** [gitslice.io/doc](https://gitslice.io/doc) · [CoW workspaces benchmark](https://gitslice.io/blogs/cow-shared-storage-workspaces) · [GitHub follower & PRs](https://gitslice.io/blogs/slice-git-mirrors) · [Self-hosting guide](https://gitslice.io/blogs/self-hosting-agent-scale) · [llms.txt](https://gitslice.io/llms.txt)
- **Design docs:** [conflict resolution & merge rules](docs/design/07_conflict_resolution.md) · [Git mirrors & follower mode](docs/design/35_git_mirrors.md) · [lazy workspaces](docs/design/30_lazy_workspaces.md) · [CLI & `gs mcp`](docs/design/04_cli_design.md) · [automations & CI](docs/design/34_automations.md) · [benchmarks](docs/design/28_benchmarks.md)
- **Feedback:** `gs feedback "what went wrong or would help"`

## License

Apache License 2.0. See [LICENSE](LICENSE).
