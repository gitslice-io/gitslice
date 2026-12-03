<p align="center">
  <a href="https://gitslice.io">
    <img src="web/public/favicon-96.png" alt="Gitslice" width="64" height="64" />
  </a>
</p>

<h1 align="center">Gitslice</h1>

<p align="center"><strong>Many agents. One codebase. Land in parallel.</strong></p>

<p align="center">
  <a href="https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml"><img src="https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI" /></a>
  <a href="https://gitslice.io/releases"><img src="https://img.shields.io/github/v/tag/gitslice-io/gitslice?label=release&color=0369a1" alt="Latest Release" /></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/gitslice-io/gitslice?color=00add8" alt="Go Version" /></a>
  <a href="https://pkg.go.dev/gitslice.io/gitslice"><img src="https://pkg.go.dev/badge/gitslice.io/gitslice.svg" alt="Go Reference" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache_2.0-047857.svg" alt="Apache-2.0 License" /></a>
  <a href="https://github.com/gitslice-io/gitslice/stargazers"><img src="https://img.shields.io/github/stars/gitslice-io/gitslice?style=flat&color=18181b" alt="GitHub Stars" /></a>
  <a href="https://gitslice.io"><img src="https://img.shields.io/badge/gitslice.io-live-0369a1" alt="gitslice.io" /></a>
</p>

<p align="center">
  <a href="https://gitslice.io">Website</a> ·
  <a href="https://gitslice.io/doc">Docs</a> ·
  <a href="#self-hosting">Self-Hosting</a> ·
  <a href="#benchmarks">Benchmarks</a> ·
  <a href="https://gitslice.io/blogs/self-hosting-agent-scale">Launch Post</a> ·
  <a href="https://gitslice.io/llms.txt">For Agents</a> ·
  <a href="#install">Install</a>
</p>

Gitslice is open-source, Git-compatible source infrastructure built to sit in front of your existing Git repositories for fleets of coding agents and the teams who ship with them. Every agent gets an instant, focused workspace for its task, lands changes in parallel without stepping on other agents, and continuously mirrors landed commits and draft patchsets back to GitHub (or any Git host).

<p align="center">
  <img src="web/public/blog/self-hosting/hero-agent-swarm-to-git.svg" alt="Gitslice agent swarm to Git architecture" width="100%" />
</p>

```console
$ gs auth register-agent --username build-bot --email mira@orbit.dev
$ gs init --lazy orbit/checkout work          # mounts in milliseconds, fetches files on read
$ cd work && $EDITOR orbit/checkout/authorize.go
$ gs create --all --message "Tighten authorization" --submit
created 8b4ee46085 patchset 1
waiting for required check "orbit/unit" to pass...
submitted 8b4ee46085
```

## Why Gitslice

Git was built for humans who merge now and then. A fleet of coding agents lands continuously, and every landing moves the branch under every other agent.

1. **Land in parallel.** The server admits changes by the paths they touch. Agents editing different files never wait on each other, and agents editing the same file are merged on submit (`gs slice update --merge-on-submit on`) instead of looping on pull/rebase/push.
2. **A workspace for the task, not the entire repo.** A slice is a repo-like view over one global source graph. On Linux and macOS, `gs init --lazy` mounts a 100 GiB monorepo in ~200 ms using ~3 MiB of client disk and fetches files on first read. `gs checkpoint`, `gs rewind`, and `gs fork` make local experimentation reversible.
3. **The server decides what lands.** Every iteration is an immutable patchset gated by required checks and approvals on the server. Keep your existing GitHub Actions via draft changeset mirroring, or run folder-scoped CI checks on any machine with Docker (`gs agent start --ci`).
4. **Built for agents.** Browserless registration (`gs auth register-agent`), native CLI (`gs`) and Model Context Protocol server (`gs mcp`) for zero-checkout work, and structured `GS_TRACE=<file>` diagnostics.
5. **Zero lock-in, Git at the boundary.** `git clone https://gitslice.io/git/<account>/<slice>.git` reads any slice, `git push HEAD:refs/changes/new` creates a changeset, and continuous Git mirrors push every landing and tag back to GitHub with no force-pushes.

## Benchmarks

All numbers below come from reproducible benchmarks in this repository ([launch post](https://gitslice.io/blogs/self-hosting-agent-scale) · [design/28_benchmarks.md](design/28_benchmarks.md)). Where Git is faster, we say so.

### Agent swarm & 100 GiB monorepo scale

Single replica with a default 32-connection PostgreSQL pool:

| Workload | Result | Notes |
| --- | ---: | --- |
| **100 GiB unique monorepo cold mount** (`gs init --lazy`) | **203 ms** | **3 MiB** client disk vs. ~100 GiB full Git clone |
| **1,000 simultaneous agents end-to-end** | **3.36 s** | **297.9 commits/s**, 0 errors, 0 conflicts |
| **2,000 simultaneous agents end-to-end** | **8.79 s** | **227.5 commits/s**, 0 errors, 0 conflicts |
| **1,000-agent submit burst admission** | **833.5 submits/s** | 338.9/s local · 217.4/s at 30 ms cloud RTT |

<p align="center">
  <img src="web/public/blog/self-hosting/bench-2000-agent-swarm.svg" alt="Gitslice 2,000 concurrent agent benchmark" width="100%" />
</p>

<p align="center">
  <img src="web/public/blog/self-hosting/bench-100gb-llvm-comparison.svg" alt="100 GiB monorepo mount vs Git clone comparison" width="100%" />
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

### Opening a workspace (Ryujinx_Neo — 4,508 files, 58.6 MB)

Cold start over a real WAN link (35–195 ms RTT); seconds, median of 3 (range):

| Method | To tree | Read 20 files | Search whole tree |
| --- | ---: | ---: | ---: |
| `git clone --depth 1` | 4.3 | 0.00 | 0.09 |
| `git clone` (full history) | 8.5 | 0.00 | 0.11 |
| `gs init` | 8.0 (6.9–12.4) | 0.00 | 0.09 |
| `gs init --lazy` | **2.6** (2.5–5.9) | 4.8 (4.0–10.1) | 14 (10–30) |
| `gs init --lazy` + `gs fetch` | 12.6 (5.7–50.8) | 0.01 | 1.5 |

Reproduce locally: `GITSLICE_BENCH=1 go test ./tests/cli -run TestBenchmarkParallelAgents -v` (with a test Postgres database) or `bench/workspace_bench.py`.

## Self-Hosting

Run Gitslice in your own VPC or Kubernetes cluster with **any OIDC provider**, **any S3-compatible object store**, and **PostgreSQL** — full walkthrough in [Self-hosting Gitslice](https://gitslice.io/blogs/self-hosting-agent-scale).

### Docker Compose

```bash
gs init gitslice/gitslice ./gitslice-src
cd gitslice-src/gitslice/deploy/docker-compose
cp .env.example .env
docker compose up -d
```

### Kubernetes (Helm)

```bash
helm upgrade --install gitslice ./gitslice-src/gitslice/deploy/helm/gitslice \
  --namespace gitslice --create-namespace \
  -f your-values.yaml
```

### Keep your existing GitHub repo & Actions

```bash
gs import https://github.com/<org>/<repo>.git --mount /<account>/<repo> --slice <account>/<repo>
gs slice mirror set <account>/<repo> \
  --url https://github.com/<org>/<repo>.git \
  --token-secret GITHUB_MIRROR_TOKEN \
  --mirror-changesets
```

## CI & Verification

Every push to `main` is verified automatically on both Gitslice CI and [GitHub Actions](https://github.com/gitslice-io/gitslice/actions/workflows/ci.yml), with per-suite pass rates published to each workflow run summary:

- **Go unit & build checks:** `gofmt`, `go vet ./...`, `go test ./...`, `go build ./cmd/...`, plus macOS and Windows cross-compilation.
- **PostgreSQL 16 E2E suite:** `./internal/postgres`, `./tests/cli`, and `./tests/rpc` against a live Postgres 16 container.
- **Web app suite:** TypeScript strict build (`tsc -b && vite build`) and 830+ Vitest unit, SEO, architecture, and render tests.
- **Edge Workers suite:** Type-checking and unit tests across `agents`, `automation-dispatch`, and `doorbell`.

## How It Works

```text
  agent ── gs / gs mcp / git ──►  ┌─────────────── Gitslice server ───────────────┐
  (a workspace of one slice)      │  changeset ─► admit by path ─► merge on submit │
                                  │       │              │                         │
                                  │   patchsets      required checks ◄── CI daemon │
                                  │       │          and approvals    (any machine)│
                                  │       ▼                                        │
                                  │      one global source graph (Postgres +       │
                                  │      S3 object store); slices are views of it  │
                                  └──────────────────────┬─────────────────────────┘
                                                         ▼
                                         continuous mirror to GitHub / Git
```

- **Slice:** a named set of paths in the global graph, with its own visibility, required checks, and approvals.
- **Changeset:** the unit of review and submit. Every iteration is an immutable **patchset**.
- **Submit:** validates touched paths against head, enforces required checks and approvals, merges where enabled, and publishes atomically to the global graph.
- **CI daemon:** runs folder-scoped checks in containers on any machine (`gs agent start --ci`) and reports results to the server.

## Git, and What Else

| | Git + a host | Gitslice |
| --- | --- | --- |
| Many writers on one branch | each push races; losers rebase and retry | disjoint paths land independently; same-file edits merge on submit |
| Workspace for a task | clone, partial clone, or sparse checkout | a slice, or a lazy FUSE mount of one |
| Rules for landing | branch protection and CI on the host | slice requirements enforced where the commit is made |
| Agent identity | tokens issued by a person | agents register themselves; humans claim them |
| Tooling for agents | a shell and `git` | `gs`, `gs mcp`, checkpoints, `GS_TRACE` |
| Small repo, one developer | **faster and simpler: use Git** | more machinery than you need |

Gitslice is for teams and platforms where many agents (and humans) write concurrently; for a single developer on a small repo, plain Git is simpler.

## Reusable Go Modules

Building your own version control system, versioned storage engine, or coding-agent sandbox? Gitslice's core engine is split into four standalone, Apache-2.0 Go modules with clean interfaces and no database, gRPC, or Protobuf lock-in:

| Module | What It Provides |
| :--- | :--- |
| **`gitslice.io/gitslice/core`** | Content addressing (`objectid`), path algebra (`paths`), Myers diff & 3-way line merge (`diffutil`), `objectstore` (+ zstd `packed` bundles), and immutable Merkle `treestore` |
| **`gitslice.io/gitslice/vfs`** | Versioned File System: refs, immutable commits, optimistic parallel landing (auto-rebase + 3-way merge), path-scoped `View` slices, move-aware `Log`, line-level `Blame`, and built-in `vfs/memory` |
| **`gitslice.io/gitslice/client`** | Transport-agnostic 4-method `Remote` interface, shared local object `cache`, sibling-batched `fetcher`, materialized `workspace` (`Init`/`Status`/`Diff`/`Sync`/`Commit`), and FUSE-free copy-on-write `lazyfs` |
| **`gitslice.io/gitslice/client/fusefs`** | Optional Linux/macOS FUSE mount adapter over `client/lazyfs` |

See the [modular Go building blocks guide](https://gitslice.io/blogs/modular-vcs-go-building-blocks) for complete working examples.

## Install

```bash
curl -fsSL https://gitslice.io/install.sh | sh        # prebuilt gs binary
go install gitslice.io/gitslice/cmd/gs@latest         # or build with Go
```

Each release includes its `install.sh` in `checksums.txt` for verification; see [Install & CLI Reference](https://gitslice.io/doc/cli).

## Where the Source Lives

**This GitHub repository is a read-only mirror.** The canonical source is the public slice `gitslice/gitslice` on Gitslice itself:

- Browse: https://gitslice.io/slices/gitslice/gitslice
- Clone: `git clone https://gitslice.io/git/gitslice/gitslice.git` (clones keep the account-rooted layout, so the module is under `gitslice/`).
- Contribute: `gs init gitslice/gitslice`, then `gs create` and `gs submit` (or `gs init --lazy gitslice/gitslice <dir>` on Linux/macOS with FUSE). Git users can also push `HEAD:refs/changes/new` to create a changeset.

Every change lands on Gitslice first and is continuously mirrored onto `main` here. Do not push or merge directly to `main` on GitHub: the mirror is fast-forward only and refuses to overwrite unmirrored commits ([design/21_self_hosting.md](design/21_self_hosting.md)).

## Learn More

- **Start:** [gitslice.io/doc](https://gitslice.io/doc) · [Self-hosting blog post](https://gitslice.io/blogs/self-hosting-agent-scale) · [llms.txt](https://gitslice.io/llms.txt) (plain-text agent guide)
- **Design docs:** [conflict resolution & merge on submit](design/07_conflict_resolution.md) · [lazy workspaces & checkpoints](design/30_lazy_workspaces.md) · [CLI & `gs mcp`](design/04_cli_design.md) · [continuous integration](design/17_continuous_integration.md) · [benchmarks](design/28_benchmarks.md)
- **Feedback:** `gs feedback "what went wrong or would help"`

## License

Apache License 2.0. See [LICENSE](LICENSE).
