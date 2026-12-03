---
title: "Building Your Own VCS? Save Your $5 Token Budget and Buy a Coffee Instead"
dek: "Everyone from Anthropic, OpenAI, and Cursor to Jeff Dean is building a new version control system right now. We extracted Gitslice's VCS kernel into four Apache-2.0 Go modules — core, vfs, client, and client/fusefs — so you can skip vibe-coding Myers diff and FUSE mounts from scratch."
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
imageAlt: "Gitslice's four reusable Go modules: save your $5 token budget and buy a coffee instead"
highlights:
  - Save Your $5 Token Budget
  - 4 Standalone Go Modules
  - Parallel Landing + FUSE
---

Look around the software industry right now. Anthropic is thinking beyond Git. OpenAI is building agent-scale code infrastructure. Cursor is reinventing how workspaces work. Jeff Dean is casually sketching next-generation version control ideas. And at least three people in your group chat started a weekend repo called `git2` last Sunday.

Apparently, writing your own version control system is the new writing your own JavaScript framework.

We love it — Git was designed in 2005 for humans emailing patches, not 2,000 coding agents mutating a monorepo at once. But before you fire up your coding agent and burn **$5 of API tokens** asking it to vibe-code an immutable Merkle tree, an off-by-one Myers diff, a 3-way merge engine, move-aware blame, a shared local blob cache, and a FUSE filesystem that silently deadlocks your laptop at 1:47 a.m. — **please keep the $5 and go buy yourself a decent coffee instead.**

We already suffered through all the edge cases so you do not have to. Today we are exposing Gitslice's own foundation as **four standalone, Apache-2.0 Go modules** with clean functional boundaries, plain Go interfaces, and zero database, gRPC, or Protobuf lock-in.

```metrics
title: What $0 (and Four Go Modules) Buys You
items:
  - label: Tokens Saved
    value: "$5+"
    detail: Enough for an oat latte (or one nice pour-over)
    accent: emerald
  - label: Core Primitives
    value: core
    detail: Merkle trees, 3-way merge, zstd packfiles
    accent: sky
  - label: Versioned FS
    value: vfs
    detail: Parallel landing, slices, history, blame
    accent: amber
  - label: Workspace + FUSE
    value: client
    detail: 4-method Remote, cache, lazyfs, optional fusefs
    accent: violet
```

## 1. Functional Architecture (No Monolith Baggage)

The usual trap when open-sourcing internal infrastructure is telling people *"just import our giant server module!"* — which immediately drags in AWS SDKs, database drivers, CLI frameworks, and 140 transitive dependencies into their `go.mod`. Nobody building a clean VCS wants that.

Instead, we split the kernel along three functional layers plus an optional FUSE adapter, with a strictly acyclic dependency graph:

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

Asking an LLM to write Myers diff and a 3-way line merger from scratch is a rite of passage — right up until a file ends without a trailing newline, or two agents edit adjacent lines and silently drop a closing brace in production.

`gitslice.io/gitslice/core` gives you the battle-tested pure-Go primitives directly. Every tree mutation writes only changed nodes and returns a deterministic root tree ID, so comparing two snapshots with `DiffTree` runs in `O(changed subtrees)` instead of walking every file in your monorepo.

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

## 3. Example 2: A Full Versioned File System in 5 Lines (`vfs`)

Every custom VCS eventually hits the same wall: *"Okay, we have blobs and trees, now we need refs, atomic commits, path-scoped permissions, parallel landing when 50 agents push at the same second, commit logs that survive file renames, and line-level blame."* That's usually where the $5 token budget quietly becomes $500 and a month of debugging.

`gitslice.io/gitslice/vfs` packages that entire middle layer behind plain Go structs:

- **Disjoint concurrent edits** automatically rebase onto the latest head and land with zero retries.
- **Same-file concurrent edits** run `diffutil.Merge3` when `AutoMerge: true` is enabled — clean merges land automatically, and genuine line collisions return a typed `*vfs.ConflictError` with base, ours, theirs, and conflict markers.
- **Path-scoped `View` slices** strictly confine reads, diffs, history, blame, and writes to allowed path prefixes (so an agent working on `/apps/billing` cannot accidentally rewrite `/apps/auth`).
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
body: "`vfs.Open(objects, meta)` needs just **3 methods** on `objectstore.Store` (`Put`, `Get`, `Delete`) and **6 methods** on `vfs.MetaStore` (`GetRef`, `CompareAndSwapRef`, `PutCommit`, `GetCommit`, `GetCommits`, `FileChanges`). Implement the optional `BlameSnapshotStore` interface on your metadata store to cache blame snapshots across commits. That is it — spend the saved afternoon drinking that coffee."
```

## 4. Example 3: Workspaces and Lazy Mounts Without Fighting `fusermount3` (`client` + `client/fusefs`)

Building the server side of a VCS is fun. Building the local client side — keeping a shared content-addressed cache across 40 concurrent agent workspaces, avoiding re-downloading unchanged files, 3-way merging on `sync`, and serving a 100 GiB repo lazily over FUSE without wedge bugs — is where enthusiasm goes to die.

`gitslice.io/gitslice/client` decouples local workspaces from whatever transport protocol your server speaks behind a **4-method `client.Remote` interface**:

```go title=client/remote.go
type Remote interface {
	Head(ctx context.Context, view ViewRef) (commitID string, err error)
	ListManifest(ctx context.Context, view ViewRef, commitID string) (*lazyfs.Manifest, error)
	FetchBlobs(ctx context.Context, view ViewRef, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error)
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}
```

Wire those four methods to your gRPC server, HTTP API, or even an in-process `*vfs.FS`, and you get both materialized and lazy workspaces immediately:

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

When your repository is huge and cloning everything upfront burns both disk and wall-clock time, pair `client/fetcher` (single-flight deduplication + sibling-directory batching) with `client/lazyfs`:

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

So whether you are Anthropic, OpenAI, Cursor, Jeff Dean, or an engineer who woke up today convinced you can replace Git before lunch: take the boring, hard VCS plumbing off our hands, build the actually interesting part of your product, and go buy yourself a good cup of coffee with the tokens you just saved.

And if you would rather not build a VCS at all — and just want parallel landing, stacked changesets, server-enforced CI checks, lazy mounts, and live GitHub mirroring out of the box — start with the [Gitslice Quickstart](/doc/start) or read the [Concepts guide](/doc/concepts).
