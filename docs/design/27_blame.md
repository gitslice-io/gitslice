# Blame

Agents (and people) ask "who changed this line, in which change, and why?"
when debugging, reverting or reviewing. `BlameFile` answers it through the
API, without a checkout, as path history (`ListCommits` with a path) already
does for whole files.

## API

`RepositoryService.BlameFile(path, slice?, ref_name?)` returns, for the file
at the head of the target ref:

- `commit_id`, `path`, `line_count`;
- `ranges`: runs of lines (1-based `start_line`, `line_count`) and the commit
  that last changed them, covering every line in order;
- `commits`: each commit named, with author, message, time and the changeset
  that landed it (`changeset_id`), so a line leads to its review;
- `truncated`: the walk stopped before the file's first commit.

Authorization is ReadFile's: through the slice when one is given (the file
must be in it), else the path read rule (account members, or a signed-in
reader of a slice that includes it). Binary files are refused, and files over
4 MiB are too large.

## Architecture

The blame engine lives in `gitslice.io/gitslice/vfs/blame` (`vfs/blame/blame.go`),
providing a single backwards, early-terminating `Engine` with zero-allocation
byte-line hashing (`hash/maphash` + `diffutil.MatchHashes`), RLE snapshot reuse
(`Range`, `CompressRanges`, `ExpandRanges`), bounded concurrent blob prefetching,
move detection (`MovedFrom`, `PrioritizeMoveCandidates`), `CanReadPath` redaction,
and `Trace` instrumentation.
`server/internal/blame` (`engine.go`, `warmer.go`) is a thin server adapter
bridging `storage.RepositoryStore` (including history-index step planning) and
`storage.BlameStore` (converting RLE `[]Range` snapshots to/from persisted flat
owner slices with zero schema migration) to `vfs/blame.Engine`, plus the
lease-coordinated background `Warmer`.

## How it is computed

Blame tracks each line of the HEAD file backwards through history: matched lines
continue walking to the parent version while unmatched lines are immediately
attributed to the current commit, and the walk stops as soon as every HEAD line
is resolved or a readable snapshot is hit. Blames are stored as **snapshots**
(`blame_snapshots` holds lightweight commit/path metadata in SQL while
offloading the gzipped JSON payload of the version's content hash and line-owner
runs to `ObjectStore` via `object_key`), so a blame only walks back as far as
the newest version with a snapshot. It is derived data, as Scion calls it:
computed on demand, stored, and safe to delete.

1. Read the head's file entry (no content yet) and check for an O(1) warm
   snapshot hit at HEAD or at the newest indexed commit touching the file.
2. List the file's history newest first in pages, the same commits
   `gs log -- <path>` lists (following moves through file identity). History is
   indexed shortly after a commit lands, so when the head's file is not the
   version the newest listed commit left, walk the main line back from the head
   for the commits that changed the file and are not listed yet (at most 100
   steps).
3. Walk backwards commit by commit with only two file blobs in memory at a time,
   prefetching upcoming parent blobs up to 8 at a time ahead of the walk (not
   past a commit with a snapshot or file creation). Hash lines directly from raw
   `[]byte` into `[]uint64` (zero `[]byte -> string` allocation) and match
   parent vs. current lines via `diffutil.MatchHashes` (Myers' algorithm after
   trimming common prefix/suffix, with an O(N) disjoint-rewrite fast path,
   bounded at 4096 edits per step, and exact byte verification on matched
   hashes).
   - Lines that do not match the parent version are credited to the current
     commit immediately and removed from the unresolved count.
   - **Early termination:** stop immediately when `unresolved == 0`, when a
     readable snapshot matches the current version's content hash and line count
     (filling only still-unresolved HEAD lines from the snapshot), or at file
     creation (no file in parent and no readable move source).
   - When a file is absent in the commit's first parent, check the commit's
     changed paths (capped and prioritized via `PrioritizeMoveCandidates`) for a
     deleted file in the parent sharing the most lines (resolving exact hash
     moves with zero blob reads), stopping with redaction if the source path is
     unreadable to the caller.
4. Store the result as the snapshot of the newest version (skipping snapshots
   when history listing had not caught up with the head or when a move source
   was redacted).

The walk stops at 500 commits; what is older is credited to the oldest commit
read, and `truncated` is set (and kept by snapshots built on it).

Cost: a warm unchanged file reads no file content at all; a recently rewritten
file stops as soon as all HEAD lines are attributed (even if the file has
hundreds of older commits); and a cold deep walk prefetches blobs concurrently
while keeping only 2 blobs in memory. Tree nodes are kept in the server's object
cache, so the directories a path shares with earlier versions are read once. Measured with
30 ms of object-storage latency and a cold cache, on a 3,000-line file with
60 versions:

| Blame | Before snapshots | Snapshots | Snapshots, parallel reads, cached trees |
|---|---|---|---|
| First | 7.6 s | 7.6 s | 0.95 s |
| Again | 7.6 s | 56 ms | 57 ms |
| After one more change | 7.6 s | 233 ms | 213 ms |

### Query & Tree-Read Optimizations

In production (where remote storage round trips dominate), naive walks hit
several latency cliffs that the walker avoids:

- **Move search.** When the walk reaches the commit that created the file,
  it asks whether the file was moved from one of the paths that commit
  changed, one lookup after another. A commit that created 158 files costs 158
  lookups, 6-13 s, to find that nothing was moved. The lookups now run 16 at a
  time, in the parent first (a file the parent does not have cannot be where
  this one came from), so most candidates cost one lookup, and content is read
  only for a candidate that was deleted by the commit.
- **Commits named by a snapshot.** A stored blame names every commit that owns
  a line, and each was read with its own query: 164 for the execution log. One
  query reads them all (`RepositoryStore.GetCommits`).
- **The floor.** A repeat blame cost 0.7-0.9 s of about 15 sequential queries.
  The head and the history filters are now read together, and the three lookups
  that decorate commits (Git import, changeset, author names) run together.
- **Concurrency bounds & deduplication.** Cold blame walks acquire a slot from a
  server-wide 8-slot semaphore (`globalBlameWalkConcurrency = 8` in
  `server/internal/blame/engine.go`) only after a fast-path snapshot cache miss,
  respecting caller context cancellation. Concurrent identical `BlameFile`
  requests coalesce through `RepositoryService.blameFlight` (`singleflight.Group`
  in `server/service/blame.go`) so thundering herds compute the walk once.

A blame logs one `blame` line with the time of each stage and what it did
(`entry_lookups`, `blob_reads`, `move_candidates`, `index_steps`, `tree_steps`,
`walked_commits`, `steps`, `snapshot_hit`), which is how the next slow one is
found.

**Avoiding cold tree traversals.** Even with batched lookups, reading a file at
an old commit costs one object-storage read per directory level because each
commit has its own tree nodes. A walk across 30 versions would otherwise need
two rounds of 16 cold tree traversals.

**Planning from the history index** (`server/internal/blame/engine.go`). The index
already records, for each commit and file, the content hash the file had after
it, and where it came from when it moved (`commit_entity_changes`). A step is
now planned from it when it is certain: the commit has one recorded change at
the file's path leaving the content the walk is tracking, and the version
before it is what the file had after the nearest older listed commit that
changed it. The walk then reads only that content, by hash, several at a time
ahead of itself, and no tree. A file added in the commit is created, with no
search for a move. Anything the index cannot settle (a commit it has not
reached, a directory move, a deletion, a copy, a listed commit with no recorded
change to the file) is read from the tree as before. A test compares both
routes on a history with edits, a move and edits after it: the same blame, with
3 entry lookups from the index against 16 from trees.

**A guess is not stored.** A walk that ran out of listed history before the
file's creation, with no stored blame and under the commit limit, credited
everything older to the oldest commit it read, and stored that. History is
indexed shortly after a landing, so a blame in that window stored a wrong
answer that every later blame reused. Truncated guesses are no longer stored
(the response still says `truncated`).

**Warming** (`server/internal/blame/warmer.go`). The server watches the default ref and,
every few seconds after it moves, blames the files the new commits changed
(at most 60 a round, files up to 1 MiB, four at a time) and stores the
snapshots, so the first person to open one pays a diff, not a walk. A file
whose history is not indexed yet (the walk would only guess) is tried again a
few seconds later, up to four times. `GITSLICE_DISABLE_BLAME_WARMER=1` turns
it off. It starts from the head at startup, so a restart does not warm the
past: files already in the repository warm when they change or when someone
first opens them.

Not yet: blame at an older commit, and ignoring whitespace-only changes.

## CLI

```bash
gs blame <path>                 # commit, changeset, author, date, line
gs blame <path> --lines 10,20   # just those lines (shorthand: -L 10,20)
gs blame <path> --json          # ranges and commits
```

Paths are workspace-relative inside a workspace, or account-rooted depot paths
(`//account/...`, with single-slash `/account/...` accepted as an alias). Inside
a workspace the read goes through its slice; `--slice` picks another.
