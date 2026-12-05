# Proposal: Object-Store-First Filesystem & `vfs/` Unification

> **Lifecycle note:** This is an architectural proposal for review prior to implementation. Per [docs/design/AGENTS.md](../design/AGENTS.md), active files in `docs/design/` remain holistic living specs of shipped architecture; as each phase below lands, its durable contracts fold into the owning living docs ([01_gitslice_architecture_design.md](../design/01_gitslice_architecture_design.md), [02_storage.md](../design/02_storage.md), [06_indexing.md](../design/06_indexing.md), [13_file_identity_and_move_history.md](../design/13_file_identity_and_move_history.md), [27_blame.md](../design/27_blame.md)) and this proposal is retired.

---

## 1. Context & Problem Statement

Gitslice already stores immutable file bytes, Merkle tree nodes (`gitslice.tree.v1` JSON and `gitslice.tree.v2` binary Prolly-trees), packed object bundles, and 100 GB code-search shards (`.toc`/`.gidx`) in **Cloudflare R2 / S3 object storage**. However, two structural tensions remain in the current backend:

1. **Unbounded filesystem growth inside SQL (~19 of ~64 tables):**
   While PostgreSQL (and MySQL/TiDB) is ideal for Gitslice's relational control plane and atomic concurrency gating, several filesystem tables still grow linearly with total live files, total objects ever packed, or total commit history:
   - `current_path_entities` + `ref_materialized_heads` — 1 SQL row per live file across every repository (`O(total live files)`).
   - `packed_objects` — 1 SQL row per packed blob/tree ever written (`O(total packed objects)`).
   - `blobs` + `blob_slices` — 1 SQL row per blob plus slice-visibility join rows (`O(total blobs × slices)`).
   - `commits`, `commit_changed_paths`, `commit_entity_changes`, `fs_entities` — grow `O(commits × changed files)`.
   - `blame_snapshots` — derived blame cache stored inside SQL instead of object storage.

2. **Public `vfs/` module is not dogfooded by `gitslice-server`:**
   - `core/` (`objectid`, `objectstore`, `treestore`, `paths`, `diffutil`) is imported by ~284 files across `server/`, `service/`, `internal/`, and `cmd/`.
   - `client/` (`client`, `fusefs`, `nfsfs`) is imported by ~75 files across `internal/cli/`, `internal/mountd/`, `internal/agentd/`, and `internal/mcpserver/`.
   - `vfs/` (`vfs`, `vfs/memory`, `vfs/blame`) has **zero** SQL/gRPC/network dependencies, but is currently imported only by `tests/modules/end_to_end_test.go`. `gitslice-server` duplicates its own blame engine (`internal/blame/` vs. `vfs/blame/`), tree/view reads (`service/repository_*.go` vs. `vfs/fs.go` & `vfs/view.go`), history walks (`internal/postgres/commit_history.go` vs. `vfs/history.go`), and commit/landing logic.

---

## 2. Core Architectural Principle & Target 4-Layer Split

**Design rule:**
- **If it is immutable or grows with repository size, file count, or commit history → `core/` + `vfs/` + Object Storage (R2/S3).**
- **If it is mutable, relational, or coordinates concurrent writers → `gitslice-server` + SQL.**

```text
┌─────────────────────────────────────────────────────────────────────────┐
│ 4. client/ (SDK, CLI workspaces, local cache, FUSE/NFS mounts)          │
├─────────────────────────────────────────────────────────────────────────┤
│ 3. gitslice-server Control Plane (service/ + internal/postgres/)        │
│    SQL ONLY for:                                                        │
│    • Relational control plane: accounts, auth, RBAC, slices, changesets,│
│      patchsets, stacks, approvals, CI checks, secrets, automations      │
│    • Concurrency gating: refs CAS, prunable path_heads, pending_publish │
│    • Ephemeral coordination: outbox, worker_leases, git_imports         │
├─────────────────────────────────────────────────────────────────────────┤
│ 2. vfs/ (Versioned Filesystem Engine — zero DB, dogfooded by server)    │
│    Object-store-native:                                                 │
│    • Immutable commits in objectstore, slice Views, diffs, history,     │
│      and unified blame engine (vfs/blame)                               │
│    • Minimal persistence contract: core/objectstore.Store + RefStore    │
│      (GetRef + CompareAndSwapRef) + optional R2-backed accelerators     │
├─────────────────────────────────────────────────────────────────────────┤
│ 1. core/ (Immutable Content-Addressed Primitives — zero DB/network)     │
│    • objectid, objectstore (+ R2 pack .idx), treestore (Prolly tree.v2  │
│      with optional entity_id / git_blob_id), paths, diffutil,           │
│      range-read shard codecs                                            │
└─────────────────────────────────────────────────────────────────────────┘
```

### Why Keep SQL as the Concurrency Gate (Instead of Pure Object-Store CAS)?
- **High-contention disjoint submits:** `SubmitChangeset` validates approvals, checks, and ref-scoped `path_heads` row locks (`FOR SHARE` on ancestors, `FOR UPDATE` on mutated paths) in a single sub-5 ms SQL transaction, allowing dozens of concurrent agents editing disjoint files under one account to submit without colliding in an optimistic R2 `If-Match` retry storm.
- **Stateless API servers preserved:** Moving concurrency gating out of SQL would require either stateful per-account actors (Durable Objects / Raft leaders) or tolerating 20–60 ms R2 conditional-PUT retries under swarm contention.
- **Zero idle DB traffic preserved:** All background shard builders continue to wait on `internal/activity` (`Idle-When-Unused`); SQL stays small, warm in RAM, and flat at 0 transactions/sec when idle.

---

## 3. Detailed Design by Layer

### 3.1 `core/` — Content-Addressed Primitives & Immutable Indexes

1. **Optional `entity_id` and `git_blob_id` in `gitslice.tree.v2` (`core/treestore/tree_v2.go`):**
   - `GST2` leaf entries already reserve a 1-byte `flags` bitmask. Add two backward-compatible opt-in flag bits:
     - `flagHasEntityID`: appends a fixed 16-byte UUID (`entity_id`) identifying the logical file/directory across moves and renames.
     - `flagHasGitBlobID`: appends a fixed 20-byte Git SHA-1 blob digest so Git Smart HTTP projection never needs a SQL lookup in `blobs.git_blob_id`.
   - Existing `tree.v1` and unflagged `tree.v2` objects remain 100% readable; `entity_id` is propagated on edits/renames and freshly assigned on file creation or copy.

2. **Object-store-native pack index (`core/objectstore/packed`):**
   - Today `packed.Store` stores `object_key → (pack_key, offset, length, codec)` in SQL `packed_objects`.
   - Replace the SQL table with immutable pack index files (`.pidx`) + per-account (or sharded) pack manifests in R2, using the same two-object range-read layout proven in `internal/searchshard` ([42_stateless_code_search.md](../design/42_stateless_code_search.md)):
     - Hot/new writes land either as direct R2 objects (immediately edge-cacheable) or small batch packs with a co-written `.pidx` sidecar.
     - Background compaction periodically merges small packs into compacted `.pack` + `.pidx` bundles; the existing 64-way lock-striped `locCache` in `core/objectstore/packed/loc_cache.go` remains unchanged.

3. **Immutable history index shards (shared codec in `core/` or `vfs/`):**
   - Mirror the `.toc` (small, full-read cached) + `.gidx` (byte-range read only) design from `internal/searchshard` for commit/path/entity history:
     - Per-ref `history/manifests/<manifest_hash>.json` pointing to immutable history shards covering commit ranges `[min_seq, max_seq]`.
     - Each shard contains: compact commit-graph table (`commit_id → parent_ids, root_tree_id, timestamp, prefix-lookup bucket`), changed-path prefix postings / Bloom filters (for `gs log <path>` and slice-scoped history), and `entity_id` commit postings (for move-following history and blame step planning).
     - Queries against HEAD combine the newest shard with a tiny live walk over the uncompacted tail commits (bounded to a few hundred commits).

### 3.2 `vfs/` — Zero-DB Filesystem Engine Dogfooded by `gitslice-server`

1. **Store immutable commits in `core/objectstore.Store`:**
   - Persist `gitslice.commit.v1` JSON (already canonically defined in `core/objectid`) at `commits/sha256/{h[0:2]}/{h[2:4]}/{h}.json` (including `changed_paths` / move edges).
   - Wrap with an in-memory LRU commit cache inside `vfs.FS` (immutable, never stale).

2. **Narrow `vfs.MetaStore` to a 2-method `RefStore` + optional accelerators:**
   ```go
   // RefStore is the minimal transactional gate required by vfs.FS.
   type RefStore interface {
       GetRef(ctx context.Context, name string) (Ref, error)
       CompareAndSwapRef(ctx context.Context, name, expectedCommitID string, next Ref) error
   }
   ```
   - Optional interfaces (`HistoryIndex`, `BlameSnapshotStore`) can be attached via `vfs.Option` (defaulting to object-store-backed implementations or live commit walks when omitted).
   - Keep `vfs.MetaStore` as a compatibility adapter during v0.x transitions if needed.
   - Any consumer can now run `vfs` on **in-memory**, **local disk**, **SQLite**, **R2 conditional `If-Match` PUTs**, or **PostgreSQL** with ~50 lines of `RefStore` glue.

3. **Expose batch commit building alongside optimistic `vfs.FS.Commit`:**
   - Keep [`vfs.FS.Commit`](../../vfs/landing.go) (optimistic `GetRef → reconcile → CompareAndSwapRef` retry loop) for embedded and low-contention callers.
   - Add a pure batch builder (e.g., `vfs.FS.BuildCommitChain(ctx, baseCommitID, batchEdits)`) built on `treestore.ApplyEditChain` that returns materialized `[]Commit` objects and flushes new trees + commit objects to `objectstore.Store` in one batch — without touching `RefStore`.
   - `gitslice-server`'s 3-stage publisher (`internal/postgres/changeset_publish.go`) calls `BuildCommitChain` during Stage 2 (outside any SQL transaction) and performs ref CAS + `pending_publish` finalization in Stage 3.

4. **Unify `internal/blame/` onto `vfs/blame/`:**
   - Extend `vfs/blame` with the server's structured `Trace` instrumentation and pluggable `HistoryPlanner` (so it can use either history shards or commit walks) + `BlameSnapshotStore` (backed by R2 objects `blame/<commit_id>/<sha256(path)>.zst`).
   - Delete the duplicate blame engine in `internal/blame/engine.go` and have `service/blame.go` + `RunBlameWarmer` call `vfs/blame` directly.

5. **Dogfood `vfs` reads, views, and diffs in `service/`:**
   - Route `service/repository_read.go`, `service/repository_trees.go`, and `service/changeset_diff.go` through `vfs.FS` / `vfs.View` (with slice path-prefix boundaries enforced by `vfs.View` + `internal/authz`), eliminating duplicate tree/view wrappers in `internal/postgres/`.

### 3.3 `gitslice-server` SQL Concurrency Gate — Table-by-Table Plan

All ~45 control-plane tables (`accounts`, `subjects`, `slices`, `changesets`, `patchsets`, `approvals`, `check_runs`, `secrets`, `automation_runs`, `worker_leases`, etc.) remain in SQL unchanged.

For the 19 filesystem/repository tables currently in SQL:

| SQL Table(s) | Target State | Notes |
| --- | --- | --- |
| `refs` | **Keep in SQL** | 1 row per account ref; atomic CAS head pointer. |
| `pending_publish`, `outbox` | **Keep in SQL** | Ephemeral queues; empty when drained. |
| `path_heads` | **Keep in SQL (bounded & prunable)** | Already lazily seeded from R2 trees in `internal/postgres/path_bases.go`. Add idle pruning once `pending_publish` is empty for a ref so table size stays `O(active working set)`, not `O(total repo files)`. |
| `git_imports`, `git_import_commits` | **Keep in SQL (ephemeral job state)** | Operational import progress; prunable after import completion. |
| `blame_snapshots` | **Move to R2** | Content-addressed `blame/<commit>/<path_hash>.zst` via `vfs.WithBlameSnapshots`. |
| `current_path_entities`, `ref_materialized_heads`, `fs_entities` | **Move to R2 (`tree.v2`)** | Embed 16-byte `entity_id` in `gitslice.tree.v2` entries; drop flat HEAD mirror and serve HEAD lookups via warm Prolly-tree LRU (`treestore.nodeCache`) + edge cache. |
| `packed_objects` | **Move to R2** | Replace with immutable `.pidx` / pack manifests in R2 + existing in-memory `locCache`. |
| `blobs`, `blob_slices` | **Move to R2** | Tree entries already hold `blob_id`, `content_hash`, `size`, `mode`; add optional `git_blob_id` to `tree.v2`. Namespace R2 blob keys by account (`blobs/<account>/...`) to enforce tenant isolation without SQL `blob_slices` checks. |
| `commits`, `commit_changed_paths`, `commit_entity_changes` | **Move to R2** | Store `gitslice.commit.v1` JSON in R2 + per-account immutable history shards (`.toc`+`.gidx`) for path/entity log pagination and prefix commit resolution. |

---

## 4. Incremental Rollout Plan

Each phase is independently valuable, behind a feature flag or dual-read path, and reversible without downtime:

| Phase | Scope | Primary Benefit |
| --- | --- | --- |
| **Phase 1: Blame unification & R2 snapshots** | Extend `vfs/blame` with `Trace` + planner hooks; add R2 `BlameSnapshotStore`; switch `service/blame.go` & warmer to `vfs/blame`; retire SQL `blame_snapshots`. | First real dogfooding of `vfs/`; removes derived cache blobs from SQL. |
| **Phase 2: R2 commit objects, `vfs.RefStore`, & server read dogfooding** | Dual-write `gitslice.commit.v1` to R2; add `vfs.RefStore` + `BuildCommitChain`; wire `service/repository_*` reads, diffs, and views onto `vfs.FS` / `vfs.View`. | Eliminates read/view/commit duplication; enables zero-DB `vfs` with R2 `If-Match`. |
| **Phase 3: `entity_id` in `tree.v2` & retire `current_path_entities`** | Add `flagHasEntityID` (16B) to `gitslice.tree.v2`; backfill/propagate on edits; benchmark warm Prolly-tree `GetFile` vs. `ref_materialized_heads`; drop `current_path_entities` + `ref_materialized_heads` + `fs_entities`. | **Biggest Postgres storage win:** eliminates `O(total live files)` SQL mirror. |
| **Phase 4: R2 pack `.pidx` & retire `packed_objects`** | Write `.pidx` sidecars and compacted pack manifests to R2; switch `packed.Store` index lookup to `.pidx` + `locCache`; retire SQL `packed_objects`. | **Biggest Postgres write/IOPS win:** eliminates `O(total objects)` SQL index. |
| **Phase 5: Account-scoped R2 blobs & retire `blobs` / `blob_slices`** | Add `flagHasGitBlobID` (20B) to `tree.v2`; verify blob existence via account-scoped R2 `HEAD`/bloom + upload verification; retire SQL `blobs` & `blob_slices`. | Stronger tenant isolation, simpler GDPR account deletion, zero upload SQL fan-out. |
| **Phase 6: R2 history shards, `path_heads` pruning, & retire SQL history** | Build per-account immutable `.toc`/`.gidx` history shards via `indexworker`; switch `gs log`, entity history, and `ResolveCommit` to shards + live tail walk; move exact-move inference to patchset-local diffing; enable idle `path_heads` GC; retire `commits`, `commit_changed_paths`, `commit_entity_changes`. | Completes bounded-SQL architecture; Postgres size becomes independent of repo/history size. |

---

## 5. Key Trade-Offs, Risks & Verification Gates

1. **Cold `GetFile` latency after retiring `current_path_entities` (Phase 3):**
   - Warm Prolly-tree lookups are sub-millisecond (200K-entry `treestore.nodeCache`), whereas a cold lookup traverses tree depth (`O(depth)` R2 reads if uncached).
   - *Mitigation:* Keep root/upper tree levels hot via `treestore.nodeCache` and prefetch ancestor nodes on `ReadSubtree` / `ReadTrees`. Gate Phase 3 on `tests/bench` p50/p95 `GetFile` regression checks.
2. **Short commit-prefix resolution (`ResolveCommit`, Phase 6):**
   - Without SQL `commits`, resolving an 8-char prefix (`gs show a1b2c3d4`) scans the account's history-shard prefix bucket + uncompacted tail commits instead of a SQL `LIKE 'a1b2c3d4%'` query.
   - *Mitigation:* Sort/bucket commit IDs by first 2 bytes inside the `.toc` (full-read cached) so prefix lookup is a single in-memory binary search per shard.
3. **Exact-move inference without global `PathsByContentHash(path_heads)` (Phase 6):**
   - `internal/postgres/blob_store.go` (`PathsByContentHash`) currently scans `path_heads`. Once `path_heads` is pruned to an active working set, exact-move inference matches deleted paths against added paths **within the same patchset** (using `base_tree` content hashes), which is both faster and avoids cross-commit false positives.
4. **Account-scoped blobs & cross-account `CopyPath` (Phase 5):**
   - Namespacing blobs under `blobs/<account>/...` drops cross-account deduplication (minimal cost at R2 pricing) and requires cross-account `CopyPath` to perform server-side R2 `CopyObject` into the destination account prefix rather than sharing raw keys.
   - *Benefit:* Eliminates cross-tenant dedup side-channels (`blob_slices`) and makes account deletion a clean prefix wipe.
5. **Verification gates for every phase:**
   - Full storage parity suite (`internal/storage/storagetest`) + real-Postgres/MySQL migration parity (`TestPostgresAndMySQLMigrationsParity`).
   - `Idle-When-Unused` audit: `pg_stat_database.xact_commit` stays flat with zero HTTP/gRPC traffic.
   - Benchmark comparisons in `tests/bench` (`GetFile`, `ListDirectory`, `SubmitChangeset` concurrent swarm, `Blame`, `ListCommitPageByPathPrefixes`).
   - Multi-tenant isolation tests confirming account B cannot read, probe, or resolve account A's blobs, commits, or history shards.

---

## 6. Open Questions for Review

1. **Phase 5 blob scoping (`blobs/<account>/...`):** Are we comfortable dropping cross-account blob deduplication in exchange for eliminating `blobs`/`blob_slices` from SQL and gaining strict per-account storage isolation?
2. **`vfs` v0.x API compatibility:** Should `vfs.Open` keep accepting the existing 6-method `MetaStore` alongside the new 2-method `RefStore` (via a tiny adapter), or make a clean breaking cut to `RefStore` before `vfs v1.0`?
3. **Execution order:** Do you want to start with **Phase 1 (blame unification + R2 blame snapshots)** as a low-risk proof point of `vfs/` dogfooding, or prioritize **Phase 3 (`entity_id` in `tree.v2` + retiring `current_path_entities`)** first for maximum immediate Postgres size reduction?
