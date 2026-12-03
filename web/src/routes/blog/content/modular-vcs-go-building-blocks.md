---
title: "Everyone Is Building a VCS. Save Your $5 Token Budget and Buy a Coffee."
dek: "One lab ditched Git at 30,000 merges/day, another rebuilt it for a petabyte a day, and a $1.2B seed startup built a VCS in week one. We split Gitslice's kernel into four Apache-2.0 Go modules so you can skip vibe-coding Merkle trees, blame, and FUSE mounts."
date: 2026-12-02
category: Architecture
tags: [Go Modules, Architecture, Open Source]
keywords:
  - Gitslice Go modules
  - build your own VCS in Go
  - Go versioned filesystem
  - immutable Merkle tree Go
  - 3-way merge Go library
  - lazy FUSE workspace Go
  - coding agent workspaces
imageAlt: "Everyone is building a VCS — Gitslice's four reusable Go modules let you save your $5 token budget and buy a coffee"
highlights:
  - "$1.2B Seed Round Optional"
  - 4 Standalone Go Modules
  - Parallel Landing + FUSE
---

In 2026, you can tell how serious an AI company is by how long it takes them to say *"forget it, we are writing our own version control system."*

- Have Codex pumping **nearly a petabyte of Git traffic a day** through your monorepo until reliability dips below 90%? You rip out the storage engine underneath `git push` and build **Pando**.
- Have Claude crank your daily merged changes from 2,500 to **30,000 a day** (and 25 million CI checkouts) until your Git mirror fleet begs for mercy? Seven engineers ditch Git in five months, build **Scion** — server-side merges, changesets instead of branches, bounded local caches — and then politely inform the rest of us that it is internal-only.
- Tired of autonomous background agents drowning human pull-request tabs? You launch **Origin**, an agent-first Git host baked straight into the editor.
- Just raised a modest **$1.2 billion seed round** with 43 people at Discovery Loop? Naturally, on Day 3 — right after picking a Slack theme and before the office chairs arrive — you write a brand-new VCS, distributed filesystem, and cluster scheduler from scratch so your recursive self-improvement loops never have to stare at `.git/index.lock`.

Meanwhile, the rest of us did *not* raise a $1.2 billion seed round. We have a laptop, a weekend, and a coding agent cheerfully incinerating our API credits.

Before you burn **$5 of token budget** prompting an agent to vibe-code an immutable Merkle tree, an off-by-one Myers diff, a 3-way merge engine, rename-following blame, a shared local object cache, and a FUSE filesystem that turns your laptop into a space heater at 2 a.m. — **keep the $5 and go buy yourself a decent coffee.** (Or, if you live in San Francisco, 60% of a decent coffee.)

We already suffered through all the edge cases so you do not have to. Today we are exposing Gitslice's own foundation as **four standalone, Apache-2.0 Go modules** with clean functional boundaries, plain Go interfaces, and zero database, gRPC, or Protobuf lock-in.

```metrics
title: What $0 (and Four Go Modules) Buys You
items:
  - label: Seed Round Required
    value: "$0"
    detail: "$1.2B below the current market rate"
    accent: emerald
  - label: Tokens Saved
    value: "$5+"
    detail: One pour-over (or 60% of an SF oat latte)
    accent: sky
  - label: Server Kernel
    value: core + vfs
    detail: Merkle trees, 3-way merge, parallel landing, blame
    accent: amber
  - label: Client + Mount
    value: client + fusefs
    detail: 4-method Remote, shared cache, lazy CoW mounts
    accent: violet
```

## 1. Functional Architecture (No Monolith Baggage)

Nothing screams *"reusable library"* quite like importing a VCS package and watching `go mod tidy` download half of AWS, a Postgres driver, a Markdown sanitizer, and a telemetry SDK just to hash a file. Nobody building a clean VCS wants that.

We split Gitslice's kernel along three functional layers plus an optional FUSE adapter, with a strictly acyclic dependency graph:

```mermaid
flowchart TB
  Product["Your VCS / Agent Platform (or Gitslice)"]
  VFS["gitslice.io/gitslice/vfs\nCommits · Parallel Landing · Views · Log · Blame"]
  Client["gitslice.io/gitslice/client\nRemote · Cache · Fetcher · Workspace · LazyFS"]
  Fuse["gitslice.io/gitslice/client/fusefs\nOptional FUSE Mount Adapter"]
  Core["gitslice.io/gitslice/core\nobjectid · paths · diffutil · objectstore · treestore"]

  Product --> VFS
  Product --> Client
  Product --> Fuse
  Fuse --> Client
  VFS --> Core
  Client --> Core
```

Two intentional boundaries keep your `go.mod` skinny:

- **`vfs` and `client` do not import each other.** Embedding `vfs` inside a backend server never pulls in workspace or FUSE code. Using `client` in a CLI or agent runner against a Rust, Python, or custom HTTP backend never pulls in `vfs`.
- **`client/fusefs` lives in its own module.** Any pure-Go tool using `client/workspace`, `client/cache`, or `client/lazyfs` in-process (including cross-platform sandboxes) avoids FUSE dependencies entirely unless it opts in.

```compare
title: Pick Your Layer (Skip the Rest)
columns: [Module, What You Do Not Have to Vibe-Code, External Dependencies, Best Fit]
rows:
  - ["gitslice.io/gitslice/core", "Content IDs, path algebra, Myers diff & 3-way merge, objectstore (+ zstd packfiles), immutable Merkle treestore", "x/sync, golang-lru, zstd", "Custom storage engines, snapshot trees, diff/merge services"]
  - ["gitslice.io/gitslice/vfs", "Refs, immutable commits, optimistic parallel landing, path-scoped Views, move-aware Log, line-level Blame, in-memory store", "core + x/sync", "Custom VCS servers, versioned artifact/config stores, embedded sandboxes"]
  - ["gitslice.io/gitslice/client", "4-method Remote interface, shared disk object cache, sibling-batched fetcher, materialized Workspace, FUSE-free lazyfs", "core + x/sync + x/sys", "VCS CLIs, IDE plugins, multi-agent local workspace runners"]
  - ["gitslice.io/gitslice/client/fusefs", "FUSE filesystem server over client/lazyfs with on-demand blob fetching", "client + go-fuse/v2", "Instant lazy mounts of multi-gigabyte repositories"]
```

## 2. Example 1: Merkle Trees and 3-Way Merge Without Off-by-One Tears (`core`)

Prompting an agent to implement Myers diff and a 3-way line merger from scratch is all fun and games until two agents edit adjacent lines of a file with no trailing newline and your *"clean merge"* quietly deletes a mutex unlock in production. Enjoy explaining that one in the postmortem.

`gitslice.io/gitslice/core` gives you the pure-Go primitives directly. Every tree mutation writes only changed nodes and returns a deterministic root tree ID, so comparing two snapshots with `DiffTree` runs in `O(changed subtrees)` instead of walking every file in your monorepo.

```go title=examples/core_demo.go
package main

import (
	"bytes"
	"context"
	"fmt"
	"log"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
)

func main() {
	ctx := context.Background()
	store, err := filesystem.New("./tmp-objects")
	if err != nil {
		log.Fatal(err)
	}
	trees := treestore.New(store)
	_ = trees.EnsureEmptyRoot(ctx)

	// 1. Store a blob and build an immutable Merkle tree snapshot.
	v1 := []byte("line 1\nline 2\nline 3\nline 4\n")
	h1 := objectid.RawContentHash(v1)
	_ = store.Put(ctx, objectstore.BlobKey(h1), bytes.NewReader(v1))

	root1, err := trees.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{{
		Op:   "upsert",
		Path: "/app/config.txt",
		File: &treestore.FileEntry{
			Path:        "/app/config.txt",
			BlobID:      h1,
			ContentHash: h1,
			Mode:        0o100644,
			Size:        int64(len(v1)),
		},
	}})
	if err != nil {
		log.Fatal(err)
	}

	// 2. Three-way merge concurrent edits to different lines of the same file.
	ours := []byte("line 1 (agent A)\nline 2\nline 3\nline 4\n")
	theirs := []byte("line 1\nline 2\nline 3\nline 4 (agent B)\n")
	merged, clean := diffutil.Merge3(v1, ours, theirs, "agent-a", "agent-b")
	fmt.Printf("root=%s clean=%v\n%s", root1[:18], clean, merged)
}
```

Need packfile compression over object storage? Wrap any `objectstore.Store` with `packed.New(base, index)` — callers keep using normal logical keys while reads issue byte-range requests and zstd-decompress transparently.

## 3. Example 2: The "Built a VCS on Day 3" Server Layer in 5 Lines (`vfs`)

If you squint at Scion, Pando, and every *"we built our own VCS in week one"* architecture post, they all converge on the exact same server-side wishlist: immutable snapshots, server-side merging so 50 agents do not play rebase roulette, path-scoped views so a billing agent cannot "helpfully refactor" authentication, move-aware commit history, and line-level blame.

That is also the exact point where a $5 token budget quietly mutates into $500 and a minor existential crisis.

`gitslice.io/gitslice/vfs` packages that entire middle layer behind plain Go structs:

- **Disjoint concurrent edits** automatically rebase onto the latest head and land with zero retries.
- **Same-file concurrent edits** run `diffutil.Merge3` when `AutoMerge: true` is set — clean merges land automatically, and genuine line collisions return a typed `*vfs.ConflictError` containing base, ours, theirs, and conflict markers.
- **Path-scoped `View` slices** strictly confine reads, diffs, history, blame, and writes to allowed path prefixes.
- **Move-aware `Log` and `Blame`** follow file renames backwards and preserve original author attribution line by line.

```go title=examples/vfs_demo.go
package main

import (
	"context"
	"fmt"
	"log"

	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/memory"
)

func main() {
	ctx := context.Background()

	// Ready-to-run in-memory VFS (swap in your own MetaStore + ObjectStore in production).
	fs, err := memory.Open()
	if err != nil {
		log.Fatal(err)
	}

	// Seed the repository.
	seed, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "seed billing service",
		Edits: []vfs.Edit{{
			Path:    "/apps/billing/calc.go",
			Content: []byte("package billing\n\nfunc Total() int {\n\treturn 10\n}\n"),
		}},
	})
	if err != nil {
		log.Fatal(err)
	}

	// Scope a View ("slice") so an agent can only read and write under /apps/billing.
	billing, err := fs.View("/apps/billing")
	if err != nil {
		log.Fatal(err)
	}

	// Move a file and edit a line in one atomic commit.
	if _, err := billing.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "bob",
		Message:      "rename calc.go to invoice.go and update return value",
		Edits: []vfs.Edit{{
			Path:     "/apps/billing/invoice.go",
			MoveFrom: "/apps/billing/calc.go",
			Content:  []byte("package billing\n\nfunc Total() int {\n\treturn 42\n}\n"),
		}},
	}); err != nil {
		log.Fatal(err)
	}

	// Walk commit history right across the rename.
	page, err := billing.Log(ctx, vfs.LogQuery{
		Path:        "/apps/billing/invoice.go",
		FollowMoves: true,
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, c := range page.Commits {
		fmt.Printf("%s  %-6s  %s\n", c.ID[:18], c.Author, c.Message)
	}

	// Compute line-level blame (credits lines 1-3 & 5 to alice, line 4 to bob).
	blameRes, err := billing.Blame(ctx, vfs.DefaultRef, "/apps/billing/invoice.go")
	if err != nil {
		log.Fatal(err)
	}
	for _, rg := range blameRes.Ranges {
		author := blameRes.Commits[rg.CommitID].Author
		fmt.Printf("lines %d..%d -> %s\n", rg.StartLine, rg.StartLine+rg.LineCount-1, author)
	}
}
```

```callout
type: tip
title: Bring your own database in 9 methods total
body: "`vfs.Open(objects, meta)` needs just **3 methods** on `objectstore.Store` (`Put`, `Get`, `Delete`) and **6 methods** on `vfs.MetaStore` (`GetRef`, `CompareAndSwapRef`, `PutCommit`, `GetCommit`, `GetCommits`, `FileChanges`). Implement the optional `BlameSnapshotStore` interface on your metadata store to cache blame snapshots across commits. Spend the rest of the afternoon drinking that coffee."
```

## 4. Example 3: Local Workspaces Without Negotiating With a Haunted FUSE Mount (`client` + `client/fusefs`)

Writing the server half of a VCS feels like noble systems engineering. Writing the local client half — deduplicating blob fetches across 40 concurrent agent sandboxes, 3-way merging on `sync`, and keeping a FUSE mount from turning into a zombie directory that ignores `umount` until you reboot — feels like negotiating with a haunted printer.

`gitslice.io/gitslice/client` decouples local workspaces from whatever transport protocol your server speaks behind a **4-method `client.Remote` interface**:

```go title=client/remote.go
type Remote interface {
	Head(ctx context.Context, view ViewRef) (commitID string, err error)
	ListManifest(ctx context.Context, view ViewRef, commitID string) (*lazyfs.Manifest, error)
	FetchBlobs(ctx context.Context, view ViewRef, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error)
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}
```

Wire those four methods to your gRPC server, HTTP API, or an in-process `*vfs.FS`, and you get both materialized and lazy workspaces right away:

### Materialized workspaces with shared caching and 3-way sync

```go title=examples/workspace_demo.go
sharedCache, _ := cache.New("/var/cache/my-vcs/objects")
view := client.ViewRef{Name: "acme/billing", Prefixes: []string{"/apps/billing"}}

// Two isolated agent workspaces sharing one content-addressed local cache.
wsA, _ := workspace.Init(ctx, "/tmp/agent-a", remote, sharedCache, view)
wsB, _ := workspace.Init(ctx, "/tmp/agent-b", remote, sharedCache, view)

// Status, unified diff, 3-way auto-merging sync, and parallel commit.
changes, _ := wsA.Status()
diffText, _ := wsA.Diff()
syncRes, _ := wsB.Sync(ctx, true) // merges non-overlapping remote + local edits cleanly
commitRes, _ := wsA.Commit(ctx, "agent-a", "update billing", true)
```

### Lazy copy-on-write workspaces (pure Go or FUSE-mounted)

When your monorepo is huge and downloading 25 GB into every agent sandbox is lighting money on fire, pair `client/fetcher` (single-flight deduplication + sibling-directory batching) with `client/lazyfs`:

```go title=examples/lazy_demo.go
head, _ := remote.Head(ctx, view)
manifest, _ := remote.ListManifest(ctx, view, head)

// Fetch blobs only on first open, co-fetching small sibling files in the same directory.
blobFetcher := fetcher.New(sharedCache, manifest, func(
	ctx context.Context, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache,
) (int, int64, error) {
	return remote.FetchBlobs(ctx, view, commitID, entries, dst)
})

// Two-layer CoW workspace (works purely in-process with zero FUSE dependency).
layer, err := lazyfs.Open("/tmp/agent-lazy-state", manifest, blobFetcher, lazyfs.Options{})
if err != nil {
	log.Fatal(err)
}
defer layer.Close()

// Reads fetch on demand; writes stay in the local overlay layer until Commit.
data, _ := layer.ReadFile(ctx, "/apps/billing/invoice.go")
_ = layer.WriteFile("/apps/billing/tax.go", []byte("package billing\n"), lazyfs.ModeFile)
localEdits, _ := layer.Edits()
```

When you want arbitrary compilers, shells, and coding agents to browse that `lazyfs.FS` as a real directory, import `gitslice.io/gitslice/client/fusefs` and call `fusefs.Mount(mountDir, layer, blobFetcher, fusefs.Options{})` (see [Lazy Workspaces](/doc/lazy) for how Gitslice runs this in production).

## 5. Keep the $5, Grab the Modules

All four modules are open-source under the Apache-2.0 license:

```bash
go get gitslice.io/gitslice/core@latest
go get gitslice.io/gitslice/vfs@latest
go get gitslice.io/gitslice/client@latest
go get gitslice.io/gitslice/client/fusefs@latest   # optional FUSE mount adapter
```

So whether you just raised $1.2 billion and need a VCS before your office chairs arrive, you are watching autonomous agents turn `.git/index.lock` into a battle royale, or you simply woke up today convinced you can beat Linus Torvalds before lunch: let us handle the boring, gnarly VCS plumbing, build the part that actually makes your product special, and go buy yourself a good coffee with the tokens you just saved.

And if you would rather not build a VCS at all — and just want parallel landing, stacked changesets, server-enforced CI checks, lazy mounts, and live GitHub mirroring out of the box — start with the [Gitslice Quickstart](/doc/start) or read the [Concepts guide](/doc/concepts).
