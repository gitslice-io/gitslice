# Gitslice Storage Design

This document specifies the native storage model, content-addressed hashing,
object/cache hierarchy, PostgreSQL schema groups, Go storage interfaces, and
3-stage asynchronous publish pipeline for Gitslice.

Companion documents:
[00_product.md](00_product.md),
[01_gitslice_architecture_design.md](01_gitslice_architecture_design.md),
[03_core_api.md](03_core_api.md),
[06_indexing.md](06_indexing.md),
[07_conflict_resolution.md](07_conflict_resolution.md),
[13_file_identity_and_move_history.md](13_file_identity_and_move_history.md).

---

## 1. Storage Architecture Overview

Gitslice separates transactional metadata from immutable content-addressed
payloads:

```text
Ref -> Commit -> RootTree -> TreeEntries -> Blobs
```

Everything except mutable `refs` (and operational/workflow rows) is immutable.

- **Versioned File System layer (`vfs/`, `server/postgres/vfs_store.go`)**:
  `gitslice.io/gitslice/vfs` defines the database-agnostic transactional
  `MetaStore`/`MetaTx` contract (with optional `HistoryIndex` and
  `BatchObjectStore` extensions) plus `FS`, immutable `Snapshot`
  (`At`/`AtTree`/`IOFS`, bounded tree/subtree/walk reads, `DiffTo` via
  `treestore.DiffPairs`), path-scoped `View`, atomic `Commit`, and `MergeFile`.
  `server/postgres.RepositoryStore` implements `vfs.MetaStore` over `*sql.Tx`
  (`FOR NO KEY UPDATE` ref locking + commit/ref writes + caller
  `BeforeCommitTx`/`OnCommitTx` hooks for `path_heads`, `commit_changed_paths`,
  entity updates, and `outbox` rows in the same SQL transaction), routing tree
  reads (`tree_reads.go`, `repository_store.go`) and direct atomic
  directory/file commits (`repository_dirs.go`) through `vfs.FS`.
- **Metadata & operational indexes**: **PostgreSQL 16** (production) or
  **MySQL 8 / TiDB** (self-hosted dual-dialect support via `server/internal/sqldb/`)
  implemented in `server/postgres/` with mirrored migrations in
  `server/postgres/migrations/` and `server/postgres/migrations_mysql/`
  (`0001_baseline.sql` plus `0080+` incremental migrations; see
  `server/postgres/AGENTS.md`). The database stores `refs`, `commits`
  (including `root_tree_id`), `blobs` metadata, slices, changesets, patchsets,
  path heads, `pending_publish`, `outbox`, derived indexes, and all
  control-plane state. It never stores a full per-commit file listing.
- **Object storage**: **Cloudflare R2** (`server/internal/objectstore/r2`, or
  S3-compatible stores for self-hosting) stores immutable blob bytes, canonical
  JSON/binary tree nodes, packed object bundles (`core/objectstore/packed`), and
  stateless code-search shards (`server/internal/searchshard`). Production
  enforces `GITSLICE_REQUIRE_R2=1` so `gitslice-server` refuses to start with
  the local filesystem object store (`core/objectstore/filesystem`), which is
  used only in local development and tests.
- **In-process & edge caches**:
  - **Object cache** (`core/objectstore/cache`): wraps the packed-aware
    `ObjectStore` with a 256 MiB default budget (`GITSLICE_OBJECT_CACHE_BYTES`,
    default `256<<20`) and a 4 MiB maximum single-entry cap (`4<<20`). Bulk
    background indexers use the uncached packed store (`BulkObjects`) so full
    scans cannot evict hot request traffic.
  - **Decoded tree-node cache** (`core/treestore`): an LRU cache
    (`nodeCacheEntries = 200_000` total entries across cached nodes) of
    immutable decoded `treestore.Node` structs keyed by `tree_id`. Because tree
    nodes are content-addressed, cached nodes never go stale; writers copy on
    mutation.
  - **Immutable edge object cache (`//gitslice/workers/edge-cache/`, `objects.gitslice.io`)**:
    serves signed content-addressed reads directly from R2 at Cloudflare's edge
    for fast workspace hydration and lazy mounts.

---

## 2. Content-Addressed Object Identity (`core/objectid`)

All native object ids use SHA-256 formatted as `sha256:<64-hex>` with explicit
domain separation (`<domain>\x00<payload>`) in `core/objectid/objectid.go`:

### 2.1 Blobs

- **`RawContentHash(data)`**: `sha256(raw_bytes)` — used as `content_hash` for
  deduplication, patchset predicates, and client upload checks.
- **`BlobID(data)`**: `sha256("gitslice.blob.v1\x00" || raw_bytes)` — native
  domain-separated blob identifier. `NewBlobHasher()` computes both hashes and
  byte length in a single streaming pass.
- Git blob SHA-1 ids are stored separately (`blobs.git_blob_id`) solely for Git
  projection speed and are never native ids.

### 2.2 Trees (`gitslice.tree.v1` and `gitslice.tree.v2`)

Tree nodes are stored in object storage under:

```text
trees/sha256/{hash[0:2]}/{hash[2:4]}/{hash}.json
```

(see `treestore.Key(treeID)` in `core/treestore/treestore.go`). Readers
auto-detect encoding from the first bytes of the payload:

- `'{'` → legacy **`gitslice.tree.v1`** JSON
- `"GST2"` (4-byte magic) → binary **`gitslice.tree.v2`**

#### Legacy Flat JSON (`gitslice.tree.v1`)

Each v1 node has `version: "gitslice.tree.v1"` and an ordered `entries` slice
sorted lexicographically by child `name`. `objectid.TreeID(entries)` hashes:

```text
sha256("gitslice.tree.v1\x00" || json({"entries": entries}))
```

Each `objectid.TreeEntry` / `treestore.Entry` carries:

```json
{
  "name": "handler.go",
  "kind": "file",
  "mode": 420,
  "tree_id": "",
  "blob_id": "sha256:...",
  "symlink_target": "",
  "size": 1234,
  "content_hash": "sha256:..."
}
```

- `EmptyTreeID()` / `treestore.EmptyRootID()` is `TreeID([]TreeEntry{})`.

#### Chunked Binary Prolly-Tree Nodes (`gitslice.tree.v2`)

Wide directories (thousands to hundreds of thousands of entries in a single
directory) overflow `cache.Store`'s 4 MiB per-entry cap and turn single-file
edits into $O(N)$ multi-megabyte JSON rewrites. `gitslice.tree.v2`
(`core/treestore/tree_v2.go`, `tree_prolly.go`) replaces monolithic wide
directories with history-independent, balanced binary Prolly-trees while
remaining 100% backward-compatible with existing `gitslice.tree.v1` nodes:

- **Domain-separated hashing**:
  `sha256("gitslice.tree.v2\x00" || canonical_binary_payload)` formatted as
  `sha256:<64-lowercase-hex>`.
- **Node kinds** (byte 4 immediately after `"GST2"`):
  - **`nodeKindLeaf (1)`**: `uvarint(count)` followed by sorted entries. Each
    entry encodes length-prefixed UTF-8 `name`, 1-byte `kind`, `uvarint(mode)`,
    `varint(size)`, 1-byte `flags`, and **raw 32-byte binary SHA-256 digests**
    for canonical `sha256:<64-hex>` IDs (falling back to length-prefixed UTF-8
    for non-canonical test IDs). When `blob_id == content_hash`, a dedup flag
    bit omits the second 32-byte digest. Typical 500-entry chunks serialize to
    ~25–60 KiB before zstd compression.
  - **`nodeKindInternal (2)`**: `uint8(height >= 1)`, `uvarint(totalEntries)`,
    `uvarint(chunkCount)`, followed by sorted non-overlapping chunk pointers
    `{MinName, MaxName, ChunkTreeID [32B], EntryCount}`. When a directory has
    more than `MaxChunkEntries` leaf chunks, internal levels recursively chunk
    with a level-domain-separated FNV-1a + SplitMix64 rolling boundary
    predicate (`[MinChunkEntries, TargetChunkEntries, MaxChunkEntries]`,
    default `[256, 512, 1024]`).
- **History independence & automatic activation**:
  - Configurable via `GITSLICE_TREE_FORMAT=auto|v1|v2` (default `auto`) and
    `GITSLICE_TREE_MAX_FLAT_ENTRIES` (default `1024`).
  - In `auto` mode, directories with `<= MaxFlatLeafEntries` continue writing
    `gitslice.tree.v1` JSON (preserving existing small-node hashes and zero
    disruption for production trees), while any directory exceeding
    `MaxFlatLeafEntries` automatically writes chunked `gitslice.tree.v2`
    Prolly-tree nodes. Mass deletion back to `<= MaxFlatLeafEntries` cleanly
    collapses back to a flat node with the exact same `TreeID`.
  - In `v2` mode, all non-empty directories write `gitslice.tree.v2` (flat leaf
    `<= MaxFlatLeafEntries`, chunked internal `> MaxFlatLeafEntries`).
  - Because chunk boundaries depend solely on canonical sorted entry names and
    level-separated rolling hashes (with incremental resynchronization and
    height normalization), inserting or deleting entries in any order produces
    the bit-for-bit identical `TreeID`.
- **Chunk-native operations**:
  - `GetEntry` / `GetFile`: binary search over `[MinName, MaxName]` in $O(\log_B N)$.
  - `ApplyEdits` / `ApplyEditChain`: mutates only affected chunks ($O(\log_B N)$
    chunk rewrites) and traces `ChunkTreeID` references in
    `bufferingObjectStore.pruneToRoots` so reachable chunks are never pruned.
  - `DiffTree`: two-cursor Prolly-tree diff skips identical `ChunkTreeID`s in
    $O(\text{changed chunks})$ with zero reads of unchanged chunks.
  - `WalkTree`: seeks past `afterPath` directly into the matching chunk in
    $O(\log_B N)$ with $O(\text{depth} + \text{height})$ RAM.
  - `ReadSubtree`: streams chunks lazily and halts immediately when `MaxEntries`
    is reached. `ReadNode` flattens chunked directories for legacy callers.
  - `nodeCache` accounts internal nodes by `len(chunks)+1` so individual chunks
    of massive directories remain hot in cache.
- **Entity identity**: neither v1 nor v2 embeds `entity_id` in tree entries;
  move and rename identity remains tracked in PostgreSQL (`fs_entities`,
  `current_path_entities`, `commit_entity_changes`).

### 2.2.1 Packed Object Store (`core/objectstore/packed`, `server/postgres/packed_objects.go`)

`packed.Store` wraps the backing R2/S3/filesystem object store to bundle small
immutable blobs and tree nodes into zstd-compressed pack objects indexed in
`packed_objects`:

- **64-way lock-striped location cache**: `locCache` (`core/objectstore/packed/loc_cache.go`)
  shards entries across 64 cache-line-padded LRU stripes (default
  `524,288` entries, configurable via `GITSLICE_PACKED_LOC_CACHE_SIZE`).
- **Singleflight cold-miss deduplication**: concurrent cold misses on the same
  `object_key` coalesce via `singleflight.Group` (with cancel isolation via
  `context.WithoutCancel`) so N concurrent readers issue 1 SQL lookup instead
  of N.
- **Batched read-replica prefetching (`BatchIndex` / `PrefetchLocations`)**:
  `PackedObjectStore.LookupBatch` resolves up to 1,000 keys per chunk in a
  single `WHERE object_key IN (...)` query against the read replica (`readDB`),
  falling back to primary only for missing keys. `cache.Store`,
  `latency.Store`, and `bufferingObjectStore` forward `PrefetchLocations` after
  filtering keys already warm in memory, and parallel readers (`ReadFiles`,
  `ReadSubtree`, `ListTree`, `DiffTree`) prefetch cold keys in one batch
  before spawning concurrent `Get`s.
- **Bounded-memory sub-pack writes**: `PutPack` splits batches exceeding
  `DefaultMaxPackBytes` (32 MiB of raw input) into sequential `.partNNNN.pack`
  sub-packs before compression so bulk writes never buffer unbounded packs in
  heap memory.

### 2.3 Commits (`gitslice.commit.v1`)

`objectid.CommitID(obj)` normalizes `ParentIDs` and `ChangedPaths` to non-nil
slices, converts `CreatedAt` to UTC, marshals `objectid.CommitObject` to JSON,
and hashes:

```text
sha256("gitslice.commit.v1\x00" || json({
  "parent_ids":    [...],
  "root_tree_id":  "sha256:...",
  "author":        "<subject_id>",
  "message":       "<commit_message>",
  "created_at":    "<RFC3339Nano UTC>",
  "changed_paths": [...]
}))
```

Human-facing tools may abbreviate commit ids (minimum 8 hex chars, default 12
in CLI) via `RepositoryService.ResolveCommit`, which resolves prefixes within
the caller's visible commit set before reading objects.

---

## 3. Canonical Path Rules (`core/paths/paths.go`)

User-facing depot paths use `//{account}/{segment}...` (and `//{account}` for
the account root), with single-slash `/{account}/...` accepted as a
backwards-compatible input alias. Internally, Merkle trees, database rows,
indexes, and RPC wire payloads store normalized single-slash account-rooted
POSIX paths (`/{account}/{segment}...`):

- **`Canonical(p)`**: accepts either `//{account}/...` or `/{account}/...`,
  normalizes `\` to `/`, collapses a leading `//` depot prefix to `/`, prepends
  `/` if missing, runs `path.Clean`, rejects empty strings, `.` / `..` segments,
  and root escapes, and requires **at least 2 segments** (`/{account}/{segment}...`).
- **`CanonicalPrefix(p)`**: applies the same normalization and safety checks
  but permits a **single segment** (`/{account}`), used for personal home
  slices (`nic/home` → `//nic`, stored internally as `/nic`) and prefix-scoped
  queries.
- **`Contains(prefix, p)`**: strict path-boundary prefix check on normalized
  internal paths (`p == prefix` or `strings.HasPrefix(p, prefix+"/")`),
  preventing `/acme/pay` from matching `/acme/payment`.
- **`AncestorPrefixes(p)`**: expands `/a/b/c` into `["/a", "/a/b", "/a/b/c"]`
  for covering-slice and `.gitslice/` config lookups.
- **`FromWorkspacePath(includedPrefix, workspacePath)`**: maps a local
  workspace-relative path back to its normalized internal path.

---

## 4. Ref Model

A ref (`refs` table) is a mutable named pointer `(name, commit_id, version,
updated_at, updated_by)` advanced only by conditional compare-and-swap (CAS) on
`commit_id`:

- **Legacy global ref**: `refs/global/main` (used only by pre-migration legacy
  accounts).
- **Per-account main refs**: `refs/accounts/<account>/main` (controlled by
  `GITSLICE_PER_ACCOUNT_REFS=1` for newly created accounts and
  `RepositoryStore.EnsureAccountRef` for lazy zero-downtime forking of existing
  accounts).
  - Each account ref's commit `root_tree_id` is a 1-entry root tree `/`
    containing only `<account> -> <account_subtree_id>` (or an empty root tree
    when new). Because internal `/<account>/...` paths (presented to users as
    `//<account>/...`) are preserved unchanged, slices, workspaces, CLI clients,
    MCP tools, Git projection, and derived/search indexes require zero
    path-format changes.
  - `accounts.default_target_ref` records each account's active main ref
    (`refs/accounts/<account>/main` populated explicitly on all account-creation
    paths; `refs/global/main` only on pre-migration legacy accounts). Every
    slice belongs to a single account (multi-account slices are not supported)
    and transparently resolves an empty `target_ref` or legacy
    `"refs/global/main"` to its owning account's `default_target_ref`.
    `seedBootstrap()` guards retired per-account databases so `refs/global/main`
    is never resurrected on restart.
  - **Global ref write freeze (`storage.ErrGlobalRefFrozen`, `GITSLICE_FREEZE_GLOBAL_REF`):**
    Opt-in server/store guard (default `false`; startup rejects
    `FreezeGlobalRef=true` when `PerAccountRefs=false`) that permanently blocks
    writes to `refs/global/main` across VFS CAS, async publisher, direct repo
    edits, changesets, stacks, Git imports, account-root provisioning, land
    queue recovery, and rollback interlocks, surfacing `ErrGlobalRefFrozen`
    (mapped to gRPC `FailedPrecondition`, distinct from `ErrConflict`) alongside
    Prometheus metrics and structured warn logs.
  - `RepositoryService.GetRef` authorizes reads of
    `refs/accounts/<account>/main` against account membership or readable/public
    slice access so private tenants cannot observe each other's ref heads.
  - Cross-account `CopyPath` copies files and directories across distinct
    `target_ref`s by reusing content-addressed blobs without re-uploading bytes.
  - **Per-account ref migration & rollback (`server/postgres/account_ref_migration.go`,
    `server/postgres/account_ref_guard.go`, `server/storage/account_ref_migration.go`):**
    legacy accounts migrate from `refs/global/main` to `refs/accounts/<account>/main`
    via `MigrateAccountRef` / `RollbackAccountRef` (invoked through
    `gitslice-server -migrate-account-refs` / `-rollback-account-ref`).
    Transactional account-ref guards enforce canonical lock ordering (`accounts`
    -> `refs` -> `stacks` -> `changesets` -> `path_heads`), record durable
    migration state in `account_ref_migrations`, immutable pre-fork entity
    baselines in `account_ref_entity_baselines`, post-fork allocations in
    `entity_allocations`, and append-only mutation watermarks in
    `account_ref_mutations` (so rollback refuses if any post-cutover mutation
    occurred and `RebuildDerivedIndexes` preserves entity IDs and copy lineage
    strictly). Staging rehearsals against restored DB snapshots use
    `server/internal/objectstore/overlay` (`-staging-object-overlay`) so all
    writes stay in a local copy-on-write directory with zero writes to production
    R2, verified via `VerifyAccountRef` and `-verify-rebuild`.
- **Changeset refs (Git gateway)**:
  `refs/changes/{account}/{slice}/{changeset_number}/{patchset_number}` (and
  `refs/changes/new` as a Git push alias).
- **Projected Git refs**: a slice's resolved native ref (`refs/global/main` or
  `refs/accounts/<account>/main`) projects to `refs/heads/main` per slice.

---

## 5. 3-Stage Asynchronous Publish Pipeline (`server/postgres/changeset_publish.go`)

Submit admission and commit publication are decoupled so concurrent submits on
disjoint paths do not serialize on R2 tree writes, and per-account refs
eliminate cross-tenant contention across `refs`, `path_heads`,
`pending_publish`, and `outbox`:

1. **Admission (`SubmitChangeset`)**: validates requirements, approvals, and
   checks; performs durable **ref-scoped path-head CAS** on
   `path_heads(target_ref, path)` (comparing each changed path's base
   fingerprint on `cs.TargetRef` and advancing it to the accepted post-patch
   fingerprint); sets `changesets.status = 'pending_publish'`; and appends a
   `pending_publish` row in one PostgreSQL transaction.
2. **Stage 1 — Parallel Per-Ref Claim (`ListPendingPublishRefs` +
   `PublishPendingForRef`)**: `publisherRunner` discovers active pending
   `target_ref`s and drains up to 16 refs in parallel, acquiring an independent
   `DrainLease("publisher:" + targetRef)` per ref (strictly Idle-When-Unused;
   leases are released immediately when a ref drains empty). For each ref, after
   `reapStalePendingPublishClaimsForRef` resets `publishing` rows older than
   `pendingPublishClaimTimeout` (60s), a short transaction claims up to `limit`
   rows (`WHERE target_ref = $1 AND status = 'pending'`, ordered by `sequence`,
   `FOR UPDATE SKIP LOCKED`), reads `(refs.commit_id, commits.root_tree_id)`,
   marks them `status = 'publishing'`, and commits. **No DB locks are held
   during tree building.**
3. **Stage 2 — Build (`buildPendingPublishBatch`)**: outside any DB
   transaction, loads each claimed changeset and patchset, converts file edits
   to `[]treestore.FileEdit`, and calls **`treestore.ApplyEditChain(ctx,
   claim.RootTreeID, editSets)`**. `ApplyEditChain` applies every patchset in
   sequence against a single in-memory `bufferingObjectStore` (so intermediate
   tree nodes are served from memory), prunes unreachable intermediate nodes,
   performs **one batched flush to R2**, and populates `treestore.nodeCache`.
   It then computes deterministic `CommitID`s, ref-scoped `path_heads`
   mutations, outbox payloads (`commit_published`), and event records. If any
   step fails, `releasePendingPublishClaims` returns claimed rows to `pending`.
4. **Stage 3 — Finalize (`finalizePendingPublishBatch`)**: opens a short
   transaction that locks the target ref with **`SELECT commit_id FROM refs
   WHERE name = $1 FOR NO KEY UPDATE`** (not `FOR UPDATE`, preventing deadlocks
   with `FOR KEY SHARE` FK locks taken by concurrent `pending_publish`
   inserts), verifies `lockedCommitID == claim.OriginalCommitID` (resetting
   claims on CAS mismatch), locks the changesets, inserts `commits`, applies
   `path_heads` mutations scoped to `claim.TargetRef`, marks `pending_publish`
   rows published and changesets `submitted`, refreshes
   stack statuses, inserts `outbox` and event rows, and updates `refs` with CAS
   (`WHERE name = $3 AND commit_id = $4`).
5. **Per-Ref Outbox & Derived Indexing (`server/postgres/outbox.go`,
   `server/internal/indexworker`)**: `indexworker.Worker` discovers unprocessed
   refs via `ListUnprocessedOutboxRefs` and drains up to 16 refs in parallel
   under per-ref leases (`DrainLease("outbox:" + targetRef)`) and per-ref
   transaction locks (`__tx_lock:outbox:<targetRef>`), filtering
   `WHERE target_ref = $1` so one account's derived-index backlog never stalls
   another account.

---

## 6. SQL Schema Overview (PostgreSQL + MySQL/TiDB)

The schema is managed by mirrored sequential SQL migrations in
`server/postgres/migrations/` (PostgreSQL) and
`server/postgres/migrations_mysql/` (MySQL 8 / TiDB): legacy migrations
`0001`–`0079` are squashed into `0001_baseline.sql`, and all subsequent changes
land as paired `0080+` migration files (enforced offline by
`TestPostgresAndMySQLMigrationsParity`; see `server/postgres/AGENTS.md`).

### 6.1 Identity, Accounts, Groups & Auth
- `accounts`, `subjects`, `subject_emails`, `account_memberships`,
  `account_invitations`, `sessions`, `cli_login_sessions`, `user_github_identities`
- `agent_registrations`, `agent_invites`, `api_keys` (scoped & path-restricted API keys)
- `account_groups`, `account_group_members`, `slice_group_members`

### 6.2 Core Graph, Blobs & Derived Indexes
- `refs`, `commits`, `blobs`, `blob_slices` (slice-scoped blob visibility),
  `packed_objects`, `ref_materialized_heads`
- `commit_changed_paths` (path-prefix history index)
- `fs_entities` (including `parent_account_id`, `parent_entity_id`, and
  `parent_cutoff_at` for copy and two-phase slice-extraction lineage),
  `current_path_entities`, `commit_entity_changes` (stable entity move & copy
  history)
- `outbox` (transactional outbox drained by `indexworker.Worker`)
- `blame_snapshots` (cached per-file blame metadata with gzipped snapshot
  payloads offloaded to `ObjectStore` via `object_key`)
- `codeintel_indexes` (metadata for uploaded SCIP code-intelligence shard
  indexes stored in `ObjectStore`)
- `git_imports`, `git_import_commits` (resumable Git repository imports)

### 6.3 Slices, Lifecycle, Releases & Git Mirrors
- `slices`, `slice_included_paths`, `slice_definition_versions`,
  `slice_members`, `slice_tags`, `slice_aliases`
- `releases`, `release_assets` (native slice releases and downloadable assets)
- `issues`, `issue_comments`, `issue_changeset_links` (slice issue tracker with
  `Fixes #N` auto-close links; `IssueStore.CreateIssue` acquires a
  dialect-portable non-key row lock on `slices` — `FOR NO KEY UPDATE` on
  PostgreSQL, `FOR UPDATE` on MySQL/TiDB — to serialize cross-replica issue
  numbering safely)
- `slice_ci_daemons`, `account_ci_daemons`
- `slice_git_mirrors`, `git_mirror_changeset_refs`

### 6.4 Changesets, Stacks, Reviews, Path Heads & Collaboration
- `changesets` (including `submit_blocked_code`), `patchsets` (large edit and
  conflict JSONB payloads offloaded to `ObjectStore` via `payload_object_key`),
  `patchset_conversations` (scoped coding-agent conversation metadata backed by
  gzipped protobuf turns in `ObjectStore`), `path_heads`, `pending_publish`
- `approvals`, `check_results`
- `changeset_review_threads`, `changeset_review_comments`, `changeset_reviews`
  (inline review threads and structured review verdicts)
- `changeset_stacks`, `changeset_stack_entries`
- `changeset_collaborators`

### 6.5 Runners, Checks, Secrets, Workflows v2 & Feedback
- `runners`, `account_runner_pools`, `slice_runner_pools`, `runner_slice_exposures`
- `validation_subjects`, `check_requirement_sets`, `check_requirements`,
  `check_verdicts`, `check_evidence`, `patchset_secret_allowances`,
  `patchset_ci_allowances`
- `secrets`, `secret_slices`, `secret_paths`
- `workflow_revisions`, `workflow_definitions`, `workflow_definition_triggers`,
  `workflow_definition_checks`, `workflow_definition_problems`,
  `workflow_schedules`, `workflow_inbound_webhooks`, `workflow_slice_grants`,
  `workflow_events`, `workflow_event_dedupes`, `scheduler_watermarks`,
  `scheduler_alarm_claims`, `workflow_invocations`, `workflow_runs`,
  `workflow_execution_leases`, `concurrency_reservations`,
  `workflow_run_outputs`, `workflow_run_logs`, `workflow_run_artifacts`,
  `staged_codeintel_uploads`, `workflow_caches` (with large completed logs and
  artifacts offloaded to `ObjectStore`, and local SSD read caching for
  immutable prefixes via `GITSLICE_OBJECT_DISK_CACHE_DIR` /
  `GITSLICE_OBJECT_DISK_CACHE_BYTES=4GiB`)
- `notifications`
- `feedback`

---

## 7. Go Storage Interfaces (`server/storage/`)

Runtime services depend on narrow Go interfaces in `server/storage/` rather
than concrete SQL structs. `server/postgres` provides the production
implementation and `server/storage/memory` provides a parity-tested in-memory
implementation for fast service tests:

- **Core interfaces (`server/storage/interfaces.go`)**:
  - `AuthStore` (embeds `RoleLookupStore`, `APIKeyStore`, `AccountGroupStore`):
    CLI login, external identities, emails, usernames, agent signup/claim,
    delegated agents, orgs/members/invitations, profiles/avatars, API keys, and
    groups.
  - `BlobStore`: blob upsert/lookup, slice associations, content-hash path
    lookups, and Git blob SHA-1 mappings.
  - `ChangesetStore` (embeds `StackStore`): changeset CRUD,
    patchsets, approvals, check results, submit admission, `PublishPending`,
    collaborators, handoff, and stacks.
  - `DerivedIndexStore`: `ProcessOutbox`, `OutboxDepth`, `WaitForOutboxDrain`,
    and `RebuildDerivedIndexes`.
  - `RepositoryStore`: refs, commit/tree reads (`GetEntryAtTree`,
    `ListDirectoryAtTree`, `ListTreeAtTree`, `DiffTreeAtTree`), paged path and
    entity history, commit prefix resolution, and Git import tracking.
  - `SliceStore` (embeds `SliceSecretStore`, `SliceMemberStore`,
    `SliceTagStore`): slice definitions/versions, visibility listings, CI
    daemon pools, rename/archive/retire, `merge_on_submit`, and covering-slice
    lookups.
  - `CheckStore`: check run lifecycle, streaming logs, lease-based claiming and
    reassignment (`ClaimCheckRuns`, `RenewCheckRunClaims`,
    `TakeLapsedCheckRuns`), and `patchset_secret_allowances`.
  - `AgentStore`: BYO daemon registration/standby/exposure and conversation
    event streams.
- **Additional store interfaces**:
  - `AutomationStore` (`server/storage/automations.go`): automation run and
    log persistence, run state/output, and pipeline/callback coordination.
  - `BlameStore` (`server/storage/blame.go`): blame snapshot read/write.
  - `EventStore` (`server/storage/events.go`): durable domain event queue for
    automations and Git mirrors.
  - `GitMirrorStore` (`server/storage/git_mirrors.go`): outbound Git mirror
    config and push queue.
  - `IssueStore` (`server/storage/issues.go`): slice-scoped issues, comments,
    and changeset links (also backs `gs feedback` on `gitslice/gitslice`).

---

## 8. Blob Upload And Transaction Semantics

Metadata and object storage never participate in a distributed two-phase commit:

1. Client uploads blob bytes (`UploadBlob`, `UploadBlobs`, or
   `UploadBlobStream`).
2. Server hashes bytes in a single pass (`NewBlobHasher`), writes the immutable
   object to R2, and upserts the verified `blobs` row and `blob_slices`
   association in PostgreSQL.
3. Patchset creation rejects any edit referencing a missing or unverified blob.
4. Orphaned unreferenced blobs can be swept asynchronously once past their
   retention window; R2 listing is never authoritative over PostgreSQL
   reachability.

---

## 8.1 Immutable Edge Read Data Plane & Batched Subtree Reads

Content-addressed blobs and tree nodes (`sha256:<64-lowercase-hex>`) support
two high-throughput read paths alongside standard gRPC `ReadFiles`/`ListDirectory`:

1. **HTTP Edge Read Data Plane** (`server/service/edge_tokens.go`, `server/edge_read.go`,
   `//gitslice/workers/edge-cache/`, `contracts/edgeclient/`):
   - Clients exchange normal bearer credentials at `POST /v1/objects/token` for
     an HMAC-SHA256 slice-scoped capability token (`gse1.<payload>.<sig>`, TTL
     30s–15m, optional `allowed_objects` allowlist).
   - Single-object (`GET/HEAD /v1/objects/{blobs,trees}/{id}`) and batched
     (`POST /v1/objects/{blobs,trees}:batch`, capped at 256 items / 32 MiB,
     compact `GSB1` length-framed binary or JSON) endpoints enforce strict
     slice isolation before hitting `ObjectStore`, emit `Cache-Control: public,
     max-age=31536000, immutable`, `ETag`/`304`, pooled `zstd`/`gzip`, and
     optional `?redirect=1` presigned `307` (`Cache-Control: private, no-store`).
   - `edge-cache` (Cloudflare Worker) verifies tokens via WebCrypto with
     slice-scoped cache keys `(slice_id, kind, object_id)` and optional direct
     R2 hits for origin-verified `objs` allowlists.
2. **Batched Subtree Prefetching** (`core/treestore/subtree.go`,
   `server/service/repository_trees.go`, `cli/mountd/treeloader.go`):
   - `treestore.Store.ReadSubtree` performs level-by-level BFS bounded by
     `MaxDepth` (max 8), `MaxNodes` (max 1024), and `MaxEntries` (max 50000),
     skipping `exclude_tree_ids` without fetching their objects.
   - `RepositoryService.ReadTrees` enforces slice and scoped-API-key path
     visibility and recomputes projection-local ancestor `tree_id`s so hidden
     sibling changes never leak through visible parent hashes.
   - `mountd.RPCTreeLoader` prefetches subtrees via `ReadTrees` through a
     read-only gRPC client interceptor (`cli/mountd/readonly_client.go`),
     caches directories in a bounded LRU, and falls back to `ListDirectory` on
     `Unimplemented` or truncated root snapshots.

---

## 9. Storage Invariants And Future Work

Invariants:
- Blobs, trees, and commits are immutable and content-addressed (`sha256:<hex>`).
- PostgreSQL `refs.commit_id` moves only via conditional CAS.
- Every referenced blob is verified before any patchset or commit references it.
- Derived index tables (`commit_changed_paths`, entity move tables,
  `blame_snapshots`) can be rebuilt from commits, trees, and blobs.

Unimplemented future extensions:
- **Embedded `entity_id` in tree entries**: optionally embedding stable move
  identity directly in future tree versions instead of tracking it exclusively
  in PostgreSQL.
- **Multi-region replication**: active-passive or active-active regional
  metadata/object replication.
