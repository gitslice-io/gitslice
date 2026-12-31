# 45. Warm Build-Cache Slices, FastCDC Chunking & Object-Store GC

Related: [02_storage.md](02_storage.md), [03_core_api.md](03_core_api.md), [04_cli_design.md](04_cli_design.md), [30_lazy_workspaces.md](30_lazy_workspaces.md), [34_workflows_and_checks.md](34_workflows_and_checks.md).

---

## 1. Overview & Motivation

Gitslice makes **source checkout** sub-second via local CoW (`gs init`) and lazy mounts (`gs init --lazy`). Once source checkout drops below a second, the primary cold-start bottleneck for fleets of coding agents and ephemeral CI runners is **build artifacts and dependency trees** (`target/`, `node_modules/`, `.gocache`, `.venv/`, `.ccache`).

Storing build outputs inside a **source** slice pollutes code history, inflates backup budgets, and conflates immutable provenance with disposable build state. Treating build caches as opaque tarballs loses deduplication across small incremental rebuilds and forces multi-gigabyte transfers on every single-line edit.

Gitslice separates source and build state with three complementary layers:

1. **Warm Build-Cache Slices (`.gitslice/config.yaml` `cache:`, `CacheService`):** TTL-governed, snapshot-capped build-artifact trees mounted alongside a source workspace via local CoW (`gs init --warm-cache`, `gs cache mount`) or inside containerized `gs runner` jobs (`cli/internal/checkexec/`, `cli/internal/runnerd/`).
2. **Hybrid Content-Defined Chunking (FastCDC):** Sub-file deduplication for large binary artifacts (`>= 256 KiB`) in `gitslice.io/gitslice/core/objectstore`, preserving the zero-overhead whole-blob fast path for small source files (`< 256 KiB`).
3. **Reachable-Graph Object-Store GC & Local Cache Pruning:** Online, lease-coordinated mark-and-sweep GC (`server/storage/object_gc.go`, `run_object_gc`, `gitslice-admin gc`), zstd pack compaction (`core/objectstore/packed.Compact`), and local LRU eviction (`gs cache stats`, `gs cache prune`).

---

## 2. Architecture: Source vs. Build Separation

```text
                 ┌───────────────────────────────────────────┐
                 │             Gitslice Server               │
                 ├─────────────────────┬─────────────────────┤
                 │    Source Store     │  Build-Cache Store  │
                 │  (durable, backed   │ (ephemeral, TTL GC, │
                 │   up, full history) │  CDC chunked blobs) │
                 └──────────┬──────────┴──────────┬──────────┘
                            │                     │
              source mount  │                     │  warm build mount
              (CoW / lazy)  │                     │  (CoW / container bind)
                            ▼                     ▼
                 ┌───────────────────────────────────────────┐
                 │       Agent Sandbox / gs runner Job       │
                 │  /workspace/acme/app       (source)       │
                 │  /workspace/acme/app/target (warm cache)  │
                 └───────────────────────────────────────────┘
```

### Core Properties

- **Two retention tiers, one content-addressed protocol:** Warm build snapshots reuse the content-addressed object store (`BlobService.GetBlobStatus`, `UploadBlobs`, `ReadBlobs` with 32-worker `ReadBlobStream` fallback) and `SnapshotManifest` v1 JSON manifests (`contracts/cachecfg/manifest.go`) with strict path validation, confined relative symlink checks, and nanosecond `mtime` preservation (required for Cargo `.fingerprint` freshness).
- **Zero-copy local warm start:** `cli/internal/warmcache/` hydrates resolved snapshots directly from the host's shared local object cache with SHA-256 verification, CoW cloning (`clonefile`/`FICLONE`), stale-entry cleanup, and `os.Root` containment.
- **Incremental delta writeback:** `gs cache push` and `gs runner` green-check writeback upload only missing blobs/chunks (capped at 4 MiB / 256 blobs per `UploadBlobs` batch with exponential-backoff retry on transient errors) and skip publishing a new snapshot when the tree is unchanged.

---

## 3. Declarative Configuration (`.gitslice/config.yaml` `cache:`)

Folder owners opt in to warm build-cache mounts under `cache:` in `.gitslice/config.yaml` (schema in `proto/config/v1/cache.proto`, parser/validator in `contracts/cachecfg/` and `contracts/configvalidate/`):

```yaml
version: 1
cache:
  mounts:
    - name: cargo-target
      mount_path: target
      key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
      fallback_keys:
        - "rust-{{os}}-{{arch}}-"
      retention: 7d
      max_snapshots: 20
      write_on: [pass, manual]

    - name: node-modules
      mount_path: node_modules
      key: "pnpm-{{os}}-{{arch}}-{{hash('pnpm-lock.yaml')}}"
      fallback_keys:
        - "pnpm-{{os}}-{{arch}}-"
      retention: 14d
      max_snapshots: 10
```

Validation invariants (`contracts/cachecfg/`):

- Rejects absolute paths, Windows drive paths, `..` traversal, reserved directories (`.git`, `.gitslice`), and overlapping `mount_path` prefixes.
- Bounds `retention` (default `7d`, max `365d`), `max_snapshots` (default `20`, max `1000`), and `write_on` (subset of `[pass, manual]`, default `[pass, manual]`).
- `ExpandKey` deterministically evaluates `{{os}}`, `{{arch}}`, and `{{hash('path')}}` (confined to the workspace root) and never reads environment variables or secrets.

### API, Storage, CLI & Runner Surfaces

- **gRPC / ConnectRPC (`CacheService`, `proto/core/v1/cache.proto`, `server/service/cache/`):**
  - `ResolveCache`: checks exact key match first, then ordered `fallback_keys` prefix match (newest live non-expired snapshot wins).
  - `CommitCacheSnapshot`: persists snapshot metadata (`build_caches` / `cache_snapshots` in `server/postgres/cache_store.go` and `server/storage/memory/cache_store.go`), prunes expired snapshots, and evicts oldest snapshots beyond `max_snapshots`.
  - `ListCacheSnapshots` and `DeleteCacheSnapshot`: inspect and delete snapshots within a slice.
- **CLI (`cli/internal/cmd/cache/`, `cli/internal/cmd/workspace/`):**
  - `gs init <slice> <dir> --warm-cache`: best-effort hydrates `.gitslice/config.yaml` `cache:` mounts on checkout.
  - `gs cache mount`, `gs cache push`, `gs cache list`, `gs cache delete`: manage warm build snapshots directly.
  - `gs cache stats` and `gs cache prune [--max-size SIZE] [--older-than DURATION] [--dry-run]`: inspect and LRU-evict the local shared object cache (`GITSLICE_CACHE_MAX_BYTES` / `GS_CACHE_MAX`, default 10 GiB) using CoW/hardlink-safe `os.Remove` while preserving pinned and `.tmp`/`.partial` objects.
- **Containerized CI & `gs runner` (`cli/internal/checkexec/`, `cli/internal/runnerd/`):**
  - Pre-check hydration resolves and materializes declared mounts and exposes them into Docker/Podman/Apple container jobs via `WithWarmCachePaths`.
  - On green checks (`write_on: [pass]`), bounded async writeback uploads deltas and flushes before ephemeral workspace cleanup.

---

## 4. Hybrid Content-Defined Chunking (FastCDC)

Whole-file SHA-256 hashing stays ideal for source files (median 2–4 KiB), while large mutable binaries (`.rlib`, Cargo `dep-graph.bin`, compiled Go/Rust/C binaries, native wheels) benefit from sub-file chunking.

| File Size | Representation | Why |
| :--- | :--- | :--- |
| `< 256 KiB` | Single raw blob (`sha256:<hex>`) | Zero chunk-manifest overhead; preserves existing wire & cache fast path |
| `>= 256 KiB` | FastCDC chunked manifest + chunks (`blobs/chunks/...`) | Pure-Go Gear-table FastCDC (min 16 KiB, avg 64 KiB, max 256 KiB) eliminates single-blob size ceilings, unlocks sub-file dedup, and serves single-chunk range reads |

- `SnapshotManifest.Chunks` records chunk digests alongside each large file entry so `warmcache` negotiates missing chunks via `GetBlobStatus`, uploads only changed chunks, and downloads via batched `ReadBlobs`.
- Object-store GC traces both top-level manifest/blob IDs and all referenced FastCDC chunk keys so live chunks are never swept.

---

## 5. Reachable-Graph Object-Store GC & Pack Compaction

Unreachable objects accumulate from expired build-cache snapshots, abandoned draft changesets, superseded patchsets, and deleted slices.

1. **Snapshot Cutoff & Grace Window (`GracePeriod`, default `24h`):** Any object created within the grace window (or missing a valid timestamp) is skipped to avoid racing in-flight uploads.
2. **Distributed Lease-Coordinated Mark (`server/storage/object_gc.go`, `run_object_gc` in `server/server.go`):**
   - Acquires a coordinator lease (`storage.WithLease(..., "run_object_gc", ...)`) and respects `activity.Gate` (idle-when-unused safe).
   - Enumerates live roots across all refs, slice tags, slice releases, active/recent changesets, `pending_publish`, patchset trees/blobs/edits, and `LiveCacheExtraRootsFunc` (`CacheStore.ListLiveCacheRootTrees`), walking Merkle trees with visited-tree memoization and transitive `BlobID`/`ContentHash`/`StorageLocation`/FastCDC chunk closure.
   - Fails closed on any mark traversal error before sweeping.
3. **Batched Sweep & Admin CLI (`cmd/gitslice-admin`):**
   - Enabled and applying by default (24h grace window, 6h interval); set `GITSLICE_OBJECT_GC_ENABLED=0` to disable or `GITSLICE_OBJECT_GC_APPLY=0` for dry-run mode (tunable via `GITSLICE_OBJECT_GC_INTERVAL`, `GITSLICE_OBJECT_GC_GRACE_PERIOD`, `GITSLICE_OBJECT_GC_BATCH_SIZE`, `GITSLICE_OBJECT_GC_MAX_OBJECTS`). Packfile compaction is also enabled by default (`GITSLICE_PACK_COMPACT_ENABLED=0` to disable).
   - Operators run on-demand sweeps via `gitslice-admin gc --dry-run | --apply [--grace 24h] [--batch-size 500] [--max-objects N] [--json]`.
4. **Pack Compaction (`core/objectstore/packed.Compact`):** Rewrites sparse zstd packs when live-byte density drops below threshold, reclaiming dead space while keeping live packed reads intact.

---

## 6. Security & Isolation Guarantees

- **Draft-vs-main cache-poisoning isolation:** `main` reads `main` only; `draft:<id>` reads its own draft scope with fallback to `main` (never other drafts). Contributors and unlanded changesets cannot write to `main`, and public non-members cannot write caches.
- **Slice access boundaries:** Every `CacheService` RPC enforces the owning slice's read/write ACLs and rejects cross-slice snapshot or changeset references.
- **Path confinement & no secret leakage:** Mount paths and manifest entries are strictly confined inside the workspace (`os.Root`), external symlinks are rejected/skipped, and secret environment variables never enter cache keys or snapshot metadata.
