# Gitslice Execution Log

## 2026-12-04: Stateless 100 GB Code Search (Phase 0 Fixes, Design Doc 42, and `internal/searchshard`)

Request:

- Audit Gitslice code search scalability toward a 100 GB codebase without introducing a stateful search server, fix immediate scaling bugs, document the stateless sharded range-read design, and implement the shard engine + scale benchmark harness.

Implemented (4 stacked draft changesets):

- **Layer 1 — Phase 0 scaling fixes (`internal/codesearch`, `internal/derived`, `server`):**
  - Separated per-symbol ref cap (`MaxRefsPerSymbol = 16`) from per-file ref cap (`MaxRefsPerFile = 1024`) via `RefsCappedAtFileLimit` and `TruncatedSymbols` so `FindReferences` skips raw-blob fallback for unrelated symbols (previously 76.1% of repo files poisoned `RefsTruncated`).
  - Added internal read-only manifest lookup (`deriveOrGetTreeReadOnly`) to eliminate deep-cloning during `QuerySymbols`/`FindReferences` traversal while keeping public APIs defensive.
  - Added bounded parallel child prefetch (`16`), per-blob symbol memoization (`16,384` entries keyed by `(contentHash, ext)`), leaf-only derivation concurrency semaphore (`64`), bounded reference result accumulation with early stop, `indexworker` registration of `derived.SymbolsName`, and throughput/query benchmarks.
- **Layer 2 — Architecture design (`docs/design/42_stateless_code_search.md`):**
  - Specified `gitslice.searchshard.v1`: two-object immutable shards (`.toc` full-read cached + `.gidx` byte-range read only via `core/objectstore.Store.Get(ctx, key, offset, length)`), slice prefix routing, 2–3 RTT query flow, commit-exact delta overlay, activity-gated compaction (preserving scale-to-zero), and 100 GB storage/RAM/latency/R2 cost budgets.
- **Layer 3 — Stateless range-read shard engine & benchmarks (`internal/searchshard`):**
  - Implemented binary `.toc` + `.gidx` codecs (zstd file-table blocks with path prefix compression, delta-varint trigram postings, deduplicated-name symbol/ref postings), parallel path-partitioned shard builder (`BuildShard`, `BuildShardedIndex`, `LoadManifest`), stateless `Reader` with bounded `internal/lru` TOC & delta caches, and `SearchCode`/`FindSymbols`/`FindReferences` with RE2 trigram extraction, slice prefix routing, commit delta overlay, early-stop waves, and `<3`-char/trigram-less broad-query guardrails (`ErrQueryTooBroad`).
  - Added unit/integration tests (asserting zero full reads of `.gidx` objects and filesystem `objectstore` compatibility) plus real-corpus and simulated 10 ms RTT (`core/objectstore/latency`) benchmarks.
- **Layer 4 — Stateless server & worker integration (`internal/searchshard`, `internal/indexworker`, `internal/mcpserver`, `service`, `server`):**
  - Added `searchshard.Service` with ObjectStore commit/latest manifest pointers, incremental shard compaction (`treestore.DiffTree` rebuilds only affected shard intervals while reusing untouched `ShardID`s verbatim), commit-exact delta overlay (including `DeletedPrefixes` for removed directories), `PathFilter` pre-blob filtering, and Prometheus counters (`gitslice_searchshard_*`).
  - Wired `searchshard.Service` into `indexworker` (activity-gated async compaction on landed outbox batches), `service.Options` / `RepositoryService`, and hosted `/mcp` (`CodeSearchIndex` fast path for `search_code` with seamless fallback + `searchshard`-first `FindReferences`).

Measured benchmarks (2-core Intel Xeon @ 2.30 GHz, Gitslice real repo, 31 shards):

- `internal/codesearch`: `AnalyzeGoFile` `7.80 MB/s`, `AnalyzeTSFile` `10.40 MB/s`.
- `internal/derived`: `QuerySymbolsExact` `237 µs/op`, `FindReferencesRare` `232 µs/op`.
- `internal/searchshard` build: `TrigramsOnly` `26.14 MB/s` (`0.2094×` index ratio, `37.3 KB/shard` TOC); `TrigramsAndSymbols` `11.43 MB/s` (`0.5262×` index ratio, `67.3 KB/shard` TOC).
- `internal/searchshard` warm query: `FindSymbolsExact` `154 µs/op` (`2` range reads, `3.5 KB`, `0` blobs); `FindReferencesRare` `169 µs/op` (`2` range reads, `3.4 KB`, `0` blobs); `SearchCodeSliceScoped` `458 µs/op` (`1` shard routed, `5` range reads, `5.6 KB`).
- `internal/searchshard` simulated 10 ms ObjectStore RTT: `FindSymbolsWarmTOC` `21.2 ms` (`2` range reads), `FindReferencesWarmTOC` `21.4 ms` (`2` range reads), `RareLiteralWarmTOC` `37.5 ms`, `RareLiteralColdTOC` `77.4 ms`.

Verification:

```bash
gofmt -l internal/codesearch internal/derived internal/searchshard server
go vet ./internal/codesearch ./internal/derived ./internal/searchshard ./internal/mcpserver ./server
go test -race -count=1 ./internal/codesearch ./internal/derived ./internal/searchshard
go test -count=1 ./internal/mcpserver ./server
go test -count=1 ./internal/cli -run "TestCmdGSBinaryDoesNotLinkServerStorageStack|TestExtractedCLILibrariesHaveNoCLIDependencies"
go build ./cmd/...
gs -C /home/antigravity/gitslice validate --local
```

## 2026-12-03: MySQL 8.0+ and TiDB Storage Backend Support

Request:

- add MySQL 8.0+ and TiDB metadata storage support to Gitslice by sharing the existing SQL store layer through `internal/sqldb.Dialect`, registering `"mysql"` and `"tidb"` drivers without duplicating store business logic.

Implemented:

- **Dialect & transparent driver wrapper (`internal/sqldb`):**
  - added `RebindQuestionWithSlots` (replaces `$1..$N` with `?` while preserving single/double/backtick quotes and SQL comments, duplicating repeated arguments, and rewriting bare `now()` → `now(6)` for MySQL/TiDB microsecond timestamps) and `WrapQuestionRebindDriver` (handling both direct `ExecContext`/`QueryContext` and `driver.ErrSkip` → `PrepareContext` paths).
  - added `RowLockKeyShare` (`for key share` on PostgreSQL, `for share` on MySQL 8.0, `for update` on TiDB/Spanner) and TiDB write-conflict error code `8002` in `ClassifyMySQLErrorCode`.
- **MySQL / TiDB driver, DSN normalizer, and baseline schema (`internal/postgres`):**
  - added `github.com/go-sql-driver/mysql v1.9.3`, registered the `"gitslice-mysql"` rebinding SQL driver, and registered `"mysql"` and `"tidb"` storage backends via `storage.RegisterDriver`.
  - `NormalizeMySQLDSN` accepts `mysql://`, `tidb://` (defaulting to port `4000`), and native `go-sql-driver/mysql` DSNs while enforcing `parseTime=true`, `loc=UTC`, `multiStatements=false`, `collation=utf8mb4_bin`, `time_zone='+00:00'`, and strict `sql_mode` including `NO_BACKSLASH_ESCAPES,ANSI_QUOTES`.
  - added `internal/postgres/migrations_mysql/0001_baseline.sql` (65 tables, 100 indexes, 100 foreign keys; all key lengths validated `<= 3072` bytes under `utf8mb4`; stored generated columns for partial unique indexes; `AUTO_INCREMENT` for `outbox.id` and `pending_publish.sequence`) and dialect-aware non-transactional migration locking (`GET_LOCK` + idempotent DDL already-exists handling).
  - ported SQL queries across all stores in `internal/postgres/` for PostgreSQL, MySQL 8.0, and TiDB compatibility (replacing `= ANY($1)` with `IN (...)`, replacing `ON CONFLICT`/`RETURNING`/writable CTEs/`DISTINCT ON`/`xmax`/`clock_timestamp()`/table aliases in `DELETE`/`FOR UPDATE OF`, quoting `"exists"`, handling `api_keys.slice_ids` JSON array, and guarding nullable `LONGTEXT` columns with `coalesce`).
  - only PostgreSQL exposes `storage.ClusterBusProvider` (`LISTEN/NOTIFY`); MySQL and TiDB deployments use Redis Pub/Sub (`GITSLICE_CLUSTER_BUS=redis`) or storage polling cleanly.
- **Driver inference & server wiring (`internal/storage`, `server`):**
  - added `storage.InferDriver` so `mysql://` and `tidb://` URLs automatically select the matching driver when `GITSLICE_DATABASE_DRIVER` is unset, and updated `server/config.go` to accept `"mysql"` and `"tidb"` for `GITSLICE_DATABASE_DRIVER` and `GITSLICE_RATELIMIT_BACKEND`.
- **Tests & CI:**
  - added `internal/sqldb/driver_wrap_test.go`, expanded `server/ha_test.go`, and added `internal/postgres/mysql_test.go` covering DSN normalization, driver registration, concurrent idempotent migrations, the full 9-part `storagetest.RunContractSuite`, and extended store coverage (`AgentStore`, `AutomationStore`, `EventStore`, `FeedbackStore`, `BlameStore`, `GitMirrorStore`, `AuthStore` orgs/invites/delegated agents/scoped keys, `SliceStore` sorted listing/tags, `ChangesetStore` stacks, and `PackedObjectStore`).
  - wired `e2e-mysql` (`mysql:8.0`) and `e2e-tidb` (`pingcap/tidb:v8.5.1`) checks into `.gitslice/checks.yaml`, `.gitslice/automations.yaml`, and `.github/workflows/ci.yml`.

Key learnings from live multi-engine testing:

- **TiDB v8.5.1** rejects `START TRANSACTION READ ONLY` and `LOCK IN SHARE MODE` / `FOR SHARE` with `Error 1235` unless `tidb_enable_noop_functions=ON`; passing `ReadOnly: !isMySQLDB(db)` and falling back to `FOR UPDATE` on the `tidb` dialect resolved both without requiring custom server flags.
- **TiDB v8.5.1** validates self-referencing foreign keys (`subjects.controller_subject_id -> subjects.id`) before the inserted row becomes visible; inserting `NULL` first and updating `controller_subject_id = id` in the same transaction works cleanly across all three engines.
- **MySQL 8.0 / TiDB** forbid duplicate unqualified column names inside CTEs (`sliceSelectColumnsFor` now aliases `accounts.slug as account_slug`, `slices.slug as slice_slug`, etc.), whereas **PostgreSQL** cannot infer parameter types for untyped `$N` inside `concat(...)` or `case ... else null` timestamp expressions.

Verification:

```bash
gofmt -w internal/sqldb/ internal/storage/ internal/postgres/ server/
go vet ./...
go build ./cmd/...
env -u GITSLICE_TEST_DATABASE_URL go test -count=1 ./...
go test -v -count=1 ./internal/sqldb/... ./internal/storage/... ./server
GITSLICE_TEST_MYSQL_URL="mysql://root:gitslice@127.0.0.1:13306/gitslice_test" go test -v -count=1 ./internal/postgres -run 'TestNormalizeMySQLDSN|TestMySQL'
GITSLICE_TEST_MYSQL_URL="tidb://root@127.0.0.1:14000/test" go test -v -count=1 ./internal/postgres -run 'TestNormalizeMySQLDSN|TestMySQL'
GITSLICE_TEST_DATABASE_URL="postgres://nic@localhost/gitslice_dev?sslmode=disable" go test -count=1 ./internal/postgres/... ./tests/rpc ./tests/cli
```

Results: all checks passed across real PostgreSQL 14, MySQL 8.0 (Docker), and TiDB v8.5.1 (Docker `unistore`).

## 2026-06-27: Status Scanner Dotfile Handling

Request:

- fix `gs status` behavior where workspace scanning skipped every filesystem
  entry whose name started with `.`, hiding imported dotfiles and `.github`
  content from local status

Decisions:

- changed the workspace scanner to skip only top-level workspace metadata
  directories/files: `.git`, `.gs`, and `.gitslice`
- kept user dot paths visible to status, including `.env`, `.github/...`, and
  nested dotfiles inside the materialized slice tree
- added a focused unit test that verifies user dot paths are scanned while
  workspace metadata remains excluded

Verification:

```bash
go test ./internal/cli -run TestScanWorkspaceFilesIncludesUserDotPaths -count=1
go test ./internal/cli
git diff --check
go test ./...
go build ./cmd/...
```

## 2026-06-27: Compact Changeset Header / Patchset Selector on Desktop

Request:

- the changeset header and patchset selector consumed too much vertical space on
  desktop; collapse them into a single card and hide the patchset timeline behind
  a click until it is actually needed.

Decisions:

- merged `PatchsetComparePanel` into `HeaderCard` via a `patchsetCompare`
  slot (`ReactNode`), rendered in a `border-t` footer band inside the same card,
  so the two blocks now share one card border/padding/margin (~50px recovered).
- `PATCHSETS` is now an `<h2>` sibling of an always-clickable summary button
  (`fromLabel → toLabel` + chevron). The timeline panel is `hidden` by default,
  expands inline on mobile, and floats as an absolute popover on desktop
  (`lg:absolute lg:top-full lg:z-30` with its own border/shadow).
- reused the outside-click / Escape / resize-close pattern from `MoreActionsMenu`
  for the popover, but deliberately avoided a React portal: conditional portal
  rendering would unmount the timeline and its `sr-only` `<select>` elements when
  closed, breaking the e2e test that drives the diff via
  `getByLabelText("Diff base")`. Keeping the timeline in the DOM (CSS-hidden)
  preserves both accessibility and the test.

Verification:

```bash
cd web && npx tsc -b
cd web && npx vitest run --environment jsdom   # 9 files, 162/162 passing
```

Learnings:

- `ChangesetDetailPage.test.tsx` is borderline at vitest's default 5s test
  timeout under jsdom (passes on repeat; clean at `--testTimeout=20000`). This is
  pre-existing suite slowness, not introduced by this layout change.

## 2026-06-27: Deployment Agent Skill

Request:

- create a deployment skill and add it to the current project

Decisions:

- added a project-local skill at `skills/deployment/` instead of installing it
  into the global Codex skills directory, matching the existing `skills/gs-cli`
  convention
- exposed the same skill through `.claude/skills/deployment/SKILL.md` as a
  relative symlink to `skills/deployment/SKILL.md`; Claude discovers that
  project path directly, and OpenCode discovers the same Claude-compatible skill
  path, avoiding a duplicate `deployment` skill under `.opencode`
- documented the current staging deployment topology: backend through PM2
  process `gitslice-rewrite-staging`, web through Cloudflare Worker env
  `staging`, and public verification hosts `agenttools.dev` /
  `api.agenttools.dev`
- kept secrets out of the skill; `.env.staging` is referenced only as
  gitignored operator state, with guidance to inspect environment keys rather
  than values

Verification:

```bash
python3 /home/nic/.codex/skills/.system/skill-creator/scripts/quick_validate.py /home/nic/workspace/slices/skills/deployment
python3 /home/nic/.codex/skills/.system/skill-creator/scripts/quick_validate.py /home/nic/workspace/slices/.claude/skills/deployment
readlink .claude/skills/deployment/SKILL.md
```

## 2026-06-27: Web API ConnectRPC Migration

Request:

- replace the web app's hand-written grpc-gateway fetch client with a direct
  ConnectRPC transport generated from the protobuf contract.

Implemented:

- added Connect-Go handler generation under `proto/core/v1/corev1connect` and
  Protobuf-ES TypeScript generation under `web/src/gen`.
- mounted Connect handlers for the existing public service implementations on
  the HTTP API path.
- moved web API calls to `@connectrpc/connect-web` while preserving the existing
  `ApiClient` shape used by the React app.
- added boundary normalization for Protobuf-ES values (`bigint`, `Uint8Array`,
  and numeric enums) so current UI code can continue consuming the existing
  TypeScript API types.
- updated CORS/auth handling for Connect headers and added middleware coverage
  for bearer-token subject resolution.

Important decisions and learnings:

- Connect-Go was pinned to v1.18.1 because newer releases require a newer Go
  toolchain than this module currently declares.
- the first cut kept a grpc-gateway fallback, but it was removed in the PR
  follow-up so browser/API verification exercises the Connect path directly.
- The web package uses `protoc-gen-es` service descriptors directly with
  `createClient`; a separate generated Connect-ES client layer was unnecessary
  and introduced dependency-version conflicts.

Verification:

```bash
make proto
gofmt -w server/connect.go server/server.go server/gateway.go server/server_test.go proto/core/v1/corev1connect/*.go proto/core/v1/*.pb.go proto/core/v1/*_grpc.pb.go proto/core/v1/*.pb.gw.go
go test ./server ./service
go test ./server
go test ./server -run 'TestConnect|TestAuthInterceptor' -count=1 -v
go test ./tests/cli -run 'TestConnectHTTP(LoginAndListSlices|WriteChangesetFlow)' -count=1 -v
npm --prefix web test -- src/api/useApi.test.tsx
go test ./...
go build ./cmd/...
npm --prefix web test
npm --prefix web run build
```

Results: regeneration, formatting, focused Go tests, focused Connect HTTP
handler tests, focused web API tests, the full Go test suite, command builds,
the full web test suite (9 files / 162 tests), and the web production build
passed. The focused real-Postgres CLI Connect HTTP tests compile locally but
skip without `GITSLICE_TEST_DATABASE_URL`. The web build still emits the
existing Vite/Nitro warnings for mixed static/dynamic markdown imports, large
chunks, Rollup `platform`, and ignored `use client` directives.

## 2026-06-26: Agent `gsfile:` Transcript Link Rewriting

Request:

- rewrite Markdown inline `gsfile:` file links in agent conversation transcript
  reads into root-relative web URLs.
- resolve links to the patchset that owns the event when that patchset changed
  the referenced path; otherwise fall back to the slice file URL.

Implemented:

- added `ChangesetStore.PatchsetsByConversation(ctx, conversationID)` and
  implemented it for PostgreSQL and memory stores. PostgreSQL scans the existing
  patchset column set ordered by `authoring_conversation_seq`; memory filters
  cloned patchsets and sorts by that cutoff.
- added pure `service/agentlinks.go` rewriting logic for inline Markdown links,
  including fragment carry-through, query encoding, image-link exclusion,
  leading `./` trimming, and unchanged handling for missing slice refs or
  invalid paths.
- wired `AgentService` read paths (`GetConversationEvents` and
  `StreamConversation`) to rewrite event text at read time. Live hub events are
  cloned with `proto.Clone` before mutation because the hub shares event
  pointers across subscribers.

Verification:

```bash
go test ./service -run TestRewrite -count=1
gofmt -l .
go build ./...
go vet ./...
go test ./service/... ./internal/postgres/... ./internal/storage/...
go test ./...
```

`go test ./service -run TestRewrite -count=1`, `gofmt -l .`, `go build ./...`,
`go test ./service/... ./internal/postgres/... ./internal/storage/...`, and
`go test ./...` passed. `go vet ./...` still fails only on the pre-existing
protobuf `copylocks` diagnostics in memory/service clone helpers; no new
diagnostics point to the agent link rewriter or wiring.

## 2026-06-22: Patchset Deduplication for No-Diff Updates

Request:

- skip creating a new patchset when `gs cs capture`, `gs cs update`, or another
  `UpdateChangeset` caller produces the same base tree and result tree as the
  changeset's current patchset.
- suppress agent-daemon system status messages for the no-op sentinel output.

Implemented:

- PostgreSQL and memory `AddPatchset` now run the existing expected-current
  patchset check first, compute `BaseTreeId` and `ResultTreeId`, then return the
  current patchset without inserting/appending when current/new base tree ids
  match, current/new result tree ids match, and the incoming patchset has no
  conflicts.
- memory preview tree ids are now deterministic over the materialized snapshot,
  so repeated identical edit sets can compare equal in the same way PostgreSQL's
  content-addressed tree store does.
- `gs cs capture` reports `no changes to capture` for reused changeset dedup
  hits, and `gs cs update` reports `no changes since last patchset`; JSON output
  still returns the unchanged patchset payload and quiet mode stays silent.
- agent capture status filtering now suppresses both no-op sentinels.
- updated CLI/RPC coverage for no-op dedup and adjusted the memory stack stale
  parent fixture to advance the parent with real content, since a same-content
  parent update is now intentionally deduped.

Verification:

```bash
gofmt -l .
go build ./...
go vet ./...    # still fails on pre-existing protobuf copylock diagnostics
go test ./internal/... ./service/... ./tests/cli/... ./tests/rpc/...
go test ./tests/cli -run TestChangesetCaptureCreatesThenUpdates -count=1
go test ./tests/rpc -run TestUpdateChangesetDeduplicatesIdenticalPatchset -count=1
```

`gofmt -l .`, `go build ./...`, the combined Go test command, and both focused
dedup regression tests passed. `go vet ./...` continues to fail only on the
existing protobuf `copylocks` diagnostics in memory/service clone and request
copy helpers.

## 2026-06-21: Agents Page Cleanup — react-query, Smart Scroll, Stream Retry

Request:

- the slice Agents page (`SliceAgentsPage` / `AgentsTab` / `AgentConversation`)
  had drifted from the rest of the web app: it used hand-rolled
  `useState` + `useEffect` data fetching while every other tab had migrated to
  `@tanstack/react-query`. Traceback UX was also rough — every streamed token
  yanked the scroll position back to the bottom, and stream errors had no
  recovery path beyond navigating away.

Changes:

- `AgentsTab` now reads `listDaemons` and `listConversations` through
  `useQuery`, keyed `["agentDaemons"]` and `["sliceConversations", sliceKey]`.
  This matches the convention in `SliceDetailPage`, `SliceSettingsPage`, etc.,
  and brings refetch/cache/dedupe behavior in for free.
- `createConversation` is now a `useMutation` that optimistically prepends the
  returned `Conversation` into the list cache via
  `queryClient.setQueryData<Conversation[]>(...)`. The cache stores the array
  directly (matching the `queryFn` return type), not the wire-level
  `ListConversationsResponse` object — getting that wrong caused
  `conversations is not iterable` until corrected.
- Selection state (`selectedDaemonId`, `selectedConversationId`) is now derived
  from data via small `useEffect`s that only reassign when the current pick is
  gone, so user selections survive refetches. The duplicate
  `nextOnlineDaemons` filter inside the old load handler is gone; there is now
  one `onlineDaemons` memo.
- Conversation rows render status as a colored `ConversationStatusPill`
  (active/idle/error/default) instead of bare mono text, and include a
  `formatRelativeTime(updatedAt)` preview. The selected row carries
  `aria-current="true"`. Sort now prefers `updatedAt` over `createdAt` for a
  more accurate "newest activity first" ordering.
- When the sidebar is closed and no conversation is selected, the empty state
  now offers its own `New conversation` shortcut that reopens the sidebar and
  opens the create form in one click.
- `AgentConversation` only auto-scrolls when the user is already parked near
  the bottom (96px slop). Scrolling up to read history no longer fights the
  stream. The scroll container has an `onScroll` handler that updates a
  `stickToBottomRef` (a ref, not state, so it doesn't trigger re-renders).
- Switching conversations resets `events`, `draft`, `sendError`,
  `streamError`, and `retryKey`, so stale draft text no longer leaks between
  conversations.
- Stream errors render a `Reconnect` button. Clicking it bumps a `retryKey`
  state that re-runs the stream effect without remounting the component, so
  the prior partial transcript stays on screen.

Important decisions and learnings:

- `setQueryData<ListConversationsResponse>` was wrong because the cache type is
  whatever the `queryFn` returns (`Conversation[]`), not the response wrapper.
  TypeScript will happily accept the cast and then explode at runtime; always
  match the `queryFn` return type.
- Auto-scroll on `events.length` change is the wrong trigger if you don't also
  track user intent — `scrollIntoView` will silently steal focus/scroll from
  a user reading earlier history.
- React 18 (and StrictMode in particular) will re-run async-generator stream
  effects, so tests that assert exact `streamConversation` call counts are
  brittle. The new Reconnect test asserts `mock.calls.length > 1` instead of
  an exact count.

Verification:

```bash
cd web && npx vitest run --environment jsdom src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
cd web && npx vitest run --environment jsdom
cd web && npx tsc -b
cd web && npm run build
```

Results: focused component tests passed (2 files, 9 tests), the full web test
suite passed (5 files, 20 tests), TypeScript build was clean, and the
production build completed with only the pre-existing Vite/Nitro large-chunk
warnings.

Review follow-up (effect split): the first cut bundled the conversation-switch
resets (`setEvents`/`setDraft`/`setStreamError`) and the `retryKey` reset into
the same stream effect keyed on `[api, conversationId, retryKey]`. That had two
defects: clicking **Reconnect** (which bumps `retryKey`) re-ran the effect and
wiped the user's in-progress draft, and `setRetryKey(0)` *inside* that effect
made one click toggle `0→1→0`, spinning up and immediately aborting an extra
stream. Fixed by splitting into two effects — a reset keyed on `[conversationId]`
(clears transcript/draft/errors, leaves `retryKey` alone) and the stream keyed on
`[api, conversationId, retryKey]` with no state resets. `retryKey` is now a
monotonic nonce that only ever increments. Added a regression test asserting the
draft survives a Reconnect. Full web suite now 5 files / 21 tests.

Mobile layout follow-up (left drawer): on phones the Agents page stacked the
conversation list on top of the chat. Reworked `AgentsTab` to mirror the file
tree's responsive sidebar: a left slide-in drawer on small screens (`fixed
inset-y-0 left-0` + translate, with a dimming backdrop and a Close button) and
the existing static left column on `lg+`. Added a `mobileSidebarOpen` state
distinct from the desktop `isSidebarOpen` collapse; the chat toolbar shows a
mobile-only "Conversations" trigger and the desktop-only "Hide/Show
conversations" toggle. Selecting a conversation or creating one closes the
drawer. The aside is now always mounted (drawer pattern), so the desktop
collapse keeps it rendered only when `isSidebarOpen || mobileSidebarOpen`.
Verified with a real headless-Chromium screenshot at 390px (drawer slides in
from the left over the dimmed chat) and 1280px (unchanged two-column). Added a
drawer toggle test; full web suite 5 files / 22 tests.

This log captures implementation notes, decisions, and important learnings while
turning the design docs into the first Go prototype.

## 2026-06-16: Changeset Authors Resolve to Personal Usernames

Request:

- clients (web + CLI) should only ever see the username (personal account slug),
  never the internal `user_ext_...` subject id, in `Changeset.author`,
  `Patchset.author`, and `Commit.author`

Implemented:

- added `AuthStore.UsernamesForSubjects` and implemented it for PostgreSQL with
  a single deduplicated `account_memberships join accounts` query over personal
  accounts
- implemented the same lookup in memory storage using `personalAccounts` under
  the backend lock
- resolved changeset and patchset authors in the changeset service only after
  authorization and immediately before returning create/get/list responses
- resolved the patchset returned by `UpdateChangeset`, while leaving write and
  submit authorization paths on raw subject ids
- resolved `Commit.author` the same way in the repository service for
  `GetCommit`, `ResolveCommit`, and `ListCommits` (the git-log / slice commit
  list also surfaced the raw subject id)
- updated the web draft-adoption logic (`SliceEditing` /
  `SliceDetailPage`): own-draft matching now compares `changeset.author` against
  the signed-in user's username (`account`) instead of the subject id, because
  the server now returns usernames as authors
- added memory-backed service coverage for chosen username display, commit-author
  resolution, and fallback to the raw subject id when no personal account exists

Important decisions and learnings:

- author resolution is intentionally a service read concern; persisted
  `commits.author_subject_id` and changeset store authors remain stable subject
  ids
- unresolved subjects remain unchanged so legacy/system subjects (and imported
  git authors) still have a stable author value
- `subjects.display_name` is never sent to any client (no proto field carries
  it), so it was intentionally left unchanged — the only client-visible leaks of
  the subject id were the changeset/patchset and commit author fields
- `go vet ./...` continues to report only pre-existing protobuf message copylock
  diagnostics (16 on `main`, unchanged by this work); no new vet findings

Verification:

```bash
gofmt -l .
go build ./...
go vet ./...        # only pre-existing copylock diagnostics (16, same as main)
go test ./...
( cd web && npm ci && npm run build )   # tsc -b typecheck + vite build
```

`gofmt -l .`, `go build ./...`, `go test ./...`, and the web `tsc`/`vite`
build all passed. `go vet ./...` reports only the pre-existing protobuf
copylock diagnostics that are also present on `main`.

## 2026-06-13: Account Root Directory Materialization

Request:

- create the home directory for an account when the account is created, ensure
  home directories are unique, and reset the local database

Implemented:

- wired the Postgres auth store to the configured tree store so account
  provisioning can materialize the account root in the native repository tree
- changed personal account provisioning to create a real `mkdir /<account>`
  commit on `refs/global/main` in the same transaction as the subject, account,
  membership, and `home` slice metadata
- changed development fixture seeding to materialize `/acme`, so the seeded org
  account root is no longer a purely virtual path
- recorded the account-root commit in `commits`, `refs`, `commit_changed_paths`,
  and `path_heads`
- extended the in-memory store to track explicit empty directories in commits,
  including signup account roots and mkdir-only publishes
- added signup regression coverage for resolving the new account root as a
  directory and listing it from `/`

Important decisions and learnings:

- account root uniqueness is already enforced by the unique `accounts.slug`
  constraint; because the account root path is `/<slug>`, the source-tree home
  directory namespace is the same unique namespace
- the existing outbox payload requires a patchset id, so account-root system
  commits update changed-path and path-head indexes directly rather than
  creating fake patchsets
- local TCP Postgres auth for `postgres://nic@localhost/gitslice_dev` requires a
  password in this environment; reset/migration used the local Unix socket URL
  instead

Verification:

```bash
go test ./internal/storage/memory ./service ./internal/postgres
go test ./tests/cli -run TestDoesNotExist
go test ./service -run TestFakeSignupUsesInMemoryAuthAndCreatesHomeSlice -count=1 -v
go test ./...
GITSLICE_TEST_DATABASE_URL='postgres://nic@/gitslice_dev?host=/var/run/postgresql&sslmode=disable' go test -count=1 ./tests/cli -run TestSignupWebApproveIssuesToken -v
go build ./cmd/...
git diff --check
psql postgres -v ON_ERROR_STOP=1 -c "select pg_terminate_backend(pid) from pg_stat_activity where datname = 'gitslice_dev' and pid <> pg_backend_pid();" -c "drop database if exists gitslice_dev;" -c "create database gitslice_dev;"
GITSLICE_DATABASE_URL='postgres://nic@/gitslice_dev?host=/var/run/postgresql&sslmode=disable' GITSLICE_OBJECT_STORE_ROOT='/home/nic/workspace/slices/.tmp/object-store' GITSLICE_HTTP_ADDR='' GITSLICE_GIT_HTTP_ADDR='' timeout 3s go run ./cmd/gitslice-server --grpc-addr 127.0.0.1:0 --migrate
psql gitslice_dev -v ON_ERROR_STOP=1 -c "select slug from accounts order by slug;" -c "select path, exists from path_heads where path in ('/acme', '/signup-user') order by path;" -c "select name, version from refs where name = 'refs/global/main';"
```

After the final reset and seed, the local `gitslice_dev` database contained only
the seeded `acme` account, `path_heads` contained `/acme` with `exists = true`,
and `refs/global/main` was at version 2.

## 2026-06-13: Slice-First Web Navigation

Request:

- update the web UI so the top header has `home` and `doc`, the home page lists
  slices, selecting a slice opens a slice home with a left folder navigator, and
  changeset flows are scoped to the selected slice
- fix the signed-in home screen so it uses the user's home account instead of
  prompting for a manually selected account

Implemented:

- replaced the persistent left app sidebar with a top header navigation
  containing `home` and `doc`
- changed `/` to render the account slice list instead of redirecting to the
  source browser
- added `/doc` as a lightweight documentation index for the design files
- reworked the slice detail route into a slice home page with metadata,
  slice-scoped changeset actions, a sticky left folder navigator, and a projected
  source workspace using `RepositoryService.ListDirectory` with the selected
  slice projection
- seeded changeset lookup and creation pages from `?slice=account/slice` so
  actions launched from a slice home default to that slice

Important decisions and learnings:

- changeset listing is still not available through the current public API, so
  the slice-scoped changeset UI can seed create and lookup flows but cannot show
  a true per-slice changeset feed yet
- the slice folder navigator uses the existing slice-projected directory API
  rather than introducing a separate tree endpoint
- source browsing can encounter `path not found` for empty account roots or
  slice-included prefixes that have no committed tree entries yet; the web UI
  now treats only those projected directory roots as empty directories while
  preserving real missing-path errors elsewhere
- staging exposed that account-root materialization does not create every slice
  include prefix, so the source route must use slice metadata before deciding
  whether a missing path is a real error or an empty projected directory
- staging deploys must rebuild the Vite bundle with `.env.staging` loaded;
  Wrangler runtime vars are not available through `import.meta.env`, so the
  deploy script sources the staging env before `npm run build`
- `AuthService.GetAuthStatus` is the source of truth for the web home account;
  the UI now waits for that RPC and surfaces errors rather than falling back to
  the obsolete manual-account prompt
- account membership lists are ordered with the subject's personal account first
  so the first account remains the home slice account even when the user belongs
  to other accounts
- staging routes `api.agenttools.dev` to the gRPC listener, so the server now
  multiplexes gRPC and HTTP JSON grpc-gateway traffic on the main gRPC port by
  content type; browser JSON requests no longer fail with gRPC `415 invalid
  request content-type`

Verification:

```bash
npm run build
git diff --check
set -a; . ../.env.staging; set +a; npm run deploy:staging
go build -o bin/gitslice-server ./cmd/gitslice-server
go build -o bin/gs ./cmd/gs
npx pm2 restart gitslice-rewrite-staging --update-env
curl -L --max-time 20 https://agenttools.dev/source/acme/payment
curl -sS -i --max-time 20 -X POST http://127.0.0.1:8081/gitslice.core.v1.AuthService/GetAuthStatus -H 'Content-Type: application/json' --data '{}'
cd web && npm run deploy:staging
curl -sSL --max-time 20 https://agenttools.dev/source/acme/payment
curl -sSL --max-time 20 https://agenttools.dev/assets/index-Djv3XKmq.js | rg -o "https://api.agenttools.dev"
npm run build
go test ./internal/storage/memory ./service ./internal/postgres
go test ./...
go build ./cmd/...
git diff --check
go test ./server ./tests/cli ./tests/rpc
go build -o bin/gitslice-server ./cmd/gitslice-server
npx pm2 restart gitslice-rewrite-staging --update-env
curl -sS -i --max-time 20 -X POST https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Content-Type: application/json' --data '{}'
curl -sS -i --max-time 20 -X OPTIONS https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Origin: https://agenttools.dev' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization,content-type'
```

## 2026-05-25: Workspace Init Materialization

Request:

- fix `gs workspace init <account>/<slice>` so it materializes local files and
  directories for custom slices, and reject initialization in non-empty
  directories

Implemented:

- changed workspace hydration to materialize canonical account-rooted local
  paths, for example `/nic/hello/readme.md` becomes
  `nic/hello/readme.md` inside the workspace
- changed workspace hydration to create local directories as it walks the
  remote tree, preserving empty directories from the server
- added an empty-directory guard before workspace initialization writes `.gs`
  metadata or hydrates files
- kept relative edit compatibility for existing short workspace paths while
  teaching workspace scans to recognize canonical local paths
- changed workspace-aware commands to find `.gs` by walking up from the current
  directory, so commands such as `gs status` and `gs cs submit` work from
  workspace subdirectories while still scanning and writing metadata at the
  workspace root
- added CLI e2e coverage for custom-slice canonical hydration, empty-directory
  materialization, clean status after init, non-empty init rejection, nested
  init rejection, and running workspace commands from a subdirectory

Verification:

```bash
gofmt -w internal/cli/cli.go tests/cli/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli -run 'TestWorkspaceInit(MaterializesCanonicalLayoutAndRequiresEmptyDirectory|HydrateUsesGlobalClientObjectCache)|TestMinimalCLIJourney' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli -run 'TestWorkspaceCommandsWorkFromSubdirectories' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli -run 'TestOutsideSliceEditRejected|TestDeleteUpdateConflicts' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 -v ./tests/cli ./tests/rpc
go test ./...
go build ./cmd/...
git diff --check
make dev-install
```

## 2026-05-25: RPC Functional Coverage For Custom Slices

Request:

- add functional tests for missing custom-slice RPC coverage
- make sure the local CI-equivalent gates pass
- move the direct RPC custom-slice tests under `tests/rpc`

Implemented:

- added direct gRPC functional tests for resolving, getting, and listing the
  seeded `acme/backend` custom slice with multiple included paths
- extended `RepositoryService.ListDirectoryRequest` with an optional `slice`
  projection so callers can list only paths included in a custom slice while
  existing global-tree callers remain unchanged
- covered workspace state and `ValidateWorkspaceDiff` for custom slices,
  including acceptance of `/acme/backend` and `/acme/payment/shared` writes and
  rejection of unrelated `/acme/payment` writes
- covered direct changeset creation/update/submit through the `acme/backend`
  slice for a file under the second included path
- covered slice-projected directory listing so `/acme/payment` shows only
  `shared/` when listed through the `acme/backend` slice
- covered blob status before and after upload plus content-hash mismatch
  validation
- covered direct `ImportGitRepository` RPC behavior for custom-slice mount
  containment

Important decisions and learnings:

- The new tests stay at the public gRPC boundary under `tests/rpc` and reuse the
  RPC package's gRPC-only real server harness rather than asserting store
  internals directly.
- Existing RPCs already validate writes against all included paths in a custom
  slice.
- The slice-projected listing path reuses the global immutable tree and filters
  by the slice's included path prefixes; it preserves canonical global paths
  instead of introducing mount aliases.
- CI caught that this projection also needed to ignore sibling included paths
  when listing inside a narrower directory; otherwise listing `/acme/payment`
  through `acme/backend` could leak an `acme/` ancestor from `/acme/backend`.
- CI also caught that slice-projected directory listing must accept ancestor
  directories such as `/acme`; using repository read-path normalization keeps
  browsing ancestors consistent with the non-slice `ListDirectory` path rules.
- CI already runs `tests/rpc` in the PostgreSQL-backed e2e job.

Verification:

```bash
make proto
gofmt -w service/repository.go service/repository_test.go tests/rpc/rpc_custom_slice_test.go
GOCACHE=/tmp/gocache go test ./service
GOCACHE=/tmp/gocache go test ./tests/rpc
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GOCACHE=/tmp/gocache go test -count=1 ./tests/rpc -run TestRPC -v
GITSLICE_TEST_DATABASE_URL=postgres://gitslice:gitslice@localhost:5432/gitslice_dev?sslmode=disable GOCACHE=/tmp/gocache go test -count=1 ./tests/rpc -run TestRPC -v
GOCACHE=/tmp/gocache go test ./...
GOCACHE=/tmp/gocache go build ./cmd/...
git diff --check
```

The RPC package compiled successfully without `GITSLICE_TEST_DATABASE_URL`;
server-backed RPC cases skipped in that mode. The focused real PostgreSQL
command was blocked by local database authentication for user `nic`; the
CI-matching `gitslice:gitslice` URL was also rejected by the local PostgreSQL
server before test code ran. The CI workflow provisions that user in its own
PostgreSQL service. After rebasing onto `origin/main`, the RPC package compile
gate, default Go test gate, command build gate, and whitespace check passed.

## 2026-06-01: Canonical Top-Level Import Command

Request:

- replace the legacy import command shape with `gs import <source>` so the CLI
  infers Git protocol/source type from the provided source instead of requiring
  a GitHub subcommand

Decisions:

- removed the legacy `gs repo import github` command group from CLI wiring and
  the machine-readable schema
- added `gs import <source>` as the only import command while reusing the
  existing import RPC and server-side source normalization
- documented that URL schemes, SSH Git sources, and local paths pass through as
  provided, while `owner/repo` shorthand resolves to GitHub

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go tests/cli/cli_smoke_test.go
GOCACHE=/tmp/gocache go test ./internal/cli
GOCACHE=/tmp/gocache go run ./cmd/gs help import
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 ./tests/cli -run TestGitImport -v
GOCACHE=/tmp/gocache go test ./...
GOCACHE=/tmp/gocache go build ./cmd/...
git diff --check
```

## 2026-05-24: Home Slice Upload Command

Request:

- add an optimized `gs fs upload` command and test it with directories
  containing many files and directories

Implemented:

- added `gs fs upload <local-path> <absolute-remote-path>` for uploading local
  regular files into the signed-in user's home slice
- added recursive directory upload behind `--recursive`; directory contents are
  mapped below the remote destination and empty leaf directories are preserved
- added `--concurrency` and a CPU-based default for bounded concurrent hashing
  and missing-blob uploads
- hashes local files first and calls `BlobService.GetBlobStatus` in batches so
  blobs already present on the server are reused instead of uploaded again
- submits the full upload as one changeset, avoiding per-file changeset
  overhead and keeping treestore's batched file-edit path available for large
  sibling writes
- extended treestore's batched edit applicator to handle `mkdir` edits, so
  upload batches that preserve empty directories do not fall back to
  path-copying every file edit sequentially
- shortened text output for multi-path mutations so large uploads report a path
  count rather than printing every changed path
- added CLI e2e coverage that uploads 256 files across 75 directories by
  default, verifies the remote file count through repository RPCs, checks an
  uploaded file, and verifies preserved empty directories
- made the upload e2e file count configurable with
  `GITSLICE_UPLOAD_TEST_FILES` so larger local stress runs can reuse the same
  correctness assertions without slowing normal CI

Important decisions and learnings:

- File source paths use local filesystem semantics and may be relative. Remote
  destinations keep the existing `gs fs` rule: they must be absolute global
  paths under the signed-in home slice.
- Symlinks and non-regular files are rejected instead of followed. That keeps
  upload behavior deterministic and prevents accidental reads outside the
  selected local tree.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/treestore/treestore.go internal/treestore/treestore_test.go tests/cli/cli_smoke_test.go
go test ./internal/cli ./internal/treestore
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli -run TestCLIUploadLargeDirectory -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable GITSLICE_UPLOAD_TEST_FILES=5000 go test -count=1 ./tests/cli -run TestCLIUploadLargeDirectory -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 -v ./tests/cli ./tests/rpc
```

## 2026-05-24: CLI and RPC E2E Suite Split

Request:

- move the custom-slice RPC e2e test to `tests/rpc`
- rename the CLI e2e suite from `tests/functional` to `tests/cli`

Implemented:

- moved `tests/functional/cli_smoke_test.go` to
  `tests/cli/cli_smoke_test.go` and renamed the package to `cli_test`
- extracted the custom-slice direct gRPC e2e test into
  `tests/rpc/slice_test.go` with a minimal RPC-only server harness
- added `make cli` and `make rpc`; kept `make functional` as a compatibility
  target that runs both suites
- updated CI's PostgreSQL e2e job to run `./tests/cli ./tests/rpc` instead of
  the removed `./tests/functional` package
- updated the agent guide verification command to use `./tests/cli ./tests/rpc`

Important decisions and learnings:

- The RPC suite intentionally starts only the gRPC server listener. It avoids
  CLI, HTTP gateway, and Git HTTP setup so direct RPC coverage stays scoped to
  the server contract.
- Existing older mixed tests remain in `tests/cli` for now because they are
  tied to CLI setup flows; this split isolates the newly added custom-slice RPC
  contract test without a larger suite migration.

Verification:

```bash
gofmt -w tests/cli/cli_smoke_test.go tests/rpc/slice_test.go
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/rpc -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli -run 'Test(CLISliceCRUD|ServerShellAttachesExplicitSlice|CLISignupShellDefaultsToPersonalHome)' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc -v
git diff --check
```

## 2026-05-24: Custom Slice RPC E2E Coverage

Request:

- add RPC e2e tests for the custom slice issues previously fixed through CLI
  workflows

Implemented:

- added direct gRPC functional coverage for `SliceService.CreateSlice` and
  `UpdateSliceDefinition` custom-slice validation
- seeded repository directories through gRPC blob/changeset/repository flows so
  include path existence checks run against real committed server state
- covered missing include path rejection, raw comma-containing include rejection,
  multiple include paths passed as repeated RPC fields, and persisted update
  resolution through `ResolveSlice`

Important decisions and learnings:

- Comma-separated include expansion is intentionally CLI behavior. At the RPC
  boundary, commas in a single included path remain invalid so non-CLI callers
  cannot persist the ambiguous custom-slice shape.
- Shell projection itself is still client-side behavior over repository RPCs,
  so the added RPC tests focus on the server-side slice definition contract.

Verification:

```bash
gofmt -w tests/cli/cli_smoke_test.go
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestSliceServiceCustomSliceValidation -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc -v
```

## 2026-05-24: Home Shell Projection Isolation

Request:

- fix `gs shell` without `--slice` so signing in as `nic5` does not show
  `nic4/` from `ls /`

Implemented:

- changed implicit personal-home shell sessions to use the signed-in user's home
  slice included paths as projection roots
- kept workspace-launched shell behavior slice-rooted for the workspace binding
- enforced projection boundaries during path resolution for non-workspace home
  shells, so `cd /other-user` is rejected before server reads
- added functional coverage that creates data under another signed-up user's
  home and verifies the current user's default home shell hides and rejects it

Important decisions and learnings:

- Plain `gs shell` outside a workspace already attached to `<user>/home`, but it
  was still listing the global root because projection filtering was only
  enabled for explicit `--slice`. The default home shell must be projected too.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLISignupShellDefaultsToPersonalHome -v
printf 'pwd\nls\ncd /nic4\nquit\n' | ./bin/gs shell --no-color
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Comma-Separated Slice Includes

Request:

- explain why `gs shell --slice nic4/test-multi` listed `test2,/` under
  `/nic4`

Implemented:

- traced the shell projection to a malformed slice definition containing one
  included path, `/nic4/test2,/nic4/test3`
- changed `gs slice create` and `gs slice update` to expand comma-separated
  `--include` values into multiple included paths before calling the API
- added store-side validation rejecting commas in persisted included paths so
  non-CLI callers cannot create the ambiguous shape
- added service-side validation that custom slice included paths exist at the
  current global target ref before create/update
- added functional coverage for comma-separated slice create/update includes
  and nonexistent include-path rejection
- repaired the local `nic4/test-multi` slice definition to store `/nic4/test2`
  and `/nic4/test3` as separate included paths

Important decisions and learnings:

- `test2,/` was not a shell rendering bug. It was the canonical projection of a
  single malformed path where `test2,` was literally the next path segment.
  The CLI now accepts the common comma-separated input form but the stored model
  remains a JSON array of canonical paths.
- Home-slice account roots remain exempt from existence checks because signup
  can create an empty personal home slice before the account folder contains any
  files.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/postgres/slice_store.go internal/postgres/store_test.go service/service.go service/slice.go tests/functional/cli_smoke_test.go
go test ./internal/cli ./internal/postgres ./service
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLISliceCRUD -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
./bin/gs slice update nic4/test-multi --include /nic4/test2,/nic4/test3 --no-color
printf 'cd /nic4\nls\nquit\n' | ./bin/gs shell --slice nic4/test-multi --no-color
git diff --check
```

## 2026-05-24: Shell Relative Path Read Coverage

Request:

- clarify whether `gs shell` commands such as `cat test.txt` should resolve
  relative to the shell's current path

Implemented:

- confirmed shell path resolution already makes relative paths current-directory
  relative
- added functional coverage for default home-slice shell relative `cat`,
  `write`, `mv`, and `rm` after `cd`
- changed interactive shell lookup failures for `cd`, `ls`, `cat`, and `stat`
  to include the resolved shell path instead of only surfacing the raw gRPC
  `NotFound` text

Important decisions and learnings:

- `gs fs` remains absolute-path-only, but `gs shell` is intentionally
  current-directory based. Better path-not-found text makes it clear which
  server path the shell attempted to read.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLIFileAndShellMutationsStayInHome -v
printf 'pwd\nls /nic4/test2\ncd /nic4/test2\npwd\nls\nstat test.txt\ncat test.txt\nquit\n' | ./bin/gs shell --no-color
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Signup Through gRPC Gateway

Request:

- fix signup so it is implemented as gRPC API behavior rather than a custom
  server HTTP handler
- expose signup approval through grpc-gateway
- make `web/` the browser app described by the web interface design, scoped to
  the signup page only

Implemented:

- added `FakeAccountService.ApproveSignup`, returning a token, subject id, and
  loopback callback redirect URL
- moved loopback callback URL validation into the gRPC service layer
- marked `ApproveSignup` as a public gRPC method alongside `Login`
- regenerated protobuf and grpc-gateway output so browsers can call:
  `POST /gitslice.core.v1.FakeAccountService/ApproveSignup`
- removed the bespoke `/signup` and `/signup/approve` HTTP handlers from
  `server.Run`; the optional HTTP listener now mounts only the generated
  grpc-gateway
- replaced the Go `web` package with a static signup web application that calls
  the generated gateway endpoint and then redirects to the returned CLI callback
  URL
- added `make run-web` for serving the static app locally and configured the
  default signup web URL as `http://127.0.0.1:5173`
- updated functional signup tests to verify the gateway-only server returns
  404 for `/signup`, performs approval through the generated API, rejects
  remote callbacks, and still drives the CLI callback flow

Important decisions and learnings:

- The web app owns browser interaction, but all account creation, home-slice
  creation, session issuance, and callback redirect construction live behind
  `FakeAccountService.ApproveSignup`.
- The gRPC service returns a redirect URL instead of issuing an HTTP redirect
  itself, which keeps grpc-gateway output JSON-shaped while preserving the
  CLI's browser callback flow.
- The static signup app accepts a gateway URL from query string or local storage
  because the Go server no longer serves the page on the gateway listener.

Verification:

```bash
gofmt -w service/auth.go server/server.go proto/core/v1/auth.pb.go proto/core/v1/auth_grpc.pb.go proto/core/v1/auth.pb.gw.go internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli ./service ./server ./tests/functional -run 'Test(AuthSignupStoresCallbackToken|SignupWebApproveIssuesToken|CLISignupShellDefaultsToPersonalHome)' -count=1 -v
node --check web/signup/signup.js
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'Test(SignupWebApproveIssuesToken|CLISignupShellDefaultsToPersonalHome|CLIFileAndShellMutationsStayInHome)' -v
python3 -m http.server 6173 --bind 127.0.0.1 --directory web
git diff --check
```

## 2026-05-24: Explicit Custom Slice Canonical Shell Paths

Request:

- keep explicit custom slice shells account-rooted/canonical, so a slice that
  includes `/nic4/test2` shows `/nic4/test2` rather than remapping it to `/test2`

Implemented:

- changed explicit `gs shell --slice <account>/<slice>` sessions to root at the
  repository root `/`
- kept projection filtering so `ls /` only reveals ancestor folders needed to
  reach the attached slice's included roots
- allowed shell navigation through synthesized projection ancestors such as
  `/nic4`, while keeping reads and mutations bounded to the slice included paths
- updated functional coverage to prove an explicit custom slice can navigate
  through `/acme` and displays `/acme/payment/custom`

Important decisions and learnings:

- Explicit slice shells should preserve canonical paths because users need to
  see and type the same account-rooted paths used by `gs fs`, changesets, and
  server APIs. The projection should hide unrelated content, not remap the
  included root.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestServerShellAttachesExplicitSlice -v
printf 'pwd\nls\ncd nic4\nls\ncd test2\npwd\nquit\n' | go run ./cmd/gs shell --slice nic4/new-slice --no-color
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Sticky Interactive Shell Header

Request:

- anchor shell context such as the attached slice at the top of `gs shell`

Implemented:

- added an interactive terminal-only sticky shell header using ANSI scroll
  regions
- pinned attached slice, current commit, mutable/read-only mode, root, and cwd
  at the top of the shell view
- refreshed the pinned header before each prompt, so `cd` and mutations keep
  the displayed cwd and commit current
- kept non-terminal, piped, test, `--quiet`, and `--no-color` shell output on
  the existing plain text path

Important decisions and learnings:

- Sticky anchoring is terminal UI behavior, not machine output. It is disabled
  unless both stdin and stdout are terminal devices to avoid emitting cursor
  controls into scripts and tests.

Verification:

```bash
gofmt -w internal/cli/cli.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestServerShell(AttachesExplicitSlice|RunsOutsideWorkspace|NavigationAndSliceBoundary)' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Explicit Custom Slice Projection

Request:

- fix `gs shell --slice` for custom slices so included folders are visible

Implemented:

- changed explicit `gs shell --slice <account>/<slice>` sessions to project the
  slice from the account root instead of jumping directly into the first
  included path
- filtered `ls` results to paths included by the attached slice
- synthesized ancestor directories for included roots, so a custom slice that
  includes `/nic/tools` shows `tools/` from shell root even when the user starts
  at `/`
- kept reads and shell mutations rejected outside the attached slice included
  paths
- added functional coverage for a custom slice that includes a nested directory
  below the account root

Important decisions and learnings:

- Workspace shells keep their existing slice-rooted view. The projection change
  applies to explicit `--slice` attachment, where users expect to see the shape
  of the selected slice rather than be dropped inside one included directory.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestServerShellAttachesExplicitSlice -v
printf 'pwd\nls\nquit\n' | go run ./cmd/gs shell --slice nic4/new-slice --no-color
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Explicit Shell Slice Attachment

Request:

- add support for attaching `gs shell` to a specified slice

Implemented:

- added `gs shell --slice <account>/<slice>`
- made explicit slice selection override workspace and personal-home shell
  autodetection
- made the explicit shell scope slice-rooted, so `/` maps to the selected
  slice's first included root
- kept shell mutations enabled for explicit slices when inspecting the current
  ref, and read-only when `--commit` pins a historical commit
- added functional coverage for running an explicit-slice shell outside a
  workspace, reading files, mutating files, and rejecting paths outside the
  attached slice

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestServerShell(AttachesExplicitSlice|RunsOutsideWorkspace|NavigationAndSliceBoundary)' -v
go run ./cmd/gs shell --help
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Filesystem CLI Rename

Request:

- rename the shorter remote file command group to `gs fs`
- add non-interactive `ls` and `cat` commands alongside existing filesystem
  mutations

Implemented:

- renamed the visible CLI command group from `gs file` to `gs fs`
- kept `gs file` as a compatibility alias, while help and schema advertise
  `gs fs`
- added `gs fs ls [absolute-path]` for listing a home-slice directory or file;
  omitting the path lists the signed-in user's home root
- added `gs fs cat <absolute-path>` for printing a home-slice file
- moved `mkdir`, `write`, `touch`, `mv`, and `rm` under `gs fs`
- updated CLI and account/auth design docs and functional coverage

Important decisions and learnings:

- Read operations use the same signed-in home-slice boundary as mutations, so
  `gs fs ls` and `gs fs cat` reject paths outside the user's home root before
  making path-specific server calls.
- `gs fs cat --json` returns base64 content to keep JSON output safe for binary
  file contents.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go tests/functional/cli_smoke_test.go
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLIFileAndShellMutationsStayInHome -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Home File Commands And Mutable Shell

Request:

- make `gs file` always use absolute paths
- add file and directory mutation operations to `gs shell`
- improve `gs shell` UX by showing the current path and using color where
  appropriate

Implemented:

- documented absolute `gs file` commands and mutable shell commands in the CLI
  design, and documented that home-slice mutations must stay under the
  signed-in user's home root
- added `gs file mkdir`, `write`, `touch`, `mv`, and `rm`; each command targets
  the signed-in user's `<account>/home` slice, requires absolute paths, creates
  one changeset, submits it, waits for publish, and reports the resulting commit
- added mutable `mkdir`, `write`, `touch`, `mv`, and `rm` commands to
  `gs shell`; successful mutations refresh the shell's inspected commit
- improved shell text output with a header, current-path prompt, colored
  directories, and `--no-color` / non-terminal behavior that remains uncolored
- made empty directories first-class tree entries for native reads so `mkdir`
  and directory moves are visible through `ListDirectory` and shell `ls`
- added repository store and service entry APIs that preserve directory entries
  alongside file entries
- added functional coverage for signup, home-slice creation, absolute
  `gs file` mutations, shell mutations, directory moves, and home-boundary
  rejection

Important decisions and learnings:

- `gs file` validates paths before file blob upload so rejected relative or
  outside-home writes do not create storage side effects.
- Shell mutations use the same changeset submit path as workspace mutations;
  they do not bypass validation or write directly to the repository tree.
- Empty parent directories must be preserved after deleting the last child.
  The first functional run found that deleting `/file-user/shell/final.txt`
  made `/file-user/shell` disappear, which broke a follow-up `ls`; treestore
  delete and batch application now keep explicit empty directory entries.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/treestore/treestore.go
go test ./internal/treestore ./internal/postgres ./service ./internal/cli
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'Test(CLIFileAndShellMutationsStayInHome|CLISignupShellDefaultsToPersonalHome)' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLIFileAndShellMutationsStayInHome -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -v
git diff --check
```

## 2026-05-24: Slice CLI CRUD

Request:

- add CRUD support for the slice CLI

Implemented:

- extended `SliceService` with `CreateSlice` and `DeleteSlice` RPCs and
  regenerated Go and grpc-gateway stubs
- added PostgreSQL slice creation and deletion paths on top of the existing
  `slices` metadata table
- added account membership checks to slice create, resolve, get, list, update,
  and delete paths
- added canonical included-path validation for slice definitions:
  - paths must stay under the slice account root
  - custom slices must include paths below the account root
  - only `home` slices may include the account root itself
  - duplicate included paths are collapsed after canonicalization
- added CLI commands:
  - `gs slice create <account>/<slice>`
  - `gs slice list [account]`
  - `gs slice info <account>/<slice>`
  - `gs slice paths <account>/<slice>`
  - `gs slice update <account>/<slice>`
  - `gs slice delete <account>/<slice> --yes`
- documented the API and CLI shape in the core API and CLI design docs

Important decisions and learnings:

- Slice definition updates continue to use `definition_hash` as the optimistic
  concurrency guard. The store computes the next version from the persisted
  current slice rather than trusting a client-supplied version.
- Slice deletion is metadata-only and refuses to delete slices referenced by
  changesets, avoiding dangling authoring slice references.
- `gs slice list` can default to the signed-up user's personal account when
  the local subject id has the `user_...` shape; org accounts still need an
  explicit account argument such as `gs slice list acme`.

Verification:

```bash
gofmt -w proto/core/v1/slice.pb.go proto/core/v1/slice_grpc.pb.go proto/core/v1/slice.pb.gw.go internal/postgres/helpers.go internal/postgres/errors.go internal/postgres/slice_store.go service/errors.go service/slice.go internal/cli/cli.go tests/functional/cli_smoke_test.go internal/postgres/store_test.go
go test ./internal/postgres ./service ./internal/cli
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'Test(CLISliceCRUD|SliceDefinitionUpdateConflict|HTTPGatewayLoginAndListSlices)' -v
git diff --check
```

## 2026-05-24: Git HTTP Auth Coverage

Request:

- apply the actionable Git HTTP follow-ups
- address other actionable items found during the Git HTTP review
- create a PR for the non-CI changes after the CI PR merged
- remove the compatibility matrix document from that PR scope

Implemented:

- tightened Git smart HTTP receive-pack handling so callers must authenticate
  and pass slice authorization before receiving the MVP "push is not supported;
  use native changesets" response
- added functional coverage for the Git HTTP auth/unsupported-operation matrix:
  unauthenticated and invalid-token upload-pack rejection, Basic-token
  upload-pack discovery, missing-slice 404s, unauthenticated receive-pack
  rejection, authenticated receive-pack rejection, and non-Git route 404s
- made the functional test harness wait for the optional Git HTTP listener
  before Git HTTP assertions run
- removed the proposed compatibility matrix document and its doc links from the
  PR scope

Important decisions and learnings:

- Unsupported Git pushes should still follow the normal auth/authorization
  boundary before returning product guidance.

Verification:

```bash
gofmt -w internal/gitcompat/http.go internal/gitcompat/projector.go tests/functional/cli_smoke_test.go
go test ./internal/gitcompat ./server
go test ./...
go build ./cmd/...
go test -count=1 ./tests/functional -run TestGitHTTPAuthAndUnsupportedOperationMatrix -v
git diff --check
```

## 2026-05-24: Signup Home Shell Default

Request:

- make `gs shell` connect to the signed-up user's remote personal home slice
  when it is run outside a workspace
- add a functional signup flow test proving that signup creates the home slice
  and that `gs shell` plus `ls` shows the home folder

Implemented:

- documented the outside-workspace shell default in the CLI and account/auth
  design docs
- changed `gs shell` scope selection so outside-workspace shells try to resolve
  `<username>/home` from the stored signup subject before falling back to the
  legacy global root behavior
- added a shell-local synthetic directory entry for the resolved home slice
  root, so an empty home folder such as `/shell-user` is visible from `ls`
  before any files exist
- allowed CLI workspace/shell root handling to accept an account-root included
  path such as `/shell-user`, while keeping normal file paths validated through
  the existing canonical path rules
- added `TestCLISignupShellDefaultsToPersonalHome`, which runs `gs auth signup`
  through the web approval callback, initializes `shell-user/home`, runs
  `gs shell` outside any workspace, and verifies `ls` shows `shell-user/`

Important decisions and learnings:

- Empty directories are not first-class tree payloads in the MVP, so the shell
  displays an empty home folder from slice metadata instead of creating a
  placeholder file or bypassing the changeset model.
- Legacy development accounts that do not have a personal home slice still use
  the global root shell fallback, preserving existing dev-fixture workflows.
- The home slice included path is account-root shaped (`/<username>`), so CLI
  root handling needs to distinguish slice roots from file edit paths.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/functional/cli_smoke_test.go
go test ./internal/cli ./web ./service ./server
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'Test(CLISignupShellDefaultsToPersonalHome|SignupWebApproveIssuesToken|ServerShellRunsOutsideWorkspace)' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestCLISignupShellDefaultsToPersonalHome -v
go test ./...
go build ./cmd/...
git diff --check
make dev-install
```

## 2026-05-25: Bare Slice Refs For Signed-In Users

Request:

- allow signed-in users to omit the account prefix for slice refs such as
  `--slice home` or `gs workspace init tools`

Implemented:

- added a shared CLI slice-ref resolver that keeps canonical `account/slice`
  refs and expands bare slice slugs to the signed-in account
- applied the resolver to workspace init, slice create/info/paths/update/delete,
  shell `--slice`, changeset list `--slice`, and repository import `--slice`
- kept filesystem paths, shell paths, `--include`, and `--mount` as
  account-rooted path inputs rather than slice refs
- updated CLI help/schema and CLI design docs to use
  `<slice|account/slice>` for slice-ref inputs
- added unit coverage for bare slice resolution and CLI smoke coverage for
  signup home workflows using bare `home`

Important decisions and learnings:

- This stays CLI-only sugar. The protobuf API continues to receive explicit
  `SliceRef{account, slice}` values.
- Bare refs require a signed-in account from local subject metadata or the auth
  status RPC. If the account cannot be determined, the CLI rejects the bare ref
  and asks the user to pass `account/slice`.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go tests/cli/cli_smoke_test.go
go test ./internal/cli ./tests/cli
go test ./...
go build ./cmd/...
git diff --check
```


The focused functional command skipped locally because
`GITSLICE_TEST_DATABASE_URL` was not set. The default `go test ./...` and
`go build ./cmd/...` gates passed, and `git diff --check` reported no
whitespace errors.

## 2026-05-24: GitHub Actions CI

Request:

- add GitHub CI

Implemented:

- added `.github/workflows/ci.yml`
- configured CI to run on pull requests, pushes to `main`, and manual
  `workflow_dispatch`
- added a normal Go job for:
  - checkout
  - Go setup from `go.mod`
  - `gofmt` verification
  - `go test ./...`
  - `go build ./cmd/...`
- added a PostgreSQL-backed job using a `postgres:16` service for:
  - `go test -count=1 ./internal/postgres -v`
  - `go test -count=1 ./tests/functional -v`
- added an opt-in manual load-test job that runs the AGENTS.md load gate with
  the same PostgreSQL service

Important decisions and learnings:

- CI keeps load tests behind `workflow_dispatch` because AGENTS.md describes the
  load gate as opt-in, while pull requests should still run the normal and real
  PostgreSQL functional gates.
- The workflow uses `actions/checkout@v6` and `actions/setup-go@v6`, which are
  the current official major versions at the time this CI was added.
- `actionlint` is not installed in this local environment, so workflow syntax
  was reviewed manually and by GitHub-compatible structure rather than through a
  local action linter.

Verification:

```bash
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-24: Server-Side Interactive File Shell

Request:

- add a `gs shell` command for interactive file and folder inspection
- ensure the shell inspects server files, not local workspace files

Implemented:

- added `gs shell` as a local REPL that uses the current workspace only for
  auth, slice scope, and relative path mapping
- defaulted shell inspection to latest `refs/global/main`, with `--commit` for
  pinned native commit inspection
- added read-only shell commands: `pwd`, `ls`, `cd`, `cat`, `stat`, `ref`,
  `help`, `exit`, and `quit`
- mapped shell paths to the bound slice root and rejected paths outside the
  slice before issuing server reads
- added functional coverage proving `cat` reads a submitted server file even
  after the local workspace copy is deleted
- expanded functional coverage for shell navigation, absolute canonical paths,
  slice-boundary rejection, and `--commit` pinned historical reads

Important decisions and learnings:

- The shell is deliberately read-only in the MVP. Local edits still happen in
  the hydrated workspace and go through `gs status`, `gs cs create`, and submit
  validation.
- Keeping the shell server-backed avoids confusing local dirty state with the
  authoritative committed tree the user wants to inspect.
- Leading slash paths can mean shell-rooted paths such as `/nested/file.go`.
  Canonical paths under the current account such as `/acme/backend/file.go`
  must still be interpreted as canonical so cross-slice escapes are rejected.

Verification:

```bash
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestServerShell' -v
git diff --check
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
```

## 2026-05-24: Global Client Object Cache

Request:

- add a global client-side object cache shared across workspaces
- make workspace initialization use the same cache for hydrated files

Implemented:

- added `internal/clientcache` as a content-addressed local cache rooted at the
  user cache directory, keyed by `sha256:<digest>`
- made workspace scans write file bytes through the global cache before status
  or changeset creation
- changed changeset create/update to call `BlobService.GetBlobStatus` for
  changed content hashes and upload only server-missing blobs from the cache
- made `gs workspace init <account>/<slice>` hydrate the slice through the
  global cache by default
- added `gs workspace hydrate <path>` for targeted follow-up hydration through
  the same cache

Important decisions and learnings:

- Workspace `.gs` state remains workspace-local. Cached bytes are local
  performance data and are not authoritative for authorization, path
  containment, or submit correctness.
- Init-time hydration resolves server metadata first. If the content hash is
  already present locally, the CLI writes workspace bytes from the cache without
  reading the blob from the server.
- The cache is safe to share across workspaces because content hashes are
  verified before storage and server blob identity is revalidated with
  `GetBlobStatus` before submit.

Verification:

```bash
go test ./internal/clientcache ./internal/cli
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
```

## 2026-05-24: Split PostgreSQL Stores

Request:

- break up the broad Postgres `Store` object
- remove `internal/postgres/store.go`
- have callers depend on specific store objects instead of a monolithic store

Implemented:

- replaced the broad `postgres.Store` type with a lifecycle-only `postgres.DB`
  handle for opening, closing, migrations, tree-store configuration, and
  integrity verification
- moved Postgres behavior into focused store files:
  - `auth_store.go`
  - `blob_store.go`
  - `changeset_store.go`
  - `repository_store.go`
  - `slice_store.go`
- moved shared types, errors, migrations, fixture seeding, and helpers into
  focused files and removed `internal/postgres/store.go`
- removed compatibility forwarding methods such as `Store.GetRef`,
  `Store.GetChangeset`, and `Store.PublishPending`
- updated service construction, gRPC auth interceptors, the publisher loop, and
  Git compatibility to accept the specific Postgres stores they use

Important decisions and learnings:

- `postgres.DB` remains as the ownership/lifecycle boundary for the shared SQL
  connection and migrations, but product behavior now hangs off `AuthStore`,
  `RepositoryStore`, `BlobStore`, `SliceStore`, and `ChangesetStore`.
- `ChangesetStore` keeps explicit references to `RepositoryStore` and
  `SliceStore` because create/submit/publish need ref reads, slice resolution,
  and tree access inside the same Postgres-backed boundary.
- Integrity verification stays on `postgres.DB` because it intentionally spans
  refs, commits, blobs, path heads, and tree reachability.

Verification:

```bash
gofmt -w internal/postgres/*.go server/*.go service/*.go internal/gitcompat/*.go tests/load/load_test.go
go test -mod=readonly ./internal/postgres ./service ./server ./internal/gitcompat
go test -mod=readonly ./cmd/gitslice-server ./internal/authctx ./internal/gitcompat ./internal/objectstore/filesystem ./internal/objectid ./internal/paths ./internal/postgres ./internal/treestore ./proto/core/v1 ./server ./service
go build -mod=readonly ./cmd/gitslice-server
```

## 2026-05-23: Add HTTP JSON Gateway For Core gRPC Services

Request:

- add grpc-gateway in the server so the web app can call the API

Implemented:

- generated grpc-gateway stubs for all public `proto/core/v1` service files
  using unbound method routes
- added optional server HTTP gateway listener configured by `GITSLICE_HTTP_ADDR`
  or `--http-addr`
- added optional CORS origin handling through `GITSLICE_HTTP_ALLOWED_ORIGIN` or
  `--http-allowed-origin`
- wired the gateway through the existing gRPC listener with insecure local
  transport so the current auth interceptor and service behavior remain shared
  by CLI and web callers
- forwarded the HTTP `Authorization` header into gRPC metadata for bearer-token
  protected methods
- normalized wildcard gRPC listen addresses to loopback before the gateway dials
  the in-process gRPC server
- added a real HTTP gateway functional test covering dev login and authenticated
  `ListSlices`
- updated proto regeneration instructions to include grpc-gateway output

Important decisions and learnings:

- The current protos do not have `google.api.http` annotations, so the first
  gateway uses generated unbound POST routes such as
  `/gitslice.core.v1.SliceService/ListSlices`.
- `grpc-gateway` v2.29 currently requires a newer Go version than this module,
  so the dependency is pinned to v2.22.0 to preserve the module's Go 1.22 line
  while keeping existing grpc/protobuf versions stable.
- The gateway is optional to avoid introducing a new mandatory listen port for
  CLI-only and test server runs.

Verification:

```bash
protoc --grpc-gateway_out=. --grpc-gateway_opt=paths=source_relative --grpc-gateway_opt=generate_unbound_methods=true proto/core/v1/*.proto
gofmt -w cmd/gitslice-server/main.go server/*.go tests/functional/cli_smoke_test.go
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run TestHTTPGatewayLoginAndListSlices -v
```

The targeted real-Postgres functional run could not complete in this
environment because local PostgreSQL rejected password authentication for
`user=nic database=gitslice_dev` (`SQLSTATE 28P01`). The default test suite
still passes and skips real-Postgres functional coverage when the database URL
is unavailable.

## 2026-05-23: Align Web Interface Design With Current Prototype

Request:

- review `design/11_web_interface_design.md`
- remove or re-scope features and functions that are not supported yet

Implemented:

- rewrote the web interface design around the currently implemented public
  service surface in `proto/core/v1`
- removed first-version UI scope for OAuth, account administration, changeset
  lists/search, review comments, approvals, check-run details, path-lock
  management, blame, rebase, and unsupported slice policy fields
- changed the changeset section from a full review UI to id-based lookup,
  patchset metadata display, add-patchset, submit, and abandon
- changed slice administration to direct edits of only visibility and included
  paths through `SliceService.UpdateSliceDefinition`
- documented that the current repository still needs a browser-facing web
  adapter because grpc-gateway/gRPC-Web endpoints are not implemented

Important decisions and learnings:

- The current concrete `SliceDefinition` only carries version, visibility, and
  included paths; roles, submit settings, default branch, display name, and
  definition history remain future API work.
- The current changeset API supports `GetChangeset` by id but no list/search
  endpoint, so the web MVP should not include dashboards, review queues, or
  filterable changeset tables.
- Persisted patchsets expose file edit metadata and blob ids, but there is no
  public staged-blob read API. The web can show a client-side diff while content
  is being pasted/uploaded, but should not promise full server-reconstructed
  diffs yet.

Verification:

```bash
sed -n '1,260p' design/11_web_interface_design.md
sed -n '260,620p' design/11_web_interface_design.md
rg -n "OAuth|approval|approve|comment|review|check-run|Path Locks|path lock management|Account Settings|service account|token revocation|dashboard|activity|blame|search|rebase|default branch|display name|roles|submit settings|grpc-gateway|WebSocket|Monaco|diff-review|inline comments|pending reviews|reviewer" design/11_web_interface_design.md -S
git diff -- design/11_web_interface_design.md
```

## 2026-05-23: Split Service Implementation Files

Request:

- break up `service/service.go` into multiple files

Implemented:

- kept `service/service.go` focused on shared construction and the object-store
  interface
- moved service methods into files that match API boundaries:
  - `auth.go`
  - `blob.go`
  - `changeset.go`
  - `repository.go`
  - `slice.go`
  - `workspace.go`
- moved shared gRPC error mapping to `errors.go`
- kept repository tree-entry helpers with repository read behavior, and kept
  changeset validation helpers with changeset submit/update behavior

Important decisions and learnings:

- This is a code-organization-only change; service behavior and public gRPC
  registrations remain unchanged.
- The split mirrors the proto file boundaries introduced in the same API layer.

Verification:

```bash
gofmt -w service/*.go
go test -mod=readonly ./service ./server
go test -mod=readonly ./...
go build -mod=readonly ./cmd/...
```

## 2026-05-23: Split Core Proto Files

Request:

- break down `proto/core/v1/core.proto` into multiple files

Implemented:

- replaced the monolithic `core.proto` with service-scoped proto files:
  - `auth.proto`
  - `blob.proto`
  - `changeset.proto`
  - `repository.proto`
  - `slice.proto`
  - `workspace.proto`
- added `common.proto` for cross-service primitives (`Empty`, `SliceRef`,
  `EntryKind`, and `TreeEntry`)
- regenerated Go protobuf and gRPC stubs from all `proto/core/v1/*.proto`
  inputs
- updated proto regeneration instructions to use the full proto file set

Important decisions and learnings:

- Kept the protobuf package and Go package unchanged so existing Go call sites
  continue to use the same `corev1.*` symbols.
- Kept submit-validation types in `changeset.proto` and imported them from
  `workspace.proto`, matching their shared use by changeset submit and
  workspace diff validation.
- Removed the stale generated `core.pb.go` and `core_grpc.pb.go`; generated
  output now tracks the proto file boundaries.

Verification:

```bash
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
go test ./...
go build ./cmd/...
```

## 2026-05-22: Start Go Prototype

Request:

- start implementing the MVP
- keep implementation in Go
- use one server binary and one CLI binary
- use a fake account service and all core gRPC services in the same server
- use real PostgreSQL
- use filesystem object storage only for the prototype
- keep `server/` wiring-only and put service behavior under `service/`

Initial repo state:

- repository only contained design docs and no Go module
- current branch: `codex/single-slice-workspaces`
- open PR: #6
- untracked `.antigravitycli/` is unrelated and should remain untouched

Implementation decision:

- create a new Go module in this repo
- add `cmd/gitslice-server` for the server binary
- add `cmd/gs` for the CLI binary
- add top-level `server/` for process wiring only
- add top-level `service/` for fake account and core gRPC implementations
- add `proto/core/v1` with hand-written gRPC bindings for the prototype so the
  repo can compile without adding a proto generation step yet
- use a JSON gRPC codec for the prototype service boundary; this keeps the first
  pass focused on service behavior and CLI/server integration
- add PostgreSQL-backed metadata storage and migrations
- add filesystem object-store package for prototype blob/object bytes

Implemented in the first pass:

- created the Go module and dependency set for gRPC and PostgreSQL
- added hand-written `proto/core/v1` service bindings and JSON-encoded message
  structs for the prototype
- added `cmd/gitslice-server` and `cmd/gs`
- added `server/` with config loading, gRPC listener setup, auth interceptor,
  health service registration, migration startup, and dependency wiring only
- added top-level `service/` implementing fake account login plus repository,
  blob, slice, workspace, and changeset gRPC services
- added `internal/postgres` with migrations, development fixture seeding, fake
  sessions, accounts, slices, refs, commits, commit file snapshots, blobs,
  changesets, and patchsets
- added `internal/objectstore/filesystem` as the prototype content-addressed byte
  store
- added `internal/objectid`, `internal/paths`, and `internal/authctx` helpers
- added the minimal CLI journey:
  - `gs auth login`
  - `gs workspace init acme/payment`
  - `gs status`
  - `gs cs create`
  - `gs cs submit`
  - `gs cs status`
- added a functional smoke test that starts the real server and runs the CLI
  against it when `GITSLICE_TEST_DATABASE_URL` points at a disposable PostgreSQL
  database

Important implementation decisions and learnings:

- The filesystem object store is only a prototype adapter. PostgreSQL is already
  the source of truth for object metadata and reachability.
- The first schema includes `commit_files` so submit can create a real file
  snapshot instead of moving a ref without corresponding file state.
- Workspace metadata starts as JSON files under `.gs/` (`slice.json` and
  `state.json`) instead of YAML. This avoids adding another parser dependency
  before the CLI shape stabilizes and gives tests deterministic fixtures.
- The hand-written gRPC package is a bootstrapping shortcut. A generated proto
  step should replace it once the API stabilizes.
- The first real smoke run found that the hand-written gRPC unary helper was not
  populating `grpc.UnaryServerInfo.FullMethod`, which caused the auth
  interceptor to treat `FakeAccountService.Login` as protected. The binding now
  passes canonical full method names to the interceptor.
- `go test ./...` passes without a local database by skipping the real-Postgres
  functional smoke test. Running that smoke requires `GITSLICE_TEST_DATABASE_URL`.
- Verified the functional smoke against local PostgreSQL with:

```bash
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run TestMinimalCLIJourney -v
```

## 2026-05-22: Correctness And Test Hardening

Request:

- continue until the implementation plan is finished
- finish the functional tests and load tests

Implemented:

- changed CLI status from "all files are edits" to a workspace base snapshot:
  - `.gs/base_snapshot.json` records the last accepted local file snapshot
  - `gs status` compares the working tree against that base
  - `gs cs submit` refreshes the base snapshot after a successful submit
  - file deletes now produce delete edits
- added `gs cs update` so a draft changeset can receive a new patchset before
  submit
- changed submit validation from whole-ref freshness to per-path entry
  fingerprints:
  - path bases record whether the path existed at patchset creation
  - file bases record mode, blob id, content hash, and an entry fingerprint
  - submit allows stale target refs when every changed path still matches its
    base predicate
  - disjoint stale changesets can now submit; same-path stale changesets are
    rejected
- moved PostgreSQL schema DDL out of Go string literals into
  `internal/postgres/migrations/0001_init.sql`
- expanded functional tests to cover:
  - minimal edit/create/submit/status journey
  - clean status after submit
  - changeset update
  - delete detection and submit
  - outside-slice edit rejection
  - disjoint stale changesets submitting successfully
  - same-path conflict rejection
  - restart persistence against the same PostgreSQL schema and filesystem object
    root
- added opt-in load tests under `tests/load` with the `load` build tag:
  - concurrent disjoint submit through the real CLI and server
  - repeated concurrent status calls over a dirty workspace
  - load tests report operation count, wall time, throughput, p50, p95, and p99

Important decisions and learnings:

- The base snapshot is local cache only. Server-side path containment and
  submit validation still make the authoritative decision.
- Path-base predicates are intentionally based on file fingerprints instead of
  commit equality. This matches the design goal that unrelated changesets can
  publish even when their original base commit is stale.
- The submit path still serializes final publication with the target ref row
  lock and CAS update. The scalability improvement here is that stale disjoint
  work no longer fails only because another path moved first.
- Explicit SQL migration files are easier to review and test than a large Go
  string slice. The Go migrator now embeds and applies those SQL files.
- Replaced the hand-written gRPC binding layer with `proto/core/v1/core.proto`
  and generated Go stubs (`core.pb.go` and `core_grpc.pb.go`). The runtime now
  uses normal protobuf gRPC transport instead of the prototype JSON codec.

Verification:

```bash
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-23: Incremental Deep Import And CLI Progress

Request:

- make deep import practical by avoiding full snapshot-per-commit work
- improve CLI UX so imports show progress
- confirm that deep import remains server-side

Implemented:

- added `RepositoryService.ImportGitRepositoryStream`, a server-streaming import
  RPC that sends clone, commit listing, per-commit read/upload/submit/publish,
  and final result events
- added gRPC stream authentication so streaming service methods get the same
  subject context as unary methods
- changed the CLI text path to use the streaming RPC and print progress to
  stderr while keeping `--json` as a final-response-only unary call
- changed deep import after the first commit to use `git diff-tree` between the
  previously imported Git commit and the next Git commit, then read only changed
  blobs with `git cat-file --batch`
- kept the first deep commit as a mounted-tree materialization so importing onto
  an existing mount still replaces stale mounted contents

Important decisions:

- Deep import stays server-side. The CLI only submits source, mount, slice, and
  mode, then renders server progress.
- The MVP native history remains linear. For each Git commit in topo-order, the
  importer computes the tree delta from the previously imported Git commit to
  the next Git commit, so each emitted native commit represents that Git tree in
  the chosen linear import sequence without re-reading the full tree.
- Text progress goes to stderr so stdout can remain a clean summary. JSON output
  remains stable and does not include progress events.

Verification:

```bash
go test ./service
go test ./server
go test ./internal/cli
go test ./internal/treestore
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestGitHubImport' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-23: Bounded Resumable Linux Deep Import

Request:

- prove deep import against Linux in a bounded way
- add resumability before attempting large history imports

Implemented:

- added `max_commits` and `resume` to `ImportGitRepositoryRequest`
- added CLI flags:
  - `--max-commits N` for bounded deep import of the most recent N commits
  - `--resume` enabled by default to reuse completed imports
- added server-side `git_imports` and `git_import_commits` tables to persist
  Git-to-native commit mappings by source, mount path, authoring slice, target
  ref, and mode
- changed bounded deep imports to use `git clone --depth N` so large-repo tests
  do not clone full history
- added functional coverage for bounded deep import and resume skipping

Linux bounded test:

```bash
gs repo import github torvalds/linux \
  --mount /acme/payment/imported/linux-deep \
  --slice acme/payment \
  --mode deep \
  --max-commits 5
```

Result:

```text
first run: 108.578s, imported 5 commits, pending=0, object_store=1.8G
resume run: 29.734s, skipped all 5 commits
```

The first selected commit materialized 93,689 paths. Subsequent selected commits
used incremental Git diffs and changed 1, 1, 1, and 1,852 paths respectively.

Verification:

```bash
go test ./service
go test ./internal/postgres
go test ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestGitHubImport' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-23: Linux Deep Import 5000-Commit Attempt

Request:

- measure deep import time for `torvalds/linux` with `--max-commits 5000`

Result:

- The import did not reach native import work. Both attempts failed during the
  server-side GitHub clone.
- Attempt 1 used the default Git HTTP behavior:
  - duration: 323.043s
  - failure: `curl 92 HTTP/2 stream 5 was not closed cleanly: CANCEL`
  - imported commits: 0
  - published commits: 0
- Attempt 2 forced Git HTTP/1.1 through inherited Git config:
  - duration: 326.322s
  - failure: `curl 18 transfer closed with outstanding read data remaining`
  - imported commits: 0
  - published commits: 0

Important learning:

- At `--depth 5000`, the current server-side `git clone --depth N` path is not
  reliable enough against GitHub for Linux-sized repositories. The next fix
  should make import clone/fetch resumable, probably by using a server-side Git
  cache and fetch retries instead of cloning into a throwaway directory for every
  import attempt.

Verification command shape:

```bash
gs repo import github torvalds/linux \
  --mount /acme/payment/imported/linux-deep5000 \
  --slice acme/payment \
  --mode deep \
  --max-commits 5000
```

## 2026-05-23: Linux Deep Import 1000-Commit Run

Request:

- try a bounded Linux deep import with `--max-commits 1000`

Command:

```bash
gs repo import github torvalds/linux \
  --mount /acme/payment/imported/linux-deep1000 \
  --slice acme/payment \
  --mode deep \
  --max-commits 1000
```

Result:

```text
status: success
duration: 1155.289s
native commits published: 1000
pending publishes: 0
object store size: 2.9G
object store files: 147060
observed temporary Git checkout size: 8.0G
```

Important observations:

- `git clone --depth 1000` completed successfully, unlike the earlier
  `--depth 5000` attempts.
- The first selected commit materialized 93,693 paths.
- The importer completed all 1000 native publishes. Several merge commits still
  touched thousands of paths, including observed diffs of 9,511, 9,569, 25,935,
  and 25,824 changed paths.
- End-to-end time includes server startup, clone, commit listing, initial tree
  materialization, incremental Git diff reads, blob writes, native changeset
  submit, and publish for every selected commit.

## 2026-05-22: Git Read Compatibility Layer

Request:

- add the Git layer

Implemented:

- added `internal/gitcompat` with:
  - a projector that reads native refs, commits, slice definitions, commit file
    snapshots, and filesystem object-store blobs
  - a per-slice projection cache rooted at `GITSLICE_GIT_CACHE_ROOT`
  - a synthetic bare Git repository per slice at `{cache_root}/{account}/{slice}.git`
  - stable projection metadata in `gitslice_projection.json`
  - a smart HTTP handler that authenticates bearer/basic tokens, projects the
    latest native ref, and delegates Git wire protocol handling to
    `git http-backend`
- added optional Git HTTP runtime wiring to the single server binary:
  - `GITSLICE_GIT_HTTP_ADDR`
  - `GITSLICE_GIT_CACHE_ROOT`
  - `--git-http-addr`
  - `--git-cache-root`
- implemented read compatibility for `git clone` and `git fetch`
- explicitly reject Git pushes in this first layer. Git-originated changesets
  still need a dedicated push-to-changeset translator.
- added functional coverage that:
  - logs in through the fake account service
  - submits a file through the native CLI
  - clones `http://{git_addr}/git/acme/payment.git`
  - verifies the projected checkout contains `acme/payment/...`
  - verifies `git push` is rejected

Important decisions and learnings:

- The Git layer is a boundary adapter. It projects from Postgres plus filesystem
  object storage; it does not introduce Git as the native storage model.
- The first projection implementation exposes the latest accepted native ref as
  `refs/heads/main`. It does not yet synthesize full historical Git ancestry.
- Paths inside the Git checkout preserve canonical account-rooted layout without
  the leading slash, matching the design.
- The smart HTTP implementation uses the system `git` binary for repository
  creation, commit projection, and `git http-backend`. This is acceptable for
  the MVP layer and keeps protocol details delegated to Git.

Verification:

```bash
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run TestGitCloneProjection -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-22: Conflict And Concurrency Coverage

Request:

- add more comprehensive conflict-resolution cases
- add more concurrency tests to verify system correctness

Implemented:

- added functional conflict coverage for stale disjoint updates:
  - seed a file
  - create a stale update changeset for that file
  - land a separate stale disjoint changeset first
  - submit the original stale update
  - clone the Git projection and verify both final files are present with the
    expected contents
- added delete/update conflict coverage in both orders:
  - delete lands first, stale update is rejected
  - update lands first, stale delete is rejected
- added concurrent same-new-path submit coverage:
  - create multiple changesets from the same missing path base
  - submit them concurrently
  - assert exactly one succeeds and all others fail with conflict semantics
- added concurrent disjoint submit final-state coverage:
  - create multiple stale disjoint changesets
  - submit them concurrently
  - clone the projected Git repository
  - verify every submitted file is present in the final accepted state
- added opt-in load contention coverage:
  - `TestLoadSamePathSubmitContention` drives concurrent same-path submit
    attempts and asserts one winner plus deterministic conflicts

Important decisions and learnings:

- The tests intentionally prepare stale patchsets before concurrent submit. This
  verifies the path-base conflict predicates rather than simply testing fresh
  sequential work.
- Some delete/update tests need to simulate a hydrated workspace by copying the
  base snapshot and file contents from the seed workspace. The current CLI does
  not yet hydrate files during `workspace init`, so the test keeps the focus on
  submit correctness without adding a hydration feature in the same change.
- Git projection is useful as a black-box final-state assertion because it
  verifies server submit, Postgres metadata, filesystem object storage, and Git
  read projection together.

Verification:

```bash
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-22: Agent Execution Guide

Request:

- add `AGENTS.md`
- give a high-level overview of the project
- document execution rules, including appending important decisions and thinking
  to the execution log

Implemented:

- added root `AGENTS.md` with:
  - current MVP package overview
  - design document map
  - architecture rules for native storage, single-slice workspaces, Postgres,
    prototype filesystem object storage, service boundaries, migrations, proto,
    and Git compatibility
  - execution rules for scoped edits, preserving unrelated user changes, using
    `apply_patch`, formatting Go code, and generated proto handling
  - explicit logging rule to append important decisions, tradeoffs, findings,
    and verification commands to `design/10_execution_log.md`
  - default, functional, and load verification commands

Decision:

- Use `design/10_execution_log.md` as the canonical execution log. If a future
  request says `execution_log.md`, agents should treat this numbered design log
  as the current log unless the repo intentionally introduces a new file.

## 2026-05-23: Hot-File Load And Projection Latency Test

Request:

- load test hundreds of threads creating and submitting changesets on one slice
- use slice A modifying files X, Y, and Z
- measure throughput and latency for those changes to be projected on the home
  slice and another slice containing those files

Implemented:

- added `TestLoadHotFilesCreateSubmitProjectionLatency` under `tests/load`
- the test uses direct gRPC clients against the real local server instead of
  shelling out to the CLI, so the measurement focuses on backend create,
  patchset update, and submit behavior
- slice A is `acme/payment`
- hot files are:
  - `/acme/payment/shared/x.go`
  - `/acme/payment/shared/y.go`
  - `/acme/payment/shared/z.go`
- `acme/backend` is used as the overlapping slice because the dev fixture covers
  `/acme/payment/shared`
- the test records:
  - create/update/submit throughput and latency
  - conflict/retry rate under three-path contention
  - home slice projection refresh latency
  - overlapping slice projection refresh latency
  - submit-to-visible latency for both projected slices
- the projection assertion checks that the projected native commit includes each
  submitted commit, then verifies final projected Git contents match the native
  object store for both `acme/payment` and `acme/backend`

Important decisions and learnings:

- Current Git projection is on-demand. There is no asynchronous projector yet,
  so "time to projected" is measured as submit completion to completion of a
  projection request.
- With 300 concurrent workers and only three hot files, contention dominates:
  300 successful submits required 4036 total attempts, with 3736 conflicts
  rejected by path-base validation.
- The home and overlapping projections both become visible through the same
  global ref movement, but each slice rebuilds its own Git projection cache.

Verification:

```bash
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=12 GITSLICE_LOAD_HOT_OPERATIONS=12 GITSLICE_LOAD_PROJECTION_WORKERS=4 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=200 GITSLICE_LOAD_HOT_OPERATIONS=200 GITSLICE_LOAD_HOT_MAX_ATTEMPTS=400 GITSLICE_LOAD_PROJECTION_WORKERS=16 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=300 GITSLICE_LOAD_HOT_OPERATIONS=300 GITSLICE_LOAD_HOT_MAX_ATTEMPTS=600 GITSLICE_LOAD_PROJECTION_WORKERS=16 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
```

300-worker result:

```text
create/update/submit: operations=300 wall=12.164s throughput=24.66/s p50=6.726s p95=11.952s p99=12.137s
contention: successes=300 attempts=4036 conflicts=3736 conflict_rate=92.57%
home projection refresh: p50=2.223ms p95=5.511s p99=6.783s
other projection refresh: p50=2.081ms p95=753.895ms p99=883.395ms
home submit-to-visible: p50=7.772s p95=12.255s p99=12.651s
other submit-to-visible: p50=7.857s p95=12.271s p99=12.714s
```

## 2026-05-23: Cobra CLI And Agent-Friendly Output

Request:

- apply agent-friendly CLI best practices to `gs`
- migrate CLI command parsing to Cobra

Implemented:

- replaced the hand-rolled `internal/cli` command switch with a Cobra command
  tree while preserving the MVP command names and default human-readable output
- added global flags for explicit machine and automation modes:
  - `--format text|json`
  - `--json`
  - `--quiet`
  - `--non-interactive`
  - `--no-color`
  - `--verbose`
  - `--debug`
  - `--trace`
- expanded JSON success output beyond status commands so implemented write
  commands return stable resource identifiers on stdout
- added structured JSON error output from `cmd/gs` when `--json` or
  `--format json` is requested; diagnostics stay on stderr
- added `gs schema` to expose supported commands, global flags, machine output
  fields, and the structured error shape without scraping help text
- added focused CLI tests for schema output and format validation

Important decisions and learnings:

- Default text output remains stable for existing functional tests and human
  workflows. Agent-facing behavior is opt-in through `--json`/`--format json`
  rather than changing the non-TTY default in this MVP pass.
- The new global flags are accepted consistently through Cobra even when some
  are no-ops today. This reserves the interface for future non-interactive,
  diagnostic, and color behavior without introducing prompts or terminal-only
  output now.
- During implementation the worktree already contained a split protobuf layout
  and additional design/test changes. The CLI migration used the current
  generated `corev1` package and did not revert those unrelated changes.

Verification:

```bash
go test ./internal/cli
go test ./...
go build ./cmd/...
go run ./cmd/gs schema
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
```

## 2026-05-23: Async Path-Head Publish

Request:

- update the design for path-based CAS admission plus async batch root update
- implement the design
- test and benchmark it

Implemented:

- added durable `path_heads` and `pending_publish` tables
- changed `SubmitChangeset` to:
  - lock or initialize each touched path head
  - compare path-head fingerprints against the patchset's recorded bases
  - update accepted path heads to the post-patch fingerprints
  - append a `pending_publish` row
  - mark the changeset `pending_publish`
- added an in-process publisher loop in `server/` that calls storage-layer
  `PublishPending`, builds a commit chain from pending rows, moves the target
  ref once, and marks included changesets `submitted`
- updated CLI submit to preserve the existing synchronous user experience by
  waiting for the accepted changeset to publish before updating local base
  state
- added `status` and `pending_publish_id` fields to `SubmitChangesetResponse`
  and `commit_id` / `pending_publish_id` to `Changeset`
- bounded the Postgres connection pool at 32 open connections after the
  300-worker benchmark hit Postgres `too many clients`
- updated design docs for storage schema, conflict resolution, core API,
  architecture, and MVP implementation details
- updated the hot-file load benchmark to measure:
  - create/update/submit acceptance latency
  - accepted-to-published latency
  - projection refresh latency
  - accepted-to-visible latency for home and overlapping slices

Important decisions and learnings:

- `path_heads` stores tombstones instead of deleting rows for accepted deletes.
  This is required so a stale same-path update cannot pass while the delete is
  accepted but not yet root-published.
- The accepted path head is now the conflict boundary. The root/ref publisher
  still checks pending-row status and ref CAS, but it does not rediscover normal
  same-path conflicts.
- Under hot-file contention, faster acceptance increased retry pressure on the
  three path-head rows. That is expected: path CAS improves root/ref throughput
  and disjoint-write scaling, but same-path workloads still serialize at the
  touched path rows.
- The 300-worker benchmark improved accepted write throughput from the previous
  synchronous-root result of 24.66/s to 41.87/s on the same local Postgres setup.

Verification:

```bash
go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_HOT_WORKERS=12 GITSLICE_LOAD_HOT_OPERATIONS=12 GITSLICE_LOAD_PROJECTION_WORKERS=4 go test -count=1 -tags load ./tests/load -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=12 GITSLICE_LOAD_HOT_OPERATIONS=12 GITSLICE_LOAD_PROJECTION_WORKERS=4 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=300 GITSLICE_LOAD_HOT_OPERATIONS=300 GITSLICE_LOAD_HOT_MAX_ATTEMPTS=600 GITSLICE_LOAD_PROJECTION_WORKERS=16 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
```

300-worker async result:

```text
create/update/submit accept: operations=300 wall=7.166s throughput=41.87/s p50=4.739s p95=7.010s p99=7.120s
contention: successes=300 attempts=13904 conflicts=13604 conflict_rate=97.84%
accepted-to-published: p50=3.690s p95=6.159s p99=6.453s
home projection refresh: p50=758us p95=2.871s p99=2.992s
other projection refresh: p50=772us p95=389.299ms p99=408.879ms
home accepted-to-visible: p50=4.025s p95=6.558s p99=6.847s
other accepted-to-visible: p50=4.083s p95=6.617s p99=6.900s
```

## 2026-05-23: Object-Store Tree Nodes

Request:

- remove full snapshot-per-commit storage and use object storage for tree nodes;
  PostgreSQL should store only the hash/root pointer

Implemented:

- added `internal/treestore` for immutable content-addressed tree-node payloads
  stored under `trees/sha256/...` in the prototype filesystem object store
- removed the `commit_files` table from the MVP schema
- changed `commits.root_tree_id` to be the only durable commit-to-tree pointer in
  PostgreSQL
- changed repository reads (`GetFile`, `ListFiles`, path-base validation, and
  projection) to traverse object-store tree nodes from the commit root
- changed `PublishPending` to path-copy only changed tree nodes, create commit
  metadata with the resulting `root_tree_id`, and update the target ref with CAS
- wired the tree store through the single server binary before migrations so the
  initial empty root tree object exists before the initial commit is seeded

Important decisions and learnings:

- Tree-node writes are content-addressed and idempotent. The publisher can write
  them before the PostgreSQL transaction commits; if the transaction fails, the
  object-store nodes are unreachable and can be garbage-collected later.
- PostgreSQL remains the source of truth for reachability and current state.
  Object-store directory listing is not authoritative.
- The async path-head design remains unchanged. `path_heads` is still the
  conflict boundary; tree-node publication is the storage representation of the
  accepted commit state.
- This removes the O(total files in repo) write amplification from commit
  publication. A one-file update now rewrites the leaf's ancestor directory
  nodes plus one commit row, rather than copying every file row into
  `commit_files`.

Verification:

```bash
go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_HOT_WORKERS=12 GITSLICE_LOAD_HOT_OPERATIONS=12 GITSLICE_LOAD_PROJECTION_WORKERS=4 go test -count=1 -tags load ./tests/load -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=300 go test -count=1 -tags load ./tests/load -run TestLoadConcurrentDisjointSubmit -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_HOT_WORKERS=300 GITSLICE_LOAD_HOT_OPERATIONS=300 GITSLICE_LOAD_HOT_MAX_ATTEMPTS=600 GITSLICE_LOAD_PROJECTION_WORKERS=16 go test -count=1 -tags load ./tests/load -run TestLoadHotFilesCreateSubmitProjectionLatency -v
```

Benchmark results:

```text
concurrent_disjoint_submit operations=300 wall=748ms throughput=400.89/s p50=465ms p95=620ms p99=641ms

hot_files_create_update_submit_accept operations=300 wall=7.861s throughput=38.16/s p50=5.096s p95=7.682s p99=7.811s
hot_files_contention successes=300 attempts=14807 conflicts=14507 conflict_rate=97.97%
hot_files_accepted_to_published p50=3.471s p95=5.879s p99=6.158s
hot_files_home_projection_refresh p50=838us p95=2.184s p99=2.234s
hot_files_other_projection_refresh p50=900us p95=462ms p99=489ms
hot_files_home_submit_to_visible p50=3.779s p95=6.339s p99=6.588s
hot_files_other_submit_to_visible p50=3.826s p95=6.398s p99=6.645s
```

The hot-file benchmark remains dominated by path-head contention on only three
paths, so accepted throughput is not expected to improve materially there. The
main measured gain is that disjoint changes now publish without per-commit file
snapshot writes and can sustain roughly 400 CLI submits per second on the local
test setup.

## 2026-05-23: Service And Storage Struct Split

Request:

- replace the monolithic service implementation struct with per-service structs
- split the Postgres storage object into focused logic structs
- add targeted Postgres-backed storage tests

Implemented:

- replaced the single `service.Services` implementation with dedicated
  `FakeAccountService`, `RepositoryService`, `BlobService`, `SliceService`,
  `WorkspaceService`, and `ChangesetService` structs
- kept shared path diff validation in a small internal `diffValidator` helper
  used by workspace and changeset flows
- added repository read helpers so workspace hydration can use repository logic
  without depending on the repository gRPC handler object
- split `internal/postgres.Store` into lifecycle plus focused logic accessors:
  auth, blobs, repository, slices, and changesets
- kept compatibility wrapper methods on `Store` for callers such as the Git
  compatibility layer while new service code depends on narrower storage structs
- added Postgres-backed storage tests for:
  - publishing object-store tree nodes and reading files through `root_tree_id`
  - rejecting same-path submits through path-head CAS before root publish
  - accepting and publishing disjoint pending changesets in one batch

Verification:

```bash
go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
```

## 2026-05-23: Integrity Verifier And Production Future Work

Request:

- make the repo a stronger proof of concept for a large-scale monorepo system
- keep the POC on PostgreSQL plus filesystem object storage
- prove scalability and integrity
- add `future_work.md` for production work

Implemented:

- added a storage integrity verifier in `internal/postgres` that checks:
  - refs point at existing commits
  - commit ids recompute from canonical commit payloads
  - commit parents exist
  - reachable root tree objects exist and hash to their content-addressed ids
  - tree file entries reference existing blob rows with matching metadata
  - blob rows match filesystem object bytes by id, raw content hash, and size
  - path heads match the current accepted ref when no publish is pending
- added tree-object verification in `internal/treestore` so the verifier can
  traverse immutable tree nodes from a root tree id and detect missing or
  corrupt tree payloads
- fixed native object-id canonicalization so nil and empty tree/commit slices
  hash identically, and commit timestamps are normalized to UTC before hashing
- added Postgres-backed tests proving the verifier passes after publish and
  detects a missing filesystem blob object
- added the verifier to the hot-file load/projection test so a scale run ends
  with a native metadata plus filesystem-object integrity check
- added root `future_work.md` covering production storage, scalability,
  integrity, security, product completeness, and operations work

Important decisions and learnings:

- The integrity verifier intentionally treats PostgreSQL as the reachability
  source of truth and object-store directory listing as non-authoritative.
- Path heads may legitimately run ahead of the accepted ref while publish is
  pending, so the verifier only enforces path-head/current-ref equality when
  there are no pending publish rows.
- The first DB-backed integrity run exposed that object ids could vary based on
  empty slice representation and timestamp timezone formatting. Canonicalizing
  those inputs in `internal/objectid` makes commit and tree ids stable across
  storage round trips.

Verification:

```bash
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_HOT_WORKERS=12 GITSLICE_LOAD_HOT_OPERATIONS=12 GITSLICE_LOAD_HOT_MAX_ATTEMPTS=80 GITSLICE_LOAD_PROJECTION_WORKERS=4 go test -count=1 -tags load ./tests/load -v
```

Bounded load result:

```text
concurrent_disjoint_submit operations=8 wall=54.702958ms throughput=146.24/s p50=52.81425ms p95=53.591625ms p99=53.591625ms
same_path_submit_contention operations=8 wall=25.94375ms throughput=308.36/s p50=7.598833ms p95=8.043084ms p99=8.043084ms
repeated_status operations=32 wall=45.9465ms throughput=696.46/s p50=9.240542ms p95=20.643208ms p99=20.902375ms
hot_files_create_update_submit_accept operations=12 wall=140.116041ms throughput=85.64/s p50=77.477958ms p95=139.282084ms p99=139.282084ms
hot_files_contention successes=12 attempts=76 conflicts=64 conflict_rate=84.21%
integrity ref_count=1 commit_count=16 blob_count=79 tree_count=61 tree_file_count=42 path_head_count=3
```

## 2026-05-23: GitHub Repository Import CLI

Request:

- add CLI support to import a GitHub repository under a chosen Gitslice path
- support shallow import and deep import with every Git commit
- test listing and inspecting imported commits

Implemented:

- added `RepositoryService.ImportGitRepository`
  - accepts GitHub `owner/repo`, Git URLs, or local Git paths for tests
  - validates that the mount path is inside the authoring slice
  - clones shallow for `mode=shallow` and imports only `HEAD`
  - clones full history for `mode=deep` and imports commits in chronological
    order as native changesets
  - writes imported blobs through the object store and blob metadata path
  - submits through the existing changeset, path-head CAS, pending publish, and
    ref CAS flow rather than creating local commits in the CLI
- added `RepositoryService.ListCommits` for native commit listing by ref
- added CLI commands:
  - `gs repo import github <owner/repo-or-url> --mount <path> --slice <slice> --mode shallow`
  - `gs repo import github <owner/repo-or-url> --mount <path> --slice <slice> --mode deep`
  - `gs commit list --limit N`
  - `gs commit inspect <native-commit-id>`
- added functional tests that create a local Git repo, import it through the
  GitHub import command in shallow and deep modes, list native commits, inspect
  imported commits, and verify the final projected Git checkout contains the
  imported files

Important decisions and learnings:

- The CLI command is named for GitHub, but tests pass a local Git path through
  the same code path so CI does not depend on external network access.
- Deep import preserves one native commit per Git commit for linear histories by
  diffing each Git commit snapshot against the previous imported snapshot. Merge
  semantics can be made richer later, but the MVP creates a deterministic linear
  native history.
- Import is intentionally server-side. The CLI starts the operation and displays
  the Git-to-native commit mapping; the server owns validation, blob persistence,
  submit admission, and publication.

Verification:

```bash
go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -v
```

## 2026-05-23: Large GitHub Import Performance Fix

Request:

- fix the Linux-sized shallow GitHub import path after the benchmark showed it
  failed after about 24 minutes waiting for publish

Implemented:

- replaced per-file `git show <commit>:<path>` import reads with one
  `git cat-file --batch` process per snapshot
- batched treestore edit application so large sibling file imports rewrite each
  touched directory once instead of path-copying the tree once per file
- made filesystem object-store writes idempotent when the content-addressed
  target already exists
- made import publish waiting scale with changed file count instead of using a
  fixed 30-second timeout

Important learnings:

- The first `torvalds/linux` shallow import reached 93,703 path heads and
  93,064 blob rows, but failed because the final publish took longer than the
  import wait timeout.
- The old treestore path copied the root-to-file directory chain for every file
  edit, producing 918,429 filesystem objects and a 7.6 GB object store for one
  Linux shallow import.
- After batching, the same shallow import completed successfully in 96.908s and
  produced a 1.7 GB object store with 99,205 files.

Verification:

```bash
go test ./internal/treestore
go test ./service
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestGitHubImport' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-24: Functional Test Coverage Gaps

Request:

- add the missing functional coverage identified after reviewing the existing
  functional tests

Implemented:

- expanded HTTP gateway functional coverage beyond login/list slices to cover:
  unauthenticated and invalid-token rejection, CORS preflight, blob upload and
  status lookup, changeset create/update/submit, and polling a submitted
  changeset through the gateway
- added direct gRPC functional coverage for repository read APIs:
  `GetRef`, `GetCommit`, `ListDirectory`, `ResolvePath`, full file reads, and
  range file reads after a real CLI submit
- added slice definition update coverage, including stale
  `expected_definition_hash` conflict handling
- added changeset lifecycle coverage for submit idempotency, abandon, and
  rejected submit after abandon
- added workspace helper coverage for `GetWorkspaceState`, `HydratePaths`,
  `RecordWorkspaceOperation`, and invalid workspace ids
- expanded Git smart HTTP coverage to include unauthenticated clone rejection,
  authenticated clone, fetch after a new native submit, and push rejection
- fixed Git projection clone checkout by setting each bare projection repo's
  symbolic `HEAD` to `refs/heads/main` before pushing `main`

Important decisions and learnings:

- the new tests stay in the existing real-server functional harness so they
  exercise auth interceptors, service wiring, storage, gateway transcoding, and
  projection behavior together
- the Git unauthenticated clone assertion accepts several common Git stderr
  phrasings because clients can report the same 401 challenge differently
- running the real functional suite exposed that projection repos pushed
  `refs/heads/main` while bare repo `HEAD` still pointed at the default branch,
  causing clones to succeed without checking out files

Verification:

```bash
gofmt -w internal/gitcompat/projector.go tests/functional/cli_smoke_test.go
GITSLICE_TEST_DATABASE_URL=<local test database URL> go test -count=1 ./tests/functional -run 'Test(StaleDisjointUpdatePreservesFinalState|ConcurrentDisjointSubmitFinalProjection|GitCloneProjection)$' -v
GITSLICE_TEST_DATABASE_URL=<local test database URL> go test -count=1 ./tests/functional -v
GITSLICE_TEST_DATABASE_URL=<local test database URL> go test -count=1 ./internal/postgres -v
go test ./...
go build ./cmd/...
git diff --check
```

The default `go test ./...`, `go build ./cmd/...`, and `git diff --check`
gates passed. The real PostgreSQL functional and storage gates passed with a
local test database URL.

## 2026-05-24: Verified Auth Status CLI

Request:

- add a CLI command to check current sign-in status
- validate the local token with the server so a stale or revoked token is not
  reported as signed in

Implemented:

- added `AuthService.GetAuthStatus`, an authenticated RPC that returns the
  subject id from the server auth interceptor context
- registered `AuthService` in the gRPC server and grpc-gateway wiring
- added `gs auth status`, with text and JSON output that never prints the saved
  bearer token
- made `gs auth status` return `"signed_in": false` for missing config,
  incomplete config, and server-rejected tokens; other connection or server
  errors still fail because the status is unknown
- updated the CLI schema and design docs for the new command and RPC
- regenerated protobuf, gRPC, and grpc-gateway stubs from `proto/core/v1/*.proto`

Important decisions and learnings:

- `gs auth status` uses the server response as the source of truth for signed-in
  status; the local config is only the source of the server address and bearer
  token to validate.
- The status RPC is intentionally separate from `FakeAccountService` so fake dev
  login remains only the token-issuing MVP service.
- Full grpc-gateway regeneration refreshed stale generated repository gateway
  handlers for existing unbound repository RPCs while adding the new auth-status
  handler.

Verification:

```bash
make proto
gofmt -w internal/cli/cli.go internal/cli/cli_test.go server/gateway.go server/server.go service/auth.go service/service.go tests/functional/cli_smoke_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs auth status --json
```

## 2026-05-24: Workspace-Optional Server Shell

Request:

- make `gs shell` runnable from any local directory, not only from a Gitslice
  workspace

Implemented:

- changed `gs shell` to require only global auth config
- kept the existing slice-rooted shell behavior when `.gs/slice.json` is
  present
- added a global shell mode when no workspace is present; `/` is the global
  repository root and full server paths such as `/acme/payment/file.go` are
  interpreted directly
- relaxed repository read path handling for `ResolvePath` and `ListDirectory`
  so pseudo-directories like `/` and `/acme` can be browsed
- updated CLI help/schema text and design docs
- added functional coverage that seeds data through a workspace, then runs
  `gs shell` from an unrelated directory

Important decisions and learnings:

- Workspace metadata is now optional for the shell only; workspace status,
  changeset creation, and hydration still require `.gs` state.
- Existing workspace shell path semantics are preserved to avoid breaking
  users who expect `/` to mean the bound slice root.
- The server repository read APIs need to tolerate account-level directory
  paths for a global shell to navigate naturally from `/` to `/acme/payment`.

Verification:

```bash
gofmt -w internal/cli/cli.go service/repository.go tests/functional/cli_smoke_test.go
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestServerShell' -v
go test ./...
go build ./cmd/...
```

## 2026-05-24: Account And Auth Current-State Design Doc

Request:

- add a design document that describes the current account and authentication
  system

Implemented:

- added `design/12_account_auth.md`
- documented the implemented PostgreSQL account/auth tables, development seed
  fixture, fake login flow, 24-hour hashed-token sessions, auth-status RPC,
  gRPC and Git HTTP authentication paths, coarse membership authorization,
  subject propagation, invariants, and known gaps
- linked the new document from `design/08_mvp_implementation.md`

Important decisions and learnings:

- The document is intentionally current-state rather than aspirational. It calls
  out incomplete authorization surfaces such as repository/blob read APIs and
  the lack of role-specific enforcement.

Verification:

```bash
git diff --check HEAD
```

## 2026-05-24: Browser-Approved Signup Prototype

Request:

- add `gs auth signup --username=XXX`
- implement a device-style browser approval flow without a real identity
  provider
- add a simple web server under `web/`

Implemented:

- added `gs auth signup --username <name>`
- the CLI starts a temporary localhost callback listener, builds a `/signup`
  approval URL, opens the browser when possible, waits for the callback token,
  validates callback state, and stores the returned token in
  `~/.gitslice/config.json`
- added `web.NewHandler` with:
  - `GET /signup` approval page
  - `POST /signup/approve` token-issuing approval endpoint
- mounted the web signup handler on the existing HTTP listener next to the
  grpc-gateway
- added `AuthStore.SignupUser`, which creates or reuses a normalized user
  subject, creates or reuses a personal account, grants admin membership, and
  issues a 24-hour hashed-token session
- documented the signup flow in the CLI and account/auth design docs

Important decisions and learnings:

- The approval endpoint only redirects tokens to loopback callback URLs. This
  keeps the prototype from sending bearer tokens to arbitrary remote origins.
- Signup is intentionally separate from production identity. The web page is a
  local-development approval screen, not an OAuth or SSO substitute.
- Personal account slugs are derived from normalized usernames. Existing
  non-personal account slugs, such as `acme`, cannot be claimed through signup.

Verification:

```bash
gofmt -w internal/postgres/helpers.go internal/postgres/auth_store.go internal/cli/cli.go internal/cli/cli_test.go server/server.go web/signup.go web/signup_test.go tests/functional/cli_smoke_test.go
go test ./internal/cli ./web
go test ./internal/postgres
go test ./service ./server
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run 'TestSignupWebApproveIssuesToken' -v
go test ./...
go build ./cmd/...
git diff --check
```

Follow-up:

- changed the local development HTTP default from `127.0.0.1:8080` to
  `127.0.0.1:8082` in both `Makefile` and the CLI signup default because an
  existing local server commonly occupies `8080`; signup approval URLs should
  point at the server that hosts `/signup` by default.

## 2026-05-24: Default Personal Home Slice

Request:

- define the home-slice product shape before implementation
- create a default home slice when a user signs up
- ensure a personal user can only create files and folders under their home
  directory, for example `/nic`

Implemented:

- documented that personal signup creates `<username>/home`
- reserved `home` as the default personal slice slug
- documented that `<username>/home` includes the account root path
  `/<username>`, not a nested `/<username>/home` path
- documented custom personal slices as narrower views under the same account
  root
- updated signup storage so `AuthStore.SignupUser` creates or reuses the
  default `home` slice in the same transaction as subject, account,
  membership, and session creation
- extended the functional signup test to resolve `signup-user/home`, verify it
  includes `/signup-user`, accept an edit under `/signup-user`, and reject an
  edit under `/alice`

Important decisions and learnings:

- The default home slice is a slice named `home`, but its authorization and
  path scope are the whole personal account root.
- No separate write-path validator was needed for signup. Existing workspace
  diff validation enforces the slice `included_paths` once signup creates the
  right slice definition.
- Existing home slices are reused instead of overwritten, preserving future
  administrative edits to the default slice definition.

Verification:

```bash
gofmt -w internal/postgres/helpers.go internal/postgres/auth_store.go tests/functional/cli_smoke_test.go
go test ./internal/postgres ./service ./server ./web
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_local_dev?sslmode=disable go test -count=1 ./tests/functional -run TestSignupWebApproveIssuesToken -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-25: Changeset Workflow Commands And Server Diff

Request:

- fill out the missing changeset workflow commands
- add server-side changeset diff support

Implemented:

- added `ChangesetService.ListChangesets` and `ChangesetService.DiffChangeset`
  RPCs
- added a shared unified diff helper used by local workspace diff and
  server-side changeset diff
- added `gs diff` for local workspace diffs, plus `--name-only` and `--stat`
- added `gs cs show`, `gs cs explain`, `gs cs versions`/`patchsets`,
  `gs cs diff`, `gs cs list`, `gs cs abandon`, and id-accepting
  `gs cs status`/`submit`
- updated the CLI schema and the core API / CLI design docs for the new
  command and RPC surface
- added CLI and RPC e2e coverage for listing changesets and diffing both a
  patchset against its base and two patchsets against each other

Important decisions and learnings:

- Server-side diffs are changeset-scoped and select patchsets by id or patchset
  number. A single patchset diff compares to that patchset's base commit;
  `--from`/`--to` compares two patchsets.
- `gs cs list` stays slice-scoped. Inside a workspace it defaults to the bound
  slice; outside a workspace callers must pass `--slice`.
- `gs cs submit <id>` can submit a named changeset. Local workspace base
  snapshots are refreshed only when the submitted changeset is the workspace's
  current changeset.

Verification:

```bash
make proto
gofmt -w internal/cli/cli.go internal/postgres/changeset_store.go service/changeset.go service/service.go internal/diffutil/diff.go tests/cli/cli_smoke_test.go tests/rpc/slice_test.go
go test ./internal/diffutil ./internal/cli ./service ./tests/rpc ./tests/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestChangesetWorkflowCommandsAndServerDiff -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestChangesetServiceListAndDiff -v
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc -v
```

## 2026-05-25: CLI Context And Auth Recovery

Request:

- start applying GitHub CLI design learnings to `gs`, PR by PR

Implemented:

- added `gs context` to show resolved cwd, config path, server, auth state,
  nearest workspace, and active slice
- made `gs context` validate auth status without exposing bearer tokens
- converted unauthenticated RPC failures into stable CLI errors with recovery
  hints that point users to `gs auth status` and, when possible, a
  username-specific `gs auth signup --username <name>`
- documented context precedence and invalid-token recovery in the CLI design

Important decisions and learnings:

- Context is the right first CLI UX foundation because later formatting,
  config, RPC, and watch commands need users to understand which server,
  workspace, and slice a command will target.
- `gs context` reports the workspace found by walking up from the current
  directory, matching the subdirectory behavior required for workspace-aware
  commands.
- Invalid tokens are a common local-dev failure after server/database resets,
  so raw `Unauthenticated` RPC errors should become actionable CLI errors.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs context --json
```

## 2026-05-25: CLI Help Topics And Exit Codes

Request:

- continue applying GitHub CLI design learnings after merging the context/auth
  recovery PR

Implemented:

- added `gs help <topic>` support while preserving command help such as
  `gs help auth status`
- added first-class help topics for environment variables, formatting,
  exit codes, account-rooted paths, and slice semantics
- documented the baseline process exit code contract and made authentication
  failures return exit code 4 from the `gs` binary entrypoint
- exposed help topics through `gs schema`
- updated the CLI design with the help-topic and exit-code contract

Important decisions and learnings:

- Help topics are a low-risk way to make recurring concepts discoverable
  without adding new backend behavior.
- The help text documents only currently implemented formatting features. JQ,
  templates, and JSON field selection remain planned follow-up work.
- Authentication failures now follow the GitHub CLI-inspired convention of
  using a distinct exit code so scripts can separate auth recovery from general
  command failures.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs help environment
go run ./cmd/gs help exit-codes
```

## 2026-05-25: JSON Field Selection

Request:

- continue applying GitHub CLI design learnings with automation-friendly JSON
  output

Implemented:

- changed the global `--json` flag from a boolean alias into a backward
  compatible optional-value flag
- preserved existing `--json` behavior while adding top-level JSON projection
  through `--json=field,field`
- added shared JSON field selection for command outputs that already support
  JSON mode
- updated `gs help formatting`, `gs schema`, and the CLI design to document
  field selection
- added unit tests for selected output fields and unknown field rejection

Important decisions and learnings:

- The initial implementation selects only top-level fields. This matches the
  stable fields documented in `gs schema` and avoids inventing nested selector
  syntax before templates or JQ-style filters exist.
- The flag syntax uses `--json=field,field` so existing `--json` invocations
  remain unambiguous for commands with positional arguments.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs auth status --json=signed_in,server_addr
```

## 2026-05-25: Config Commands And Environment Aliases

Request:

- continue applying GitHub CLI design learnings by making local CLI
  configuration explicit

Implemented:

- added `gs config list`, `gs config get <key>`, and
  `gs config set server_addr <addr>`
- made config inspection redact bearer tokens and expose only `token_present`
- rejected direct token reads and auth-owned config writes with actionable
  errors
- added short `GS_*` aliases for server, web, gateway, HTTP gateway address,
  and client cache environment overrides while preserving existing
  `GITSLICE_*` names
- updated `gs help environment`, `gs schema`, and CLI design docs for config
  and environment behavior

Important decisions and learnings:

- The config surface should be intentionally narrow until multi-profile auth
  exists. Directly setting `server_addr` is useful and low risk; token and
  subject state remain owned by auth commands.
- `gs config list` and JSON output report only whether a token exists, never the
  token value itself.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs config list --json
go run ./cmd/gs help environment
```

## 2026-05-25: RPC Escape Hatch

Request:

- continue applying GitHub CLI design learnings by adding a diagnostic
  API/RPC escape hatch

Implemented:

- added `gs rpc list` to list generated core RPC methods from linked protobuf
  descriptors
- added `gs rpc call <service>/<method>` for unary generated core RPCs with a
  protojson request body
- supported saved-token calls by default plus `--server` and
  `--unauthenticated` overrides for local development diagnostics
- reused JSON field selection for RPC responses
- documented the RPC escape hatch and its unary-only scope in the CLI design

Important decisions and learnings:

- The server does not currently enable gRPC reflection, so the first generic
  RPC implementation uses generated descriptors linked into the CLI.
- The escape hatch intentionally rejects streaming RPCs; streaming workflows
  need dedicated command UX for progress, cancellation, and stable output.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go build ./cmd/...
git diff --check
go run ./cmd/gs rpc list --json
go run ./cmd/gs rpc call AuthService/GetAuthStatus --request '{}' --json=subject_id
```

## 2026-05-25: CLI Discovery Aliases And Workflow Examples

Request:

- continue applying GitHub CLI design learnings by improving command
  discoverability without changing existing command behavior

Implemented:

- added root help workflow examples that show signup, shell, `gs fs upload`,
  workspace init, status, changeset diff, and submit together
- added short or natural aliases for common top-level command groups:
  `workspace/ws`, `status/st`, `context/ctx`, `config/cfg`, `slice/slices`,
  `repo/repository`, and `commit/commits`
- updated `gs schema` so machine consumers can discover the canonical commands
  and their aliases
- updated CLI tests and CLI design docs for the alias and example contract

Important decisions and learnings:

- Canonical command names remain the primary documented spelling. Aliases are
  secondary affordances for frequent commands and singular/plural discovery, so
  scripts can keep using the explicit names.
- `gs fs` remains the advertised filesystem command; the older `gs file`
  spelling stays compatibility-only.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs help
go run ./cmd/gs cfg list --json=config_path
```

## 2026-05-25: Changeset Submit Watch Controls

Request:

- continue applying GitHub CLI design learnings by making long-running
  changeset publish waits explicit and resumable

Implemented:

- added `gs cs submit --no-watch` so scripts can stop after submit admission
  instead of waiting for async publish
- added `gs cs status --watch` and `--watch-timeout` so a pending changeset can
  be followed until it reaches `submitted`
- kept the existing default `gs cs submit` behavior of waiting for publish, and
  added progress status lines on stderr for text output
- updated `gs schema`, CLI design, and CLI e2e coverage for the new flags

Important decisions and learnings:

- Submit remains explicit and server authoritative. The new flags only control
  the client wait behavior after server admission; they do not bypass submit
  validation or publish polling.
- Workspace base snapshots are updated only after the CLI sees the submitted
  commit. `--no-watch` may return before that point, so users can resume with
  `gs cs status --watch`.

Verification:

```bash
gofmt -w internal/cli/cli.go tests/cli/cli_smoke_test.go
go test ./internal/cli
go test -count=1 ./tests/cli -run TestChangesetStatusWatchAfterNoWatchSubmit -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestChangesetStatusWatchAfterNoWatchSubmit -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-25: CLI Browser Handoff

Request:

- continue applying GitHub CLI design learnings by adding a lightweight web
  handoff command similar to `gh browse`

Implemented:

- added `gs browse [web-path]` with `--web-url` and `--print`
- reused `GS_WEB_URL` / `GITSLICE_WEB_URL` for the default web UI base URL
- made `--print` emit the resolved URL without launching a browser for scripts
  and tests
- updated `gs schema`, CLI help docs, and CLI unit tests for the URL builder

Important decisions and learnings:

- `gs browse` only constructs and opens URLs under the configured web UI base.
  It does not add new server APIs or claim that every designed web route is
  implemented in the current static app.
- Browser-open failures return a structured CLI error with a `--print`
  recovery hint.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs browse signup --web-url http://127.0.0.1:8082 --print
```

## 2026-05-25: CLI Version Command

Request:

- continue applying GitHub CLI design learnings by adding CLI self-inspection
  similar to `gh version`

Implemented:

- added `gs version` with human-readable text output
- added JSON output fields for `version`, `commit`, `build_date`,
  `go_version`, and `dirty`
- populated local build metadata from linker-injected variables first and Go
  build-info VCS settings when available
- updated `gs schema`, CLI design, and unit tests for the command

Important decisions and learnings:

- The command performs no server calls; it is safe in any directory and useful
  before auth or workspace setup.
- Local builds default to `version=dev`, while release automation can inject a
  concrete version using Go linker flags.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs version
go run ./cmd/gs version --json=version,go_version,dirty
```

## 2026-05-25: User-Defined CLI Aliases

Request:

- continue applying GitHub CLI design learnings by adding a local alias system
  similar to `gh alias`

Implemented:

- added `gs alias list`, `gs alias set <name> <command>`, and
  `gs alias delete <name>` with `delete` aliases `remove` and `rm`
- stored aliases in the existing user config file while preserving auth fields
  and redacting bearer tokens from config inspection
- added one-shot top-level alias expansion before Cobra command parsing, so
  aliases can still use normal flags, JSON output, validation, and errors
- rejected aliases that shadow built-in commands or built-in command aliases
- updated `gs schema`, CLI design, and unit tests for listing, setting,
  expansion, global-flag expansion, deletion, and reserved-name validation

Important decisions and learnings:

- Alias expansion is command-only and intentionally does not execute shell
  snippets. That keeps behavior portable and avoids turning config into an
  arbitrary command execution surface.
- Auth login/signup preserve configured aliases when rewriting server, token,
  and subject metadata.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
tmp_home=$(mktemp -d); gomodcache=$(go env GOMODCACHE); gocache=$(go env GOCACHE); HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs alias set who version && HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs who --json=version && HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs alias delete who; rc=$?; rm -rf "$tmp_home"; exit $rc
```

## 2026-05-25: Auth Logout Command

Request:

- continue applying GitHub CLI design learnings by completing the auth
  lifecycle with a logout command similar to `gh auth logout`

Implemented:

- added `gs auth logout` with text and JSON output
- clear saved bearer token and subject id without contacting the server
- preserve non-secret local config such as `server_addr` and user-defined
  aliases
- updated `gs schema`, CLI design, and unit tests for logout behavior

Important decisions and learnings:

- Logout is intentionally local-only in the prototype because the fake account
  service has no token revocation endpoint.
- Keeping `server_addr` avoids forcing the user to remember the local dev
  server address before the next login.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-25: Template Output Formatting

Request:

- continue applying GitHub CLI design learnings by adding template formatting
  similar to `gh --template`

Implemented:

- added global `--template <template>` support for commands that expose
  structured output
- templates execute against JSON-shaped field names, so field names match
  `gs schema` and `--json` output
- `--template` can be combined with `--json=field,field` to project top-level
  fields before formatting
- added a `json` template helper for nested arrays and objects
- enabled JSON-shaped stderr errors for template parse and execution failures
- updated `gs help formatting`, `gs schema`, CLI design docs, and unit tests

Important decisions and learnings:

- Template execution uses Go `text/template` with `missingkey=error` so scripts
  fail clearly when a field name is stale or misspelled.
- The template data is round-tripped through JSON before execution to keep the
  template surface aligned with documented snake_case machine-output fields
  rather than Go struct field names.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
tmp_home=$(mktemp -d)
trap 'rm -rf "$tmp_home"' EXIT
gomodcache=$(go env GOMODCACHE)
gocache=$(go env GOCACHE)
HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs auth status --template '{{.signed_in}} {{.reason}}'
```

## 2026-05-25: Auth Token Command

Request:

- continue applying GitHub CLI design learnings by adding an explicit
  secret-bearing auth token command similar to `gh auth token`

Implemented:

- added `gs auth token` to print the saved bearer token only after validating it
  with `AuthService.GetAuthStatus`
- kept `gs config get token` blocked so generic config inspection remains
  non-secret by default
- added JSON/template-compatible output for `gs auth token` with `token`,
  `server_addr`, and server-confirmed `subject_id`
- return a stable `invalid_token` user error without printing the token when
  the saved token is rejected by the server
- updated CLI schema, CLI design, account/auth design, and unit tests

Important decisions and learnings:

- Token retrieval is intentionally explicit. `gs auth status` remains the
  default human and diagnostic command because it never exposes the bearer
  token.
- The command validates against the server before printing so stale local config
  after a database reset cannot silently hand an invalid token to scripts.
- Logout remains local-only in the MVP; the account/auth current-state document
  now records that server-side session revocation is still a gap.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs schema --jq '.global_flags[] | select(.name == "--jq") | .description'
tmp_home=$(mktemp -d)
trap 'rm -rf "$tmp_home"' EXIT
gomodcache=$(go env GOMODCACHE)
gocache=$(go env GOCACHE)
set +e
output=$(HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs auth token --json 2>&1)
rc=$?
set -e
test "$rc" -eq 1
printf '%s\n' "$output" | rg '"code": "not_logged_in"'
```

## 2026-05-25: JQ Output Filtering

Request:

- continue applying GitHub CLI design learnings by adding jq-style structured
  output filtering similar to `gh --jq`

Implemented:

- added global `--jq <expr>` for commands that expose structured output
- evaluate jq expressions against the same JSON-shaped fields used by
  `--json` and `--template`
- allow `--jq` to compose with `--json=field,field` so top-level projection can
  happen before jq filtering
- print string, number, boolean, and null jq results as raw scalar lines, and
  print object or array results as JSON
- reject `--jq` and `--template` together to keep formatting behavior
  unambiguous
- updated `gs help formatting`, `gs schema`, CLI design docs, and unit tests

Important decisions and learnings:

- The implementation uses `github.com/itchyny/gojq` rather than inventing a
  partial selector language. It is pinned to `v0.12.17`, which keeps the module
  on the existing Go 1.22 baseline.
- `--jq` shares the same JSON-shaped data conversion as templates so scripts
  see documented snake_case fields rather than Go struct names.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
tmp_home=$(mktemp -d)
trap 'rm -rf "$tmp_home"' EXIT
gomodcache=$(go env GOMODCACHE)
gocache=$(go env GOCACHE)
HOME="$tmp_home" GOMODCACHE="$gomodcache" GOCACHE="$gocache" go run ./cmd/gs auth status --jq .reason
```

## 2026-05-25: Completion Command Discoverability

Request:

- finish the gh-inspired CLI polish series by making the existing shell
  completion command part of the documented command contract

Implemented:

- added `gs completion <shell>` to `gs schema`
- documented supported shell completion commands in the CLI design
- added schema test coverage so completion remains discoverable

Important decisions and learnings:

- Cobra already provides the completion command implementation. This change
  intentionally avoids wrapping or replacing that behavior; it only makes the
  generated command visible in the same machine-readable contract as the rest
  of the CLI.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
go run ./cmd/gs schema --jq '.commands[] | select(.use == "gs completion <shell>") | .summary'
```

## 2026-05-25: Interactive Shell Tab Completion

Request:

- make Tab autocomplete work inside `gs shell`

Implemented:

- added a TTY-only line editor for `gs shell` with in-session history and Tab
  completion
- kept the existing scanner loop for piped input, tests, `--quiet`, and dumb
  terminals so scripted output remains stable
- added command completion for the interactive shell commands and server-path
  completion for path-taking arguments
- factored shell directory listing into a shared helper so completion follows
  the same synthetic home directory and custom-slice projection rules as `ls`
  and `cd`
- documented the interactive completion behavior in the CLI design

Important decisions and learnings:

- Completion intentionally asks the server for visible directory entries at the
  current commit instead of caching aggressively. Shell mutations advance the
  shell commit, and fresh RPC completion avoids stale suggestions.
- Custom slices remain account-rooted in completion. A slice that includes
  `/nic4/tests` completes `nic4/` at `/` and `nic4/tests/` beneath it, matching
  the projection model already used by listings.
- The line editor prompt is rendered without ANSI escape sequences because the
  editor validates prompt control characters; the existing colored header and
  command output remain controlled by the normal color settings.

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go
go test ./internal/cli
go mod tidy
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-25: File Identity And Move History Design

Request:

- document how Gitslice should detect file moves and preserve commit history
  when files or directories move

Implemented:

- added a dedicated file identity and move-history design document
- cross-linked the design from architecture, storage, API, CLI, and indexing
  docs
- documented stable account-scoped entity ids, explicit move events, exact
  delete/add inference, similarity inference, directory move handling, sharding
  considerations, migration steps, and test coverage expectations

Important decisions and learnings:

- paths should remain canonical locations, not durable object identity
- stable file and directory entity ids should be the source of truth for
  history continuity across moves
- explicit native rename operations should be authoritative; inferred moves are
  fallback metadata and must record source and ambiguity
- random opaque entity ids are preferable to path-derived ids for sharding, but
  the account boundary remains the primary ownership and authorization scope

Verification:

```bash
git diff --check
go test ./...
go build ./cmd/...
```

## 2026-05-26: Indexed Commit History Filters

Request:

- make directory/file commit history efficient with a better index
- ensure the list-commits API supports custom slices, including slices created
  after relevant commits already exist

Implemented:

- added `commit_changed_paths` as the operational path-history index keyed by
  target ref, commit id, path, change kind, and committed time
- populated the index during publish and backfilled it from existing commit
  changed-path payloads in migration
- extended `RepositoryService.ListCommits` with optional `path` and `slice`
  filters; slice filtering resolves the slice's current included paths and
  queries the index rather than relying on commit-time coverage
- added opaque cursor pagination to `RepositoryService.ListCommits` and
  `gs commit list --page-token`
- extended `gs commit list` with `[path]`, `--path`, `--slice`, and
  `--page-token`
- fixed server-side slice directory projection for home slices whose included
  path is an account root such as `/nic`
- documented the API, storage index, CLI behavior, and slice-history rule

Important decisions and learnings:

- Slice history remains a projection of the current slice definition over the
  global commit graph. A custom slice can therefore show history for paths that
  existed before the slice was created.
- Combining `path` and `slice` is an intersection, not a union. If the requested
  path is outside the slice's included prefixes, the result is empty.
- Filtered commit-history pagination uses the indexed `(committed_at,
  commit_id)` ordering. Unfiltered history still follows the ref's first-parent
  chain and uses the same opaque token shape.
- RPC coverage now exercises the consistency invariant for a personal custom
  slice publish: the custom slice sees the submitted commit, the prior home
  commit does not, and when home observes the latest ref the directory entry and
  file content are visible together.
- CLI bare slice refs still resolve against the signed-in account. Org slices
  should be passed as `account/slice`, such as `acme/docs`.

Verification:

```bash
gofmt -w internal/postgres/repository_store.go internal/postgres/changeset_store.go service/repository.go internal/cli/cli.go internal/cli/cli_test.go tests/cli/cli_smoke_test.go tests/rpc/rpc_custom_slice_test.go
go test ./internal/postgres ./service ./internal/cli ./tests/rpc ./tests/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestRPCListCommitsSupportsPathAndCustomSlice -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestGitHubImportDeepListAndInspectCommits -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestRPCCustomSlicePublishIsConsistentWhenHomeObserves -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc ./tests/cli -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-26: Entity-Aware Move-Following Commit History

Request:

- implement move-preserving commit history with comprehensive RPC and CLI e2e
  tests

Implemented:

- added optional `ListCommitsRequest.follow_moves`, defaulting path history to
  move-following behavior while preserving literal path history with
  `follow_moves = false`
- added entity-history metadata tables for stable file/directory identity,
  current path-to-entity resolution, and per-commit entity changes
- populated entity history during publish for adds, modifications, deletes,
  explicit renames, directory renames, and unambiguous exact delete/add moves
- made path-filtered commit listing follow entity lineage and ancestor
  directory move events when enabled
- added `gs commit list --no-follow-moves`
- added RPC e2e coverage for explicit file moves, exact inferred moves,
  ancestor directory moves, custom-slice move history, ambiguous exact matches,
  and delete/recreate at the same path
- added CLI e2e coverage for `gs fs mv` history with and without
  `--no-follow-moves`

Important decisions and learnings:

- explicit native rename operations remain authoritative lineage
- exact delete/add move inference is intentionally conservative and skipped
  when one-to-many or many-to-one content matches would be ambiguous
- delete/recreate at the same path creates a new entity, so default
  move-following history does not attach the prior deleted entity
- directory moves update current descendant path mappings but record one
  directory move event; file history includes ancestor directory entities so it
  can show the directory move without expanding every child into a change row

Verification:

```bash
gofmt -w internal/postgres/repository_store.go internal/postgres/changeset_store.go service/repository.go internal/cli/cli.go tests/rpc/commit_history_test.go tests/cli/cli_smoke_test.go
go test ./internal/postgres ./service ./internal/cli ./tests/rpc ./tests/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run 'TestRPCCommitHistory' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run 'TestCLIFileAndShellMutationsStayInHome|TestGitHubImportDeepListAndInspectCommits' -v
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc ./tests/cli -v
```

## 2026-05-30: Commit Short-ID UX Implementation

Request:

- implement the commit short-id UX and resolution design, and add color to
  human-readable CLI output

Implemented:

- added `RepositoryService.ResolveCommit` to the protobuf API and generated
  Go/gRPC/grpc-gateway bindings
- added a PostgreSQL `commits.id text_pattern_ops` prefix index and repository
  storage methods that resolve commit-id prefixes within the same ref, path,
  slice, and move-following filters used by `ListCommits`
- added the in-memory storage implementation for the same prefix-resolution
  interface so service tests keep exercising the storage abstraction
- added server-side validation for accepted commit id input forms:
  `sha256:<full>`, `sha256:<prefix>`, and bare hex prefixes with an 8 hex
  character minimum
- added `gs log`, `gs show`, and commit-aware `gs diff <commit> [commit]`
  support; human log output now shows 12-character bare hex short ids by
  default, while JSON includes both `id` and `short_id`
- removed the old `gs commit list` and `gs commit inspect` compatibility
  commands after adding `gs log` and `gs show`, so the CLI has only one
  advertised commit-history workflow
- added top-level `gs init <slice|account/slice>` as the canonical workspace
  initialization command and hid `gs workspace init` from help/schema output
- added terminal color for human commit ids, paths, shell/diff labels, and
  unified diff additions/deletions while preserving `--no-color`, `NO_COLOR`,
  and machine-readable output behavior

Important decisions and learnings:

- prefix resolution is authoritative on the server, not in the CLI; the CLI
  calls `ResolveCommit` before `show` and commit diff
- default `gs log` scope follows the documented resolution order: explicit
  `--slice`, nearest workspace slice, then signed-in personal home slice;
  `--all` is the explicit broad-history escape hatch
- commit diff is client-side for now and reads changed paths from the resolved
  commit plus file contents from the repository service; broader server-side
  commit diff indexing can replace this later without changing the CLI shape

Verification:

```bash
make proto
gofmt -w internal/cli/cli.go internal/postgres/repository_store.go internal/storage/interfaces.go internal/storage/memory/store.go service/repository.go tests/rpc/rpc_custom_slice_test.go tests/cli/cli_smoke_test.go
go test ./internal/cli ./service ./internal/postgres ./internal/storage/memory
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestRPCListCommitsSupportsPathAndCustomSlice -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestGitHubImportDeepListAndInspectCommits -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-30: Commit Short-ID UX and Resolution Design

Request:

- design how `gs commit list` should display short commit ids and how short
  commit id inputs should resolve to full native commit ids

Implemented:

- merged the commit short-id design into existing source-of-truth documents:
  storage identity in [02_storage.md](02_storage.md), API shape in
  [03_core_api.md](03_core_api.md), CLI behavior in
  [04_cli_design.md](04_cli_design.md), database/index strategy in
  [06_indexing.md](06_indexing.md), auth/privacy constraints in
  [12_account_auth.md](12_account_auth.md), and move-following interaction in
  [13_file_identity_and_move_history.md](13_file_identity_and_move_history.md)
- removed the standalone draft so the design stays folded into the relevant
  existing documents
- refined the CLI design so Git-familiar top-level commands are canonical
  replacements, not permanent aliases: `gs log` replaces `gs commit list`,
  `gs show` replaces `gs commit inspect`, commit diff moves under `gs diff`,
  `gs init` replaces `gs workspace init`, and `gs import github` replaces
  `gs repo import github`
- expanded the `gs log` UX design with default slice/home/all scope resolution,
  Git-style `-- <path>` handling, compact and medium text formats, pagination
  hints, JSON response shape, follow-move semantics, and explicit differences
  from Git

Important decisions and learnings:

- full `sha256:<64hex>` ids remain canonical storage and API identities, while
  human list views should default to short ids
- short ids should resolve server-side, not only in the CLI, so account
  membership, target ref, path filters, slice projection, and move-following
  history are applied consistently
- prefix resolution should reuse the existing `commits` table plus
  `commit_changed_paths` and entity-history indexes; a small
  `commits(id text_pattern_ops)` index is enough for the first implementation
- ambiguity must be computed only within the caller's visible scope so
  unauthorized commits do not leak through error messages
- compatibility commands should be hidden and later removed after canonical
  commands exist, rather than keeping duplicate command groups in root help
- `gs log` should feel like `git log` in a workspace by defaulting to the
  workspace slice, while still using canonical account-rooted paths and native
  published commits under the hood

Verification:

```bash
git diff --check
```

## 2026-06-01: Workspace Sync Implementation

Request:

- implement the workspace sync behavior described in the sync-conflict design
  PR and push the implementation back to that PR branch

Decisions:

- added `gs sync` and `gs workspace sync` as real CLI commands
- implemented sync as a three-way workspace merge over the previous base
  snapshot, current local files, and latest remote slice projection
- clean remote-only changes update the workspace and local base snapshot;
  local-only changes are preserved across the new base
- active draft changesets receive a new `sync` patchset after syncing, using the
  latest remote commit as the patchset base
- conflicting paths are recorded in `.gs/conflicts.json`, materialized with text
  conflict markers when possible, and sent to the server as patchset conflict
  metadata
- submit now rejects patchsets with unresolved conflict metadata; `gs cs update`
  clears local conflict state after markers are resolved and creates the next
  normal patchset

Verification:

```bash
make proto
gofmt -w internal/cli/cli.go internal/cli/cli_test.go service/changeset.go service/memory_service_test.go internal/postgres/changeset_store.go internal/storage/memory/store.go tests/cli/cli_smoke_test.go
go test ./service ./internal/postgres ./internal/storage/...
go test ./internal/cli
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 ./tests/cli -run TestWorkspaceSync -v
GOCACHE=/tmp/gocache go test ./...
GOCACHE=/tmp/gocache go build ./cmd/...
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 ./tests/cli ./tests/rpc -v
git diff --check
```

## 2026-06-01: Workspace Sync Merge Strategies

Request:

- support sync merge strategies and make line-level text auto-merge the default

Decisions:

- added `gs sync --merge line|manual|ours|theirs` and the same flag on
  `gs workspace sync`
- made `line` the default because it preserves the normal sync workflow for
  non-overlapping text edits while falling back to explicit conflicts when
  edits overlap, files are binary, modes differ, or a side deletes the file
- kept `manual` as the previous conflict-first behavior for users or agents
  that want to inspect every divergent same-path edit
- added `ours` and `theirs` for explicit local-side or remote-side resolution
  during sync
- recorded merged paths and the selected merge strategy in structured sync
  output

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go tests/cli/cli_smoke_test.go
GOCACHE=/tmp/gocache go test ./internal/cli
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 ./tests/cli -run 'TestWorkspaceSync(LineMerges|Records|Rebases|Updates)' -v
GOCACHE=/tmp/gocache go test ./...
GOCACHE=/tmp/gocache go build ./cmd/...
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 ./tests/cli ./tests/rpc -v
git diff --check
```

## 2026-06-01: Nearest-Base Patchset Diff Boundary

Request:

- document that Gitslice only needs to diff a patchset against its nearest base
  for the sync/conflict MVP, not arbitrary snapshot-to-snapshot comparisons

Decisions:

- made nearest-base diff the canonical patchset review surface:
  `patchset.base_commit_id -> patchset.file_edits`
- documented that sync patchsets after a base transition diff against the new
  synced base, so remote-only changes from the old base to the new base remain
  part of base history rather than the sync patchset overlay
- kept `from_patchset`/`to_patchset` documented as a review convenience, not a
  complete arbitrary snapshot diff contract across different base commits

Verification:

```bash
git diff --check
```

## 2026-06-06: Two-Slice Same-File Append Load Test

Request:

- test two clients concurrently editing the same file through two slices with
  1000 edits and verify final file integrity

Decisions:

- added a load-tag test that uses two independent gRPC clients authenticated as
  the same account
- the clients write through `acme/payment` and `acme/backend`, which both cover
  `/acme/payment/shared`
- each operation performs a read/modify/write append against the latest
  published ref and retries expected same-path conflicts until accepted
- final verification checks that the shared file contains exactly one line for
  every requested operation, then verifies both slice projections and runs the
  PostgreSQL/object-store integrity checker

Verification:

```bash
gofmt -w tests/load/load_test.go
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 -tags load ./tests/load -run TestLoadTwoSliceConcurrentSameFileAppendIntegrity -v
```

## 2026-06-07: CI-Friendly Two-Slice Load Default

Request:

- reduce the CI runtime impact of the two-slice same-file load test

Decisions:

- reduced the default operation count for
  `TestLoadTwoSliceConcurrentSameFileAppendIntegrity` from 1000 to 100
- wired `GITSLICE_LOAD_TWO_SLICE_EDITS=100` into the GitHub load workflow and
  `make load`
- kept the full 1000-edit stress case available with
  `GITSLICE_LOAD_TWO_SLICE_EDITS=1000`

Verification:

```bash
gofmt -w tests/load/load_test.go
set -a; . ./.env.local; set +a; GOCACHE=/tmp/gocache go test -count=1 -tags load ./tests/load -run TestLoadTwoSliceConcurrentSameFileAppendIntegrity -v
git diff --check
```

## 2026-05-26: Multi-User RPC Load Simulation

Request:

- run a realistic load/simulation test with multiple users against the RPC
  endpoint, find bugs, and fix them

Implemented:

- added `TestLoadRPCMultiUserPersonalAccounts` under `tests/load`
- the load test signs up many users through `FakeAccountService.ApproveSignup`,
  verifies each personal home slice, seeds each home with a project directory,
  creates an account-owned custom slice, checks cross-account isolation, writes
  files through the custom slice, verifies `ReadFile`, `ListDirectory`, and
  slice-scoped `ListCommits`, then runs storage integrity verification
- changed custom-slice directory projection to walk projected tree entries
  instead of only projected files, preserving empty directories in projected
  `ListDirectory` responses
- fixed directory path-head refresh during publish so directory fingerprints
  are updated to the actual committed tree after file changes below them
- updated integrity verification to understand both file and directory
  path-head rows
- added a non-load PostgreSQL regression test for repeated `mkdir` on an
  existing directory after a file was created below it

Important decisions and learnings:

- the multi-user RPC simulation first exposed that custom slice projections hid
  empty directories because the projection was built from `ListFiles`
- after fixing projection, the same simulation exposed a stale directory
  path-head bug: a submitted `mkdir` reserved the directory as empty, but
  publish did not refresh the directory fingerprint after adding children
- path-head refresh now includes changed paths and their ancestors after each
  published commit; deleted paths update matching descendant path-head rows as
  deleted to avoid stale subtree heads

Verification:

```bash
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_RPC_USERS=6 GITSLICE_LOAD_RPC_OPS_PER_USER=3 go test -count=1 -tags load ./tests/load -run TestLoadRPCMultiUserPersonalAccounts -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres -run 'TestStorageRefreshesDirectoryPathHeadsAfterPublish|TestStorageIntegrityVerifierPassesAfterPublish' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_RPC_USERS=16 GITSLICE_LOAD_RPC_OPS_PER_USER=5 go test -count=1 -tags load ./tests/load -run TestLoadRPCMultiUserPersonalAccounts -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres ./tests/rpc ./tests/cli -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_RPC_USERS=8 GITSLICE_LOAD_RPC_OPS_PER_USER=4 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-26: Collation-Stable History Prefix Filters

Request:

- fix PostgreSQL e2e CI failure in custom-slice commit history

Implemented:

- replaced lexicographic prefix bounds like `path >= prefix || '/'` and
  `path < prefix || '0'` with explicit prefix comparisons
- applied the same collation-stable predicate to current entity path scans,
  recursive entity deletes, and directory move updates

Important decisions and learnings:

- GitHub Actions exposed a database collation difference where the previous
  `/` to `0` lexical range could miss descendants even though it passed
  locally. Prefix checks must not rely on locale-specific text ordering.

Verification:

```bash
gofmt -w internal/postgres/repository_store.go internal/postgres/changeset_store.go
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestRPCListCommitsSupportsPathAndCustomSlice -v
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc ./tests/cli -v
```

## 2026-05-26: Storage Interfaces for Service Unit Tests

Request:

- introduce storage interfaces for PostgreSQL storage implementations so
  services can be unit-tested against in-memory storage

Implemented:

- added `internal/storage` capability interfaces for auth, blob metadata,
  changesets, repository reads/history, and slices
- moved shared storage errors, type shapes, constants, and entry fingerprint
  helpers behind the storage boundary
- kept `internal/postgres` as the production implementation by aliasing shared
  types/errors and adding compile-time interface assertions
- refactored gRPC services, server auth/publisher wiring, and the Git
  projection layer to depend on storage interfaces instead of concrete
  PostgreSQL store structs
- added `internal/storage/memory`, a shared in-memory implementation of the
  metadata interfaces plus an in-memory object store for service tests
- added service unit tests that exercise signup/auth, blob upload/status,
  slice validation, workspace state, changeset validation/submission/publish,
  repository reads, and directory listing through the in-memory implementation

Important decisions and learnings:

- the in-memory implementation mirrors PostgreSQL's separate store objects
  rather than using one monolithic struct, because stores intentionally share
  method names such as `Create`, `Get`, and `List` with different signatures
- services should continue using high-level capability interfaces; SQL
  migrations, transaction details, and PostgreSQL-only helpers stay inside
  `internal/postgres`

Verification:

```bash
gofmt -w internal/storage/*.go internal/storage/memory/*.go internal/postgres/errors.go internal/postgres/types.go internal/postgres/repository_store.go internal/postgres/interfaces.go service/*.go server/server.go server/publisher.go internal/gitcompat/*.go service/memory_service_test.go design/02_storage.md design/10_execution_log.md
go test ./internal/gitcompat ./internal/storage/... ./service ./server ./internal/postgres
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc ./tests/cli -v
```

## 2026-05-26: Auth Boundary Doc Audit and Functional Tests

Request:

- check inconsistencies between design docs and implementation, then add
  missing critical functional tests

Implemented:

- tightened `ChangesetService` authorization so `GetChangeset`,
  `DiffChangeset`, `UpdateChangeset`, `SubmitChangeset`, and
  `AbandonChangeset` all require membership in the changeset's authoring
  account
- added RPC functional coverage for unauthenticated/public method boundaries:
  fake login, fake signup approval, and health remain public, while normal core
  services reject unauthenticated requests
- added RPC functional coverage proving a signed-up non-member cannot resolve
  or list another account's slices, use slice-scoped repository reads/history,
  import into another account's slice, or mutate another account's changeset
- added CLI functional coverage that workspace initialization writes only
  current workspace metadata under `.gs/` and does not store the bearer token in
  workspace metadata
- updated the CLI design doc to reflect the current command groups, workspace
  metadata files, and implemented workspace subcommands
- updated the auth current-state doc to list `ApproveSignup` as public and to
  describe the enforced changeset membership boundary

Important decisions and learnings:

- the previous implementation protected changeset create/list/diff but left
  update, submit, and abandon as authenticated-only paths; this contradicted
  the documented account-membership boundary for changeset writes
- changeset read access through `GetChangeset` is now aligned with list/diff by
  requiring membership in the authoring account, avoiding path and metadata
  leakage for known changeset ids
- workspace auth state remains user-global config, not workspace metadata; the
  docs now describe the actual `.gs/slice.json`, `.gs/state.json`, and
  `.gs/base_snapshot.json` layout

Verification:

```bash
gofmt -w service/changeset.go tests/rpc/slice_test.go tests/cli/cli_smoke_test.go
go test ./service ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run 'TestRPCAuthenticationBoundary|TestRPCAccountMembershipProtectsChangesetWritesAndSliceScopes' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestWorkspaceInitMaterializesCanonicalLayoutAndRequiresEmptyDirectory -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc ./tests/cli -v
```

## 2026-05-26: Large Directory, Large File, and History Load Hardening

Request:

- add broader load coverage for large directories, large files, and large
  numbers of commits, and use it to find as many bugs as possible

Implemented:

- added load tests for:
  - paginated listing of large directories through both global repository reads
    and custom-slice projections
  - large binary upload, commit, full read, and ranged read
  - many sequential commits plus path/slice-scoped commit-history pagination
- added `ListDirectory` server-side pagination with cursor support, and updated
  CLI directory callers to follow all pages
- raised unary gRPC send/receive limits for the server, HTTP gateway upstream
  dial, CLI dial, and load-test clients to support larger file payloads
- extended CLI and test publish waits for large mutation batches so successful
  large publishes are not reported as client-side timeouts
- reduced PostgreSQL path-head refresh work during publish by refreshing only
  paths that still need recomputation after patchset validation/reservation
- added a fast path for custom-slice directory listing when the requested
  directory is already contained by a slice included path
- added coverage for large directory rename integrity so subtree path heads are
  verified after moving a directory with many descendants
- rejected negative `ReadFile` offsets and lengths at the repository service
  boundary
- fixed CLI upload test tree-count verification to follow directory pagination
  when a remote directory has more than one page of children

Important bugs and learnings:

- `ListDirectory` accepted pagination fields but returned the full result set
  and never advanced `next_cursor`; large directories would force clients to
  consume one unbounded response
- CLI file, shell, and workspace hydration paths assumed one directory page, so
  they would silently miss entries once server-side pagination was enforced
- larger file reads/writes could hit default unary gRPC message limits unless
  the limit was applied consistently on server, gateway, CLI, and test clients
- a 5,000-file publish initially stayed `pending_publish` past the old timeout;
  the main server-side cost was redundant path-head refresh for every changed
  file even though file path heads had already been reserved during submit
- projected custom-slice directory pagination originally rebuilt the full
  projection on every page, making large projected listings much slower than
  global listings
- directory rename publish refreshed the moved directory path but not descendant
  path heads under the new prefix, leaving integrity findings for the moved
  subtree
- a 64 MiB file payload exceeded a 64 MiB unary RPC cap after protobuf framing;
  the shared unary limit now leaves headroom for exact 64 MiB file payloads
- an 11,000-entry directory publish completed successfully but needed about
  2m36s, so the publish wait formula was too aggressive for larger mutation
  batches
- negative `ReadFile` ranges were not rejected consistently by all object-store
  implementations; validation now happens before calling the object store

Verification:

```bash
gofmt -w internal/rpclimits/limits.go server/server.go server/gateway.go internal/cli/cli.go service/repository.go service/memory_service_test.go internal/postgres/changeset_store.go internal/postgres/store_test.go tests/load/load_test.go tests/cli/cli_smoke_test.go
go test ./service -run 'TestRepositoryReadFileRejectsNegativeRange|TestRepositoryListDirectoryPaginationUsesCursor' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres -run 'TestStorageRefreshesRenamedDirectoryDescendantPathHeads|TestStorageRefreshesDirectoryPathHeadsAfterPublish|TestStorageIntegrityVerifierPassesAfterPublish' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres ./tests/rpc ./tests/cli -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_RPC_USERS=8 GITSLICE_LOAD_RPC_OPS_PER_USER=4 GITSLICE_LOAD_LARGE_DIR_FILES=800 GITSLICE_LOAD_LARGE_DIR_EMPTY_DIRS=100 GITSLICE_LOAD_MANY_COMMITS=80 GITSLICE_LOAD_MANY_COMMITS_PAGE_SIZE=23 GITSLICE_LOAD_LARGE_FILE_BYTES=8388608 go test -count=1 -tags load ./tests/load -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_LARGE_DIR_FILES=5000 GITSLICE_LOAD_LARGE_DIR_EMPTY_DIRS=500 GITSLICE_LOAD_LARGE_DIR_PAGE_SIZE=251 go test -count=1 -tags load ./tests/load -run TestLoadLargeDirectoryPaginationAndProjection -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_LARGE_DIR_FILES=10000 GITSLICE_LOAD_LARGE_DIR_EMPTY_DIRS=1000 GITSLICE_LOAD_LARGE_DIR_PAGE_SIZE=499 go test -count=1 -tags load ./tests/load -run TestLoadLargeDirectoryPaginationAndProjection -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_RENAME_DIR_FILES=800 GITSLICE_LOAD_RENAME_DIR_EMPTY_DIRS=100 go test -count=1 -tags load ./tests/load -run TestLoadLargeDirectoryRenameIntegrity -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_LARGE_FILE_BYTES=50331648 go test -count=1 -tags load ./tests/load -run TestLoadLargeFileUploadCommitAndRead -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_LARGE_FILE_BYTES=67108864 go test -count=1 -tags load ./tests/load -run TestLoadLargeFileUploadCommitAndRead -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_MANY_COMMITS=1000 GITSLICE_LOAD_MANY_COMMITS_PAGE_SIZE=113 go test -count=1 -tags load ./tests/load -run TestLoadManySequentialCommitsAndHistoryPagination -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_UPLOAD_TEST_FILES=5000 go test -count=1 ./tests/cli -run TestCLIUploadLargeDirectory -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_UPLOAD_TEST_FILES=10000 go test -count=1 ./tests/cli -run TestCLIUploadLargeDirectory -v
```

Observed stress results:

- 5,000 files plus 500 empty directories published in about 43s; global and
  slice-projected listing each returned 5,500 entries across 22 pages
- 10,000 files plus 1,000 empty directories published in about 2m36s; global
  and slice-projected listing each returned 11,000 entries across 23 pages
- 800-file plus 100-empty-directory rename published in about 207ms after the
  seed publish, and integrity passed with moved descendant path heads present
- 64 MiB binary upload/commit/read passed after raising the unary message cap;
  full read was about 90ms and ranged 64 KiB read was under 1ms locally
- 1,000 sequential commits on one file published at about 31 commits/s; path and
  custom-slice scoped history returned 1,000 commits across 9 pages
- 10,000-file CLI upload completed in about 21s

## 2026-05-27: Additional Load and Auth Bug Hunt

Request:

- keep looking for bugs after the large-directory, large-file, and many-commit
  stress runs

Implemented:

- tightened changeset edit validation so malformed rename/content edit shapes
  are rejected before submit
- hydrated and validated content-edit blob metadata from the blob store instead
  of trusting client-supplied content hashes
- enforced account membership for global path-based repository reads
  (`ResolvePath`, `ListDirectory`, and `ReadFile`) when a request is not scoped
  through a slice projection
- enforced account membership for commit-history reads by filtering unscoped
  `ListCommits` through the caller's readable account prefixes, checking raw
  path filters, and validating direct `GetCommit` reads against changed paths
- filtered root directory listings to only show accounts readable by the signed
  in user
- raised the default watch timeout for `gs cs submit` and `gs cs status --watch`
  from 10s to 5m, matching observed large-publish durations better than the old
  fixed default

Important bugs and learnings:

- malformed file edits could reach patchset validation without clear required
  field checks; rename edits now require both paths and non-rename edits reject
  stray old paths
- content edits could carry a mismatched or missing content hash even though the
  blob id was authoritative; the service now fetches blob metadata and rejects
  mismatches
- slice-scoped repository reads were membership protected, but raw global path
  reads could still expose another account's directories and files to a signed
  in non-member
- direct commit inspect and raw path commit-history queries had the same
  boundary issue; the service now uses membership data before returning commit
  metadata or changed paths
- root directory listing needed a separate filter because `/` has no account
  prefix to authorize directly
- the 10s generic changeset watch default was far lower than the observed 2m36s
  publish time for an 11,000-entry directory, even after the upload path had a
  scaled timeout

Verification:

```bash
gofmt -w internal/rpclimits/limits.go server/server.go server/gateway.go internal/cli/cli.go service/repository.go service/memory_service_test.go service/changeset.go service/service.go internal/postgres/changeset_store.go internal/postgres/store_test.go tests/load/load_test.go tests/cli/cli_smoke_test.go tests/rpc/slice_test.go
go test ./service -run 'TestChangesetUpdateRejectsMalformedFileEdits|TestChangesetUpdateValidatesAndHydratesBlobContentHash' -v
go test ./service -run 'TestServicesRunAgainstInMemoryStorage|TestRepositoryListDirectoryPaginationUsesCursor|TestRepositoryReadFileRejectsNegativeRange' -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/rpc -run TestRPCAccountMembershipProtectsChangesetWritesAndSliceScopes -v
go test ./...
go build ./cmd/...
git diff --check
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./internal/postgres ./tests/rpc ./tests/cli -v
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable GITSLICE_LOAD_WORKERS=8 GITSLICE_LOAD_STATUS_ITERATIONS=4 GITSLICE_LOAD_RPC_USERS=8 GITSLICE_LOAD_RPC_OPS_PER_USER=4 GITSLICE_LOAD_LARGE_DIR_FILES=800 GITSLICE_LOAD_LARGE_DIR_EMPTY_DIRS=100 GITSLICE_LOAD_RENAME_DIR_FILES=400 GITSLICE_LOAD_RENAME_DIR_EMPTY_DIRS=50 GITSLICE_LOAD_MANY_COMMITS=80 GITSLICE_LOAD_MANY_COMMITS_PAGE_SIZE=23 GITSLICE_LOAD_LARGE_FILE_BYTES=8388608 go test -count=1 -tags load ./tests/load -v
```

## 2026-05-31: Shareable Changeset Handles

Request:

- replace long user-visible changeset and patchset ids in the changeset workflow
  with a shareable form suitable for people to copy between tools

Decisions:

- standardized the human-facing changeset selector as
  `account/slice!changeset_number`, for example `acme/payment!42`
- kept canonical `cs_...` and `ps_...` ids as storage/API/debug identifiers, but
  removed them from normal CLI, web, help, hint, and Git gateway surfaces
- scoped patchsets by changeset number in normal output and defined
  `account/slice!changeset_number@patchset_number` for standalone exact-version
  references
- added a per-authoring-slice changeset number to the storage/API design so the
  handle can be stable and allocated transactionally without depending on random
  id length
- implemented the handle through protobuf responses, PostgreSQL storage,
  in-memory storage, service selector resolution, CLI text/JSON outputs, and
  workspace local state
- added migration `0005_changeset_numbers.sql` to backfill and enforce
  per-authoring-slice changeset numbers; new numbers are allocated while holding
  the slice row lock to avoid duplicate handles under concurrent creates
- colorized `gs cs versions` text output using the existing terminal-aware color
  helpers: patchset numbers are yellow, current markers are green, and changed
  paths are blue

Verification:

```bash
rg -n 'Changeset id|changeset-id|patchset-id|CS123|refs/changes/\{changeset_id\}|\[cs_| cs_| ps_|raw `cs_|raw `ps_' design -g'*.md'
git diff -- design/00_product.md design/01_gitslice_architecture_design.md design/02_storage.md design/03_core_api.md design/04_cli_design.md design/05_git_compatibility.md design/07_conflict_resolution.md design/08_mvp_implementation.md design/11_web_interface_design.md design/10_execution_log.md
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
protoc --grpc-gateway_out=. --grpc-gateway_opt=paths=source_relative --grpc-gateway_opt=generate_unbound_methods=true proto/core/v1/*.proto
gofmt -w internal/storage/changeset_handle.go internal/postgres/changeset_store.go internal/storage/memory/store.go service/changeset.go internal/cli/cli.go tests/cli/cli_smoke_test.go
go test ./internal/storage/... ./internal/postgres ./service ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run 'TestChangesetWorkflowCommandsAndServerDiff|TestChangesetStatusWatchAfterNoWatchSubmit' -v
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc -v
git diff --check
```

## 2026-05-31: Shell-Safe Changeset Handles

Request:

- fix the shareable changeset handle after `alice/first-one!4` triggered shell
  history expansion and turned into multiple CLI arguments

Decisions:

- changed the canonical user-facing changeset handle to
  `account/slice@changeset_number`, for example `acme/payment@42`
- changed the exact patchset handle to
  `account/slice@changeset_number.patchset_number`, for example
  `acme/payment@42.2`
- kept the previous `!` syntax parseable for compatibility with quoted handles
  and local workspace state created by earlier builds, but all normal output now
  emits only the shell-safe `@`/`.` form
- updated workspace-relative shorthand from `!42` to `@42`

Verification:

```bash
gofmt -w internal/storage/changeset_handle.go internal/storage/changeset_handle_test.go service/changeset.go internal/cli/cli.go tests/cli/cli_smoke_test.go
go test ./internal/storage/... ./internal/cli
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestChangesetWorkflowCommandsAndServerDiff -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-31: Guard Duplicate Workspace Changeset Create

Request:

- warn when `gs cs create` is run in a workspace that is already associated
  with a changeset, and direct the user to `gs cs update` when they are trying
  to update the current changeset

Decisions:

- `gs cs create` now checks the workspace's current changeset before
  snapshotting or uploading edits
- active draft changesets are rejected with a hint to run `gs cs update` to
  create a new patchset
- pending changesets are also rejected so the user can inspect or wait for the
  existing workflow before creating another changeset
- submitted and abandoned changesets do not block a new create, preserving the
  normal submit-edit-create-next workflow while the CLI still stores the last
  changeset in local workspace state

Verification:

```bash
gofmt -w internal/cli/cli.go tests/cli/cli_smoke_test.go
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli -run TestChangesetWorkflowCommandsAndServerDiff -v
go test ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-05-31: Local Test Environment File

Request:

- move the local `GITSLICE_TEST_DATABASE_URL` value into `env.local`
- add an example env file and instructions for running tests with `env.local`
  loaded

Decisions:

- added checked-in `env.example` with `GITSLICE_TEST_DATABASE_URL` and direct
  shell-loading instructions
- added ignored `env.local` for machine-local values
- taught `Makefile` to include `env.local` automatically and require
  `GITSLICE_TEST_DATABASE_URL` before real-Postgres `cli`, `rpc`,
  `functional`, and `load` targets
- updated agent verification instructions to load `env.local` instead of
  embedding a machine-specific PostgreSQL URL in commands

Verification:

```bash
make -n cli
set -a; . ./env.local; set +a; go test -count=1 ./tests/cli ./tests/rpc -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-06-01: Clarify `gs fs ls` Default Scope

Request:

- reduce confusion when `gs fs ls` is run without a path, because "home" can
  sound like the local `~/` directory even though `gs fs` lists remote
  Gitslice files

Decisions:

- kept the useful no-argument default: `gs fs ls` still lists the signed-in
  home slice root, for example `/nic`
- changed the user-facing usage and schema wording from `absolute-path` to
  `remote-path` for `gs fs ls`
- added command help that explicitly says the default is the remote home slice
  root, not the local `~/` directory
- added a human stderr diagnostic for the no-argument text output path, for
  example `remote: listing nic/home at /nic`, while preserving scriptable
  stdout and suppressing the diagnostic for JSON output

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go tests/cli/cli_smoke_test.go
go test ./internal/cli
set -a; . ./env.local; set +a; go test -count=1 ./tests/cli -run TestCLIFileAndShellMutationsStayInHome -v
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-06-01: Changeset-Aware Workspace Sync Design

Request:

- document `gs sync` as a workspace update that still proceeds when conflicts
  exist, records the sync in changeset patchset history, and asks the user to
  resolve conflicts before updating the changeset again

Decisions:

- defined planned `gs sync` and `gs workspace sync` in the CLI design as a
  changeset-aware rebase operation, not just a clean hydration command
- specified the three sync inputs: previous base snapshot, local workspace
  contents, and latest remote slice projection
- documented that sync updates non-conflicting paths, materializes explicit
  local conflicts, and records authoritative conflict metadata under `.gs/`
- documented that an associated draft changeset receives a sync/rebase patchset
  such as `v3`, followed by a normal resolved patchset such as `v4` after
  `gs cs update`
- extended the conflict-resolution design to require unresolved sync-conflict
  patchsets to be non-submittable until the conflict state is cleared

Verification:

```bash
git diff --check
```

## 2026-06-09: Enforce Slice Visibility And Roles

Request:

- implement the MVP review authorization pass: replace flat account membership
  checks in services, enforce slice visibility and coarse role checks, scope
  blob status/upload calls to an authorized slice, update tests, and regenerate
  protobuf output for API changes

Implemented:

- added a shared `internal/authz` authorizer with read/write/admin actions,
  visibility handling, and account-role mapping
- added `AuthStore.AccountRole` for Postgres and in-memory stores
- allowed `private` slice visibility in slice validation
- replaced service-layer bare account-membership checks with shared
  authorization helpers
- made Git HTTP projection reads use the same authorizer so authenticated
  non-members can read public slices
- added a required `slice` field to blob status/upload requests and updated CLI
  call sites
- added authorizer unit coverage and RPC/Git coverage for private/public reads,
  non-admin slice-definition mutation denial, and scoped blob probing

Important decisions and learnings:

- because there is not yet a slice-role table, MVP private-slice explicit access
  maps to account membership with any role
- `owner`/`admin` map to slice admin, `writer`/`member` map to writer, and
  non-members only get authenticated public-slice reads
- unscoped repository path reads remain account-member scoped; authenticated
  public reads are enabled through slice-scoped RPCs and Git HTTP projection
  reads
- blob authorization is intentionally scoped to the named slice capability:
  status requires read, upload requires write
- the requested local Postgres e2e command could not open localhost sockets in
  this sandbox and failed before test logic with `connect: operation not
  permitted`

Verification:

```bash
make proto
gofmt -w internal/authz service internal/storage/memory/store.go internal/postgres/auth_store.go internal/postgres/slice_store.go internal/cli/cli.go internal/cli/cli_test.go internal/gitcompat/projector.go tests/rpc tests/cli/cli_smoke_test.go tests/load/load_test.go
go test ./...
go build ./cmd/...
GITSLICE_TEST_DATABASE_URL=postgres://nic@localhost/gitslice_dev?sslmode=disable go test -count=1 ./tests/cli ./tests/rpc
```

The final command failed in this managed sandbox with localhost TCP connection
errors (`operation not permitted`) for both IPv6 and IPv4 Postgres addresses.

## 2026-06-10: Add Minimal Submit Approvals And Required Checks

Request:

- implement MVP review item 6.2: slice-level submit settings, current-patchset
  approvals, current-patchset check results, submit-time requirement freshness
  validation, user-visible blocked reasons, CLI/RPC coverage, and tests

Implemented:

- added `required_approvals` and `required_checks` to slice definitions and
  slice creation requests
- included submit settings in slice definition hashes, including the in-memory
  store hash used by service tests
- added Postgres columns for persisted slice submit settings, patchset submit
  requirement snapshots, and changeset submit-blocked reasons
- added `approvals` keyed by `(changeset_id, patchset_id, subject_id)` and
  `check_results` keyed by `(changeset_id, patchset_id, check_name)`
- added `ApproveChangeset` and `ReportCheckResult` RPCs plus `gs cs approve`
  and `gs cs check <changeset> <check-name> --status pass|fail`
- made patchset validation populate required approval counts, required checks,
  and source slice definition hashes
- made `ChangesetStore.Submit` recheck latest authoring-slice containment,
  reject requirement hash drift with `requirements changed, refresh the
  changeset`, require distinct non-author approvals, and require each named
  check to have a current passing result

Important decisions and learnings:

- approval rows are retained across patchsets, but submit only counts rows for
  the current patchset, so new patchsets naturally invalidate earlier approvals
- check results are upserted for the current patchset and only `pass` satisfies
  a required check; `fail` and missing results have distinct blocked reasons
- legacy or direct-store patchsets without a recorded definition hash are
  backfilled from the current slice at patchset creation to preserve the
  no-requirements behavior
- `gs cs status` now prints the last submit-blocked reason and current
  patchset submit requirements so blocked state is visible after the failed
  submit call
- the real Postgres e2e gate was intentionally not run in this sandbox because
  localhost TCP access is blocked and the task explicitly reserved that gate
  for the operator

Verification:

```bash
make proto
gofmt -w internal/cli/cli.go internal/postgres/auth_store.go internal/postgres/changeset_store.go internal/postgres/fixture.go internal/postgres/helpers.go internal/postgres/slice_store.go internal/postgres/store_test.go internal/storage/interfaces.go internal/storage/memory/store.go internal/storage/submit_requirements.go internal/storage/submit_requirements_test.go service/changeset.go service/slice.go
gofmt -w tests/rpc/submit_requirements_test.go && go test ./tests/rpc
go test ./...
```

## 2026-06-10: Implement Minimal Git Push Into Changesets

Request:

- implement MVP review item 6.3 / Phase 6 minimal Git push support:
  `git push origin HEAD:refs/changes/new` creates a native changeset patchset,
  `refs/changes/<changeset-number-or-id>` updates an existing changeset, direct
  protected refs remain rejected, and pushes use the same native validation path
  as CLI/gRPC changeset updates

Implemented:

- replaced the receive-pack blanket 403 with a smart HTTP receive-pack
  advertisement and custom report-status response
- parsed receive-pack pkt-line ref update commands and incoming packfiles
- indexed incoming packs in a temporary bare repository with the projected bare
  repo object directory as an alternate, mirroring the existing `git` binary
  dependency used by projection
- resolved the current projected synthetic Git commit back to its native commit
  using `gitslice_projection.json` and required pushed histories to be linear
  descendants of that projected head
- converted the cumulative Git diff from projected head to pushed head into
  canonical global `FileEdit`s, uploaded changed blobs through `BlobService`,
  and created/updated patchsets through `ChangesetService.UpdateChangeset`
- rejected multiple ref updates, delete pushes, merge commits, non-descendant
  histories, and direct protected branch pushes with clear report-status text
- added CLI e2e coverage for new changeset push, second patchset push,
  protected branch rejection, unauthorized push rejection, and native submit
  after Git-originated patchsets
- added unit coverage for receive-pack parsing, pushed diff conversion, and
  thin-pack indexing with projected objects as alternates

Important decisions and learnings:

- the receive-pack command's old object id is all-zero for unadvertised
  `refs/changes/new`, so the push base must be validated by ancestry against
  the current projected synthetic `refs/heads/main` commit rather than by the
  command old id
- Git-originated writes precheck slice containment before creating a new
  changeset to avoid empty changesets on out-of-slice diffs, but the
  authoritative validation still runs through `UpdateChangeset`
- success handles such as `acme/payment@42` are emitted over sideband progress;
  report-status itself remains protocol-valid with `ok`/`ng` per ref
- the sandbox denied the default Go cache under `~/Library/Caches/go-build`, so
  verification used `GOCACHE=/private/tmp/gitslice-go-cache`
- the requested full `go test ./...` gate cannot complete in this sandbox
  because existing `internal/cli` tests bind `127.0.0.1:0` and fail with
  `operation not permitted`; the real Postgres e2e suite was intentionally not
  run per task constraints

Verification:

```bash
gofmt -w internal/gitcompat/http.go internal/gitcompat/push.go internal/gitcompat/push_test.go server/server.go tests/cli/cli_smoke_test.go
GOCACHE=/private/tmp/gitslice-go-cache go test ./internal/gitcompat
GOCACHE=/private/tmp/gitslice-go-cache go test ./tests/cli
GOCACHE=/private/tmp/gitslice-go-cache go test ./...
GOCACHE=/private/tmp/gitslice-go-cache go build ./cmd/...
git diff --check
```

`go test ./...` failed only in existing localhost-binding `internal/cli` tests
with `listen tcp 127.0.0.1:0: bind: operation not permitted`; the other listed
commands passed.

## 2026-06-10: Add MVP Observability Floor

Request:

- implement MVP review item 6.4: Prometheus-text metrics, dev-only pprof,
  request IDs, submit/publish/blob/Git/gRPC instrumentation, enforced load-test
  latency budgets, and a metrics e2e assertion

Implemented:

- added `internal/metrics`, a stdlib-only in-process registry for counters,
  gauges, histograms, and Prometheus text rendering
- exposed `GET /metrics` on the optional HTTP gateway listener; the endpoint
  remains unavailable when no HTTP listener is configured
- gated `net/http/pprof` handlers on the same HTTP listener behind
  `GITSLICE_DEV_MODE=1` or `gitslice-server --dev`
- added gRPC request ID, metrics, and structured completion/failure logging
  interceptors for unary and stream RPCs
- instrumented submit acceptance/rejection by stable blocked-reason category,
  publish batches, published changesets, ref CAS failures, pending publish queue
  depth, accepted-to-published publish latency, blob upload count/bytes, and Git
  HTTP operation/status counts
- converted load-test p95 latency logs into enforced budgets with a 5000ms
  default, a global `GITSLICE_LOAD_BUDGET_P95_MS` override, and per-scenario
  `GITSLICE_LOAD_BUDGET_<SCENARIO>_P95_MS` overrides
- extended the minimal CLI journey to scrape `/metrics` after submit and assert
  submit and publish counters are present and nonzero

Important decisions and learnings:

- metrics registration lives in the measured package: storage metrics in
  `internal/storage`, blob metrics in `service`, Git HTTP metrics in
  `internal/gitcompat`, and gRPC interceptor metrics in `server`
- publish latency uses the existing `pending_publish.created_at` column, so no
  schema migration was needed
- submit rejection labels intentionally normalize user-facing blocked strings
  into stable categories: `stale_path_base`, `requirements_changed`,
  `approvals_missing`, `checks_missing`, `conflict`, and `error`
- the real Postgres e2e gate was intentionally not run with a database URL in
  this sandbox; the operator will run it with local Postgres access

Verification:

```bash
gofmt -w internal/metrics/metrics.go internal/requestid/requestid.go internal/storage/metrics.go internal/storage/interfaces.go internal/postgres/types.go internal/postgres/changeset_store.go internal/storage/memory/store.go service/metrics.go service/blob.go internal/gitcompat/metrics.go internal/gitcompat/http.go server/observability.go server/config.go server/gateway.go server/server.go server/publisher.go cmd/gitslice-server/main.go tests/load/load_test.go tests/cli/cli_smoke_test.go
go test ./internal/metrics ./internal/storage ./internal/storage/memory ./service ./server ./internal/gitcompat
go test -tags load ./tests/load -run TestDoesNotExist
go test ./internal/postgres -run TestDoesNotExist
go test ./...
go build ./cmd/...
git diff --check
```

All listed commands passed. The real Postgres CLI/RPC e2e tests did not run
against a database because `GITSLICE_TEST_DATABASE_URL` was not set.

## 2026-06-10: Fix Covering-Slice Lookup and Blob Streaming Bottlenecks

Request:

- fix MVP review §4.3 items 2 and 3:
  covering-slice prefix indexing and streaming blob upload/read, while leaving
  unary blob/read compatibility intact

Implemented:

- added `slice_included_paths(slice_id, prefix)` with a prefix index and
  backfill from existing `slices.included_paths`
- changed Postgres slice create/update/delete to update `slices` and
  `slice_included_paths` in the same transaction
- replaced per-path `CoveringIDs` calls with `CoveringIDsByPath`, which derives
  ancestor prefixes once, queries the prefix index once, and assembles sorted
  per-path slice IDs deterministically
- added shared coverage helper tests for ancestor-prefix derivation and
  deterministic batch assembly
- added `UploadBlobStream` and `ReadBlobStream` to `BlobService` and
  regenerated protobuf, gRPC, and grpc-gateway stubs with `make proto`
- implemented streaming upload with a staging object-store key, incremental raw
  content hash and blob-id hashing, declared hash/size validation, cleanup on
  rejection, final copy to the content-addressed object key, and existing blob
  upload metrics
- implemented streaming blob reads by content hash with the same slice read
  authorization shape as `GetBlobStatus`
- switched CLI local-file uploads and cached changeset blob uploads above 4 MiB
  to streaming RPCs while keeping unary uploads for small blobs
- switched `gs fs cat` and workspace hydration above 4 MiB to `ReadBlobStream`
  when a content hash is available; hydration streams into the client object
  cache before copying into the workspace
- extended RPC and CLI e2e coverage for batch overlapping-slice coverage,
  multi-megabyte streaming upload/read, streaming hash-mismatch rejection, and
  large changeset submit plus hydrate read-back

Important decisions and learnings:

- ancestor-prefix matching uses exact indexed prefixes (`prefix = any($1)`)
  rather than SQL `LIKE`, because the path's full ancestor chain makes
  `path = prefix or path like prefix || '/%'` equivalent for canonical paths
- the filesystem object store already streams `Put` from an `io.Reader` through
  a temp file and rename, so no object-store rewrite was needed
- because the generic object-store interface has no rename/finalize primitive,
  streaming upload finalizes by copying the verified staged object to the final
  content-addressed key and then deleting the staging key
- the real Postgres CLI/RPC e2e suites were intentionally not run against a
  database in this sandbox; `go test ./...` compiled those packages and skipped
  runtime e2e tests because `GITSLICE_TEST_DATABASE_URL` was unset

Verification:

```bash
make proto
gofmt -w internal/paths/paths.go internal/storage/coverage.go internal/storage/coverage_test.go internal/storage/interfaces.go internal/storage/memory/store.go internal/postgres/slice_store.go internal/postgres/fixture.go internal/objectid/objectid.go service/blob.go service/blob_stream.go service/blob_stream_test.go service/metrics.go service/changeset.go internal/cli/cli.go tests/rpc/rpc_custom_slice_test.go tests/cli/cli_smoke_test.go
go test ./internal/paths ./internal/storage ./internal/objectid ./service ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
```

All listed commands passed.

## 2026-06-16: Deprecated Changeset Handle Removal

Request:

- remove the deprecated changeset handle format `account:slice@number` from
  server resolution, CLI output/state/selectors, web labels/fallbacks, and the
  legacy `/changesets/$id` detail route while leaving the proto fields in place
  but empty

Decisions:

- changed Postgres and in-memory changeset selector resolution to id or
  validated short-id prefix only; handle-shaped selectors now fall through and
  return not found
- stopped populating deprecated changeset and patchset handle proto fields,
  including submit and diff responses
- removed the storage handle construction/parsing helpers once no production
  code needed them; `PopulateChangesetHandles` remains as a no-op compatibility
  shim while callers are still present
- changed CLI workspace state and JSON output to use `changeset_id` and
  `patchset_id` only; text output displays the short changeset id
- changed Git push changeset progress and `refs/changes/<...>` update targets
  to use changeset ids/short ids rather than slice-local numbers or handles
- changed web labels, links, form placeholders, and draft state to use the short
  changeset id, removed frontend handle type fields, and removed the legacy
  `/changesets/$id` detail route registration

Important findings:

- added in-memory coverage proving `acme:payment@1` no longer resolves as a
  changeset selector while the full id still resolves
- the required scoped vet command still fails on existing protobuf `copylocks`
  warnings in service request/edit copying, repository request cloning, memory
  clone helpers, and CLI pagination request copying; these were intentionally
  not fixed because this task explicitly forbids unrelated copylock/message
  cloning cleanup
- `npm ci` completed and reported existing audit advisories; the production web
  build passed

Verification:

```bash
gofmt -w $(git diff --name-only -- '*.go')
go build ./...
go vet ./internal/cli/... ./service/... ./internal/postgres/... ./internal/storage/...
go test ./internal/... ./service/...
cd web && npm ci && npm run build
```

Results:

- `gofmt -w $(git diff --name-only -- '*.go')` passed
- `go build ./...` passed
- `go vet ./internal/cli/... ./service/... ./internal/postgres/... ./internal/storage/...`
  failed on pre-existing protobuf `copylocks` warnings; left unchanged per
  scope instruction
- `go test ./internal/... ./service/...` passed
- `cd web && npm ci && npm run build` passed

## 2026-06-16: E2E Tests Use Service-Token Auth Instead of Dev Login

Request:

- migrate the Go e2e test suites off dev-only fake-account login and onto the
  existing EdDSA service-token JWT auth path, without removing server dev
  scaffolding yet

Implemented:

- test server harnesses in `tests/cli`, `tests/rpc`, and `tests/load` now
  generate an Ed25519 service-token keypair before server startup, configure
  `server.Config.ServiceToken`, and keep the private key on the test server
  struct for token minting
- CLI, RPC, and load helpers mint one-hour service tokens and call
  `AuthService.ChooseUsername` to provision service-token subjects before test
  operations
- e2e tests now bootstrap their own `acme` personal account and create the
  non-home `acme/payment` and `acme/backend` slices in-test; dev signup tests
  that explicitly exercise `FakeAccountService.ApproveSignup` were left on the
  still-present dev service
- tests that require a second `acme` member provision a second service-token
  personal account and grant only the needed test membership in the isolated
  schema

Important decisions and learnings:

- migrations still seed the dev `acme` org in each test schema, so the e2e
  harness clears only those seeded account/slice rows from its isolated schema
  before calling `ChooseUsername("acme")`; this keeps server seed code intact
  while ensuring the test identity is service-token-provisioned
- because a provisioned personal `acme/home` slice covers `/acme`, coverage
  assertions now include the home slice where it legitimately overlaps custom
  slices
- the CLI Git-import history pagination now sees the in-test bootstrap commit
  that created `/acme/payment` as an ancestor-path history entry, so the test
  asserts that page explicitly

Verification:

```bash
export GITSLICE_TEST_DATABASE_URL='postgres://nic@/gitslice_dev?host=/var/run/postgresql&sslmode=disable'
gofmt -l -w tests/cli/cli_smoke_test.go tests/rpc/slice_test.go tests/rpc/rpc_custom_slice_test.go tests/rpc/commit_history_test.go tests/rpc/submit_requirements_test.go tests/load/load_test.go
go build ./...
go vet ./tests/... 2>&1 | head
go test -count=1 ./tests/rpc ./tests/cli
go test -tags load -run xxx_none ./tests/load
```

Results:

- `go build ./...`: passed
- `go vet ./tests/... 2>&1 | head`: passed with no output
- `go test -count=1 ./tests/rpc ./tests/cli`: passed, 2 packages passed and 0
  failed (`tests/rpc` 49.171s, `tests/cli` 89.317s)
- `go test -tags load -run xxx_none ./tests/load`: passed

## 2026-06-15: First-Signup Username Choice Backend Foundation

Request:

- stop automatically provisioning a personal account for externally
  authenticated subjects
- add authenticated username availability and username choice RPCs
- keep dev fake-account signup creating a personal account and home slice

Implemented:

- extended `AuthService` with `CheckUsernameAvailable` and `ChooseUsername`, and
  added `needs_username` to `GetAuthStatus`
- changed external subject provisioning to insert only the stable subject row;
  personal account, membership, home slice, path index, and account-root creation
  now happen through `ChooseUsername`
- refactored Postgres personal-account provisioning into
  `provisionAccountForSubject` so `SignupUser` and `ChooseUsername` share the
  same account/home-slice/root-directory logic
- preserved username uniqueness by treating an existing slug as reusable only
  when it is already this subject's own personal account membership
- mirrored the behavior in the memory store with an explicit personal-account
  index for subjects whose chosen username is not derivable from their subject id
- added in-memory service coverage for the external subject status,
  availability, username choice, idempotent retry, and taken-username paths

Important decisions and learnings:

- `ChooseUsername` is idempotent when a subject already has a personal account:
  it returns the existing slug instead of failing, so a double-submit is safe
- Postgres locks the subject row while choosing a username so concurrent
  double-submits for one subject serialize before checking for an existing
  personal account
- validation errors are wrapped with `ErrInvalid` on mutating username paths so
  service error mapping returns `InvalidArgument`
- this repository's shared `grpcError` currently maps `ErrConflict` to
  `FailedPrecondition`; the username handlers reuse that existing mapper rather
  than changing unrelated conflict behavior
- `make proto` succeeded, but the local `protoc` version rewrote non-auth
  generated metadata; that unrelated churn was removed so only auth generated
  files remain changed
- `go vet ./...` currently fails on pre-existing protobuf copy-lock warnings in
  `internal/storage/memory`, `internal/cli`, and `service` files outside this
  request's implementation scope

Verification:

```bash
make proto
gofmt -l -w internal/cli/cli_test.go internal/postgres/auth_store.go internal/storage/interfaces.go internal/storage/memory/store.go proto/core/v1/auth.pb.go proto/core/v1/auth.pb.gw.go proto/core/v1/auth_grpc.pb.go service/auth.go service/memory_service_test.go
go build ./...
go vet ./...
go test ./...
```

`make proto`, `gofmt`, `go build ./...`, and `go test ./...` passed.
`go vet ./...` failed on existing protobuf copy-lock warnings unrelated to the
username change.

## 2026-06-14: Slice Sidebar Source Tree

Request:

- make the slice page folders sidebar behave like a GitHub-style file tree

Implemented:

- replaced the slice sidebar's flat included-path/current-folder lists with an
  expandable file tree on the slice home page
- lazy-load expanded directories through the existing slice-projected
  `ListDirectory` path so the tree stays scoped to the selected slice
- merge synthetic include-path ancestors into the tree so slice roots remain
  visible before every parent directory has loaded from storage
- keep selected files from being queried as folders by expanding only their
  parent directory chain

Verification:

```bash
cd web
npm run build
```

The web production build passed.

## 2026-06-14: Slice Content Focus and Staging Git Clone URL

Request:

- make the slice content area show only the selected folder's files or selected
  file content, move the Git clone endpoint to a smaller control, and configure
  `VITE_GITSLICE_GIT_HTTP_BASE_URL` for staging

Implemented:

- removed the metadata, changeset, and large Git clone panels from the slice
  page content column so the selected directory table or file viewer is the
  first content surface beside the tree
- added a compact `Clone` dropdown in the slice header actions with a read-only
  clone URL field and copy action
- set staging's web Git clone base to `https://api.agenttools.dev` and taught
  `web/scripts/deploy-staging.sh` to map the public staging value into
  `VITE_GITSLICE_GIT_HTTP_BASE_URL` before building
- documented the local web env clone-base value in `web/.env.example`

Verification:

```bash
cd web
npm run build
```

The web production build passed.

## 2026-06-14: Split Web Docs for Onboarding

Request:

- split the web docs so new users get a basic workflow/concepts guide and Git
  users get a specific translation guide

Implemented:

- changed `/doc` into a Start Here onboarding guide with a first workflow and
  links to deeper docs
- added `/doc/concepts`, `/doc/git-users`, and `/doc/cli` as separate doc
  sections backed by the same web route component
- added a Git-to-Gitslice translation table and common Git-user questions so
  users can map repos, branches, pull requests, commits, and working trees to
  slices, refs, changesets, native commits, and workspaces

Verification:

```bash
cd web
npm run build
```

The web production build passed.

## 2026-06-11: Move Publish Index Writes to Transactional Outbox

Request:

- implement MVP review §4.3 item 4 by adding a transactional outbox,
  moving changed-path and entity-history writes out of the publish transaction,
  wiring an async index worker, adding deterministic drain/rebuild tooling, and
  leaving `MVP_REVIEW.md` untouched

Implemented:

- added `outbox(id, kind, payload, created_at, processed_at, attempts)` with an
  index on `(processed_at, id)` for unprocessed scans
- changed `PublishPending` to keep only commit creation inputs, `path_heads`
  refresh, pending/changeset status updates, ref CAS, and outbox append inside
  the publish transaction
- batched published commit inserts, outbox inserts, and publish status updates
  with multi-row statements
- added durable `commit_published` payloads carrying target ref, commit id,
  base commit id, changeset id, patchset id, changed paths, and commit time
- added `ProcessOutbox`, `OutboxDepth`, `WaitForOutboxDrain`, and
  `RebuildDerivedIndexes` on the Postgres changeset store
- added an `internal/indexworker` polling worker that drains outbox rows with
  `for update skip locked`, records processed/failed/depth metrics, and can be
  nudged after publish
- wired the index worker in `server/`, with env/flag configurable batch size and
  interval; the publisher nudges it after successful publish batches
- added hidden `gs admin rebuild-indexes --yes [--target-ref]` repair tooling
  backed by source-of-truth commits and the filesystem object store
- added store tests for outbox enqueue/drain, failure attempt increments, and
  rebuild parity; RPC history tests now explicitly wait for outbox drain before
  index-backed history assertions

Important decisions and learnings:

- `path_heads` refresh and the ref CAS remain in the publish transaction because
  they are correctness-critical submit state, not derived history indexes
- changed-path and entity-history reads are now eventually consistent with
  publish; normal server operation nudges the index worker after publish, while
  tests and repair workflows use `WaitForOutboxDrain` for deterministic
  freshness
- `RebuildDerivedIndexes` locks the target ref and matching unprocessed outbox
  rows, clears derived rows for that target ref, rebuilds changed paths from the
  reachable commit graph, replays entity history from published patchsets, and
  marks superseded target-ref outbox rows processed
- row-level outbox failures roll back derived writes and increment `attempts`;
  the row remains unprocessed for a later retry
- outbox processing uses a transaction-scoped advisory lock in addition to
  `for update skip locked` so multiple server processes cannot process later
  entity-history events ahead of earlier events for the MVP
- the real Postgres e2e gate was intentionally not run with a database URL in
  this sandbox; `go test ./...` compiled those packages and skipped database
  e2e execution where `GITSLICE_TEST_DATABASE_URL` was unset

Verification:

```bash
gofmt -w internal/storage/interfaces.go internal/storage/metrics.go internal/postgres/changeset_store.go internal/postgres/outbox.go internal/indexworker/worker.go server/config.go server/server.go server/publisher.go cmd/gitslice-server/main.go internal/cli/cli.go internal/postgres/store_test.go tests/rpc/slice_test.go tests/rpc/commit_history_test.go tests/rpc/rpc_custom_slice_test.go
go test ./internal/postgres -run TestDoesNotExist
go test ./internal/indexworker ./server ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
```

All listed commands passed.

## 2026-06-11: Slice Definition Version Audit History and Doc Truth-Up

Request:

- close MVP review section 6 item 6 by adding auditable slice definition
  version history, exposing it through RPC and CLI, and truthing up the Phase 3
  op-log docs without touching `MVP_REVIEW.md`

Implemented:

- added migration `0009_slice_definition_versions.sql` with
  `slice_definition_versions(slice_id, version)` as the primary key, backfilled
  from each slice's current `slices.version` so existing history starts at the
  current accepted definition
- changed `SliceStore.Create` and `UpdateDefinition` to receive the acting
  `subjectID` and append a version row in the same transaction as the `slices`
  current-row mutation
- updated direct fixture and signup home-slice creation paths to insert matching
  definition-version rows because those slices are not created through
  `SliceStore.Create`
- added `ListSliceDefinitionVersions` to `SliceService`, regenerated proto,
  gRPC, and gateway files, and authorized reads through the same boundary as
  `GetSlice`
- added `gs slice history <slice|account/slice> [--page-size n]` with text and
  JSON output for version, definition hash, visibility, included paths, submit
  settings, creator, and creation time
- updated the memory store and service coverage to keep newest-first definition
  history
- added RPC e2e coverage that creates a slice, updates it twice, verifies three
  newest-first history rows with the expected versions and hashes, and verifies
  an unauthorized subject cannot list private slice history

Important decisions and learnings:

- `created_by` is nullable/free text in the audit table so migration backfill can
  preserve unknown historical actors and fixture/system-created slices can still
  be represented
- the current implementation still keeps the latest definition on `slices` for
  fast reads; `slice_definition_versions` is the append-only audit trail
- Phase 3 `gs op log` is now explicitly deferred post-MVP because server-side
  changeset history plus draft state covers the MVP audit need; `future_work.md`
  continues to track workspace operation logs
- there is no root `DESIGN.md` in this checkout, so there was no style-guide file
  to relocate
- the real Postgres e2e gate was intentionally not run in this sandbox; `go test
  ./...` compiled those packages and ran them in their local skip/compile mode

Verification:

```bash
make proto
gofmt -w internal/postgres/auth_store.go internal/postgres/fixture.go internal/postgres/slice_store.go internal/storage/interfaces.go internal/storage/memory/store.go service/slice.go service/memory_service_test.go internal/cli/cli.go tests/rpc/slice_test.go
go test ./service ./internal/postgres ./internal/cli
go test ./...
go build ./cmd/...
git diff --check
```

All listed commands passed.

## 2026-06-16: Short Changeset ID Prefix URLs

Request:

- make `/cs/<id>` URLs use a short shareable changeset id prefix instead of the
  full `cs_` plus 32-hex canonical id, while still resolving full ids, short
  prefixes, and existing handles on the server

Decisions:

- defined `ShortChangesetIDLen = 10` in Go and mirrored the value in the web
  helper so `/cs/3f9a2b1c4d` is the canonical shareable form
- made the short code the first 10 characters of the hex body after `cs_`; the
  full canonical id remains the storage and concurrency identity
- added `ChangesetIDLookupPrefix` to validate user-supplied id selectors with a
  minimum 4-hex prefix and maximum 32-hex full body, accepting optional `cs_`
  and uppercase input by lowercasing for lookup
- kept handle parsing first, then resolved id selectors through left-anchored
  prefix lookup; Postgres uses `left(id, $2) = $1` rather than `LIKE`, returns
  `NotFound` for zero matches, and wraps ambiguous prefixes with `ErrInvalid`
  so the service layer maps them to `InvalidArgument`
- kept the in-memory test store consistent with prefix resolution while
  preserving its existing not-found fallback for zero or ambiguous matches
- changed web `/cs/$id` route params to short changeset ids while preserving
  visible labels such as `account:slice@number` and `#number`

Important findings:

- `go vet ./...` initially exposed existing protobuf `copylocks` warnings in
  memory-store clone helpers, CLI pagination request copying, and service
  request/edit cloning; these were fixed mechanically with `proto.Clone` and by
  replacing normalized edit pointers instead of copying protobuf message structs
- `npm ci` completed and reported existing audit advisories, but the production
  web build passed
- `go test ./...` passed in this environment; no packages failed due to a
  missing database

Verification:

```bash
gofmt -l internal | tee /dev/stderr
go build ./...
go vet ./...
go test ./internal/storage/... ./internal/postgres/... ./service/...
cd web && npm ci && npm run build
go test ./...
```

All listed commands passed.

## 2026-06-17: Stacked Changesets Design Note

Request:

- document the detailed CLI, server, and web changes needed to support stacked
  changesets in the same workspace

Decisions:

- added `design/15_stacked_changesets.md` as a forward design amendment instead
  of rewriting the older workspace and web docs in place
- kept stacks limited to one authoring slice and one target ref, preserving the
  current one-slice workspace and no cross-slice changeset rules
- modeled stack entries as normal changesets, not patchsets, so every entry keeps
  independent review, approval, check, submit, and audit state
- defined dependency links as ordering and replay metadata only; stack submit is
  ordered but not atomic, and partial submit must be visible to CLI and web users
- required patchset preview trees through `base_tree_id` and `result_tree_id` so
  child entries can use a parent patchset result as their base without turning
  Git commits into the internal source of truth

Verification:

```bash
git diff --check
```

## 2026-06-17: Stacked Changeset Tree and Graphite Lessons

Request:

- update the stacked changesets design to support a changeset tree now and
  identify what Gitslice should learn from Graphite's stacked PR workflow

Decisions:

- changed `design/15_stacked_changesets.md` from linear-stack semantics to a
  rooted same-slice, same-target-ref changeset tree
- kept the MVP to a tree rather than a general DAG: one parent per non-root
  entry, multiple children per parent, no cycles, and no multi-parent merges
- replaced flat `position` semantics with `sibling_order`, `display_order`, and
  `depth` so CLI and web clients can render parent/child structure directly
- added explicit `gs stack child`, `gs stack move`, and `gs stack insert`
  workflows, with subtree restack after parent changes or reparenting
- updated submit to operate on a selected subtree in parent-before-child order
  while preserving partial-submit visibility for accepted parents and siblings
- added a "Lessons From Graphite" section covering atomic review units, ambiguous
  child navigation, recursive restack, move/insert operations, stack
  visualization, partial landing, and stack-aware merge queue behavior

Verification:

```bash
git diff --check
```

## 2026-06-18: Stacked Changeset CLI Cleanup and Handle Format

Request:

- improve the stacked changeset CLI design without preserving deprecated
  workflow compatibility, keep `gs submit` instead of introducing `gs land`, and
  update examples to the current changeset handle format

Decisions:

- made the canonical stack workflow use top-level commands such as `gs create`,
  `gs modify`, `gs submit`, `gs restack`, `gs switch`, `gs move`, and
  `gs insert`, instead of keeping the older `gs cs ...` namespace for the normal
  edit loop
- removed the silent compatibility path for old single-current workspace
  metadata; pre-stack `.gs/state.json` files should fail fast with a clear
  unsupported-format message
- kept `gs submit` as the final user action because Gitslice submit is native
  source-graph admission, while `gs create` and `gs modify` already create or
  update server-visible changesets and patchsets
- corrected stacked changeset examples to use `account:slug@number` handles,
  for example `acme:payment@42`, instead of the legacy
  `account/slug@number` spelling

Verification:

```bash
git diff --check
LC_ALL=C rg -n "[^\x00-\x7F]" design/15_stacked_changesets.md
rg -n "[a-zA-Z0-9_-]+/[a-zA-Z0-9_-]+@[0-9]+" design/15_stacked_changesets.md
```

## 2026-06-18: Stacked Changeset Open Questions Resolved

Request:

- update the stacked changeset design with concrete answers to the remaining
  open questions

Decisions:

- stacks remain durable named objects for audit, links, and web review history,
  but automatically move to `closed` when every entry is terminal
- `gs sync` should auto-restack when the target ref moved cleanly and there are
  no unsnapshotted local edits, while stopping on conflicts or validation
  failures
- required checks run per entry for the MVP; future stack-level check reuse is
  allowed only when dependency analysis proves the checked tree covers the
  satisfied entries
- parent abandon must be explicit and must not auto-detach descendants; callers
  have to abandon, detach, move, or restack descendants first
- `gs move` moves one selected subtree by default; multiple-sibling moves require
  a future explicit mode

Verification:

```bash
git diff --check
LC_ALL=C rg -n "[^\x00-\x7F]" design/15_stacked_changesets.md
rg -n "gs stack (restack|move)|Open Questions|account/slug@number" design/15_stacked_changesets.md
```

## 2026-06-18: Stacked Changeset Server MVP

Request:

- implement `design/15_stacked_changesets.md`

Decisions:

- added the stack-aware protobuf fields, `ChangesetStackService`, generated Go
  stubs, and gateway bindings instead of hand-written gRPC code
- added durable Postgres stack tables and patchset base/result tree metadata in
  a forward migration; memory storage mirrors the same behavior for local tests
- kept stack entry creation atomic with changeset creation so a stack-linked
  changeset cannot exist without its entry row
- made `UpdateChangeset` validate child patchsets against the parent patchset
  preview tree and store `base_tree_id`/`result_tree_id` for future child
  materialization and review diffs
- allowed child submit only when the parent is already accepted
  (`pending_publish`) or submitted; draft parents set `BlockedOnStackParent`
- implemented stack create/get/list/add-entry/submit RPCs for the MVP, while
  move, reparent, and restack RPCs currently return `Unimplemented` until replay
  semantics are implemented safely
- preserved the existing path-head admission and publisher sequence as the
  correctness boundary; `SubmitStack` submits entries in parent-before-child
  display order and reports per-entry partial results

Verification:

```bash
go test ./service -run TestStackedChangesetsUseParentPreviewInMemoryStorage -v
go test -count=1 ./tests/rpc -run TestStackedChangesetsChildUsesParentPreviewAndSubmitOrder -v
go test ./service ./internal/storage/memory ./internal/postgres
go test ./...
go build ./cmd/...
```

Notes:

- the focused RPC test was added, but it skipped locally because
  `GITSLICE_TEST_DATABASE_URL` is not set in this environment

## 2026-06-18: Stack Mutation And Restack RPCs

Request:

- continue stacked changeset implementation until the exposed server RPCs are
  no longer placeholders

Decisions:

- implemented `MoveStackEntry` as a sibling-order mutation that preserves the
  existing parent and recomputes preorder display metadata
- implemented `ReparentStackEntry` with same-stack validation, submitted-entry
  rejection, parent-current-patchset validation, cycle prevention, one-root
  preservation, and `needs_restack` marking for the moved subtree
- implemented `Restack` in the service layer by replaying each selected entry's
  current file edits through normal `UpdateChangeset` validation, which creates
  durable patchsets and refreshed preview tree metadata
- kept restack conflict handling limited to the current validation model; the
  operation now replays cleanly through preview trees, but richer semantic
  conflict generation remains future work
- added in-memory service coverage for move, reparent, cycle rejection, restack,
  child preview diffs, and stack submit ordering so the default local gate
  exercises stack behavior without requiring Postgres e2e configuration

Verification:

```bash
go test ./service -run 'TestStack(Mutation|ed)' -v
go test ./service ./internal/storage/memory ./internal/postgres
go test ./... && go build ./cmd/...
```

## 2026-06-18: Stack-Aware CLI Workflow

Request:

- continue `design/15_stacked_changesets.md` through the canonical CLI workflow

Decisions:

- added canonical top-level stack commands for `gs create`, `gs modify`,
  `gs submit`, `gs stack`, `gs restack`, `gs switch`, `gs up`, `gs down`,
  `gs top`, `gs bottom`, `gs move`, and `gs insert`, while keeping `gs cs ...`
  available as lower-level compatibility commands
- made stack-aware edit snapshotting replay ancestor patchset file edits over
  the workspace base snapshot so child `create`, `modify`, `status`, and `diff`
  use the parent preview as their old side
- made `gs switch` and navigation commands block dirty working trees before
  changing active entries, then rematerialize files from the selected stack path
  using the local object cache or blob reads
- made plain `gs submit` stack-aware when a stack is active by submitting the
  active entry's ancestor path; `--stack` and `--subtree` continue to use the
  stack submit RPC
- rejected pre-stack local workspace state for the new canonical stack commands
  instead of silently treating an old current changeset as a stack
- left `gs detach` out of this pass because splitting an entry into a new stack
  needs an explicit storage/API operation; reparent-to-root is not equivalent
  because stacks intentionally have one root

Verification:

```bash
go test ./internal/cli ./cmd/gs
go test ./service ./internal/storage/memory ./internal/postgres ./internal/cli
go test -count=1 ./internal/cli ./service ./internal/storage/memory ./internal/postgres
go test -count=1 ./tests/rpc -run TestStackedChangesetsChildUsesParentPreviewAndSubmitOrder -v
go test ./...
go build ./cmd/...
git diff --check
```

Notes:

- the focused real Postgres RPC test still skips locally because
  `GITSLICE_TEST_DATABASE_URL` is not set in this environment

## 2026-06-18: CLI Move And Sync Restack Follow-Through

Request:

- continue until the stacked changesets design is fully implemented

Decisions:

- changed `gs move` so it no longer stops after reparenting; it now blocks
  unsnapped local edits, reparents the selected subtree, calls `Restack` for the
  moved entry, refreshes local active patchset state, and rematerializes the
  workspace onto the moved entry
- changed stack-aware `gs sync` so a clean target-ref base advance verifies the
  disk matches the active stack snapshot, advances the workspace base snapshot,
  calls `Restack` with `target_base_commit_id`, refreshes active patchset state,
  and rematerializes the active stack path
- kept legacy non-stack `gs sync` behavior on the existing path; the stack branch
  is selected only when `active_stack_id` is present
- added CLI boundary tests with fake gRPC services for both `gs move` and
  stack-aware `gs sync` so command behavior is verified without requiring a
  Postgres e2e environment

Verification:

```bash
go test -count=1 ./internal/cli -run 'Test(StackMoveRestacksAndUpdatesWorkspaceState|WorkspaceSyncRestacksActiveStackOnCleanBaseAdvance)' -v
go test -count=1 ./internal/cli ./service ./internal/storage/memory ./internal/postgres
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-06-18: Web Stack Review Surface

Request:

- continue `design/15_stacked_changesets.md` through the web stack UI

Decisions:

- added typed browser client methods for `ChangesetStackService` while keeping
  the existing grpc-gateway bearer-token request path
- added `/stacks`, `/stacks/new`, `/stacks/$id`,
  `/stacks/$id/restack`, and `/stacks/$id/submit` routes for stack lookup/list,
  creation, detail inspection, restack confirmation/results, and submit progress
- made the stack detail page render the stack as a compact tree, expose selected
  entry metadata, reuse the existing diff viewer for entry diffs, and link each
  entry back to its normal changeset detail
- added lightweight tree mutation controls for creating a child entry and
  reparenting an entry; reparenting immediately calls server restack for the
  moved subtree to match the CLI behavior
- added changeset-detail backlinks to the owning stack when `stack_id` is
  returned by the API or supplied through `?stack=...`
- kept browser stack creation scoped to stack metadata plus an optional first
  changeset entry; adding file edits still depends on the existing source editor,
  which is not yet a stack-aware patchset creation flow

Verification:

```bash
npm --prefix web run build
git diff --check
go test ./...
go build ./cmd/...
```

## 2026-06-18: Stack Lifecycle Status

Request:

- continue the stacked changesets design after the web stack UI pass

Decisions:

- made `SubmitStack` persist stack status `partial` when a selected submit set
  has blocked entries, so list/detail views reflect partial landing instead of
  only the RPC response
- added storage-level stack status updates and automatic transition to `closed`
  after all entries in a non-empty stack are terminal (`submitted` or
  `abandoned`)
- refreshed stack closure after publish and abandon paths in both Postgres and
  in-memory storage
- changed default `ListStacks` behavior to hide closed stacks, while preserving
  direct lookup and explicit `status=closed` listing for audit/history views
- kept clean restack and successful retry paths able to clear an old `partial`
  stack status back to `open`

Verification:

```bash
go test -count=1 ./service -run 'Test(StackedChangesetsUseParentPreviewInMemoryStorage|SubmitStackMarksPartialStatusInMemoryStorage)' -v
go test -count=1 ./internal/storage/memory ./internal/postgres
go test ./...
go build ./cmd/...
npm --prefix web run build
git diff --check
```

## 2026-06-18: Web Stack Create Patchset

Request:

- continue closing stacked changeset design gaps after the web stack route pass

Decisions:

- extended `/stacks/new` so the first stack entry can include one explicit file
  path plus text content, upload the content through the existing browser blob
  API, and create the root entry's first patchset with `base_kind=commit`
- kept the form explicit: a file edit requires a first changeset title, and the
  route still allows metadata-only stack creation when no file content is
  supplied
- reused the source editor's UTF-8 to base64 upload strategy rather than adding
  a second browser blob path
- left full stack-materialized source browsing for child entries as a remaining
  frontend expansion; that requires reading and editing from parent preview
  trees, not only from the latest accepted commit

Verification:

```bash
npm --prefix web run build
git diff --check
```

## 2026-06-18: Stack Detach Workflow

Request:

- continue until `design/15_stacked_changesets.md` is implemented

Decisions:

- added `DetachStackEntry` to the stack service contract, Postgres storage, and
  in-memory storage so a non-root stack entry plus its descendants can move into
  a new same-slice stack
- rejected root detach and submitted entries in the detached subtree; submitted
  changesets remain immutable stack anchors
- preserved review objects and patchsets during detach, but marked the moved
  subtree `needs_restack`; the detached root is converted back to a commit-based
  root and the caller restacks it onto the detached stack base
- added `gs detach <entry> [--message]`; the CLI blocks dirty workspace state,
  calls detach, restacks the new stack, switches the workspace to the detached
  stack, refreshes the active patchset id, and rematerializes the selected entry
- added browser API typing for `DetachStackEntry`; no visible web detach action
  was added in this pass

Verification:

```bash
go test -count=1 ./service -run 'TestDetachStackEntryMovesSubtreeInMemoryStorage|TestStackMutationAndRestackUseInMemoryStorage' -v
go test -count=1 ./internal/cli -run 'TestStackDetachRestacksNewStackAndUpdatesWorkspaceState|TestStackMoveRestacksAndUpdatesWorkspaceState|TestSchemaCommandEmitsMachineReadableContract' -v
go test -count=1 ./service ./internal/cli ./tests/rpc -run 'TestDetachStackEntryMovesSubtreeInMemoryStorage|TestStackDetachRestacksNewStackAndUpdatesWorkspaceState|TestStackDetachEntryCreatesNewStack' -v
go test ./...
go build ./cmd/...
npm --prefix web run build
git diff --check
```

Notes:

- the RPC detach test compiled and was skipped locally because
  `GITSLICE_TEST_DATABASE_URL` was not set
- `npm --prefix web run build` still emits the pre-existing large chunk warning
  for syntax-highlighting/application bundles

## 2026-06-18: Stack Workflow Final Polish

Request:

- answer what is next from the stacked changesets design and keep closing gaps

Decisions:

- hid the legacy `gs cs ...` namespace from Cobra help and removed it from the
  machine-readable command schema, while leaving the low-level commands callable
  for compatibility and diagnostics
- made canonical `gs create` require an explicit `--message` or an interactive
  title prompt; non-interactive/quiet/dumb-terminal runs now fail before doing
  workspace or server work
- added explicit `--all` flags to `gs create` and `gs modify`; the current
  implementation already snapshots all edits, and the flag now makes that
  behavior visible in help/schema
- changed stack-facing CLI/web docs and hints to use canonical commands instead
  of the hidden `gs cs ...` namespace
- added a conservative restack fallback that records a conflict patchset when
  replaying a child entry onto a new base fails, and made `gs restack` switch
  local state to the first conflicted returned entry plus write `.gs/conflicts.json`
- added a web stack-detail child/sibling segmented control so creating a sibling
  is a distinct tree action from creating a child

Verification:

```bash
go test -count=1 ./internal/cli ./service -run 'Test(StackRestackWritesConflictStateAndSwitchesActiveEntry|StackDetachRestacksNewStackAndUpdatesWorkspaceState|SchemaCommandEmitsMachineReadableContract|RequiredCommandMessageRejectsNonInteractiveEmptyValue|RestackConflictsFromEditsRecordsAttemptedPaths|StackMutationAndRestackUseInMemoryStorage)' -v
go test ./...
go build ./cmd/...
npm --prefix web run build
git diff --check
```

## 2026-06-18: Web Stack Patchset And Conflict Details

Request:

- continue closing remaining stacked changeset design gaps after the final
  polish pass

Decisions:

- added a stack detail `Add patchset` panel for the selected stack entry so the
  web surface now exposes separate patchset, child, and sibling actions
- kept the patchset panel intentionally narrow: it uploads one explicit file
  edit through the existing blob API and uses parent patchset metadata when
  updating a child entry
- expanded the restack result view to render server-returned conflict metadata
  from patchsets, including path, class, fingerprint, ours/theirs blob ids, and
  nearest clean ancestor
- left full stack-materialized source browsing/editing as a remaining web
  expansion because it requires reading child entries from parent preview trees
  rather than only accepting an explicit path/content pair

Verification:

```bash
npm --prefix web run build
```

## 2026-06-18: Stack Restack Conflict Materialization

Request:

- continue closing the remaining stacked changeset design gaps

Decisions:

- changed restack conflict recording to preserve a child edit's content hash when
  the replay failure can be tied back to an upsert edit
- made `gs restack` materialize the first conflicted returned entry into the
  workspace, write `.gs/conflicts.json`, and overlay deterministic restack
  conflict markers into the affected working-tree paths
- reused the existing text conflict marker convention, but kept restack marker
  sides explicit when the server did not return side content; this keeps the
  workspace visibly blocked without pretending a full three-way merge was
  available

Verification:

```bash
go test -count=1 ./internal/cli -run 'TestStackRestackWritesConflictStateAndSwitchesActiveEntry' -v
go test -count=1 ./service -run 'TestRestackConflictsFromEditsRecordsAttemptedPaths' -v
```

## 2026-06-18: Stack Preview Tree Reads

Request:

- continue toward full stacked changeset design completion

Decisions:

- added optional `root_tree_id` inputs to repository resolve, list-directory,
  and read-file requests so clients can browse patchset preview trees without
  waiting for the patchset to publish as a commit
- exposed tree-root directory listing through both Postgres and in-memory
  storage using the existing immutable tree store paths
- added a stack detail preview-tree panel that reads the selected entry's
  current patchset `result_tree_id`, browses directories, and opens file
  contents from the materialized stack tree
- kept the existing commit-based source editor unchanged; the new panel provides
  stack-materialized inspection, while richer in-place editing can build on the
  same tree-read API

Verification:

```bash
go test -count=1 ./service -run 'TestServicesRunAgainstInMemoryStorage' -v
go test -count=1 ./internal/storage/memory ./internal/postgres
npm --prefix web run build
git diff --check
go test ./...
go build ./cmd/...
```

## 2026-06-18: Stack Verification Closure

Request:

- finish the remaining stacked changeset design verification and answer what is
  next from the design

Decisions:

- preserved in-memory publish ordering by recording the admission sequence when
  a changeset first transitions to `pending_publish`; publishing now emits
  commit chains in that admission order instead of sorting pending rows by
  timestamp or id
- added direct service coverage for cross-slice stack rejection, stale
  `expected_parent_patchset_id` rejection, and the rule that active descendants
  block parent abandon
- added CLI coverage for ambiguous upward navigation from a multi-child parent,
  stack-tree JSON schema output, and both no-watch and polling submit paths
- added Vitest and Testing Library coverage for the web stack routes so entry
  order, parent links, active entry detail, separate child/sibling/move/patchset
  actions, restack conflict metadata, submit progress, and changeset stack
  backlinks are asserted
- found the real PostgreSQL e2e URL in `.env.local`; a first forced CLI/RPC run
  exposed that already-applied local databases were missing the changeset-level
  `base_kind` column
- added `0013_changeset_base_kind.sql` as an idempotent repair migration and
  also corrected `0012_stacked_changesets.sql` for fresh databases
- reran the stacked RPC e2e tests and the full real PostgreSQL CLI/RPC e2e gate
  successfully after the schema repair

Verification:

```bash
npm --prefix web test
go test -count=1 ./service -run 'Test(StackValidationRejectsMismatchedSliceStaleParentAndParentAbandon|InMemoryPublishPendingPreservesAdmissionOrder)' -v
go test -count=1 ./internal/cli -run 'Test(StackUpRequiresExplicitChildWhenMultipleChildren|StackCommandJSONUsesStackTreeSchema|StackSubmitNoWatchAndPolling)' -v
npm --prefix web run build
gofmt -w $(git diff --name-only -- '*.go')
git diff --check
go test ./...
go build ./cmd/...
npm --prefix web test
go test -count=1 ./tests/cli ./tests/rpc -v
set -a; . ./.env.local; set +a; go test -count=1 ./tests/rpc -run 'TestStackedChangesets|TestStackDetachEntryCreatesNewStack' -v
set -a; . ./.env.local; set +a; go test -count=1 ./tests/cli ./tests/rpc -v
git diff --check
go test ./...
go build ./cmd/...
npm --prefix web run build
npm --prefix web test
```

## 2026-06-18: Stacked Changesets Staging Deploy

Request:

- deploy the completed stacked changesets implementation to staging

Actions:

- built fresh `bin/gitslice-server` and `bin/gs` binaries from the current
  workspace
- restarted the existing PM2 staging process `gitslice-rewrite-staging`; it came
  back online on the expected gRPC and gateway addresses
- deployed the staging web app with Wrangler through `npm --prefix web run
  deploy:staging`
- staged Worker version: `de107331-86ac-4240-9844-23d5623e9e08`

Verification:

```bash
go build -o bin/gitslice-server ./cmd/gitslice-server
go build -o bin/gs ./cmd/gs
npx --yes pm2 restart gitslice-rewrite-staging --update-env
curl -sS -i --max-time 20 -X POST https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Content-Type: application/json' --data '{}'
curl -sS -i --max-time 20 -X OPTIONS https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Origin: https://agenttools.dev' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization,content-type'
npm --prefix web run deploy:staging
curl -sS -i --max-time 20 https://agenttools.dev/stacks
curl -sSL --max-time 20 https://agenttools.dev/assets/index-BqxZn2nl.js | rg -o 'https://api\.agenttools\.dev|/stacks|ChangesetStackService/ListStacks' | sort -u
curl -sS -i --max-time 20 -X POST https://api.agenttools.dev/gitslice.core.v1.ChangesetStackService/ListStacks -H 'Content-Type: application/json' --data '{}'
npx --yes pm2 list
```

## 2026-06-18: Changesets and Stacks UI Grouping

Request:

- fold stack discovery into the changesets workflow instead of presenting
  Stacks as an equal top-level UI concept

Decisions:

- removed the standalone Stacks entry from primary navigation and from the slice
  detail action row
- added a shared Changesets/Stacks view switcher to the Changesets and Stacks
  list pages so stacks remain discoverable inside the changeset review surface
- preserved the existing `/stacks` routes for direct stack links, create,
  restack, and submit flows
- marked `/stacks` and `/cs` URLs as part of the Slices section in the top bar,
  matching the existing Changesets behavior

Verification:

```bash
npm --prefix web test
npm --prefix web run build
git diff --check
```

## 2026-06-19: Dependent Changesets Product Model

Request:

- remove the public stack concept, stop preserving backward compatibility for
  stack/restack labels, update the implementation plan, and update the stacked
  changesets design document

Decisions:

- made dependent changesets and base changesets the public product model; stack
  remains an internal service/storage implementation detail for this pass
- changed visible CLI commands to `gs deps`, `gs update-dependents`,
  `gs create --base`, `gs insert --base`, and
  `gs submit --with-dependencies`
- changed visible web routes/copy from stacks/restack to dependency trees,
  dependent updates, and base changesets
- removed the separate Changesets/Stacks UI tab surface from the changesets
  workflow
- changed CLI structured output and schema to expose `dependency_id`,
  `dependency_tree`, `changesets`, `base_changeset_id`,
  `base_patchset_id`, and `updated_changesets`
- changed user-visible submit block reasons from stack-parent/restack language
  to base-changeset/base-update language while preserving old-code display
  mapping for any existing data

Verification:

```bash
gofmt -w internal/cli/cli.go internal/cli/cli_test.go service/changeset_stack.go service/memory_service_test.go internal/storage/memory/store.go internal/postgres/changeset_store.go tests/rpc/stacked_changesets_test.go
go test ./internal/cli ./service
npm --prefix web test -- StackPages.test.tsx
go test ./...
go build ./cmd/...
npm --prefix web run build
npm --prefix web test
```

## 2026-06-19: Changeset Detail Patchset Comparison

Request:

- remove stack/dependency object framing from the changeset detail UI and let
  users compare any two patchsets from a changeset

Decisions:

- kept base/dependent state visible as a direct `Base changeset` link on the
  changeset detail header instead of a dependency breadcrumb or chip
- added a patchset comparison panel to the changeset detail page that lists all
  patchsets and drives the diff viewer through `Diff base` and
  `Target patchset` selectors
- used `Recorded base` for the stored patchset materialization base; selecting a
  patchset as the diff base sends `from_patchset` and `to_patchset` to
  `DiffChangeset` without changing the changeset's stored base
- updated the dependent changesets and web interface design docs so patchset
  comparison is documented as changeset-detail review state, not a stack or
  dependency object workflow

Verification:

```bash
npm --prefix web test -- StackPages.test.tsx
npm --prefix web test
npm --prefix web run build
git diff --check
```

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Gs CLI Agent Skill Draft

Request:

- draft an agent skill for operating the `gs` CLI

Decisions:

- added a self-contained draft skill at `skills/gs-cli/SKILL.md` with
  `agents/openai.yaml` metadata rather than installing it into the user's global
  skills directory
- based the command guidance on the implemented `gs schema` surface instead of
  older design examples when they disagreed
- documented top-level changeset commands such as `gs create`, `gs modify`, and
  `gs submit`, while calling out that sync conflict cleanup currently still uses
  the hidden compatibility command `gs cs update`
- added explicit concurrent-agent guidance: allocate one disposable workspace per
  logical task, avoid concurrent mutation of the same `.gs/` state, share the
  object cache only as an optimization, and coordinate multi-agent review through
  separate changesets or dependent changesets

Verification:

```bash
python3 /home/nic/.codex/skills/.system/skill-creator/scripts/quick_validate.py /home/nic/workspace/slices/skills/gs-cli
go run ./cmd/gs schema --jq '.commands[] | select(.use == "gs create" or .use == "gs modify" or .use == "gs submit [changeset]" or .use == "gs slice update <slice|account:slice>") | {use, flags}'
```

## 2026-06-19: Anonymous Public Slice Reads

Request:

- make the public slice at `/slices/slice_nic_home` accessible without a signed
  in web session

Decisions:

- changed the gRPC auth interceptor to attach a subject when a bearer token is
  present, but to let missing-token requests reach service-level authorization;
  malformed bearer headers still fail as unauthenticated
- moved public slice read authorization ahead of the non-empty subject check so
  `visibility=public` truly means readable without authentication
- kept unscoped repository reads account-member scoped; anonymous source reads
  must name a public slice, and `ResolvePath`/`ReadFile` now accept an optional
  `slice` field to authorize and constrain those reads
- made the web `/slices/{id}` route public while keeping the rest of the app
  behind `RequireAuth`; anonymous slice detail views render read-only and hide
  edit/settings/changeset actions

Verification:

```bash
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
protoc --grpc-gateway_out=. --grpc-gateway_opt=paths=source_relative --grpc-gateway_opt=generate_unbound_methods=true proto/core/v1/*.proto
gofmt -w internal/authz/authz.go internal/authz/authz_test.go server/server.go server/server_test.go service/auth.go service/repository.go service/slice.go service/memory_service_test.go
go test ./internal/authz
go test ./server
go test ./service -run 'TestPublicSliceReadsAllowAnonymousContext|TestSimpleServiceMethodsUseInMemoryStorage|TestRepositoryReadFileRejectsNegativeRange|TestRepositoryListDirectoryPaginationUsesCursor'
npm --prefix web run build
go test ./...
go build ./cmd/...
```

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Mobile Changeset Review Layout

Request:

- simplify changeset detail for mobile diff review by reducing header and
  patchset metadata weight, making patchset comparison draggable, and
  prioritizing the changed-file list

Decisions:

- constrained the changeset title to one visible line and moved secondary
  actions behind a compact mobile actions toggle
- replaced the patchset metadata list with a horizontal timeline of patchset
  dots and draggable `From`/`To` handles; hidden selects remain for exact
  keyboard/screen-reader selection and existing test coverage
- changed the diff viewer to show the changed-file tree by default on mobile,
  with diff bodies behind a `Show diff`/`Hide diff` toggle; selecting a file
  reveals its diff
- increased the mobile file-tree viewport height so the file list, not metadata,
  gets the majority of the screen

Verification:

```bash
npm --prefix web test -- StackPages.test.tsx
npm --prefix web run build
git diff --check
```

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Public Slice Refs In Web URLs

Request:

- stop exposing internal `slice_...` ids in web slice URLs

Decisions:

- changed slice detail and settings routes from internal-id URLs to public
  `account/slice` URLs: `/slices/{account}/{slice}` and
  `/slices/{account}/{slice}/settings`
- kept internal slice ids in the RPC layer where required by mutation APIs; web
  pages now resolve public route params through `SliceService.ResolveSlice` and
  use `slice.id` only after the slice loads
- updated slice list/create redirects, changeset breadcrumbs, and CLI-generated
  `web_url`/`view:` links to build URLs from `SliceRef` instead of `slice.Id`
- TypeScript verification caught that `Breadcrumb` required indexed record
  params, so its `params`/`search` props were loosened to match the component's
  router pass-through behavior

Verification:

```bash
gofmt -w internal/cli/cli.go
go test ./internal/cli
npm --prefix web run build
npm --prefix web test
git diff --check
```

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Signed-Out Public Slice Web Reads

Request:

- fix the web public-slice page still showing `Could not load slice` with
  `missing authorization bearer token` when visited without signing in

Decisions:

- changed the shared web API hook to treat auth as optional: it now asks Clerk
  for a token only after Clerk is loaded and the session is signed in, so
  signed-out public reads are sent as truly anonymous RPCs with no
  `Authorization` header
- delayed the slice detail page's initial `ResolveSlice` and follow-up
  `GetRef` query until Clerk has resolved the session state; this avoids
  caching an anonymous failure while preserving anonymous reads for public
  slices after Clerk reports signed out
- added focused Vitest coverage for the API hook to assert signed-out calls do
  not request a token and signed-in calls still send `Bearer <token>`

Verification:

```bash
npm --prefix web test -- useApi.test.tsx
go test ./server ./service -run 'TestAuthInterceptorAllowsMissingBearerForServiceLevelAuth|TestAuthInterceptorRejectsMalformedBearer|TestPublicSliceReadsAllowAnonymousContext'
npm --prefix web run build
```

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Public Slice History And Changesets

Request:

- if a slice is public, its changeset list and history should also be public

Decisions:

- changed changeset read RPCs (`GetChangeset`, `ListChangesets`, and
  `DiffChangeset`) to accept an optional subject and rely on existing
  slice-scoped read authorization, so anonymous reads are allowed only when the
  authoring slice is public
- kept changeset write and review actions authenticated; the web changeset
  detail route is public for read-only access, but submit/review controls are
  hidden for signed-out users
- updated the slice history drawer to always request slice-scoped changesets
  for the current slice when opened; public slices can now show commit history
  and related changesets without requiring sign-in
- documented that changeset list/detail/diff visibility follows the authoring
  slice's read visibility

Verification:

```bash
gofmt -w service/changeset.go service/memory_service_test.go tests/rpc/slice_test.go
go test ./service -run TestPublicSliceReadsAllowAnonymousContext
set -a; . ./.env.local; set +a; go test -count=1 ./tests/rpc -run TestRPCSliceVisibilityRolesAndBlobScopeAuthorization -v
npm --prefix web test -- StackPages.test.tsx
go build ./cmd/...
go test ./...
npm --prefix web run build
npm --prefix web test
git diff --check
```

Test note:

- an initial full `npm --prefix web test` run timed out while the web build was
  running at the same time; rerunning the full web test suite by itself passed.

Build note:

- `npm --prefix web run build` completed successfully and still reports the
  existing Vite large-chunk warning for generated assets.

## 2026-06-19: Public Slice Changesets Link

Request:

- make the changeset button visible on public slice detail pages

Decision:

- changed the slice detail toolbar so `Changesets` is visible to all readers,
  while keeping `Settings` and mutation controls behind edit authorization

Verification:

```bash
npm --prefix web test -- StackPages.test.tsx
npm --prefix /tmp/gitslice-slice-link-build.*/web run build
```

Build note:

- the production web build was run in a clean temporary worktree with only this
  patch applied because the main workspace contains unrelated dirty web edits.

## 2026-06-19: Public Slice Changesets List Is Anonymous-Readable

Request:

- the changeset list page for a public slice (e.g.
  `/changesets?slice=nic:home`) returned 401 for signed-out users

Diagnosis:

- the API already serves `ListChangesets`/`GetChangeset`/`DiffChangeset`
  anonymously for public slices (verified with anonymous `curl` against
  production, all returned 200). The block was purely client-side: the
  `/changesets` route lived under `appRoute`, whose `RequireAuth` redirects
  signed-out users to `/login`, while the detail route `/cs/$id` already sat
  under `publicAppRoute`.

Decision:

- moved `changesetsRoute` to `publicAppRoute` so the list renders for anonymous
  readers, mirroring `sliceDetailRoute` and `changesetShortRoute`
- gated the per-row `Merge` action (and its column) behind `isSignedIn`, the
  same `canManage`/`canUseReviewActions` pattern used on the slice and
  changeset detail pages, so reads are public but writes stay authenticated

Verification:

```bash
npm --prefix web run build   # tsc -b + vite build
npm --prefix web test
```

## 2026-06-20: Storage GC Dry-Run Reachability Reporter (`gs admin gc --dry-run`)

Request:

- MVP scope (`00_product.md` §8) includes "correctness-first storage lifecycle
  and GC", but there was no GC at all. A live R2-backed staging deploy is
  accumulating orphaned staged blobs, abandoned patchsets, and unreachable tree
  nodes with no way to even observe them. Goal: a conservative, report-only
  first step.

Decision:

- Added `*DB.ReportUnreachable(ctx, ObjectReader, GCOptions) (GCReport, error)`
  in `internal/postgres/gc.go`. It is **report-only** — it never deletes.
- Reachability roots, deliberately over-inclusive so the report can safely
  inform a future deletion pass (under-report orphans, never over-report):
  every ref → commit → root tree walk; every NON-abandoned changeset and its
  patchsets (edit blobs, path-base blobs/trees, conflict content hashes,
  base/result preview trees, base commits, submitted commit roots); every
  `pending_publish` row. Unknown/unrecognized changeset states are treated as
  live; only abandoned/terminal-discarded states are excluded as roots.
- `AbandonedPatchsets` are reported by patchset id (their blobs may still be
  shared/reachable, so we report the patchsets, not their blobs).
- Tree-node orphan enumeration is explicitly limited: the current `ObjectReader`
  can read by key but cannot *list* object-store tree keys, so the report sets
  `TreeNodeEnumerationLimited` and a note rather than guessing. Closing this
  needs an object-store List capability (future work, kept off this change to
  avoid touching the shared object-store interfaces).
- CLI: `gs admin gc --dry-run [--json] [--sample-limit N]` under the existing
  `admin` group, mirroring `gs admin rebuild-indexes` — it connects DIRECTLY to
  Postgres (`GITSLICE_DATABASE_URL`) and the filesystem object store
  (`GITSLICE_OBJECT_STORE_ROOT`); there is no admin gRPC. `--dry-run` is
  required (deletion is future work), mirroring `rebuild-indexes` requiring
  `--yes`.

Verification:

```bash
gofmt -l internal/postgres/gc.go internal/cli/cli.go        # clean
go build ./... && go vet ./internal/postgres/... ./internal/cli/...
GITSLICE_TEST_DATABASE_URL=... go test ./internal/postgres/... ./internal/cli/...
#   internal/postgres TestReportUnreachableConservativeRoots passes against
#   real Postgres (skips cleanly when the DB env var is unset)
# CLI smoke: `gs admin gc` without --dry-run returns the guidance error;
#   `gs admin gc --help` shows the dry-run/json/sample-limit flags.
```

## 2026-06-20: In-Process Rate Limiting, Quota Protection, and `/metrics` Gating

Request:

- The server now has a live, internet-reachable staging deploy
  (`api.agenttools.dev`) with self-serve signup. Abuse protection that
  `future_work.md` deferred ("rate limits and quota controls for uploads,
  changesets, projection requests, Git compatibility endpoints, and API
  clients"; unauthenticated `/metrics`) is now load-bearing.

Decision:

- New dependency-free, concurrency-safe keyed token-bucket limiter in
  `internal/ratelimit` (lazy refill, lazy TTL eviction of idle keys, no
  background goroutine). Zero/negative rate disables it. No new third-party
  deps (deliberately avoided `golang.org/x/time/rate`).
- `server/ratelimit.go` adapts it: gRPC unary + stream interceptors keyed by
  authenticated subject id (via `authctx.SubjectID`, the same value
  `authInterceptor` sets) falling back to peer IP, placed AFTER `authInterceptor`
  in the chain so the subject is known; health-check methods are exempt. HTTP
  middleware keyed by client IP (best-effort first `X-Forwarded-For` hop, since
  staging runs behind a proxy) wraps the JSON gateway and git HTTP handlers.
  Rejections return `codes.ResourceExhausted` / HTTP 429 and increment
  `gitslice_ratelimit_rejected_total{transport}`.
- `/metrics` gated behind an optional `GITSLICE_METRICS_TOKEN` (bearer or
  `?token=`); when unset it stays open for backward compat but logs one warning.
- Config (`server/config.go`) adds env-driven fields with a global
  `GITSLICE_RATELIMIT_DISABLED` switch. **Per-subject defaults are an anti-abuse
  ceiling, not fairness throttling**, so they sit well above a single
  authenticated user's legitimate bulk traffic: `gs import` uploads blobs
  concurrently as one unary/stream `UploadBlob` per blob, and 50 RPS would
  reject a large import (`ResourceExhausted`, no client retry → failed import).
  Defaults: subject **500 RPS / 1000 burst**, HTTP per-IP 30 RPS / 60 burst.
- Test harnesses build `server.Config` literals with zero RPS fields, so the
  limiter is pass-through in tests unless explicitly enabled; the new
  per-subject defaults only apply via `ConfigFromEnv` (production/staging).

Verification:

```bash
gofmt -l internal/ratelimit/ server/ratelimit.go server/server.go \
  server/gateway.go server/config.go                          # clean
go build ./... && go vet ./internal/ratelimit/... ./server/...
go test ./internal/ratelimit/... ./server/...                 # pass
# e2e against real server + Postgres (defaults via ConfigFromEnv not tripped):
GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/cli ./tests/rpc
#   ok tests/cli (102s), ok tests/rpc (62s)
```

## 2026-06-21: Bring Your Own Agent — Server Foundation (Phase 1)

Goal: let a user run their own coding agent (`gs agent start`, codex runtime) on
their machine and drive it from the slice detail page's Agents tab, streaming
conversation traffic between the browser and the daemon via the central server.
See design/16_bring_your_own_agent.md for the full design.

This entry covers Phase 1: the server-side foundation (proto, data model,
storage, relay hub, wiring, e2e). CLI daemon and web tab follow in later phases.

Architecture decision — relay over a daemon-held bidi stream. The daemon runs
behind NAT with no inbound connectivity, so it cannot be dialed. Instead it holds
one persistent outbound `AgentService.Connect` bidirectional stream; the server
is a stateless relay (`service/agent_hub.go`) that routes between the browser
(unary + server-streaming `StreamConversation`, surfaced through the gateway) and
the daemon, keyed by conversation id. All conversation events are persisted with
a per-conversation monotonic `seq` (`agent_conversation_events`), so history
reloads from Postgres and a reconnecting web stream replays from `after_seq` then
tails live. Daemon scope is account-wide; each conversation binds to one slice.

New surface:
- `proto/core/v1/agent.proto` (+ generated stubs/gateway).
- Migration `0014_agents.sql`: `agent_daemons`, `agent_conversations`,
  `agent_conversation_events`.
- `storage.AgentStore` (interface + memory + postgres impls).
- `service.AgentService` + `agentHub`; wired into `service.New`, gRPC
  registration, and the gateway.

Bug found + fixed — `serverHandlerTransport.Drain() is not implemented` panic at
shutdown. gRPC is multiplexed over HTTP via `grpcServer.ServeHTTP` (h2c handler
transport), which does not implement `Drain()`. `grpcServer.GracefulStop()`
therefore panics whenever a server stream is still open at shutdown. No prior
streaming RPC was long-lived enough to be open at stop, but the daemon Connect
stream always is. Fixed in `server/server.go` by bounding the HTTP drain with
`serverShutdownTimeout` (5s) and replacing `GracefulStop()` with `Stop()` (the
combined HTTP server already drains in-flight requests gracefully first).

Verification:
```bash
GITSLICE_TEST_DATABASE_URL=... go test -count=1 -run TestAgentConversationRelay ./tests/rpc -v
GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/rpc ./tests/cli
go test ./...
# all ok; new tests/rpc/agent_test.go drives an in-test echo daemon through the
# full register -> create conversation -> send -> echo -> stream + replay path.
```

## 2026-06-21: BYOA — Conversations Linked to Patchsets

Goal: make the agent conversation that produced a change viewable for every
changeset and patchset. For each patchset you can see the exact exchange that
caused it.

Phases 2 (CLI daemon) and 3 (web Agents tab) were implemented by delegated codex
agents in worktrees and integrated after the main agent re-ran build/test/lint.
This entry covers the conversation↔patchset linkage built on top.

Design — per-patchset linkage with a server-computed seq cutoff. Each patchset
records `authoring_conversation_id` and `authoring_conversation_seq` (migration
0015). Patchset N's exchange is the conversation events with
`prev_cutoff < seq <= seq[N]`, where prev_cutoff is the prior patchset's cutoff
for the same conversation. The CLI never tracks seqs: it passes only the
conversation id, and the server stamps the conversation's current
`LatestEventSeq` at patchset-creation time, which (because the daemon persists a
turn's events before a patchset is captured) is exactly the end of that turn.

Surface:
- proto: `Patchset.authoring_conversation_id/seq`,
  `UpdateChangesetRequest.conversation_id`,
  `AgentService.GetConversationEvents(conversation_id, after_seq, before_seq)`.
- storage.AgentStore: `LatestEventSeq`, `ListEventsRange` (memory + postgres).
- ChangesetService gains an AgentStore; `UpdateChangeset` validates the
  conversation belongs to the changeset slice and stamps the link.
- CLI: `WorkspaceConfig.ConversationID`, hidden `workspace init
  --agent-conversation`, `cs update` forwarding, and `gs cs conversation
  [changeset] [--patchset N]`. The daemon stamps the conversation id at
  hydration so any `gs cs` run in the workspace links automatically.
- web: "Agent conversation" panel on the changeset detail page driven by the
  selected patchset's recorded conversation + seq range.

Verification:
```bash
GITSLICE_TEST_DATABASE_URL=... go test -count=1 -run 'TestPatchsetConversationLink|TestAgentConversationRelay' ./tests/rpc -v
GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/rpc      # full, ok 55s
go test ./...                                                     # ok
cd web && npx tsc --noEmit && npx vitest run && npm run build     # all ok
# TestPatchsetConversationLink asserts patchset cutoffs (seq 2 then 3 across two
# UpdateChangeset calls) and that GetConversationEvents returns the right ranges.
```

## 2026-06-21: BYOA — Per-Turn Auto-Capture (Phase 4 complete)

Goal: close out Phase 4 so an agent's edits automatically become a
conversation-linked patchset without the user running gs by hand.

Added a hidden `gs cs capture` command (`runChangesetCapture`): it snapshots the
workspace edits, is a no-op when there are none (so it can run every turn), and
either creates the changeset (first use) or adds a patchset, forwarding
`WorkspaceConfig.ConversationID` so the patchset is linked. Also fixed
`runChangesetCreate` to forward the conversation id on its embedded first
patchset (previously unlinked).

The daemon (`internal/cli/agent.go`) now calls `gs cs capture` after each
successful turn via a new `runWorkspaceGS` helper, surfacing the result (e.g.
"captured changeset X patchset N") as a system status event in the conversation.
Capture is best-effort: failures become a status/error event rather than failing
the turn. `guardChangesetCreate` rejects a second create on an existing draft, so
capture detects an active draft changeset and updates it instead.

Verification:
```bash
GITSLICE_TEST_DATABASE_URL=... go test -count=1 -run TestChangesetCaptureCreatesThenUpdates ./tests/cli -v
GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/cli ./tests/rpc
go test ./...
# capture is a no-op on a clean workspace, creates patchset 1 on first edits,
# adds patchset 2 on the next edits (same changeset).
```

## 2026-06-21: BYOA - Web Capture Status Links

Goal: make the web agent conversation clearly surface changesets and patchsets
created by per-turn auto-capture, then verify the existing multi-patchset agent
flow still works.

The server and CLI daemon already create one draft changeset per agent
conversation workspace and append later agent turns as additional patchsets via
`gs cs capture`. The web chat previously rendered the daemon's capture status as
plain text, so the user had to manually copy the short changeset id. The chat
now recognizes the daemon's exact status format,
`captured changeset <id> patchset <n>`, and renders it as a "Captured patchset"
message with a direct `/cs/<id>` link. The parser is intentionally narrow so
ordinary system status text is not converted into navigation.

Added `AgentConversation.test.tsx` to stream a capture status event through the
component and assert that the patchset label and changeset link render.

Verification:
```bash
cd web && npm run build
cd web && npx vitest run --environment jsdom src/components/slices/AgentConversation.test.tsx src/components/slices/AgentsTab.test.tsx
go test -count=1 -run 'TestPatchsetConversationLink|TestAgentConversationRelay' ./tests/rpc -v
go test ./...
go build ./cmd/...
cd web && npx vitest run --environment jsdom
```

Results: web build, full web tests, `go test ./...`, and `go build ./cmd/...`
passed. The targeted RPC command compiled and ran, but the real Postgres RPC
tests skipped in this environment because `GITSLICE_TEST_DATABASE_URL` is not
set; those tests remain the right end-to-end gate when a local Postgres URL is
available.

## 2026-06-21: BYOA - Staging Agent Chat Recovery

Goal: fix staging agent chat after the browser showed "Failed to fetch" /
stalled chat behavior for the `nic` account.

Findings:
- The staging API CORS preflight and authenticated AgentService calls from
  `https://agenttools.dev` were healthy.
- The first web message did reach the daemon and Codex responded; events were
  persisted, including a captured patchset. Shortly afterward the daemon process
  exited with `RST_STREAM INTERNAL_ERROR` from the long-lived `Connect` stream,
  leaving the daemon offline.
- Existing conversations created before the daemon restart are not recoverable by
  a fresh process because the daemon's in-memory conversation workspace map is
  process-local. A reconnect inside the same process is therefore required for
  transport resets.
- `SendAgentMessage` currently persists user messages even when the daemon is not
  connected; this should be tightened in a future server-side fix so the browser
  gets a clear unavailable state instead of a message that no daemon can process.

Changes:
- `gs agent start` now keeps a single daemon object alive and reconnects its
  server `Connect` stream after transient stream errors, preserving the
  conversation/workspace map across reconnects. Direct send-queue access was
  guarded so runtime output during disconnects returns a send error instead of
  risking a nil queue panic.
- Rebuilt `/home/nic/.local/bin/gs-staging-agent` and restarted the staging
  daemon for account `nic` with daemon id
  `agent_4961b7574c17f7180c1ac4968bb540f3`.
- Created a fresh `ready` conversation
  `conv_d9b4f329f4b6a00af7fb840ca85f9177` on `nic:home` for the live daemon.
- Updated the web Agents tab to sort conversations newest-first, so the fresh
  valid conversation is selected before stale pre-restart conversations.
- Deployed the staging web app; live `agenttools.dev` now serves the bundle with
  the capture-link code and newest-first conversation behavior.

Verification:
```bash
go test ./internal/cli
go build ./cmd/...
cd web && npx vitest run --environment jsdom src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
cd web && npm run build
npm --prefix web run deploy:staging
/home/nic/.local/bin/gs-staging-agent agent status --json
curl -sS --max-time 20 https://agenttools.dev/ | rg -o '/assets/index-[^"]+\.js'
curl -sS --max-time 20 https://agenttools.dev/assets/index-Dov95Nin.js | rg -o 'Captured patchset|captured changeset'
curl -sS -X POST https://api.agenttools.dev/gitslice.core.v1.AgentService/SendAgentMessage ...
curl -sS -X POST https://api.agenttools.dev/gitslice.core.v1.AgentService/GetConversationEvents ...
```

Results: the patched daemon is online, the fresh `ready` conversation is
hydrated locally, a test message through staging returned Codex `OK` events, the
daemon stayed online after the turn, focused web tests passed, the web build and
deploy passed, and `go build ./cmd/...` passed.

## 2026-06-21: BYOA - Agent Page Conversation Sidebar

Goal: optimize the slice Agents page so conversation navigation is a toggleable
sidebar, the new-conversation action lives with that sidebar, and verbose agent
trace/tool output does not dominate the chat transcript.

Changes:
- `AgentsTab` now renders conversation navigation as a labelled complementary
  sidebar with a `Hide conversations` / `Show conversations` toggle. The main
  chat panel expands to the full width when the sidebar is hidden.
- The new-conversation entry point moved to the top of the sidebar. It opens the
  daemon/title form in place and closes after a successful create.
- `AgentConversation` accepts a small toolbar slot for page-level controls and
  groups consecutive trace-like events (`delta`, reasoning/thinking, tool calls,
  tool output, and tool-role events) into collapsed detail blocks by default.
  Normal user/agent messages and capture-status links remain expanded.
- Focused component tests now cover sidebar toggling, sidebar-local create form
  placement, newest-conversation selection, capture links, and collapsed trace
  rendering.

Verification:
```bash
cd web && npm test -- src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
cd web && npm test
cd web && npm run build
cd web && npm test -- src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
```

Results: focused component tests passed (2 files, 5 tests), the full web test
suite passed (5 files, 16 tests), and the production build passed. The build
still emits the existing Vite/Nitro dependency and large-chunk warnings but
exits successfully.

## 2026-06-21: BYOA - Live Thinking Bubble Ordering

Goal: fix the web agent chat so a live reasoning/thinking bubble appears at the
point where it arrived in the conversation instead of always rendering at the
bottom of the transcript.

Decision: keep ephemeral deltas out of the persisted `events` array, but store
each live delta with a local anchor: the latest persisted conversation `seq` at
the moment that live item first arrives, plus a local arrival order. The render
merge inserts live deltas after their anchor seq and before later persisted
events. This preserves the server model where ephemeral deltas do not consume
conversation seqs, while making the browser transcript chronological during a
live turn.

Bug found during verification: React may batch state updater evaluation after
later stream events have advanced refs. Capturing the live delta's `afterSeq`
outside the `setLiveDeltas` updater is necessary; otherwise the bubble can still
anchor to the end of the transcript.

Verification:
```bash
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
npm --prefix web test -- src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
npm --prefix web run build
```

Results: focused and adjacent web component tests passed, and the production
build passed. The build still emits existing Vite/Nitro dependency and
large-chunk warnings but exits successfully.

## 2026-06-21: BYOA - Persist Runtime Thinking Deltas

Goal: persist agent thinking/reasoning token streams instead of treating them as
live-only browser state.

Decision: runtime delta events (`message_delta`, `reasoning_delta`) now go
through the same `AgentStore.AppendEvent` path as finalized agent events. That
assigns every delta a normal per-conversation `seq`, so reloads and patchset
conversation ranges can include the reasoning/thinking output that was visible
during the turn. `item_id` is now stored on `agent_conversation_events` so
clients can still coalesce token snapshots with the finalized runtime item.

Schema and API notes:
- added migration `0016_agent_event_item_id.sql`
- updated `AgentStore.AppendEvent` to accept `itemID`
- updated Postgres and memory stores to read/write `ConversationEvent.item_id`
- regenerated `proto/core/v1` after updating the `agent.proto` comments
- the web chat now treats persisted deltas as coalescable stream entries while
  still advancing its persisted-seq cursor

Verification:
```bash
protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative --go-grpc_opt=require_unimplemented_servers=false proto/core/v1/*.proto
protoc --grpc-gateway_out=. --grpc-gateway_opt=paths=source_relative --grpc-gateway_opt=generate_unbound_methods=true proto/core/v1/*.proto
go test ./service -run TestAgentServicePersistsRuntimeDeltas -v
go test -count=1 ./service
go test ./service ./tests/rpc
go test -count=1 -run TestAgentConversationPersistsRuntimeDeltas ./tests/rpc -v
go test ./...
go build ./cmd/...
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx src/components/slices/AgentsTab.test.tsx
npm --prefix web run build
```

Results: local Go tests/build, focused service/RPC tests, focused web tests, and
the production web build passed. The build still emits existing Vite/Nitro
dependency and large-chunk warnings but exits successfully. The real Postgres
RPC e2e gate was not run locally because `GITSLICE_TEST_DATABASE_URL` is unset
and there is no `env.local`; the new RPC test will exercise the Postgres path
when that gate is configured.

## 2026-06-21: BYOA - Collapse Persisted Thinking Trace

Goal: make thinking/reasoning trace output collapsed by default, matching the
existing tool-call trace treatment.

Decision: keep only assistant `message_delta` events on the live streaming
bubble path. `reasoning_delta` events now stay in the normal conversation event
list, where the existing trace grouping renders them inside collapsed
`<details>` blocks alongside nearby tool activity. The expanded live `Thinking`
bubble was removed because it was the path causing persisted thinking to stay
open in the transcript.

Verification:
```bash
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
npm --prefix web test -- src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
npm --prefix web run build
```

Results: the focused conversation test passed (6 tests), the adjacent Agents
page and conversation tests passed (13 tests), and the production web build
passed. The build still emits the existing Vite/Nitro dependency and
large-chunk warnings but exits successfully.

## 2026-06-21: BYOA - Agent Stream Header Reconnect

Goal: make web agent stream failures visible even in long conversations and
recover from transient stream stops without requiring the user to notice and
click a transcript-local retry action.

Decision: `AgentConversation` now renders stream-stop state in the conversation
header as an accessible live status block, outside the scrollable transcript.
Stream errors and unexpected stream completion schedule an automatic reconnect
after a short delay, while the manual `Reconnect now` button remains available
for an immediate retry. Retries still re-stream from `after_seq = 0` and rely on
the existing event de-duplication so partial transcript state remains robust
across persisted replay.

Verification:
```bash
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
npm --prefix web test -- src/components/slices/AgentsTab.test.tsx src/components/slices/AgentConversation.test.tsx
npm --prefix web test
npm --prefix web run build
```

Results: focused conversation tests passed (6 tests), adjacent Agents page and
conversation tests passed (13 tests), the full web test suite passed (24 tests),
and the production web build passed. The build still emits the existing
Vite/Nitro dependency and large-chunk warnings but exits successfully.

## 2026-06-24: Web Agent Conversation Share URLs

Goal: put the selected web agent conversation id in the URL and allow public
slice conversation links to render a read-only transcript for anonymous users.

Decision: moved the agents route under the public app route and added
`/slices/$account/$slice/agents/$conversationId` with an SSR best-effort
`getConversation` prefetch. Signed-in users still resolve the slice and render
the full `AgentsTab` experience; anonymous users with a conversation id skip
auth-only list calls and load just that conversation in a read-only
`AgentConversation`.

Implementation note: `AgentsTab` keeps its internal selection state but now
syncs down from an optional URL prop and calls an optional selection callback
when default-selecting, clicking, or creating conversations. The default
selection waits for the conversation list query to settle so a URL-provided id
is not cleared before the list arrives.

Verification:
```bash
cd web
npm ci
npx tsc -p tsconfig.app.json --noEmit
npm run test --silent
npm run build
```

Results: install, TypeScript, full web tests, and production build passed. The
web package has no `lint` script. The build still emits existing Vite/Nitro
dependency and large-chunk warnings but exits successfully.

## 2026-06-24: Narrow Submit Requirement Freshness Hash

Goal: stop visibility-only slice definition edits from forcing open changesets
to refresh, while preserving submit blocking when included paths, required
approvals, or required checks change.

Decision: added a storage-level submit-requirements hash that includes only
included paths, required approval count, and required checks. The existing full
slice definition hashes remain unchanged and still include visibility/version
for `UpdateSliceDefinition` optimistic concurrency and projection identity.

Verification:

```bash
gofmt -l .
go build ./...
go vet ./...
go test ./internal/storage/... ./service/... ./internal/postgres/... ./internal/storage/memory/...
go test ./tests/rpc/ -run 'SubmitRequirements|HashDrift|Visibility'
go test ./tests/rpc/ -run 'SubmitRequirements|HashDrift|Visibility' -v
```

Results: formatting, build, and package tests passed. The focused RPC command
compiled the package, but the matching real Postgres tests were skipped because
`GITSLICE_TEST_DATABASE_URL` is not set in this environment; the verbose rerun
confirmed the skip reason. `go vet ./...` failed on existing protobuf copy-lock
warnings in service and in-memory clone helpers; no new submit-requirements hash
warnings were reported.

## 2026-06-26: Agent Workspace Links and Persisted Message Deltas

Goal: fix the public agent transcript where workspace file links pointed at
local `/tmp/.../conversations/<id>/...` paths and persisted `message_delta`
events rendered as growing-prefix duplicate messages.

Decision: keep `gsfile:` as the preferred agent instruction, but make
read-time transcript link rewriting also recognize absolute paths under the
current conversation workspace marker. This repairs existing persisted
transcripts without mutating stored event text. On the web client, persisted
`message_delta` snapshots now coalesce by `item_id` the same way live deltas do;
the finalized `message` removes its prior snapshots.

Follow-up decision: normalize agent `message_delta` and final `message` events
in the local daemon before they are sent to the server. If Codex emits a
Markdown link to an absolute path under the hydrated conversation workspace, the
daemon converts it to a slice-relative `gsfile:` link. The read-time server
fallback remains for legacy transcripts and for any client that bypasses the
current daemon.

Verification:

```bash
go test ./internal/cli -run 'TestCodexRuntimeWorkspaceLinksNormalizeStreamAndFinal|TestNormalizeAgentWorkspaceEventLinks'
go test ./internal/cli
go test ./service -run 'TestRewriteAgentFileLinks|TestRewriteConversationLinksClonesLinkedEvents|TestRewriteConversationLinksClonesAbsoluteWorkspaceLinks'
go test ./service
go test ./...
go build ./cmd/...
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
npm --prefix web run build
```

Results: focused fake Codex daemon-normalization tests, the full CLI package
test, focused link-rewrite tests, the full service package test, the focused
agent conversation component test, the full Go test suite, the command build,
and the web production build passed. The web build still emits existing
Vite/Nitro dependency and chunk-size warnings.

## 2026-06-26: Captured Patchset Link Rehydration

Goal: fix agent file links so a streamed message points at the captured
changeset and exact patchset when the referenced file is in a future captured
patchset, and fix the transcript display when a runtime only emits cumulative
`message_delta` events without a final `message`.

Finding: the live conversation `conv_f9eefa29ddf07dbd07af67c6f24884be` captured
changeset `52eb09450e` at patchset
`ps_d0d26d96009b73071ed010c1a74a9b4f`, but the persisted patchset changed path
was stored as `/nic/realtime/README.md` while the rewritten workspace link was
matched as `nic/realtime/README.md`. That slash mismatch made the server fall
back to the slice file URL instead of the changeset URL.

Decision: keep server-side read-time link rewriting as the source of truth for
`gsfile:` and repaired workspace links. Patchset changed-path comparisons now
normalize both sides before matching. The web client rehydrates by refetching
the server-resolved transcript after a capture status, rebuilding the coalesced
event list, and clearing live deltas so no-final-message turns still upgrade in
place. Persisted agent `message_delta` bubbles hide the internal event type.

Verification:

```bash
go test ./service -run TestRewriteAgentFileLinks
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
go test ./service
go test ./...
go build ./cmd/...
npm --prefix web run build
```

Results: focused server link-rewrite tests, focused web transcript tests, the
full service package, the full Go test suite, command builds, and web production
build passed. The web build still emits existing Vite/Nitro dependency and
chunk-size warnings.

## 2026-06-26: Canonical Slice File Links From Agent Transcripts

Goal: fix agent transcript slice fallback links like
`/slices/nic/realtime?path=nic%2Frealtime%2Fsrc%2Fprotocol.rs%3A46`, which
treated a line suffix as part of the file path and omitted the canonical leading
slash expected by the slice file view.

Decision: keep changeset diff deep links using the existing slashless `file=`
value, but encode slice fallback links with a slash-prefixed repository path in
the `path=` query parameter. Agent link targets are percent-decoded before path
cleaning, and trailing `:line`, `:line:column`, or `:line-line` suffixes are
stripped before patchset matching and URL generation.

Verification:

```bash
go test ./service -run TestRewriteAgentFileLinks
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
go test ./service
go test ./...
go build ./cmd/...
```

Results: focused server rewrite tests, focused web transcript fixture tests, the
full service package, the full Go test suite, and command builds passed.

## 2026-06-27: Agent Links From Included-Path Shorthand

Goal: explain and fix why public conversation
`conv_23f07b29ceca855757df5e975eecf763` rewrote `[Lol.txt](gsfile:Lol.txt)` to
`/slices/nic/file?path=%2FLol.txt`, a non-existent file for slice `nic:file`.

Finding: staging DB showed `nic:file` includes only `/nic/File`. The stored
event text used included-directory-relative links (`gsfile:Lol.txt` and
`gsfile:hello/hello.cc`), while captured patchsets and the repository file view
use account-rooted paths such as `/nic/File/hello/hello.cc`.

Decision: keep server-side read-time transcript rewriting as the compatibility
layer, but teach it the slice included paths. For a single included path, the
rewriter now maps shorthand workspace paths through `paths.FromWorkspacePath`,
so old transcripts like `gsfile:Lol.txt` resolve to `/nic/File/Lol.txt` and
captured files like `gsfile:hello/hello.cc` can match `/nic/File/hello/hello.cc`
patchset paths. Multi-root slices are left unguessed. The daemon instructions
now explicitly ask agents to emit account-rooted repository paths without the
leading slash.

Verification:

```bash
go test ./service -run 'TestRewriteAgentFileLinks|TestRewriteConversationLinksUsesSliceIncludedPathForShorthandLinks|TestRewriteConversationLinksClones'
go test ./internal/cli -run 'TestAgentWorkspaceInstructionsIncludesEditableScope|TestNormalizeAgentWorkspaceEventLinks'
go test ./...
go build ./cmd/...
```

Results: focused link-rewrite and agent-instruction tests passed. The full Go
test suite and command builds passed.

Deployment:

```bash
go build -o bin/gitslice-server ./cmd/gitslice-server
go build -o bin/gs ./cmd/gs
go build -o /home/nic/.local/bin/gs-staging-agent ./cmd/gs
npx --yes pm2 restart gitslice-rewrite-staging --update-env
npm --prefix web run deploy:staging
curl -sS -i --max-time 20 -X POST https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Content-Type: application/json' --data '{}'
curl -sS -i --max-time 20 https://agenttools.dev/slices/nic/file/agents/conv_23f07b29ceca855757df5e975eecf763
curl -sS --max-time 20 -H 'Accept-Encoding: identity' https://agenttools.dev/ | rg -o '/assets/index-[^" ]+\.js'
npx --yes pm2 show gitslice-rewrite-staging
```

Results: staging server `gitslice-rewrite-staging` restarted and was online,
the API responded through `api.agenttools.dev`, the staging web worker deployed
as version `1c26b953-a276-4a17-b177-56043d721af5`, and
`agenttools.dev` served the new `/assets/index-KhXOA8jY.js` bundle.

## 2026-06-27: Changeset Conversation Drawer URL State

Goal: make the changeset detail conversation drawer preserve its open state in
the URL, matching the slice history drawer behavior so browser and mobile back
gestures close the drawer before leaving the page.

Decision: use a `conversation=1` search param as the source of truth for the
drawer's open state. Opening the drawer pushes a new `/cs/$id` history entry
while preserving existing changeset detail search params such as `from`, `to`,
and `file`; closing the drawer calls `router.history.back()` to pop that entry.
The existing `from`/`to` compare URL replacement path already preserves unknown
search params, so it keeps the drawer state intact while changing patchsets.

Verification:

```bash
npm --prefix web test -- src/routes/ChangesetDetailPage.test.tsx
npm --prefix web run build
npm --prefix web test
```

Results: the focused changeset detail tests passed, the production web build
passed with the existing Vite/Nitro dependency and chunk-size warnings, and the
full web test suite passed with 9 files and 164 tests.

## 2026-06-28: Changeset Conversation Drawer Staging Deploy

Goal: merge the changeset conversation drawer URL-state change and deploy it to
staging.

Decision: because there was no existing open PR, publish the local web change as
PR #257, wait for CI, squash-merge it into `main`, then deploy the merged web
bundle through the staging Cloudflare Worker workflow. This was a web-only
change, so the backend PM2 process was not restarted.

Verification:

```bash
git diff --check
gh pr checks 257 --watch --interval 10
gh pr merge 257 --squash --delete-branch --subject "Preserve changeset conversation drawer in URL" --body ""
npm --prefix web run deploy:staging
curl -sS -i --max-time 20 https://agenttools.dev/
curl -sS -i --max-time 20 https://agenttools.dev/cs/example?conversation=1
curl -sS -i --max-time 20 -X POST https://api.agenttools.dev/gitslice.core.v1.AuthService/GetAuthStatus -H 'Content-Type: application/json' --data '{}'
curl -sS --max-time 20 -H 'Accept-Encoding: identity' https://agenttools.dev/assets/index-Bb3svu1S.js | rg -a -o 'conversation:"1"|conversationOpen|Toggle conversation for the selected patchset' | sort -u
```

Results: PR #257 merged as `f81eae85c805f22832b776927b42a063f604197f`.
GitHub Actions passed Go tests/build, PostgreSQL e2e, and web build/tests; load
tests were skipped by workflow policy. The staging Worker deployed version
`0d43086e-7aed-4214-b110-e01190bb6198`, `agenttools.dev` served
`/assets/index-Bb3svu1S.js`, the `/cs/example?conversation=1` route returned
HTTP 200, the API returned the expected unauthenticated status for an anonymous
auth-status call, and the live bundle contained the new conversation URL-state
code.

## 2026-06-28 — Compact changeset detail header + fixed-width patchset slider (web staging)

Request: optimize the changeset detail page — the header used too much vertical
space and the patchset compare slider stretched to 100% width even though most
changesets only have two snapshots (a giant gap between two dots). Then: merge
and deploy.

Actions:
- HeaderCard.tsx / ChangesetMetaLine.tsx: inline the author into the badge/chip
  row (removed a stacked line), title md:text-2xl -> md:text-xl, card padding
  md:py-4 -> md:py-3.
- PatchsetTimeline.tsx: fixed per-step spacing (104px) on the track, capped at
  maxWidth 100% and centered with mx-auto; track only fills the container once
  there are enough patchsets. Draggable-handle/pointer math unchanged (relative
  to the track's own width).
- Branched web/compact-changeset-header-patchset, PR #258, squash-merged to main
  as 84ffcfb, deployed web-only to the staging Cloudflare Worker.

Verification:

```bash
npm --prefix web run build            # client + SSR + nitro, EXIT=0
npm --prefix web run deploy:staging
curl -sS -o /dev/null -w '%{http_code}\n' https://agenttools.dev/
curl -sS -o /dev/null -w '%{http_code}\n' https://agenttools.dev/assets/index-Bchspi83.js
```

Results: build passed (tsc + vite, all environments). Staging Worker deployed
version `639eebb7-c36b-4311-8d37-6ac3a2e0484c`; `agenttools.dev` returned HTTP
200 and the freshly-uploaded bundle `/assets/index-Bchspi83.js` served 200.
Web-only change, so the backend PM2 process was not restarted; Go/e2e/load gates
were not run (no backend impact).

## 2026-06-28 — Patchset compare: drop from/to slider handles, colorize range (web staging)

Request: the from/to draggable handles took too much vertical space; colorize
the selected range instead. Then merge and deploy.

Actions:
- PatchsetTimeline.tsx: removed the two stacked draggable handle rows (which
  forced an h-20 track) in favor of a single h-10 dot row. The track segment
  between the from/to dots is filled dark; endpoint dots solid, in-range dots
  filled, out-of-range dots light; current patchset keeps its emerald ring when
  outside the range. Clicking a dot moves whichever endpoint is nearer (ties
  favor "to"), preserving from<=to and full range control; arrow keys nudge the
  nearest endpoint; hidden selects remain for a11y.
- Deleted dead TimelineHandleButton component + its index.ts export
  (handleTransform util kept; still unit-tested).
- Branch web/patchset-colorized-range, PR #259, squash-merged to main as
  ae0ffe3, deployed web-only to staging Cloudflare Worker.

Verification:

```bash
npx tsc --noEmit                       # clean
npm test                               # 164/164 pass
npm run build                          # EXIT=0 (client + SSR + nitro)
npm --prefix web run deploy:staging
curl -sS -o /dev/null -w '%{http_code}\n' https://agenttools.dev/
curl -sS -o /dev/null -w '%{http_code}\n' https://agenttools.dev/assets/index-CNShiMvg.js
curl -sS https://agenttools.dev/assets/index-CNShiMvg.js | grep -c 'Drag .* patchset handle'
```

Results: tsc/tests/build all green. Staging Worker deployed version
`ad56d5f1-3e4e-4855-8850-6dfc057bc32d`; `agenttools.dev` returned 200, the new
bundle `/assets/index-CNShiMvg.js` served 200, and the removed slider-handle
string ("Drag ... patchset handle") count was 0, confirming the old control is
gone. Web-only change; backend PM2 not restarted.

## 2026-06-28 — Conversations hub + global new-conversation modal (web)

Request: add a top-level view listing all conversations and an easy way to
create a conversation from the home page (daily workflow needs frequent
access + creation). Design decisions (asked): dedicated /conversations route
+ nav item; quick-modal slice→daemon→title create flow.

Actions:
- Delegated implementation to codex in worktree codex/conversations-hub.
- New /conversations route + TopBar nav item; lists all conversations across
  slices (listConversations({}) is already global) with title/slice text
  filter + active/other status filter.
- New reusable NewConversationDialog (slice picker + daemon + title); wired
  into home header and the new page, navigates into the conversation on
  create. Shared ConversationCard extracted from RecentConversations; added
  a "View all" link to the home preview. AgentsTab + backend untouched.
- PR #260, squash-merged to main as 507da9f, deployed web-only.

Verification:

```bash
npm --prefix web run build             # EXIT=0 (client + SSR + nitro)
npm --prefix web run test              # 164/164 pass
# CI on PR #260: Go, web, e2e all SUCCESS
npm --prefix web run deploy:staging
curl -sS -o /dev/null -w '%{http_code}\n' https://agenttools.dev/conversations
curl -sS https://agenttools.dev/assets/index-3UVYpPGF.js | grep -o '/conversations'
curl -sS https://agenttools.dev/assets/index-3UVYpPGF.js | grep -o 'New conversation'
```

Results: build/tests/CI all green. Staging Worker deployed version
`422da84a-0478-46e1-b835-8790161c234b`; `/conversations` returned 200 and the
live bundle `/assets/index-3UVYpPGF.js` contains both "/conversations" and
"New conversation", confirming the new route and create flow shipped.
Web-only change; backend PM2 not restarted.

## 2026-06-28 — Remove pending-changeset banner from slice detail page (web)

Request: remove the inline "N pending change / Review changeset →" banner from
the slice detail page; then merge the PR and deploy.

Actions: removed the `PendingChangesBanner` block and its now-unused imports
(`PendingChangesBanner`, `shortChangesetId`) from `SliceDetailPage.tsx`, deleted
the orphaned `slice-detail/PendingChangesBanner.tsx`. Branched, opened and
squash-merged PR #263 to main. Web-only deploy to Cloudflare staging.

Verification: `npm --prefix web run build` and `npm --prefix web test` green.
Deployed `gitslice-web-staging` version `a05c2097-f7bb-41e4-8fdd-6cd0b783c47c`;
https://agenttools.dev/ returns 200 and serves the freshly uploaded bundle
`/assets/index-DgJqC-7s.js`. Web-only change; backend PM2 not restarted.

## 2026-06-29 — CI check-run persistence and read RPCs (Phase 2)

Request: implement Phase 2 of the CI system: durable check_runs/check_run_logs,
storage implementations, generated CheckService read RPCs, service/server
wiring, and RPC coverage proving terminal check runs feed the existing submit
gate.

Decisions:
- Added `check_runs` and `check_run_logs` in migration 0018 without altering
  `check_results` or submit evaluation. Attempts are row-per-run; creating a
  new current run supersedes existing current runs for `(patchset_id,
  check_name)`.
- `UpdateCheckRunStatus` maps terminal `passed` to check result `pass` and
  `failed`/`errored` to `fail`; `skipped`/`canceled` intentionally write no
  `check_results` row so missing required checks still block.
- Because `check_results.reported_by` is a subject FK while `daemon_id` is not,
  the Postgres upsert reports by the daemon owner subject when resolvable, then
  falls back to the changeset author. This preserves the existing schema and
  avoids inventing a `ci-run` subject.
- The read service uses authenticated read authorization against the owning
  changeset's authoring slice. `StreamCheckRun` is replay-then-poll at 500 ms
  until terminal, matching the Phase 2 no-live-hub allowance.
- `go vet` exposed existing protobuf struct-copy helper warnings; clone helpers
  touched by the targeted gate now use `proto.Clone` or explicit field
  assignment so the requested vet command passes.

Verification:

```bash
make proto                                      # passed after npm ci restored web/node_modules
gofmt -l . | grep -v '\.pb\.\|/gen/'           # no output
go build ./...                                 # passed
go vet ./internal/checks/... ./internal/storage/... ./service/...  # passed
go test ./internal/storage/memory/... ./internal/checks/...        # passed
go test -run XXX_none ./tests/rpc/... ./internal/postgres/...      # passed, compile-only
```

## 2026-06-29 — CI system (design 17) phases 3–5 + staging deploy & e2e

Request: complete the whole CI design implementation and verify e2e on staging.

Built across PRs #264 (design), #265 (phase 1 parser/resolver), #266 (phase 2
check_runs data model + CheckService), #267 (phase 3 agent-bundled capture
execution), #268 (phase 4a full-tree-runner control plane + skipped-required
gate), #269 (phase 4b daemon-side RunChecks execution), #270 (phase 5 web Checks
panel + CI-daemon control). Each delegated to codex in a worktree; integrated,
re-verified (build/vet/gofmt + DB-backed tests against a dedicated
gitslice_test DB on 127.0.0.1:55432), and squash-merged.

Deploy: rebuilt bin/gitslice-server + bin/gs; `pm2 restart gitslice-rewrite-staging`.
Migrations 0018_check_runs and 0019_slice_ci_daemon auto-applied (the runner
re-runs all idempotent migrations every boot; both use `if not exists`). Server
came up clean (grpc 50052 + http 8081 listening). Web deployed via
`npm --prefix web run deploy:staging` (gitslice-web-staging version
6e31ad7d-...; agenttools.dev 200; bundle index-DKn969uq.js contains ChecksPanel).

E2E verified on deployed staging (slice nic:realtime, CLI bin/gs):
- `gs cs capture` ran in-slice checks from .gitslice/checks.yaml and bundled
  results; check_runs persisted server-side (provenance=self, passed).
- CheckService.ListCheckRuns through api.agenttools.dev returned the runs (the
  web read path).
- Submit gate: with required_checks=[nic/realtime/smoke], a failing patchset was
  blocked ("required check ... is failing for current patchset"); a passing
  patchset submitted (committed to refs/global/main). required_checks reverted.

Not e2e-verified on staging (covered by tests instead): the full-tree-runner
out-of-slice dispatch over a live daemon — the staging BYOA daemon had 6 active
conversations and updating its binary would disrupt them; the path is covered by
the phase-4a rpc dispatch test (in-test daemon) and phase-4b materialize/exec
unit tests. The staging daemon still runs the pre-4b binary.

## 2026-06-29 — CI extensions + full-tree e2e on staging

Follow-on work after the CI system (design 17) shipped. Merged: #275 (commit a
pending log entry), #276 (fix flaky TestAgentConversationPersistsRuntimeDeltas —
poll for async event persistence), #277 (RerunCheck RPC + Rerun button + live
StreamCheckRun via an in-memory check-log hub, replacing the 500ms poll; shared
check dispatcher), #278 (checks.yaml `cache:` persistent named volumes + container
hardening: no-new-privileges, cap-drop=ALL, pids/memory/cpu limits — verified
cache persistence e2e with docker), #279 (scoped per-slice secrets injected into
RunChecks env on the CI-daemon path; migration 0020; never returned by a read
RPC; plaintext-at-rest, encryption is a deploy follow-up).

Deploy: rebuilt + restarted gitslice-rewrite-staging (migration 0020 applied,
RerunCheck live); redeployed web (rerun UI); restarted the BYOA daemon on the new
binary (preserved its 6 conversations via same-workspace relaunch).

Full-tree-runner e2e (the previously unverified path), on staging:
- Committed an ancestor check at /nic/.gitslice/checks.yaml (`repo-check`) via
  nic:home; set nic:realtime required_checks + ci_daemon_id.
- A nic:realtime patchset: the in-slice `smoke` check ran self/bundled; the
  ancestor `repo-check` was resolved out-of-slice, dispatched to the CI daemon,
  which materialized /nic from result_tree_id, ran it, and reported ci=passed.
- Submit gate: blocked on a wrong required name, satisfied once required_checks
  matched the actual qualified id (`repo-check`) and the ci result was present.
  Reverted the test slice config afterward.

KNOWN ISSUE (follow-up): the initial dispatch at capture time did not promptly
reach the already-connected daemon; the queued ci run executed only after the
daemon's next reconnect triggered replayDaemonCheckRuns (~minutes later). Checks
eventually run and gate correctly, but initial-dispatch latency to a live daemon
should be investigated (hub.daemon lookup / dispatch timing in
service/check_dispatch.go dispatchOutOfSliceChecks).

## 2026-06-29 — CI-daemon check latency: investigation + real fix

Investigated "out-of-slice checks take ~150s after capture." Two initial fixes
were based on a wrong diagnosis (kept as sound robustness improvements, but not
the cause):
- #281 reconciling re-dispatch sweep (re-push queued ci runs to the online daemon
  every 10s) — futile here because the daemon already received the dispatch.
- #282 daemon inbound-staleness watchdog (reconnect if no server msg in 50s) +
  RunChecks receipt logging — the logging is what revealed the truth.

Real root cause (from the daemon log): the daemon receives RunChecks IMMEDIATELY
(once, not via reconnect). The ~150s was the daemon materializing the check's
subtree by fetching every file SEQUENTIALLY (one ReadFile RPC each); an ancestor
`/nic` check = 341 files ~= 140s. No progress status was emitted, so it showed
`queued` the whole time. The earlier "155s ~= Cloudflare reset cycle" was a
coincidence.

Fix #283 (daemon-side): walk dirs, then fetch file contents CONCURRENTLY
(errgroup, limit 32); emit `running` before materialization (server already
records non-terminal statuses). Verified on staging: same /nic ancestor check now
shows `running` at t+3s and `passed` at **t+31s** (was ~155s), and the daemon log
shows a single prompt RunChecks receipt. Lesson: add observability and confirm the
mechanism before shipping a fix.

## 2026-06-29 — CI materialization perf: cache + parallel walk (final)

Continued from the latency investigation. The ~31s after the first fix (#283
concurrent content fetch) was traced to two remaining serial costs in the daemon's
check materialization, fixed to mirror how slice checkout works:
- #285: fetch file CONTENT by content hash through the shared clientcache.ObjectCache
  (the cache `gs workspace init` uses) instead of per-path ReadFile — only cold
  blobs are fetched (2nd materialization of a tree = 0 ReadFile).
- #286: parallelize the directory DISCOVERY walk (was one serial ListDirectory RPC
  per dir; /nic contains a large gitslice import) via a bounded errgroup (limit 32,
  TryGo + inline fallback; clean under -race).

Verified on staging: the /nic ancestor check (341 files) now shows `running` at
t+4s and `passed` at **t+5s**, down from ~155s originally (~30x). Config reverted.

## 2026-06-29 — Cloud Run production deploy: event-driven publisher + migrate-only

Prep for running the core server on GCP Cloud Run with Neon (serverless Postgres)
as the metadata store. Two code changes plus deployment artifacts.

Goal/request: deploy the server to Cloud Run for production; avoid the idle 25ms
publish/index polling that pins Neon's compute on (no autosuspend), and make the
async workers actually run on Cloud Run.

Decisions:
- **Event-driven publisher wake (option 2).** The async publisher polled every 25ms
  even when idle (~160 q/s doing nothing). Added an in-process nudge mirroring the
  existing index-worker pattern: `ChangesetStore.SetPendingPublishListener(func())`
  fires a *contextless* signal at the single submit chokepoint
  (`SubmitWithCheckStatuses`, which all submit producers funnel through) whenever a
  submit returns `status=pending_publish`. `runPublisher` now wakes on nudge-or-timer
  (drain extracted to `drainPublish`), so prod runs a long fallback interval
  (`GITSLICE_PUBLISH_INTERVAL_MS`/`INDEX_INTERVAL_MS`=30000) and Neon can autosuspend
  while real activity still drains immediately. The nudge MUST stay contextless —
  the drain runs on the server-lifetime ctx so background work survives after the
  triggering request returns (critical on Cloud Run). Durability unchanged: work is
  committed to `pending_publish` in the submit txn; the fallback poll + advisory lock
  reclaim anything orphaned by a scaled-down instance.
- **`-migrate-only` mode.** New `server.Migrate(ctx, cfg)` (mirrors Run's
  DB+objectstore+treestore setup, runs `db.Migrate`, no listeners/workers) and a
  `-migrate-only` flag that runs migrations and exits 0. Lets prod migrate Neon BEFORE
  deploy; serving instances run with `GITSLICE_RUN_MIGRATIONS=0` so cold-start
  instances never re-run DDL (no concurrent-startup race).

Cloud Run specifics baked into deploy/cloudrun.sh: single-port h2c (`--use-http2`),
background goroutines need `--no-cpu-throttling` + `--min-instances=1` (else CPU is
throttled between requests and drains stall), `--timeout=3600` for long-lived
AgentService.Connect streams, `GITSLICE_OBJECT_STORE_ROOT=/tmp/...` (RO filesystem),
secrets via Secret Manager, migrations via a one-shot Cloud Run Job. Neon: direct
endpoint for now (zero pgx change); cap `--max-instances` so 32*N stays under the
connection limit (switch to the pooled endpoint + simple/exec query mode to scale
wider). Dockerfile is CGO-free static → distroless (28.9MB).

Verification: gofmt/build/vet; `go test ./server/... ./service/... ./internal/postgres/...`;
e2e `tests/cli` (385s) + `tests/rpc` (277s) green against gitslice_test on :55432;
docker image builds and `-migrate-only` reaches config validation.

Deploy pipeline: committed `cloudbuild.yaml` (build via Dockerfile -> push ->
migrate Job -> `gcloud run deploy`) is the canonical, trigger-able pipeline.
`deploy/cloudrun.sh` stays a local-only helper (the repo gitignores `/deploy/`).
cloudbuild.yaml gotchas handled: shell vars are `$$`-escaped so Cloud Build does
not treat them as substitutions, and image refs are block-style (YAML reads the
`{` in `${...}` inside a flow sequence as a mapping otherwise).

## 2026-07-01 — Production bring-up: Cloud Run API + gitslice.io web + deploy consolidation

Stood up the production environment on GCP (project unified-surfer-486904-i6).

Backend (Cloud Run, service `gitslice-prod`, region us-west1):
- Deploys via the `cloudbuild.yaml` pipeline (build → push → migrate Job `-migrate-only`
  → deploy), auto-triggered on merge to `main`. The trigger uses the Cloud Run wizard's
  substitution names (`_DEPLOY_REGION`, `_SERVICE_NAME`, `_AR_HOSTNAME`, `_AR_REPOSITORY`,
  plus `_R2_*`, `_CLERK_PUBLISHABLE_KEY`, `_ALLOWED_ORIGIN`, `_TAG=$SHORT_SHA`).
- DB is Neon (serverless Postgres, `?sslmode=require`); object store is R2 (currently the
  staging bucket `gitslice-staging`, prefix `prod`). Auth is Clerk (test instance
  publishable key; the server uses only the publishable key — no Clerk secret key).
- Secrets in Secret Manager: gitslice-database-url, gitslice-r2-access-key-id,
  gitslice-r2-secret-access-key, gitslice-metrics-token (runtime SA granted secretAccessor).
- CORS `GITSLICE_HTTP_ALLOWED_ORIGIN=https://gitslice.io`.
- Two failure modes hit and fixed: (1) a `gcloud run deploy --source` / wizard inline build
  bypassed cloudbuild.yaml and exited on `GITSLICE_DATABASE_URL is required` (fix: point the
  trigger at `filename: cloudbuild.yaml`); (2) a trigger substitution paste error put chat
  text into `_CLERK_PUBLISHABLE_KEY`. Verified live: `StartCliLogin` returns 200.

Domain (`api.gitslice.io`):
- Google Site Verification for `gitslice.io` (siteverification API via ADC, quota project
  header, after enabling siteverification.googleapis.com). TXT + the `api` CNAME →
  `ghs.googlehosted.com` (DNS-only) added on Cloudflare. Cloud Run domain mapping; managed
  cert took ~20-30 min to go Ready.
- Cloudflare `.env.prod` token has Workers + Zone:Read but NOT DNS edit, so DNS records were
  added by hand; the Worker custom-domain API still worked with it.

Web (`gitslice.io`, Cloudflare Worker env `production` = `gitslice-web-production`):
- Added a `production` env to `web/wrangler.jsonc` (custom domain gitslice.io,
  PUBLIC_API_BASE_URL=https://api.gitslice.io). Deployed via `npm run deploy:production`.
- Consolidated `deploy-staging.sh` + `deploy-production.sh` into one
  `web/scripts/deploy.sh <staging|production>` (single source of truth; required-arg guard);
  npm `deploy:staging`/`deploy:production` are thin wrappers.
- `.env.prod` was NOT gitignored (only `.env.production` was) — added `.env.prod` to
  `.gitignore` so the Cloudflare token file can't be committed.

RESOLVED (web SSR 500): `https://gitslice.io/` returned 500 `{"message":"HTTPError"}` even
with `api.gitslice.io` up. Root cause was NOT a code bug and NOT the API — `web/src/start.ts`
runs Clerk's `clerkMiddleware` as an SSR request middleware on every render, which needs
`CLERK_SECRET_KEY` on the Worker. Staging sets it (`.env.staging` has it, and the deploy does
`wrangler secret put CLERK_SECRET_KEY`); the production deploy skipped it because `.env.prod`
lacked the key, so Clerk's server-side call failed → SSR 500. Fix: set `CLERK_SECRET_KEY` on
the `gitslice-web-production` Worker (same test Clerk instance → same `sk_test_` key as
staging) and add it to `.env.prod` so future `deploy:production` runs set it. Verified 200.
Note the split: the Go BACKEND uses only the Clerk publishable key; the WEB Worker SSR
additionally requires `CLERK_SECRET_KEY`.

Also added a Cloud Build trigger `includedFiles` filter (`cmd/**`, `server/**`, `service/**`,
`internal/**`, `proto/**`, `go.mod`, `go.sum`, `Dockerfile`, `.dockerignore`, `cloudbuild.yaml`,
`.gcloudignore`) so web/docs-only pushes no longer redeploy the backend.

## 2026-07-01 — CI check-run gate integrity hardening

Request: harden the server-side CI check-run path without changing the gate contract:
terminal `check_runs` upsert `check_results`, and submit evaluation reads
`check_results`.

Decisions and changes:
- Guarded `UpdateCheckRunStatus` in Postgres and memory storage so terminal runs are
  immutable, and superseded queued/running runs can only become `canceled`. Guard
  rejections return `storage.ErrConflict`; missing rows still return `storage.ErrNotFound`.
  `check_results` is only upserted after the guarded update applies.
- Serialized `CreateCheckRun` attempts per `(patchset_id, check_name)` with a
  transaction-scoped advisory lock before the existing attempt/supersede logic.
- Added `CancelOpenCheckRunsBeforePatchset` to `CheckStore`; new patchsets cancel older
  queued/running runs and best-effort push `CancelCheckRun` to online daemons. Reruns now
  cancel their prior queued/running attempt after the replacement run is created.
- A missing full-tree runner now creates the out-of-slice CI run rows and immediately marks
  them `errored`, producing a failing `check_results` row instead of leaving queued runs
  with no result.
- `handleCheckRunUpdate` now acks applied updates and durable rejects (not found, wrong
  daemon, guarded conflict, duplicate/idempotent log seq, invalid daemon input), but withholds
  ack on transient store failures so daemon resend can retry.
- Daemon reconnect replay now includes this daemon's non-superseded `running` CI runs in
  addition to `queued`; the 10s sweep remains queued-only.
- Bundled check runs only accept terminal `passed|failed|errored|skipped`; non-terminal or
  unsupported statuses are recorded as `errored` with an explicit invalid-status summary.

Verification:
- `gofmt -l .`
- `go build ./...`
- `go vet ./...`
- `go test ./...`
- Focused coverage added for the memory status guard, ack conflict vs transient errors,
  missing runner → errored run/gate fail, cancel-on-new-patchset with `CancelCheckRun`, and
  invalid bundled status → errored.

## 2026-07-02 — Staging deploy: transcript tail-loading (PR #295)

Request: merge PR #295 and deploy staging (backend + web).

Change shipped: agent conversation transcript tail-loading + reverse pagination.
`GetConversationEventsRequest` gains `int64 limit` (newest-N within the
`(after_seq, before_seq]` window, ascending); the web transcript opens on the
last 200 events and pages older ones in from the top, with bottom-anchored
content (mt-auto) and a ResizeObserver re-pin to kill remaining scroll shift.
No new DB migration. `limit <= 0` preserves prior behavior, so CLI/daemon
callers are unaffected.

Actions:
- Merged #295 (squash) into `main` at 57accea after CI green (Go, web, Postgres
  e2e SUCCESS; load tests skipped). Synced local `main`.
- Backend: `go build -o bin/gitslice-server ./cmd/gitslice-server` and
  `-o bin/gs ./cmd/gs`; `pm2 restart gitslice-rewrite-staging --update-env`.
  Agent daemon code unchanged, so no `gs-staging-agent` rebuild needed.
- Web: `npm --prefix web run deploy:staging` → gitslice-web-staging
  (agenttools.dev), new bundle `index-B8GBJ8QI.js` / `index-CISI9RXo.css`,
  Version ID 879a4f69-f31e-4754-92d0-18723915c06a.

Verification:
- PM2 `gitslice-rewrite-staging` online, 2m uptime, 0 unstable restarts.
- `POST .../AuthService/GetAuthStatus` (unauth) → 401 (server serving).
- `OPTIONS` CORS preflight from `https://agenttools.dev` → 204.
- `GET https://agenttools.dev/` → 200, SSR HTML modulepreloads the new
  `/assets/index-B8GBJ8QI.js` and links `index-CISI9RXo.css`; Clerk SSR
  healthy (`x-clerk-auth-status: signed-out`, no 500).

Gates: full `go test ./...` (real test DB) and web suite (169 passing) were run
green on this exact code during the PR; not re-run at deploy time. `make
functional`/`make load` not run — no migration or contention-path change.

## 2026-07-11 — Production Clerk live-key rollout

Request: switch the production web and API deployments from the Clerk
development instance to the configured Clerk production instance.

Actions and findings:
- Confirmed `.env.prod` contains `pk_live_` / `sk_live_` credentials without
  printing their values. Confirmed all five Clerk CNAMEs resolve exactly,
  `clerk.gitslice.io/.well-known/jwks.json` serves an RSA key, and the Clerk
  Backend API reports a production instance for `gitslice.io`.
- Ran `npm run deploy:production` from `web/`. The deploy rebuilt the client and
  Worker, replaced the Worker `CLERK_SECRET_KEY`, and deployed Cloudflare Worker
  version `72bb33d3-bdb2-4910-8ee5-b9d180089d89` to `gitslice.io`.
- Updated Cloud Build trigger
  `b062cbb8-55bc-4c52-a801-d41e598cce6c` so
  `_CLERK_PUBLISHABLE_KEY` is the live key. The gcloud GitHub-trigger update
  command rejected this legacy global trigger with `INVALID_ARGUMENT`; a
  field-masked `projects.triggers.patch` request containing the complete mutable
  trigger body succeeded while preserving all other substitutions.
- Ran the updated trigger for `main`. Build
  `8353ec84-2b93-4a0b-afd1-4b420bd09c9e` completed `SUCCESS`, including the
  migration job and Cloud Run deployment. Revision `gitslice-prod-00013-2xn`
  now receives 100% of traffic.

Verification:
- `npm run deploy:production`
- `gcloud builds triggers describe b062cbb8-55bc-4c52-a801-d41e598cce6c --region=global --format=json`
- `gcloud builds describe 8353ec84-2b93-4a0b-afd1-4b420bd09c9e --format='value(status)'`
- `gcloud run services describe gitslice-prod --region us-west1 --format=json`
- Public bundle scan: `https://gitslice.io/login` contains only a `pk_live_`
  Clerk publishable key and returns HTTP 200.
- Runtime inspection: Cloud Run has `AUTH_PROVIDER=clerk`, a `pk_live_`
  publishable key, latest revision at 100% traffic, and the production Clerk
  JWKS endpoint returns HTTP 200.

## 2026-07-11 — Clerk claim hardening and production CLI defaults

Request: enforce Clerk issuer/authorized-party validation in production and
change the CLI's hosted defaults from staging to production, with the work
published as a pull request.

Decisions and changes:
- Clerk-backed server startup now fails closed without an authorized-party
  allowlist. The expected issuer is explicit via `CLERK_ISSUER`, with a safe
  fallback derived from the publishable key for compatible local setups.
- Session verification requires the exact `iss` claim and rejects a present
  `azp` unless it is one of `CLERK_AUTHORIZED_PARTIES`. A missing `azp` remains
  accepted because Clerk documents that the claim may be omitted when the
  originating request has no Origin header.
- The TanStack Clerk middleware receives its own environment-driven
  `authorizedParties` allowlist. Web deploys now require
  `VITE_CLERK_AUTHORIZED_PARTIES` so production cannot silently omit the check.
- Production uses issuer `https://clerk.gitslice.io` and authorized party
  `https://gitslice.io`. The API hostname and CLI localhost callback are not
  authorized parties because the browser at `gitslice.io` mints the Clerk
  session token.
- `gs` now defaults to `api.gitslice.io:443` and `https://gitslice.io` while
  retaining all `GS_*` / `GITSLICE_*` overrides for staging and local use.
- Cloud Build carries `CLERK_ISSUER`, derives the backend authorized party from
  the production CORS origin, and defaults that origin to `https://gitslice.io`.

Verification:
- `go test ./...`
- `go build ./cmd/...`
- `npm run build` (from `web/`)
- `npm test` (from `web/`; 10 files, 169 tests passed)
- `git diff --check`

Production rollout:
- Deployed Cloudflare Worker version
  `bbcabe4a-a0ca-49ee-b54f-275bb4eeac2b`; the built SSR middleware contains
  `authorizedParties = ["https://gitslice.io"]` and the live publishable key.
- Persisted `_CLERK_ISSUER=https://clerk.gitslice.io` in the production Cloud
  Build trigger, then ran PR branch build
  `efd2fcdf-d9ff-459a-98d2-75feabeba1bb` (`SUCCESS`).
- Cloud Run revision `gitslice-prod-00014-b9h` receives 100% traffic with
  `AUTH_PROVIDER=clerk`, the live publishable key,
  `CLERK_ISSUER=https://clerk.gitslice.io`, and
  `CLERK_AUTHORIZED_PARTIES=https://gitslice.io`.
- Production smoke checks: `StartCliLogin` HTTP 200, unauthenticated
  `GetAuthStatus` HTTP 401, CORS preflight from `https://gitslice.io` HTTP 204,
  `/login` HTTP 200, and the built CLI prints `https://gitslice.io/` by default.

## 2026-07-11 — Clerk OAuth callback routing

Request: fix the production GitHub sign-in flow returning a 404 after Clerk
redirected the browser to `/login/sso-callback`.

Decision:
- added the `/login/$` splat route recommended for Clerk path-based sign-in
  pages alongside the existing exact `/login` route; both mount `LoginPage`, so
  OAuth callbacks and Clerk's other nested verification steps no longer 404
  while internal links keep their precise `/login` target
- added focused route matching coverage for `/login`, `/login/sso-callback`,
  and `/login/verify-email-address`

Verification:
- `npm test -- --run src/routes/router.test.ts` (from `web/`)
- `npm test` (from `web/`; 11 files, 172 tests passed)
- `npm run build` (from `web/`)
- `git diff --check`

## 2026-07-11 — Production deploys moved to a daily gated schedule

Request: stop building on every merge to `main`; build daily, and only when
something changed.

Decision:
- added a `gate` step to `cloudbuild.yaml` (PR #302): compares the commit being
  built (`_TAG`/`$SHORT_SHA`) with the deployed Cloud Run image tag and writes
  `/workspace/skip` when equal; build/push/migrate/deploy exit early on that
  marker, so an unchanged day costs a ~30s no-op build
- dropped the top-level `images:` field (pushes after all steps and would fail
  a skipped run; the explicit `push` step already pushes mid-build)
- converted the Cloud Build trigger `b062cbb8` from a GitHub push trigger
  (`^main$`) to a **manual** trigger (`sourceToBuild` → `refs/heads/main`);
  merges no longer fire builds. Conversion dropped the GitHub-only
  `includedFiles`/`includeBuildLogs` fields
- enabled the Cloud Scheduler API and created job `gitslice-prod-daily-build`
  (us-west1, `0 9 * * *` America/Los_Angeles) that POSTs
  `{"branchName":"main"}` to the trigger's `:run` endpoint, authenticating as
  the default compute SA (already `roles/editor`; no new IAM)
- to ship merged code immediately:
  `gcloud builds triggers run b062cbb8-55bc-4c52-a801-d41e598cce6c --branch=main`

Verification:
- merge of PR #302 fired the last push-triggered build
  `35a9bcaf-13b3-4a4e-b63e-1a07829def5b` → SUCCESS with the gate present
  (non-skip path); revision `gitslice-prod-00020-b84` serves image tag
  `b3c678d` == HEAD of `main`
- skip path + scheduler wiring not yet exercised (auto-mode blocked a manual
  job run); first scheduled run 2026-07-12 09:00 PT should log
  "Tag … already deployed … skipping build" in the `gate` step

## 2026-07-11 — Website logo and icon asset integration

Request: download the supplied Gitslice brand sheet and prepare the website
logo, favicon, and app-icon assets from it.

Decisions and changes:
- preserved the downloaded 1536x1024 source sheet under
  `web/public/brand/gitslice-brand-sheet.png` and derived a transparent
  standalone mark plus 64, 180, 192, and 512 pixel icon variants
- kept the supplied monochrome treatment: the site mark is black on transparent
  and the favicon/app icons use the white mark on a black rounded square with
  transparent outer corners
- added a reusable `BrandMark` component and used it in the active top bar and
  auth/username surfaces; the unused sidebar also uses the same component so a
  future layout switch does not reintroduce a text-only brand
- registered favicon, Apple touch icon, theme color, and web manifest metadata
  in the TanStack root route

Verification:
- `npm test` (from `web/`; 11 files, 172 tests passed)
- `npm run build` (from `web/`)
- focused rerun after a resource-contention timeout during the first parallel
  gate: `npm test -- --run src/components/slices/AgentConversation.test.tsx`
  (24 tests passed)
- local preview asset checks: `HEAD /favicon.png` and
  `GET /site.webmanifest` returned HTTP 200; page rendering could not be checked
  locally because the checkout has no Clerk secret key

## 2026-07-12: Deploy security-review fixes to staging + production

Request: manual full-stack deploy to staging (agenttools.dev) and production
(gitslice.io) after merging the security-review batch (#306–#313).

Shipped `main` @ `fd3c233` (S1 import allowlist, S2 blob tenancy + edit-hash
gate, S3 secrets-at-rest capability, S4 checks-require-container, S7 XFF,
S8/S10 prod fail-fast). Env config was left UNCHANGED: none of the new
`GITSLICE_REQUIRE_*` flags or `GITSLICE_SECRETS_KEY`/`GITSLICE_CHECKS_REQUIRE_CONTAINER`
were set, so the always-on fixes (S1/S2/S7) activate and the flag-gated
hardening (S3/S4/S8/S10) stays dormant pending a deliberate follow-up that
provisions secrets. The fail-fast validators do not trip when their flags are
unset, so boot is safe.

Decisions:
- Skipped the full `go test ./...` gate; relied on per-PR build/vet/unit +
  full `tests/cli`+`tests/rpc` (real DB) run on each branch and `main`
  build/vet after each merge. Ran the compile gate (`go build ./cmd/...`).
- Prod API shipped by running the daily Cloud Build trigger manually
  (`gcloud builds triggers run b062cbb8-… --branch=main`), not `gcloud run deploy`.

Actions + verification:
- Backend staging: built `bin/gitslice-server`, `bin/gs`, and
  `~/.local/bin/gs-staging-agent` (S4 touched checkexec/agent path);
  `pm2 restart gitslice-rewrite-staging --update-env`. Booted clean (grpc
  50052 / http 8081 listening, restarts stable, no migration error →
  migration 0021 `blob_slices` applied). Curls: StartCliLogin 200,
  GetAuthStatus 401, CORS OPTIONS 204 `access-control-allow-origin:
  https://agenttools.dev`.
- Web staging: `npm --prefix web run deploy:staging` (ships #304 SSR flash fix
  + #305 brand assets). `agenttools.dev/` 200, `/site.webmanifest` 200.
- Backend prod: Cloud Build `3afdfcf2-36b1-4598-9eea-b8af6d8dac54` SUCCESS
  (gate/config/build/push/migrate/deploy all pass). New revision
  `gitslice-prod-00021-wf7` image `:fd3c233`, condition True.
  `api.gitslice.io` StartCliLogin 200, CORS OPTIONS 204
  `access-control-allow-origin: https://gitslice.io`.
- Web prod: `npm --prefix web run deploy:production`. `gitslice.io/` 200.

Follow-up (not done here): to activate the flag-gated hardening, provision
`GITSLICE_SECRETS_KEY` (staging `.env.staging`; prod Secret Manager +
`cloudbuild.yaml`), then set `GITSLICE_REQUIRE_SECRETS_KEY`,
`GITSLICE_REQUIRE_METRICS_TOKEN` (+ token), `GITSLICE_REQUIRE_STRICT_CORS`,
and `GITSLICE_CHECKS_REQUIRE_CONTAINER=1` on BYOA daemons.

## 2026-07-12: Activate flag-gated hardening on staging + production

Request: activate the flag-gated hardening (follow-up to the deploy above).

Server-side flags done on BOTH environments (S3 secrets-at-rest, S8 metrics
auth, S10 strict CORS):
- Staging: appended `GITSLICE_SECRETS_KEY` (openssl rand -base64 32),
  `GITSLICE_REQUIRE_SECRETS_KEY=1`, `GITSLICE_METRICS_TOKEN` (openssl rand
  -hex 32), `GITSLICE_REQUIRE_METRICS_TOKEN=1`, `GITSLICE_REQUIRE_STRICT_CORS=1`
  to `.env.staging` (backup kept), `pm2 restart … --update-env`. Booted clean
  (no fail-fast). Verified: local `/metrics` 401 without token / 200 with token;
  `api.agenttools.dev` StartCliLogin 200; CORS 204 origin agenttools.dev.
- Production: created Secret Manager secret `gitslice-secrets-key` (32-byte
  base64, v1) + granted `secretAccessor` to runtime SA
  `147550290058-compute@…`; PR #314 added the three `GITSLICE_REQUIRE_*` to
  `ENVS` and `GITSLICE_SECRETS_KEY=gitslice-secrets-key:latest` to `SECRETS`
  in `cloudbuild.yaml`. Ran trigger → build `d4785a14-…` SUCCESS (migrate
  passed Validate() with the flags → key valid). Revision
  `gitslice-prod-00022-68b` (`:f0adae8`). Verified: `api.gitslice.io/metrics`
  401; StartCliLogin 200; CORS 204 origin gitslice.io; `gitslice.io/` 200.

NOT done — S4 `GITSLICE_CHECKS_REQUIRE_CONTAINER`: it is daemon-side (read by
checkexec in the agent/CI runner, not the server), rejects host-mode checks,
and would require restarting the long-lived staging daemon
`nic-staging-racknerd-c9fc21c` (online since 2026-06-29; see the
empty-dir-guard continuity gap in agent-daemon-ops memory).

Investigated whether staging checks are image-based (2026-07-12): staging DB
has 23 check_runs, all from 2026-06-29, checks `repo-check`,
`nic/realtime/smoke`, `nic/realtime/always-pass`, `nic/repo-check` (the user's
own `/nic/*` test slices); two `.gitslice/checks.yaml` exist (`/nic`,
`/nic/realtime`). Could not read the specs cleanly: blobs are R2-only (fs root
absent), no S3 CLI installed, and a throwaway R2-by-hash reader was correctly
blocked by the auto-mode classifier as a slice-access bypass (removed). The
proper read path is the authenticated ReadFile RPC.

Conclusion / recommendation: do NOT enable S4 on the staging daemon. It is a
single-user daemon running the user's own trivial (name-wise host-mode) smoke
checks, so S4's threat model (untrusted checks on a SHARED daemon) does not
apply there — enabling it risks breaking those checks for no security gain.
Keep S4 as operator guidance for genuinely multi-tenant / BYOA check daemons,
where checks must declare an image.

## 2026-07-12: Production web deploy — SSR auth-status prefetch (PR #304)

Request: deploy the first-paint "Loading session…" fix to production.

- Scope: web-only (PR #304, `web/src/routes/router.tsx` SSR loader prefetching
  `GetAuthStatus`); backend untouched, no Cloud Build run needed.
- Preflight: main in sync with origin at `f0adae8`; `npm --prefix web test`
  172/172 passed. Skipped Go gates (no backend change).
- Deploy: `npm --prefix web run deploy:production` → Worker
  `gitslice-web-production` version `960f24a8-80fc-4c2f-ae9d-1601a2324be9`,
  custom domain gitslice.io.
- Verified: `gitslice.io/` 200 (SSR HTML, no "Loading session" string in
  anonymous first paint); `api.gitslice.io` StartCliLogin 200. Signed-in
  first-paint path not curl-testable without auth cookies; bundle built from
  main containing the loader.

## 2026-07-12: Username minimum length and reserved-name policy

Request: require usernames to contain at least four characters and maintain a
reservation list covering system identities, well-known brands, and public
figures.

- Added `internal/usernames` as the shared username-policy source for both the
  PostgreSQL and in-memory auth stores. Normalized usernames remain lowercase,
  convert underscores to hyphens, allow only ASCII letters, numbers, and
  hyphens, may not start or end with a hyphen, and are now limited to 4–63
  characters.
- Added a categorized, test-covered reservation list with more than 100
  canonical names. Reservation matching is exact after normalization; verified
  or otherwise exceptional account provisioning can be added as a separate
  administrative flow rather than weakening self-service signup.
- Existing account rows are unchanged. The stricter policy applies when
  checking or choosing a new username, so previously provisioned short names
  are effectively grandfathered.
- Updated signup examples and web guidance to use four-character usernames.

Verification:

```bash
go test ./internal/usernames ./internal/storage/memory ./internal/postgres ./service
go test ./...
go build ./cmd/...
npm --prefix web test -- --run src/routes/router.test.ts
npm --prefix web test
npm --prefix web run build
```

All commands passed. The real PostgreSQL e2e gate was not run because
`env.local` is absent, so no `GITSLICE_TEST_DATABASE_URL` is configured.

## 2026-07-12 (follow-up): the SSR prefetch never worked on Workers — redirect: "error"

The earlier web deploy did NOT fix the first-paint flash: the user still saw
"Loading session…" in the initial HTML. Debug-instrumented staging Worker +
`wrangler tail` showed the appRoute loader failing with:

  RpcError: Invalid redirect value, must be one of "follow" or "manual"

connect-web calls fetch with `redirect: "error"`, which workerd does not
implement, so EVERY SSR-loader RPC (authStatus prefetch #304 and all slice
route prefetches) threw instantly on Cloudflare and was swallowed by the
loaders' `catch {}`. Local dev (Node fetch) supports `redirect: "error"`,
which is why it never reproduced locally.

Fix (PR #316, `61da64d`): `createApiClient` accepts a `fetch` override;
`createServerApiClient` forces `redirect: "follow"` (API never redirects).
Verified on staging: tail showed "authStatus prefetched" for signed-in SSR;
anonymous SSR of public slice `nic/realtime` grew 6.2KB → 15.8KB and contains
dehydrated slice data; user confirmed the flash is gone. Clean main then
deployed to production and staging.

Ops notes: one staging build was OOM-killed (load avg ~30 on the box —
serialize web builds); the permission classifier blocked prod-DB reads, Clerk
session/user creation, and un-approved instrumented prod deploys — staging
instrumentation + user reload was the approved diagnostic path.

## 2026-07-12: public landing page at /, e2e username fixture fix, web deploys

Request: "by default, show a cool landing page", then fix the failing CI
tests, merge, and deploy to staging and production.

Landing page (PR #317, `7809f5f`): `/` previously redirected signed-out
visitors to /login. It is now a top-level route (moved out of the RequireAuth
appRoute subtree) that renders a new self-contained marketing page
`web/src/routes/LandingPage.tsx` when signed out and the unchanged app home
when signed in; Clerk resolves auth during SSR so each audience gets the right
page on first paint. AppShell accepts optional children so the signed-in home
reuses the app layout. All other routes keep the auth gate. Implementation was
delegated to codex in a worktree; integration, verification, and PR by the
main agent.

CI fix (PR #318, `901497c`): #315's username policy (min 4 chars) broke two
rpc e2e tests that provision the acme member "bob"
(TestRPCSliceVisibilityRolesAndBlobScopeAuthorization,
TestRPCSubmitApprovalRequiredSliceBlocksUntilNonAuthorApproval) on every
branch — this was the red "PostgreSQL e2e tests" job on #317, whose diff is
web-only. Renamed the fixture user to "bobby" (tests/rpc plus the identical
uncalled helper case in tests/cli).

Verification: full `./tests/rpc` suite green locally against the
gitslice_test DB (:55432) after reproducing the failure first; `./tests/cli`
green (one run hit the known flaky agent-deltas test, passed on re-run);
`npm --prefix web run build` + `npm --prefix web test` (172/172) green on
merged main; dev-server SSR curl of `/` unauthenticated contained the landing
hero/CTAs/terminal before the PR went up. CI on #318 fully green including
the e2e job.

Deploys (web Worker only — the Go diff is test-only, so no backend ship;
prod API stays on the daily gated Cloud Build): `deploy:staging` version
6eb55634-ddc4-4b4c-86c6-4dd2e101421d, `deploy:production`
dba4d206-9d26-423c-a30d-d9b5d9258171. Verified both: `/` returns 200 and the
SSR HTML contains the landing content ("One source graph", CTAs, `gs auth
login` terminal mock) on agenttools.dev and gitslice.io; `/login` returns 200
on both.

## 2026-07-12: configure Cloudflare Workers Builds for the web app

Request: inspect and configure the Git-connected Cloudflare Workers Builds
settings for `gitslice-web-production` and `gitslice-web-staging` using the
CLI/API.

The initial triggers treated the repository root as the project, had no build
command or build variables, and invoked Wrangler without selecting the matching
environment. Updated both the main-branch and preview triggers for each Worker:

- root directory: `/web`
- build command: `npm run build`
- production deploy commands: `npx wrangler deploy --env production` and
  `npx wrangler deploy --env staging`
- preview deploy commands: `npx wrangler versions upload --env production` and
  `npx wrangler versions upload --env staging`
- build variables sourced from the matching local environment file:
  `VITE_CLERK_PUBLISHABLE_KEY`, `VITE_CLERK_AUTHORIZED_PARTIES`,
  `VITE_API_BASE_URL`, and `VITE_GITSLICE_GIT_HTTP_BASE_URL`

Branch selection and the existing per-Worker build-cache choices were left
unchanged. The main and preview triggers for both Workers now include only
`web/*`, so backend-only and documentation-only commits do not normally consume
Workers Build minutes. No build was manually triggered, so these configuration
changes did not deploy either Worker.

Updated `skills/deployment/SKILL.md` and its generated `agents/openai.yaml`
metadata to describe Git-connected Workers Builds as the normal web deployment
path, the environment-specific main/preview commands, watch paths, build
variables, runtime secrets, inspection API, and the explicit manual fallback.

Verification used the Cloudflare Workers Builds API with the repository's
user-scoped token:

```bash
curl -sS -X PATCH \
  "https://api.cloudflare.com/client/v4/accounts/$ACCOUNT_ID/builds/triggers/$TRIGGER_UUID" \
  -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \
  -H "Content-Type: application/json" \
  --data '<environment-specific trigger configuration>'
curl -sS -X PATCH \
  "https://api.cloudflare.com/client/v4/accounts/$ACCOUNT_ID/builds/triggers/$TRIGGER_UUID/environment_variables" \
  -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \
  -H "Content-Type: application/json" \
  --data '<environment-specific VITE variables>'
curl -sS \
  "https://api.cloudflare.com/client/v4/accounts/$ACCOUNT_ID/builds/workers/$WORKER_TAG/triggers" \
  -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN"
curl -sS \
  "https://api.cloudflare.com/client/v4/accounts/$ACCOUNT_ID/builds/triggers/$TRIGGER_UUID/environment_variables" \
  -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN"
```

Read-back verification passed for all four triggers, including exact command,
root-directory, variable-name, and variable-value matches. Variable values were
not printed in command output or recorded in this log. A second read-back
confirmed `path_includes=["web/*"]` and an empty exclude list for all four
triggers. Skill validation passed with:

```bash
python3 /home/nic/.codex/skills/.system/skill-creator/scripts/quick_validate.py skills/deployment
git diff --check -- skills/deployment design/10_execution_log.md
```

## 2026-07-12: site-wide light and dark themes

Request: add light/dark theme support across the web app and verify that the
Git-connected Cloudflare Workers Builds deployment runs automatically.

Implementation decisions:

- added a pre-paint root bootstrap that resolves a saved choice before browser
  rendering, otherwise follows `prefers-color-scheme`, preventing a light flash
  during dark-mode hydration
- added an accessible shared toggle to the landing header, app top bar, and auth
  surfaces; explicit choices persist in `localStorage`, while an unpinned theme
  continues to follow operating-system changes
- enabled Tailwind class-based dark mode and added dark variants across app
  shells, forms, tables, dialogs, source/diff views, conversations, changesets,
  empty/loading/error states, and documentation
- passed CSS-variable-backed theme values through Clerk's supported appearance
  variables and loaded both GitHub light/dark Shiki themes for source code
- kept the landing page's terminal as an intentionally dark technical surface
  in both palettes while making the surrounding page genuinely light or dark

Verification:

```bash
npm --prefix web test -- --run src/components/ThemeToggle.test.tsx
npm --prefix web test -- --reporter=dot
npm --prefix web run build
git diff --check -- web
```

The focused theme test and full web suite passed (12 files, 173 tests). The
production Vite/Nitro build passed with the existing chunk-size and dependency
bundling warnings. Browser checks covered the light and dark landing page,
dark Clerk login, persisted navigation, and a 390px mobile viewport.

Pull request #320 was squash-merged to `main` as
`f0045a16ff65f60238d6cee3914fb6adc233feaa`. Automatic deployment was verified
at both stages of the Git-connected workflow:

- production preview build `b3ac7387-fd2b-435e-a128-0bb7ceb1b7ee` succeeded
- staging preview build `e2de4220-953f-4897-917e-b7d6fb4cb2d0` succeeded
- production main build `72e20986-a06e-4d4a-bbe7-64936720f108` succeeded
- staging main build `6808a066-eb6c-4bb8-8112-0da6a6d76ea5` succeeded

The preview builds used `wrangler versions upload` and the post-merge main
builds used the environment-specific `wrangler deploy` commands configured on
the triggers. Final live browser checks on `https://gitslice.io/` and
`https://agenttools.dev/` confirmed that both domains served the themed build,
that the toggle changed the root theme from light to dark, and that the choice
persisted as `gitslice-theme=dark`.

## 2026-07-12: BYOA lost-user-message hang + binary diff marshal failure (PRs #324, #325)

Request: investigate why prod conversation
`conv_ef1b85e430feec4974167a03d62155a8` (slices/home) hung, then "fix it for
real"; later the same changeset surfaced `DiffChangeset` failing with
`marshal message: proto: field DiffChangesetResponse.diff contains invalid UTF-8`
on `cs_baedabb4a1…` — deploy prod and verify.

Root causes:
- The conversation hung because `SendAgentMessage` pushed `DeliverUserMessage`
  to the daemon fire-and-forget (no ack/redelivery). The user's message
  (19:48:48Z, seq 1, the only persisted event) hit a half-open Connect stream
  window (Cloud Run resets the bidi stream routinely; the daemon logged 13×
  RST_STREAM that day and 1–2 min half-open watchdog reconnects) and vanished;
  register-time replay resent only `StartConversation`, never user messages.
- The diff failure: the conversation's later import turn captured 395 files
  including six PNGs; `diffutil.UnifiedFileDiff` had no binary detection and
  embedded raw bytes in the proto3 `string` diff. Bonus bug: patchset 1
  contained the daemon's own `/slices/.agent-meta.json` because the capture
  scan skipped `.git`/`.gs`/`.gitslice` but not the agent metadata file.

Fixes (both squash-merged to `main`):
- #324: `DeliverUserMessage` carries the persisted event seq; on
  `ConversationStarted` the server redelivers trailing unanswered user messages
  (`UnansweredUserEvents` store method, postgres+memory), gated on daemon
  ownership; the daemon dedups by a seen-set of seqs under the turn mutex
  (seq 0 = legacy, always runs); `sendSystemError` now uses the durable
  client-seq buffered path. Server redelivery is at-least-once; daemon dedup
  makes it exactly-once per seq.
- #325: `UnifiedFileDiff` detects binary sides (NUL in first 8000 bytes),
  emits git-style `Binary files … differ`, and guarantees valid UTF-8 output
  (replacement runes for latin-1-style text); capture skips root
  `.agent-meta.json` / `.agent-meta-*.tmp`.

Deploy + verification:
- Staging backend rebuilt and PM2-restarted (`gitslice-rewrite-staging`);
  `StartCliLogin` 200.
- Prod daemon binary swapped (`gs-prod-agent`, .bak convention) and restarted
  in place in the same workspace (same daemon id `agent_f3524a…`, disk
  rehydration, `daemonOnline: true`). Daemon-before-server ordering matters:
  an old daemon with a new server would not dedup redelivered duplicates.
- Prod API shipped by running the daily Cloud Build trigger manually
  (build `7584e007`, SUCCESS; revision `gitslice-prod-00024-q55` at 100%).
- Verified the exact failing call:
  `DiffChangeset{changeset_id: baedabb4a1, to_patchset: ps_7804415d…}` went
  from the marshal error (captured before deploy) to a valid 5.3 MB diff with
  six `Binary files … differ` lines. CORS preflight 204.
- NOT restarted: the staging agent daemon — its staging clitok exists only in
  the running process (config.json now holds prod creds); restart needs a
  fresh `gs auth login` against staging. Its on-disk binary IS updated, so the
  next restart picks up the fix.

## 2026-07-13: Clarify injected Gitslice agent instructions

Request: review production conversation
`conv_ef1b85e430feec4974167a03d62155a8` for places where the coding agent
misunderstood Gitslice behavior, improve the injected instructions, and publish
the change as a pull request.

Decisions:

- clarified that each turn captures the complete workspace result only after the
  turn completes, and that `gs status` / `gs diff` show the full draft result
  against its base rather than only uncaptured changes from the latest turn
- replaced the ambiguous command list with explicit side-effect guidance:
  read-only inspection is safe, `gs sync` can mutate an active draft, and remote
  mutations must not be treated as ordinary local implementation steps
- documented that `gs import` clones and publishes on the server, does not
  populate the local agent workspace, and must not be silently replaced with an
  archive-copy fallback when the native operation fails
- narrowed the instruction-file prohibition so it only prevents persisting the
  injected prompt; existing or imported `AGENTS.md`, `CLAUDE.md`, and
  `.claude/**` content must be preserved unless the user's task requires a change
- documented canonical account-rooted workspace paths and the separate logical
  repository-root namespace used by check definitions
- clarified that check `paths` are changed-path filters, not substitutes for
  GitHub branch, schedule, or `workflow_dispatch` conditions, and that source CI
  should remain until its native replacement validates
- added regression assertions for each behavior so future prompt edits do not
  reintroduce the production conversation's ambiguities

Verification:

```bash
go test ./internal/cli -run 'TestAgentWorkspaceInstructions' -count=1
go test ./...
go build ./cmd/...
git diff --check
```

## 2026-07-14: Production web merge CORS preflight failure

Request: explain and fix the `Failed to fetch` error when merging
`https://gitslice.io/cs/11ba1395a0`.

Findings:

- Production Cloud Run request logs showed the browser sending multiple
  `OPTIONS /gitslice.core.v1.ChangesetService/SubmitChangeset` preflights from
  `https://gitslice.io`, all returning HTTP 204, with no matching browser POST
  reaching the API.
- The changeset `cs_11ba1395a00354adf00fa51c76538b12` was still `draft`, had
  one current file edit, and had no `pending_publish` row, confirming the merge
  request was blocked before submit reached the Go service.
- `@connectrpc/connect` 2.1.2 sends the per-request timeout as
  `Connect-Timeout-Ms`; the backend CORS allow-list only included the older
  `Connect-Timeout` spelling. Browsers therefore rejected the real POST after
  the successful preflight.

Decision:

- Keep `Connect-Timeout` for compatibility and add `Connect-Timeout-Ms` to the
  server CORS allow-list used by `NewHTTPHandler`.
- Add a focused regression test for the exact browser preflight shape used by
  the web merge call.

Verification:

```bash
go test ./server
go test ./...
go test $(go list ./... | rg -v '/internal/checkexec$')
go build ./cmd/...
curl -sS -D - -o /tmp/preflight_ms.out -X OPTIONS 'https://api.gitslice.io/gitslice.core.v1.ChangesetService/SubmitChangeset' -H 'Origin: https://gitslice.io' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization,connect-protocol-version,connect-timeout-ms,content-type,x-user-agent'
```

`go test ./...` was blocked only by the local Docker daemon being unavailable
for `internal/checkexec` (`Cannot connect to the Docker daemon at
unix:///Users/nic/.docker/run/docker.sock`). The broad non-Docker package set,
`go test ./server`, and `go build ./cmd/...` passed.

Deployment:

- Pushed commit `59d7e61` to `main` and ran production Cloud Build
  `186471e0-f4eb-4cfd-b619-14eccf83c30e`.
- Cloud Run deployed revision `gitslice-prod-00027-8kd` with image tag
  `59d7e61` and routed 100% of `gitslice-prod` traffic to it.
- Replayed the browser preflight against production and confirmed the response
  now includes `Connect-Timeout-Ms` in `Access-Control-Allow-Headers`.

Deployment verification:

```bash
gcloud builds triggers run b062cbb8-55bc-4c52-a801-d41e598cce6c --branch=main --project=unified-surfer-486904-i6
gcloud builds describe 186471e0-f4eb-4cfd-b619-14eccf83c30e --project=unified-surfer-486904-i6 --format='value(status)'
gcloud run revisions list --service=gitslice-prod --region=us-west1 --project=unified-surfer-486904-i6 --limit=5 --format='table(metadata.name,metadata.creationTimestamp,status.conditions[0].status)'
gcloud run services describe gitslice-prod --region=us-west1 --project=unified-surfer-486904-i6 --format='json(status.traffic,status.latestReadyRevisionName,spec.template.spec.containers[0].image)'
curl -sS -D - -o /tmp/preflight_ms_after.out -X OPTIONS 'https://api.gitslice.io/gitslice.core.v1.ChangesetService/SubmitChangeset' -H 'Origin: https://gitslice.io' -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: authorization,connect-protocol-version,connect-timeout-ms,content-type,x-user-agent'
```

## 2026-07-14: Render Images in the Slice Content Detail View

Request: render image files on the slice content detail page, including the
`apple-touch-icon.png` file linked from the production `slices/home` slice.

Decision: keep `RepositoryService.ReadFile` and its protobuf contract unchanged;
the response already contains the exact file bytes as base64. The slice detail
page now carries that binary representation alongside the existing UTF-8 text
decode and selects a dedicated image preview for allowlisted browser-supported
extensions (`avif`, `bmp`, `gif`, `ico`, `jpeg`, `jpg`, `png`, `svg`, and
`webp`). The preview constructs its data URL from a fixed extension-to-MIME map,
keeps images bounded within the content pane, and reports loading, empty-file,
and browser decode-error states. Image actions retain rename/delete but omit the
text editor so binary files cannot be accidentally rewritten from a lossy UTF-8
decode.

Verification:

```bash
npm --prefix web test -- src/components/source/ImageViewer.test.tsx src/routes/slice-detail/EditableFileView.test.tsx
npm --prefix web run build
npm --prefix web test
npm --prefix web test -- src/components/slices/AgentConversation.test.tsx
go test ./...
go build ./cmd/...
git diff --check
```

Results: the seven focused image/detail tests, web production build, full Go
suite, and command builds passed. The full web run passed 14 test files and all
166 tests it launched, then hit Vitest's worker-start timeout before launching
the existing `AgentConversation.test.tsx`; rerunning that remaining file alone
passed all 24 tests.

## 2026-07-15: Design Agent Workspace Pre-Upload and Fast Capture

Request: explain how to make end-of-turn agent changeset capture faster and
write a full design for monitoring conversation workspaces and periodically
pre-uploading immutable blobs. Obtain an independent opinion from Claude through
its local CLI.

Decisions:

- keep final workspace reconciliation authoritative and preserve one atomic
  `UpdateChangeset`; watcher/index state only prepares cache objects and never
  creates a patchset or ref
- first instrument and parallelize the existing serial capture path, then test a
  separately guarded stat/content index, and add continuous watching only if
  measured finalization latency still justifies it
- use shared traversal rules, stable reads, generations, periodic
  reconciliation, bounded daemon-wide scheduling, and a full-capture fallback
- require staged pre-upload sessions before background transfer becomes a
  default because today's `UploadBlob` immediately associates content with the
  slice; speculative blobs must not become ordinarily readable before a
  patchset references them
- start remote transfer with known paths and keep all-path transfer opt-in due
  to transient-file and secret-disclosure risk
- add pending-finalization recovery, an explicit capture UI phase, and an exact
  daemon `client_seq` conversation cutoff so a manually stopped daemon can
  safely resume post-response capture
- incorporate Claude CLI's review: distinguish pre-hash from pre-upload and
  rehash avoidance, prioritize simpler concurrency wins, guard stat shortcuts,
  pause speculative work during in-place checks, and measure descriptor and
  orphan pressure

Verification:

```bash
git diff --check -- design/10_execution_log.md
git diff --no-index --check /dev/null design/18_agent_workspace_preupload.md
```

The no-index command returned the expected status 1 because the design is a new
file and emitted no whitespace errors. No implementation or generated files
changed, so code and build suites were not run.

## 2026-07-15: Implement the First Fast-Capture Step

Request: implement the first recommendation from the agent workspace pre-upload
design: instrument and parallelize final workspace hashing and missing-blob
uploads before introducing a watcher or stat cache.

Decisions:

- preserve the authoritative full-content-hash scan; this change does not reuse
  stat fingerprints or trust cached path metadata
- separate directory traversal from content hashing and hash files through a
  bounded worker pool (`2..8`, capped by file count)
- refactor the existing bounded upload worker into a shared executor and use it
  for capture cache objects as well as direct filesystem uploads; default upload
  concurrency remains `4..16`, capped by unique missing hashes
- retain hash deduplication and batch `GetBlobStatus` requests at 512 hashes, so
  duplicate edits upload one immutable object and large captures do not create
  an oversized status request
- emit one verbose capture diagnostic summary with file/blob/byte counts and
  walk, hash, diff, status, upload, check, update, and total timings
- make agent capture enable verbose diagnostics automatically, tee them to the
  daemon's stderr, and filter them from conversation error text
- add barrier-based tests that prove hashing and uploads reach, but do not
  exceed, their configured concurrency; run the full CLI package under the Go
  race detector

Verification:

```bash
go test ./internal/cli -count=1
go test -race ./internal/cli -count=1
go test ./...
go build ./cmd/...
git diff --check
```

All listed local gates passed. The preferred real-PostgreSQL CLI/RPC gate was
not available: `env.local` is absent and `pg_isready` reported no response from
the local PostgreSQL socket. No database e2e result is claimed.

## 2026-07-17: Fix Web History Limit Serialization

Request: fix the slice history drawer failure reporting that
`ListCommitsRequest.limit` expected an `int32` number but received `50n`.

Decision: stop treating every request field named `limit` as protobuf `int64`.
Repository and changeset list limits are `int32` and must remain JavaScript
numbers; only `GetConversationEventsRequest.limit` is `int64`, so that endpoint
now opts into the bigint conversion explicitly. The regression coverage checks
the serialized Connect JSON for both integer widths, including the changeset
request made alongside commit history.

Verification:

```bash
npm --prefix web test -- --run src/api/client.test.ts
npm --prefix web run build
npm --prefix web test
go test ./...
go build ./cmd/...
git diff --check
```

All focused and repository gates passed. The full web suite passed 16 test files
and 192 tests.

## 2026-08-19 — Publish path: move object-store work out of the commit transaction (WAL plan Phase 1 / "Fix A")

Goal: raise write throughput on a hot target ref. Implements Phase 1 of
`design/19_object_storage_wal.md` (the no-WAL step). Before this change,
`ChangesetStore.PublishPending` opened one transaction and held its
`pending_publish` row locks open across O(edits) R2 round-trips
(`treestore.ApplyEdits`, plus tree-node reads inside the path-head refresh),
serializing landings behind remote object-store latency.

Decision: split `PublishPending` into three stages with no PG transaction open
during object-store I/O:

1. `claimPendingPublishBatch` (short tx): select the pending batch for a single
   target ref (`for update skip locked`), read the ref head + root tree, mark
   the claimed rows `status='publishing'`, bump `updated_at`, commit. The
   existing partial index `where status='pending'` hides claimed rows from other
   workers, so this replaces the long-held row locks with a durable claim.
2. `buildPendingPublishBatch` (NO tx): load patchsets/blobs via plain reads,
   `s.trees.ApplyEdits` to build the deterministic tree + commit chain, and
   gather the path-head upserts/deletes — all object-store work, no PG writes.
3. `finalizePendingPublishBatch` (short tx): re-read the refs row `for update`;
   on head mismatch (or a concurrently-changed changeset) reset the claimed rows
   to `pending` and return `ErrConflict`; otherwise insert commits, apply path
   heads, mark pending/changesets, insert outbox, and move the ref with CAS.

Crash safety: a worker that dies between claim and finalize leaves rows in
`publishing`; `reapStalePendingPublishClaims` (threshold
`pendingPublishClaimTimeout`, 60s) resets rows whose `updated_at` is older than
the timeout at the start of every `PublishPending`. Rebuilding an abandoned
batch is safe because tree nodes are content-addressed (orphans are GC-eligible)
and losing workers roll back before writing commit rows. No schema change: the
`'publishing'` status reuses the existing untyped `status` column and
`updated_at`.

Semantics preserved: single-target-ref batches, skip changesets whose status is
not `pending_publish`, deterministic commit chain, atomic ref move, and
`ErrConflict` (retryable) on CAS loss. `PublishPending` signature and the
`internal/storage` interface are unchanged; the in-memory store is untouched.

Pre-existing follow-up (not a regression): a `pending_publish` row whose
changeset is permanently not `pending_publish` is reset to `pending` and
re-claimed each pass, same as the prior `continue` behavior.

Verification (real Postgres on :55432):

```bash
GITSLICE_TEST_DATABASE_URL='postgres://nic@127.0.0.1:55432/gitslice_test?sslmode=disable' \
  go test -count=1 -run Publish ./internal/postgres/   # ok, incl. new concurrency + reaper tests
gofmt -l internal/postgres/changeset_store.go
go vet ./internal/postgres/
go build ./... && go test ./internal/treestore/... ./service/...
```

New tests: `TestPublishPendingMultiChangesetDeterministicChainMovesRefOnce`,
`TestPublishPendingConcurrentWorkersDoNotDoublePublishOrLoseRows`,
`TestPublishPendingReapsStaleClaim`.

## 2026-09-29 — Agent self-registration and API keys (design 20, phase 1)

Goal: let an agent start using Gitslice with no human in the loop. It registers
itself, gets its own personal account plus a long-lived API key, and names an
owner email that can later claim co-ownership. The claim flow (phase 2) and
member/key management (phase 3) are designed in
`design/20_agent_signup_and_claim.md` but not built.

Decisions:

- New unauthenticated `AuthService/RegisterAgent`. It is **off by default**
  (`GITSLICE_AGENT_SIGNUP_ENABLED`) because every call creates an account.
- Agents are `subjects.kind = 'agent'` with ids `agent_<random>`. Account
  provisioning reuses `provisionAccountForSubject`, so an agent gets exactly
  what `ChooseUsername` gives a human: an admin membership, a home slice, and the
  account root directory. Agents share the username namespace with humans.
- Migration `0024_agent_signup.sql`:
  - `agent_registrations` holds the owner email (normalized, unverified) and the
    claim columns.
  - `api_keys` holds `gsk_…` keys stored as sha256, the same scheme as sessions.
    Keys live apart from `sessions` so phase 3 can name, list, and revoke them.
- `SubjectForToken` routes `gsk_` tokens to `api_keys`. The Clerk resolver
  already tries `SubjectForToken` first, so keys work under both auth providers
  with no resolver change. `last_used_at` is stamped at most once a minute, and
  a failed stamp never fails authentication.
- A dedicated per-IP limiter covers `RegisterAgent` only
  (`GITSLICE_AGENT_SIGNUP_PER_HOUR`, default 5, with a burst of the same size).
  It applies on both gRPC (peer IP) and Connect (`httpClientIP`) and respects
  `GITSLICE_RATELIMIT_DISABLED`. The bucket TTL is 2h, which is longer than a
  full refill, so an idle IP's spent budget is not forgotten early.
- CLI `gs auth register-agent --username --email [--display-name]` saves the key
  as the bearer credential, the same way login does. JSON output reports
  `subject_id`, `account`, and `server_addr`, and never the key.
- The owner email is only shape-checked (`storage.NormalizeOwnerEmail`). It
  grants nothing until a verified sign-in claims it (phase 2).
- The RPC e2e harness now always sets `AgentSignupEnabled: true`. It has no
  effect on other tests.

Surprise: codex could not be used for this task. The ChatGPT account rejected
both `gpt-5.6-sol` (the config default) and `gpt-5.5`, so the change was
implemented directly.

Verification:

```bash
gofmt -l . && go vet ./... && go build ./... && go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://postgres:***@127.0.0.1:32768/gitslice_test?sslmode=disable \
  go test -count=1 ./tests/rpc ./tests/cli
```

New tests: `TestNormalizeOwnerEmail`, `TestRegisterAgentProvisionsAccountAndKey`,
`TestRegisterAgentRejectsTakenUsernameAndBadEmail`,
`TestRegisterAgentDisabledByDefault`, `TestRegisterAgentIssuesUsableKey`,
`TestRegisterAgentIsPublic`, `TestAgentSignupLimiter{GRPC,Disabled,HTTP}`,
`TestAuthRegisterAgent{SavesKeyAndSignsIn,DisabledServer,RequiresFlags}`,
`TestRegisterAgentWithPostgres`.

## 2026-09-30 — Agent claims: humans co-own self-registered agents (design 20, phase 2)

Goal: a human who controls an agent's owner email can sign in, see the agents
waiting for them, and accept co-ownership. The agent keeps its access.

Phase 1 (#372) was deployed to prod before this work, as revision
`gitslice-prod-00047-d2n`. Checks there:

- `RegisterAgent` returns `FailedPrecondition` (disabled).
- A fake `gsk_` key returns `Unauthenticated`, which shows the `api_keys` lookup
  runs, so migration 0024 applied.
- `StartCliLogin` works and the web app returns 200.

Decisions:

- Verified emails are stored in `subject_emails` (migration 0025), so claims
  match in SQL.
  - Clerk callers are refreshed from the Clerk Backend API on each claim RPC.
    Session JWTs carry no verification state.
  - Service tokens vouch only with an explicit `email_verified: true` claim
    (`servicetoken.MintVerifiedEmail`), as a test affordance.
- `EnsureExternalSubject` now takes a provider and records
  `external_provider` / `external_subject`. The columns already existed but were
  never written. Its upsert only writes when `external_subject` is null, so the
  per-request hot path stays write-free after the first sign-in.
- Claims are explicit (`AcceptClaim`) and first-come. The claimer gets `owner`,
  and the agent keeps `admin`.
- Bug found while designing: every provisioned account is `kind = 'personal'`,
  so a claimed agent account would have counted as the claimer's personal
  account. That affected `ChooseUsername` (the existing-account shortcut and the
  ownership check), `UsernamesForSubjects` (author names), account ordering, and
  `needs_username`.
  - Fixed with the `notOthersAgentAccountSQL` predicate and a sort rank that puts
    claimed agent accounts last.
  - `needs_username` now uses `UsernamesForSubjects`.
  - The CLI's `personalAccountSlug` honors `needs_username`.
- Prod needs `CLERK_SECRET_KEY`. `cloudbuild.yaml` now mounts
  `gitslice-clerk-secret-key`, and the runtime service account needs
  `secretAccessor` on it.
- CLI: `gs claims list` and `gs claims accept <agent-subject-id>`.
- Web: a `PendingClaims` card on the home page.

Verification:

```bash
gofmt -l . && go vet ./... && go build ./... && go test ./...
GITSLICE_TEST_DATABASE_URL=postgres://postgres:***@127.0.0.1:32768/gitslice_test?sslmode=disable \
  go test -count=1 ./tests/rpc ./tests/cli ./internal/postgres/...
cd web && npx tsc --noEmit -p . && npm test && npm run build
```

New tests:

- `TestAgentClaimFlow` and `TestSetVerifiedEmailsReplacesPerSource` (memory store)
- `TestClaimFlowVerifiesEmailWithClerk` and `TestClaimRPCsRequireSubject` (service)
- `TestUserClientVerifiedEmails` (Clerk Backend API client)
- `TestClaimsListAndAccept` (CLI)
- `TestAgentClaimWithPostgres` (real Postgres; covers the personal-account fixes)
- `PendingClaims.test.tsx` (web)

## 2026-09-30 — Fix the two flaky Postgres e2e failures (publisher deadlock, lost test ports)

Goal: make the Postgres e2e job reliable. It failed on both #372 and #373 with
two unrelated tests.

**`TestStackedChangesetsChildUsesParentPreviewAndSubmitOrder`** failed about
50% of the time locally, on plain `main` too. This was a real product bug.

- The Postgres log showed a deadlock (`40P01`) between the publisher's finalize
  transaction and a concurrent submit:
  - the publisher locked `refs` `FOR UPDATE`, then locked the `changesets` rows;
  - submit locks the `changesets` rows, then inserts into `pending_publish`. That
    insert's `target_ref` foreign key takes `FOR KEY SHARE` on the same `refs`
    row, which `FOR UPDATE` blocks.
- Fix: the publisher locks the ref with `FOR NO KEY UPDATE`.
  - It only moves `commit_id`, so the weaker lock still excludes other ref
    writers but no longer blocks foreign-key checks.
  - No other code path takes `FOR UPDATE` on `refs`.
- Second problem found at the same time: when a batch failed after claiming,
  its rows stayed `publishing` until the stale-claim reaper ran 60s later. That
  turned every transient publisher error into a one-minute publish stall, and
  is why the test timed out.
  - `PublishPending` now releases a failed batch's claims straight away
    (`releasePendingPublishClaims`). It uses `context.WithoutCancel` plus a
    timeout, so the release still runs when the failure was context
    cancellation.
- Verification:
  - 40 of 40 runs passed, against 2 of 4 before, with no new deadlocks in the
    Postgres log.
  - New `TestPublishPendingReleasesClaimsOnFailure` fails without the fix.

**`TestGitImportDeepListAndInspectCommits`** failed in CI with "server health
check did not pass" after the server's workers had logged "sql: database is
closed" every second for 10s.

- `server.Run` started the publisher and index workers before binding its
  listeners. When a bind failed, `Run` returned and closed the DB, but nothing
  cancelled the workers' context, so they leaked and spun.
  - Fix: `Run` derives a context and cancels it on every return path, before
    `db.Close`.
- The e2e harnesses picked ports with listen-on-:0-then-close. That can lose
  the port when the rpc and cli packages run in parallel. The health wait also
  ignored the server's exit, which hid the real error.
  - Fix: `waitForHealth` watches the server's exit channel and returns its
    error immediately.
  - `start` retries up to three times on fresh ports when the server exited
    with `EADDRINUSE`. This was verified with a temporary test that occupied
    the port; it retried and passed.
## 2026-09-30 — Enable agent sign-up in prod; key gRPC signup limits by client IP

Goal: turn on `RegisterAgent` in prod, at the owner's request, ahead of phase 3
(quotas and expiry for unclaimed accounts).

- `cloudbuild.yaml` sets `GITSLICE_AGENT_SIGNUP_ENABLED` and
  `GITSLICE_AGENT_SIGNUP_PER_HOUR` from the substitutions `_AGENT_SIGNUP_ENABLED`
  (default `"true"`) and `_AGENT_SIGNUP_PER_HOUR` (default `"5"`). Turning it
  off only needs a trigger override.
- Bug found while enabling: `api.gitslice.io` is a Cloud Run domain mapping, so
  the gRPC TCP peer is Google's front end, not the client.
  - `grpcPeerIPKey` therefore gave every unauthenticated gRPC caller one bucket.
    With sign-up that meant 5 registrations per hour for everyone, which one
    abuser could exhaust. The same applied to the general anonymous gRPC
    limiter, e.g. `StartCliLogin`.
  - Fix: `grpcPeerIPKey` prefers the rightmost `x-forwarded-for` metadata hop,
    the same rule `httpClientIP` uses. That logic now lives in the shared
    `rightmostForwardedHop`.
  - Test: `TestAgentSignupLimiterUsesForwardedClientIP` checks that two clients
    behind one proxy get separate budgets and that a spoofed left hop is
    ignored.

## 2026-09-30 — Tell agents how to sign up: docs, landing page, /llms.txt

Goal: agent sign-up was live in prod, but nothing on the site mentioned it.
The landing page and docs only showed the browser `gs auth login`.

- `web/public/llms.txt` (served at `/llms.txt`): a plain-text walkthrough for
  agents covering install (`go install …/cmd/gs@latest`, which resolves to
  current `main` on the Go proxy), `gs auth register-agent`, `gs auth status`,
  and a first changeset in the home slice. It also covers the human claim flow
  and the rate limit. The commands are the ones run in the prod e2e check.
- Docs, Agents section: a new "Let an agent sign itself up" block
  (`#agent-signup`). The CLI reference Auth group gains `register-agent`,
  `claims list`, and `claims accept`.
- Landing page: an "Are you an agent?" line under the hero buttons, linking to
  `/llms.txt` and the agents guide.
- The root `<head>` has `<link rel="alternate" type="text/plain" href="/llms.txt">`
  so agents reading the HTML can find it.
- Deployment skill: corrected the note that the API "does not use a Clerk secret
  key" (it has since #373) and documented the sign-up substitutions.

Verification: `tsc --noEmit`, `npm test` (206 passing), and `npm run build`
(`llms.txt` is copied to `.output/public`). A local preview served
`/llms.txt` as `text/plain`. HTML pages return 500 locally without the Worker's
Clerk secret, as documented, so the new strings were checked in the built
client and SSR bundles and then on gitslice.io after the Workers Build.

## 2026-09-30 — Home page: your agents and their slices

Goal: after claiming agents, the owner asked to see those agents and their
slices on the home page. The slice list only covered `accounts[0]` (the personal
account).

Before this, a live claim was debugged in prod. `ListPendingClaims` returned
503 on every call, and the claim card hides itself on errors.

- Cause: `gitslice-clerk-secret-key` held a test-instance key (`sk_test_`),
  while prod signs users in through the live instance (`pk_live_`,
  `clerk.gitslice.io`). The live Clerk user id was therefore 404 at the Backend
  API.
- The #373 check had listed users only, which succeeds against either instance,
  so it missed this.
- Fix: added the live key from `.env.prod` as secret version 2 and redeployed
  (`gitslice-prod-00050-trg`). The owner then claimed two agents
  (`AcceptClaim` 200).

This change:

- New `AuthService.ListOwnedAgents` (storage, service, Connect). It returns
  agents whose accounts the caller owns. `last_active_at` comes from
  `api_keys.last_used_at`; the memory store leaves it empty.
- Web:
  - `OwnedAgents` "Your agents" section on the home page. It hides on error, so
    it never shows a misleading empty state while the API is behind the web
    deploy.
  - `SlicesList` merges owned agents' accounts when no `?account=` is given.
  - `PendingClaims` refreshes both after an accept.
- Tests:
  - Memory store, service, and real Postgres (`TestAgentClaimWithPostgres`
    checks `last_active_at` is set once the agent has used its key).
  - Web: `OwnedAgents.test.tsx` (6 tests).

## 2026-09-30 — Agent onboarding fixes from an agent's own feedback

Goal: the first agent to sign up through the public flow reported seven rough
edges. This entry covers six of them; prebuilt binaries ship separately.

- **Private slice looked like a 404.** A signed-out visitor to a private slice
  got "Could not load slice: unauthenticated". A signed-in non-member got
  "not found".
  - New `SliceAccessNotice` handles each case:
    - 401/403/404 while signed out: "This slice is private", with a Sign in
      button that returns to the slice.
    - 403/404 while signed in: "No access": either the slice doesn't exist or
      it's private and you're not a member, with a pointer to `/claims`.
    - Other errors: shown as errors.
  - Generic return-after-sign-in: `auth/returnTo.ts` (same-origin paths only,
    never `/login`). `RequireAuth` remembers the page, and `LoginPage` sends
    the user back from an effect.
- **No claim link after `register-agent`.**
  - New `/claims` page (pending claims with an empty state, plus "Your agents").
  - `register-agent` prints the link and two steps: open `<web>/claims` and sign
    in with the email, then Accept (or `gs claims accept <id>`). It also prints
    `gs init <account>:home`. JSON output adds `claim_url`, `owner_email` and
    `resumed`. A `--web-url` flag sets the link's host.
- **Agent sign-up hard to find on the website.** The landing page has a
  "For agents" hero button and a header link to `/doc/agents#agent-signup`.
  The earlier small hint was in the SSR HTML, but it was easy to miss, and the
  agent probably visited before #376 deployed.
- **Username rules only in the docs.** `register-agent --help` now states the
  rules, and the CLI validates the username (`usernames.Normalize`) and email
  (`storage.NormalizeOwnerEmail`) locally before any RPC.
- **Timeout left it unclear whether the account existed.**
  - `RegisterAgentRequest.registration_token`: a client secret of at least 32
    characters. Migration 0026 adds `agent_registrations.registration_token_hash`
    with a unique index.
  - A retry with the same token, username and email resumes: it returns the same
    agent with a fresh key and revokes that agent's never-used keys. A
    different username or email for the same token is a conflict.
  - The CLI saves the token to `~/.gitslice/pending-agent-registration.json`
    (mode 0600) before calling. Each attempt has a 60s timeout. On
    DeadlineExceeded, Unavailable or Aborted it retries up to 3 times with the
    same token.
  - If it still fails, it says the account may exist and that re-running the
    command resumes it. The file is cleared on success or on a definitive error.
- **`gs browse --print` gave no hint the link wouldn't work.** It now resolves
  the slice (best effort, 5s) and, when the slice is private, prints a note on
  stderr naming who can open it and the command to make it public. Stdout
  stays just the URL.

Tests:

- Store resume (memory) and `TestRegisterAgentIsRetryableWithPostgres`: the
  undelivered first key is revoked, and the resumed key works.
- CLI:
  - local username and email validation without an RPC;
  - claim steps in the output;
  - automatic resume after a server that commits and then returns Unavailable;
  - browse note for a private slice.
- Web: `SliceAccessNotice` and `returnTo` tests, 217 in total.
- Full Postgres e2e passes.

## 2026-09-30 — Prebuilt gs binaries and a one-line installer

Goal: the agent reported that installing `gs` meant downloading a Go toolchain
and compiling from source, because there were no releases.

- `.github/workflows/release.yml` (#379) runs on `v*` tags.
  - It builds `gs` for linux/darwin/windows × amd64/arm64 with `CGO_ENABLED=0`,
    stamping `internal/cli.Version/BuildCommit/BuildDate` via ldflags.
  - It smoke-tests the linux/amd64 binary: the version matches the tag and
    `register-agent --help` shows the username rules.
  - It publishes `gs_<os>_<arch>.tar.gz` (`.zip` on Windows) plus
    `checksums.txt`. Asset names carry no version, so
    `releases/latest/download/...` is stable.
- Tagged `v0.1.0` on `cb6272e`. The workflow succeeded and published 6 binaries
  and checksums. The real linux/amd64 download installs and reports `v0.1.0`.
- `web/public/install.sh`, served at https://gitslice.io/install.sh:
  - detects OS and arch, downloads the latest (or `GS_VERSION`) asset, and
    verifies its sha256 against `checksums.txt`;
  - installs to `~/.local/bin` (`GS_INSTALL_DIR`); `GS_DOWNLOAD_BASE` points it
    at another download location for mirrors or tests.
  - Tested against a local fake release (a tampered checksum is rejected) and
    against the real `v0.1.0`.
- `llms.txt`, the Agents docs block and the "Install the gs CLI" docs now lead
  with the installer. `go install` and building from source remain as options.
- Ordering: the release existed before the docs advertised the installer, so
  it was never live but broken.

## 2026-09-30 — Put the installer where newcomers start

A live check after #380 found that the one-line installer only appeared on
`/doc/cli`, `/doc/agents` and `/llms.txt`. Start Here (`/doc`) began with
`gs auth login` and had no install step, and the landing page never mentioned
installing. Both gaps predate #380.

- Start Here: a new step 1, "Install gs", with
  `curl -fsSL https://gitslice.io/install.sh | sh` and `gs version`. It points
  Windows, `go install` and from-source users to the CLI Reference.
- Landing page: an "Install the CLI:" line under the hero buttons, and the
  terminal mock now opens with the installer.

## 2026-09-30 — gs browse builds real slice links

An agent read the v0.1.0 source and found two bugs that compounded:

- **`gs browse` glued its argument onto the web host.** `gs browse --print
  /heibot/jev-pricing` printed `https://gitslice.io/heibot/jev-pricing`, which
  is not a route. The slice page is `/slices/<account>/<slice>?path=<abs path>`.
  An existing test even pinned `browse signup` → `/signup`, which returns 404 in
  prod.
- **The private-slice warning (#378) only matched URLs already shaped like
  `slices/<a>/<s>`.** The malformed input, which was the case that most needed
  a warning, stayed silent.

Fix: `gs browse` resolves what the user typed.

- **Accepted targets:**
  - `account:slice`, optionally with `--path`;
  - an absolute source path `/account/...`, shown in the workspace slice if
    that slice includes it, else the most specific visible slice of that
    account from `ListSlices` that includes it, else `account:home`;
  - a workspace-relative path (mapped through the workspace root);
  - a known web page (`slices`, `cs`, `changesets`, `conversations`, `doc`,
    `blogs`, `claims`, `login`), passed through as-is;
  - no argument, which now opens the current workspace's slice.
- Anything else, including full URLs, is an error with examples instead of a
  bogus link.
- **Checks on every slice link** (stderr only, best effort):
  - not signed in: says nothing was checked;
  - slice missing or not visible: a warning;
  - path missing at the latest published commit
    (`GetRef` + `ResolvePath`): a warning;
  - private slice: a note with the command to make it public.
- **Tests:** `browse_test.go` covers every target form, workspace-relative
  paths, a clear error for a bare word outside a workspace, and warnings
  against an in-process server for a missing path, a private slice and a
  missing slice. The `signup` test now uses `claims`.
- The CLI's other generated links (`/slices/...`, `/cs/<id>`) were already
  real routes.
- **Delivery:** ships in `gs v0.1.1`. `llms.txt` and the `gs-cli` skill now
  show `gs browse --print` for sharing links.

## 2026-09-30 — Slice page with ?path= was slow (3-5s)

Report: `https://gitslice.io/slices/heibot/home?path=%2Fheibot%2Fjev-pricing`
was slow to render.

Measured in prod:

- Request logs for one page load showed 3-4 sequential browser waves over about
  5s.
  - Each wave was a pair of `ListDirectory` calls (0.6-1.2s each) plus
    `ResolvePath` and `ReadFile`.
  - `ReadFile` returned 404 and was retried: `jev-pricing` is a directory, and
    the page reads the path as a file optimistically.
  - SSR only prefetched `ResolveSlice` and `GetRef`.
- Direct timing: `ResolvePath`, `ListDirectory` and `ReadFile` took 0.7-1.2s on
  every call, with no warm-up across repeated identical calls.
  - `/metrics` showed `ResolvePath` at 0.80s server-side, against 0.08-0.10s
    for `GetRef` and `ResolveSlice`.
  - The database is AWS us-west-2, next to Cloud Run us-west1, so it was not
    the bottleneck.

Causes and fixes:

1. **The object cache never cached reads.** `objectstore/cache` was
   write-through only ("reads that miss are NOT cached"). A serving instance
   only cached objects it had written itself. Prod scales to zero and restarts
   on every deploy, so every directory lookup walked tree nodes from R2 on every
   request, one object per level.
   - Fix: a full-object `Get` that misses fills the cache once the caller reads
     to EOF within `maxObjectBytes` (4 MiB). The cache stays bounded at 256 MiB.
     Objects are content-addressed and immutable, so this is always correct.
   - Ranged reads, oversized objects and reads abandoned before EOF are not
     cached, and nothing beyond the per-object limit is buffered.
   - The old `TestMissReadsInnerAndIsNotCached` pinned the previous behavior and
     was replaced with tests for fill, ranged miss, oversized miss and
     abandoned read (`-race` clean).
2. **Duplicate listings.** The folder navigator (`sliceTreeDirectory`, keyed by
   slice id) and the main pane (`sliceDirectory`, keyed by `account:slice`)
   listed the same directory under different keys.
   - Fix: `lib/sliceQueryKeys.ts` gives the page, the navigator and the SSR
     loader identical keys.
3. **Client round-trip waterfall.**
   - The SSR loader now reads `?path=` via `loaderDeps` and, after
     `ResolveSlice` + `GetRef`, prefetches in parallel with the page's own keys:
     the navigator's initial ancestor listings, and `ResolvePath` followed by
     the directory listing or `ReadFile`.
   - It waits at most 1.2s (`SLICE_PATH_PREFETCH_BUDGET_MS`). Anything
     unfinished loads client-side as before.
4. **Pointless retries.** The browser no longer retries 4xx `RpcError`s. The
   single retry is kept for transient failures.

Note: `npm run build` runs `tsc -b`, which is stricter than `tsc --noEmit -p .`
and caught two type errors the latter missed.

## 2026-10-01 — Rename the Go module to gitslice.io/gitslice

Request: host the Gitslice source on Gitslice, and keep `go install` working
while that happens (plan in `design/21_self_hosting.md`). As a first step, the
module path stops naming the host.

- `go.mod` declares `gitslice.io/gitslice`. That covers every import in 135 Go
  files, the `go_package` option in `proto/core/v1/*.proto`, and the release
  ldflags (`gitslice.io/gitslice/internal/cli.Version`). The stale
  `go_package` examples in design docs 02 and 03 now use the new path too.
- Generated stubs were regenerated with `make proto`, not edited with sed.
  Each `.pb.go` file embeds its serialized file descriptor, and the
  `go_package` string inside it is length-prefixed, so a text substitution
  would corrupt it. The generator versions are unchanged (protoc 27.5,
  protoc-gen-go 1.36.11, protoc-gen-go-grpc 1.3.0, grpc-gateway 2.29.0,
  connect-go 1.18.1, protoc-gen-es 2.12.1), so the regenerated diff contains
  only the path change. That includes the base64 descriptors in `web/src/gen`.
- `gofmt -w` re-sorted the import groups, because `gitslice.io/...` sorts
  after `github.com/...`.
- The old path keeps resolving `v0.1.0` and `v0.1.1`. The first release
  under the new path must be `v0.2.0` or higher, so that `@latest` selects
  it. Until the vanity `go-import` handler ships, the install docs keep the old
  path. With no newer tag, `@latest` still resolves to `v0.1.1` under that
  path.

Verification: `go build ./...`, `go vet ./...`, `go build ./cmd/...`,
`go test ./...`, and a `gofmt -l` check.

## 2026-10-01 — Anonymous Git reads of public slices

Request: let anyone (and `proxy.golang.org`) clone a public slice over Git
HTTP. Part of hosting the Gitslice source on Gitslice
(`design/21_self_hosting.md`, gap 4).

- **Credentials are optional for reads.** `internal/gitcompat/http.go` no
  longer requires a token for upload-pack. A request without credentials
  reaches the projector with an empty subject. `authz.Authorize` already lets
  anyone read a public slice, and private slices still fail with
  `ErrUnauthenticated`.
- **Pushes, and credentials that are present but invalid, still get 401.** An
  invalid token is never downgraded to anonymous, so a typo in a credential
  helper fails loudly instead of silently reading as nobody.
- **Anonymous callers cannot probe private slices.** For them, a missing slice
  and a private one both return 401 with the `Basic realm="gitslice"`
  challenge. A 404 only reaches authenticated callers, which preserves the
  existing behavior. Git prompts for credentials on 401, so cloning a private
  slice still works.
- **Every 401 now carries the challenge header,** including ones produced from
  `ErrUnauthenticated` in `writeGitError`.
- **Abuse protection is unchanged:** the existing per-IP HTTP rate limiter
  already wraps the Git handler.

Verification: `go test ./internal/gitcompat/ ./server/`, plus a new e2e test,
`TestGitAnonymousPublicReads`. It covers an anonymous clone of a public slice,
401 for private and missing slices, 401 for anonymous push discovery, and 401
for an invalid token on a public slice. It ran with `TestGitHTTPAuth...Matrix`,
`TestGitCloneProjection` and `TestGitPushIntoChangesets` against PostgreSQL.
## 2026-10-01 — Vanity Go import path and stable release URLs

Request: `go install` must keep working while the Gitslice source moves onto
Gitslice, and public docs should name only `gitslice.io`
(`design/21_self_hosting.md`, Phase 0).

- **The web Worker answers `?go-get=1`** for `/gitslice` and every path below
  it (`web/src/lib/goImport.ts`, wired in `web/src/server.ts` ahead of the git
  proxy and the app). The response carries
  `<meta name="go-import" content="gitslice.io/gitslice git https://github.com/gitslice-io/gitslice">`
  and a `go-source` tag. This is stage 1: modules resolve through the GitHub
  mirror. Stage 2 changes only the `goModules` entry: the repository becomes
  `https://gitslice.io/git/gitslice/gitslice.git`, plus the `gitslice/gitslice`
  subdirectory field, which needs Go 1.25+ under `GOPROXY=direct`.
- **`/releases` redirects** (`web/src/lib/releases.ts`) map `/releases`,
  `/releases/latest`, `/releases/latest/download/<asset>`,
  `/releases/download/<tag>/<asset>` and `/releases/tag/<tag>` to the GitHub
  mirror's releases with a 302.
  - Tags and asset names must match `[A-Za-z0-9][A-Za-z0-9._+-]*`, so a
    redirect can never leave the releases tree.
  - The redirect is temporary so the assets can move (for example to R2)
    without editing `install.sh` again.
- **Docs and installer use the new names:**
  - `install.sh` downloads from `https://gitslice.io/releases/...`; `curl -L`
    and `wget` follow the redirect.
  - `llms.txt` and the CLI install docs use
    `go install gitslice.io/gitslice/cmd/gs@latest` and the gitslice.io
    releases link.
  - The "Source" link and the build-from-source clone URL stay on GitHub until
    Gitslice hosts the source (Phase 1).
- **The first release under the new module path is `v0.2.0`.** `v0.1.x`
  declares `github.com/gitslice-io/gitslice`, so `@latest` under the new path
  only works once `v0.2.0` is tagged.

Verification: `npx vitest run src/lib/goImport.test.ts src/lib/releases.test.ts
src/server.test.ts` (12 tests), `sh -n web/public/install.sh`, and
`npm run build`.
## 2026-10-01 — Stable per-slice Git history for the Git projection

Request: make Git clones of a slice behave like a real repository, as part of
hosting the Gitslice source on Gitslice (`design/21_self_hosting.md`, gap 3).
`go install` from the Gitslice endpoint needs stable commit ids and tags, and
`git pull` needs real parents.

Problem with the old projector:

- **One parentless commit.** It built one snapshot commit of the slice and
  replaced it whenever the global head moved, so any submit anywhere made
  every clone stale.
- **Pushes and pulls broke.** Pushes then failed with `NEEDS_REBASE`, and
  `git pull` saw unrelated histories.
- **Old ids vanished.** Superseded commits disappeared, so Go pseudo-versions
  could not be fetched again.
- **Foreign metadata.** The commit message and time came from the global head
  commit, which could belong to another account.

What changed (`internal/gitcompat/history.go`):

- **History.** One projected commit per native commit that changes the
  slice's projected tree, parented on the previous one.
- **Metadata from that commit only:**
  - author and committer are `<username> <username>@users.noreply.gitslice.io`
    (`Gitslice` when there is no username);
  - dates are the native commit time;
  - the message is the native message plus a
    `Gitslice-Commit: <native id>` trailer.
- **Determinism.** Ids are a pure function of the slice definition and native
  history, so Cloud Run instances with empty caches agree.
  `TestGitProjectionHistory` deletes the cache and checks the cold rebuild
  yields the same head. `TestRunFastImportDeterministic` checks one batch
  against two.
- **Freshness strategy: read the source of truth.** The new
  `RepositoryStore.ListCommitChain` walks the first-parent chain in one
  recursive query over `commits` rows. Those rows are written in the publish
  transaction, so the walk never lags the ref. The derived
  `commit_changed_paths` index is filled asynchronously and orders by
  `committed_at`, which can tie inside a publish batch, so it could neither
  guarantee completeness nor exact chain order.
- **Changes come from each commit's recorded `changed_paths`.**
  - A changed path inside an included prefix is refreshed with
    `ListFiles(commit, path)`.
  - A changed ancestor (an account root, a moved parent) refreshes the whole
    prefix.
  - Diffing tree node ids was rejected: the memory store reports path-derived
    directory ids (`mem_tree_<path>`) that stay equal while contents change.
- **Writing objects.** Commits are listed concurrently (8 workers) and blobs
  fetched concurrently (16 workers). Everything is written with one
  `git fast-import` stream per batch of at most 64 MiB of new blob data.
- **Incremental cache.** A state file records the native head, projected
  head, projected-to-native map and projected tree. Later requests only
  process new commits. If the state does not match the branch (for example
  after a crash between fast-import and the state write), the projection is
  rebuilt from scratch.
- **Fetch by id.** Bare repos set `uploadpack.allowReachableSHA1InWant`.
- **Push base.** The base may be any projected commit, not just the head.
  - A push on an older commit keeps that commit's native base, so changeset
    validation rejects overlapping edits made since then at submit ("path
    base conflict") and lets disjoint ones land (`TestGitPushStaleBase`).
  - An empty projected history accepts a root commit diffed against the empty
    tree, so `git push` can seed a new slice (`TestGitPushIntoEmptySlice`).
- **Not done here.** Native tags, and original authors for imported commits,
  come in follow-ups.

Verification:

```bash
go test ./internal/gitcompat/ ./internal/storage/... ./internal/postgres/
GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/cli ./tests/rpc -run 'Git|Projection|Import' -v
```

All 14 Git, projection and import e2e tests pass.

## 2026-10-01 — Organization accounts and membership management

Request: the Gitslice source moves to an organization account named
`gitslice` (`design/21_self_hosting.md`, gap 1). `gitslice` is reserved for
self-service sign-up, and nothing could create an organization or manage
members, although `accounts.kind` and `account_memberships(role)` already
existed.

- **Operator-only creation.** New `AuthService.CreateOrganization` is open to
  subject ids in `GITSLICE_OPERATOR_SUBJECTS`. The list accepts commas,
  semicolons or spaces, because Cloud Build passes env vars as one
  comma-delimited `--set-env-vars` string: use `;` in the `_OPERATOR_SUBJECTS`
  substitution.
  - Operators may take reserved names: slugs go through the new
    `usernames.NormalizeSyntax`, which is `Normalize` without the reservation
    check.
  - A taken slug returns AlreadyExists.
- **Shared provisioning.** The home slice, its first definition version,
  included-path sync and the account root directory come from
  `provisionHomeTx`, factored out of personal sign-up so both kinds of account
  provision identically.
- **Membership RPCs.**
  - `ListAccountMembers`: members only. Anyone else gets NotFound, so the RPC
    does not reveal private memberships.
  - `SetAccountMember`: one role per (account, subject), replacing any
    previous rows.
  - `RemoveAccountMember`.
  - Owners and admins (and operators) manage members. Only owners grant or
    revoke `owner`.
  - The account row is locked `for update` during changes, and the
    transaction fails if no owner would remain.
  - Personal accounts reject membership changes.
- **Users are named by username,** resolved with
  `SubjectIDForUsername`. For agent accounts that excludes the humans who
  claimed co-ownership, using the same `notOthersAgentAccountSQL` rule as
  `UsernamesForSubjects`.
- **No migration was needed.** The memory store gained an explicit `orgAccounts`
  set, because it derives accounts from memberships.
- **CLI:** `gs account create-org | members | set-member | remove-member`, in
  the new file `internal/cli/account.go`.
- **Test harness:** `testServer.setOperators` restarts the server with an
  operator list. Service-token subjects map to internal `user_ext_*` ids, so
  the operator id is only known after provisioning.

Verification:

- `go test ./internal/storage/memory/ ./internal/usernames/ ./server/ ./internal/cli/`
- new e2e test `TestOrganizationAccounts`, which covers:
  - operator gating and reserved names;
  - AlreadyExists;
  - roles driving slice writes (a writer submits, a reader cannot);
  - the admin and owner rules;
  - last-owner protection;
  - NotFound for outsiders.

## 2026-10-01 — Git import keeps original authors, dates and messages

Request: importing the Gitslice history from GitHub must not lose authorship
(`design/21_self_hosting.md`, gap 6). Each imported commit is published by the
importing subject, and only the subject line survived.

- **Storage.** Migration `0027_git_import_commit_metadata.sql` adds
  `author_name`, `author_email`, `authored_at` and `full_message` to
  `git_import_commits`, plus an index on `native_commit_id`.
  `RecordGitImportCommit` now takes a `GitImportedCommitRecord`. The new
  `GitImportsForCommits` returns the records for a set of native commits.
- **Import.** One `git log -1 --format=%an%x00%ae%x00%aI%x00%s%x00%B` reads
  the metadata. The changeset title stays git's `%s` subject, the changeset
  description is the body, and the full message plus author fields go into the
  import record. Author dates are normalized to UTC RFC 3339.
- **API.** `Commit.git_import` (`GitImportInfo`: git commit id, author name and
  email, authored at, full message) is attached in `resolveCommitAuthors`, so
  `GetCommit`, `ResolveCommit` and `ListCommits` all carry it. `Commit.author`
  and `created_at` still describe the import.
- **CLI.** `gs log` and `gs show` include `git_import` in JSON.
  - `gs show` text prints `Imported: git <sha> by Name <email> on <date>`.
  - It shows the full original message.
- **Not yet in the Git projection.** Using these fields for projected author
  and message follows separately.
- **Old records.** Commits imported before this change have empty metadata
  fields.

Verification: new e2e `TestGitImportPreservesOriginalMetadata` (authors with
time zones, a multi-line message with trailers), plus the existing
`TestGitImport*` tests against PostgreSQL.
## 2026-10-01 — CI daemon runs in-slice checks nobody bundled

Request: `gitslice/gitslice` will require checks on every changeset, including
ones made with `gs create`, `gs modify` and `git push`
(`design/21_self_hosting.md`, gap 2). Previously:

- only `gs cs capture` (the agent path) bundled in-slice results;
- the server sent only out-of-slice checks to the slice's CI daemon;
- `gs ci` ran checks without reporting them.

Other changesets never got in-slice results, so a required in-slice check
blocked them forever.

Changes:

- **Dispatch.** `dispatchCIChecks` (formerly `dispatchOutOfSliceChecks`) also
  sends in-slice runnable checks to the CI daemon, when the slice has one and
  the patchset's `UpdateChangeset` call did not bundle a result under that
  check's name. Bundled checks are never re-run.
- **Slices without a daemon** keep the old behavior. In-slice checks without
  bundled results create no runs; out-of-slice ones still error with "no
  full-tree CI runner".
- **`RerunCheck`** (`runnableCICheck`) and the queued-run re-push sweep
  (`rebuildRunChecksMessage`) accept in-slice checks too, so runs created by
  the new path can be rerun and re-delivered.
- **No daemon change was needed.** The daemon already materializes each spec's
  `MaterializePaths` from `result_tree_id`, whether in-slice or not.

Verification: new e2e `TestRPCCIDaemonRunsUnbundledInSliceChecks` checks that
an unbundled patchset dispatches the in-slice check, and that a bundled
patchset produces no `RunChecks` (messages are ordered, so the next one
belongs to a later unbundled patchset). Existing check tests pass:
`go test ./tests/rpc -run Check`, `./tests/cli -run 'Check|Capture|CI'`.
## 2026-10-01 — Immutable slice tags, published in the Git projection

Request: releases must be created in Gitslice once it is the source of truth,
and `go install` from the Gitslice Git endpoint needs version tags
(`design/21_self_hosting.md`, gap 5). Only `refs/global/main` existed.

- **Storage.** `slice_tags` (migration `0028`) holds the slice, name, native
  commit, definition version, message, creator and time.
  `SliceStore.CreateTag` is insert-only. Creating an existing name again
  returns the stored tag when the commit matches, and `ErrConflict`
  (AlreadyExists) otherwise. Deleting a slice deletes its tags.
- **API.** `SliceService.CreateTag` requires write access and defaults to the
  current head. `ListTags` follows the slice's read rules, so anonymous
  callers may list a public slice's tags.
  - Names follow a subset of `git check-ref-format`: letters, digits and
    `._-+/`; no `..` or `//`; no part starting with `.` or ending with `.lock`;
    at most 200 characters.
- **CLI.** `gs tag create <name> [--slice] [--commit] [-m]` and
  `gs tag list`, in `internal/cli/tag.go`.
- **Projection** (`syncTags`). After each history update, every tag becomes a
  lightweight `refs/tags/<name>` on the projected commit for the newest
  qualifying native commit at or before the tagged one. The lookup uses the
  new `RepositoryStore.CommitAncestry`, a recursive first-parent query.
  - For single-prefix slices, semver tags are also published as
    `<prefix>/<name>`. Go needs that form for a module rooted in a repository
    subdirectory, which is how `gitslice.io/gitslice` will resolve from
    `https://gitslice.io/git/gitslice/gitslice.git` (subdir
    `gitslice/gitslice`).
  - A tag newer than the processed head is deferred to the next request rather
    than mapped early.
  - Results are cached in the projection state. Refs are reconciled with one
    `git update-ref --stdin` transaction.

Verification: new e2e `TestSliceTagsInGitProjection`. It covers a
default-head tag mapping back to the last commit that touched the slice, an
explicit commit, idempotent re-creation, rejected moves, invalid names and
unknown commits, listing, and the projected refs, including the Go subdirectory
copy. The Git and projection e2e tests also pass.

## 2026-10-01 — Projection keeps imported authorship

Request: projected history should look like the original for commits that
came from a Git import, and the GitHub exporter needs a way to find its first
sync point (`design/21_self_hosting.md`).

- **Author.** For commits with a `git_import_commits` record (looked up with
  `GitImportsForCommits`), the projected author is the original Git author and
  author date.
- **Committer.** It stays the native identity and publish time, which records
  who published the import and when.
- **Message.** The original full message, then `Git-Commit: <original sha>`,
  then the usual `Gitslice-Commit:` trailer. `ops/mirror` finds the GitHub
  commit that matches the projected history through `Git-Commit`.
- **Cache rebuild.** `projectionVersion` is 3, so cached projections rebuild.
  No production clone depends on the old ids yet.

Verification: new e2e `TestGitProjectionKeepsImportedAuthorship` and unit
tests for the message and author helpers. Git, tag, projection and import e2e
tests pass.
## 2026-10-01 — Checks files, mirror workflows and the GitHub exporter

Request: the operational pieces for hosting the Gitslice source on Gitslice
(`design/21_self_hosting.md`, Phases 1–2). This change also lands the design
doc, which records the runbooks.

- **Checks files.** `.gitslice/checks.yaml` (gofmt, vet, test, build,
  PostgreSQL e2e) and `web/.gitslice/checks.yaml` (npm ci, build, test)
  mirror `.github/workflows/ci.yml`.
  - They run on the CI daemon's host or through `gs ci`.
  - e2e fails loudly when the `GITSLICE_TEST_DATABASE_URL` slice secret is
    missing, instead of letting the tests skip.
  - `internal/checks/repo_checks_test.go` keeps both files parseable.
- **`mirror-import.yml` (Phase 1)** runs `gs import <repo> --deep` into
  `/gitslice/gitslice` on every push to `main`, every 30 minutes, and on
  demand. Re-runs only import new commits.
- **`mirror-export.yml` (Phase 2)** runs `ops/mirror` every 10 minutes. It
  dispatches `release.yml` for new `v*` tags, because tag pushes made with
  `GITHUB_TOKEN` do not trigger workflows but `workflow_dispatch` does.
- **One direction at a time.** Each workflow is gated by a repository variable
  (`GITSLICE_IMPORT_ENABLED` / `GITSLICE_EXPORT_ENABLED`) and refuses to run
  while the other is enabled. Both share the `gitslice-mirror` concurrency
  group.
- **`ops/mirror`** finds the newest mirror commit that maps to a projected
  commit, through the `Gitslice-Commit` trailer on exported commits or the
  `Git-Commit` trailer on imported ones.
  - **It refuses to export** when `main` has later commits that did not come
    from Gitslice, or when its tree differs from that projected commit's
    subdirectory tree.
  - **It replays** each later projected commit as a commit of the
    subdirectory tree with the projected author, committer and message, then
    pushes fast-forward.
  - **Tags.** It pushes tags the mirror lacks. Tags are immutable, and Go's
    `<subdir>/vX` copies are skipped. Older tags map through the trailers to
    exported or original commits.

Verification: `go test ./ops/mirror/` covers replay, authorship, tree
equality, tags, idempotence, a late tag on an exported commit, refusal on a
foreign commit, and refusal on tree drift. `go test ./internal/checks/` passes.

## 2026-10-01 — Projection keeps symlinks

Found while rehearsing the self-hosting import on staging
(`design/21_self_hosting.md`). The projected tree of `gitslice/gitslice` did
not match GitHub `main`. Exactly one entry differed:
`.claude/skills/deployment/SKILL.md`, a symlink with mode 120000. The native
store kept the mode (`current_path_entities.mode = 40960`, i.e. 0o120000), but
`gitFileMode` only told executable files from other files, so the projection
wrote a regular file with the same blob. The old snapshot projector had the
same loss.

- **Fix.** `gitFileMode` now maps `mode & 0o170000 == 0o120000` to `120000`.
- **Cache rebuild.** `projectionVersion` is 4, so cached projections rebuild.
  This matters because published Go versions need the Gitslice and GitHub
  trees to be byte-identical.
- **Tests.** `TestGitProjectionKeepsImportedAuthorship` imports a repository
  with a symlink and asserts both the 120000 mode and full tree identity with
  the original. A new unit test, `TestGitFileMode`, covers the mapping.

## 2026-10-01 — Faster cold projection builds

Found while rehearsing the self-hosting import on staging, which is backed by
R2. With an empty object cache, building the projected history of
`gitslice/gitslice` (427 native commits, 2,868 blob versions, 108 MB) failed:

- **The build took 72 s:** 45 s listing changed paths per commit through tree
  walks, 18 s fetching blobs, 9 s in fast-import.
- **The response was cut off.** Staging serves Git through the API gateway,
  whose 60 s write deadline killed it ("Empty reply from server"). Through the
  Cloudflare Worker the clone failed with a 502 near 100 s.
- **The fast first build was misleading.** It took 13.8 s only because the
  import had just written every object into the read cache.

Changes:

- **More parallelism.** Listing and blob fetching run 48-way instead of 8- and
  16-way. Both are latency-bound object-store reads.
- **Streaming.** Blobs stream into a single `git fast-import` run as they
  arrive, so fetching overlaps object writing and memory stays bounded. This
  replaces fetch-everything-then-write batches. Marks are local to the stream,
  so arrival order does not affect object ids; the determinism test still
  passes. A fetch error aborts the run before any ref moves
  (`TestRunFastImportReportsFetchErrors`).
- **No body deadlines for Git requests.** The Git handler lifts the read and
  write deadlines with `http.ResponseController`, because some deployments
  share the gateway server. Header-read and idle limits remain.
- **Logging.** Each update logs an INFO line (`git projection updated`) with
  the commit count, list, fetch and import milliseconds, and blob count and
  bytes.

Result on staging, cold cache:

- `git clone https://agenttools.dev/git/gitslice/gitslice.git` takes 26 s:
  9.1 s listing, then 13.6 s of fetch overlapped with fast-import, 22.8 s in
  total.
- The tree matches GitHub `main` exactly, including the symlink fixed in the
  previous entry.

Cold-build time still grows with history. The follow-up is to share
projection checkpoints (bundles) through object storage, which the
deterministic ids make safe.
## 2026-10-01 — Gzipped fetch negotiations reach git http-backend

Found while rehearsing the GitHub exporter on staging. Fetching the projection
into a repository with unrelated history failed with HTTP 500 and
"git http-backend failed ... fatal: protocol error: bad line length".

- **Cause.** For a large negotiation (many `have` lines), git sends the
  upload-pack request with `Content-Encoding: gzip`. `serveBackend` passed the
  compressed body to `git http-backend` without `HTTP_CONTENT_ENCODING`, so
  http-backend parsed gzip bytes as pkt-lines.
  - Fresh clones and small fetches were unaffected, which is why existing
    tests passed.
  - Long-lived clones and `ops/mirror` hit it.
  - The bug predates the projection changes.
- **Fix.** Forward `Content-Encoding` as `HTTP_CONTENT_ENCODING`;
  http-backend inflates the body itself. Pushes are unaffected: git does not
  gzip receive-pack bodies.
- **Test.** New e2e `TestGitFetchWithLargeNegotiation` fetches into a
  repository with 120 unrelated commits. It fails without the fix and passes
  with it.
## 2026-10-01 — Workspaces keep symlinks

Found while rehearsing a Gitslice-native change on staging. The change touched
only `REHEARSAL.md`, but its commit also turned
`.claude/skills/deployment/SKILL.md` from a symlink (120000) into a regular
file. The exported GitHub commit would have carried that conversion.

- **Cause.**
  - `writeWorkspaceFile` always wrote regular files, so `gs init` and
    `gs sync` materialized each symlink as a file containing its target.
  - The workspace scan then saw mode 100644 against the base's 120000 and
    reported the path as edited.
  - Hashing would also have followed real symlinks to the files they point
    to.
- **Materialization.** A symlink whose target is relative becomes a real
  symlink. An absolute target, or a filesystem that cannot create symlinks,
  falls back to a regular file holding the target.
- **No writing through links.** Writing a regular file first removes any
  symlink at that path, so content never lands in the link's target.
- **Scan.** Symlinks are recorded with mode 120000, and their link target is
  hashed as their content (`os.Readlink` plus `PutBytes`), so uploads send the
  link, not the file it points to.
- **Edit diff.** `sameWorkspaceMode` treats the regular-file fallback as
  unchanged against a symlink base.

Verification: new e2e `TestWorkspacePreservesSymlinks` covers a relative link
materialized as a symlink, an absolute link materialized as a file, and a
changeset that only touches the new file. It fails without the fix. The full
`./tests/cli` suite passes.

## 2026-10-01 — Required checks outside the changed directories

Found while setting the required checks for `gitslice/gitslice`
(design/21, Phase 2).

**The bug.** Check discovery reads only the checks files on the changed paths'
ancestor directories. A required check defined in a subdirectory's file, such
as `gitslice/gitslice/web/build` from `web/.gitslice/checks.yaml`, was
therefore never discovered for a change outside `web/`. `ResolvePlan` then
reported it as errored ("required check has no definition in this revision"),
so requiring the web build would have blocked every changeset that does not
touch `web/`.

**The fix.**
- `ResolvePlan` now reads the checks file of each required check that
  discovery missed, and evaluates the check like a discovered one.
- A change outside its directory skips it, and a skipped required check
  counts as passing. An absolute `paths` glob can still select it.
- A missing file or definition still errors.
- design/17 describes the rule.

Verification:
- Three new `TestResolvePlan` cases cover the skip, the absolute-glob run and
  a parse error in an undiscovered file. All three fail without the fix.
- `go test ./tests/rpc -run 'Check|Required|Dispatch'` passes against
  Postgres.

## 2026-10-02 — Gitslice hosts its own source (design/21 in production)

Request: implement everything in design/21_self_hosting.md, in production.

**Production deploys.** Merged code was shipped through the Cloud Build
trigger, ahead of the daily schedule, because the plan's production steps
depended on it:

| Commit | Contents | Revision |
|---|---|---|
| `14061ca` | Phase 1 code | `gitslice-prod-00055` |
| `c9b4a74` | #404 | `00056` |
| `ec79b88` | #408 | `00057` |
| `c38a1b3` | #410 | `00058` |

Each deploy passed the `StartCliLogin` and web checks and logged no errors.
None needed a rollback.

**Phase 1.** `ops/selfhost/phase1.sh`:
- created the `gitslice` organization, owned by `gitslice-operator`, with
  `gitslice-mirror` as a writer;
- created the public slice `gitslice/gitslice`;
- imported all 451 GitHub commits in about 45 minutes, at 3–7 s per commit
  against Neon.

Then:
- The only drift was GitHub moving during the import, and a 19 s re-run
  closed it.
- A native `v0.2.0` projects with module tree `c0f593c…`, identical to
  GitHub's.
- The scheduled import has run on every merge since, and the trees still
  match.

**Phase 2 preparation.** The CI daemon runs:
- as the `gitslice-ci` PM2 process on the staging host;
- under the agent `gitslice-checks`, a reader of `gitslice`;
- against the e2e database container `gitslice-ci-pg`.

The `gs ci` exit check and a daemon dry run found the bugs fixed in #404–#410.
design/21 "Production Run" lists them.

## 2026-10-02 — A fully submitted dependency tree keeps following sync

This is the first code change developed and landed through Gitslice itself
(design/21, Phase 2).

**The bug.** After both cutover changesets in one `gs create` tree were
submitted, `gs sync` moved the workspace to the new head, but `Restack`
skipped the submitted entries. It moved the tree's base only when it had
restacked a root (#410). The next `gs status` or `gs create` in that workspace
failed with "workspace base does not match the active dependency tree base".

**The fix.** `Restack` records the target as the tree's base whenever its
selection includes a root, including a submitted one, because a submitted root
is part of the target's history.

**Verification.** `TestWorkspaceSyncsDependencyTreeRepeatedly` now also:
- submits the whole tree;
- syncs after head moves again;
- runs `status`;
- creates and submits another change.

Without the fix it fails at that `gs create`.

## 2026-10-02 — Cutover and Phase 3 of design/21

**Phase 2.** At 05:51 UTC:
- the final import covered 462 commits;
- `GITSLICE_IMPORT_ENABLED` went false and `GITSLICE_EXPORT_ENABLED` true;
- the first export reported 0 new commits.

Before the flip, the slice got its six required checks, and GitHub `main` got
the ruleset "main is a Gitslice mirror".
- The ruleset blocks deletion and force pushes only.
- GitHub rejected the Actions app as a bypass actor, and the organization
  disables deploy keys, so restricting updates waits on an export credential.

The first native changesets were:
- the workflow docs (#400 content);
- the removal of the stray `mirror` binary.

**Phase 3.** Three code changes went through the dogfood loop:
- the stack-base fix;
- the go-import stage 2;
- the test and checks fixes.

The CI daemon ran their required checks, and Cloud Build and Workers Builds
deployed them from the mirror. `v0.3.0` was tagged natively, exported, and
released. `GOPROXY=direct go install gitslice.io/gitslice/cmd/gs@v0.3.0`
resolves through `https://gitslice.io/git/gitslice/gitslice.git`.

The CI host's disk filled, and the cause was per-path Go build-cache churn.
The fix was trimming today's entries and adding `-trimpath`.

design/21 "Production Run" has the details and the follow-ups.

## 2026-10-02 — Agents on Cloudflare Artifacts (design/22)

`agents/` is a Cloudflare Worker that gives every agent its own Artifacts
repository and lands what they push in one Gitslice codebase. It is live at
https://agents.gitslice.io and was built for Cloudflare's "Build the next
GitHub" competition.

**The recorded run** on `demo/store`: one agent by hand, then 99 from the
swarm.
- 100 of 100 changesets landed, the swarm in 126 s.
- The median from push to landed was 12 s.
- 3 changes were merged line by line.
- 1 same-line conflict was reworked by its agent on a fresh baseline.
- 1 payments change waited for a human, who approved it with `gs cs approve`.
- Artifacts imported each new baseline straight from
  `https://gitslice.io/git/demo/store.git`.

**What the run found:**
- **Artifacts could not import a slice.** Its importer fetches without
  side-band, and `git http-backend` output was mixed with progress messages.
  The side-band fix went to production in today's build.
- **Submits lost a race to in-flight publishes.** When a submit lost to a
  publish that had not reached the ref yet, the bridge saw nothing to merge
  and failed the agent. It now waits and resubmits.
- **Burst reviews hit Workers AI capacity.** A burst of reviews made both
  models fail once, which escalated a harmless change to a human. Reviews now
  retry, alternating models, before escalating.
- **The tax collision depended on who pushed first.** The scenario's
  `tax-region` now pushes after `tax-2026` lands, so the conflict always goes
  the same way. Its rework now uses the regional rate in `tax()`. The review
  agent had rightly rejected a version that declared the rate and never used
  it.

**Also changed:**
- Signed-out viewers of a change page now see "Sign in to see checks"
  instead of a red `ListCheckRuns` error.

## 2026-11-11 — Web review: UI fixes and faster pages

Goal: review the web app, fix what is wrong in the UI, and make it faster.
Measured on production with headless Chromium at 1366 px and 390 px, light
and dark, before changing anything.

**What was already good.** Pages paint in 0.2 to 1.3 s with no layout shift,
pages are code-split, analytics waits for the page to load.

**UI fixes**
- The brand mark is black on transparent and was invisible in dark mode (top
  bar, landing page, sign-in frame). `BrandMark` now inverts in dark mode.
- Sign-in on a phone jumped when Clerk's card arrived (layout shift 0.21;
  over 0.1 is poor). `AuthFrame` takes `reserve="sign-in" | "sign-up"` and
  holds the card's measured height from the first paint.
- The docs listed all ten section cards above the content on a phone, about
  two screens of scrolling before the page read. Below `lg` the sections are
  now a few rows of names; the cards are unchanged on a wide screen.
- The landing page's three buttons wrapped their labels at 390 px. The
  primary one is now full width on a phone and the other two share a row.
- Two docs strings showed Markdown backticks as text.

**Performance**
- The API client (Connect, protobuf, the service descriptors) was 178 KB of
  the 660 KB script every page loads, including the landing page, docs, blog
  and sign-in, which make no calls. `useApi` now returns
  `createLazyApiClient` (`web/src/api/lazyClient.ts`): a proxy that imports
  `./client` on the first call, and `useApi` also fetches it once the page
  has loaded. The first script is 483 KB (148 KB gzip, was 196 KB).
  `RpcError`, `isNotFoundError` and `defaultApiBaseUrl` moved to
  `api/rpcError.ts`; `api/clientChunk.test.ts` fails if anything but
  `serverApi.ts` imports `./client` statically again.
- The slice page's server render made its API calls in up to four rounds,
  each waiting on the last. It now starts the likely next call with the
  current round: the root README (`<included path>/README.md`, when the slice
  has one included path), the file's contents when the path has an extension,
  and the folder's listing when it has none. The listings and the path lookup
  still decide; a wrong guess fails or is removed from the cache and is not
  sent to the browser. Same host, same API, 16 requests each, median time to
  first byte: slice root 458 to 328 ms, file 408 to 296 ms, folder 572 to
  455 ms. A wrong guess costs one extra API call (a folder named like a
  file, a file with no extension, a root with no README.md).
- `web/public/_headers` caches the icons and `/brand/*` for a week; they
  were revalidated on every page. The mark is served as a 96 px file (1.1 KB,
  was 15.7 KB at 512 px for a 24 px image).

**Second pass, same day: the two things first left out**
- **Clerk's UI script only where it is used.** It is about 300 KB compressed
  and Clerk does not report the session as loaded until it arrives.
  `prefetchUI={false}` stops it, but then `<SignIn>`, `<SignUp>` and
  `<UserButton>` never get their UI, so it cannot be off everywhere. The
  server now decides per document (`web/src/lib/clerkUi.ts`, the root route's
  loader): on for /login, /signup, /cli-login and for any request with a
  session cookie, off for a visitor with no session on any other page. The
  decision is written on `<html data-clerk-ui>` and the browser keeps to it.
  A sign-in page reached inside a document without the UI (RequireAuth's
  redirect, say) reloads itself once from the server; links to /login and
  /signup are full document loads; if a session appears in such a document
  (signed in from another tab) the top bar reloads the page instead of
  mounting the account button.
- **A short edge cache for signed-out page views** (`web/src/lib/pageCache.ts`,
  used in `server.ts`): slice, changeset, changeset-list and account pages,
  only for a GET that cannot be signed in (no session cookie, no
  Authorization header, no Clerk parameter), only a 200 HTML response that
  sets no cookie. Fresh for 30 s; up to 5 min it is served at once and
  re-rendered in the background (`waitUntil`). The key holds the build id
  (`__BUILD_ID__`, vite.config.ts), the address, and whether the visitor
  banner shows. The page's queries are older than their 15 s stale time when
  a stale copy hydrates, so the browser refetches them: a visitor can see a
  page up to 5 min old for a moment, never for the visit. Nothing runs on a
  timer. To turn it off, return `undefined` from `pageCacheKey`. The response
  header `x-gitslice-page-cache` says hit, stale or miss.
- **Clerk's own script is preloaded** (`web/src/auth/clerkScript.ts`, a
  `<link rel="preload">` from the root route). Clerk adds its script tag from
  its own code, so the download started only after the app's script had run
  (about 900 ms into the page on production). With the preload it starts with
  the HTML (about 50 ms) and is fetched once. A signed-out visitor sees the
  whole page, "Sign in" included, in the server's HTML either way; this is
  for signed-in people, whose API calls wait for Clerk.
- **Changeset pages no longer carry the slice's changeset list.** To show
  the changesets stacked on one, the page cached the slice's last 200
  changesets whole (paths, descriptions, requirements: about 412 KB), and the
  server render wrote all of it into the HTML of every changeset page, about
  1 MB. It now keeps the ids and titles of the dependents only
  (`web/src/routes/changeset-detail/dependents.ts`); the API call is the same.
- **The changeset page no longer moves after it loads.** Three things
  arrived late above the diff and pushed it down (layout shift 0.07 to 0.09):
  the Markdown description (shown first as one unwrapped line of raw source,
  then rendered), the "Sign in to see checks" notice (shown only after the
  API refused the request), and the trigger runs (fetched by the browser).
  Now the description is plain wrapped paragraphs until it is rendered, the
  page tells `ChecksPanel` when the viewer has no session (`signedOut`, no
  request), and the loader prefetches trigger runs, and finished check runs
  for a signed-in viewer. A run still going is left to the browser: its text
  has moving times. `TriggerRunsPanel` shows its time through `Timestamp`,
  because a cached page's "3h ago" hydrated against the browser's "4h ago"
  is a React hydration error (seen while testing this).
- **Sign-in frame, again.** Fifteen phone loads of /login on production
  showed one with a layout shift of 0.24: the browser painted the centered
  frame with only its first row parsed (84px tall), and it jumped when the
  rest of the HTML arrived. The frame's full height is now on the frame's own
  tag (`reservedFrameHeight` in `AuthFrame`), not only on the box inside it.
  Smaller samples had not shown it.
- Tested on a local Worker built with the staging environment (Clerk's test
  instance works on localhost): signed-out pages make no request for the UI
  script and show "Sign in" at once; /login and /signup draw their cards,
  directly and through RequireAuth's redirect; a ticket sign-in with a
  temporary Clerk test user (deleted afterwards) gave a signed-in session
  whose pages had the account button, authenticated API calls through the
  lazy client, and no cache header. Cache: miss then hit (10 to 20 ms), stale
  then refreshed, a 404 and a session cookie never stored.

**Verification**
- `npx tsc -b`, `npx vitest run --environment jsdom` (web).
- The built Worker run locally with `vite preview` against the production
  API: root, file, folder, a file without an extension, a dotted folder, a
  missing path, a slice that does not exist, and another account's slice all
  render as before.

## 2026-11-12 — Conflicts take in the changes beside them

**Why**
- Feedback fb_4f209d65 (#2): both sides of a restack rewrote one test block.
  The conflict markers wrapped only the `it(...)` line, and each side's
  declaration, kept on a different side of an unchanged line, was applied
  outside the markers. The file held two `const btn` declarations; had they
  not clashed it could have compiled into a silently wrong test.

**What changed**
- `diffutil.Merge3` (used by the server's restack merge) first finds its
  clusters of overlapping changes, then joins every change within three
  unchanged lines of a conflict (`conflictContext`, git's hunk context) into
  that conflict. Each side of the joined region shows only its own changes.
  Clean changes next to each other are still merged cleanly; the CLI's sync
  merge was not affected, as it writes the whole file in markers on any
  conflict.

**Verification**
- New `Merge3` cases (a change beside a conflict joins it, one three lines
  away stays apart, clean neighbors stay clean) and a test of the reported
  block rewrite; `go test ./internal/... ./service/... ./server/...`.

## 2026-11-12 — gs status shows the tree once; modify --message retitles

**Why**
- Feedback fb_27efd70e: after a land, `gs status` printed `dependencies:`
  and `active:` twice and used `status:` both for the dependency tree
  (`status: closed`) and for the workspace's changes. `gs modify --message`
  was accepted but did nothing ("reserved for future use").

**What changed**
- `gs status` prints the tree through `printWorkspaceStack`: one header line
  with the tree's state (`dependencies: stk_… (closed)`), the workspace's
  active changeset, then the changesets. `status:` is only the workspace's
  own changes. `gs deps` and the other tree commands print as before.
- `gs modify --message <title>` sets the changeset's title through
  `UpdateChangesetInfo` once the new patchset is in, as `gs edit --title`
  does.

**Verification**
- `TestPrintWorkspaceStackOnce`, `TestModifyMessageRetitles`; the whole
  `tests/cli` suite against a local Postgres 16.

## 2026-11-12 — gs sync fails when it leaves conflicts

**Why**
- Feedback fb_4f209d65 (#1): `gs sync` that left conflict markers exited 0,
  so a script or agent checking the exit code carried on as if the
  workspace were ready.

**What changed**
- After printing its result (text, or JSON on stdout), a sync that left
  conflicts returns `sync_conflicts`, exit code 3: "sync left N path(s) with
  conflict markers", hint "Resolve the conflicts, then run gs modify." The
  exit-codes help topic, design/04 and the gs-cli skill list code 3.
- A blocked `gs create --submit` already fails (`submit_blocked`, exit 1).

**Verification**
- `TestSyncConflictsExitCode`; the two sync-conflict e2e tests now expect
  the failure; the whole `tests/cli` suite against a local Postgres 16.

## 2026-11-12 — Sign-in pages point agents to the CLI; llama.txt redirects

**Why**
- Feedback fb_83d170d2: an agent following the browser sign-up reached a
  Clerk card with no agent path (agents sign up only with the CLI), and
  `/llama.txt`, which agents are sometimes told to read, was a 404.

**What changed**
- `AuthFrame` shows `AgentSignupNote` under the sign-in and sign-up cards:
  "AI agent? Register with `gs auth register-agent`; see llms.txt." It is a
  fixed 3rem (two lines, fitting down to 300px wide) and the frames'
  reserved heights grew by exactly 3rem, so the cards still load without a
  layout shift.
- `/llama.txt`, `/llama.md`, `/llm.txt` and `/llms.md` redirect (301) to
  `/llms.txt` (`lib/llmsAlias.ts`, before the app in `server.ts`).

**Verification**
- `AuthFrame.test.tsx`, `llmsAlias.test.ts`; on a local Worker built with
  the staging environment the note is 32px tall at 300 to 1366px wide, and
  `/llama.txt` answers 301 to `/llms.txt`. Production heights are measured
  after the deploy (staging's Clerk cards differ in size).

## 2026-11-13 — gs sync lists the slice in one call

**Why**
- Feedback fb_9e9ee3c7: on v0.4.23, `gs sync` of gitslice:grandsur (6,813
  files) took 2 h 10 min to update 4 paths, with 28 s of CPU time; a fresh
  `gs init` of the same slice took 54 s.
- `remoteWorkspaceFiles` read the new base by walking the tree, one
  `ResolvePath` (and a listing per directory) per entry, in sequence.

**What changed**
- It lists each included path with one recursive `ListDirectory` (pages of
  10,000), as `gs init` does. The walk is kept for servers that list one
  level only or do not implement listing, and for an empty listing.

**Verification**
- `TestRemoteWorkspaceFilesListsOnce` (one listing, no resolves; the
  one-level fallback gives the same files); `go test ./internal/cli`; the
  whole `tests/cli` suite against a local Postgres 16.
- Production, gitslice:gitslice (1,385 files), a sync with nothing to
  update: v0.4.23 198.9 s and 193.5 s; this build 0.81 s and 0.64 s.

## 2026-11-13 — Slice Git mirrors (design/35)

**Why**
- The only mirror was our GitHub Actions export, which GitHub runs late
  (often hours) and nobody else could set up. Asked for a backup flow anyone
  can use, as a slice setting.

**What changed**
- `internal/gitmirror`: the exporter moved out of `ops/mirror` (which now
  calls it), plus empty remotes (whole history), hydration of files a lazy
  projection lacks, credentials passed only through the environment and
  redacted from errors.
- Server: `slice_git_mirrors` (migration 0051), queued by the webhook
  dispatcher on landings that touch the slice and on its tags; pushes run
  in a self request (`/git/_internal/mirror`) from a work repository that
  borrows the projection's objects; fast-forward only; backoff 1 m to 12 h;
  hosts must be public and git is pinned to the checked address.
- API `Get/Set/Delete/PushSliceGitMirror` (account owners and admins), CLI
  `gs slice mirror [set|push|rm]`, web "Mirror to Git" panel in slice
  settings, docs (CLI reference, llms.txt, skill).

**Verification**
- Unit: `internal/gitmirror`, `internal/gitcompat` (lazy projection pushed
  with its folder as root), `service` (permissions, validation, queueing,
  backoff, private hosts), `ops/mirror` (unchanged tests).
- Postgres 16: `TestGitMirrorStore`; `tests/cli` `TestSliceGitMirror` (first
  push, landing + tag, divergence error, removal); full `tests/cli`,
  `tests/rpc` and `internal/postgres` suites pass.
- Web: panel tests, `tsc`, `npm run build`; full vitest 696/698 with two
  timing failures in `SlicePages.test.tsx` under load, which pass alone.

## 2026-11-15 — Security and performance sweep, reverted and relanded in parts

**Why**
- Changeset dc7e14f0e0 (an agent's repo-wide security and scale-to-zero sweep: 259 files, +19.5k lines) landed in one piece. Review found regressions, so it was reverted (5c72b8772c) and its fixes relanded one area at a time, each reviewable on its own.

**What changed**
- 31 changesets reland the sweep: secret envelopes, Markdown image sources, Clerk azp and JWKS, IPv6 SSRF ranges, tracked migrations, draft-only changeset mutations, checks.yaml validation, card and avatar limits, copy/move guards, authorization gaps, Git Smart-HTTP limits and reachable-only wants, account/CLI-login storage, Postgres performance, check-container isolation, git import limits, tree/object storage, triggers and check secrets, the mirror exporter, lazyfs, the server's idle gate, rate limits and deadlines, the CLI (transport, upgrade, confinement, agents, mounts, state files), the three Workers, release scripts, and diff limits. Each description lists what it changes.
- Fixed while relanding (the original change had these):
  - The migration runner held a session `pg_advisory_lock` through Neon's transaction pooler, where it can stay on a pooled backend and hang the next migrate job; each migration now takes `pg_advisory_xact_lock` in its own transaction. Tracking migrations also stops `0042_clear_blame_snapshots.sql` clearing blame snapshots on every deploy.
  - Check images (`build:`, `setup:`) were built with `--network=none` unless the check set `network: true`, which breaks `ci/Dockerfile` (`go mod download`) and `web/ci/Dockerfile` (`npm ci`); builds keep network. Services ran with `--cap-drop=ALL`, which stops `postgres:16` from starting; services keep the default capabilities.
  - FUSE reused a cached child's inode for a new file of the same name, so after a rename the kernel served the old file's content (`TestWritableMountMatchesARealDirectory`); the inode reuse is dropped.
  - gRPC's pre-auth per-IP limit used the Git HTTP rate (30/s) for every call; behind Cloudflare's shared edge addresses that throttles everyone's gs and CI traffic together. It now uses the per-subject rate.
  - `ops/release/build.sh` let pre-release tags become `latest.json` (`sort -V` ranks `v1.2.0-rc1` above `v1.2.0`); only `vX.Y.Z` tags are built and published as latest.
  - Git import refused files over 64 MiB, below GitHub's own 100 MiB limit; the cap is 100 MiB.
- Not relanded yet: writing secrets as `enc:v2` (AAD-bound). Reading `enc:v2` is live first, so a server can be rolled back safely; the writer follows after a deploy.
- Review note: I first flagged the draft-only rule as leaving a changeset stuck after a failed publish; that was wrong, a publish is only marked failed once the changeset has left `pending_publish`.

**Verification**
- Each changeset passed the slice's required checks (gofmt, vet, test, build, e2e). Several e2e runs first failed on CI load or a full disk (Postgres in recovery, the 10-minute package timeout) and passed on rerun.
- Tests CI can't run (no Docker or FUSE in its container) were run locally: `internal/checkexec` service and build tests, `internal/lazyfs/fusefs`, and the lazy-mount e2e tests. The Workers' `node --test` suites pass (doorbell 9, trigger-dispatch 6, agents 18).
- A no-push run of the relanded mirror exporter against github.com/gitslice-io/gitslice produced the same head as the previous exporter.

## 2026-11-15 — macOS Docker Desktop VirtioFS check staging and web vendor copy

**Why**
- Running `gitslice/web/build` on a macOS Docker Desktop CI daemon failed during Nitro's `copyPublicAssets` with `EACCES: permission denied, chmod '/workspace/gitslice/web/.output/public/vendor/mermaid/chunks/mermaid.esm.min/...'`.
- In `node:22-bookworm` (`Node v22.23.5`), `web/scripts/copy-vendor.mjs` called synchronous `fs.cpSync(..., { recursive: true })` from `/deps/node_modules/...` (container overlayfs) onto `/workspace/...` (Docker Desktop VirtioFS), where libuv's `uv_fs_cp` leaves copied files at mode `0200` (`--w-------`); Nitro's subsequent `fs.promises.cp` / `chmod` on those `0200` VirtioFS files fails with `EACCES`. Direct read-write host bind mounts on macOS also write container symlinks and build outputs back into a local workspace during `gs ci`.

**What changed**
- `internal/checkexec` (`workspace_stage.go`, `exec.go`): on `darwin` (or when `GITSLICE_CHECK_STAGE_WORKSPACE=1`; disabled by `0` or when a `cache` path sits under `/workspace`), container checks mount the host tree read-only at `/.gitslice-workspace-src:ro`, mount an executable `tmpfs` at `/workspace` owned by the check user, copy the tree in with POSIX `cp -RPp`, `cd` into the check's working directory, and `exec sh -c` the check command.
- `web/scripts/copy-vendor.mjs`: replaced synchronous `cpSync` with `fs/promises` `await cp`, which preserves `0644` permissions even on direct VirtioFS bind mounts.

**Verification**
- `go test -count=1 ./internal/checkexec/... ./internal/cli/...` (including live Docker Desktop container and staged-workspace integration tests).
- Verified `node scripts/copy-vendor.mjs` inside `gitslice-ci/build-*` produces `0644` files on raw VirtioFS and full `npm run build && npm test` (95 files, 700 tests) passes in staged `/workspace`.

## 2026-11-16 — staged check workspaces: fail on a partial copy, size cap, skip .gs

**Why** (review of the macOS staging change above)
- The staging loop's status was that of its last `cp`, so an earlier failed copy (unreadable file, full tmpfs) let the check run on a partial tree and possibly pass.
- The tmpfs had no size, and `gs ci` on macOS copied the live workspace's `.gs/` metadata too.

**What changed**
- `internal/checkexec/workspace_stage.go`: each failed `cp` stops with exit 125 and "the check did not run"; `.gs` at the workspace root is skipped; the tmpfs gets `size=` from `GITSLICE_CHECK_STAGE_SIZE` (default `4g`; only `<n>[kmg]` is accepted).
- SKILL documents the staging, its size cap and the switches.

**Verification**
- `go test ./internal/checkexec/`: script tests on the host `sh` (dotfiles copied, `.gs` skipped, an unreadable file stops the check) and a busybox container whose tree exceeds a 1m cap.

## 2026-11-17 — Multi-agent collaboration phase 1 (roles, controllers, changeset ownership, secret allowances)

**Why**
- `writer` previously bundled proposing changesets, approving/submitting anyone's changesets, tagging, and running CI checks with account secrets into one role, and approvals counted raw subjects rather than accountable controllers (`design/36_multi_agent_collaboration.md`).

**What changed**
- **Roles and named capabilities (Diff 1)**: Added the `contributor` role (`reader < contributor < writer < admin < owner`) and named `authz.Action` capabilities (`read`, `propose`, `submit`, `review`, `tag`, `use_secrets`, `manage_members`, `act_on_any_changeset`) across `internal/authz`, Postgres/memory stores, service endpoints, and CLI (`gs slice share`, `gs account`, `gs doctor`). Contributors can create/update changesets they own and run secretless CI checks on the slice's daemon, without submit, review, tag, or secret access.
- **Subject controllers and `required_human_approvals` (Diff 2, migration `0053`)**: Added `subjects.controller_subject_id` (backfilled for `user` subjects and claimed `agent_registrations`) and `required_human_approvals` on slices and submit requirements. Approvals now count distinct non-empty controllers excluding the controller(s) of the changeset author and non-mechanical (`kind != submit_merge`) patchset authors (unclaimed agents never count), and `required_human_approvals` gates submit on distinct eligible `kind = 'user'` approvers (`gs slice create/update --required-human-approvals`).
- **Changeset ownership, collaborators, and handoff (Diff 3, migration `0054`)**: Added `original_author_subject_id` and `changeset_collaborators`, enforcing centralized changeset/stack ownership across patchset updates, edits, submits, abandons, and stack mutations (author, author's controller acting with the higher of their and the agent's slice role, explicit collaborators, and slice/account admins), plus `AddChangesetCollaborator`, `RemoveChangesetCollaborator`, and `HandoffChangeset` RPCs and `gs cs collaborators` / `gs cs handoff` CLI commands.
- **Patchset secret allowances (Diff 4, migration `0055`)**: Added `patchset_secret_allowances`, `CheckService.AllowPatchsetSecrets`, and `gs check allow [changeset] [--patchset id]`, allowing `writer`+ reviewers (or account `owner`/`admin` when `.gitslice/` paths are touched) to grant folder/account secrets for one specific patchset and re-queue its CI checks with secrets enabled without carrying over to subsequent patchsets.

**Verification**
- `gofmt -l`, `go vet ./...`, `go build ./cmd/...`, and Go unit suites (`./internal/authz/...`, `./internal/storage/...`, `./service/...`, `./internal/cli/...`, `./server/...`).
- Live PostgreSQL suites (`./internal/postgres`, `./tests/rpc`, `./tests/cli`) and `web` `npm run build && npm test`.

## 2026-11-17 — Multi-agent collaboration phases 2–4 (scoped keys, delegated agents, groups, path owners, advisory intents, audit attribution)

**Why**
- Complete `design/36_multi_agent_collaboration.md` so credentials can be attenuated per slice/role/run, account groups and `.gitslice/owners.yaml` path owners govern reviews, agents can advertise advisory path reservations before editing, and every audited mutation records who acted, on whose behalf, and with which key, daemon, and conversation.

**What changed**
- **Scoped and child API keys (Diff 5, migration `0056`)**: Added `slice_ids`, `max_role`, `parent_key_id`, `purpose`, `daemon_id`, and `conversation_id` on `api_keys` plus `authctx.Principal` grant enforcement across gRPC, Connect HTTP, and Git Smart HTTP (`AuthorizeAccount` blocked on slice-scoped keys, slice scope & role ceiling enforced on reads/writes/delegation, recursive ancestor expiry/revocation cascade, `gs auth keys create --slice --role --expires --purpose`).
- **Delegated agents and per-run child keys (Diff 6, migration `0057`)**: Added `AuthService.CreateDelegatedAgent` (`gs agent create <name> [--slice ...] [--role ...]`), conversation `role` (`reader|contributor|writer`), daemon `--slice` scoping, and fail-closed per-conversation child API key minting/renewal/revocation in isolated `run-homes/<conv.id>` (including lazy FUSE mounts and isolated temp `HOME` for host checks).
- **Account groups and slice `approvers` (Diff 7, migration `0058`)**: Added `account_groups`, `account_group_members`, `slice_group_members`, and `approvers_group` (`@account/name`), `AuthService` group CRUD (`gs group create|list|show|delete|add|rm`), group sharing on slices (`gs slice share/unshare/members`), and live group-filtered `approvers` submit gating prior to controller deduplication and human-approval counting.
- **Path owners `.gitslice/owners.yaml` (Diff 8)**: Added `internal/owners` and `service/owners_submit.go` reading `.gitslice/owners.yaml` strictly from the target ref's landed commit tree (nearest-file precedence stopping at `/<account>/.gitslice/owners.yaml`), implicit `.gitslice/**` account-admin approval gate, claimed-agent + controller-dedup + self-ownership evaluation, early `UpdateChangeset` validation, and `CopyPath`/`MovePath` + Git HTTP push enforcement.
- **Advisory path intents (Diff 9, migration `0059`)**: Added `path_intents`, `internal/intents`, `ChangesetService` `CreatePathIntent`/`ListPathIntents`/`DeletePathIntent` RPCs, auto-linking on `CreateChangeset`/`UpdateChangeset` and transactional auto-clear on land (`PublishPending`) and `Abandon`, `gs intent` CLI (`declare`/`list`/`clear`), and non-blocking overlap warnings in `gs status`, `gs sync`, and `gs create`.
- **Audit attribution and display (Diff 10, migration `0060`)**: Added `ActorAttribution` (`acting_subject_id`, `controller_subject_id`, `key_id`, `daemon_id`, `conversation_id` + resolved usernames and daemon display names) across `changesets` (creation and submit), `patchsets`, `approvals`, `slice_tags`, and `patchset_secret_allowances` (preserving human `acting_subject_id` under controller delegation and enforcing key-bound conversation IDs), surfaced in `gs show` and Web `ChangesetMetaLine.tsx` (`"web-agent (for nic) via my-ci, conversation …"`). Marked `design/36_multi_agent_collaboration.md` implemented.

**Verification**
- `gofmt -l`, `go vet ./...`, `go build ./cmd/...`, `go test -count=1 ./internal/cli -run TestSchema`, and full `env -u GITSLICE_TEST_DATABASE_URL go test -count=1 ./...`.
- Live PostgreSQL suites (`./internal/postgres`, `./tests/rpc`, `./tests/cli`) and Docker `web/` `npm run build && npm test`.

## 2026-11-17 — design/36 review fixes

**Why** (review of the design/36 changesets 11750ccaae … 5750556365)
- `ImportGitRepository` submitted each imported commit straight to the store, skipping `submitExtras`: a writer could import a `.gitslice` change (or a change to owned paths) without an owner or admin of the account, or the path owners.
- Path intents had no count limit; every list and every changeset update scans them all.
- Agents a daemon runs can still read the daemon's saved login by its path (same OS user); the per-run `HOME` only stops default use.
- The refusal when acting on someone else's changeset didn't say how to get access.
- `gs diff <commit>` failed when the commit's parent belonged to another account's private slice (history is shared, and the server hides that commit).

**What changed**
- `service/git_import.go`: `requireImportSubmitApprovals` runs the `.gitslice` and path-owner rules before each imported commit is submitted; when they aren't met the import stops and the draft stays open.
- `service/path_intents.go`: at most 20 active intents per subject per slice and 200 per slice (`ResourceExhausted`).
- `gs agent doctor` "agent isolation" check; design/36 and SKILL say what the per-run key and `HOME` do and don't isolate.
- Ownership refusals name who may act and how to be added (`gs cs collaborators add`, `gs cs handoff`).
- `internal/cli/diff.go`: a hidden parent becomes a commit with just its id.

**Verification**
- `service`: TestImportNeedsGitsliceApprovalLikeSubmit (fails without the fix), TestPathIntentsAreCappedPerSubject; `internal/cli`: TestParentCommitForDiffToleratesAHiddenParent; `gs diff` of 11750ccaae's commit against production now prints its diff.

## 2026-11-17 — releases off GitHub; Homebrew dropped

**Why**: the user asked to remove the CLI release's dependence on GitHub and the deprecated release webhook, using the trigger framework instead.

**What changed**
- The `release` trigger (`.gitslice/triggers.yaml`, design/34) already sends `tag.created` to the Cloud Build trigger `gs-release-webhook` (it built v0.4.28); the slice webhook `wh_39d571ccb83db7b2647ecbea5e82df80` that did the same (design/24, inactive) was deleted.
- The seven releases that existed only on GitHub (v0.1.0, v0.1.1, v0.2.0, v0.3.0, v0.4.0, v0.4.1, agents-demo-2026-10-02) were copied into R2 `releases/<tag>/` by a one-off Cloud Build job that checked each `checksums.txt`; `latest.json` was not touched.
- `web/src/lib/releases.ts` serves releases only from R2: a missing release or file is 404, a missing or failing bucket 503; nothing redirects to GitHub. Videos get `video/mp4`.
- `.github/workflows/release.yml` removed, and `mirror-export.yml` no longer dispatches it.
- Homebrew is no longer supported (the tap `gitslice-io/homebrew-tap` stopped at v0.4.27; its update workflow was disabled and the repo archived): docs, README and the blog drop `brew install`; a gs in a Homebrew Cellar still refuses `gs upgrade` and says to `brew uninstall gitslice` and use install.sh. The CLI reference's install check compares `install.sh` with a clone from gitslice.io instead of raw.githubusercontent.com.

**Verification**
- Every GitHub release tag answers 200 from gitslice.io (`checksums.txt`, or the video for the demo release); `internal/cli` upgrade tests; web tests run in CI.

## 2026-11-17 — webhooks removed (replaced by triggers)

**Why**: triggers' `http` action (design/34) does everything slice webhooks did, and the release webhook was the last one. Production had 0 webhooks and 0 deliveries in 30 days (read-only count).

**What changed**
- Removed: `WebhookService` (`webhook.proto` and its generated Go/Connect/gateway/web files), `service/webhook.go`, `gs webhook`, the slice settings Webhooks panel, the `/doc/webhooks` page, webhook stores (Postgres and memory) and delivery in the dispatcher.
- Migration 0061 drops `webhook_deliveries` and `webhooks`. `webhook_events` stays: it is the event log triggers and Git mirrors read.
- The event pipeline moved to `internal/events` (`storage.Event`, `EventStore`, `AppendEvent`/`ClaimEvents`/`CompleteEvent`/`PruneEvents`); the outbound guard and signing moved to `internal/outbound` (`X-Gitslice-Signature-256` unchanged). `GITSLICE_OUTBOUND_ALLOW_PRIVATE_TARGETS` replaces `GITSLICE_WEBHOOK_ALLOW_PRIVATE_TARGETS`, which still works.
- Flush keeps the old rule: it drains inline (up to 2 s) only when a trigger is likely, and otherwise only nudges the background loop.
- design/24 marked removed; design/03, 04, 34, 35, AGENTS and SKILL updated.
- Most of the edit was made by codex (gpt-5.6-terra), which hit its usage limit before finishing; the rest, the review fixes and tests are by the orchestrating agent.

**Verification**
- `go build`, `go vet`, `go test ./...`; DB-backed `internal/postgres` and `tests/rpc` trigger, mirror, publish and migration tests on Postgres 16; web `tsc` and `vitest` (95 files, 694 tests).
- New tests: `internal/events` (fan-out to triggers and mirrors, nudge-only flush, idle wait) and `internal/outbound` (URL guard, private addresses, signing), ported from the webhook tests.

## 2026-11-18 — listing deltas, cache pruning, faster removals in mounts

**Why**: a comparison with Google's ABFS (content-addressed lazy checkouts for AOSP) pointed at three things design/30 had left open: a sync downloaded the slice's whole listing, the client cache never shrank, and build output in a mount was slow.

**What changed**
- `CheckoutRequest.since_commit_id` / `since_definition_hash`: the server answers with only the entries added or changed since that commit, then `CheckoutRemoved` paths (`CheckoutHeader.delta`). `treestore.DiffTree` skips directories whose tree id is unchanged; `RepositoryStore.DiffTreeAtTree` (Postgres through it; memory by comparing listings, `storage.DiffTreeListings`). The CLI names the newest cached listing of the slice, so `gs init`, `gs init --lazy` and `gs sync` in a mount get deltas; an older server, an unknown commit or a changed definition gets the whole listing.
- Client cache pruning: least recently used first above `GS_CACHE_MAX` (default 10G) down to 80%, objects used in the last 6 h and pinned objects (checkpoint content, conflict sides) kept; automatic at most hourly after a command and in the mount supervisor; `gs cache status`, `gs cache prune [--max] [--dry-run]`.
- `lazyfs`: finding the local entries under a path walks the subtree instead of every entry, so `rm -rf` of N files is no longer N². Build output stays in the local layer (design/30, with the measurements).

**Verification**
- `internal/treestore` random tree diffs applied to the old listing equal the new one; `service` delta Checkout (and the whole listing for a stale definition, unknown commit or none); `tests/cli` `TestCheckoutListingDelta` (a checkout after the slice moved starts from the cached listing); `internal/clientcache` prune order, pins and recent-use protection; `internal/lazyfs` tests with every subtree walk checked against a full scan, and a removal-scaling test (51 µs a removal at 20,000 entries, from 1.8 ms).
- In a real mount (kernel 5.15): `rm -rf` of 10,000 files 15.9 s → 2.6 s.

## 2026-11-18 — 30-proposal architectural & code-quality refactoring sweep (B1–B10, C1–C10, W1–W10)

**Why**
- Completed the 30-proposal refactoring program across the backend (`B1–B10` + `W10b`), CLI/LazyFS (`C1–C10`), and Web App (`W1–W10`) to eliminate transport/RPC boilerplate, enforce consistent transaction/error/authorization contracts, remove N+1 and waterfall queries, harden concurrency, and split large monoliths into focused `<600` LOC modules/packages.

**What changed**
- **Backend (`B1–B10` + `W10b`):**
  - `B6` (`sha256:935552329049`): unified `.gitslice` `TreeReader`, memoized `Resolver[T]`, `ConfigPaths`, and `CollectTouchedPaths`.
  - `B1` (`sha256:23b2a5fc57fe`): generic `connectServerStream[M]` and generated `connect_adapters_gen.go`.
  - `W10b` (`sha256:a2198a282cbb`): server-side `ListSlicesRequest.sort` eliminating `AccountPage.tsx` N+1 waterfall.
  - `B3` (`sha256:03c7d3c7be4f`): consolidated `SubmitChangeset(ctx, SubmitInput)` and role-focused store sub-interfaces.
  - `B4` (`sha256:f9fca5037554`): typed `SubmitBlockCode` domain enums and migration `0062_submit_blocked_code.sql`.
  - `B7` (`sha256:dc5237c9fb9c`): shared `EvaluateControllerApprovals`, domain validators, and `memory`/`postgres` parity.
  - `B8` (`sha256:58885b905648`): shared `dbtx` (`inTx[T]`/`querySlice[T]`/`jsonColumn[T]`) and `ANY($1)` batch readers.
  - `B9` (`sha256:d9f03cc04c35`): preloaded `EventEntities` into `Triggers.FanOut`, shared `internal/outbound.PostSignedJSON`, and `events/` + `triggers/` splits (`<450` LOC).
  - `B10` (`sha256:46fa0b672ae5`): per-page `blameWalkPage` cleanup, reference-counted `internal/keylock.Locker`, unified `buildCachedContainerImage` + `capped_buffer.go`, `internal/triggers/modules.go`, and `service/` splits (`<500` LOC).
- **CLI & LazyFS (`C1–C10`):**
  - `C1` / `C6` / `C9`: earlier structural and workspace reliability refactorings (`Runner`, error classification, command structure).
  - `C3` (`sha256:767f5d5466d4`): dynamic `gs schema` auto-derived from `r.rootCommand()`.
  - `C4` (`sha256:46a6aa204a08`): unified `Session`, `ChangesetTarget`, and `SliceResolveOptions` in `internal/cli/session.go`.
  - `C5` (`sha256:0ce5067cebf1`): shared `TransferManager` (`FetchFilesToCache` + `AttachAndUploadBlobs`) in `internal/cli/transfer_manager.go`.
  - `C7` (`sha256:46b02e62831c`): per-runner `Insecure`, `Runner.Env`/`Getenv`, isolated `mountRuntimeDir`, and in-process `workspace init` + `cs capture`.
  - `C8` (`sha256:eb6988b25aa6`): atomic `WorkspaceMetadataStore`, `workspaceSyncDriver`, immutable `BaseSnapshot.Files` clone, and `workspace_sync_{cmd,plan,apply}.go` splits.
  - `C10` (`sha256:0c63fc8e2641`): non-blocking `lazyfs.Edits()` hashing, shared `LatestPatchsetCheckRuns`, generic `callUnixControl` IPC, and `internal/cli` / `internal/lazyfs` file splits (`<400` LOC).
  - `C2a` (`sha256:f984f7a27ebf`) & `C2b`: extracted CLI-side subpackages `internal/selfupdate`, `internal/mcpserver`, `internal/mountd`, and `internal/agentd` with `userCodedError` bridge, keeping thin Cobra/CLI adapters and splitting `agent.go` + `agent_conversation.go` `<600` LOC while preserving `TestCmdGSBinaryDoesNotLinkServerStorageStack`.
- **Web App (`W1–W10a`):**
  - `W6` (`sha256:7aa3ef5f...`), `W4`, `W2`, `W1`, `W3`, `W5`, `W7`, `W8`, `W9`, `W10a`: consolidated RPC error/permission helpers (`useSlicePermissions`/`useChangesetPermissions`), validated TanStack Router search schemas, shared TanStack Query `queryOptions` modules for SSR + client hydration, descriptor-driven Protobuf-ES v2 codec/client builder (`lazyClient.ts` chunk boundary preserved), extracted `ChangesetDetailPage` & `SliceDetailPage` panels/hooks, shared `AgentEventStream` reducer and `MarkdownBody` component, unified file/dir entry & blob upload helpers, and design-token/accessibility passes.

**Verification**
- Backend + CLI `-race` and live-PG `internal/postgres`, `service`, `tests/rpc`, `tests/cli` suites, `TestCmdGSBinaryDoesNotLinkServerStorageStack`, `TestSchema`, and `web/` `npm run build && npm test` verified green across the sweep and remote CI (`build`, `e2e`, `gofmt`, `test`, `vet`).

## 2026-11-18 — the build check cross-compiles gs

**Why**: v0.4.30 failed to release. `internal/mountd` (split out of `internal/cli`) gave `ListenMountControl`, `ServeMountControl` and `PopulateReplyBaseFiles` only behind `linux || darwin`, so `gs` did not compile for Windows, and no check built anything but Linux. cs d62aa4da71 added the stubs to `serve_other.go`; v0.4.31 is the release (the v0.4.30 tag stays, unreleased).

**What changed**
- The `build` check (and GitHub's ci.yml) also builds `./cmd/gs` with `CGO_ENABLED=0` for darwin and windows (arm64; build tags here are per OS).

**Verification**
- The check's command passes at head, and fails with `undefined: mountd.ListenMountControl` when that stub is removed again.
- Test files still do not compile for Windows (FUSE, `Setpgid`, unix-only helpers); tests run on Linux and macOS only, so the check builds `gs`, not the tests.


## 2026-11-20 — deployment runbooks as manual automations

**Why**
- Deploys, rollbacks and release publishing needed `gcloud` credentials, so only the operator could run them. The user asked for every deployment operation to be an automation other agents can run without access to secrets.

**What changed**
- Cloud Build webhook trigger `gs-ops-webhook` (`ops/automation/cloudbuild.yaml`, `trigger.yaml`, `gentrigger.py`). It takes the automation run's whole payload (`$(body)`; mapping single fields fails the build when a run has no `inputs`), reads the fields in a Python step into shell-quoted env, and runs only the operation the automation id names: `deploy-server` (runs the prod deploy trigger, waits, moves traffic to the newest revision, checks `/readyz`), `rollback-server` (input `revision`, validated against `^gitslice-prod-[0-9]{5}-[a-z0-9]{3}$`), `publish-releases` (runs Cloud Scheduler job `gs-release`), and `ops-selftest`. Webhook secret `gs-ops-webhook-secret` in Secret Manager; the URL is the Gitslice secret `OPS_WEBHOOK_URL` on `/gitslice/gitslice`.
- `.gitslice/automations.yaml`: manual automations `deploy-server`, `rollback-server`, `publish-releases`, `manual.roles: [admin, writer]`, confirm prompts on the first two.
- `internal/triggers/repo_automations_test.go`: every automation posting to `OPS_WEBHOOK_URL` is manual-only, has roles, and has a case in the build.
- `skills/deployment/SKILL.md`: "Production runbooks" section.

**Verification**
- `ops-selftest` through the webhook succeeded; a rollback with `revision` `x$(id); echo pwned` failed validation and ran nothing.
- `go test ./internal/triggers/`.

**Not covered**
- Workers deploys (`trigger-dispatch`, `doorbell`, manual web redeploy) need a Cloudflare token in the build. `bash` actions (design/37) cannot run yet: the Cloudflare token cannot manage Containers, so `trigger-dispatch` has no container runtime.

## 2026-11-19 — a connected daemon no longer keeps Neon awake

**Why**
- Neon had not scaled to zero since 2026-11-16 (about 1.6 transactions a second against a dozen requests an hour). One CI daemon stayed connected about 47 of 48 hours: its open `AgentService/Connect` stream counted as an in-flight request, so the activity gate never idled, and its heartbeats wrote `agent_daemons` every 20 seconds.
- It never detached because one of its checks never ended. A check's command is killed with its process group at the timeout, but the runner then waited, without a bound, for the output pipe to close, and a process that left the group (or a background server the check started) holds it open. The daemon kept the slot, so it never counted as idle.

**What changed**
- `internal/checkexec`: checks wait at most 30 seconds (`outputWaitDelay`, `exec.Cmd.WaitDelay`) for their output after the command exits or is stopped. A passing command whose leftovers held the output still passes; the leftovers are killed and the log says so.
- `internal/activity`: `DaemonConnectPath` is exempt from the gate. The Connect handler counts each non-heartbeat daemon message (check updates, agent events) as activity instead.
- `service`: each daemon connection tracks the check runs sent to it. While the server is idle and the connection runs none, heartbeats write the daemon's status once an hour, with `standby_until` set past the next write, instead of on every heartbeat; claims are renewed as before while runs are in flight.
- `AGENTS.md` "Idle When Unused" notes that a long-lived stream is not activity.

**Verification**
- New tests: `TestRunHostLeftoverProcessDoesNotHoldTheCheck` and `TestRunHostTimeoutWithEscapedProcessFinishes` (both hang without the fix), `TestDaemonHeartbeatLeavesTheDatabaseAloneWhileIdle`, `TestDaemonConnectPathIsAgentConnect`, and the gate's exempt-path test.
- `go test` for `service`, `server`, `internal/activity`, `internal/agentd`, `internal/checkexec`, `internal/storage`; `gs` builds for darwin and windows.

## 2026-11-18 — Wave 2 architectural & code-quality refactoring sweep (R1–R10)

**Why**
- Completed the 10-proposal Wave 2 follow-on refactoring sweep across Backend & Edge (`R1–R4`), CLI & Local Runtime (`R5–R7`), and Web App (`R8–R10`) to finish subpackage/module decompositions, enforce `<600` LOC ceilings across Go and TypeScript/React files, unify session/query/output contracts, and harden RPC/Connect error handling.

**What changed**
- **Backend & Edge (`R1–R4`):**
  - `R1` (`sha256:a503c214eec7`): hardened `service.grpcError` (`nil`, `status.FromError` code/detail preservation, `context.Canceled`/`context.DeadlineExceeded`, `storage.ErrAlreadyExists`, `storage.ErrResourceExhausted`) with table-driven unit tests in `service/errors_test.go`.
  - `R2` (`sha256:23a841a9f036`): fixed `TestMigrateConcurrentRunsApplyOnce` `pg_locks` flake, rolled out `inTx`/`execInTx`/`querySlice` across 13 `internal/postgres` files, and split `internal/postgres/secrets.go` into `secrets.go` + `secrets_paths.go`.
  - `R3` (`sha256:2f60f92100c3`): decomposed `agents/src/hub.ts` (925 -> 321 LOC) into `hub.ts`, `hubBaseline.ts`, `hubNative.ts`, `hubDashboard.ts`, and `hubOverlap.ts` via a private `HubHost` adapter preserving Durable Object storage keys, RPC surface, and scale-to-zero `scheduleAlarm()`, and hardened `GitsliceError` (`agents/src/gitslice.ts`) and `ApiError` (`trigger-dispatch/src/api.ts`) Connect-JSON envelope parsing (+ 30 edge unit tests).
  - `R4` (`sha256:165afd5f5361`): split the last >600-LOC Go backend files (`internal/intents`, `internal/gitcompat/lazy`, `service/git_import`, `service/changeset`, `internal/checks/parse` & `resolve` — zero non-generated `.go` files >600 LOC repo-wide) and wired `internal/checks` into `gitslicecfg.Resolver[*checks.File]`.
- **CLI & Local Runtime (`R5–R7`):**
  - `R5` (`sha256:36122cf730b4`): moved the stateful `agentd.Daemon` supervisor loop (`daemon*.go`, `conversation.go`, and daemon unit tests) out of `internal/cli` into `internal/agentd` (`<480` LOC per file) wired via `agentd.HostCallbacks` / `agentd.Host`, and deleted the 8 pass-through alias shim files in `internal/cli/`.
  - `R6` (`sha256:333e0d17524e`): completed `r.withSession` / `r.withConfigSession` / `r.withSliceSession` migration across the remaining 15 CLI command files and split `intent.go` + `intent_resolve.go`.
  - `R7` (`sha256:91d785429207`): bound CLI `--json` output rendering to `withSchemaOutput[T]` via `writeSchemaOutput[T]` / `renderCommandOutput[T]` (+ `TestSchemaOutputAnnotatedCommandsBindMachineOutputAndJSONRendering` and `schema_defaults.go`), and split `hydrate.go` + `hydrate_fetch.go` and `changeset_create.go` + `changeset_capture.go` (`<= 410` LOC across all touched files).
- **Web App (`R8–R10`):**
  - `R8` (`sha256:52cb0864a60d`): decomposed the 8 remaining >600-LOC web page monoliths (`ConversationsPage`, `AgentSessionPage`, `CliAuthPage`, `AccountSettingsPage`, `AdminAccountsPage`, `HomePage`, `SliceSettingsPage`, `DocsPage` — zero `.ts`/`.tsx` files >600 LOC across `web/src/`).
  - `R9` (`sha256:fcb4a981fe77`): completed TanStack Query migration (`useQuery`/`useQueries`/`useMutation`, `queryKeys.admin.*`, `accountQueries`, `claimQueries`, `conversationQueries`) across the remaining manual `useEffect` fetch pages while preserving realtime `EventSource`/WebSocket overlays.
  - `R10` (`sha256:7ed8d8550666`): consolidated `web/src/styles/app.css` into focused `@import` domain partials under `web/src/styles/` (`tokens`, `shell`, `ui`, `markdown`, `landing`, `code-diff`, `slices`, `changesets`, `conversations`, `accounts-admin`, `docs-settings`, `responsive`), each `<420` LOC with zero CSS cascade drift.

**Verification**
- All 10 changesets verified green across local `-race` Go suites, live-PG `internal/postgres`/`service`/`tests/rpc`/`tests/cli`, `TestCmdGSBinaryDoesNotLinkServerStorageStack`, `TestSchemaOutputAnnotatedCommandsBindMachineOutputAndJSONRendering`, `agents/` & `trigger-dispatch/` `tsc --noEmit` + `node --test`, `web/` `tsc -b` + `npm run build` + `vitest`, and remote CI (`build`, `e2e`, `gofmt`, `test`, `vet`).

## 2026-11-20 — runbooks report their result through a worker

The runbook automations used to post straight to the Cloud Build webhook, so
a run succeeded when the webhook accepted it and `--follow` never showed the
deploy. They now run the worker `.gitslice/ops/runbook.js`: it posts the run
to `gs-ops-webhook` with `gs.callbackUrl()` and calls `gs.waitForCallback()`;
the build posts progress lines and, from an exit trap, its outcome, which the
worker logs and turns into `gs.finish()` or a thrown error. No server change
was needed. The dispatcher's gate never lets a secret supply a whole URL (it
could change the origin), so the webhook URL is public in the script and its
`key=...&secret=...` is the secret `OPS_WEBHOOK_QUERY`; `OPS_WEBHOOK_URL` is
unused. `gitslice/ops-selftest` checks the path without changing anything.

## 2026-11-20 — automation fixes from the runbook work

Running the deployment runbooks as automations showed gaps, fixed in
722e523d40 (server, gs, dispatcher, web) and then used by the runbooks:

- `gs.fail(message)` ends a run as `failed` without a dispatcher stack trace;
  a throw still ends it `errored`.
- `gs.setDetailsUrl(url)` links a run to an outside page
  (`trigger_runs.details_url`); the runbook build reports its Cloud Build
  link in its first callback.
- A secret placeholder as a whole fetch URL fails with a plain explanation
  (the gate never lets a secret pick the origin).
- `concurrency_group` (worker and bash): one run per group across the
  account's automations, oldest first; deploy and rollback share
  `prod-server`.
- Trying before landing: `--from-changeset` runs a definition from an open
  changeset's patchset tree (`RunSpec.definition_tree`; secrets need an
  admin), `--local` runs a worker script with node and a stand-in gs.
- http runs log `delivered`; a leftover `.gitslice/triggers.yaml` is listed as
  a problem; a submit refused for a required check that nothing has queued
  says waiting will not help.
- gs: sync after the workspace's changesets land, lazy `workspace delete`
  subtracts held edits, `secret rm`/`update` take a NAME.

The automations file change waited for the server deploy: the server parses
automations strictly, so an older server would have rejected
`concurrency_group` and with it every automation in the file.


## 2026-11-26 — Server code structure refactor

**Why**
- `server/` had accumulated non-wiring HTTP handlers, duplicated gRPC/Connect auth and rate-limit middleware, hand-rolled LRU/backoff loops, a flat 55-field `Config`, dead `subjectResolver` compatibility shims, global `activity.Default` coupling, and post-hoc field mutations across service construction.
- `service/` bundled heavy non-RPC subsystems (Git CLI/clone-cache/import mechanics, blame walk/index/warmer, doorbell client, Git mirror runner) alongside RPC handlers and accepted the full 50-method `storage.AuthStore` where only role lookups were needed.

**What changed**
- **Shared runtime primitives & idle-gate injection (`internal/lru`, `internal/bgloop`, `internal/indexworker`, `internal/events`):**
  - Added generic thread-safe bounded `internal/lru.Cache[K, V]` with per-entry TTL, `singleflight.Group` coalescing (honoring `ctx.Done()` via `DoChan`), optional `WithNow`/`WithClone`, and cacheability control.
  - Added `internal/bgloop.Runner` unifying nudged exponential-backoff polling, depth sampling, panic recovery, and `activity.Gate` idle gating; refactored `internal/indexworker` and `server/publisher.go` onto it.
  - Added injectable `Gate *activity.Gate` to `internal/indexworker` (`SetGate`) and `internal/events` (`events.Options.Gate`).
- **Domain HTTP handlers moved out of `server/` (`internal/avatar`, `internal/socialcard`, `internal/mcpserver`):**
  - Moved `/avatars/` (`avatar.NewHandler`), `/og/` (`socialcard.NewHandler`, backed by `internal/lru`), and `/mcp` (`mcpserver.NewHostedHTTPHandler` using narrow proto interfaces so `cmd/gs` never links the server storage stack) out of `server/` and deleted `server/{avatar_image,social_image,mcp_http}.go`.
  - Fixed `/mcp` resource URL generation to receive `cfg.webBaseURL()` instead of a hardcoded empty string.
- **Service decomposition & narrowed interfaces (`service/`, `internal/doorbell`, `internal/gitmirror`, `internal/gitimport`, `internal/blame`):**
  - Extracted `internal/doorbell` (`Client`), `internal/gitmirror` (`Runner` + `service.GitMirrorPusher`), `internal/gitimport` (`cli.go`, `clone_cache.go`, `snapshots.go`, `resilience.go`), and `internal/blame` (`engine.go`, `index.go`, `walk.go`, `warmer.go`).
  - Added `service.Options`, `service.NewWithOptions`, `(*Handlers).Workers(WorkerOptions)`, and standalone worker constructors accepting `*activity.Gate`.
  - Narrowed `service/authorization.go` and service struct auth dependencies to `storage.RoleLookupStore` and `subjectUsernameStore`.
- **Server wiring & `App` lifecycle (`server/`, `cmd/gitslice-server`, test harnesses):**
  - Grouped `server.Config` into `Network`, `Storage`, `Auth`, `Workers`, `RateLimit`, and `Integrations` with `ApplyDefaults()`, `gitCacheRoot()`, and `splitList` for `CIRunnerDaemons`.
  - Unified gRPC and Connect auth/rate-limit policy in transport-agnostic `server/rpc_guard.go` and shared `clientIP` resolution in `server/ratelimit.go`; removed unused `subjectResolver` / `NewGRPCServer` / `NewConnectHandler` / `cachedSubjectResolver` shims.
  - Extracted `openInfra` (shared by `Run` and `Migrate`), `workerGroup`, `server/grpc.go`, and `App` (`buildApp` -> `StartWorkers` -> `Serve` -> `Shutdown` -> `Close`) with a per-`App` idle `*activity.Gate` (zero `activity.Default` references in `server/`), wiring `gitMirrors.SetPusher` before workers start and draining `workerGroup.Wait()` before `db.Close()`.
  - Adopted `internal/lru` in `server/subject_cache.go`, `internal/bgloop` in `server/publisher.go`, and `service.NewWithOptions` + `handlers.Workers` in `server/server.go`.

**Verification**
```bash
gofmt -l .
go vet ./...
go generate ./server/...   # zero diff on server/connect_adapters_gen.go
go build ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o /dev/null ./cmd/gs
go test -c -o /dev/null ./tests/cli
go test -c -o /dev/null ./tests/rpc
go test -c -o /dev/null -tags load ./tests/load
go test -v -count=1 ./internal/cli -run TestCmdGSBinaryDoesNotLinkServerStorageStack
go test -count=1 ./...
go test -race -count=1 ./...
go test -race -count=1 ./server/... ./service/... ./internal/lru/... ./internal/bgloop/... ./internal/indexworker/... ./internal/events/... ./internal/avatar/... ./internal/socialcard/... ./internal/mcpserver/... ./internal/doorbell/... ./internal/gitmirror/... ./internal/gitimport/... ./internal/blame/... ./cmd/...
```
All checks passed with zero formatting diffs, zero `go vet` diagnostics, zero `go generate` drift, zero race failures, and all touched/added non-generated `.go` files under 600 LOC (max non-test: `server/server.go` at 546 LOC; max test: `server/ratelimit_test.go` at 586 LOC). Live-PG e2e tests in `tests/cli` and `tests/rpc` compiled cleanly and skipped automatically without `GITSLICE_TEST_DATABASE_URL`.

## 2026-11-27 — Governance Wave G1: prune dead grpc-gateway/methods, canonicalize internal/objectstore, enforce Go layer boundaries

**Why**
- `proto/core/v1/*.pb.gw.go` carried 12,579 LOC of unused grpc-gateway stubs and `github.com/grpc-ecosystem/grpc-gateway/v2` in `go.mod` despite ConnectRPC being the sole HTTP transport.
- 47 Go files across `service/`, `internal/`, and tests imported the prototype `internal/objectstore/filesystem` driver solely to call `BlobKey`, and 5 packages re-declared identical `ObjectStore` interfaces.
- Several dead zero-caller methods (`SliceStore.ValidateDefinition`, `RepositoryStore.ListCommits`, `RepositoryStore.ListCommitsByPathPrefixes`, `AgentService.RunCheckDispatchSweep`, `RepositoryService.RunBlameWarmer`), dead `ops/nginx.conf`, and empty directories (`internal/rpcjson/`, `internal/webhooks/`) remained without automated layer guardrails.

**What changed**
- Added canonical `internal/objectstore` (`Store` interface and `BlobKey`), migrated all 47 `BlobKey` call sites and 5 `ObjectStore` declarations (`service`, `internal/gitcompat`, `internal/objectstore/{cache,latency,packed}`), and deleted `filesystem.BlobKey`.
- Deleted all 11 `proto/core/v1/*.pb.gw.go` files, removed `--grpc-gateway_out` from `Makefile` and `AGENTS.md`, and pruned `grpc-gateway/v2` via `go mod tidy`.
- Deleted zero-caller methods (`ValidateDefinition`, `ListCommits`, `ListCommitsByPathPrefixes`, `RunCheckDispatchSweep`, `RunBlameWarmer`), `ops/nginx.conf`, and empty `internal/rpcjson/` & `internal/webhooks/`.
- Added `server/architecture_test.go` enforcing zero `*.pb.gw.go` / `grpc-gateway`, Go package layer DAG (`internal/*`, `service/`, `internal/storage`, `server/`), no concrete `objectstore/*` driver leaks outside composition roots, no `activity.Default` or `database/sql` in `server/`, and `internal/postgres` restricted to `server/server.go`.

**Verification**
- `gofmt -l .`, `go vet ./...`, `go test -race -count=1 ./server/... ./internal/objectstore/... ./service/...`, `TestCmdGSBinaryDoesNotLinkServerStorageStack`, `go test -c` on `tests/{cli,rpc,load}`, `go build ./cmd/...`, and full remote CI (`gitslice/{gofmt,vet,test,build,e2e,web/build}`).

## 2026-11-27 — Governance Wave G2: storage SSOT validation, cursor codecs, and postgres/memory parity

**Why**
- Slice ref/slug normalization and slice definition validation were copy-pasted across `internal/postgres/slice_validate.go`, `internal/storage/memory/slice_names.go`, and `service/slice_validation.go` with real behavioral drift (memory did not reject commas in `includedPaths`).
- Definition hashing, token hashing, `time|id` cursors, slice keyset cursors, and commit page cursors were duplicated across `postgres`, `memory`, and `service/feedback.go`, while `memory`'s `ListCommitPage*` ignored `refName`/`pageToken` and never emitted `NextPageToken`, and `memory`'s `ListSorted` ignored v1 keyset cursors and the 1,000-row cap.
- `SliceStore` still carried redundant `List`, `ListPublic`, and `ListVisible` methods superseded by `ListSorted`.

**What changed**
- Added canonical `internal/storage/slice_validate.go` (+ `slice_validate_test.go`) holding `NormalizeSlug`, `NormalizeSliceRef`, `ValidateSliceDefinition`, `TokenHash`, `DefinitionHash`, `EncodeTimeIDCursor`/`DecodeTimeIDCursor`, `EncodeSliceCursor`/`DecodeSliceCursor`, and `CommitPageCursor` / `EncodeCommitPageToken` / `DecodeCommitPageToken` / `CommitPageTokenForCommit` / `NormalizeCommitListLimit`.
- Deleted `internal/postgres/slice_validate.go` and migrated `internal/postgres`, `internal/storage/memory`, `service/slice_validation.go`, and `service/feedback.go` to the canonical `internal/storage` helpers.
- Fixed `internal/storage/memory` parity in `slice_store.go` (`ListSorted` v1 keyset cursors + 1000 cap) and `repository_store.go` (`ListCommitPage*` honoring `refName`, validating/filtering `pageToken`, emitting `NextPageToken`), and added `internal/storage/memory/parity_contract_test.go`.
- Removed redundant `SliceStore.{List,ListPublic,ListVisible}` and migrated `service/account_groups.go` and Postgres slice tests to `ListSorted`.

**Verification**
- `gofmt -l .`, `go vet ./...`, `go test -race -count=1 ./internal/storage/... ./internal/postgres/... ./service/... ./server/...`, `go build ./cmd/...`, and full remote CI (`gitslice/{gofmt,vet,test,build,e2e,web/build}`).

## 2026-11-27 — Governance Wave G3: break lateCheckStore cycle, unify gitcompat internal HTTP, retire service shims

**Why**
- `server/server.go` still carried a `lateCheckStore` proxy struct solely to break the 3-way construction cycle between `events.Dispatcher`, `events.WrapChecks`, and `automations.Engine`.
- `internal/gitcompat/compact_http.go` and `mirror_http.go` duplicated ~85% identical HMAC signing, timestamp skew verification, and `httptrace` self-request plumbing.
- Transitional compatibility shims remained in `service/` (`NewWithOptions`, `GitMirrors`, `Doorbell`/`NewDoorbell`, `RunGitBlobBackfill`, exported `SetDoorbell`/`SetCIRunners`/`SetAutomationEngine`), `service/doorbell.go` used uninterruptible `time.Sleep`, `FeedbackService`/`CheckService` injected the full 52-method `AuthStore`, and `formatOptionalTime` duplicated `formatTime`.

**What changed**
- Added `(*events.Dispatcher).SetConsumers` so `server/server.go` builds the dispatcher and wrapped stores first, constructs `automations.Engine` and `gitmirror.Runner` with real wrapped stores, attaches consumers before `StartWorkers`, and deletes `lateCheckStore`.
- Replaced `internal/gitcompat/{compact_http,mirror_http}.go` with a single `internal/gitcompat/internal_http.go`.
- Unified `service.New(stores, objectStore, analyticsClient, opts ...Options)` (removing `NewWithOptions`), deleted `service.GitMirrors`, `service.Doorbell`, `service.NewDoorbell`, `(*BlobService).RunGitBlobBackfill`, and `formatOptionalTime`, unexported `setDoorbell`/`setCIRunners`/`setAutomationEngine`, narrowed `FeedbackService.Auth` and `CheckService.Auth` to `storage.RoleLookupStore`, made `ringDaemon` backoff context-aware with a 30s timeout, and fixed `internal/automations/parse.go` package doc comment.

**Verification**
- `gofmt -l .`, `go vet ./...`, `go test -race -timeout 60s -count=1 ./internal/events/... ./internal/gitcompat/... ./internal/automations/... ./service/... ./server/...`, `go build ./cmd/...`, and full remote CI (`gitslice/{gofmt,vet,test,build,e2e,web/build}`).

## 2026-11-27 — Governance Wave G4: Go CLI/runtime P0 bug fixes, SSOT deduplication, and expanded boundary tests

**Why**
- Value-receiver `Runner` silently dropped `--insecure` on `dialServerLazy`, `agentHost`, and `mountEnv`.
- `internal/agentd/daemon.go` passed `~/.cache/gitslice/objects` to `clientcache.New` (which appends `objects/` again), creating nested `objects/objects`.
- `gs fs` mutations (`fs_mutate.go`) called raw `writeJSON`, bypassing `--jq`/`--template`/`--fields`.
- `cmd/gs-exec/main.go` (618 LOC) allowed concurrent `logStreamer.flush()` calls from reader goroutines and `loop()`, risking out-of-order `/logs` POSTs.
- Multiple helpers were duplicated across `clibase/util.go`, `internal/cli/`, `internal/mcpserver/`, `internal/checkexec/`, `internal/mountd/`, and `cmd/gitslice-admin/main.go`, and `gs slice secret` lacked `requireSubcommand` / `markSchemaGroup`.

**What changed**
- Fixed `--insecure` propagation via `insecureFromContext(ctx)` / `opts.Insecure` in `internal/cli/{connection,agent,mount}.go`.
- Added canonical `clientcache.DefaultRoot(home, getenv)` (+ `default_root_test.go`) and migrated `internal/agentd/daemon.go` and `internal/cli/runner_env.go` onto it.
- Switched `internal/cli/fs_mutate.go` to `m.runner.writeJSONOutput(opts, output)`.
- Serialized `cmd/gs-exec` log flushing on `loop()` via buffered `flushCh` and split `cmd/gs-exec/logs.go` out of `main.go` (both <350 LOC).
- Deduplicated `parseSliceRef`/`normalizeCLISlug`/`triggerFolder` onto `clibase`, `requireContainerChecks` onto `checkexec`, `retryUnavailable` onto `mountd`, `LatestPatchsetCheckRuns` onto `mcpserver` (deleting `internal/cli/check_runs.go`), and `cmd/gitslice-admin` store bootstrap into `openAdminStores`; added `requireSubcommand` + `markSchemaGroup` on `gs slice secret`; removed confirmed dead functions (`isLoopbackDialAddr`, `uploadLocalBlob`, `uploadCachedBlobs`, `printPathList`, `printPathStat`, `fileModeFromSnapshot`, `isSafeRelativeSymlink`, `ServiceDefinition`, `copyContextFile`).
- Expanded `internal/cli/boundary_test.go` (`TestCmdGSBinaryDoesNotLinkServerStorageStack`, `TestExtractedCLILibrariesHaveNoCLIDependencies` across all 9 libraries, plus new `TestCmdGSExecUsesStdlibOnly`, `TestNoDirectWriteJSONInCLICommands`, and `TestCobraGroupCommandsRequireSubcommand`).

**Verification**
- `gofmt -l .`, `go vet ./...`, `go test -race -timeout 60s -count=1 ./internal/cli/... ./internal/clientcache/... ./internal/agentd/... ./internal/mountd/... ./internal/checkexec/... ./internal/mcpserver/... ./cmd/...`, `go build ./cmd/...`, `CGO_ENABLED=0` cross-builds of `./cmd/gs` (`darwin/arm64`, `windows/arm64`), and full remote CI (`gitslice/{gofmt,vet,test,build,e2e,web/build}`).

## 2026-11-27 — Architecture Governance Wave G5 (Web Frontend P0 Bugs, Dead Code & Boundary Guards)

- **Fixed P0 frontend bugs**:
  - Replaced broken `ConnectError.from(error)` (and removed direct `@connectrpc/connect` import outside `src/api/`) in `web/src/routes/changeset-detail/status.ts` with canonical `isTransientTransportError(error)` on `RpcError` in `web/src/api/rpcError.ts`, with unit coverage in `status.test.ts`.
  - Cleared the memoized `client` promise on rejection inside `web/src/api/lazyClient.ts` so transient chunk-load failures do not permanently poison `useApi()`.
  - Fixed TanStack Query cache invalidation and sign-out isolation: exported `accountSlicesKeyPrefix` (`queries/accounts.ts`) and invalidated it alongside `slicesKeyPrefix` in `SliceCreatePage`, `SliceDefinitionSettingsPanel`, `SliceCIDaemonPanel`, and `PendingClaims`; invalidated `allConversationsKey` (and `recentConversationsKey`) in `AgentConversation` and `AgentsTab`; invalidated `sliceSecretsKeyPrefix` in `FolderPolicyDrawer`; cleared `queryClient` and `ACTIVE_ACCOUNT_KEY` on Clerk `signOut()` in `AppAuthProvider`.
  - Eliminated render-time `sessionStorage.setItem` in `CliLoginPage.tsx` (moved into `useEffect` + `useNavigate`), and migrated `StatusPage.tsx` from manual `useEffect`/`fetch` to TanStack `useQuery` via `web/src/queries/status.ts`.
- **Fixed layer inversion & pruned dead code (~1,200 LOC)**:
  - Moved `changesets-list/filters.ts` into `web/src/lib/changesetFilters.ts` so `src/queries/` never imports `src/routes/`.
  - Deleted unreachable zombie components and barrels: `ChecksPanel.tsx`/test, `TriggerRunsPanel.tsx`/test (preserving `CheckRunLogTail` unit test in `CheckRunLogTail.test.ts`), `DraftChangesetPanel.tsx`, `web/src/api/index.ts`, empty `web/signup/`, dead `RpcError` re-exports from `web/src/api/client.ts`, 23 unused exports from `stackPageUtils.tsx`, 4 unused exports from `sourceUtils.ts`, and duplicate `canModifyPath`/`isIncludedRoot` in `DirectoryHeader.tsx`.
  - Split `AutomationsDoc.tsx` (711 LOC -> <600 LOC) by extracting reference tables into `AutomationsDocData.ts`, and cleaned stale comments/paths in `tailwind.config.js`, `vite.config.ts`, and `wrangler.jsonc`.
- **Enforceable architecture**: Extended `web/src/architecture.test.ts` to ban `src/queries/ -> src/routes/` and to isolate `@connectrpc/*` and `src/api/client` (both static and dynamic imports) strictly inside `src/api/`.

## 2026-11-27 — Architecture Governance Wave G6 (Web Frontend SSOT Formatters & Shared UI Primitives)

- **Consolidated formatters & domain helpers**:
  - Removed duplicate `errorMessage`/`errorMessageFromUnknown` implementations (`diffViewShared.ts`, `draftChangesetHelpers.ts`, `changeset-detail/status.ts`) in favor of canonical `getErrorMessage` (`web/src/lib/errors.ts`).
  - Centralized `shortPatchsetId` and `changesetLabel` in `web/src/lib/objectId.ts`, migrating `changeset-detail/status.ts`, `ChangesetsTable.tsx`, `patchsetUtils.ts`, `BlameView.tsx` (`shortCommitKey`), and `tagUtils.ts` (`shortCommitHash`).
  - Added canonical `formatSliceRef` and `parseSliceRef` in `web/src/lib/sliceRoutes.ts` (delegating `stackPageUtils.parseSliceSearch` and `changesetSliceSearch`) and `formatUTCDateLong` in `web/src/lib/time.ts` (deduplicating `AgentAccountMenu.formatShortExpiry` and `BlogParts.formatPostDate`).
  - Deduplicated `sortConversationsNewestFirst`, `ConversationStatusDot`, and `MessageMarkdown` (extracted `web/src/components/MessageMarkdown.tsx` shared by `ConversationParts.tsx` and `changeset-detail/conversation.tsx`; pruned duplicates in `AgentsSidebar.tsx`).
- **Consolidated UI primitives & CSS**:
  - Extracted shared `web/src/components/ui/PortalMenu.tsx` (viewport-clamped portal dropdown with Escape/outside-click/reflow dismissal) and migrated `ActionMenu.tsx` and `MoreActionsMenu.tsx` onto it.
  - Added `web/src/components/ui/Alert.tsx` (`role="alert"` on error, `role="status"` on success) and `web/src/components/ui/Textarea.tsx`, migrating `SliceNotice` onto `Alert` with unit coverage in `PortalMenu.test.tsx`.
  - Deduplicated `.doc-copy-tip` and `.landing-copy-tip` CSS rules in `web/src/index.css`.

## 2026-11-27 — Architecture Governance Wave G7 (Edge Workers & Ops CI, Reliability, Scale-to-Zero & Hygiene)

- **CI, TypeScript & Ops tooling**:
  - Added `go vet ./...` and a Cloudflare Workers matrix job (`agents`, `trigger-dispatch`, `doorbell`: `npm ci && npm run check && npm test`) to `.github/workflows/ci.yml`.
  - Enabled `"noUnusedLocals": true` and `"test/**/*.ts"` inclusion in `agents/tsconfig.json`, `trigger-dispatch/tsconfig.json`, and `doorbell/tsconfig.json`.
  - Fixed `Makefile` (`run-web` now launches Vite dev server, `GO_FILES` includes `ops/`, added `vet` and `workers-test` targets, removed hardcoded `nic` Postgres username), synced `env.prod.template` with `web/build.production.vars` (pruning dead R2/Clerk keys and adding PostHog vars), and updated stale `Dockerfile` comments.
- **Worker reliability & scale-to-zero**:
  - Added bounded exponential backoff retry for transient `502`/`503`/network failures in `trigger-dispatch/src/api.ts` (+ unit tests in `trigger-dispatch/test/api.test.ts`).
  - Eliminated shadow `appendLogLine` divergence in `trigger-dispatch/src/entry.ts` and updated stale `internal/triggers`/`design/34_triggers.md` references across `trigger-dispatch/src/`.
  - Hardened `agents/src/` scale-to-zero and WebSocket behavior: added `setWebSocketAutoResponse("ping", "pong")` in `Hub` constructor (`hub.ts`), added exponential backoff + jitter + `document.hidden` pause in `dashboard.ts`, invoked `host.scheduleAlarm()` in `markSessionLanded` (`hubOverlap.ts` + test), and eliminated duplicate `watchNative()` RPC on `/stream` (`index.ts`).
  - Centralized Hub DO storage keys in `agents/src/hubKeys.ts`, deleted dead `baselineRepoName` (`artifacts.ts`) and unused `findChange` import (`index.ts`), deduplicated `mapLimit` and `shortPath` (`land.ts`, `review.ts` -> `hubOverlap.ts`), removed shallow re-exports in `hub.ts`/`land.ts`, and standardized `.ts` relative imports across `agents/src/`.

## 2026-11-27 — Architecture Governance Wave G8 (Web Strict 4-Tier Layering & Domain Deduplication)

- **Eliminated `src/queries/ -> src/components/` layer inversion**: Moved `listDirectoryAll` from `components/source/sourceUtils.ts` into `queries/slices.ts` and `isPathNotFoundError` into `api/rpcError.ts`.
- **Eliminated all cross-feature route coupling & loader UI dependencies**:
  - Moved pure domain logic out of route folders into `web/src/lib/`: `repoPaths.ts`, `checkStatus.ts`, `patchsets.ts`, `readme.ts`, `sourceTree.ts` (removing duplicate `entryDisplayName`), `changesetStatus.ts`, `siteLinks.ts`, and `docSections.ts`.
  - Promoted shared `StatusBadge.tsx` and `ChangesetMetaLine.tsx` from `routes/changeset-detail/` into `web/src/components/changesets/`.
  - Deduplicated `isTraceEvent` in `routes/changeset-detail/conversation.tsx` (delegating to `components/slices/conversationEvents.ts`) and `sliceDisplayName` in `SlicePageParts.tsx` (delegating to `lib/sliceRoutes.ts`).
- **Machine-enforced 4-tier web architecture**: Strengthened `web/src/architecture.test.ts` to ban `src/queries/ -> src/components/`, ban `src/routes/loaders/ -> src/components/` & route feature subdirectories, and prevent ANY cross-imports between sibling route feature directories (`changeset-detail`, `changesets-list`, `slice-detail`, `doc`, `blog`, `landing`, `site`).

## 2026-11-27 — Architecture Governance Wave G9 (Go Backend Layer Extraction & Check-Run Status SSOT)

- **Extracted reusable Go infrastructure packages out of `service/`**:
  - Created generic stdlib-only `internal/pubsub` (`Hub[T]`) replacing the duplicated topic fan-out boilerplate across `service/check_log_hub.go` and `service/agent_hub.go`.
  - Created `internal/agenthub` (`Hub`, `DaemonConn`) composing `*pubsub.Hub[*corev1.ConversationEvent]` and migrated `service/` handlers and tests; deleted `service/check_log_hub.go` and `service/agent_hub.go`.
  - Moved git import source URL/SSRF validation from `service/import_source.go` (+ `import_source_test.go`) into `internal/gitimport/source.go` (+ `source_test.go`), deduplicating `defaultAllowedHosts` and deleting `service/import_source*.go`.
- **Single Source of Truth for CheckRun lifecycle statuses**:
  - Added canonical `NormalizeCheckRunStatus`, `IsTerminalCheckRunStatus`, and `TerminalCheckResultStatus` to `internal/model/model.go` (+ `model_test.go`).
  - Migrated `internal/postgres/check_store.go`, `internal/storage/memory/check_store.go`, `service/check.go`, `service/check_recovery.go`, and `internal/cli/check_cmd.go` to `model.*`, deleting 5 duplicated local helper implementations (including `service/check_plan.go:isFinalCheckStatus`).
- **Enforceable layer boundaries**: Extended `server/architecture_test.go` to keep `internal/pubsub` stdlib-only and prevent `internal/agenthub` / `internal/model` from depending on `internal/storage`, `internal/postgres`, `service`, or `server`.

## 2026-11-27 — Architecture Governance Wave G10 (CLI `import_local.go` Decomposition & Bridge Shim Pruning)

- **Decomposed `internal/cli/import_local.go` (1,269 LOC -> 3 cohesive `<500` LOC modules)**:
  - `internal/cli/import_local.go` (453 LOC): import orchestration, repo preparation, summary output, and RPC retries.
  - `internal/cli/import_local_upload.go` (308 LOC): `git cat-file --batch` blob streaming and chunked parallel uploads.
  - `internal/cli/import_local_git.go` (413 LOC): git commit/tree/delta streaming, edit building, and deduplicated `parseLocalImportCommitMeta`.
- **Applied Deletion Test to `workspace_bridge.go` & `clibase_bridge.go`**:
  - Pruned all 16 pure pass-through wrappers, 4 type aliases, and `statCacheClockSlack` (including dead `hasReservedGsSegment`) from `internal/cli/workspace_bridge.go`, leaving only `translateWorkspaceError` and the 6 error-translating adapters; migrated callers directly to `internal/workspace`.
  - Pruned duplicate `renderCommandOutput`, dead `defaultDiffContext`, 20 low-fanout pure pass-through wrappers, and 4 single-use type aliases from `internal/cli/clibase_bridge.go`; migrated callers directly to `internal/cli/clibase`.
- **Strengthened CLI boundary enforcement**: Updated `internal/cli/boundary_test.go` to forbid `cmd/gs` from linking server-only runtime packages (`internal/agenthub`, `internal/pubsub`, `internal/doorbell`, `internal/activity`) and extended `TestNoDirectWriteJSONInCLICommands` to catch direct `clibase.WriteJSON` calls as well as bare `writeJSON`.

## 2026-11-28 — CLI DX Improvements (Grouped Help, Flag Hints, `gs fs ls -R/-l`, `gs fs diff`, Enhanced `gs fs upload`)

- **Goal**: Address real-world CLI friction discovered while using `gs` to inspect slices and upload local projects: flat 55-command help output, unguided unknown-flag errors, missing `gs fs upload` filtering/dry-run/incremental sync, and missing single-RPC recursive inspection/diff for home slice paths.
- **Key changes**:
  - **Workflow-grouped root help (`internal/cli/cli.go`)**: Organized top-level commands into 5 Cobra groups (`Quick File Ops (Home Slice)`, `Workspaces & History`, `Changesets & Stacking`, `Accounts, Slices & Automations`, `Configuration & Diagnostics`).
  - **Actionable unknown-flag hints (`internal/cli/flag_hints.go`) & `-n` shorthand on `gs cs list` (`internal/cli/commands_changeset.go`)**: Wrapped Cobra unknown-flag errors as structured `invalid_flag` user errors with closest-flag suggestions (Levenshtein distance ≤ 2 + common Unix/Git shorthand mappings such as `-r/-R` → `--recursive`, `-n` → `--limit`).
  - **`gs fs ls -R/--recursive` & `-l/--long` (`internal/cli/fs.go`, `internal/cli/commands_fs.go`)**: Uses single-RPC recursive `ListDirectory` (with BFS fallback for older servers) and prints aligned mode/size/12-char hash columns with relative paths under `-R`.
  - **Incremental, filterable `gs fs upload` (`internal/cli/fs_upload.go`, `internal/cli/fs_mutate.go`, `internal/cli/commands_fs.go`)**: Added `--exclude` (repeatable globs including `**` and dir pruning before symlink checks), `-m/--message` custom changeset title, `--dry-run`, `--delete`, and `--force`. By default compares local SHA-256 + mode against a single recursive remote listing to skip unchanged files and exit cleanly without creating no-op changesets when already in sync.
  - **`gs fs diff <local-path> <absolute-remote-path>` (`internal/cli/fs_diff.go`, `internal/cli/commands_fs.go`)**: Fast single-RPC local-vs-remote comparison with `--exclude` and `withSchemaOutput[fsDiffOutput]` JSON contract.
- **Verification**:
  - `gofmt -w` on edited Go files
  - `go vet ./...`
  - `env -u GITSLICE_TEST_DATABASE_URL go test ./...`
  - `go build ./cmd/...` and cross-compile checks for `darwin/arm64` and `windows/arm64`


## 2026-11-26 — automation enhancements for build-and-deploy pipelines

Request:

- Update `design/34_automations.md` and implement the automation primitives
  needed to make push-driven build-and-deploy pipelines (including single-VM
  self-deploys) simple and safe without custom R2 upload scripts, SSH keys, or
  boilerplate callback workers.

Decisions:

- **`concurrency: collapse-queued`:** Added `ConcurrencyCollapseQueued` in
  `internal/automations` (standalone and with `concurrency_group:`). Queuing a
  new run cancels older `queued` runs in the group while leaving any active
  `running`/`waiting` run untouched so in-flight deploys finish cleanly.
- **Run artifacts (`/automation-artifacts` + `gs-auto artifact`):** Added
  migration `0071_automation_artifacts_and_caches.sql`, `ObjectStore`-backed
  content-addressed storage (`automation-artifacts/<sha256>`), 30-day TTL
  pruning, SHA-256 verification, cross-step pipeline sharing via `root_run_id`,
  and same-`(account, folder)` rollback downloads via `?run_id=`.
- **Persistent build caches (`action.bash.cache` + `/automation-cache`):**
  Added declarative cache specs with server-side `${{ hashFiles(...) }}`
  evaluation (`GET /automation-cache/plan`), exact + newest prefix fallback
  lookups (`GET/PUT /automation-cache`, 14-day TTL), and automatic restore/save
  in `cmd/gs-exec`.
- **Async HTTP callbacks (`http.wait_for_callback: true`):** Injects
  `callback_url` and `X-Gitslice-Callback-URL` before HMAC signing, allows
  `concurrency_group:` on waiting HTTP automations, transitions to `waiting`,
  and ingests progress `lines`, `details_url`, `outputs`, and terminal
  `outcome` via `POST /automation-callback/<run>/<sig>` (also forwarded from
  `trigger-dispatch` `/cb/<run>/<sig>`).
- **Automation agents & `runs_on` targeting (`gs agent start --automation`,
  `action.bash.runs_on`, `gs agent runner`):** Renamed checks-only CI agents to
  **automation agents** (`runtime: "automation"`, `--automation` flag on
  `gs agent start`/`doctor`/`install`, retaining `--ci` and `runtime: "ci"` as
  backward-compatible aliases). Extended `action.bash.runs_on` to accept a
  single target or list of targets by **agent/daemon ID (`agent_<hex>`)**,
  **account agent group (`@account/group`)**, or **username/label**. Non-admin
  automation agents claim jobs targeting their agent ID, verified daemon ID, or
  account group memberships without requiring org admin privileges.
- **Restart-resilient completion & run tokens:** Made `FinishRun` (and terminal
  HTTP callbacks) idempotent on matching terminal outcomes, derived a
  restart-stable fallback `TokenKey` from `GITSLICE_SECRETS_KEY` when
  `GITSLICE_TRIGGER_DISPATCH_SECRET` is unset, and added exponential backoff
  retries on transient 429/502/503/504/network errors.

Verification:

```bash
gofmt -l $(find . -name '*.go' -not -path './web/*')
go vet ./...
go build ./cmd/...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
cd trigger-dispatch && npm test
```


## 2026-11-27 — CLI ergonomics & self-hosted workflow improvements

Request:

- Implement all six CLI and workflow improvements identified while dogfooding
  `gs` during the single-VM deployment and automation E2E setup.

Decisions:

- **Create / modify / submit parity:** Added `--title`/`-m, --message` parity
  across `gs create`, `gs modify`, `gs cs create`, and `gs cs edit` (plus
  `--all`, `--description`, `--submit` on `gs cs create`), delegated
  `gs cs create` into the active stack when one exists, and allowed top-level
  `gs submit` to submit standalone `gs cs create` changesets instead of failing
  with `unsupported_workspace_state`.
- **Clear `.gitslice/` approval diagnostics:** Clarified `requireGitsliceApproval`
  in `service/owners_submit.go` when an unclaimed agent self-approves or a
  non-admin approves, and added an immediate follow-up note in `gs cs approve`.
- **Headless / self-hosted auth & slice ergonomics:** Added
  `gs account choose-username <username>`, wired `--email-verified` onto
  `gs auth mint-service-token`, and added `--mkdir` to `gs slice create`.
- **`gs automation validate` + `/automation-validate`:** Added offline local
  schema/script validation plus live server compatibility checking via
  `POST /automation-validate` without linking `internal/storage` into `cmd/gs`.
- **`gs stack` & `gs diff --against`:** Added `gs stack` (showing titles,
  checks, approvals, and URLs across the dependency tree) and
  `gs diff --against <changeset>` to inspect overlapping changed paths and
  file diffs against parallel open changesets.

Verification:

```bash
gofmt -l $(find . -name '*.go' -not -path './web/*')
go vet ./...
go build ./cmd/...
go test -count=1 ./internal/cli/... ./service ./server ./tests/cli
```


## 2026-11-26 — single-VM deployment scripts and VM deploy automations

Request:

- Prepare the checked-in VM provisioning, loopback HTTP/2 proxy, off-site
  encrypted R2 backup/restore scripts, systemd units, atomic release activator/
  rollback scripts, and `.gitslice/automations.yaml` VM deploy pipeline
  (following `design/41_single_vm_deployment.md`).

Decisions:

- Split the changes into two stacked changesets above `cs_fb0c25b22f`:
  1. `ops/vm/` scripts, systemd units, loopback nginx proxy (`127.0.0.1:8443`
     routing `application/grpc*` via `grpc_pass` and Connect/REST/MCP/Git via
     streaming HTTP `proxy_pass`), `activate.sh` (migrate -> atomic symlink ->
     restart -> `/readyz` check with automatic rollback), `rollback.sh`, and
     encrypted `pg_dump | restic` backups to Cloudflare R2 (`backup-db.sh` /
     `restore-db.sh`).
  2. `.gitslice/automations.yaml` adding `deploy-server-vm` (two-step Go
     container build with persistent cache + `@gitslice/prod-vm-runners`
     activation with SHA-256 verification and `collapse-queued`) and
     `rollback-server-vm`, kept separate so it can land after `cs_fb0c25b22f`
     is live on the server.

Verification:

```bash
for s in ops/vm/*.sh; do bash -n "$s"; done
visudo -cf ops/vm/systemd/gitslice-sudoers
go test -count=1 ./internal/automations
```


## 2026-11-29 — changeset stack UX, check reuse, and submit check diagnostics

Request:

- Implement the 7 dogfooded changeset-stack and CI-wait improvements across the
  server and `gs` CLI:
  1. Auto-advance open stack children when ancestor changesets land (`submitted`)
     and advance active stack workspaces cleanly during `gs sync` without
     requiring manual `gs detach`.
  2. Reuse passing check runs across tree-identical patchsets (`ResultTreeId`
     match on the same changeset) and cancel open check runs cleanly when
     changesets are superseded or abandoned.
  3. Support seamless multi-changeset path submit (`gs submit` and `SubmitStack`)
     without mid-stack stale-base failures after earlier entries land.
  4. Add `--up`, `--down`, and `--before <other>` on `gs move`, plus `gs reorder
     <cs1> <cs2> ...`, performing cycle-free `ReparentStackEntry` updates before
     a single `Restack`.
  5. Add `gs restack` as an alias for `gs update-dependents`, stop restacks at
     the first conflicted layer per subtree, and add `gs restack --continue` to
     upload resolved conflicts and resume restacking dependents.
  6. Enhance `gs submit` check progress with durations, pass/total tallies,
     folder-level `.gitslice/checks.yaml` fast-fail detection, `stderr` progress
     under `--json`, and inline log tail / run-ID diagnostics on already-failed
     required checks.
  7. Add `-m` shorthand and `--title` alias on `gs insert` and `gs detach`.

Decisions:

- Added migration `0072_stack_multiple_roots.sql` replacing the legacy
  `idx_changeset_stack_one_root` partial unique index with
  `idx_changeset_stack_root_sibling_order` on `(stack_id, sibling_order) where
  parent_changeset_id is null`, allowing root promotion and cycle-free root
  swaps/reorders in PostgreSQL alongside submitted root entries.
- Promoted direct open children of newly published stack entries in
  `internal/postgres/stack_advance.go` and `internal/storage/memory/stack_state.go`
  (updating `base_commit_id`, `root_entry_changeset_id`, and
  `active_entry_changeset_id`) and taught `gs sync`
  (`internal/cli/workspace_sync_stack.go`) to reconstruct pre-sync snapshots
  across landed stack ancestors and advance the active entry to the next open
  changeset.
- Added `service/check_reuse.go` to carry forward `"passed"` check runs (and
  their `check_results` rows) when a new patchset's repository `ResultTreeId`
  matches an earlier conflict-free patchset of the same changeset, skipping
  duplicate CI dispatches while never reusing non-passing checks. Fixed
  `CancelOpenCheckRunsBeforePatchset` with empty `currentPatchsetID` (used by
  `AbandonChangeset`) and cleared daemon claims on canceled runs.
- Updated `SubmitStack` (`service/changeset_stack_restack.go`) and
  `submitActivePath` (`internal/cli/changeset_submit_path.go`) to auto-promote
  and restack open descendants onto newly landed ancestor commits before
  submitting.
- Added `internal/cli/stack_reorder.go` and `internal/cli/stack_continue.go` for
  `gs move --up/--down/--before`, `gs reorder`, and `gs restack --continue`.

Verification:

```bash
gofmt -l $(find . -name '*.go' -not -path './web/*')
go vet ./...
go build ./cmd/...
GOOS=darwin GOARCH=arm64 go build -o /tmp/gs-darwin ./cmd/gs && rm -f /tmp/gs-darwin
GOOS=windows GOARCH=arm64 go build -o /tmp/gs-win.exe ./cmd/gs && rm -f /tmp/gs-win.exe
go test -count=1 ./internal/storage/memory ./service ./internal/cli/... ./server
GITSLICE_TEST_DATABASE_URL="postgres://gitslice:gitslice-e2e-pass@127.0.0.1:5432/gitslice_cli_test?sslmode=disable" go test -count=1 ./internal/postgres ./tests/cli ./tests/rpc
```


## 2026-11-29 — stacked changesets blog post and documentation refresh

Request:

- Research stacked-diff / stacked-PR tools across the ecosystem, draft a blog
  post highlighting Gitslice's stacked changeset workflow, and ensure all
  user-facing and design documentation is up to date.

Decisions:

- Added blog post `web/src/routes/blog/content/stacked-changesets.ts` (and
  registered it in `web/src/routes/blog/postIndex.ts` and
  `web/src/routes/ChangelogPage.tsx`) following `web/src/routes/blog/AGENTS.md`
  (user-facing behavior, commands, Mermaid diagram, and ecosystem comparison
  table across GitHub Stacked PRs, Graphite, Jujutsu, Sapling, GitButler,
  Gerrit, and Gitslice; zero internal infrastructure or table/package details).
- Updated web docs (`cliReferenceData.ts`, `conceptsData.ts`, `ConceptsDoc.tsx`,
  `gitUsersData.ts`, `ChecksDoc.tsx`), agent guides (`web/public/SKILL.md`,
  `internal/cli/skill_embed.md`, `web/public/llms.txt`), and design specs
  (`design/15_stacked_changesets.md`, `design/04_cli_design.md`,
  `design/07_conflict_resolution.md`, `design/17_continuous_integration.md`).

Verification:

```bash
cd web && npx vitest run src/routes/blog && npm run build
go test -count=1 ./internal/cli ./server
```


## 2026-12-01 — distraction-free reader mode (`/read/`)

Request:

- Introduce a clean reader mode under `/read/` for sharing files and directories
  (such as `PRIVACY.md` or folder READMEs) with minimal distractions and a
  compact top header linking back to the Gitslice slice view.

Decisions:

- Added `/read/$account/$slice` and `/read/$account/$slice/$` directly under
  `rootRoute` (outside `publicAppRoute`/`AppShell`) so reader pages omit the
  full navigation bar, visitor banner, file tree, and site footer while keeping
  a slim sticky header ("Open in Gitslice", "Copy link", pinned commit badge,
  and theme toggle) and a quiet footer.
- Reused the existing `RenderFile` RPC (`sliceRenderedFileQuery`) in
  `web/src/routes/loaders/readerLoader.ts` and `web/src/routes/ReaderPage.tsx`
  so Markdown files and folder READMEs arrive pre-rendered on SSR, extract
  their first `<h1>` and `<p>` into `readerHead` Open Graph / title tags, and
  fall back to `readFile` client-side rendering for oversized files or render
  errors.
- Supported directories by rendering their nested README (via
  `findNestedReadme`) or a clean folder index whose links stay in `/read/...`,
  plus non-Markdown files (images, binaries, code, tables, diagrams) and pinned
  commits (`?at=<commit>`).
- Added `/read/...` to `CACHEABLE_PATH` in `web/src/server/pageCache.ts` for
  anonymous edge caching and added `Reader` / `Copy reader link` entry points
  in `EditableFileView`, `DirectoryHeader`, and `FolderWithReadme`.

Verification:

```bash
cd web && npx vitest run src/routes/ReaderPage.test.tsx src/lib/readerRoutes.test.ts src/routes/loaders/loaders.test.ts src/server/pageCache.test.ts src/routes/slice-detail/EditableFileView.test.tsx src/routes/routerChunks.test.ts src/proseDark.test.ts src/routes/SliceDetailPage.test.tsx src/routes/SliceDetailReadme.test.tsx
cd web && npm run build
```


## 2026-12-01 — fix deploy-web node_modules cache nesting in `.gitslice/ops/cloudflare.sh`

Request:

- Diagnose and fix why `gitslice/deploy-web` failed with
  `copy-vendor: node_modules/mermaid/dist/mermaid.esm.min.mjs is missing` on a
  warm `node_modules` cache hit.

Root cause & fix:

- `ensure_node_modules` previously ran `cp -al "$src" "$dst" 2>/dev/null || cp -a "$src" "$dst"`.
  When checkout and `$CACHE_ROOT` live on different filesystems, `cp -al` creates
  `$dst` and then fails with `EXDEV`, causing the `cp -a` fallback to copy `$src`
  *inside* the already-created `$dst` (double-nesting `node_modules` in both the
  cache and the restored directory).
- Added `copy_tree` in `.gitslice/ops/cloudflare.sh` to check whether source and
  destination share a filesystem before trying `cp -al`, and always `rm -rf "$dst"`
  before falling back to `cp -a`.
- Validated cache entries against `.package-lock.json` on both hit and save so
  existing poisoned cache directories on the VM runner self-heal automatically.

Verification:

```bash
bash -n .gitslice/ops/cloudflare.sh
go test -count=1 ./internal/automations/...
```


## 2026-12-01 — consolidate to single `web/public/SKILL.md` and fetch remotely in `gs skill`

Request:

- Remove duplicate Gitslice skill files (`skills/gs-cli/` and embedded
  `internal/cli/skill_embed.md`) and have `gs skill print` / `gs skill install`
  download `SKILL.md` directly from `<web-url>/SKILL.md`.

Decisions:

- Updated `internal/cli/skill.go` and `internal/cli/onboard.go` so `gs skill print`,
  `gs skill install`, and `gs onboard --install-skill` fetch `<web-url>/SKILL.md`
  (honoring `--web-url` and `GS_WEB_URL`, defaulting to `https://gitslice.io/SKILL.md`),
  validating HTTP 200, size cap (1 MiB), and `SKILL.md` frontmatter before writing.
- Deleted `internal/cli/skill_embed.md` and `skills/gs-cli/` so `web/public/SKILL.md`
  is the single source of truth for the Gitslice agent skill.
- Updated `internal/cli/onboarding_test.go` to serve `web/public/SKILL.md` over
  `httptest.Server` and added invalid-response coverage.

Verification:

```bash
gofmt -w internal/cli/skill.go internal/cli/onboard.go internal/cli/onboarding_test.go
go test -count=1 ./internal/cli/...
go build ./cmd/...
```


## 2026-12-01 — automatic daily `SKILL.md` refresh & `gs upgrade` skill sync

Request:

- Support upgrading installed Gitslice `SKILL.md` files automatically via the
  once-a-day CLI update check (Option A: silent auto-update of existing
  installed skills) and during `gs upgrade`.

Decisions:

- Extended `internal/cli/update_notice.go` (`~/.gitslice/update-check.json`)
  with `skill_checked_at` and `skill_etag`. Once per 24h, when at least one
  user-level `skills/gitslice/SKILL.md` already exists, `gs` runs a
  non-blocking conditional GET (`If-None-Match`) against `<web-url>/SKILL.md`
  and atomically updates existing installed copies if the validated content
  changed (without creating new harness directories or printing stderr noise).
  Respects `GS_NO_UPDATE_CHECK=1`.
- Extended `gs upgrade` (`internal/cli/upgrade.go`) to refresh already-installed
  user-level `SKILL.md` files (reporting updated paths in `skills_updated` and
  text output; skipped on `--check`).
- Added `update` and `upgrade` aliases to `gs skill install` (`internal/cli/skill.go`).

Verification:

```bash
gofmt -w internal/cli/skill.go internal/cli/update_notice.go internal/cli/upgrade.go internal/cli/update_notice_test.go internal/cli/upgrade_test.go internal/cli/onboarding_test.go
go test -count=1 ./internal/cli/...
go build ./cmd/...
```


## 2026-12-02 — Go package docs and `pkg.go.dev` `go-source` link fix

Request:

- Populate Go documentation for `https://pkg.go.dev/gitslice.io/gitslice` and
  fix broken source links on `pkg.go.dev`.

Decisions:

- Added package-level Go documentation (`doc.go` / package comments) for the
  module root (`gitslice`), `cmd/gs`, `cmd/gitslice-server`,
  `cmd/gitslice-admin`, `cmd/gs-exec`, `server`, `service`, `proto/core/v1`,
  `proto/core/v1/corev1connect`, and `proto/config/v1`.
- Fixed `web/src/server/goImport.ts` (`goModules` and `sliceGoImportResponse`):
  - Updated `gitslice.io/gitslice`'s `subdir` from stale `"gitslice/gitslice"`
    to `"gitslice"` to match the slice's `/gitslice` included path and
    `refs/tags/gitslice/vX.Y.Z` projection tags (without this, `proxy.golang.org`
    rejected `v0.4.36` with `unknown revision gitslice/gitslice/v0.4.36`).
  - Changed `go-source` to use `?path={/dir}` and `?path={/dir}/{file}#L{line}`
    instead of prefixing `/${subdir}` again: `pkgsite` already prepends
    `go-import`'s `subdir` into `{/dir}` and `{file}`, so the previous template
    doubled the prefix in every `pkg.go.dev` source link. Adding `#L{line}`
    also enables line-level links into `SourceCodeViewer`.
- Added the `pkg.go.dev` Go Reference badge to `README.md`.

Verification:

```bash
gofmt -l doc.go server/doc.go service/doc.go proto/core/v1/doc.go proto/core/v1/corev1connect/doc.go proto/config/v1/doc.go cmd/gs/main.go cmd/gitslice-server/main.go cmd/gitslice-admin/main.go cmd/gs-exec/main.go
go vet ./...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
go build ./cmd/...
cd web && npx vitest run src/server/goImport.test.ts
```
## 2026-12-03 — Same-origin edge-cached public README images (`/repo-images/`)

Request:

- Eliminate the ~1 s post-HTML delay loading repository images on rendered public
  README pages (such as `/slices/gitslice/gitslice`).

Decisions:

- Added anonymous, commit-pinned public image serving at
  `GET /repo-images/{account}/{slice}/{commitId}/{repoPath...}`
  (`service/repository_image.go`, mounted in `server/connect.go` alongside `/og/`
  and `/avatars/` without auth middleware so private slices can never leak into
  shared caches).
- Restricted `/repo-images/` to allowlisted image extensions, active public
  slices, and paths inside the slice's `included_paths`, with `ETag`/304
  support, `Cache-Control: public, max-age=86400, immutable`,
  `X-Content-Type-Options: nosniff`, and
  `Content-Security-Policy: default-src 'none'; sandbox` (safe for SVGs).
- Extended `internal/markdown.Options` with an optional `ImageURL` callback and
  wired `RepositoryService.RenderFile` to emit direct `/repo-images/...` URLs
  for active public slices (including `<picture><source srcset>`), while keeping
  `data-repo-image` / `data-repo-srcset` for private slices, non-image paths,
  and paths outside the slice.
- Extended `web/src/server/socialImage.ts` to proxy `/repo-images/` on the same
  origin and cache `200` responses in Cloudflare's edge cache (ignoring query
  strings since paths are already commit-pinned).
- Added `Access-Control-Max-Age: 86400` to `withCORS` (`server/gateway.go`) and
  a `<link rel="preconnect">` hint for `apiBaseUrl` (`web/src/routes/root.tsx`)
  to trim cross-origin Connect RPC latency on private slices and interactive
  pages.

Verification:

```bash
go vet ./...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
go build ./cmd/...
cd web && TZ=UTC npm test -- --run && npm run build
```


## 2026-12-03 — Multi-database readiness refactor (Phases 1–3 & Followups 1–2)

Request:

- Refactor Gitslice storage wiring, tests, and PostgreSQL internals to prepare
  for adapting to additional distributed SQL databases (such as TiDB, MySQL 8,
  and Google Cloud Spanner).

Decisions:

- **Phase 1 (Backend abstraction & driver registry):**
  - Added `storage.Backend`, `storage.BackendChangesetStore`,
    `storage.ClusterBusProvider`, `storage.GCReport`/`GCOptions`/`ObjectReader`,
    and a driver registry (`storage.RegisterDriver`, `storage.Open`,
    `storage.HasDriver`) in `internal/storage/backend.go`.
  - Wrapped `*postgres.DB` with `backendAdapter` in `internal/postgres/backend.go`
    (registering `"postgres"` on import) and added compile-time interface checks
    for all 14 stores plus `Backend` and `ClusterBusProvider` in
    `internal/postgres/interfaces.go`.
  - Decoupled `server/server.go` and `cmd/gitslice-admin/main.go` from
    `*postgres.DB` (only blank-importing `internal/postgres` for driver
    registration), added `GITSLICE_DATABASE_DRIVER`, accepted backend-neutral
    `"db"` aliases for `GITSLICE_RATELIMIT_BACKEND` and `GITSLICE_CLUSTER_BUS`,
    and made native `LISTEN`/`NOTIFY` cluster bus startup degrade cleanly to
    storage polling in `"auto"` mode when a backend does not implement
    `ClusterBusProvider`.
- **Phase 2 (Backend-agnostic storage conformance suite):**
  - Added `internal/storage/storagetest` (`RunContractSuite`) exercising disjoint
    concurrent submits + publish, overlapping path-head CAS conflicts, outbox
    draining and derived-index rebuilds, concurrent check-run attempt numbering
    and lease claims, secret longest-prefix resolution and uniqueness, group and
    slice effective role resolution, path intents, worker lease coordination, and
    distributed rate limiting.
  - Wired the conformance suite into both `internal/storage/memory` and
    `internal/postgres`.
- **Phase 3 (Removing PostgreSQL-only runtime mechanics):**
  - Centralized all `*pgconn.PgError` checks into `internal/postgres/errors.go`
    (`isUniqueViolation`, `isForeignKeyViolation`, `isRetryableTxError`) and
    added jittered exponential retry handling for transient serialization and
    deadlock aborts (`40001` / `40P01`) in `inTx` (`internal/postgres/sqlutil.go`).
  - Eliminated all SQL `make_interval`, `::interval`, `interval '...'`, and
    `extract(epoch ...)` expressions across `coordination.go`,
    `ratelimit_store.go`, `changeset_publish.go`, `check_store.go`,
    `check_claims.go`, `git_mirror_store.go`, `automation_store.go`,
    `event_store.go`, and `auth_store.go`, computing UTC deadlines and durations
    in Go.
  - Removed all 3 `pg_advisory_xact_lock` usages: `migrations.go` now locks a
    row in `schema_migration_locks`, `check_store.go` locks the parent `patchsets`
    row (`FOR UPDATE`), and `outbox.go` locks a sentinel row in `worker_leases`.
  - Replaced all 4 `DISTINCT ON` queries, all 10 `LATERAL` joins (including
    `rebuildCommitChangedPathsTx` / `rebuildEntityHistoryTx` recursive JSONB
    walks), and `jsonb_build_object` updates with standard window functions
    (`ROW_NUMBER() OVER`), shared CTEs, and Go-side JSON/graph processing.
- **Followup 1 (Final engine-neutral SQL cleanups):**
  - Added migration `0079_portable_columns.sql` promoting `outbox.target_ref`
    and `commits.first_parent_id` to real columns, removing all `payload->>'target_ref'`,
    `parent_ids->>0`, and `jsonb_array_*` queries.
  - Replaced all 8 `WITH RECURSIVE` queries (in `commit_history.go`,
    `auth_store.go`, and `auth_api_keys.go`) with Go-side graph walks (preserving
    single-snapshot `RepeatableRead` reads in `ListCommitChain`) and replaced
    both `DELETE ... USING` statements (`auth_groups.go`, `org_store.go`) with
    portable subqueries.
- **Followup 2 (`internal/sqldb` dialect layer):**
  - Created `internal/sqldb` (`dialect.go`, `dialects.go`, `rebind.go`, `tx.go`)
    providing `Dialect`, concrete `PostgresDialect`, `MySQLDialect` (covering
    both MySQL 8.0 and TiDB), and `SpannerPGDialect`, lexer-aware `$N`→`?`
    placeholder rebinding (`RebindQuestion`), chunked `VALUES` / `IN (...)`
    builders, `UpsertDoNothingSQL` / `UpsertDoUpdateSQL`, `Runner`, and
    dialect-driven `InTx`/`RetryTx`.
  - Wired `internal/postgres` (`db.go`, `errors.go`, `sqlutil.go`) onto
    `internal/sqldb`, added `OpenWithDialect`, routed all 5 `FOR NO KEY UPDATE`
    locks through `Dialect.RowLock`, replaced all 18 bulk `UNNEST` write queries
    across `blob_store.go`, `packed_objects.go`, `slice_store.go`,
    `changeset_publish_tx.go`, `git_import_publish.go`, `path_heads.go`,
    `entity_rows.go`, and `outbox.go` with chunked dialect upserts, and gated
    `commitEntityRefWhere` on `Dialect.SupportsArrayParams()`.

Learnings:

- Replacing `now() + interval '1 minute'` with a bound `time.Time` inside
  `CASE WHEN status = 'running' THEN $2 ELSE NULL END` in `check_claims.go`
  triggered PostgreSQL SQLSTATE `42804` (`expression is of type text`); using
  standard `CAST($2 AS timestamp with time zone)` resolved the type inference.

Verification:

```bash
go vet ./...
go build ./cmd/...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
GITSLICE_TEST_DATABASE_URL="postgres://nic@localhost/gitslice_dev?sslmode=disable" go test -count=1 ./internal/postgres/... ./tests/rpc ./tests/cli
```


## 2026-12-03 — macOS APFS CoW benchmarks, blog rewrite, and case-insensitive `clonefile` race fix

Request:

- Run the copy-on-write workspace benchmarks on macOS APFS (Apple M3 Pro, macOS 26.3.1), update `cow-shared-storage-workspaces.md` with the macOS results, and rewrite the post in a more human, humorous voice.

Decisions & findings:

- Fixed a real macOS concurrency race in `internal/workspace/cow_darwin.go` caught while hydrating `sandbox/linux` on default case-insensitive APFS: when two workers concurrently cloned case-colliding paths (e.g. `ipt_TTL.h` and `ipt_ttl.h`) from `0400` cache objects, the racing peer hit `EEXIST` and previously fell back to `copyFromFile` (`O_WRONLY`), failing with `EACCES` before the winner ran `f.Chmod(0o644)`. `cloneFileIntoRoot` now retries `EEXIST` via a temp `clonefile`, `Chmod`, and atomic `os.Rename`. Added `TestConfinedWriterConcurrentCaseCollisionClone` in `internal/workspace/cow_test.go`.
- Measured real APFS allocated block deltas (`sync` + `df -k` on an isolated APFS volume with Spotlight disabled) and verified kernel-level extent sharing and CoW write divergence via `fcntl(F_LOG2PHYS_EXT)`:
  - `gitslice/gitslice` (2,159 files, 20 ws): 497.9 MiB → 16.1 MiB (0.81 MiB/ws, 31x smaller / 96.8% less disk); `gs status` 26.9 ms → 20.9 ms.
  - `sandbox/linux` (97,390 files): 3 ws 5,735 MiB → 127.4 MiB (42.5 MiB/ws, 45x smaller / 97.8% less disk); 10 ws ~19.1 GiB → 364.5 MiB (36.5 MiB/ws, 52x smaller / 98.1% less disk); spin-up 144.7 s → 39.7 s (3.6x faster); warm `gs status` 2.72 s → 1.04 s (2.6x faster).
- Rewrote `web/src/routes/blog/content/cow-shared-storage-workspaces.md` with both macOS APFS and Linux XFS benchmark data and regenerated `web/public/blog/og/cow-shared-storage-workspaces.png`.

Verification:

```bash
gofmt -w internal/workspace/cow_darwin.go internal/workspace/cow_test.go
go test -race -count=5 -v ./internal/workspace -run TestConfinedWriterConcurrentCaseCollisionClone
env -u GITSLICE_TEST_DATABASE_URL go test ./...
go build ./cmd/...
cd web && npm run blog:og && npx vitest run src/routes/blog src/lib/socialMeta.test.ts && npm run build
```


## 2026-12-03 — Squashed baseline schema and Redis Pub/Sub cluster bus

Request:

- Squash the 78 historical PostgreSQL migration files (`0001`–`0079`) into a
  single canonical baseline schema and add a Redis/Valkey Pub/Sub implementation
  of `clusterbus.Bus` so multi-replica HA works cleanly on databases without
  PostgreSQL `LISTEN`/`NOTIFY`.

Decisions:

- **Squashed schema (`internal/postgres/migrations/0001_baseline.sql`):**
  - Generated `0001_baseline.sql` from the exact schema produced by legacy
    migrations `0001_init.sql` through `0079_portable_columns.sql` and verified
    0-diff `pg_dump --schema-only` equivalence against PostgreSQL (all 65 live
    tables, constraints, sequences, and indexes).
  - Updated `internal/postgres/migrations.go` with a legacy upgrade guard:
    existing databases that already recorded `0079_portable_columns.sql` mark
    `0001_baseline.sql` applied without re-executing DDL, while incomplete
    pre-0079 legacy databases fail loudly with an explicit upgrade error. Future
    incremental migrations should start at `0080_<name>.sql`.
  - Updated `migrations_test.go`, `controller_approvals_test.go`, and
    `secrets_test.go` to cover idempotent baseline runs and upgraded vs.
    incomplete legacy databases.
- **Redis Pub/Sub `clusterbus` (`internal/clusterbus/redis.go`):**
  - Implemented `clusterbus.RedisBus` (zero external dependencies, RESP2 over
    TCP or `rediss://` TLS, ACL `AUTH` user/pass and legacy `AUTH pass`,
    `SELECT` DB, mutex-guarded auto-redialing publisher, dedicated `SUBSCRIBE`
    listener with keepalive `PING`, exponential reconnect backoff, and
    `KindBusReconnected` emission).
  - Added race-tested end-to-end tests in `internal/clusterbus/redis_test.go`
    against an in-process RESP2 Pub/Sub server covering auth, DB selection,
    no-self-echo delivery, keepalive pings, connection drops, reconnect
    notifications, and publisher redialing.
  - Wired `GITSLICE_CLUSTER_BUS=redis` and `GITSLICE_CLUSTER_BUS_REDIS_URL`
    (with `GITSLICE_REDIS_URL` fallback and automatic selection in `auto` mode
    when set) in `server/config.go` and `server/server.go`, closing the bus
    cleanly in `App.Close()`.

Verification:

```bash
go vet ./...
go build ./cmd/...
go test -race -count=1 ./internal/clusterbus/...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
GITSLICE_TEST_DATABASE_URL="postgres://nic@localhost/gitslice_dev?sslmode=disable" go test -count=1 ./internal/postgres/... ./tests/rpc ./tests/cli
```


## 2026-12-03 — macOS APFS CoW hydration optimizations, tree templates, parallel `gs status`, and cache/doctor tooling

Request:

- Implement the performance and reliability improvements surfaced by the macOS APFS benchmark, re-benchmark on Apple M3 Pro (macOS 26.3.1, APFS), and update `cow-shared-storage-workspaces.md` with the improved numbers.

Decisions & implementation:

- **2-syscall macOS per-file CoW hydration (`internal/workspace/cow.go`, `cow_darwin.go`, `cow_linux.go`, `cow_other.go`, `internal/cli/hydrate_fetch.go`, `hydrate.go`):**
  - Added `ConfinedWriter.SetFreshRoot(bool)` and `CloneFromFileWithInfo` so fresh `gs init` workspaces skip per-file `osRoot.Lstat`, redundant `os.Lstat(srcPath)`, redundant ancestor symlink re-walks (`EnsureDir` already verified & memoized ancestors), and `Open` + double `Fstat` + `Close` — replacing them with `unix.Clonefile` + `unix.Fchmodat(AT_SYMLINK_NOFOLLOW)` + synthesized `FileInfo` from cached stat metadata.
  - Tuned `hydrateCloneWorkers()` on `darwin` to `4..8` workers, sorted hits by path into contiguous per-worker slices for APFS B-tree locality, pre-allocated `base.Files` / `stats`, and batched `recordFileBatch` writes.
- **APFS directory-level CoW tree template cache (`internal/workspace/cow_tree.go`, `cow_tree_darwin.go`, `cow_tree_other.go`, `internal/cli/hydrate.go`):**
  - Caches a CoW-backed clean directory template under `<cacheRoot>/trees/v1/<key>/` (0 extra data blocks) so subsequent `gs init` workspaces at the same `(slice, definition_hash, commit)` clone the full directory tree via one `unix.Clonefile` per top-level entry plus CoW-cloned `base_snapshot.bin` and `stat_cache.bin`. Bypassed by `GS_DISABLE_COW=1` or `GS_DISABLE_TREE_CLONE=1` with transparent fallback on `EXDEV`/`ENOTSUP`.
- **Parallel `gs status` directory walk (`internal/workspace/ignore.go`, `internal/cli/workspace_scan.go`):**
  - Added `sync.RWMutex` + `IsTrackedDir` to `workspace.Ignore` and replaced single-threaded `filepath.WalkDir` with `walkWorkspaceParallel`, overlapped with `.gs/stat_cache.bin` decoding.
- **Case-insensitive collision warnings, `gs doctor` CoW check, and cache hygiene (`internal/workspace/case_sensitivity.go`, `cow_probe.go`, `internal/cli/workspace_init.go`, `doctor.go`, `doctor_cow.go`, `cache_prune.go`):**
  - `gs init` detects case-colliding paths on case-insensitive volumes and emits a warning + JSON `case_collisions` field.
  - `gs doctor` probes live CoW cloning between cache and workspace (`checkCoW`).
  - `gs cache status` / `gs cache prune` / `maybePruneObjectCache` now report and prune `trees/v1/`, `snapshots/v1/`, `listings/`, and stale `check-cache/` directories (chmodding read-only Go mod caches before removal).
- **Updated macOS APFS benchmark results (`web/src/routes/blog/content/cow-shared-storage-workspaces.md` & OG card):**
  - `gitslice/gitslice` (20 ws): spin-up `1,374 ms` → `222 ms` (`6.2x` faster), `gs status` `26.9 ms` → `16.6 ms`, disk `0.83 MiB/ws`.
  - `sandbox/linux` (97,390 files): spin-up `144.7 s` → `12.1 s` (`12x` faster; `16.4–17.5 s` per-file steady-state), 10 ws disk `356.1 MiB` (`35.6 MiB/ws`, `98.1%` less), parallel `gs status` `2.72 s` → `0.78 s` warm / `0.44 s` hot (`15.4 s` → `2.2 s` cold).

Verification:

```bash
gofmt -w internal/workspace/*.go internal/cli/*.go
env -u GITSLICE_TEST_DATABASE_URL go test -race ./internal/workspace ./internal/cli
env -u GITSLICE_TEST_DATABASE_URL go test ./...
go build ./cmd/...
cd web && npm ci && npm run blog:og && npx vitest run src/routes/blog src/lib/socialMeta.test.ts && npm run build
```


## 2026-12-03 — single-VM production reliability hardening & blue/green loopback deploys

Request:

- Harden single-VM production reliability (`ops/vm/`) following upstream
  datacenter network blackouts: add DB backup retries, prevent `needrestart`
  from restarting PostgreSQL/server daemons mid-traffic, enable local DNS
  caching with stale retention, bound `gitslice-automation-runner` resources
  and route it over loopback, tune WAN TCP/Cloudflare Tunnel dead-peer
  recovery, and replace `systemctl restart` server deploys with zero-downtime
  blue/green loopback slot swaps.

Decisions:

- Added retry backoff and `Restart=on-failure` (`RestartSec=2min`,
  `StartLimitBurst=4`) to `ops/vm/backup-db.sh` and
  `ops/vm/systemd/gitslice-db-backup.service`.
- Added `ops/vm/needrestart-gitslice.conf` (`/etc/needrestart/conf.d/99-gitslice.conf`)
  so `unattended-upgrades` never restarts `postgresql`, `gitslice-server`,
  `nginx`, `cloudflared`, or `gitslice-automation-runner` mid-traffic.
- Added `ops/vm/resolved-gitslice.conf` (`systemd-resolved` stub with
  `1.1.1.1`/`8.8.8.8` upstreams and `StaleRetentionSec=1d`) and IPv4 precedence
  in `provision.sh`.
- Updated `ops/vm/systemd/gitslice-automation-runner.service` to poll
  `--server-url http://127.0.0.1:8080` and enforce `MemoryHigh=1536M`,
  `MemoryMax=2560M`, `CPUQuota=200%`, `Nice=10`, and `OOMScoreAdjust=300`.
- Added `ops/vm/modules-gitslice.conf` and `ops/vm/sysctl-gitslice.conf`
  enabling `tcp_bbr` + `fq`, 60s TCP keepalives, `tcp_retries2=8`, and 7.5 MB
  socket buffers while keeping `cloudflared` on `protocol: http2` (required for
  multiplexed gRPC trailers).
- Replaced single-port restarts with `ops/vm/systemd/gitslice-server@.service`
  (`:8081` and `:8082` slots), dual `:8443` + `:8080` loopback routing in
  `ops/vm/nginx-loopback.conf` via `/etc/gitslice/upstream-slot.conf`,
  zero-downtime slot warmup/swap/drain in `ops/vm/activate.sh` and
  `ops/vm/rollback.sh`, and active-slot service detection in
  `ops/vm/monitoring/vm-metrics.py`.

Verification:

```bash
bash -n ops/vm/activate.sh ops/vm/rollback.sh ops/vm/backup-db.sh ops/vm/provision.sh
python3 -m py_compile ops/vm/monitoring/vm-metrics.py
sudo /opt/gitslice/bin/vm-metrics.py --dry-run
```


## 2026-12-03 — Polish `pkg.go.dev` documentation, README links, and runnable examples

Request:

- Fix all documentation gaps found in the `pkg.go.dev/gitslice.io/gitslice`
  audit.

Decisions:

- Replaced relative HTML `<img>` and badge `<a>` paths in `README.md` with
  absolute `https://gitslice.io/...` URLs so all 4 diagrams/icons and the
  `go.mod`/`LICENSE` badges render cleanly on `pkg.go.dev` (which only rewrites
  Markdown links, not raw HTML tags).
- Documented all exported configuration types, constructors, and entrypoints in
  `server/` (`Run`, `Migrate`, `Config`, `ConfigFromEnv`, `Config.Validate`,
  `NetworkConfig`, `StorageConfig`, `AuthConfig`, `WorkersConfig`,
  `RateLimitConfig`, `IntegrationsConfig`, `NewCombinedGRPCGatewayHandler`,
  `NewPrincipalConnectHandler`, `NewPrincipalGRPCServer`) and exported
  `PrincipalResolver` so `NewPrincipal*` signatures no longer reference an
  unexported parameter type on `pkg.go.dev`.
- Expanded `cmd/gs`, `cmd/gitslice-server`, and `cmd/gitslice-admin` package
  doc comments with quick-start commands, flags, subcommands, and env vars.
- Documented all remaining undocumented top-level types in `service/`
  (`ObjectStore`, `Handlers`, `Stores`, and the `*Service` structs), added
  service overview docs to `proto/core/v1/*.proto`, `proto/core/v1/doc.go`, and
  `proto/core/v1/corev1connect/doc.go`.
- Added Go `Example*` tests in `proto/core/v1/corev1connect/example_test.go`,
  `server/example_test.go`, and `service/example_test.go`.

Verification:

```bash
gofmt -l $(find . -name "*.go" -not -path "./web/*")
go vet ./...
env -u GITSLICE_TEST_DATABASE_URL go test ./...
go build ./cmd/...
```
## 2026-12-03 — Publish nested Go library modules (`core`, `vfs`, `client`, `fusefs`, `nfsfs`) to `pkg.go.dev`

Request:

- Make `gitslice.io/gitslice/core`, `gitslice.io/gitslice/vfs`,
  `gitslice.io/gitslice/client`, `gitslice.io/gitslice/client/fusefs`, and
  `gitslice.io/gitslice/client/nfsfs` indexable on `pkg.go.dev` and fetchable
  via `proxy.golang.org` / `go get`.

Decisions:

- Extended `internal/gitcompat/projection_tags.go` (`isGoModuleSemverTag`) so
  single-path slice projections automatically publish
  `refs/tags/<subdir>/<submod>/vX.Y.Z` for nested Go module tags (such as
  `core/v0.1.0` and `client/fusefs/v0.1.0`), without double-prefixing tags that
  already start with `<subdir>/`. Added unit and end-to-end projection tests in
  `internal/gitcompat/projection_tags_test.go`.
- Added Apache-2.0 `LICENSE` copies, concise `README.md` files, and missing
  package `doc.go` files across all five nested modules (`core`, `vfs`,
  `client`, `client/fusefs`, `client/nfsfs`) so `pkg.go.dev` marks each module
  redistributable and renders full package documentation.
- Added a "Standalone Library Modules" section in root `doc.go` linking to all
  five modules.

Verification:

```bash
gofmt -l $(find . -name "*.go" -not -path "./web/*")
go vet ./...
go test -count=1 ./internal/gitcompat/...
for d in core vfs client client/fusefs client/nfsfs; do (cd "$d" && go vet ./... && go test ./...); done
go build ./cmd/...
```

## 2026-12-03 — Migrate JS/TS toolchain from npm to pnpm

Goal: Replace `npm` / `package-lock.json` with `pnpm@11.5.0` / `pnpm-lock.yaml` across the `gitslice` JS/TS packages (`web`, `agents`, `doorbell`, `automation-dispatch`), CI workflows, Dockerfiles, and deployment runbooks so fresh `gs` workspaces and CI reuse pnpm's content-addressable store.

Decisions:

- Kept the 4 packages independent (each with its own `pnpm-lock.yaml`, `pnpm-workspace.yaml`, and `"packageManager": "pnpm@11.5.0"`) rather than a root pnpm workspace so isolated Docker contexts (`web/Dockerfile`, `web/ci/Dockerfile`), path-scoped CI checks (`web/.gitslice/checks.yaml`), and per-app VM deploy caches (`.gitslice/ops/cloudflare.sh`) remain self-contained.
- Imported resolved versions from each `package-lock.json` via `pnpm import` to avoid unintended dependency upgrades, and configured `allowBuilds` (`esbuild`, `workerd`, plus `sharp` in `web`; `@clerk/shared` and `core-js` disabled) and `verifyDepsBeforeRun: false` in each `pnpm-workspace.yaml`.
- Disabling `verifyDepsBeforeRun` (in `pnpm-workspace.yaml`, `web/ci/Dockerfile`, and `.gitslice/ops/cloudflare.sh`) prevents pnpm 11 from trying to wipe and reinstall symlinked (`/deps/node_modules`) or hardlink-copied `node_modules` directories at runtime.
- Installed `pnpm@11.5.0` globally in `web/ci/Dockerfile` rather than via Corepack so non-root CI check runs with `HOME=/home/ci` never attempt runtime Corepack downloads, and added a user-local cached bootstrap in `.gitslice/ops/cloudflare.sh` for VM runners that only have `node` + `npm` globally.
- Added explicit `Mock` return/property annotations from `vitest` in `web/src/routes/changesetDetailTestHelpers.tsx` and `web/src/routes/slicePagesTestHelpers.tsx` to resolve `TS2742` under pnpm's non-hoisted `node_modules` with `composite: true`.
- Left the public reusable customer template (`automations/cloudflare-deploy.yaml` and `automations/scripts/cloudflare-deploy.sh`) on its configurable default so external callers using npm are unaffected.

Verification:

```bash
bash -n .gitslice/ops/cloudflare.sh web/scripts/deploy.sh
go vet ./tests/rpc
for d in agents doorbell automation-dispatch; do (cd "$d" && pnpm install --frozen-lockfile && pnpm run check && pnpm test); done
(cd web && pnpm install --frozen-lockfile && pnpm run build && TZ=UTC pnpm test)
```

- Follow-up in `web/src/server/goImport.ts`: live verification against
  `proxy.golang.org` showed Go 1.25's `cmd/go/internal/modfetch/coderepo.go`
  computes `filepath.Join(codeDir, subdir)` when `codeRoot != modPath`, turning
  `gitslice/core` into `core/gitslice` and failing tag resolution with
  `unknown revision core/gitslice/v0.1.0`. Added explicit longest-prefix
  `goModules` entries for `core`, `vfs`, `client`, `client/fusefs`, and
  `client/nfsfs` (`subdir: gitslice/<subpath>`) so `codeRoot == modPath` and
  `proxy.golang.org` / `pkgsite` resolve `refs/tags/gitslice/<subpath>/v0.1.0`
  directly.


## 2026-12-03 — Self-hosted CLI + Git E2E, Playwright Web E2E, CI workflow, and post-deploy smoke checks

Goal: Exercise the real `gs` CLI, Git smart-HTTP, and real-browser Web UI (Playwright) against the self-hosted Docker Compose stack, wire it into GitHub Actions CI, and run a post-deploy smoke check after production web deploys.

Decisions:

- Added `tests/selfhost/selfhost_e2e_test.go` (opt-in via `GITSLICE_SELFHOST_BASE_URL` so `go test ./...` remains fast without Docker) covering `/healthz`, `/readyz`, Dex OIDC discovery & PKCE login, SSR HTML & `/assets/*` bundle verification, real `gs` CLI flows (`auth use-key`, `auth status`, `doctor`, `slice create`, `init`, `diff`, `create`, `modify`, `submit`, `sync`, `tag create/list`, `slice delete`, `auth keys revoke`) over both single-host Caddy `h2c` (`:8080`) and direct gRPC (`:50051`), `git clone` over `/git/*`, `/v1/objects/*` immutable blob fetch + `304`, and immediate OIDC logout revocation.
- Enabled `servers { protocols h1 h2 h2c }` in `deploy/docker-compose/caddy/Caddyfile` (guarded by `TestSelfHostedDeployRoutingConfigs`) so `gs` CLI works directly against the single-host Caddy endpoint (`localhost:8080`) as well as `:50051`.
- Replaced the `curl`/`sed` script body in `deploy/docker-compose/smoke-test.sh` with a thin wrapper around `go test -count=1 -v ./tests/selfhost` plus optional `--web` / `RUN_WEB_E2E=1` Playwright execution.
- Added Playwright real-browser E2E suites under `web/e2e/`:
  - `public-smoke.spec.ts` (desktop + mobile Pixel 7): SSR hydration, client-side lazy doc navigation, zero console/page/asset errors, transient stale-chunk auto-recovery, and persistent chunk failure `RouteErrorPage` fallback. Works against both self-hosted and `https://gitslice.io`.
  - `selfhost-e2e.spec.ts`: Dex OIDC browser SSO login -> real `gs auth login` browser approval via `/cli-login?code=...` -> `gs` CLI slice creation & submit -> Web UI slice/file & changeset diff inspection -> `OidcAccountMenu` sign out & 401 revocation.
- Added `web/scripts/post-deploy-smoke.mjs` and hooked it into `web/scripts/deploy.sh` (skippable via `SKIP_POST_DEPLOY_SMOKE=1`, browser smoke enforced with `REQUIRE_BROWSER_SMOKE=1`).
- Added the `selfhost-e2e` job in `.github/workflows/ci.yml` with Playwright trace/report and Docker Compose log artifact uploads on failure.

Bugs caught & fixed by the new Playwright suite:

- `web/src/auth/AppAuthProvider.tsx` + `web/src/routes/root.tsx`: `OidcAppAuthProvider` initialized `isLoaded` to `true` on SSR and `false` on the client when `initialOidcSession === null`, triggering React `#418`/`#422` hydration mismatches and an extra signed-out `401` probe to `/auth/oidc/token`. Passing `rootData?.oidcSession` explicitly and treating `initialOidcSession !== undefined` as loaded aligns SSR and client hydration (covered by `AppAuthProvider.test.tsx`).
- `web/src/routes/CliLoginPage.tsx`: reading `window.location.search` directly caused SSR to render `"Missing code query parameter."` while the client rendered `"Authorizing CLI..."` (`React #425/#418/#422` on `/cli-login?code=...`). Switched to TanStack Router's `useRouterState({ select: (s) => s.location.searchStr })`.

Verification:

```bash
go test -count=1 ./tests/selfhost ./server -run "TestSelfHost"
(cd web && pnpm run build && TZ=UTC pnpm test)
(cd web && REQUIRE_BROWSER_SMOKE=1 node scripts/post-deploy-smoke.mjs https://gitslice.io)
(cd deploy/docker-compose && ./smoke-test.sh http://localhost:8080 --web)
```


## 2026-12-04 — Ancestor agent guide inheritance, `.gitslice/agent.yaml`, `gs workspace agent-setup`, and distributable Gitslice plugin

Goal: Enable nested slices to inherit parent `AGENTS.md`/`CLAUDE.md` guides safely, add a declarative `.gitslice/agent.yaml` slice harness config with `gs validate` and `gs workspace agent-setup` multi-harness projection, and ship a ready-to-install `plugins/gitslice/` plugin bundle.

Decisions:

- **Ancestor agent guides (`internal/cli/ancestor_guides.go`, `workspace_init.go`, `workspace_sync_cmd.go`)**: For slices whose `included_paths` are nested under parent directories (2+ path segments, excluding any directory already covered by another included path), `gs init` and `gs sync` probe strict ancestor directories top-down for `AGENTS.md` and `CLAUDE.md` using `RepositoryService.ReadFile` at the workspace base commit. Lookups are strictly best-effort (`NotFound`/`PermissionDenied` and transport errors are skipped), incur zero extra RPCs for root-level slices (`/` or single-segment `/<account>`), and materialize discovered guides atomically with mode `0444` under `.gs/ancestor-guides/<relpath>` (pruning stale files on `gs sync`).
- **Slice agent harness schema (`proto/config/v1/agent.proto`, `internal/agentconfig/`, `internal/configvalidate/`)**: Added `CONFIG_KIND_AGENT` (`agent.yaml`) with strict `KnownFields(true)` parsing for `version: 1`, `guides`, `ignore` (doublestar globs), `verify` (command string or `{name, run, working_dir}`), `skills`, `mcp` (boolean, endpoint string, or `{enabled, endpoint, slice}`), and `harnesses` (`claude`, `codex`, `agy`, `opencode`, `pi`, or `all`). Wired into `gs validate --kind agent`.
- **Multi-harness workspace projection (`internal/cli/workspace_agent_setup.go`, `commands_workspace.go`)**: Added `gs workspace agent-setup [--harness claude|codex|agy|opencode|pi|all] [--config <path>] [--dry-run] [--json]`, annotated with `withSchemaOutput[workspaceAgentSetupOutput]`. Merges `ignore` globs into `.claude/settings.json` `permissions.deny` (`Read(<glob>)`) and sets `enableAllProjectMcpServers` only when unset, preserving all existing user settings and refusing to clobber invalid JSON. Creates relative skill symlinks into `.claude/skills/`, `.agents/skills/` + `.codex/skills/`, `.agent/skills/`, `.opencode/skills/`, and `.pi/skills/` without overwriting existing user files.
- **Official plugin bundle (`plugins/gitslice/`)**: Added `.claude-plugin/plugin.json`, `.mcp.json` (`gs mcp`), lightweight `hooks/hooks.json`, synced `skills/gitslice/SKILL.md` (parity-tested against `web/public/SKILL.md`), and multi-harness `README.md`. Updated `AgentsDoc.tsx`, `docData.ts`, `cliReferenceData.ts`, `design/04_cli_design.md`, and `web/public/SKILL.md`.

Verification:

```bash
gofmt -l internal/agentconfig internal/configvalidate internal/cli
go vet ./...
go test -count=1 ./internal/agentconfig ./internal/configvalidate ./internal/cli
(cd web && pnpm run build && TZ=UTC pnpm test)
```


## 2026-12-04 — Proto-generated `.gitslice/*.yaml` Config Reference docs (`/doc/config`)

Goal: Add a dedicated `/doc/config` ("Config Reference") documentation section covering all `.gitslice/*.yaml` config files (`agent.yaml`, `automations.yaml`, `checks.yaml`, `hooks.yaml`, `merge.yaml`, `owners.yaml`), generated directly from `proto/config/v1/*.proto` with strict CI drift checks.

Decisions:

- **Proto YAML doc metadata (`proto/config/v1/doc_options.proto`, `proto/config/v1/*.proto`)**: Added `(file_doc)` message options and `(field_doc)` field options (`yaml_name`, `yaml_type`, `required`, `default_value`, `allowed_values`, `internal`, `inline_in_parent`, `exclude_fields`) plus leading `//` doc comments on every message and non-internal field so raw YAML syntax (such as duration strings `timeout`/`ready_timeout`, `default`, `if`, inlined `uses`/`with` and step actions, lowercase `merge` strategies, and omission of internal post-parse fields like `dir`, `timeout_explicit`, `has_default`, `Action.kind`, `secret_bindings`) is accurately represented. Also added missing `Automation.required` (`field 20`) to `automations.proto` and `convert.go`.
- **Pure-Go generator (`internal/configvalidate/docgen/`, `Makefile`)**: Built a pure-Go generator combining compiled `protoreflect` descriptors (including custom options) with `.proto` leading comments to emit `web/src/routes/doc/configReferenceData.generated.ts`, wired into `go generate ./internal/configvalidate` and `make proto` so parity verification runs in CI without requiring `protoc`.
- **Config Reference UI & parity gates (`web/src/routes/doc/ConfigReferenceDoc.tsx`, `configExamples.ts`, `doc_parity_test.go`)**: Registered `/doc/config` under the `Reference` doc group alongside `CLI Reference`, keeping generated schema data inside the lazy-loaded `ConfigReferenceDoc` chunk (`routerChunks.test.ts`). Upgraded `TestSupportedConfigsAreDocumentedInWebDocs` to verify exact config coverage, byte-for-byte freshness of `configReferenceData.generated.ts`, and `configvalidate.ValidateFile` validation of every YAML example in `configExamples.ts`.

Verification:

```bash
make proto
gofmt -l internal/configvalidate/
go vet ./...
go test ./...
go build ./cmd/...
gs validate --local
(cd web && pnpm run build && TZ=UTC pnpm test)
```



## 2026-12-04 — Zero-workspace MCP ergonomics (`op: "patch"`, `update_changeset`, `validate_changeset`)

Goal: Eliminate full-file rewrites and local-checkout requirements for zero-workspace MCP agents iterating on draft changesets, while adding non-mutating dry-run and readiness validation.

Decisions:

- **Partial search-and-replace edit op (`op: "patch"`, `internal/mcpserver/edits.go`, `tools_changeset.go`, `tools.go`, `hosted_http.go`, `internal/cli/mcp.go`)**: Added `op: "patch"` with ordered `replacements: [{old_text, new_text, replace_all?}]` across `create_changeset`, `update_changeset`, and dry-run `validate_changeset`. Wired optional `FetchSingleAtTree` in both hosted HTTP MCP (`ReadFile` with `RootTreeId`) and local `gs mcp` (`TransferManager.fetchSingleTarget`) so `patch` reads accurately from a base commit, a parent patchset's `ResultTreeId`, or an existing changeset's current patchset `ResultTreeId`. Fails closed before any server mutation or blob upload on missing files, binary files, empty `old_text`, missing substrings (`patch_not_found`), or ambiguous multi-matches when `replace_all` is false (`patch_ambiguous`), and tracks an in-memory overlay across chained edits (`write`/`patch`/`copy`/`move`/`delete`).
- **Draft iteration tool (`update_changeset`, `internal/mcpserver/tools_changeset.go`, `tools.go`)**: Pushes a new patchset onto an existing open draft changeset without a checkout, resolving slice and stacked parent patchset state automatically. Defaults to `mode: "overlay"` (composing incoming edits on top of the current patchset so untouched files in a multi-file draft are preserved and superseded single-file upserts compact cleanly while respecting `copy`/`rename` dependencies) alongside `mode: "replace"`, optimistic concurrency via `expected_patchset` (ID, handle, or patchset number) + `ExpectedCurrentPatchsetId`, stale-parent protection in stacked overlay mode, and optional `submit: true`.
- **Dry-run & readiness validation tool (`validate_changeset`, `internal/mcpserver/tools_validate.go`, `clients.go`, `tools.go`)**: Validates an existing changeset, a candidate `edits` array, or both (`changeset_overlay_dry_run`) with zero server mutations or blob uploads. Runs `internal/configvalidate` on touched `.gitslice/*.yaml` configs (including cross-file `automations.yaml` ↔ `checks.yaml` check reference validation), checks slice path bounds, reports advisory overlaps against open changesets and active path intents via `internal/intents.FindPathOverlaps`, and surfaces submit readiness (`submit_ready`, `approvals`, `checks`, `conflicts`, `submit_blocked_reason`) for existing changesets.
- **Docs & parity**: Updated `web/public/SKILL.md`, synced `plugins/gitslice/skills/gitslice/SKILL.md`, `web/public/llms.txt`, `web/src/routes/doc/AgentsDoc.tsx`, and MCP `initialize` instructions.

Verification:

```bash
gofmt -l internal/mcpserver internal/cli/mcp.go
go test -count=1 ./internal/mcpserver ./internal/configvalidate
go build ./cmd/...
gs validate --local
(cd web && pnpm run build && TZ=UTC pnpm test)
```


## 2026-12-04 — Derived commit-exact symbol & reference index (`symbols` v1) + MCP `find_references`

Goal: Add an incremental, commit-exact per-tree derived symbol and reference index in `internal/derived` (zero SQL migrations, zero proto changes, strictly idle-when-unused), accelerate MCP `find_symbols` on hosted `/mcp` using it, and ship the new commit-exact `find_references` MCP tool.

Decisions:

- **Deterministic import & reference extraction (`internal/codesearch/references.go`)**: Added `AnalyzeFile` / `AnalyzeFileWithLimits`, `ExtractReferences`, and `FindSymbolReferencesInFile`. Go files use a single `go/parser` + `go/ast` pass (excluding comments, strings, package clauses, and declaration sites from bare references); TS/JS, Python, Rust, Java/C#, C/C++, and Protobuf use comment- and string-masking line scanners that preserve exact 1-based UTF-8 rune columns. Per-file extraction caps (`512` symbols, `256` imports, `1024` refs, `16` per symbol) keep derived artifacts compact while flagging `RefsTruncated` for exact on-demand blob fallback.
- **Per-tree derived symbol manifests (`internal/derived/symbols.go`, `symbols_query.go`, `manager.go`, `derived.go`)**: Implemented `SymbolsDeriver` (`SymbolsName = "symbols"`, `Version = 1`) as a `TreeDeriver` + `Cloner` + `TreeCloner`, registered in `NewDefaultManager`. Each `SymbolTreeManifest` stores direct source files' declarations/imports/bounded references, child subdir summaries (`TotalFiles`, `TotalSymbols`, `DeclKinds`, `HasTruncatedRefs`, `Ignored`), and fixed-size 4096-bit FNV-1a Bloom filters (`DeclBloom` with 3-byte trigrams for substring queries + `RefBloom` for exact symbols/imports) merged upward via bitwise OR for O(changed dirs) reuse across commits. Default-ignored directories (`node_modules`, `vendor`, etc.) are recorded without eager recursion and derived on demand only when targeted explicitly or queried with `IncludeIgnored: true`. `Manager.QuerySymbols` and `Manager.FindReferences` derive only the requested path prefixes (never the global monorepo root for slice-scoped queries) and fall back to on-demand blob scanning for any `RefsTruncated` file.
- **Hosted MCP & server wiring (`server/connect.go`, `internal/mcpserver/hosted_http.go`, `tools.go`, `tools_symbols.go`)**: Defined a narrow `mcpserver.SymbolIndex` interface (keeping `internal/mcpserver` and `cmd/gs` completely decoupled from `internal/derived`, `core/treestore`, and `internal/storage`) and adapted `handlers.Repository.Derived` in `server/connect.go` into `HostedDeps.SymbolIndex` -> `BackendDeps.SymbolIndex`. Upgraded `find_symbols` to query `SymbolIndex.QuerySymbols` when available (enforcing slice bounds via `intersectSliceRoots` and reporting `stats.index_source: "derived"`), with clean fallback to the bounded live scan in remote gRPC/stdio mode. Added `find_references` (supporting `declaration|reference|import` filtering, `case_sensitive`, `path_prefix`, `commit`, `include_ignored`, and `max_results`) backed by `SymbolIndex.FindReferences` with bounded live-scan fallback. Synced `web/public/SKILL.md` and `plugins/gitslice/skills/gitslice/SKILL.md`.

Verification:

```bash
gofmt -l internal/codesearch internal/derived internal/mcpserver server
go vet ./internal/codesearch ./internal/derived ./internal/mcpserver ./service ./server
go test -count=1 ./internal/codesearch ./internal/derived ./internal/mcpserver ./server
go test -count=1 ./internal/cli -run "TestCmdGSBinaryDoesNotLinkServerStorageStack|TestExtractedCLILibrariesHaveNoCLIDependencies|Plugin|Skill"
go build ./cmd/...
gs validate --local
```


## 2026-12-04 — Adopt Buf CLI for Protobuf Generation, Linting, Formatting, and Breaking Checks

Goal: Replace ad-hoc unpinned `protoc` commands with a deterministic, offline-capable `buf` CLI workflow covering code generation, formatting, linting, wire/JSON breaking checks, and generated-stub drift verification.

Decisions:

- **Buf v2 workspace & split generation templates (`buf.yaml`, `buf.gen.yaml`, `buf.gen.web.yaml`)**: Rooted `buf.yaml` at `.` with `includes: [proto]` so existing repo-root-relative imports (`proto/core/v1/common.proto`, `proto/config/v1/doc_options.proto`) and generated output paths stay untouched. Enabled `STANDARD` lint (excluding `PACKAGE_DIRECTORY_MATCH`, `RPC_REQUEST_STANDARD_NAME`, `RPC_RESPONSE_STANDARD_NAME`, and `RPC_REQUEST_RESPONSE_UNIQUE` to preserve existing public RPC shapes) and `WIRE_JSON` breaking checks. Split Go plugins (`buf.gen.yaml`) from web `protoc-gen-es` (`buf.gen.web.yaml`) so Go-only CI containers stay Node-free.
- **Pinned, checksum-verified local toolchain (`ops/proto/versions.env`, `ops/proto/install-tools.sh`, `Makefile`, `ops/ci/Dockerfile`)**: Pinned `buf v1.76.0` (with per-OS/arch SHA-256 checksums), `protoc-gen-go v1.36.11`, `protoc-gen-go-grpc v1.3.0`, and `protoc-gen-connect-go v1.18.1` without adding Buf transitive dependencies to root `go.mod` / production `Dockerfile`. Updated `make proto` to also invoke `go generate ./server` alongside `go generate ./internal/configvalidate`, and added `make proto-tools`, `make proto-lint`, and `make proto-fmt`.
- **CI, local hooks, and skill sync (`.gitslice/checks.yaml`, `.gitslice/hooks.yaml`, `.gitslice/automations.yaml`, `.github/workflows/ci.yml`, `ops/ci/gh-path-filter/`, `internal/automations/repo_ci_parity_test.go`, `.agents/skills/proto-change/SKILL.md`)**: Baked pinned `buf` + Go plugins into `ops/ci/Dockerfile` for offline Gitslice CI (`proto` check), added `Protobuf checks` job to GitHub Actions (including `buf breaking` against base commit and full Go + web TS drift verification), added `format-proto` (`autofix: true`) and `lint-proto` local hooks, and formatted/regenerated all `.proto` and stale `web/src/gen/proto/core/v1/*_pb.ts` stubs.

Verification:

```bash
make proto
make proto-lint
gofmt -l ops/ci/gh-path-filter internal/automations
go vet ./...
go test ./...
go build ./cmd/...
gs validate --local
(cd web && pnpm run build && TZ=UTC pnpm test)
```


## 2026-12-04 — Cross-Workspace Stacking (`gs create --base`, `gs init --changeset`, Cross-Stack `gs move --onto`)

Goal: Support composing and reparenting stacked changesets seamlessly across isolated workspaces and open stacks on the same slice without wire-breaking protobuf changes.

Decisions:

- **Cross-workspace `gs create --base <id-or-handle>` (`internal/cli/changeset_create.go`, `edit_source_overlay.go`, `stack.go`, `internal/postgres/stack_entries.go`, `internal/storage/memory/stack_state.go`, `service/changeset_stack.go`)**: Resolves the target parent changeset and its `StackId` on the server (including handles/IDs and both standard and lazy workspaces), attaches to the parent's stack instead of creating an empty stack, and computes deltas cleanly against the parent's effective tree without reverting untouched parent files (materializing untouched parent files into standard workspaces and live lazy overlays after create). When the parent is a standalone open draft (`StackId == ""`), `AddStackEntry` on an empty stack atomically adopts the standalone draft as the stack root while enforcing `authorizeChangesetForAction(..., authz.ActionPropose)` on the adopted parent.
- **Materialize open changeset into fresh workspace (`gs init --changeset <id-or-handle>`) (`internal/cli/commands_workspace.go`, `workspace_init.go`, `hydrate_fetch.go`, `mount_ops_cmd.go`, `mount_run.go`)**: Added `--changeset <id-or-handle>` to `gs init` (supporting both standard checkouts and `--lazy`, inferring the slice when omitted, validating slice match when given, and rejecting submitted/abandoned changesets). Checks out the changeset's base commit (`receiveCheckoutAt` / `receiveCheckoutListingAt`), applies the effective edits through the changeset onto the working tree while keeping `.gs/base_snapshot.json` at the base commit, and records `ActiveStackID`, `CurrentChangesetID`, and `CurrentPatchsetID` in `.gs/state.json`.
- **Cross-stack reparenting in `gs move [cs] --onto <cs-in-other-stack>` (`service/changeset_stack.go`, `internal/postgres/stack_store.go`, `internal/storage/memory/stack_store.go`, `internal/cli/stack_edit.go`, `stack_reorder.go`)**: Extended `ReparentStackEntry` (preserving exact wire compatibility with zero `.proto` edits) to move a draft changeset and its draft subtree onto an open parent in another open stack on the same slice. Locks source and target stacks in lexicographical ID order to avoid deadlocks, migrates `changeset_stack_entries` using negative temporary `display_order`/`sibling_order` values to satisfy PostgreSQL and MySQL unique constraints, authorizes target stack attachment via `authorizeAddEntry`, closes an emptied source stack, restacks in the destination stack, and aligns local workspace base snapshots when moving onto a stack with a different `BaseCommitId`.
- **Tests & feature surfaces**: Added service tests (`service/stack_cross_stack_test.go`), memory store tests (`internal/storage/memory/stack_cross_stack_test.go`), and end-to-end CLI tests (`internal/cli/cross_workspace_stack_test.go`), and synced `web/src/routes/doc/cliReferenceData.ts`, `web/src/routes/doc/ConceptsDoc.tsx`, `docs/design/04_cli_design.md`, `docs/design/15_stacked_changesets.md`, `web/public/SKILL.md`, and `plugins/gitslice/skills/gitslice/SKILL.md`.

Verification:

```bash
gofmt -l internal/postgres/ internal/storage/memory/ service/ internal/cli/
go vet ./service ./internal/cli ./internal/postgres ./internal/storage/...
go test -count=1 ./service ./internal/cli ./internal/postgres ./internal/storage/...
go test -count=1 ./internal/cli -run "TestPublicCommandsAreDocumentedInCLIReference|TestSchema|TestPluginSkillMatchesPublicSkill"
go build ./cmd/...
for os in darwin windows; do CGO_ENABLED=0 GOOS=$os GOARCH=arm64 go build -o /dev/null ./cmd/gs || exit 1; done
gs validate --local
(cd web && pnpm install --frozen-lockfile && pnpm run build && TZ=UTC pnpm exec vitest run src/routes/DocPage.test.tsx src/routes/blog/renderPost.test.ts)
```


## 2026-12-04 — Ephemeral Task-Scoped Capability Leases (Path-Scoped & Quota-Capped API Keys)

Goal: Extend `gsk_` API keys (`gs auth keys create`) into ephemeral task-scoped capability leases with canonical write-path globs, changeset creation quotas, delegator attribution, child-key attenuation, and fail-closed write enforcement.

Decisions:

- **Dual SQL Migration (`0081_api_key_write_paths.sql`)**: Added matching PostgreSQL (`text[] NOT NULL DEFAULT '{}'`, `integer`, `text`) and MySQL/TiDB (`JSON`, `INT`, `VARCHAR(96)`) migrations extending `api_keys` with `write_path_globs`, `max_changesets`, `changesets_used`, and `delegator_subject_id`, keeping all queries portable across Postgres, MySQL 8, and TiDB via `sqldb` dialect helpers.
- **Protobuf & Auth Context (`proto/core/v1/auth.proto`, `internal/authctx`)**: Extended `ApiKey` (fields 14–17) and `CreateApiKeyRequest` (fields 9–10), regenerated Go/gRPC/Connect/ES stubs and server adapters, and carried `WritePathGlobs`, `MaxChangesets`, `ChangesetsUsed`, and `DelegatorSubjectID` on `authctx.Principal`. Treated path-scoped or quota-capped keys as restricted grants (`HasKeyGrant()`), blocking account-level non-read mutations and unrelated key revocations.
- **Sound Child-Key Attenuation & Shared Chain Quota (`internal/storage/api_key_paths.go`, `api_keys.go`)**: Validated canonical `doublestar` write-path globs (expanding single-slice-relative globs in `CreateApiKey` when unambiguous), enforced conservative segment-by-segment subset containment when minting child keys, capped child `max_changesets` at remaining parent quota (refusing exhausted parents), and atomically consumed/released `changesets_used` across the key and quota-capped ancestors in deterministic lock order so child keys cannot bypass parent quotas.
- **Fail-Closed Service Enforcement & CLI (`service/api_key_leases.go`, `internal/cli/auth_keys.go`)**: Enforced `max_changesets` atomically on `CreateChangeset`, `AddStackEntry`, `CopyPath`, and `MovePath` (refunding on creation failure); enforced `write_path_globs` on `UpdateChangeset` (both `Path` and `OldPath` for rename/copy), `CopyPath`, `MovePath` (including expanded `touchedPaths`), `SubmitChangeset`, and `SubmitStack`; blocked direct Git imports under write-leased keys. Added repeatable `--write-path` and `--max-changesets` flags to `gs auth keys create` and `WRITE PATHS` / `QUOTA` display in `gs auth keys list` and `--json`.

Verification:

```bash
gofmt -l internal/authctx internal/authz internal/storage internal/postgres service internal/cli
go test -count=1 ./internal/postgres -run TestPostgresAndMySQLMigrationsParity
go test -count=1 ./internal/authctx ./internal/authz ./internal/sqldb ./internal/storage/... ./service ./server ./internal/cli
go test -count=1 ./internal/cli -run "TestPublicCommandsAreDocumentedInCLIReference|TestSchema|TestPluginSkillMatchesPublicSkill"
go build ./cmd/...
for os in darwin windows; do CGO_ENABLED=0 GOOS=$os GOARCH=arm64 go build -o /dev/null ./cmd/gs || exit 1; done
(cd web && pnpm run build && TZ=UTC pnpm test)
gs validate --local
```

## 2026-12-04 — Language/Format-Aware Auto-Merge and Structured Conflict Hunks

Goal: Reduce false merge conflicts for concurrent Go, JSON, and YAML edits across server-side restack / `merge_on_submit` and client-side `gs sync`, and enrich remaining conflicts with bounded, symbol-aware structured conflict hunks across protobuf, CLI JSON output, and MCP.

Decisions:

- **Structured conflict hunk extraction (`core/diffutil/merge3.go`)**: Added `ConflictHunk` (`StartLine`, `EndLine`, `BaseStartLine`, `BaseEndLine`, `Base`, `Ours`, `Theirs`) and `Merge3WithHunks` while keeping `Merge3` byte-identical for existing callers.
- **Deterministic structured auto-merge (`internal/merge/`)**:
  - `ast_go.go`: Uses `go/parser` + `go/ast` + `go/format` to merge concurrent additions/removals in `import (...)` blocks (deduplicated and sorted) and concurrent additions of distinct top-level declarations (functions, methods, types, vars, consts) that collided at EOF or adjacent lines. Uses a two-stage strategy (AST import merge + line-merged body when body is clean, falling back to full top-level declaration merge), verifies every merged file via `go/format.Source` and `go/parser.ParseFile`, and fails safe on same-declaration edits, conflicting aliases, cgo, unattached inter-declaration comments, or syntax errors.
  - `json_yaml.go`: Performs ordered key-level 3-way merge on JSON objects (preserving key order and `json.Number` precision) and YAML mappings (`gopkg.in/yaml.v3` `*yaml.Node` trees), failing safe on same-key value conflicts, modify/delete clashes, duplicate keys, YAML anchors/aliases/merge keys, multi-document streams, or invalid syntax.
  - `hunks.go`: Enriches `diffutil.ConflictHunk` entries with enclosing symbol names via `internal/codesearch.ExtractSymbols` (paired with exact Go AST declaration end lines for `.go` files) and caps hunk count (`32`), per-side bytes (`4096`), and cumulative bytes per file (`32768`) on UTF-8 rune boundaries.
- **Consistent server + client wiring and `.gitslice/merge.yaml` precedence**:
  - Wired `merge.TryAutoMerge` and `merge.BuildProtoConflictHunks` into `service/restack_merge.go` (covering both `Restack` and `merge_on_submit`) and `internal/cli/workspace_sync_plan.go` (`gs sync`).
  - `.gitslice/merge.yaml` rules retain strict precedence: `regenerate` never runs line or structured auto-merge; explicit `union`, `newest`, and `ours` rules apply on line conflicts; `recheck` still requires configured checks on cleanly auto-merged files.
- **Proto, CLI JSON, and MCP surfaces**: Added `ConflictHunk` and `repeated ConflictHunk hunks = 11` on `PatchsetConflict` in `proto/core/v1/changeset.proto` (regenerated Go, Connect, server adapters, and `web/src/gen`, plus `web/src/api/types.ts` export; stored cleanly in existing JSON `conflicts` column with zero SQL migrations). Added `Hunks` to `workspace.Conflict`, exposed `conflicts` in `gs sync --json`, and surfaced `conflict_details` (preserving `conflicts` string list) in MCP `get_changeset`.

Verification:

```bash
make proto
go generate ./server
gofmt -l core/diffutil internal/merge internal/workspace service internal/cli internal/mcpserver
(cd core && go test -count=1 ./diffutil && go vet ./...)
go test -count=1 ./internal/merge/... ./internal/mergerules ./service ./server ./internal/cli ./internal/mcpserver
go build ./cmd/...
(cd web && pnpm install --frozen-lockfile && pnpm run build && TZ=UTC pnpm test)
gs validate --local
```

## 2026-12-04 — Schema & Config Structural Auto-Merge (Protobuf, TOML, JSONC, go.mod, HCL/Terraform)

Goal: Extend `internal/merge.TryAutoMerge` with pure-Go, zero-new-dependency, strictly fail-safe structural three-way auto-mergers for `.proto`, `.toml`, JSONC (`.jsonc`, `tsconfig*.json`, `jsconfig.json`, `.vscode/*.json`), `go.mod`, and HCL2/Terraform (`.tf`, `.hcl`, `.tfvars`) files.

Decisions:

- **Protobuf (`internal/merge/ast_proto.go`)**: Pure-Go lexer, structural parser, semantic validator, and 3-way merger covering `syntax`/`edition`, `package`, deduplicated canonically sorted `import`s, `option`, `service` (`rpc`), `message` (fields, `map<...>`, `oneof`, nested `message`/`enum`, `reserved`, `extensions`), and `enum` definitions. Enforces post-merge round-trip parsing and strict semantic validation: fails safe `(nil, false)` on any duplicate field or enum tag number (including across `oneof`s and concurrent additions under `allow_alias`), implementation-reserved tags (`19000..19999`), reused `reserved` tags or names, overlapping `reserved` ranges, top-level/nested symbol collisions, floating comments inside modified containers, or syntax errors.
- **TOML (`internal/merge/toml.go`)**: Pure-Go TOML v1.0 parser, semantic key-path tree validator, and section/key-level 3-way merger supporting `[table]`, `[a.b]`, dotted keys, recursive inline table merging (e.g. `Cargo.toml` dependency tables), arrays, multi-line strings, numbers, booleans, and RFC 3339 date-times while preserving section order and verbatim untouched sections. Fails safe on same-key value conflicts, delete/modify clashes, duplicate keys, cross-section dotted-key vs `[table]` collisions, conflicting `[[array.of.tables]]` edits, floating comments inside modified sections, or invalid TOML syntax.
- **JSONC (`internal/merge/jsonc.go`)**: Pure-Go JSONC lexer/parser and ordered object 3-way merger dispatched for `.jsonc`, `tsconfig.json`, `tsconfig.*.json`, `jsconfig.json`, and `.vscode/*.json` (while preserving strict RFC 8259 `mergeJSON` for standard `.json`). Preserves `//` and `/* */` comments, trailing commas, and exact number literals; fails safe on same-key or comment conflicts, detached floating comments inside modified objects, duplicate keys, or invalid syntax.
- **`go.mod` (`internal/merge/gomod.go`)**: Pure-Go `go.mod` structural merger handling `module`, `go`, `toolchain`, `godebug`, `require`, `exclude`, `replace`, `retract`, and `tool` directives across single-line and block forms, keeping `// indirect` annotations accurate and sorting canonically (direct then indirect `require` blocks). Fails safe on conflicting module versions/targets/header directives, delete/modify clashes, duplicate keys, floating comments, or invalid syntax.
- **HCL2 / Terraform (`internal/merge/hcl.go`)**: Pure-Go HCL2 lexer/parser handling `#`, `//`, `/* */` comments, quoted strings with nested `${...}`/`%{...}` template expressions and `$${`/`%%{` escapes, `<<EOF`/`<<-EOF` heredocs, and balanced `{}`, `[]`, `()` delimiters. Merges distinct top-level blocks (keyed by type + labels), distinct attributes inside matching `locals { ... }` blocks, and `.tfvars` attribute files; fails safe on overlapping edits to the same non-`locals` block, duplicate block labels or attributes, floating comments, or syntax errors.
- **Dispatch & Docs (`internal/merge/merge.go`, `docs/design/07_conflict_resolution.md`)**: Wired filename- and extension-based routing into `TryAutoMerge` with zero changes to `go.mod`/`go.sum`, maintaining `CGO_ENABLED=0` cross-compilation for `darwin/arm64` and `windows/arm64`.

Verification:

```bash
gofmt -l internal/merge
go vet ./internal/merge ./service ./internal/cli
go test -count=1 ./internal/merge/...
go test -count=1 ./internal/merge/... ./service ./internal/cli -run "TestWorkspaceSync|TestApplyWorkspaceSync|TestCmdGSBinaryDoesNotLinkServerStorageStack|TestExtractedCLILibrariesHaveNoCLIDependencies"
go build ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o /dev/null ./cmd/gs
/home/antigravity/.local/bin/gs validate --local
```

## 2026-12-05 — Rust, Java, C#, and C/C++ Structural Auto-Merge

Goal: Extend `internal/merge.TryAutoMerge` with 100% pure-Go, zero-dependency, fail-safe structural auto-mergers for Rust (`.rs`), Java (`.java`), C# (`.cs`), and C/C++ (`.c`, `.h`, `.cc`, `.cpp`, `.cxx`, `.hpp`, `.hh`, `.hxx`).

Decisions:

- **Shared ordered 3-way structural item merger (`internal/merge/ast_rust.go`)**: Added `mergeSystemsDecls` mirroring `mergeGoDecls`'s slot-based ordering, duplicate-key/symbol checks, reordering fail-safe, delete-vs-modify detection, and identical-addition deduplication, plus an optional `mergeSameKey` callback for recursive container member merging.
- **Rust (`internal/merge/ast_rust.go`, `ast_rust_test.go`)**: Built a pure-Go Rust lexer (nested `/* /* */ */` block comments, normal/byte/c/raw strings, char literals vs lifetimes, raw identifiers, inner/outer docs & attributes, balanced delimiters), Stage 1 `use`-tree merger (grouping/deduplicating `use path::{a, b};`, failing safe on `as`/local-name collisions, `*` glob conflicts, and `#[cfg(...)]`-attributed `use` overlaps), and Stage 2 top-level item merger (`fn`/`async`/`const`/`unsafe`/`extern`, `struct`, `enum`, `union`, `trait`, `type`, `const`, `static`, `mod`, canonical `impl [Trait for] Type`, `macro_rules!`, and fail-safe macro invocation conflict detection).
- **Java & C# (`internal/merge/ast_jvm_clr.go`, `ast_jvm_clr_test.go`)**: Built a pure-Go lexer handling Java text blocks `"""`, C# verbatim `@"..."`, interpolated `$"..."`/`$@"..."`, raw `"""..."""` strings, annotations/attributes, and C# preprocessor directives. Supports contiguous `import`/`import static` (Java) and `using`/`global using`/`using static` (C#) merging, file- and block-scoped C# namespaces, and recursive member-level merging inside matching classes/structs/records/interfaces/enums (keyed by JVM-erased `name(paramTypes)` in Java and CLR `name(paramTypes)` with normalized `ref`/`out`/`in` in C#). Strictly fails safe on `#if`/`#region` preprocessor directives inside modified blocks, ambiguous static initializers, same-member edits, or invalid syntax.
- **C / C++ (`internal/merge/ast_cpp.go`, `ast_cpp_test.go`)**: Built a pure-Go C/C++ lexer (including `R"delim(...)delim"` raw strings, C++14 digit separators, and `\` line continuations), single outer header guard unwrapping (`#ifndef`/`#define`...`#endif`, `#if !defined(...)`) and `#pragma once` preservation, Stage 1 `#include` merging (strictly failing safe when `#if`/`#ifdef`/`#ifndef`/`#else`/`#elif`/`#endif`/`#define`/`#undef`/`#pragma` appears inside the changed include block), and Stage 2 top-level + recursive `namespace`/`extern "C"` declaration merging (signature-keyed functions/prototypes, `struct`, `class`, `union`, `enum`, `using`, `typedef`).
- **Wiring & docs (`internal/merge/merge.go`, `docs/design/07_conflict_resolution.md`)**: Wired all four language families into `TryAutoMerge` with zero changes to `go.mod`/`go.sum`, preserving `CGO_ENABLED=0` cross-compilation for `darwin/arm64` and `windows/arm64`.

Verification:

```bash
gofmt -l internal/merge
go vet ./internal/merge ./service ./internal/cli
go test -count=1 ./internal/merge/...
go test -count=1 ./internal/merge/... ./service ./internal/cli -run "TestWorkspaceSync|TestApplyWorkspaceSync|TestCmdGSBinaryDoesNotLinkServerStorageStack|TestExtractedCLILibrariesHaveNoCLIDependencies"
go build ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o /dev/null ./cmd/gs
gs validate --local
```

## 2026-12-05 — TypeScript/JavaScript/TSX/JSX and Python Structural Auto-Merge

Goal: Extend `internal/merge.TryAutoMerge` with 100% pure-Go, zero-dependency, fail-safe structural auto-merge for TypeScript/JavaScript/TSX/JSX (`.ts`, `.tsx`, `.mts`, `.cts`, `.js`, `.jsx`, `.mjs`, `.cjs`) and Python (`.py`, `.pyi`).

Decisions:

- **TypeScript / JavaScript / TSX / JSX (`internal/merge/ast_tsjs.go`, named `ast_tsjs.go` rather than `ast_ts_js.go` because Go treats `*_js.go` as a `GOOS=js` filename build constraint)**:
  - Pure-Go lexer and structural top-level block parser handling single/double/backtick template strings with nested `${...}` interpolation, `//` and `/* */` comments, regex literals vs division, balanced `{}`/`()`/`[]`, JSX/TSX opening/closing tags and JSX text (preserving apostrophes/slashes inside JSX text and distinguishing TS generic arrow functions like `<T,>` / `<T extends X>`), TS object return types & generic brace constraints, and leading directives (`"use client"`, `'use strict'`).
  - Stage 1 merges concurrent `import` / `import type` / side-effect import blocks (deduplicating identical imports, merging distinct named specifiers `{ a, b }` from the same module, preserving side-effect order) and combines with line-merged body when clean.
  - Stage 2 merges concurrent additions/removals/edits of distinct top-level declarations (`export`, `export default`, `function`, `async function`, `class` with decorators, `interface`, `type`, `enum`/`const enum`, `const`/`let`/`var`) and barrel exports (`export { ... } from '...'`, `export * from '...'`), preserving attached JSDoc/leading comments and re-parsing the merged output.
  - Fails safe (`(nil, false)`) on same-declaration body edits, conflicting default/namespace/alias imports, comments inside edited import specifiers, unbalanced delimiters/JSX tags, interleaved imports, same-line multi-declarations, duplicate symbols, or floating inter-declaration comments/statements.
- **Python (`internal/merge/ast_python.go`)**:
  - Pure-Go indentation- and token-aware logical line parser handling single/double/triple-quoted/raw/f-strings (including PEP 701 nested quotes), `#` comments, explicit `\` continuations, parenthesized multiline imports/expressions, and module docstrings.
  - Stage 1 merges concurrent `import` / `from X import ...` blocks (including parenthesized multiline `from X import (...)`, relative imports, and dotted plain imports), always keeping `from __future__` first after any module docstring.
  - Stage 2 merges concurrent additions/removals/edits of distinct top-level `def`, `async def`, `class` (with attached `@decorator` stacks and leading comments), simple top-level assignments (`NAME = ...`, `NAME: T = ...`), and untouched `if __name__ == "__main__":` guards, re-parsing the merged output.
  - Fails safe on alias conflicts, `*` imports, interleaved executable statements, comments inside edited parenthesized imports, mixed tabs/spaces indentation, same-symbol edits, or concurrent edits to module-level control flow (`if`/`for`/`try`/`with`).
- **Wiring, Conflict Hunks, & Tests**: Wired both mergers in `internal/merge/merge.go` (alongside Tracks #1 and #2), added unit + real-repo smoke tests (`internal/merge/ast_tsjs_test.go`, `internal/merge/ast_python_test.go`), added Python enclosing-symbol hunk coverage in `internal/merge/hunks_test.go`, added end-to-end `merge_on_submit` integration coverage in `service/restack_merge_test.go`, and updated `docs/design/07_conflict_resolution.md`.

Verification:

```bash
gofmt -l internal/merge service
go vet ./internal/merge ./service ./internal/cli
go test -count=1 ./internal/merge/...
go test -count=1 ./service -run "TestMergeOnSubmit|TestRestackPopulatesStructuredConflictHunksWithSymbol"
go build ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o /dev/null ./cmd/gs
gs validate --local
```
## 2026-12-04 — Stack View Panel in Changeset Review (`StackStrip`) + Public `GetStack` Reads

Goal: Add a responsive stack view panel (`StackStrip`) to the changeset review page (`/cs/$id`) with first-class mobile ergonomics and public-slice read support.

Decisions:

- **Responsive `StackStrip` inside `HeaderCard` (`web/src/routes/changeset-detail/stackTree.ts`, `StackStrip.tsx`, `HeaderCard.tsx`, `ChangesetDetailPage.tsx`)**: Renders only when a stack has 2+ layers, reusing `stackQuery` entries already fetched on changeset detail. On mobile (`<1024px`), renders an always-visible compact summary bar (`Stack · 2 of 4`, restack status) with one-tap `Base (↑)` / `Next (↓)` navigation links (or a `N branches ▾` expander for branching parents) and starts collapsed to preserve diff viewport height; expanded mobile rows use 2-line `≥44px` touch targets with capped branch indentation (`max 3` levels on mobile, `5` on desktop) and bounded scroll (`max-h-72`) for deep stacks. On desktop (`≥1024px`), small stacks (`2–5` layers) start expanded via SSR-safe CSS classes (`hidden lg:block`) with zero React hydration mismatch and single-line rows.
- **Public slice stack reads (`service/changeset_stack.go`, `service/stack_service_test.go`, `web/src/routes/loaders/changesetDetailLoader.ts`)**: Switched `ChangesetStackService.GetStack` to `optionalSubject(ctx)` (matching `GetChangeset`) so signed-out visitors on public slices can view stack context while private slices remain strictly denied, and prefetched `stackQuery` in `changesetDetailLoader.ts`.

Verification:

```bash
gofmt -l service/changeset_stack.go service/stack_service_test.go
go vet ./service
go test -count=1 ./service -run TestGetStack
(cd web && pnpm run build && TZ=UTC pnpm exec vitest run src/routes/changeset-detail/StackStrip.test.tsx src/routes/ChangesetDetailPage.review.test.tsx src/routes/ChangesetDetailPage.diff.test.tsx src/routes/ChangesetDetailPage.linksAndConversation.test.tsx src/routes/changeset-detail/HeaderCard.test.tsx src/routes/routerChunks.test.ts src/routes/loaders/loaders.test.ts)
```

## 2026-12-05 — Per-Folder Merge Policies (`ast`, `line`, `fail`) in `.gitslice/merge.yaml`

Goal: Extend `.gitslice/merge.yaml` with per-folder and per-path merge strategies `ast`, `line`, and `fail` across protobuf schema/validation, server (`Restack`, `merge_on_submit`, `merge_rules_eval`), and local CLI (`gs sync`), while keeping all existing hot-file strategies (`union`, `newest`, `ours`, `recheck`, `regenerate[:<check>]`) backward-compatible.

Decisions:

- **Schema & Validation (`proto/config/v1/merge.proto`, `internal/mergerules/mergerules.go`, `internal/configvalidate/convert.go`)**:
  - Appended `MERGE_STRATEGY_AST = 6`, `MERGE_STRATEGY_LINE = 7`, and `MERGE_STRATEGY_FAIL = 8` to `MergeStrategy` without renumbering existing values; regenerated `proto/config/v1/merge.pb.go` and `web/src/routes/doc/configReferenceData.generated.ts`.
  - Allowed optional `recheck: [...]` and `recheck_on_base_change: true` on `ast`, `line`, and `fail` rules while keeping `command`/`check` restricted to `merge: regenerate`.
  - Tightened `File.MatchBaseChangeRecheck` to honor first-matching-rule-wins via `MatchRule`, and updated `service/merge_rules_eval.go` to check nearest `.gitslice/merge.yaml` ownership so subfolder overrides without `recheck_on_base_change` do not falsely trigger parent-folder hot-base blocks.
- **Server Enforcement (`service/restack_merge.go`, `service/submit_merge.go`, `service/merge_rules_eval.go`)**:
  - `fail`: refuses auto-merge whenever both sides modified a path (even disjoint edits), emitting `restack_manual` (with structured `ConflictHunk`s when overlapping) while keeping the patchset's copy unmodified and still allowing identical edits (`upstream.ContentHash == edit.ContentHash`). `merge_on_submit` returns an explicit `merge: fail` refusal directing the author to `gs sync`.
  - `line`: runs strict 3-way text merge only, skipping `internal/merge.TryAutoMerge`.
  - `ast`: runs 3-way line merge with `internal/merge.TryAutoMerge` fallback (same as implicit default) and triggers configured `recheck` checks and `recheck_on_base_change` rules cleanly.
- **CLI Enforcement (`internal/cli/workspace_sync_plan.go`, `internal/cli/sync_merge_rules.go`, `internal/cli/workspace_sync_cmd.go`)**:
  - Mirrored exact `fail` (`sync_manual` with structured `Hunks` when overlapping), `line` (skip `TryAutoMerge`), and `ast` (allow `TryAutoMerge` + record `recheck` paths/checks) semantics in `gs sync` and annotated manual/regenerate conflicts clearly in human-readable sync output.
- **Docs & Tests**: Added unit tests across `internal/mergerules`, `internal/configvalidate`, `service/restack_merge_test.go`, `service/hot_file_merge_rules_test.go`, and `internal/cli/workspace_sync_merge_test.go`, and synced `web/src/routes/doc/configExamples.ts`, `web/src/routes/doc/ConceptsDoc.tsx`, `docs/design/07_conflict_resolution.md`, and byte-identical `web/public/SKILL.md` / `plugins/gitslice/skills/gitslice/SKILL.md`.

Verification:

```bash
gofmt -l internal/mergerules internal/configvalidate service internal/cli
go vet ./...
go test -count=1 ./internal/mergerules ./internal/configvalidate ./internal/merge/... ./service ./server ./internal/cli
go test -count=1 ./internal/configvalidate -run TestSupportedConfigsAreDocumentedInWebDocs
go test -count=1 ./internal/cli -run "TestPublicCommandsAreDocumentedInCLIReference|TestSchema|TestPluginSkillMatchesPublicSkill"
go build ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/gs
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o /dev/null ./cmd/gs
(cd web && pnpm install --frozen-lockfile && pnpm run build && TZ=UTC pnpm exec vitest run --testTimeout=30000 src/routes/DocPage.test.tsx src/routes/blog/renderPost.test.ts)
gs validate --local
```
