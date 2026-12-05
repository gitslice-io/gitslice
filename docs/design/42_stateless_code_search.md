# 42. Stateless 100 GB Code Search (Range-Read Shards + Commit Delta Overlay)

Status: implemented & deployed (2026-12-05).

Related docs:
- [06. Indexing & Search Architecture](06_indexing.md)
- [28. Benchmarks](28_benchmarks.md)

## Goal

Scale Gitslice code search (`SearchCode`, `FindSymbols`, `FindReferences`) to **100 GB+ monorepos** (2M–4M source files across hundreds of slices) while preserving Gitslice's core operational invariants:

1. **Zero stateful search servers.** No dedicated Zoekt/OpenSearch/Meilisearch cluster, no persistent local index volumes, and no shard ownership/rebalancing protocol. Any stateless `gitslice-server` instance (Cloud Run, single VM, or horizontal replicas) can serve queries cold directly from `core/objectstore.Store`.
2. **Strict scale-to-zero / idle-when-unused behavior.** No background polling loops hitting PostgreSQL or ObjectStore when no commits or queries are arriving (activity-gated via `internal/activity`).
3. **100% commit-exact results.** Every query against a slice/commit reflects the exact tree at that commit—including newly committed files that have not yet been folded into an immutable base shard.
4. **Slice-scoped authorization and prefix isolation.** A query for a slice only reads shards overlapping that slice's mounted path prefixes and never returns matches outside authorized slice boundaries.
5. **Bounded stateless RAM and predictable tail latency.** A 1 GiB–4 GiB stateless API server serves rare literal/symbol/reference queries over a 100 GB codebase in **2–3 ObjectStore round trips** (~30–120 ms at 10 ms RTT) and reads kilobytes—never full shards—per query.

### Non-Goals

- Semantic / embedding-based vector search (orthogonal; can share the same shard build pipeline later).
- Full cross-repository type checking or compiler-grade LSP resolution (covered by language-specific tooling; Gitslice provides fast syntactic/AST declarations, imports, and references).
- Unindexed full-repo grep over 100 GB for 1–2 character queries without path filters (explicitly rejected or bounded with clear guardrails).

---

## Empirical Baseline & Why Directory Manifests Hit a Wall at 100 GB

Before designing a new shard format, we audited Gitslice's existing `internal/derived` symbol/reference manifests (`gitslice.symbols.v1`) and `internal/codesearch` analyzers against Gitslice's own repository (**17.0 MB**, 2,036 source files, 161 directories):

| Metric (17.0 MB Gitslice repo) | Measured Value | Scaling Implication at 100 GB (~6,000×) |
| --- | --- | --- |
| Files hitting per-symbol ref cap (`MaxRefsPerSymbol = 16`) | **76.1%** (1,550 / 2,036) | Previously poisoned `RefsTruncated`, forcing raw-blob re-reads on unrelated symbols |
| Files hitting per-file ref cap (`MaxRefsPerFile = 1024`) | **28.2%** (574 / 2,036) | Common generated/large files still need exact per-symbol truncation tracking |
| Unique tokens in `/service` dir (4,096-bit Bloom filter) | **8,357** tokens (99.34% FP) | Fixed 512 B Bloom filters saturate completely in large subtrees |
| Unique tokens at root `/` (4,096-bit Bloom filter) | **42,616** tokens (100.00% FP) | Bloom pruning becomes a no-op above ~800 tokens per subtree |
| Analyzer throughput (`BenchmarkAnalyzeGoFile` / `TS`) | **7.8 – 10.4 MB/s** per core | Cold full-AST index of 100 GB = ~3 core-hours (parallelizable to minutes in batch) |

Phase 0 fixes (in `internal/codesearch`, `internal/derived`, and `server`) immediately resolve the acute small/medium-repo bugs:
- Distinguishing `RefsCappedAtFileLimit` + `TruncatedSymbols` from per-symbol caps so unrelated queries never fall back to raw blob scans.
- Eliminating defensive deep-clones on internal read-only query traversal (`deriveOrGetTreeReadOnly`).
- Adding bounded parallel child prefetching (`16`), per-blob symbol memoization (`16,384` entries), leaf-only derivation concurrency limiting (`64`), bounded reference result accumulation, and `indexworker` registration of `derived.SymbolsName`.

However, **per-directory JSON manifests cannot scale to 100 GB** for four structural reasons:

1. **Manifest fan-out:** A 100 GB repo contains ~100K–300K directories. Walking Merkle directory manifests requires O(directories) object fetches and JSON deserializations per query when Bloom filters saturate.
2. **No trigram index:** Full-text literal and regex `SearchCode` cannot use directory symbol manifests at all and would otherwise scan raw blobs.
3. **Inline snippets bloat index storage:** Storing `Snippet` strings per declaration/reference inflates derived artifacts to ~40–80% of raw source size and forces every query to deserialize text for non-matching entries.
4. **Fixed-width Bloom saturation:** Any static bitset per directory degrades to 100% false-positive rate as subtrees grow.

---

## Architecture Overview: Two-Object Range-Read Shards

`core/objectstore.Store` already provides the exact primitive required for stateless search at 100 GB:

```go
Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
```

- Both `core/objectstore/filesystem` (`io.SeekStart`) and `internal/objectstore/r2` (`Range: bytes=start-end`) support `offset >= 0, length > 0`.
- `core/objectstore/cache` automatically caches **full reads** (`offset == 0, length == 0`) while bypassing the cache for **byte-range reads** (`offset > 0 || length > 0`) so range slices never evict hot metadata.

Because negative suffix range reads are not supported by `objectstore.Store`, each immutable search shard is stored as **two content-addressed objects** rather than a single footer-addressed file:

```text
search/manifests/<manifest_hash>.json        (~20–100 KB, full-read cached)
  └── lists 200–400 immutable shards sorted by [MinPath, MaxPath]

Per shard (covering ~256–512 MB of raw source, ~10K–15K files):
  1. search/shards/<shard_hash>.toc          (~150–350 KB, zstd-compressed, FULL-READ CACHED)
       ├── Shard header & path range [MinPath, MaxPath]
       ├── File-table block directory (block_id -> offset, length)
       ├── Sorted 3-byte trigram table: tri -> (offset, length, df)
       ├── Sorted symbol decl hash table: fnv64a(lower(name)) -> (offset, length, count)
       └── Sorted ref hash table: fnv64a(lower(name)) -> (offset, length, count)

  2. search/shards/<shard_hash>.gidx         (~30–80 MB, NEVER FULL-READ; RANGE-READ ONLY)
       ├── [Header: "GSIDX001" + flags + section sizes]
       ├── [File-Table Blocks: zstd blocks of 128 files each -> path, content_hash, lang, size]
       ├── [Trigram Postings: delta-varint sorted docID lists]
       ├── [Symbol Decl Postings: delta-varint (docID, line, col, kind) + name verify]
       └── [Identifier Ref Postings: delta-varint (docID, line, col, ref_kind)]
```

### Query Flow (2–3 ObjectStore Round Trips)

```text
Query(slice, commit, pattern/symbol)
  │
  ├─► Step 0 (in-memory / cached):
  │     Load Manifest + resolve slice PathPrefixes + compute Commit Delta Overlay
  │     Prune shards whose [MinPath, MaxPath] does not overlap slice PathPrefixes.
  │
  ├─► RTT 1 (parallel, warm-cached in internal/lru + objectstore/cache):
  │     Full-read .toc for routed shards -> binary search rarest 2–3 trigrams or symbol hash.
  │     Shards missing any required trigram/hash are eliminated immediately (0 .gidx reads!).
  │
  ├─► RTT 2 (parallel exact byte-range reads on .gidx):
  │     objects.Get(ctx, gidxKey, postingOffset, postingLength)
  │     Decode delta-varint docID lists & intersect in memory -> small candidate docID set.
  │
  ├─► RTT 3 (parallel exact byte-range reads on .gidx file-table blocks + lazy blob verify):
  │     Fetch only the 128-file zstd block(s) containing candidate docIDs -> resolve path & content_hash.
  │     Filter by slice PathPrefixes & suppress paths overwritten/deleted in Commit Delta Overlay.
  │     For SearchCode: fetch raw blob content ONLY for top-N candidates (via blob store) to
  │     verify exact substring/regex match and extract line/column/snippet on demand.
  │
  └─► Merge Commit Delta Overlay matches (in-memory scan of commit-changed files) -> return exact results.
```

**Why this stays fast and cheap without a stateful server:**
- **Zero full-shard downloads:** Only the exact byte ranges of the 2–3 rarest trigram posting lists and matching file-table blocks are ever read from `.gidx`.
- **Automatic hot TOC caching:** Because `.toc` is a separate full-read object (~150–350 KB), `internal/lru` (with singleflight coalescing) and `core/objectstore/cache` keep all 200–400 TOCs warm in **~64–128 MB of RAM**. On warm instances, RTT 1 disappears completely—queries take **1–2 ObjectStore RTTs**!
- **Zero inline snippets in shards:** Snippets are rendered lazily from content-addressed blobs (`objectstore.BlobKey(contentHash)`) only for the final `<= MaxResults` matches, slashing index size by 3–5×.

---

## Binary Format Specification (`gitslice.searchshard.v1`)

All multi-byte integers in fixed headers/tables are little-endian (`binary.LittleEndian`); posting streams use unsigned base-128 varints (`binary.PutUvarint` / `binary.Uvarint`).

### 1. Manifest (`search/manifests/<manifest_hash>.json`)

JSON document (compact, human-inspectable, versioned):

```json
{
  "format_version": 1,
  "commit_hash": "429e73bc8675...",
  "created_at": "2026-12-04T18:00:00Z",
  "total_files": 2400000,
  "total_raw_bytes": 107374182400,
  "shards": [
    {
      "shard_id": "sha256:...",
      "min_path": "apps/billing/a.go",
      "max_path": "apps/billing/z.go",
      "doc_count": 12410,
      "raw_bytes": 419430400,
      "toc_bytes": 218432,
      "data_bytes": 58412990
    }
  ]
}
```

Shards are sorted strictly by `min_path` (disjoint path partitions when built from a sorted tree snapshot; overlapping ranges are also supported transparently during incremental compaction).

### 2. Shard TOC (`search/shards/<shard_hash>.toc`)

Stored as a single zstd-compressed stream decompressing to:

1. **Fixed TOC Header (40 bytes):**
   - `Magic` (`8 B`): `"GSTOC001"`
   - `Version` (`u32`): `1`
   - `DocCount` (`u32`)
   - `FileBlockSize` (`u32`): default `128` docs per zstd file-table block
   - `FileBlockCount` (`u32`)
   - `TrigramCount` (`u32`)
   - `SymbolCount` (`u32`)
   - `RefCount` (`u32`)
   - `Flags` (`u32`)
2. **Path Bounds:** length-prefixed `MinPath`, `MaxPath` (UTF-8).
3. **File-Table Block Directory (`FileBlockCount` × 12 bytes):**
   - Each entry: `(Offset u64, Length u32)` pointing into `.gidx`.
   - `docID` lives in block `docID / FileBlockSize`, slot `docID % FileBlockSize`.
4. **Sorted Trigram Directory (`TrigramCount` × 16 bytes):**
   - Sorted ascending by `Tri u32` (packed 3 ASCII-lowercased bytes: `(b0<<16)|(b1<<8)|b2`).
   - Each entry: `(Tri u32, Offset u64, Length u32)` — note `df` (document frequency) is stored as the first varint or in an auxiliary parallel `u32` array; storing `DF u32` directly in the TOC entry (20 bytes/entry) lets the query planner rank trigram selectivity **without a single `.gidx` read**.
   - At 60K–150K distinct trigrams per shard, the raw table is ~1.2–3.0 MB and compresses under zstd to **~180–400 KB** (delta-encoded offsets + sorted trigrams compress extremely well).
5. **Sorted Symbol Declaration Directory (`SymbolCount` × 20 bytes):**
   - Sorted ascending by `NameHash u64` (`FNV-1a 64-bit` of lowercase symbol name).
   - Each entry: `(NameHash u64, Offset u64, Length u32)`.
6. **Sorted Identifier Reference Directory (`RefCount` × 20 bytes):**
   - Sorted ascending by `NameHash u64` (`FNV-1a 64-bit` of lowercase identifier name).
   - Each entry: `(NameHash u64, Offset u64, Length u32)`.

### 3. Shard Data Payload (`search/shards/<shard_hash>.gidx`)

Immutable binary object accessed **strictly via byte ranges**:

1. **Header (16 bytes):** `Magic = "GSIDX001"`, `Version u32 = 1`, `Flags u32 = 0`.
2. **File-Table Blocks section:** Concatenation of zstd-compressed blocks of up to `FileBlockSize` (`128`) entries. Each entry stores:
   - `Path` (prefix-compressed relative to previous path in block, UTF-8)
   - `ContentHash` (varint len + bytes)
   - `Language` (varint len + bytes)
   - `RawSize` (uvarint)
3. **Trigram Posting Lists section:** For each trigram, a contiguous byte range containing:
   - `docCount` (uvarint)
   - `docID[0]` (uvarint), followed by `docID[i] - docID[i-1]` (uvarint deltas)
   - Trigram postings encode **document IDs only** (no byte offsets), keeping posting lists ~1.5–2 bytes per `(doc, trigram)` occurrence. Exact line/column/snippet verification happens lazily on the few matching candidate blobs.
4. **Symbol Declaration Posting Lists section:** For each `NameHash`, a contiguous byte range containing:
   - `entryCount` (uvarint)
   - For each entry: `docIDDelta` (uvarint), `line` (uvarint), `col` (uvarint), `endLine` (uvarint), `kind` (len+UTF-8), `name` (len+UTF-8), `signature` (len+UTF-8, truncated to 160 B). Storing `name` inside the posting entry resolves any 64-bit hash collision exactly without reading raw blobs.
5. **Identifier Reference Posting Lists section:** For each `NameHash`, a contiguous byte range containing:
   - `entryCount` (uvarint)
   - For each entry: `docIDDelta` (uvarint), `line` (uvarint), `col` (uvarint), `refKind` (1 byte enum: `0=declaration, 1=reference, 2=import`), `name` (len+UTF-8), `target` (len+UTF-8, non-empty for imports).

### Trigram Extraction & Normalization

- Source bytes are ASCII-lowercased during trigram extraction (matching Zoekt/Google Code Search). Non-ASCII UTF-8 bytes are preserved verbatim so Unicode identifiers and comments remain searchable.
- Binary files (containing NUL bytes in the first 8 KiB) and files exceeding `MaxIndexableFileBytes` (default `1 MiB`) are skipped from trigram extraction (their metadata can still be omitted or tracked separately).
- Duplicate trigrams within a single document are deduplicated via a reusable per-doc bitset/hashset so each `(trigram, docID)` appears at most once.
- For RE2 regex queries, `regexp/syntax.Parse(pattern, syntax.Perl)` extracts required literal substrings and boolean AND/OR trigram predicates:
  - `OpLiteral`: extract all trigrams from the literal run.
  - `OpConcat`: AND of child predicates.
  - `OpAlternate`: OR of child predicates (prunable if every branch has at least one trigram).
  - `OpCapture`, `OpPlus`: descend into sub-expression (`+` requires at least one match).
  - `OpStar`, `OpQuest`, `OpRepeat(min==0)`, wildcards: match-all (no trigram constraint).

---

## Stateless Query Execution & Guardrails

### Slice Authorization & Prefix Routing

Every shard records `[MinPath, MaxPath]`. Given a slice's authorized `PathPrefixes` (e.g., `["services/billing/", "pkg/proto/"]`), a shard is routed **if and only if** at least one prefix overlaps `[MinPath, MaxPath]`:

```text
prefix overlaps [MinPath, MaxPath]  <=>
    MinPath <= prefix + "\xff"  &&  MaxPath >= prefix
```

When a slice spans only 2% of a 100 GB monorepo, 98% of shards are skipped in **0 I/O** before touching a single `.toc`. Candidate `docID`s returned from routed shards are still verified against exact `PathPrefixes` after resolving file-table blocks so boundary shards never leak neighbor paths.

### Selective Posting Intersection

For a literal query like `"AcquireLeaseWithRetry"`:
1. Extract all 19 trigrams (`acq`, `cqu`, `qui`, ..., `try`).
2. Look up all 19 trigrams in the shard's in-memory `.toc` via binary search.
   - If **any** trigram has `df == 0`, skip the shard immediately (0 `.gidx` range reads).
3. Sort present trigrams ascending by `df` and pick only the **rarest 3 trigrams** (or fewer if `df == 1` already narrows to a single file).
4. Issue parallel byte-range `Get` calls for those `<= 3` posting lists, decode, and intersect sorted `docID` slices in linear time.

### High-Frequency Query Early-Stop Streaming

Queries like `"return err"` or `"context.Context"` can match hundreds of thousands of files across 400 shards. Instead of issuing 1,200 range reads and fetching 50,000 blobs:
- Shards are processed in bounded parallel waves (e.g., `shardConcurrency = 8` or `16`).
- Once verified results reach `MaxResults` (default `100`, hard cap `1000`), remaining waves are cancelled immediately and the response returns `Truncated: true`.
- Per-query blob verification is capped by a strict candidate/blob budget (`MaxBlobsFetched`, default `max(MaxResults*4, 200)`).

### Short (<3-char) and Trigram-Less Regex Guardrails

- Literal queries shorter than 3 bytes or regexes whose `regexp/syntax` AST yields no required trigrams (e.g., `.*`, `[a-z]+`, `a|b`) **must not** trigger a full 100 GB scan.
- If the routed scope is small (e.g., `<= 2,000` files under an explicit `PathPrefix` filter), the reader may fall back to bounded file-table + blob scanning within the per-query budget.
- Otherwise, the engine returns a clear `ErrQueryTooBroad` (`InvalidArgument`) instructing the caller to supply at least a 3-character literal substring or narrow `path_prefix`.

---

## Commit-Exactness via Delta Overlay

Immutable shards are built asynchronously from committed repository snapshots—never on the synchronous `SubmitChangeset` critical path. To guarantee **100% commit-exact search at HEAD** with zero lag:

```text
ExactTree(commit C) = BaseManifest(commit B)  -  Deleted(B -> C)  -  Modified(B -> C)  +  Upserted(B -> C)
```

1. **Delta computation:** Gitslice already tracks `commit_changed_paths` (and Merkle `DiffSkeleton(B, C)` when needed). For typical commit lag (1–500 commits between shard rebuilds), the changed path set `Δ(B -> C)` is usually **10–500 files**.
2. **Suppression set:** Every path in `Deleted ∪ Modified` is placed in a fast lookup set `suppressedPaths`. Any candidate hit from the base shards whose path is in `suppressedPaths` is discarded before blob verification.
3. **Live delta scan:** Every blob in `Upserted` (added or modified since base commit `B`) is scanned directly in memory (using content-hash memoization in `internal/lru` so repeated queries against the same HEAD commit don't re-parse unchanged delta files).
4. **Result merge:** Delta matches and non-suppressed base shard matches are merged deterministically (sorted by `Path`, `Line`, `Column`) and capped at `MaxResults`.

**Result:** A commit submitted 10 milliseconds ago is immediately searchable across `SearchCode`, `FindSymbols`, and `FindReferences` with exact line numbers, even while the 100 GB base shards remain completely immutable.

---

## Stateless Indexing, Compaction & Idle-When-Unused Invariant

### Parallel Stateless Shard Building

Building a fresh 100 GB manifest (~2.5M files) from content-addressed blobs:
- Tree walk partitions sorted paths into contiguous `[MinPath, MaxPath]` chunks of ~256–512 MB raw source (~200–400 shards).
- Each shard is completely independent and deterministic: a stateless worker (or parallel Cloud Run Job / batch worker pool) reads blobs for its assigned path range, extracts trigrams + symbols/references (`internal/codesearch.AnalyzeFile`), writes `<shard_hash>.gidx` and `<shard_hash>.toc`, and returns `ShardMeta`.
- At `~8–10 MB/s` per core (AST + trigrams) or `~80–150 MB/s` per core (trigrams-only), 32 stateless batch cores index 100 GB in **~5–6 minutes**; incremental compaction only rebuilds the 1–3 shards touched by recent commits in **< 5 seconds**!

### Activity-Gated Compaction (Zero Idle Work)

Per Gitslice's operational invariant (`internal/activity`), compaction **never** runs a blind timer polling PostgreSQL or ObjectStore while idle:
- `indexworker` only wakes when a commit event arrives (push/submit/merge) or a search query observes `len(Δ) > CompactDeltaThreshold` (e.g., `500` changed files or `25 MB` delta).
- Compaction rebuilds only the **affected shards** whose `[MinPath, MaxPath]` contain changed paths (unchanged shards are reused by content hash with zero re-write!).
- A new `Manifest` object is written and atomically swapped in metadata storage. Old unreferenced shard objects are cleaned up by existing ObjectStore lifecycle / GC rules.

---

## 100 GB Capacity, RAM, Latency, and Cost Budget

Assumptions: **100 GB raw source**, **2,500,000 source files** (avg 40 KB), partitioned into **250 shards** (~400 MB raw source / ~10,000 files per shard).

### Storage Budget (ObjectStore)

| Component | Per Shard (400 MB raw) | Total (250 Shards / 100 GB raw) |
| --- | --- | --- |
| File-table blocks (zstd) | ~0.6 MB | ~150 MB |
| Trigram postings (delta-varint) | ~45–65 MB | ~11–16 GB |
| Symbol & ref postings (no snippets) | ~12–20 MB | ~3–5 GB |
| `.toc` files (zstd) | ~0.25–0.35 MB | ~65–90 MB |
| **Total index footprint** | **~58–86 MB (15–22%)** | **~14.5–21.5 GB (0.15–0.22× source)** |

### Stateless Server RAM Budget

| Cache / Buffer | Memory Usage | Notes |
| --- | --- | --- |
| Warm `.toc` LRU cache (250 shards × ~0.3 MB compressed or ~0.5 MB parsed compact index) | **~80–140 MB** | Fits comfortably inside a 1 GiB Cloud Run instance or 3.8 GiB VM |
| Delta overlay file analysis cache (`16,384` blobs) | **~32–64 MB** | Content-hash memoized across queries |
| Per-query working set (posting buffers + candidate blobs) | **< 16–32 MB** | Strictly bounded by `MaxResults` and `MaxBlobsFetched` |
| **Total stateless search RSS overhead** | **~150–240 MB** | Leaves ample headroom under `GOMEMLIMIT=768MiB` |

### Query Latency Budget (Simulated 10 ms ObjectStore RTT, 250 Shards)

| Query Type | Warm TOC (in LRU) | Cold TOC (first query after scale-to-zero) | Bytes Read from `.gidx` |
| --- | --- | --- | --- |
| Rare literal / symbol (`df <= 5`, global) | **~25–45 ms** (2 RTTs: posting + block/blob) | **~45–75 ms** (3 RTTs: `.toc` + posting + block/blob) | **5–80 KB** |
| Slice-scoped query (10% of repo = 25 shards) | **~20–35 ms** | **~35–55 ms** | **2–40 KB** |
| Common literal (`"return err"`, early-stop @ 100 hits) | **~30–60 ms** (1–2 shard waves) | **~50–90 ms** | **50–300 KB** |
| Rare `FindReferences` (no blob read needed!) | **~20–35 ms** (2 RTTs: ref posting + file block) | **~40–60 ms** | **4–50 KB** |

### Cloudflare R2 Cost Estimate (at 100 GB)

- **Storage:** ~20 GB shards × \$0.015/GB-month = **~\$0.30/month**.
- **Class B reads:** Warm TOC queries average ~10–40 range GETs per query -> 1,000,000 searches/month ≈ 20M–40M Class B ops × \$0.36/M = **~\$7–\$14/month** (with **\$0 egress** on R2).
- **Compute:** Runs inside the existing stateless `gitslice-server` binary—**\$0** incremental server fleet cost.

---

## Multi-Tenant Scaling: Unified Global Manifest + Scoped Fallback

To support both **100K+ top-level account folders** and **global cross-tenant search** without manifest fan-out:
- **Primary path (`search/latest.json`):** A single unified, path-sorted manifest packs all accounts into O(total bytes) shards (~200–400 shards at 100 GB, regardless of whether the repo has 10 or 100,000 top-level folders).
  - Global cross-tenant queries read 1 manifest.
  - Single-account queries still route to only the 1–2 shards whose `[MinPath, MaxPath]` overlaps `/<account>/`.
  - **Zero-delta subtree pruning:** When serving a single-account query from the unified manifest, `resolveManifestAndDelta` checks the account subtree's Merkle `TreeID` first—unrelated tenant commits incur zero diff or delta work, and same-account deltas narrow `DiffTree` to `/<account>`.
- **Fast-start / oversized fallback (`search/scopes/<account>/latest.json`):** When the global manifest is still cold (or exceeds `GITSLICE_SEARCHSHARD_MAX_AUTO_INDEX_FILES`), `indexworker` compacts changed account scopes first (~1–2s) so active tenants reach zero delta lag immediately even across frequent rolling deploys, and queries fall back transparently to the scoped manifest while seeding the unified global manifest.
- **2 GiB single-VM memory safety:** Cold walks use a bounded-concurrency LIFO depth-first scan (`listFilesBounded`) over `treestore.NewUncached(BulkObjects)` that aborts immediately upon exceeding `MaxAutoIndexFiles`, bulk blob reads/writes bypass the hot object cache via `BulkObjects`, and `buildFullStreaming` builds 1 shard (`16 MiB` default, `<= 8,192` files) at a time while releasing raw blobs per-doc and posting maps per-section.

---

## Rollout Status

1. **Phase 0 (Landed):** Fixed `RefsTruncated` poisoning, eliminated internal read-only query deep-clones, added bounded parallel prefetch + per-blob memoization + leaf-only derivation semaphore + `indexworker` symbol wiring + Go benchmarks (`internal/codesearch`, `internal/derived`, `server`).
2. **Phase 1 (Landed — `internal/searchshard`):** Implemented the stateless streaming shard builder, packed 16-byte binary `.toc`/`.gidx` codec, byte-range `Reader`, `SearchCode`/`FindSymbols`/`FindReferences` query engine with slice prefix routing and commit-exact delta overlay, plus unit tests and opt-in 1.0 GiB / 114K-file / 250-shard real-disk + 10 ms RTT stress test (`TestLargeScale250Shards1GB`: 1.8 ms local / 32.9 ms 10 ms-RTT rare literal reading 3.5 KB; 700 µs local / 21.9 ms 10 ms-RTT `FindSymbols` with 0 blob reads; 659 ms 1-file incremental compaction reusing 249/250 shards verbatim; 196.8 MiB warm TOC RAM).
3. **Phase 2 (Landed & Deployed):** Wired `searchshard.Service` into `server`, `indexworker` (activity-gated unified global compaction with `IndexChangedScopes` fallback, keeping `derived.SymbolsName` lazy on-demand per slice subtree so `indexworker` only backfills lightweight tree metadata before searchshard compaction), hosted `/mcp` `search_code` and `find_references` (reporting `index_source: "searchshard"`), uncached `PointerObjects` / `BulkObjects`, `GITSLICE_SEARCHSHARD_*` runtime knobs, and Prometheus `gitslice_searchshard_*` metrics.
4. **Phase 3 (Live on Production):** Deployed via `deploy-server-vm` and verified on `api.gitslice.io/mcp` across literal, regex, path-prefix+glob `search_code`, and `find_references` queries.
