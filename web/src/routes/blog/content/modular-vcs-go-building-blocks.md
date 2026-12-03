---
title: "Gitslice as Go Modules: Reusable Building Blocks for Your Own VCS"
dek: "We extracted Gitslice's VCS kernel into four standalone, Apache-2.0 Go modules — core, vfs, client, and client/fusefs — so any team building custom version control, versioned storage, or coding-agent workspaces can adopt just the layers they need."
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
imageAlt: "Gitslice's four reusable Go modules: core, vfs, client, and client/fusefs"
highlights:
  - 4 Standalone Go Modules
  - Parallel Landing & Blame
  - Lazy CoW Workspaces
---

More engineering teams and AI agent platforms are building specialized version control systems, versioned artifact stores, and sandboxed workspaces on top of Go. Almost every one of them ends up reimplementing the same hard foundation: content-addressed storage, immutable Merkle trees, 3-way line merges, move-aware commit history, line-level blame, local object caches, and copy-on-write lazy mounts.

Today we are exposing Gitslice's own foundation as **four standalone, Apache-2.0 Go modules** inside the Gitslice repository — with clean functional boundaries, plain Go interfaces, and no database, gRPC, or Protobuf lock-in.

```metrics
title: Modular VCS Building Blocks
items:
  - label: Core Primitives
    value: core
    detail: Merkle trees, 3-way merge, packed blobs
    accent: sky
  - label: Versioned FS
    value: vfs
    detail: Parallel landing, slices, history, blame
    accent: emerald
  - label: Workspace SDK
    value: client
    detail: 4-method Remote, cache, workspace, lazyfs
    accent: amber
  - label: FUSE Driver
    value: client/fusefs
    detail: Optional Linux/macOS FUSE mount adapter
    accent: violet
```

## 1. Functional Architecture

Instead of splitting every package into its own module, we organized the modules along three functional layers plus an optional FUSE adapter. Dependencies form a strict acyclic graph:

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

Notice two intentional boundaries:

- **`vfs` and `client` do not depend on each other.** A backend team embedding `vfs` inside a server never pulls in client workspace code or FUSE. A CLI or agent runner using `client` against a Rust, Java, or custom HTTP backend never pulls in `vfs`.
- **`client/fusefs` lives in its own module.** Any pure-Go tool using `client/workspace`, `client/cache`, or `client/lazyfs` in-process (including cross-platform sandboxes) avoids pulling in FUSE dependencies unless it opts in.

```compare
title: Which Module Should You Import?
columns: [Module, What It Provides, External Dependencies, Best Fit]
rows:
  - ["gitslice.io/gitslice/core", "Content IDs, path algebra, Myers diff & 3-way merge, objectstore (+ zstd packfiles), immutable Merkle treestore", "x/sync, golang-lru, zstd", "Custom storage engines, snapshot trees, diff/merge services"]
  - ["gitslice.io/gitslice/vfs", "Refs, immutable commits, optimistic parallel landing, path-scoped Views, move-aware Log, line-level Blame, in-memory store", "core + x/sync", "Custom VCS servers, versioned config/artifact stores, embedded sandboxes"]
  - ["gitslice.io/gitslice/client", "4-method Remote interface, shared disk object cache, sibling-batched fetcher, materialized Workspace, FUSE-free lazyfs", "core + x/sync + x/sys", "VCS CLIs, IDE integrations, multi-agent local workspace runners"]
  - ["gitslice.io/gitslice/client/fusefs", "FUSE filesystem server over client/lazyfs with on-demand blob fetching", "client + go-fuse/v2", "Instant lazy mounts of multi-gigabyte repositories"]
```

## 2. Example 1: Immutable Merkle Trees and 3-Way Merge (`core`)

`gitslice.io/gitslice/core` gives you the pure-Go storage, tree, and merge kernel with zero database or network assumptions. Every tree mutation writes only changed nodes and returns a deterministic root tree ID, so comparing two snapshots with `DiffTree` runs in `O(changed subtrees)` rather than scanning the entire repository.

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

If you want packfile-style compression over object storage, wrap any `objectstore.Store` with `packed.New(base, index)` — callers keep addressing logical keys while reads transparently issue byte-range requests and zstd-decompress on the fly.

## 3. Example 2: A Versioned File System with Parallel Landing, History, and Blame (`vfs`)

`gitslice.io/gitslice/vfs` adds the middle layer most teams need when building a VCS: mutable refs, an immutable commit graph, path-scoped views ("slices"), move-following history, line-level blame, and **optimistic parallel landing**.

When two writers commit against the same base commit:
- If they modify **different paths**, `vfs.FS.Commit` rebases the second writer onto the new head automatically.
- If they modify **different lines of the same file** and `AutoMerge: true` is set, `vfs` runs `diffutil.Merge3` and lands cleanly.
- If they modify **overlapping lines**, `Commit` returns a typed `*vfs.ConflictError` containing base, ours, theirs, and conflict markers.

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

	// Ready-to-run in-memory VFS (plug in your own MetaStore + ObjectStore in production).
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

	// Walk commit history across the rename.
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
title: Plugging in your own database and blob storage
body: "`vfs.Open(objects, meta)` needs only **3 methods** on `objectstore.Store` (`Put`, `Get`, `Delete`) and **6 methods** on `vfs.MetaStore` (`GetRef`, `CompareAndSwapRef`, `PutCommit`, `GetCommit`, `GetCommits`, `FileChanges`). Implement optional `BlameSnapshotStore` on your metadata store to cache blame snapshots across commits."
```

## 4. Example 3: Shared Local Workspaces and Lazy Mounts (`client` + `client/fusefs`)

On the client machine — whether you are building a developer CLI or orchestrating dozens of coding agents in parallel — `gitslice.io/gitslice/client` handles local caching, diffing, syncing, and copy-on-write lazy workspaces behind a 4-method `client.Remote` interface:

```go title=client/remote.go
type Remote interface {
	Head(ctx context.Context, view ViewRef) (commitID string, err error)
	ListManifest(ctx context.Context, view ViewRef, commitID string) (*lazyfs.Manifest, error)
	FetchBlobs(ctx context.Context, view ViewRef, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error)
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}
```

Once you wire those 4 methods to your backend (HTTP, gRPC, or even an in-process `*vfs.FS`), you get **three client capabilities immediately**:

### Materialized workspaces with shared caching and 3-way sync

Multiple workspaces on the same host share one content-addressed `cache.ObjectCache`, avoiding duplicate downloads:

```go title=examples/workspace_demo.go
sharedCache, _ := cache.New("/var/cache/my-vcs/objects")
view := client.ViewRef{Name: "acme/billing", Prefixes: []string{"/apps/billing"}}

// Check out two isolated workspaces sharing one local object cache.
wsA, _ := workspace.Init(ctx, "/tmp/agent-a", remote, sharedCache, view)
wsB, _ := workspace.Init(ctx, "/tmp/agent-b", remote, sharedCache, view)

// Inspect local edits, diff, sync with 3-way auto-merge, or commit back.
changes, _ := wsA.Status()
diffText, _ := wsA.Diff()
syncRes, _ := wsB.Sync(ctx, true) // autoMerge=true merges non-overlapping edits cleanly
commitRes, _ := wsA.Commit(ctx, "agent-a", "update billing", true)
```

### Lazy copy-on-write workspaces (FUSE-free or FUSE-mounted)

For large repositories where downloading every blob up front is too slow, combine `client/fetcher` (single-flight deduplication + sibling-directory batching) with `client/lazyfs`:

```go title=examples/lazy_demo.go
head, _ := remote.Head(ctx, view)
manifest, _ := remote.ListManifest(ctx, view, head)

// Fetch blobs only when opened, co-fetching small sibling files in the same directory.
blobFetcher := fetcher.New(sharedCache, manifest, func(
	ctx context.Context, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache,
) (int, int64, error) {
	return remote.FetchBlobs(ctx, view, commitID, entries, dst)
})

// Pure-Go two-layer CoW workspace (works in-process without FUSE).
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

To expose that same `lazyfs.FS` as a real directory for arbitrary tools, compilers, and shells, import `gitslice.io/gitslice/client/fusefs` and call `fusefs.Mount(mountDir, layer, blobFetcher, fusefs.Options{})` (see [Lazy Workspaces](/doc/lazy) for how Gitslice itself uses this layer in production).

## 5. Getting Started

All four modules live in the open-source Gitslice repository under the Apache-2.0 license:

```bash
go get gitslice.io/gitslice/core@latest
go get gitslice.io/gitslice/vfs@latest
go get gitslice.io/gitslice/client@latest
go get gitslice.io/gitslice/client/fusefs@latest   # optional FUSE mount adapter
```

If you want the full hosted or self-hosted experience — stacked changesets, server-enforced CI checks, folder policies, continuous GitHub mirroring, and the `gs` CLI — start with the [Quickstart](/doc/start) or browse the [Concepts guide](/doc/concepts). If you are building your own VCS or agent sandbox on top of these modules, open an issue or share feedback with `gs feedback` so we can keep the interfaces sharp as we move toward `v1.0`.
