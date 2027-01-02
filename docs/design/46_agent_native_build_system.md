# 46. Agent-Native Polyglot Build System

Related: [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md), [02_storage.md](02_storage.md), [03_core_api.md](03_core_api.md), [04_cli_design.md](04_cli_design.md), [06_indexing.md](06_indexing.md), [07_conflict_resolution.md](07_conflict_resolution.md), [15_stacked_changesets.md](15_stacked_changesets.md), [30_lazy_workspaces.md](30_lazy_workspaces.md), [34_automations.md](34_automations.md), [44_agent_push_notifications.md](44_agent_push_notifications.md), [45_warm_build_cache_and_gc.md](45_warm_build_cache_and_gc.md).

---

## 1. Overview & Motivation

A build system is fundamentally a pure function:

```text
(source_tree, toolchain, build_graph) -> (artifacts, verification_signal)
```

Traditional build systems trade off reliability, onboarding cost, and machine-first inspectability:
- **Bazel / Buck2 / Nix** achieve hermeticity and remote content-addressed caching, but impose a heavy configuration tax (`BUILD` files, Starlark rules, custom toolchain bindings) that coding agents dropped into arbitrary polyglot repositories cannot amortize.
- **Native language toolchains** (`go`, `cargo`, `pnpm`, `pytest`, `mvn`, `cmake`, `dotnet`, `swift`, `zig`, `buf`) already know the exact language semantics, build constraints, macro expansions, and package resolution rules of their ecosystem—reimplementing language lexers or parsers inside a build wrapper inevitably drifts from the compiler and introduces silent false passes.
- **Folder CI scripts** (`.gitslice/config.yaml` `checks:` + `cache:`) already provide warm build-cache mounts (`45_warm_build_cache_and_gc.md`) and container execution (`34_automations.md`), yet still execute coarse shell commands over whole directories, emit unstructured terminal logs, and reuse results only when an entire patchset tree is bit-for-bit identical (`server/service/check_reuse.go`).

Gitslice approaches this by acting as a **native-toolchain orchestrator** paired with a **verifiable Action CAS** and **human-readable intermediate result storage** built directly on Gitslice's object store:

| Build-System Layer | Gitslice Primitive | Role in This Design |
| :--- | :--- | :--- |
| **Gitslice-Native Workspace & Pinned Env** | `.gs/slice.json`, `.gs/base_snapshot.bin`, `.gs/stat_cache.bin`, `.gitslice/config.yaml` (`defaults.env`), `cli/internal/buildadapter/` | Supplies native slice identity (`SliceID`, `SliceDefinitionHash`, deterministic `BaseTreeDigest`), racy-stat-guarded file hashing, slice-boundary symlink confinement, and repo-pinned tracked build environment defaults without Git coupling |
| **Kernel-Isolated Read-Only Sandbox** | `build/exec/sandbox_linux.go` (`SandboxExecutor`, `IsolationReporter`, `--sandbox`) | Runs actions in an unprivileged Linux user+mount+network namespace (`pivot_root`, read-only workspace bind-mount, fresh ephemeral `/tmp`, hidden host paths, loopback-only network, closed env) that truthfully proves `FilesystemIsolated: true` and unlocks strict runtime cache reuse without requiring `strace` |
| **Native Toolchain Orchestration** | `build/lang/*` (11 isolated plugins, zero custom language parsers) | Delegates source selection, build tags, vendoring, and execution directly to native language toolchains (e.g., `go list -e -deps -test -json`, `go vet`, `go test -json`, `cargo`, `tsc`, `pytest`) |
| **Centralized Reuse & Soundness Policy** | `build/graph/policy.go` (`EvaluateReuseRead` / `EvaluateReuseWrite`), `build/graph/plan.go` | Single shared decision layer between planner and cache writer checking scope, prior execution evidence, filesystem isolation & `ExecutionPolicyVersion`, input completeness (`toolchain_static`, `toolchain_and_traced`, `whole_workspace`, `uncertain`), live trace integrity, and effective execution env |
| **Live OS & VFS Dependency Tracing** | `build/exec/trace_linux.go` (`strace` pilot), `build/workspace/vfstrace.go`, `cli/mountd/`, `client/lazyfs` | Captures exact runtime file reads, directory listings (`readdir`/`getdents64`), and `ENOENT` negative probes for discovery/diagnostics and narrower invalidation inside isolated sandboxes |
| **Requested-Check Coverage Accounting** | `PlanResult.RequiredChecks` / `AccountedByCache`, `BuildSummary.OmittedChecks` | Records every requested `<target>@<platform>` check before optimization, accounts for each via execution or valid full cache hit, and never claims `coverage: full` when any check is omitted |
| **Human-Readable Intermediate Results** | `build/cache/artifacts.go` (`SUMMARY.md`, `output.log`, `inputs.json`, `trace.json`, `diagnostics.json`, `tests.json`, `action.json`) + ephemeral Gitslice platform trees (`/<account>/.build/...`) | Materializes scannable Markdown + structured JSON bundles for every run (passing, failing, partial, or uncached), browsable locally via `gs build artifacts` / `gs build explain` and stored on Gitslice as TTL-scoped ephemeral trees |
| **Content-Addressed Storage & GC** | `core/objectstore` (FastCDC CAS), `workers/edge-cache/`, `CacheService` (`main` vs. `draft:<id>`), `server/storage/object_gc.go` | Unifies source trees, warm directory caches, `ActionResult` metadata, and human-readable intermediate artifact trees under one CAS and reachable-graph GC |

### Design Principles

1. **Target Gitslice native repos directly:** Gitslice workspaces already provide content-addressed base snapshots (`.gs/base_snapshot.bin`), racy-stat-guarded caches (`.gs/stat_cache.bin`), explicit slice confinement boundaries (`.gs/slice.json`), and repo-pinned build defaults (`.gitslice/config.yaml` `defaults.env`). The CLI targets native Gitslice workspaces directly (with plain local-FS fallback for uninitialized directories) instead of coupling to Git.
2. **Isolate execution instead of relying on heuristics for soundness:** Strict runtime cache reuse requires kernel-enforced filesystem isolation (`SandboxExecutor` / `FilesystemIsolated: true`, read-only workspace, fresh ephemeral `/tmp`, hidden host paths, closed environment) rather than trusting unisolated host runs or `strace` allowlists.
3. **Orchestrate native toolchains—do not build custom language parsers:** Compilers and package managers are the source of truth for language semantics. `build/` contains zero custom language lexers, AST export-surface extractors, or custom symbol-call-graph parsers.
4. **Explicit requested-check coverage accounting:** Partial/inner-loop runs always report the exact list of omitted checks (`OmittedChecks`) and `coverage: partial`. Strict mode verifies every required check (via execution or valid full cache hit) and agrees with a clean unfiltered native run.
5. **Human-readable intermediate results on Gitslice as a platform:** Build outputs, logs, inputs, diagnostics, test results, and dependency traces are never buried exclusively inside opaque hashed blobs. Every action writes a readable directory bundle (`SUMMARY.md`, `output.log`, `action.json`, `inputs.json`, `trace.json`, `diagnostics.json`, `tests.json`) locally and maps 1-to-1 onto ephemeral TTL-scoped Gitslice trees (`/<account>/.build/<scope>/<target>/<handle>/`).
6. **Modular standalone leaf engine:** The core build engine lives in its own zero-dependency Go module (`build/`, `gitslice.io/gitslice/build`) built around pluggable interfaces (`lang.Plugin`, `workspace.Provider`, `cache.Store`, `exec.Executor`) with zero Gitslice or VCS coupling.

### Non-Goals

- Inventing a Turing-complete build DSL (Starlark/Nix expression language) or requiring per-directory `BUILD` files.
- Reimplementing language compilers, build-tag evaluators, or symbol parsers in `build/`.
- Allowing unsubmitted changesets to mutate `.gitslice/config.yaml` build policies, weaken required targets, or write to shared `main` action caches.
- Introducing cross-slice changesets or relaxing per-slice read/write ACL boundaries.

---

## 2. System Architecture & Module Placement

```text
┌────────────────────────────────────────────────────────────────────────────┐
│                  Agent & Human Surfaces (`gs` CLI · MCP · Web UI)          │
│   gs verify · gs build · gs test · gs build explain · gs build artifacts   │
└────────────────────────────────────┬───────────────────────────────────────┘
                                     │ ConnectRPC / gRPC + WatchEvents push
┌────────────────────────────────────▼───────────────────────────────────────┐
│                 Gitslice Platform Layer (`server/service/build/`)          │
│  · Target Graph & Action Cache Index (`main` / `draft:<cs>`)               │
│  · Ephemeral Intermediate Result Trees (`/<account>/.build/<scope>/...`)   │
│  · Causal Diagnostic Ranker · Land-Gate `BuildAttestation` Verifier        │
└──────────────────┬──────────────────────────────────────┬──────────────────┘
                   │                                      │
┌──────────────────▼──────────────────┐ ┌─────────────────▼──────────────────┐
│   Unified FastCDC CAS + Edge CDN    │ │   Standalone Build Engine (`build/`)│
│  (`core/objectstore`, R2, edge-cache)│ │  + Execution (`runnerd`, `mountd`) │
│  · Source Trees & Patchsets         │ │  · `lang.Plugin` (11 isolated pkgs,│
│  · Warm Build Caches (`cache:`)     │ │    native toolchain orchestration) │
│  · `ActionResult` & Readable Bundles│ │  · `workspace.Provider` (Gitslice  │
│    (`SUMMARY.md`, `output.log`, ...)│ │    native `.gs` / LocalFS) + slice │
│  · Reachable-Graph GC (`object_gc`) │ │    boundary + `vfstrace`           │
│                                     │ │  · `cache.Store` (Disk/Mem/Tiered  │
│                                     │ │    + Artifact Bundles)             │
│                                     │ │  · `exec.Executor` (Linux          │
│                                     │ │    `SandboxExecutor`, `Local`,     │
│                                     │ │    `strace` Tracer / Remote)       │
└─────────────────────────────────────┘ └────────────────────────────────────┘
```

### Go Module Boundaries & Plugin Architecture

The build engine lives in a standalone, pure-stdlib leaf module (`build/`, `module gitslice.io/gitslice/build`, zero external or Gitslice dependencies). Strict architectural invariants are enforced by `build/boundary_test.go`, `tests/modules/boundary_test.go`, `contracts/boundary_test.go`, `cli/boundary_test.go`, `server/architecture_test.go`, and `.gitslice/config.yaml` (`dependency-boundaries`):

- **Zero external / zero Gitslice imports in `build/`:** Every package under `build/` imports only the Go standard library and sibling `build/*` packages, with zero Gitslice-specific literals (`cmd/gs`, `.gs/`, `GITSLICE_*`).
- **Pure core packages (`graph`, `diag`, `cache`):** Cannot import `os/exec`.
- **Plugin isolation (`build/lang/<eco>`):** Each of the 11 language plugins (`golang`, `rust`, `typescript`, `python`, `jvm`, `cc`, `csharp`, `swift`, `blood`, `zig`, `proto`) bundles its own native-toolchain discovery, diagnostic parser, spec-integrity audit rules, and optional batch execution strategy in one self-contained package; sibling plugins cannot import one another or `engine`/`cache`/`workspace`.
- **Language-neutral orchestrator (`build/engine`):** Imports only abstract interfaces (`lang.Registry`, `workspace.Provider`, `cache.Store`, `exec.Executor`) and is forbidden from importing any concrete `build/lang/*` plugin. Callers wire concrete plugins via `build/lang/all.DefaultRegistry()` (or a custom subset).

| Module / Directory | Packages | Allowed Dependencies | Responsibility |
| :--- | :--- | :--- | :--- |
| `build/` (`gitslice.io/gitslice/build`) | `build/graph`, `build/diag`, `build/cache`, `build/workspace`, `build/exec`, `build/lang`, `build/lang/langutil`, `build/lang/<11 plugins>`, `build/lang/all`, `build/engine` | **Go stdlib only** (zero `require` lines; leaf module) | Standalone native-toolchain orchestrator: canonical `//<account>/<dir>:<target>` DAG, `gs-action-v2` keys, centralized reuse policy (`EvaluateReuseRead`/`EvaluateReuseWrite`), requested-check accounting, normalized `DiagnosticIR` + causal ranker + spec audit, `Store` (`DiskStore`/`MemoryStore`/`TieredStore` + readable artifact bundles), `Workspace` (`Provider`/`LocalFSProvider`/`ChainProvider` + native slice metadata + slice-boundary checks + whole-workspace snapshots + `vfstrace`), `Executor` (`SandboxExecutor` Linux mount/net namespace isolation + `IsolationReporter` + `LocalExecutor` + Linux `strace` dependency tracer + `BatchStrategy`), isolated language plugins, and neutral DAG orchestrator |
| `proto/` | `proto/core/v1/build.proto`, `proto/config/v1/build.proto` | Leaf module only | Canonical `BuildService` RPCs, `DiagnosticIR`, `BuildAttestation`, and `.gitslice/config.yaml` `toolchains:` / `targets:` schemas |
| `contracts/` | `contracts/gitslicecfg/`, `contracts/buildcfg/`, `contracts/mcpserver/tools_build.go` | `core/`, `proto/` (no `codeintel`, `server`, `cli`, `client`, `vfs`) | `.gitslice/config.yaml` parsing/validation (`defaults.env` pinned build env) and MCP tool schemas |
| `codeintel/` | `codeintel/delta.go`, `overlay.go`, `diffmap.go` | Pure (`core/`, `contracts/` only) | SCIP symbol occurrence/reference lookups and Patience diff-mapping (independent of `build/`) |
| `client/` | `client/lazyfs` (optional trace hooks & read-only CAS tree overlay mounts) | `core/` only | Capturing exact VFS `open`/`stat`/`readdir`/`ENOENT` observations and mounting `ActionResult` / intermediate artifact trees on demand |
| `server/` | `server/service/build/`, `server/postgres/build_store.go`, `server/storage/memory/build_store.go`, `server/storage/object_gc.go` | `proto`, `build`, `contracts`, `codeintel`, `core`, `vfs` | `BuildService` orchestration, SQL action cache & ephemeral intermediate tree metadata, `CheckRun` projection, GC root enumeration |
| `cli/` | `cli/internal/buildadapter/`, `cli/internal/cmd/build/`, `cli/mountd/`, `cli/internal/runnerd/` | `proto`, `build`, `contracts`, `core`, `client*` (no `codeintel`, `server`, `vfs`, DB — preserving the narrow `gitslice/cli` slice) | Gitslice-native adapter bridging `.gs/slice.json`, `.gs/base_snapshot.bin`, `.gs/stat_cache.bin` (with racy-stat `writtenAt` guard), `clientcache.ObjectCache`, and `.gitslice/config.yaml` (`defaults.env`) into `build/workspace.Provider`, plus `--sandbox` auto-wiring and `gs verify`/`gs build`/`gs test`/`gs build explain`/`gs build artifacts` CLI presentation |

---

## 3. Unified Content-Addressed Action Store & Centralized Reuse Policy

Gitslice's warm build-cache design ([45_warm_build_cache_and_gc.md](45_warm_build_cache_and_gc.md)) separates durable source history from TTL-governed build blobs while sharing one FastCDC object protocol. Action-level CAS complements warm directory caches:

- **Warm build-cache slices (`cache:`):** Remain the mutable scratchpad that makes *cache misses* fast (hydrating `target/`, `.gocache`, or `node_modules/` via CoW so a compiler only recompiles changed units).
- **Action-level CAS (`ActionKey -> ActionResult`):** Turns unchanged build, vet, codegen, lint, and test actions into millisecond cache hits without launching a compiler or container.

### 3.1 Canonical `ActionKey` (`gs-action-v2`) & Cache-Key Soundness Invariants

Every build/vet/test action computes a deterministic full 256-bit SHA-256 digest (`build/graph/actionkey.go`):

```text
ActionKey = sha256_length_framed(
  "gs-action-v2"
  || account_id
  || target_address             // e.g. //acme/services/billing:test
  || action_kind                // compile | vet | codegen | test | lint | build
  || platform                   // os/arch (e.g. linux/amd64) or "any"
  || toolchain_digest           // resolved compiler binary/version hash + active go/env digest
  || effect_profile             // optional static hermeticity profile
  || normalized_argv            // exact ordered command
  || tracked_env                // closed allowlist of build-affecting env vars only (TrackedBuildEnvVars)
  || input_files                // sorted (path, sha256, mode) digests (zero-digest sentinels rejected)
  || dep_edge_digests           // upstream action/runtime digests
  || observed_reads             // sorted (path, sha256, mode) from live OS/VFS trace (when traced)
  || observed_readdirs          // sorted (dir, entries_hash) from live OS/VFS trace (when traced)
  || observed_negative_lookups  // sorted "absent:<path>" / "present:<path>" probes (when traced)
  || workspace_snapshot_digest  // whole-workspace content digest (when InputCompleteness == whole_workspace)
  || service_spec_digests       // pinned sidecar container image + env digests (if services: used)
)
```

Soundness invariants:
- **Binary length-prefixed framing with explicit presence tags:** Every optional field writes an explicit `0x00` (absent) or `0x01` (present) byte plus 64-bit big-endian lengths—never raw string concatenation—so argument boundaries and optional fields can never collide.
- **No zero-digest sentinels or ambient metadata:** `ValidateActionKeyInputs` rejects zero/empty digests; filesystem `mtime`/`inode` stat metadata acts strictly as a local hashing accelerator and never enters shared keys.
- **Unified effective environment, executable digesting & closed drift registry (`TrackedBuildEnvVars` + `ResolveToolchainDigests` + `IsolateEnv`):** `graph.ResolveEffectiveEnv` resolves tracked host build variables (`os.Environ()` filtered by `TrackedBuildEnvVars`), target defaults, and explicit overrides once so discovery (`go list`), `ActionKey` calculation, and command execution observe the exact same tracked environment. `engine.ResolveToolchainDigests` resolves each target's executable binary (relative commands against `WorkDir`, bare names against effective `PATH`) and active `go/env` configuration file into content digests bound into `ActionKey`. On Unix, the planner, local executor and Linux sandbox resolve relative and empty entries in the action's `PATH` from its working directory. A failed lookup stops execution so the caller's environment cannot supply a different binary. Strict-cached subprocesses execute with `IsolateEnv: true`, forwarding only disjoint pure cache/OS-locator variables (`RuntimeHostEnvVars`) plus `EffectiveEnv`.
- **Zero path-location leakage & secretless by construction:** Compiled binaries normalize paths (`-trimpath` on Go build/cross-OS targets, `--remap-path-prefix`, `SOURCE_DATE_EPOCH=0`), and actions declaring `secrets:` are non-cacheable (`cache_mode: none`).

### 3.2 Centralized Cache-Reuse Policy (`build/graph/policy.go`)

A single centralized policy layer is shared by the planner (`EvaluateReuseRead`), the execution engine (`Engine.RunBuild`), and the cache store (`cache.ValidateFullActionPut` -> `EvaluateReuseWrite`). No caller reimplements ad-hoc cache eligibility checks.

Every target carries an explicit `InputCompleteness` posture (missing or unrecognized values normalize to `InputsUncertain` on both targets and cached results—never silently opting legacy cache entries or adapters into trusted reuse):
- **`toolchain_static`:** The native toolchain enumerated the complete compile/vet input closure (e.g., Go `:vet` and `:build` via `go list -e -deps -test -json`, without unmodeled external-input flags such as `-overlay`, `-toolexec`, `-modfile`, `-pkgdir`, or non-off `-pgo`). Exact `input_files` + `dep_edge_digests` govern reuse.
- **`toolchain_and_traced`:** Static toolchain inputs plus a complete, versioned (`TracePolicyVersion == CurrentTracePolicyVersion`), revalidated live OS/VFS trace (`observed_reads`, `observed_readdirs`, `observed_negative_lookups`). Pre-upgrade or incompatible trace policy versions are rejected in both `LatestPassing` and `EvaluateReuseRead`/`EvaluateReuseWrite` (`trace_policy_mismatch`). Strict cache reuse additionally requires a compatible filesystem isolation policy (`FilesystemIsolated == true` and `ExecutionPolicyVersion == CurrentExecutionPolicyVersion`); on unisolated hosts, strict mode executes fresh (`unisolated_runtime_inputs`) while preserving traces for dependency discovery and diagnostics, and fast mode marks speculative unisolated hits `coverage: partial`.
- **`whole_workspace`:** Untraced actions that may read arbitrary runtime fixtures anywhere in the workspace (such as untraced Go `:test` targets). `workspace.ComputeWorkspaceSnapshotDigest` hashes every non-VCS file and directory (including empty directories and readable directories such as `target/` or `node_modules/`, skipping only `.git` and `.gs`, and failing closed if the entry cap or a walk error is hit) into `ActionKeyInputs.WorkspaceSnapshotDigest`. Strict cache reuse requires `FilesystemIsolated == true` and `ExecutionPolicyVersion == CurrentExecutionPolicyVersion` (`unisolated_runtime_inputs` / `isolation_policy_mismatch`); in default fast mode (`Strict=false`), speculative unisolated hits (`speculative_unisolated_hit`) are explicitly reported as `coverage: partial`, excluded from `VerifiedChecks`, and listed in `OmittedChecks` so unisolated hits never claim `passed/full`.
- **`uncertain`:** Discovery failed, was incomplete, or omitted `InputCompleteness` (e.g., unreadable/malformed `go.mod`, invalid `go.work`, mutable local `replace` pointing outside `workspaceRoot`, unmodeled Go input flags such as `-overlay`, syntax error during `go list -e`, missing `-mod=vendor` package, non-Go heuristic adapters, legacy empty-completeness cache entries, or incomplete/truncated live traces). Both `EvaluateReuseRead` and `EvaluateReuseWrite` deny trusted reuse, exclude the result from `LatestPassing`, and execute fresh while preserving diagnostics and human-readable artifact bundles explaining why reuse was denied.

Both `EvaluateReuseRead` and `EvaluateReuseWrite` return a structured `ReuseDecision{Allowed, Speculative, Code, Reason}` checking:
1. Target `CacheMode` (`cache_disabled`) and `--no-cache` (`no_cache_flag`).
2. Unaccounted workspace changes outside declared inputs (`unaccounted_change`).
3. `InputCompleteness` (`uncertain_inputs`, `missing_workspace_snapshot`), runtime filesystem isolation & policy version (`unisolated_runtime_inputs`, `isolation_policy_mismatch`, or `speculative_unisolated_hit` in fast mode), and live trace completeness/policy version/revalidation (`trace_incomplete`, `trace_missing`, `trace_policy_mismatch`).
4. Scope isolation (`scope_mismatch`: `main` never reads `draft:*`; drafts read own scope then `main` read-only).
5. Exact `ActionKey`, `Platform`, and `EffectiveEnv` match (`action_key_mismatch`, `platform_mismatch`, `env_mismatch`).
6. Previous execution evidence and coverage (`evidence_unverified`, `partial_coverage`, `per_test_entry`), requiring `IsStrictVerifiedFullPass()` (including `FilesystemIsolated` + `CurrentExecutionPolicyVersion` for runtime actions) in `--strict` mode.

The resulting `ReuseCode` and `ReuseReason` are persisted on `ActionResult`, emitted on `ActionHandleDigest`, and displayed by `gs build explain` and `SUMMARY.md` (including for uncached actions via artifact-bundle fallback).

### 3.3 Draft-vs-Main Isolation, Promotion & Reachable-Graph GC

- **Scope isolation:** Mirrors `CacheService` (`45_warm_build_cache_and_gc.md`). Every lookup, short handle (`act_<12 hex>`, strictly hex-validated against path traversal), artifact bundle, and write carries `scope = "main"` or `scope = "draft:<changeset_id>"` encoded injectively on disk (`sanitizeScope`):
  - `main` queries and handle lookups read only `main` (never leaking draft entries or logs).
  - `draft:<changeset_id>` queries check `draft:<changeset_id>` first, falling back read-only to `main` (with `TieredStore` backfilling L1 under `res.Scope` so L1 draft baselines are never clobbered), and never read another draft's results.
  - Only landed commits (or server-side promotion during `gs land`) write `scope = "main"`.
- **Deterministic landing promotion:** When a changeset lands (`pending_publish` -> commit published), verified `draft:<changeset_id>` `ActionResult` entries are promoted to `scope = "main"` in deterministic chronological order (`CreatedAt`, `ActionKey`) without re-running actions.
- **Externalized local cache & pruning:** Local `DiskStore` lives outside checkouts under `~/.cache/gitslice/build-actions` (namespaced per canonical workspace root hash for non-`.gs` repos, and always namespacing `last/<workspace-hash>/<scope>.json`) and supports `gs build prune [--max-gb N] [--dry-run]` trimming oldest entries (including `artifacts/`) down to 85% of budget (`Prune(0)` clears all scopes, handles, latest pointers, ownership, last reports, and artifact bundles).
- **Reachable-graph GC:** `server/storage/object_gc.go` accepts `LiveBuildActionRootsFunc` alongside `LiveCacheExtraRootsFunc` to trace action output trees, intermediate artifact bundles, and referenced FastCDC chunks inside the GC grace window.

---

## 4. Native-Toolchain Discovery, Live Tracing & Requested-Check Coverage

### 4.1 Native-Toolchain Discovery (`build/lang/*`, 11 Ecosystems, Zero Custom Parsers)

Isolated language plugins under `build/lang/<eco>` implement `lang.Plugin` and register into `lang.Registry` (`build/lang/all.DefaultRegistry()`). Plugins translate native toolchain outputs and manifests into the canonical `//<account>/<dir>:<target>` DAG without custom language parsers:

- **Go (`build/lang/golang`):** Invokes native `go list -e -deps -test -json ./...` concurrently per module under the exact resolved effective environment (`GOOS`, `GOARCH`, `GOAMD64`..`GOWASM`, `CGO_ENABLED`, `GOENV`, `GOWORK`, and cleaned `GOFLAGS` with ambient test-selection filters `-run`/`-skip`/`-short`/`-fuzz`/`-list` stripped and ambient host build-control vars scrubbed before overlaying the resolved environment). Both fast and strict runs reject execution-suppressing flags in the action’s effective `GOFLAGS`. An explicit override takes precedence over host flags. `go list` authoritatively resolves build tags, cgo files, `.s`/`.c`/`.h`/`.syso` files, `//go:embed` patterns, `go.work` and per-module `go.mod` `replace` directives (strictly scoped to the originating module's `go list` invocation so independent modules under `GOWORK=off` cannot cross-contaminate), and `-mod=vendor` closures. For `--cross-os` (`darwin/arm64`, `windows/arm64`), discovery invokes `go list -e -deps -json <pkg>` under the target `GOOS`/`GOARCH`. When `go.mod` is unreadable/malformed, a dependency resolves to a mutable local replacement or `go.work` module outside `workspaceRoot` (`Module.Replace` with empty `Version` or `Module.Main == true`), an unmodeled input-bearing flag (`-overlay`, `-toolexec`, `-modfile`, `-pkgdir`, or non-off `-pgo`) is active via `GOFLAGS` or `GOENV`, or `go list` reports package errors or fails (e.g., broken syntax, invalid `go.work`, or unsupported host sanitizer flags), affected modules/targets (including cross-OS builds) are retained and marked `InputCompleteness: InputsUncertain` and `CacheMode: CacheNone` so they always execute and surface the native compiler/manifest error rather than disappearing from required checks.
  - `:vet` and `:build` targets receive `InputCompleteness: InputsToolchainStatic`.
  - `:test` targets default to `InputCompleteness: InputsWholeWorkspace` (requiring filesystem isolation for strict reuse and reporting speculative unisolated fast hits as `coverage: partial`) and switch to `InputCompleteness: InputsToolchainAndTraced` + `TraceVFS: true` when `--trace-deps` is enabled (preserving traces for discovery/diagnostics and isolated strict reuse).
- **Other 10 Ecosystems (`rust`, `typescript`, `python`, `jvm`, `cc`, `csharp`, `swift`, `blood`, `zig`, `proto`):** Discover workspace manifests (`Cargo.toml`, `package.json`/`pnpm-workspace.yaml`/`tsconfig.json`, `pyproject.toml`, `pom.xml`/`build.gradle*`, `CMakeLists.txt`/`meson.build`, `*.csproj`/`Directory.Build.props`, `Package.swift`, `package.blood`, `build.zig`/`build.zig.zon`, `buf.yaml`/`buf.work.yaml`), declare honest `PrecisionHeuristic` capabilities (defaulting to `InputsUncertain` until backed by native dependency queries or live tracing), invoke native compilers/test runners directly, and normalize tool output into `DiagnosticIR` (`cargo-json`, `tsc`, `pytest`, `javac`/`kotlinc`, GCC/Clang, MSBuild, `swiftc`, `blood`, `zig`, `buf-json`, JUnit XML, SARIF). Invalid npm test definitions trigger a required manifest check even during affected-only and test-only runs. A valid test script can still run uncached when dependency metadata is incomplete.

### 4.2 Live OS & VFS Dependency Tracing (`build/exec/trace_linux.go` + `build/workspace/vfstrace.go`)

Static package metadata cannot see runtime files opened by tests outside `testdata/`, directories scanned dynamically, empty directories checked via `stat` or `chdir`, or optional override files probed with `ENOENT`. Gitslice separates dependency discovery (live tracing) from strict reuse eligibility (filesystem isolation + complete keyed inputs):

1. **Linux `strace` Pilot (`--trace-deps`):**
   - `Engine.RunBuild` forwards `trace_deps=true` to discovery, keeps `TraceVFS` targets unbatched in `groupWaveUnits` so each target gets an isolated per-target trace, and executes via `build/exec/trace_linux.go`.
   - `runTracedCommand` invokes `strace -f -y -s 4096 -qq -e trace=openat,openat2,newfstatat,stat,lstat,statx,access,faccessat,faccessat2,readlink,readlinkat,getdents,getdents64,mkdir,mkdirat,chdir,fchdir,execve,execveat,clone,clone3,fork,vfork`.
   - Models Linux `CLONE_FS` shared thread-group `cwd` semantics and syncs kernel `AT_FDCWD</abs/cwd>` annotations from `strace -y` so relative paths and `chdir`/`fchdir` targets resolve accurately across multi-threaded child processes without thread-interleaving races.
   - Records three sets for every accessed workspace path (including `.git/*` if directly read, excluding only purely write-first scratch paths created by the action itself):
     - **`observed_reads`:** Every read/stat/`chdir`/`fchdir`/`execve` file or directory hashed via `os.Lstat` (preserving file content, directory existence/type including empty directories, symlink target + resolved in-workspace content/dir digest, and file mode).
     - **`observed_readdirs`:** Every enumerated directory (`getdents`/`getdents64`), hashed as sorted `(entry_name, type)` so adding or removing any file in a scanned directory invalidates cache.
     - **`observed_negative_lookups`:** Every `ENOENT` probe (including failed `chdir`), tagged with disjoint `"absent:"` / `"present:"` prefixes so creating a previously absent override file invalidates cache.
2. **Pre-Reuse Revalidation & Fail-Closed Guarantee:**
   - Before planning, `Engine.RunBuild` loads the target's prior verified passing trace from `Store.LatestPassing` (requiring `TracePolicyVersion == CurrentTracePolicyVersion`), re-snapshots those exact paths/dirs/negative probes against the current workspace via `workspace.SnapshotObservedDeps`, and binds the resulting snapshot into `PlanOptions.ObservedDeps`.
   - After execution, the newly captured trace is snapshotted, stamped with `CurrentTracePolicyVersion` + `FilesystemIsolated` + `CurrentExecutionPolicyVersion`, and hashed into the action's final `ActionKey`.
   - The tracer fails closed (`TraceResult.Incomplete = true` with an explicit `TraceReason` recorded in `trace.json` and `gs build explain`) whenever:
     - `strace` is unavailable or fails to attach (e.g., `ptrace` `EPERM` in a restricted container — falling back cleanly to uncached plain execution so builds still run),
     - any read, stat, `chdir`/`fchdir`, `execve`/`execveat`, readdir, `O_APPEND` write, or `ENOENT` probe accesses an uncontrolled external path outside the workspace root (only OS runtime libraries, verified `GOROOT`/`GOMODCACHE`/valid `GOCACHE` shards/active `GOENV`/telemetry, known C-toolchain `PATH`/`go.work` probes, and exclusively/freshly created scratch temp files are exempted; mutable `$GOPATH` user files, external helper binaries, and arbitrary `PATH` `LookPath` probes are rejected),
     - a workspace path experiences input/output overlap or state-dependent writes (`O_CREAT|O_EXCL`, workspace `mkdir`/`mkdirat`, read/stat/`ENOENT` followed by write, or `O_RDWR`/`O_APPEND` without truncation),
     - a non-`ENOENT` lookup error (`ENOTDIR`, `EACCES`, `EPERM`, `ELOOP`, `EEXIST`, `ENAMETOOLONG`) occurs,
     - zero syscall events are captured, `DefaultMaxTracedPaths` (50,000) is exceeded, or `SnapshotObservedDeps` hits symlink escapes or `EACCES`/`ELOOP`.
   - When `TraceResult.Incomplete` is `true`, `EvaluateReuseWrite` refuses to cache the passing result into trusted `LatestPassing` (while still writing the human-readable artifact bundle with `trace_incomplete: true` and `trace_reason` in `trace.json`), and `EvaluateReuseRead` denies trusted reuse with `trace_incomplete`.
3. **Kernel-Isolated Read-Only Sandbox (`build/exec/sandbox_linux.go` + `build/workspace/materialize.go` + `cli/mountd/`):**
   - `SandboxExecutor` (enabled via `--sandbox`, and auto-enabled for `--strict` on Linux hosts where `ProbeSandbox()` succeeds) executes actions inside an unprivileged Linux user+mount+network namespace (`unshare -r -m -n`, `pivot_root`) using a single shared `workspace.StagedInputs` description (`workspace.StageSandboxInputs`) consumed identically by both the planner and executor:
     - copies all non-`.gs`/non-`.git` files, relative in-slice symlinks, and directories into a fresh private directory with independent regular-file inodes BEFORE planning (eliminating TOCTOU races with concurrent host edits),
     - restores exact directory and file permission bits bottom-up via `os.Chmod` (independent of host `umask`), normalizes all timestamps bottom-up to a fixed epoch (`2000-01-01T00:00:00Z`), and hashes the exact copied bytes and resulting modes into `WorkspaceSnapshotDigest` and `FileDigests`,
     - fails fast before launching any compiler or test tool when workspace or dependency staging fails (e.g., unsupported Unix sockets, escaping symlinks, or entry/byte caps), surfacing a structured `sandbox_staging` diagnostic with the offending path and underlying error instead of launching Go with an empty `/gomodcache`,
     - bind-mounts the materialized workspace tree **read-only** at canonical **`/workspace`**, executes from `/workspace/<relWorkDir>`, and translates workspace-local path variables (`GOWORK`, `GOENV`), path-bearing `GOFLAGS` (`-modfile`, `-overlay`, `-pkgdir`, `-pgo` via Go-exact `cmd/internal/quoted` tokenization/serialization shared across discovery, planning, and execution), and `-overlay` JSON `Replace` entries to `/workspace/...` identically for both planning (`ActionKeyInputs.Env`) and sandbox execution (hiding absolute host checkout paths; failing closed if `remount,bind,ro` is refused; live bind mounts without a materialized tree withhold strict reuse),
     - stages and content-hashes ONLY resolved external dependencies (`g.PinnedDepDirs`/`g.PinnedDepFiles`, bound into `ActionKeyInputs.PinnedDepsDigest` across **every** action consuming those modules—including `vet`, `build`, cross-builds, and `test`—and withholding strict reuse whenever external modules lack a verified digest) mounted read-only at **`/gomodcache`** (or an empty read-only `/gomodcache` when no external modules are required)—never mounting host `$GOMODCACHE`, host `$GOPATH`, arbitrary `$PATH` dirs, or host `/tmp`/`$HOME`/sibling directories (and withholding strict reuse whenever unkeyed `ExtraReadOnlyPaths` or a persistent `GoCacheDir` is configured),
     - enforces deterministic `umask 0022`, loopback-only networking (`lo` up, external network isolated), `GOPROXY=off`, `GOSUMDB=off`, `GOENV=off`, and fresh ephemeral `tmpfs` `/tmp`, `/tmp/home`, `/tmp/gopath`, and `/tmp/gocache` (seeded from a bounded, toolchain-keyed read-only `$GOROOT`-only stdlib cache stored under an ownership-marked `.gs-stdlib-cache-v1/{seeds,staging}` layout so eviction and `CleanupStdlibCache` strictly preserve unrelated files, mounted as an `overlayfs` lowerdir beneath ephemeral tmpfs or copied into ephemeral tmpfs if overlay mount is unavailable, with seed state, mount mode, and fallback reason surfaced in `CommandResult.SandboxDiag` and `ActionResult.DecisionChain`), and
     - writes and unmounts a pre-`exec` ready sentinel that truthfully stamps `FilesystemIsolated: true` and `IsolationPolicy: "linux-mount-sandbox-v4"` (`CurrentExecutionPolicyVersion = 4`) distinct from external caller declarations (`"external-caller-declared"`).
   - Strict keys retain the enforced `WorkspaceSnapshotDigest` even when `--trace-deps` is enabled (tracing still drives dependency discovery, `trace.json` diagnostics, and fast-mode narrowing). On lazy FUSE/NFS workspaces (`30_lazy_workspaces.md`), `mountd` further provides zero-ptrace `VFSTraceObservation` callbacks.
   - Native Gitslice slices additionally enforce slice-boundary symlink confinement (`build/workspace/boundary.go`, `FindEscapingSymlinks`), failing closed any target whose declared inputs escape the workspace root via symlinks.

### 4.3 Requested-Check Coverage Accounting (`RequiredChecks` / `VerifiedChecks` / `OmittedChecks`)

Full-coverage reporting is derived mathematically from the requested check set rather than trusting whether an optimization happened to run:

1. **Record required checks before optimization:** `graph.PlanBuild` validates every explicit target selector against eligible target kinds and records the full sorted list of required checks `RequiredChecks` (`<target>@<platform>` via `graph.CheckID`) before applying `--affected` or `DirectOnly` narrowing.
2. **Account for every required check:** Each required check is counted as verified only if it is either:
   - Executed in the current run with `Coverage == full` and `Evidence != unverified`; or
   - Accounted for by a valid full cache hit approved by `EvaluateReuseRead` (either selected as a cache hit or recorded in `PlanResult.AccountedByCache` when skipped by `--affected`).
3. **Explicit omission list:** Any required check not in the verified set is listed verbatim in `BuildSummary.OmittedChecks`, and `BuildSummary.Coverage` is `"full"` **if and only if** `len(OmittedChecks) == 0`, no action had partial/skipped coverage, and `--list` was not active.
4. **Fast-then-strict parity:** Inner-loop `--affected` runs may omit cold or untraced checks and explicitly report `coverage: partial` + `OmittedChecks`. Running `--strict` (whether directly or immediately after a fast run) widens to execute all unaccounted required checks so the strict result agrees with a clean unfiltered native run on verdict, required target set, and verified test-name set.

---

## 5. Human-Readable Intermediate Results & Gitslice Platform Storage

Build intermediates—compiler logs, structured diagnostics, test tables, hashed input manifests, and live OS dependency traces—must be directly inspectable by both humans and AI agents, not trapped inside opaque content-addressed JSON blobs.

### 5.1 Local Human-Readable Artifact Bundles (`build/cache/artifacts.go`)

Every executed action (passing, failing, partial, or uncached) materializes a self-contained directory bundle under `<cache-root>/artifacts/<scope>/<target_slug>/<handle>/`:

```text
artifacts/
  draft_3acs_16fbb727fb/
    local_build_engine__test_9f2a1c04/
      act_6cd048741aaf/
        SUMMARY.md        # Scannable Markdown report (status, reuse policy, command, env, diagnostics, tests, trace preview)
        output.log        # Verbatim native toolchain stdout/stderr
        action.json       # Structured action metadata (without duplicating raw logs)
        inputs.json       # Exact hashed ActionKeyInputs (files, sha256, modes, env, dep/workspace digests)
        trace.json        # Live OS/VFS trace (observed_reads, observed_readdirs, observed_negative_lookups, trace_incomplete)
        diagnostics.json  # Normalized DiagnosticIR entries (when non-empty)
        tests.json        # Normalized per-test outcomes (when non-empty)
```

Key guarantees:
- **Always inspectable, never cache-poisoning:** Failing actions, `CacheNone` targets, and `trace_incomplete` runs call `Store.WriteArtifactBundle` directly so humans can inspect `SUMMARY.md`, `output.log`, and `trace.json` via `gs build artifacts <action-id|target>` without ever populating trusted `scopes/` or `LatestPassing` cache tables.
- **Direct CLI access:**
  - `gs build artifacts <action-id|target>` prints `SUMMARY.md` along with the bundle directory and file list.
  - `gs build artifacts <action-id|target> --file output.log|inputs.json|trace.json|diagnostics.json|tests.json|action.json` prints any specific file from the bundle (guarded against path traversal).
  - `gs build explain <action-id|target>` surfaces `reuse_code`, `reuse_reason`, `input_completeness`, `trace_incomplete`, observed trace counts, `artifact_dir`, decision chain, diagnostics, and input diffs against the latest passing `main` baseline.

### 5.2 Gitslice as a Platform for Ephemeral Intermediate Results

Because Gitslice's core abstraction is a content-addressed versioned filesystem backed by `core/objectstore` (FastCDC CAS) and reachable-graph GC (`server/storage/object_gc.go`), Gitslice serves directly as the shared platform for temporary and intermediate build artifacts—using the **exact same human-readable bundle layout** as local disk:

```text
/<account>/.build/<scope>/<target_slug>/<handle>/
  ├── SUMMARY.md
  ├── output.log
  ├── action.json
  ├── inputs.json
  ├── trace.json
  ├── diagnostics.json
  ├── tests.json
  └── outputs/              # Optional compiled/generated output files (lazy-mounted via FastCDC)
```

Platform properties:
- **Ephemeral, TTL-scoped trees (never polluting source history):** Intermediate trees live under a reserved ephemeral namespace (`/<account>/.build/...`) outside user source slices and commits. Each bundle tree is indexed in `build_action_results` with `(account_id, scope, action_key, bundle_tree_id, expires_at, last_accessed_at)` and automatically reclaimed by `object_gc` once its TTL expires (e.g., 7 days for `draft:<changeset_id>`, 30 days for `main` LRU-pinned entries).
- **Zero-copy deduplication:** Identical `inputs.json`, `outputs/`, or shared diagnostic chunks across retries and rebases deduplicate automatically in `core/objectstore` FastCDC chunks and stream through `workers/edge-cache/`.
- **Native Web UI, CLI, and MCP browsing:** Because every bundle is a real Gitslice directory tree with a `SUMMARY.md` root document, humans can open a failing CI check or agent build handle directly in the Gitslice web UI to read rendered `SUMMARY.md`, click into `output.log` or `trace.json`, or inspect `inputs.json`—and agents can read the exact same tree via `gs build artifacts` or MCP tools without custom binary decoders.
- **Strict tenant & draft ACL isolation:** Access to `/<account>/.build/<scope>/...` enforces the same account and slice `authz.ActionRead` boundaries as source slices and `CacheService`; draft bundles are visible only to principals authorized on the draft's slice/changeset and are promoted cleanly to `main` on `gs land`.

---

## 6. Structured Diagnostic IR, Causal Ranking & Anti-Cheat Oracle

### 6.1 Normalized Diagnostic IR (`build/diag/`)

Every language plugin translates native tool output (`go-test-json`, `go-vet`, `cargo-json`, `tsc`, `pytest`, `javac`/`kotlinc`, GCC/Clang, MSBuild, `swiftc`, `blood`, `zig`, `buf-json`, JUnit XML, SARIF) into one canonical `Diagnostic` schema:

- **Causal DAG deduplication (`diag.RankAndDeduplicate`):** Errors are ranked in topological DAG order. Failures in an upstream target suppress cascading downstream compile/type errors and report `suppressed_downstream_targets` + `suppressed_downstream_errors`.
- **Token-budgeted progressive disclosure:** Default CLI (`--json`) and MCP responses cap output to the top root diagnostics. Agents and humans drill into full logs, reuse decisions, traces, or input diffs via `gs build explain <action_id>` and `gs build artifacts <action_id>`.
- **Flake detection & test delta (`diag.ComputeTestDelta`):** Compares current test outcomes against the prior passing `main` baseline (`newly_failing`, `newly_passing`, `pre_existing_failing`, `flaky`), with bounded `--retry-flakes` (0–2).

### 6.2 Tamper-Evident Build Attestations & Spec-Integrity Audit

Every build report includes a `BuildAttestation` binding `(scope, action_graph_digest, verified_actions, cached_actions, warnings, status)`. When `--audit-spec` is enabled, changed test files are audited for deleted test/example functions, added skips (`t.Skip`, `#[ignore]`, `@pytest.mark.skip`, `.skip`), or newly introduced compiler/linter suppressions (`//nolint`, `@ts-ignore`, `#[allow(...)]`, `# noqa`), surfacing explicit `AttestationWarning` records.

---

## 7. CLI, API & Configuration Surfaces

### 7.1 CLI Surface (`gs`, `cli/internal/cmd/build/`)

```sh
gs build [targets...] [--tier 0|1|2] [--affected] [--strict] [--sandbox] [--trace-deps] [--cross-os] [--no-cache] [--cache-dir <dir>] [--json]
gs build graph [targets...] [--affected] [--strict] [--sandbox] [--trace-deps] [--changed <path>] [--json]
gs build explain <action-id|target> [--diff-inputs] [--logs] [--json]
gs build artifacts <action-id|target> [--file SUMMARY.md|output.log|action.json|inputs.json|trace.json|diagnostics.json|tests.json] [--json]
gs build stats [--cache-dir <dir>] [--json]
gs build prune [--max-gb N] [--dry-run] [--json]
gs verify [targets...] [--tier 0|1|2] [--affected] [--strict] [--sandbox] [--trace-deps] [--audit-spec] [--json]
gs test [targets...] [--affected] [--strict] [--sandbox] [--trace-deps] [--failed] [--list] [--last] [--slowest N] [--self-profile] [--json]
```

- All commands emit schema-annotated `--json` envelopes via `clibase.WithSchemaOutput` / `clibase.WriteSchemaOutput`.
- `gs verify` and `gs build` print `checks: <verified>/<required> required checks verified`, `[sandbox=isolated]` when kernel isolation is active, and list `omitted checks` whenever `coverage=partial`.
- `gs build explain` displays `coverage`, `evidence`, `inputs` (`InputCompleteness`, `trace_incomplete`), `reuse` (`reuse_code`, `reuse_reason`), `artifacts` (`artifact_dir`), observed trace counts, decision chain, diagnostics, and input diffs.
- `gs build artifacts` renders `SUMMARY.md` or any named file from the action's local intermediate artifact bundle.

### 7.2 Declarative Config, Control-Plane API & SQL Tables (Platform Integration)

Repositories with standard layouts require zero `targets:` config. `.gitslice/config.yaml` `defaults.env` supplies repo-pinned tracked build environment defaults (e.g., `GOFLAGS`, `CGO_ENABLED`) to both container CI and local `gs build`/`gs verify`/`gs test` runs via `cli/internal/buildadapter.LoadPinnedBuildEnv`. Optional future `toolchains:` / `targets:` schemas (`proto/config/v1/build.proto`, loaded strictly from landed `refs/accounts/<account>/main`) let folder owners pin container toolchains, declare cross-language edges, or require human approval on spec-weakening warnings (`build.require_human_on_test_weakening: true`).

Control-plane `BuildService` RPCs (`PlanBuild`, `LookupActions`, `CommitActionResult`, `VerifyPatch`, `ExplainAction`, `GetBuildAttestation`) and dual-dialect SQL tables (`build_target_graphs`, `build_action_results`, `build_observed_deps`, `build_attestations`) follow Gitslice's idle-when-unused invariant (`server/internal/activity`, `commit_published` outbox, `workers/doorbell/` wakeups, and `run_object_gc` lease sweeps).

---

## 8. Verification & Soundness Invariants

`build/engine/differential_test.go`, `build/engine/mutation_fuzz_test.go`, `build/engine/trace_pilot_test.go`, `build/engine/sandbox_e2e_test.go`, `build/engine/env_audit_test.go`, `build/exec/sandbox_linux_test.go`, `build/workspace/boundary_test.go`, `build/lang/golang/soundness_test.go`, `build/cache/store_test.go`, `cli/internal/buildadapter/provider_test.go`, and `cli/build_cli_test.go` continuously verify:

1. **Native `go list` discovery parity:** Discovered Go files, imports, `go.mod`/`go.work` `replace` aliases, `GOAMD64=v2`, `GOENV`, `-mod=vendor`, cgo headers, `//go:embed`, and cross-OS targets match native `go list -e -deps -test -json`; invalid `go.work`, unmodeled input flags (`-overlay`, `-toolexec`, `-modfile`, `-pkgdir`, `-pgo`), or incomplete vendor trees fail closed (`InputsUncertain`, `CacheNone`).
2. **Kernel-isolated sandbox & Gitslice-native confinement:** `SandboxExecutor` blocks workspace mutations (`EROFS`), hides host `/tmp`, `$HOME`, and sibling files outside the slice, provides writable ephemeral scratch and loopback networking, rejects unisolated cache entries (`isolation_policy_mismatch`), and unlocks strict `exact_hit` / `coverage: full` runtime reuse; escaping input symlinks fail closed (`EnforceSliceBoundary` / `NativeSlice`).
3. **Centralized reuse policy & runtime-input invalidation:** Editing a runtime fixture outside `testdata/` invalidates strict verification via `WorkspaceSnapshotDigest` (or `ObservedReads` when traced), and `gs build explain` exposes the exact `ReuseDecision`.
4. **Requested-check coverage & fast-then-strict parity:** Cold/partial affected runs list every omitted `<target>@<platform>` check with `coverage: partial`; fast-then-strict runs agree with clean unfiltered `go test -json -count=1 ./...` on verdict, required target set, and verified test-name set across the entire mutation suite.
5. **Live OS dependency tracing pilot (`strace`):** Verified end-to-end on a Go test reading a runtime fixture, enumerating a runtime directory (`readdir`), and probing an absent override file (`ENOENT`)—confirming cache hit on unrelated file edits, invalidation on fixture edits, directory additions, and creation of the previously absent file, plus fail-closed reuse denial on truncated/incomplete traces.
6. **Human-readable artifact bundles:** Verified creation, `gs build artifacts` / `gs build explain` inspection, non-pollution of `LatestPassing` on failed/incomplete runs, and `Prune(0)` cleanup across `DiskStore`, `MemoryStore`, and `TieredStore`.

---

## 9. Tradeoffs & Future Work

| Tradeoff | Rationale |
| :--- | :--- |
| **Native toolchain orchestration vs. custom language parsers** | Invoking `go list -e -deps -test -json` adds ~0.1–1.0 s of discovery overhead on multi-module repos (measured ~150 ms on `build/`, ~1.04 s on the 7-module Gitslice monorepo), which is vastly outweighed by eliminating an entire class of silent false-pass bugs from hand-rolled build-tag/lexer/AST parsers. |
| **Whole-workspace snapshot vs. live OS/VFS tracing for tests** | Untraced tests bind `WorkspaceSnapshotDigest` by default so runtime fixtures outside `testdata/` can never silently poison caches; opting into `--trace-deps` (Linux `strace` today, `mountd`/`lazyfs` VFS tracing next) narrows runtime dependencies to exact observed reads, directory listings, and `ENOENT` probes so unrelated edits stay cached. |
| **Readable directory bundles vs. opaque single-blob caches** | Writing `SUMMARY.md`, `output.log`, `inputs.json`, `trace.json`, `diagnostics.json`, `tests.json`, and `action.json` adds a few KiB per action while making every cached, failed, or traced intermediate result immediately readable by humans and agents locally and in Gitslice's web UI. |

### Next Platform Milestones

- **Control-plane `BuildService` & ephemeral `/<account>/.build/...` publishing:** Implement `proto/core/v1/build.proto`, `contracts/buildcfg/`, `server/service/build/`, dual-dialect SQL stores, `object_gc` TTL sweeps, and automatic upload of local/runner artifact bundles to `/<account>/.build/<scope>/<target_slug>/<handle>/` so every CI check and agent run is browsable in the Gitslice web UI.
- **Native toolchain discovery for remaining ecosystems:** Extend native-query discovery beyond Go (`cargo metadata` for Rust, `tsc --showConfig` / workspace tools for TypeScript, `dotnet msbuild` for C#, `swift package dump-package` for Swift, `cmake --file-api` for C/C++).
- **VFS-level tracing & lazy output mounts (`cli/mountd/` + `client/lazyfs`):** Feed `VFSTraceObservation` directly from FUSE/NFS mount callbacks (eliminating ptrace overhead on macOS/Linux) and mount remote `outputs/` trees lazily via FastCDC range reads.
- **Zero-checkout MCP tools (`contracts/mcpserver/tools_build.go`):** Expose `build_graph`, `verify_patch`, `explain_action`, and `read_build_artifacts` over hosted HTTP and local stdio MCP.
