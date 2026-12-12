# Design Doc 45: Warm Build-Cache Slices, Content-Defined Chunking (CDC) & Object-Store Compaction

Status: **RFC / Proposed**  
Date: 2026-12-12  
Related: `02_storage.md`, `30_lazy_workspaces.md`, `34_automations.md`

---

## 1. Motivation

Gitslice already makes **source checkout** nearly instant:

- Local workspaces (`gs init`) share 97–98% of disk blocks via APFS `clonefile` / Linux `FICLONE` with zero FUSE overhead.
- Ephemeral cloud/CI sandboxes (`gs init --lazy`) mount a 100 GiB monorepo in ~200 ms on ~3 MiB of disk.

Once source checkout drops below a second, the **real cold-start bottleneck** for fleets of coding agents and ephemeral CI runners shifts to **build artifacts and dependency trees**:

- Rust `target/` folders commonly reach 15–60 GiB per workspace.
- JavaScript/TypeScript `node_modules/` and `.next/` / Vite caches routinely reach 1–5 GiB.
- Go `GOCACHE` / `GOMODCACHE`, Bazel/Buck output bases, and Python `.venv/` take minutes to cold-populate inside every new sandbox.

Storing build outputs inside the **source** slice is an anti-pattern: it pollutes code history, breaks backups/replication budgets, and conflates immutable source provenance with disposable build state. At the same time, treating build caches as opaque tarballs loses deduplication across small incremental rebuilds and forces multi-gigabyte downloads before the first compiler invocation.

This RFC proposes a clean separation of concerns:

1. **Warm Build-Cache Slices (Ephemeral Artifact Stores):** Separate, TTL-governed versioned trees for build outputs (`target/`, `node_modules/`, `.next/`, `GOCACHE`) mounted *alongside* a source workspace via CoW or lazy FUSE/NFS.
2. **Optional Content-Defined Chunking (FastCDC):** Sub-file deduplication for large mutable binary artifacts (>256 KiB) in `gitslice.io/gitslice/core/objectstore`, keeping the zero-overhead whole-blob fast path for small source files.
3. **Reachable-Graph Compaction & Garbage Collection:** Online, lease-coordinated mark-and-sweep GC that reclaims unreferenced chunks/blobs from abandoned changesets, superseded patchsets, and expired build-cache snapshots.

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
              (CoW / lazy)  │                     │  (CoW / lazy)
                            ▼                     ▼
                 ┌───────────────────────────────────────────┐
                 │       Agent Sandbox / gs runner Job       │
                 │  /workspace/acme/app       (source)       │
                 │  /workspace/acme/app/target (warm cache)  │
                 └───────────────────────────────────────────┘
```

### Core Properties

- **Two retention tiers, one client protocol:** Build-cache snapshots use the same content-addressed Merkle tree and `Remote` fetch/upload protocol as source slices, but live in an isolated namespace (`cache/<account>/<slice>/<key>`) with independent storage buckets/prefixes and retention policies.
- **Zero-copy warm start:** Forking a warm build snapshot for a new agent workspace or CI check copies **0 bytes** on the server and mounts in milliseconds via `--lazy` (streaming only the `.rlib` / `.d` / `.js` files the compiler actually opens) or local CoW clonefile/FICLONE from the host object cache.
- **Independent writeback:** After a successful build or test run, the agent or `gs runner` commits *only the changed build chunks* back to the build-cache head (using optimistic CAS or LWW per cache key) without touching the source commit graph.

---

## 3. Declarative Configuration (`.gitslice/cache.yaml` or `.gitslice/automations.yaml`)

Folder owners opt in to warm build-cache mounts declaratively:

```yaml
version: 1
mounts:
  - name: cargo-target
    mount_path: target
    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
    fallback_keys:
      - "rust-{{os}}-{{arch}}-"
    retention: 7d
    max_snapshots: 20
    write_on: [pass, manual]   # commit updated build tree after green CI or `gs cache push`

  - name: node-modules
    mount_path: node_modules
    key: "pnpm-{{os}}-{{arch}}-{{hash('pnpm-lock.yaml')}}"
    fallback_keys:
      - "pnpm-{{os}}-{{arch}}-"
    retention: 14d
    max_snapshots: 10
```

### CLI & Runner Workflow

- **Local agents:**
  - `gs init acme/app ./agent-1 --warm-cache` (or `gs cache mount` inside an existing workspace) resolves the best matching key (exact lockfile hash first, then newest prefix fallback) and materializes/mounts each build directory via local CoW or `--lazy`.
  - `gs cache push [name]` uploads changed chunks/entries as a new build snapshot for the resolved key.
- **Containerized CI & `gs runner`:**
  - `checkexec` mounts the resolved warm build tree directly at the check's configured cache path (replacing cold empty host folders on first boot of an autoscaled runner VM).
  - On check pass (`write_on: [pass]`), the runner asynchronously diffs the mounted build dir against its base snapshot and uploads only modified chunks.

---

## 4. Content-Defined Chunking (FastCDC) in `core/objectstore`

Whole-file hashing (`sha256(file)`) is ideal for source files (median ~2–4 KiB), where chunking adds metadata overhead with negligible dedup gain. For build outputs (10–200 MiB `.rlib` archives, incremental Cargo `dep-graph.bin`, SQLite caches, webpack/vite bundles), changing a few kilobytes forces re-uploading and storing the entire file.

### Hybrid Threshold Strategy

| File Size | Representation | Why |
| :--- | :--- | :--- |
| `< 256 KiB` (default) | Single raw blob (`sha256:<hex>`) | Zero chunk-manifest overhead; preserves existing wire & cache fast path |
| `>= 256 KiB` (opt-in per store/slice) | Chunked blob manifest (`cdc:sha256:<hex>`) | FastCDC rolling hash (min 16 KiB, avg 64 KiB, max 256 KiB) splits large binaries into content-addressed chunks |

### Wire & Storage Compatibility

- **Manifest object:** A small deterministic CBOR/JSON/protobuf list of `(chunk_sha256, byte_len)` pairs stored under the file's logical `content_hash` (or tagged `ChunkedManifest` envelope in `core/objectstore`).
- **Transparent reads:** `vfs.Snapshot` and `client/lazyfs` stream chunks on demand for range reads (`pread` at offset `N` only fetches the covering 64 KiB chunk, not the full 100 MiB `.rlib`!).
- **Incremental uploads:** `BatchCheckBlobs` / `UploadBlobs` negotiates missing chunk hashes first, so an incremental Rust rebuild that edits 60 MiB of a 30 GiB `target/` tree uploads ~60 MiB of unique chunks instead of gigabytes.

---

## 5. Reachable-Graph Compaction & Garbage Collection

Long-running Gitslice deployments accumulate unreachable objects from:

- Expired warm build-cache snapshots (beyond `retention` or `max_snapshots`).
- Abandoned draft changesets and superseded patchsets past retention.
- Deleted slices or compacted local checkpoints.

### Two-Phase Online Mark-and-Sweep GC

1. **Snapshot Cutoff & Grace Window (`T_grace`, default 24h):**
   - Any object created after `now() - T_grace` is immune from deletion, preventing races with in-flight `UploadBlobs` calls that haven't yet committed a tree/patchset referencing the blob.
2. **Distributed Lease-Coordinated Mark (`run_object_gc`):**
   - Acquire a DB coordinator lease (`storage.WithLease`), mirroring `run_log_compaction`.
   - Enumerate live roots:
     - All commits reachable from `refs/global/main`, active slice tags, and slice releases.
     - All non-expired draft/open changeset patchsets (plus recent closed/abandoned patchsets inside retention).
     - All active build-cache snapshot heads within `(retention, max_snapshots)`.
   - Walk Merkle trees incrementally (caching already-visited `tree_id`s in a bloom/hash set so shared subtrees are visited once) to mark reachable `blob_id`s and CDC `chunk_id`s.
3. **Batched Sweep & Pack Compaction:**
   - Delete unmarked objects older than `T_grace` from the object store in bounded batches (rate-limited to avoid I/O spikes).
   - For packed zstd bundles (`core/objectstore/packed`), rewrite packs whose live-byte ratio drops below 50% (compaction), reclaiming dead space while keeping hot sequential reads intact.
4. **Local Cache GC (`gs cache prune`):**
   - Extend the client's local shared object cache with LRU eviction bounded by `GITSLICE_CACHE_MAX_BYTES` while respecting active workspace CoW hardlink/clonefile references.

---

## 6. Security & Isolation Guarantees

- **Cache poisoning prevention:** Build-cache writes from untrusted draft changesets are scoped to a per-changeset/draft namespace; only landed commits on `main` (or admin-approved checks) promote a snapshot to the shared slice build-cache key.
- **Slice access boundaries:** A build-cache slice inherits the owning slice's read/write ACLs and never crosses account or visibility boundaries.
- **No secret leakage:** Secret env vars injected into CI checks are never written into cache keys or snapshot metadata.

---

## 7. Phased Implementation Plan

| Phase | Scope | Key Deliverables |
| :--- | :--- | :--- |
| **Phase 1: Object-Store GC & Local Cache Prune** | `server`, `cli` | Reachable-graph mark-and-sweep GC with 24h grace window, `gitslice-admin gc --dry-run/--apply`, and `gs cache prune` for local object cache. |
| **Phase 2: FastCDC in `core/objectstore`** | `core`, `vfs`, `client` | Hybrid threshold (`>= 256 KiB`) FastCDC chunking, range-read chunk streaming in `lazyfs`, and chunk-level dedup in `UploadBlobs`. |
| **Phase 3: Warm Build-Cache Slices** | `proto`, `contracts`, `server`, `cli` | Ephemeral `cache/` snapshot RPCs (`ResolveCache`, `CommitCacheSnapshot`), `.gitslice/cache.yaml` validation, `gs cache mount|push|list|prune`, and `gs init --warm-cache`. |
| **Phase 4: `gs runner` Warm Build Integration** | `cli/internal/checkexec`, `cli/internal/runnerd` | Automatic warm build mount hydration on autoscaled/ephemeral runners and async delta writeback on green checks. |

---

## 8. Success Metrics

- **Cold Rust/TS agent sandbox build time:** >80% reduction in first-build wall time vs. cold `cargo build` / `pnpm install`.
- **Build-cache storage dedup:** >=15× logical-to-physical compression across 50+ incremental build snapshots.
- **Reclaim efficiency:** GC + pack compaction reclaims >90% of unreachable bytes from expired build snapshots and abandoned draft patchsets with zero read errors on live history.
