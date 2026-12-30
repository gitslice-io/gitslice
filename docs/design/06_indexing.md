# Gitslice Indexing Design

This document defines Gitslice's derived indexes, transactional outbox,
background index worker, synchronous prefix tables, and rebuild rules.

Related documents:

- [00_product.md](00_product.md): product overview
- [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md): top-level architecture
- [02_storage.md](02_storage.md): authoritative storage schema and object store
- [07_conflict_resolution.md](07_conflict_resolution.md): path-head CAS and batched submit
- [13_file_identity_and_move_history.md](13_file_identity_and_move_history.md): entity-aware move history
- [27_blame.md](27_blame.md): line-level blame snapshots
- [42_stateless_code_search.md](42_stateless_code_search.md): stateless range-read code search shards (`server/internal/searchshard`)

## 1. Indexing Principles

Indexes are derived data. They accelerate reads, history queries, slice
coverage lookups, move-following log/blame, and commit prefix resolution, but
they are never the source of truth.

The authoritative source of truth remains:

```text
refs
commits
tree nodes (gitslice.tree.v1 in object storage)
blobs (object storage + blobs table)
slices (included_paths, submit settings)
patchsets / pending_publish
```

Every derived index can be rebuilt from those source objects. Correctness-critical
paths (submit admission, authorization, Git projection history) either read
authoritative tables directly or gate fast paths on explicit head-equality
markers (`ref_materialized_heads`).

## 2. Implemented PostgreSQL Derived Tables

All currently implemented derived indexes live in PostgreSQL alongside the
authoritative metadata tables:

```sql
-- Transactional outbox for asynchronous derived-index updates
outbox(
  id            bigserial primary key,
  kind          text not null,          -- currently: 'commit_published'
  payload       jsonb not null,
  created_at    timestamptz not null default now(),
  processed_at  timestamptz,
  attempts      integer not null default 0
)

-- Per-ref changed-path history index
commit_changed_paths(
  target_ref    text not null references refs(name),
  commit_id     text not null references commits(id),
  path          text not null,
  change_kind   text not null default 'modified',
  committed_at  timestamptz not null,
  primary key(target_ref, commit_id, path)
)

-- Stable file/directory entity catalog
fs_entities(
  account_id        text not null references accounts(id),
  entity_id         text not null,
  kind              text not null,
  created_commit_id text references commits(id),
  deleted_commit_id text references commits(id),
  created_at        timestamptz not null default now(),
  primary key(account_id, entity_id)
)

-- Materialized head path -> entity/content mapping
current_path_entities(
  target_ref    text not null references refs(name),
  path          text not null,
  account_id    text not null,
  entity_id     text not null,
  kind          text not null,
  content_hash  text,
  mode          integer,
  updated_at    timestamptz not null default now(),
  primary key(target_ref, path),
  foreign key(account_id, entity_id) references fs_entities(account_id, entity_id)
)

-- Entity-aware commit change lineage
commit_entity_changes(
  target_ref    text not null references refs(name),
  commit_id     text not null references commits(id),
  account_id    text not null,
  entity_id     text not null,
  kind          text not null,
  path          text not null,
  old_path      text,
  change_kind   text not null,
  source        text not null default 'explicit',
  confidence    integer not null default 100,
  content_hash  text,
  mode          integer,
  committed_at  timestamptz not null,
  primary key(target_ref, commit_id, account_id, entity_id, path, change_kind),
  foreign key(account_id, entity_id) references fs_entities(account_id, entity_id)
)

-- Synchronous slice prefix lookup table
slice_included_paths(
  slice_id  text not null references slices(id) on delete cascade,
  prefix    text not null,
  primary key(slice_id, prefix)
)

-- Head-equality marker gating flat-index read fast paths
ref_materialized_heads(
  target_ref  text primary key references refs(name),
  commit_id   text not null,
  updated_at  timestamptz not null default now()
)

-- Cached line-level blame snapshots
blame_snapshots(
  commit_id   text not null,
  path        text not null,
  data        bytea not null,
  created_at  timestamptz not null default now(),
  primary key(commit_id, path)
)

-- Slice-scoped SCIP code intelligence index metadata pointing to ObjectStore shards
codeintel_indexes(
  id                      text primary key,
  slice_id                text not null,
  account                 text not null default '',
  slice_name              text not null default '',
  commit_id               text not null,
  indexer_name            text not null default '',
  indexer_version         text not null default '',
  root_object_key         text not null,
  document_count          integer not null default 0,
  symbol_count            integer not null default 0,
  occurrence_count        integer not null default 0,
  size_bytes              bigint not null default 0,
  uploaded_by_subject_id  text not null,
  created_at              timestamptz not null default now()
)
```

Key supporting indexes include:

- `idx_outbox_processed_id` on `outbox(processed_at, id)`
- `idx_commit_changed_paths_ref_path_time` and `idx_commit_changed_paths_path_time`
- `idx_current_path_entities_ref_prefix`, `idx_current_path_entities_ref_entity`, `idx_current_path_entities_ref_path_pattern` (`text_pattern_ops`), and partial indexes for `.gitslice/` config discovery
- `idx_commit_entity_changes_ref_entity_time` and `idx_commit_entity_changes_ref_path_time`
- `idx_slice_included_paths_prefix` on `slice_included_paths(prefix)`
- `idx_commits_id_prefix` on `commits(id text_pattern_ops)` for short commit ID prefix resolution
- `idx_codeintel_indexes_slice_commit` on `codeintel_indexes(slice_id, commit_id, created_at desc, id desc)` and `idx_codeintel_indexes_slice_created` on `codeintel_indexes(slice_id, created_at desc, id desc)`

## 3. Update Flows

### 3.1 Asynchronous Outbox (`commit_published`)

When the submit publisher lands a commit (or batch of commits) and moves
`refs/accounts/<account>/main` (or legacy `refs/global/main`) via CAS, it writes a `commit_published` row to `outbox` in
the same PostgreSQL transaction. The payload contains `target_ref`,
`base_commit_id`, `commit_id`, `patchset_id` (or `file_edits`), `changed_paths`,
and `committed_at`.

`ChangesetStore.ProcessOutbox` (`server/postgres/outbox.go`) drains pending
rows in ID order:

1. Acquires a transaction-scoped advisory lock (`pg_advisory_xact_lock(724943, 1)`) so only one outbox step applies entity transitions at a time.
2. Selects the next unprocessed row (`where processed_at is null and id > $1 order by id limit 1 for update skip locked`).
3. Opens a `savepoint outbox_apply` and runs `applyCommitPublishedOutboxTx`:
   - inserts rows into `commit_changed_paths`
   - loads `file_edits` (from the patchset when `patchset_id` is set, else inline) and updates `fs_entities`, `current_path_entities`, and `commit_entity_changes` (`applyEntityHistoryTx`)
   - advances `ref_materialized_heads(target_ref, commit_id)` in the **same transaction** so the flat-index read fast path (`RepositoryStore.GetFile` / `GetEntry` and `path_bases` head lookups) only engages when `current_path_entities` matches the requested head commit
4. On success, releases the savepoint and sets `processed_at = now()`. On failure, rolls back to the savepoint and increments `attempts`.

`commit_published` is currently the only outbox event kind.

### 3.2 Index Worker & Activity Idle Gating

`server/internal/indexworker/worker.go` runs a background loop that calls
`store.ProcessOutbox(ctx, batchSize)` (default `batchSize = 128`):

- **Immediate wake via `Nudge()`**: commit publication nudges the worker so newly landed commits are indexed with minimal latency (resets delay to `defaultInterval = 25ms`).
- **Exponential backoff**: empty polls double the poll delay from `25ms` up to `defaultMaxInterval = 60s`; errors retry after `errorRetryInterval = 1s`.
- **Queue depth metrics**: samples `OutboxDepth` every `30s` (`depthSampleInterval`) and immediately after a batch processes rows, exporting queue depth and processed/failed counters.
- **Idle gating (`server/internal/activity`)**: before each timer-driven poll, the worker calls `activity.Default.Wait(ctx)`. Once no request has been active for `activity.IdleAfter` (`5m`), the worker sleeps without querying PostgreSQL so Neon can scale to zero. Any incoming request or `Nudge()` wakes it immediately.

### 3.3 Synchronous `slice_included_paths` Updates

`slice_included_paths` is **not** updated via the outbox. `SliceStore`
(`server/postgres/slice_store.go`, `slice_lifecycle.go`) updates
`slice_included_paths` synchronously inside the same transaction whenever a
slice is created, updated, or deleted. This guarantees that covering-slice
queries and authorization checks immediately observe the latest slice
definition with zero async lag.

### 3.4 Blame Snapshots (`blame_snapshots`)

Line-level blame snapshots are populated lazily on `Blame` queries and by the
activity-gated blame warmer; see [27_blame.md](27_blame.md).

### 3.5 Versioned Derived Data (`server/internal/derived/`)

Beyond PostgreSQL relational indexes, `derived.Manager` computes immutable,
versioned artifacts stored in `ObjectStore` under
`derived/<name>/v<version>/<hash[0:2]>/<hash[2:4]>/<hash>.json.zst` (plus
deduplicated tree/node keys), with bounded LRU caches keyed by
`(id, name, version)` and caller-cancel-isolated singleflight deduplication:

- **`fsnodes` (v1)** (`server/internal/derived/fsnodes.go`): per-directory recursive
  file/dir counts, total byte sizes, and content digests derived incrementally
  in $O(\text{changed directories})$ by reusing unchanged child `tree_id`s.
- **`skeleton_manifests` (v1)** (`server/internal/derived/skeleton.go`): path-only
  tree structures stripped of blob hashes, sizes, and modes, enabling
  `DiffSkeleton` to skip entire unchanged subtrees even when file contents or
  modes change.

`indexworker.Worker` triggers asynchronous, non-blocking derivation for newly
published commits from `OutboxProcessResult.CommitIDs` without stalling commit
publication or outbox draining, and `RepositoryService` exposes authorized
on-demand helpers (`GetDirectoryStats`, `DiffDirectorySkeleton`).

### 3.6 In-Memory Segmented Changelog (`server/internal/commitgraph/`)

`commitgraph.IdDag` maintains an in-memory segmented commit DAG (coalescing
contiguous single-parent chains into compact `Segment{Low, High, Parents}`
ranges with binary/JSON CRC32 snapshots) wrapped around `RepositoryStore` via
`commitgraph.WrapRepository`. `IsAncestor`, `MergeBase`/`MergeBases`,
`Ancestors`, `Range`, and unfiltered `ListCommitPage` resolve from RAM in
microseconds while transparently falling back to SQL storage for unhydrated or
incomplete subgraphs (dangling parents are withheld until visible).
`commitgraph.Hydrator` hydrates history asynchronously off the startup and
publish critical paths using bulk chunked queries (`CommitAncestry` +
`GetCommitParents`) gated by `activity.Gate`.

### 3.7 Stateless Code Search Shards (`server/internal/searchshard/`)

Full-text trigram, symbol, and reference search (`SearchCode`, `FindSymbols`,
`FindReferences`) is backed by immutable range-read shards in object storage
(`gitslice.searchshard.v1`, see [42_stateless_code_search.md](42_stateless_code_search.md)).
`indexworker.Worker` compacts search shards on a decoupled latest-wins goroutine
using uncached packed reads (`BulkObjects`) so slow tree-metadata backfills
never block search compaction and background scans never evict hot object cache
entries. While `fsnodes` and `skeleton_manifests` backfill eagerly on published
commits, `derived.SymbolsName` remains lazy on demand per slice subtree to keep
server memory bounded.

### 3.8 Semantic Code Intelligence (`codeintel/`, `server/service/codeintel/`)

Semantic symbol navigation (go-to-definition, implementations, find-references,
and hover documentation) is exposed through `gitslice.core.v1.CodeIntelService`
(`proto/core/v1/codeintel.proto`), the `gs codeintel` CLI, and MCP tools
(`go_to_definition`, `symbol_hover`, and position-aware `find_references`).
Resolution runs entirely in pure Go (`CGO_ENABLED=0`) with zero background
polling timers (strictly idle-when-unused) across two strictly separated
packages enforced by `TestGoBackendArchitectureBoundaries`
(`server/architecture_test.go`):

- **`codeintel/` (Pure Indexing & CAS Engine):** Never imports
  `proto`, `grpc`, `server/service`, or `server/postgres`. Houses SCIP wire
  streaming (`scip.go`), canonical CAS manifest/shard types (`types.go`),
  binary Zstd codecs (`codec.go`), full compilation (`compiler.go`),
  incremental delta compaction and manifest fast-forward (`delta.go`), cached
  `ObjectStore` I/O and CAS GC (`store.go`), live draft overlays (`overlay.go`),
  line-level diff mapping, cross-file projection, and hybrid occurrence merging
  (`diffmap.go`), semantic early-cutoff (`earlycutoff.go`, `earlycutoff_lex.go`,
  `earlycutoff_go.go`, `earlycutoff_ts.go`, `earlycutoff_jvm.go`,
  `earlycutoff_py.go`, `earlycutoff_rust_swift.go`), and zero-config heuristic
  fallback (`fallback.go`, `fallback_go.go`, `fallback_generic.go`).
- **`server/service/codeintel/` (Authorized RPC & Workflow Orchestration):**
  Split into single-responsibility files for service lifecycle, per-slice
  locking, ingestion, and retention GC (`service.go`), target/slice/tree/blob
  resolution (`target.go`), incremental delta ingestion (`delta.go`), 3-tier
  file and symbol resolution (`resolve.go`), draft overlay ingestion and
  cross-file diff projection (`overlay.go`), and post-commit fast-forward /
  overlay promotion (`fastforward.go`).

Queries resolve across three unified precision tiers:

1. **Tier 2 — Precise SCIP & Content-Addressed Shards (`precision = "precise"`):**
   - External CI pipelines or `gs codeintel upload` submit raw or
     gzip-compressed Sourcegraph `.scip` payloads to `UploadCodeIntelIndex`
     (bounded at 128 MiB compressed / 512 MiB decompressed / 10M occurrences).
   - Native Gitslice automations (hosted containers and self-hosted runner jobs
     via a token-gated `GITSLICE_BRIDGE_URL`) manage SCIP indexes with **zero
     user tokens or folder secrets** via `GET`/`POST`/`PUT /automation-codeintel`
     (`server/service/automation_codeintel.go`) or automatically when uploading
     an artifact named `codeintel[-<label>].scip[.gz]` to
     `PUT /automation-artifacts/{name}` (`server/service/automation_artifacts.go`).
     - `GET /automation-codeintel` returns the newest matching index for
       `(slice, indexer, path_prefix)` along with a server-computed `diff`
       (`changed_paths`, `deleted_paths`, `truncated`) from `DiffTreeAtTree`
       between the last indexed commit and the run's target commit (or draft
       patchset `ResultTreeId` when `overlay=true`), scoped strictly to
       `runFolder` and `slice`.
     - **Semantic Early-Cutoff (`earlycutoff.go` + per-language extractors):**
       When a diff is non-truncated and touches at most 200 files,
       `GET /automation-codeintel` performs bounded concurrent reads (16
       workers, 2 MiB/file cap) and computes deterministic public/exported API
       fingerprints (`ComputeFileExportHash`, `ClassifyChangedFiles`) for Go,
       TypeScript/JavaScript, Kotlin, Java, Rust, Python, and Swift—ignoring
       comments, formatting, private helpers, and implementation bodies while
       failing closed on build manifests, added/deleted files, oversized files,
       or parse errors. The response emits both `api_changed_paths` and
       `api_unchanged_paths` as explicit JSON arrays so incremental indexers
       skip downstream dependent target invalidation on internal-only edits.
     - `POST`/`PUT /automation-codeintel` accepts full SCIP payloads,
       incremental deltas (`base_index_id=<id|latest>` or
       `base_commit_id=<commit>` plus repeatable `delete_path=<path>`, including
       delete-only updates), or tree-scoped draft overlays (`overlay=true|1`).
       Run-scoped requests authenticate strictly with the short-lived
       `run_token` and enforce account/folder slice containment (auto-resolving
       the most specific covering slice when omitted), exact run-commit or
       patchset `ResultTreeId` binding, `path_prefix`/`workdir`/`delete_path`
       traversal protection, per-document containment inside both the target
       slice and automation folder, same-slice base-index isolation, draft
       CI-approval trust, and account-admin authorization for unlanded
       `--from-changeset` definitions.
   - `codeintel/scip.go` stream-decodes the SCIP protobuf wire
     format directly from raw or gzip streams via `protowire` (`StreamSCIP`),
     normalizing 3- and 4-element ranges to 1-based coordinates, namespacing
     document-local symbols per file, and stripping any document outside the
     slice's `included_paths` (and outside the automation folder for run-scoped
     uploads) on the fly without materializing the full decompressed payload in
     memory.
   - **Canonical Content-Addressed Zstd Binary Format (`ManifestFormatVersion = 3`):**
     `types.go`, `codec.go`, `compiler.go`, `delta.go`, and `store.go` compile
     indexes into a single canonical format: a compact gzipped manifest
     (`manifest.json.gz` under `codeintel/<slice_id>/<index_id>/`) referencing
     immutable, SHA-256 content-addressed Zstd binary shards under
     `codeintel/cas/<slice_id>/`:
     - Per-file document blobs (`doc/<h0:2>/<h2:4>/<hash>.zst`, binary magic
       `GSCID003`) with interned symbol tables and varint/delta-encoded ranges.
     - 256 FNV-1a symbol buckets (`sym/<h0:2>/<h2:4>/<hash>.zst`, binary magic
       `GSCIS003`, `SymbolBucketCount = 256`) storing definitions,
       implementations, references, and hover documentation.
     - **O(changed files) Delta Compaction:** `CompileAndStoreSCIPDelta` reuses
       existing CAS doc keys for untouched files and rewrites only touched
       document blobs and dirty symbol buckets via `PutIfAbsent`, eliminating
       full-index rewrites on incremental commits.
     - **Reference-Safe CAS Pruning:** Retention pruning (serialized per slice
       via `withSliceCodeIntelLock` + optional `LeaseCoordinator`) retains the
       newest 3 indexes per `(slice_id, indexer_name, path_prefix)` and deletes
       only CAS objects unreferenced by any surviving manifest on the slice
       (`CollectReferencedCASKeys` + `DeleteUnreferencedCASKeys`).
   - **Live Draft Changeset Overlays (`codeintel/overlay.go`, `server/service/codeintel/overlay.go`):**
     `POST/PUT /automation-codeintel?overlay=true` compiles edited-file SCIP
     data into an immutable Zstd-compressed `SCIPOverlay` stored under
     `codeintel/overlays/<slice_id>/<root_tree_id>/` (indexed by a per-tree
     directory so multiple language indexers and `path_prefix` subprojects
     coexist), strictly bound to the draft patchset's `ResultTreeId`. Queries on
     that draft changeset merge overlay shards on top of the nearest base commit
     index and serve `precision = "precise"` immediately without mutating the
     base commit's index.
   - **Zero-Cost Post-Commit Fast-Forward & Overlay Promotion (`server/service/codeintel/fastforward.go`):**
     `indexworker.Worker` invokes `CodeIntelFastForwarder.FastForwardCommit`
     (lease-guarded and strictly triggered by outbox commit publication with
     zero polling) whenever a commit lands. If a matching pre-indexed draft
     `SCIPOverlay` exists for the landed commit's `RootTreeId`,
     `promoteOverlayForCommit` promotes it directly into an exact CAS index in
     milliseconds; otherwise, commits with zero touched code files in the
     index's subtree or delete-only changes fast-forward the manifest via
     `FastForwardManifest` without waiting for CI.
   - Decoded manifests, doc blobs, symbol buckets, and overlays are cached in
     byte-budgeted `server/internal/lru` caches with singleflight coalescing;
     commit index metadata rows live in `codeintel_indexes`.
2. **Tier 3 — Ancestor Diff-Mapping & Hybrid Merging (`precision = "precise_mapped"`):**
   - When querying a newer commit or an unlanded draft changeset patchset that
     lacks an exact index or overlay for the queried path, `CodeIntelService`
     (`target.go`) locates the nearest SCIP-indexed ancestor commit covering
     that path via `CommitAncestry`.
   - `codeintel/diffmap.go` aligns ancestor and current file
     lines via prefix/suffix trimming, Patience unique-line anchoring, and
     bounded LCS, projecting unchanged-line occurrences forward onto current
     file coordinates, mapping cursor queries back to ancestor lines, and
     projecting cross-file definition/reference targets onto their current line
     coordinates (`ProjectLocationsAcrossFiles`).
   - `MergeHybridOccurrences` (`codeintel/diffmap.go`) combines
     Tier-3 line-mapped ancestor SCIP occurrences on unchanged lines with
     Tier-1 heuristic occurrences exclusively on newly added or modified lines
     so edited regions stay navigable without duplicating or overriding precise
     symbols on untouched lines.
3. **Tier 1 — Zero-Config Draft-Aware Fallback (`precision = "heuristic"`):**
   - For slices without SCIP indexes or newly edited lines unmapped by Tier 3,
     `codeintel/fallback.go` (shared dispatch/ranking),
     `fallback_go.go`, and `fallback_generic.go` provide immediate
     out-of-the-box navigation.
   - Go files (`fallback_go.go`) are analyzed with `go/parser` and `go/ast` to
     resolve enclosing function locals/parameters first, then `pkgAlias.Ident`
     selectors against file imports and `go.mod` module paths, then
     same-package sibling files, and finally slice symbol rankings.
   - TypeScript/JavaScript, Python, Rust, Kotlin, and Swift files
     (`fallback_generic.go`, `contracts/codesearch/symbols_mobile.go`) resolve
     aliased relative, module, and package imports
     (`import { X as Y } from "./mod"`, `from pkg.mod import X`,
     `use crate::...`, `import com.pkg.X as Y`) before ranking same-directory
     and slice-wide symbols.
   - Cross-file symbol and reference fallback queries leverage `searchshard`
     (`SearchIndex`) with live draft-tree file overlays (`draftFallbackOverlay`
     in `server/service/codeintel/overlay.go`) so newly added or edited draft
     symbols resolve immediately without a full tree scan.

4. **Language-Agnostic Semantic Changeset Impact & Signature Code Maps:**
   - **Multi-Language Declaration Extraction & Delta Classification
     (`codeintel/declaration.go`, `declaration_go.go`, `declaration_generic.go`,
     `declaration_delta.go`, `impact.go`):** Extracts declarations with exact
     identifier ranges (`NameRange`), declaration spans (`DeclRange`), 4-level
     visibility (`public`, `restricted`, `private`, `unknown`), untruncated
     normalized `SignatureHash` and `BodyHash` fingerprints, and optional
     1-line doc summaries across Go (`go/ast`), TypeScript/JavaScript, Python,
     Rust, Java, C#, Kotlin, Swift, C/C++, and Protobuf. Overload-safe grouped
     matching classifies each declaration as `added`, `deleted`,
     `signature_changed`, or `implementation_changed`, and distinguishes explicit
     source read states (`FileStatePresent`, `FileStateAbsent`,
     `FileStateOversized`, `FileStateBinary`, `FileStateUnavailable`) so
     oversized or unreadable files never fabricate additions or deletions.
   - **Semantic Changeset Impact (`CodeIntelService.AnalyzeChangesetImpact`,
     `server/service/codeintel/impact.go`, `impact_target.go`,
     `impact_peers.go`):** Resolves strict changeset/patchset snapshot trees
     under per-request authorization (no cross-user assembled response cache),
     matches changed base declarations unambiguously against same-slice exact or
     verified-ancestor SCIP shards by identifier span (with bounded `searchshard`
     fallback for unindexed files), filters all references and implementations
     through slice path boundaries before counting or directory rollup, reports
     explicit `analysis_state` (`complete`, `partial`, `unavailable`) and
     `limitations`, and optionally (`include_open_conflicts`, authenticated only)
     intersects peer open-draft affected paths in the same authoring slice
     against authorized referencing files to surface advisory disjoint-file
     cross-agent overlaps.
   - **Directory Signature Code Map (`CodeIntelService.GetCodeMap`,
     `server/service/codeintel/codemap.go`):** Derives authorized slice roots
     before tree traversal, walks files with early-terminated `WalkTreeAtTree`
     and strict byte/entry budgets, extracts declaration outlines with optional
     signatures, doc summaries, and `public_only` filtering, and enriches
     matched symbols with exact-commit same-slice SCIP identities without
     triggering full-index catalog reconstruction.

## 4. Query Patterns

### 4.1 Path History & Move-Following History

- Literal path history (`follow_moves = false`) queries `commit_changed_paths` by `(target_ref, path)` or directory prefix with `(committed_at, commit_id)` cursor pagination.
- Move-following history (`follow_moves = true`, default for single-path `gs log`) resolves the path in `current_path_entities` and queries `commit_entity_changes` by `(target_ref, account_id, entity_id)` plus ancestor directory moves. See [13_file_identity_and_move_history.md](13_file_identity_and_move_history.md).

### 4.2 Commit ID Prefix Resolution

Canonical commit IDs are `sha256:<hex>`. Short prefixes (8+ hex chars) are
resolved server-side using `idx_commits_id_prefix` (`id text_pattern_ops`)
scoped to the caller's authorized path/slice prefixes via `commit_changed_paths`
or `commit_entity_changes`, fetching `limit 2` candidates to prove uniqueness
without leaking commits outside the caller's visible scope.

### 4.3 Materialized-Head Fast Path

When a read targets the target ref's current head (`refs/accounts/<account>/main`
or legacy `refs/global/main`) and `ref_materialized_heads`
matches that exact `commit_id`, PostgreSQL can resolve file metadata and
path-base fingerprints directly from `current_path_entities` instead of walking
tree nodes in object storage. If the outbox is lagging (so
`ref_materialized_heads.commit_id != requested_commit_id`), reads fall back
automatically to walking the authoritative tree in `treestore`.

## 5. Rebuild Rules (`RebuildDerivedIndexes`)

`ChangesetStore.RebuildDerivedIndexes(ctx, targetRef)` (`server/postgres/outbox.go`)
reconstructs all outbox-derived tables for a target ref inside a single
transactional repair pass:

1. Acquires the outbox advisory lock (`pg_advisory_xact_lock(724943, 1)`).
2. Locks the `refs` row for `targetRef` (`for update`) and all unprocessed `commit_published` rows in `outbox` targeting `targetRef`.
3. Deletes existing `commit_changed_paths`, `commit_entity_changes`, and `current_path_entities` rows for `targetRef`, then deletes orphaned `fs_entities` rows.
4. Rebuilds `commit_changed_paths` by walking the commit graph recursively from `refs.commit_id` via `commits.parent_ids` and `commits.changed_paths`.
5. Rebuilds `fs_entities`, `current_path_entities`, and `commit_entity_changes` by replaying published `pending_publish` patchsets in commit order (`rebuildEntityHistoryTx`).
6. Marks all pending `commit_published` outbox rows for `targetRef` as processed and updates `ref_materialized_heads` to `currentCommitID`.

## 6. Future Work

The following indexing capabilities from earlier architecture sketches are **not**
implemented yet:

- **Build and test graph indexers**: language-aware dependency graph snapshots in object storage for affected-target check selection and dependency-derived read sets.
- **Explicit API freshness enums**: returning structured `fresh` / `stale_but_usable` / `unavailable` freshness metadata on index-backed RPC responses (today, head fast paths check `ref_materialized_heads` internally and fall back to trees transparently).
- **Additional outbox event kinds & sharded worker checkpoints**: splitting indexing across multiple worker types/shards with `index_worker_checkpoint` tables and separate `SliceDefinitionChanged` / `PatchsetUpdated` outbox events.
- **Path-lock & submit-requirement provenance index tables**: dedicated `path_locks` and `submit_requirement_index` tables (today submit requirements are evaluated directly from the authoritative slice definition and `.gitslice/` config).
