---
title: "100 Agent Workspaces on One Laptop Without FUSE: Copy-on-Write Hydration in Gitslice"
dek: "Every coding agent worktree copies your repository again until a laptop SSD runs dry. Gitslice now uses APFS clonefile and Linux reflinks plus shared binary metadata to cut disk use by up to 97% — no FUSE required."
date: 2026-12-03
category: Performance
tags:
  - Performance
  - Workspaces
  - Benchmarks
keywords:
  - copy-on-write workspaces
  - APFS clonefile
  - Linux FICLONE reflink
  - coding agent worktrees
  - macOS workspaces without FUSE
  - monorepo disk usage
  - Gitslice benchmarks
  - Linux kernel checkout benchmark
imageAlt: "Copy-on-write workspaces in Gitslice: 97% less disk, 5.2x faster spin-up on the Linux kernel, and zero FUSE required"
highlights:
  - 97% Less Disk
  - Zero FUSE / No Reboot
  - 5.2x Faster Spin-Up
---

When a team starts running five, twenty, or a hundred coding agents in parallel on a 70,000-to-100,000-file repository, the first thing that breaks is often not your merge queue — it is the laptop SSD.

Each traditional worktree writes another full copy of every tracked file. On a 1.9 GiB repository like the Linux kernel, ten parallel agent workspaces burn nearly 19 GiB of disk; a hundred workspaces eat a 256 GiB drive before a single build cache is created. [Lazy workspaces](/doc/lazy) solve this by fetching files on demand over FUSE, but on managed corporate MacBooks, installing macFUSE — with its system extension approval and reboot — is frequently a non-starter.

Today, standard `gs init`, `gs sync`, and `gs workspace hydrate` workspaces automatically use **copy-on-write (CoW) reflinks** from your shared local cache plus **CoW-shared binary workspace metadata**. Every agent gets an isolated, writable, native local directory with zero kernel extensions, zero reboots, and no FUSE layer in front of your compiler.

```metrics
title: Measured on 97,390 Linux Kernel Files (XFS reflink)
items:
  - label: Disk per Workspace
    value: "46–55 MiB"
    detail: Down from 1,586 MiB (97% less disk)
    accent: emerald
  - label: Workspace Spin-Up
    value: "9.6 s"
    detail: Down from 50.4 s (5.2x faster)
    accent: sky
  - label: Unique .gs Metadata
    value: "896 KiB"
    detail: Down from 47.3 MiB of JSON (53x smaller)
    accent: violet
  - label: gs status Latency
    value: "1.28 s"
    detail: Down from 3.25 s (2.5x faster)
    accent: amber
```

## 1. How copy-on-write workspaces work

Every Gitslice workspace on your machine already shares a single content-addressed local object cache. Previously, creating a new workspace read each cached file into memory and wrote a separate byte-for-byte copy into the workspace directory.

Now, `gs` clones files straight from the shared local cache using native filesystem reflinks:

- **macOS (APFS):** Uses `clonefile(2)` natively — built into stock macOS with no macFUSE, no kernel extension, and no reboot.
- **Linux (XFS with `reflink=1`, Btrfs, bcachefs):** Uses the `FICLONE` ioctl.
- **Other filesystems (ext4, tmpfs, cross-device mounts, Windows):** Detects unsupported filesystems on the first file and falls back automatically to fast kernel/streamed copies with zero configuration.

```mermaid
flowchart LR
  Cache["Shared Local Cache\nOne copy of every file + base snapshot\n(read-only, content-addressed)"]
  W1["Agent Workspace 1\nCoW reflinks · own inodes"]
  W2["Agent Workspace 2\nCoW reflinks · own inodes"]
  WN["Agent Workspace N\nCoW reflinks · own inodes"]

  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> W1
  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> W2
  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> WN
```

Every cloned file has its own inode and writable permissions (`0644` or `0755`), **never a hardlink**. When an agent edits a file in Workspace 1, the filesystem allocates new blocks only for the modified file. The shared cache and every other workspace remain untouched.

## 2. Cutting the hidden tax: per-workspace metadata

Once file data was deduplicated with reflinks, something surprising showed up in our first Linux kernel benchmark: 97,390 files of source code dropped from **1,586 MiB** per workspace to **93 MiB**, and roughly half of that remaining 93 MiB was not even filesystem inodes — it was **47.3 MiB of plain JSON metadata** inside `.gs/` (`base_snapshot.json` and `stat_cache.json`).

We eliminated that overhead in two steps:

1. **CoW-shared binary base snapshots (`.gs/base_snapshot.bin`):** Instead of serializing every workspace's base tree into ~28 MiB of JSON, `gs` writes a compact zstd-compressed, prefix-coded binary snapshot once into the shared cache and CoW-clones it into each workspace at the same slice and commit. For 97,390 files, the snapshot shrinks from **28 MiB to 4.2 MiB** — and workspaces 2 through 100 share those exact extents (**0 extra data blocks** and zero re-encoding).
2. **Base-elided binary stat cache (`.gs/stat_cache.bin`):** Right after `gs init` — and for 99.9% of files during day-to-day work — a file's content hash matches its base snapshot entry. The binary stat cache stores sorted prefix-coded paths, sizes, and delta-encoded modification times, omitting redundant 32-byte hashes whenever they match the base snapshot. For 97,390 Linux kernel files, the per-workspace stat cache drops from **19 MiB to 896 KiB** (**21x smaller**).

Existing workspaces with legacy JSON metadata continue to work seamlessly and upgrade automatically on their next sync or scan.

## 3. Benchmarks on real repositories

Synthetic random-byte fixtures hide directory structure, path prefix compression, and real file-size distributions. We ran every measurement below on a loopback **XFS (`reflink=1`)** volume with `sync` and `df --output=used` measuring actual allocated filesystem blocks (not apparent `du` sizes), against two real repositories:

1. **`gitslice/gitslice`** — 2,142 files (~25 MiB per checkout), 20 warm workspaces.
2. **`sandbox/linux`** (a real shallow import of `torvalds/linux`) — **97,390 files** (~1.9 GiB per checkout), 3 and 10 warm workspaces.

```bar-chart
title: Actual Disk Added for 3 Full Linux Kernel Workspaces (97,390 Files Each)
subtitle: Measured via df allocated blocks on XFS (reflink=1); lower is better
unit: MiB
scale: linear
items:
  - label: Standard full copy (before)
    value: 4759
    display: "4,759 MiB (1,586 MiB / ws)"
    note: 3x full data copies + 3x 47.3 MiB JSON metadata
  - label: CoW reflinks + JSON metadata
    value: 280
    display: "280 MiB (93 MiB / ws)"
    note: 94.1% less disk; metadata still ~47 MiB / ws
  - label: CoW reflinks + shared binary metadata
    value: 140
    display: "140 MiB (46 MiB / ws)"
    highlight: true
    note: "97.1% less disk (34x smaller) — mostly raw XFS inodes"
```

```bar-chart
title: Warm Workspace Spin-Up Time on the Linux Kernel (97,390 Files)
subtitle: Average wall-clock time per gs init sandbox/linux workspace; lower is better
unit: s
scale: linear
items:
  - label: Standard full copy (before)
    value: 50.4
    display: "50.4 s / workspace"
    note: Serial copy, full re-hash, 47 MiB JSON write
  - label: CoW reflinks + shared binary metadata
    value: 9.6
    display: "9.6 s / workspace"
    highlight: true
    note: "5.2x faster — parallel CoW + shared snapshot clone"
```

Here is the full side-by-side breakdown across both repositories:

```compare
title: Real-Repository Benchmark Summary (XFS reflink=1)
columns: [Workload, Metric, Before (Standard Copy), After (CoW + Binary Meta), Improvement]
rows:
  - ["gitslice/gitslice (2,142 files, 20 ws)", "Actual disk added", "498 MiB (24.9 MiB/ws)", "26 MiB (1.3 MiB/ws)", "19x smaller (95% less)"]
  - ["gitslice/gitslice (2,142 files, 20 ws)", "Avg spin-up / workspace", "664 ms", "196 ms", "3.4x faster"]
  - ["gitslice/gitslice (2,142 files)", "gs status", "73 ms", "39 ms", "1.9x faster"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Actual disk added", "4,759 MiB (1,586 MiB/ws)", "140 MiB (46 MiB/ws)", "34x smaller (97% less)"]
  - ["sandbox/linux (97,390 files, 10 ws)", "Actual disk added (19 GiB apparent)", "~15,860 MiB est.", "548 MiB (54.8 MiB/ws)", "29x smaller (96.5% less)"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Avg spin-up / workspace", "50.4 s", "9.6 s", "5.2x faster"]
  - ["sandbox/linux (97,390 files)", "Unique .gs metadata / ws", "47.3 MiB", "896 KiB (+ 0 B shared snapshot)", "53x smaller"]
  - ["sandbox/linux (97,390 files)", "gs status", "3.25 s", "1.28 s", "2.5x faster"]
```

```callout
type: benchmark
title: What 100 Full Linux Kernel Workspaces Cost
body: "Ten full Linux workspaces (973,900 files, **19 GiB** apparent size) consumed just **548 MiB** of additional disk beyond the single **1.9 GiB** shared cache. Extrapolated to **100 full Linux workspaces** (190 GiB apparent), total disk usage stays around **7.4 GiB** instead of **~160 GiB** — with native local filesystem reads for every build."
```

We verified kernel-level extent sharing directly with `filefrag -v`: both checked-out source files (such as `sandbox/linux/MAINTAINERS`) and `.gs/base_snapshot.bin` carry the `shared` extent flag across workspaces, and appending to a file in Workspace 1 left the identical file in Workspace 2 bit-for-bit unchanged.

## 4. CoW workspaces vs. lazy FUSE mounts

You now have two complementary workspace modes depending on your machine and repo size:

```compare
title: Choosing Between CoW Workspaces and Lazy Mounts
columns: [Capability, Standard Workspace (CoW), Lazy Workspace (gs init --lazy)]
rows:
  - ["macOS setup", "Zero setup (stock APFS)", "Requires macFUSE + reboot"]
  - ["Linux setup", "Zero setup on XFS/Btrfs (auto-fallback on ext4)", "Requires FUSE3"]
  - ["Disk for 100 workspaces (100k files)", "1x cache + filesystem inodes (~7 GiB for Linux)", "Near-zero until files are read"]
  - ["First-file spin-up on 100k files", "~9.6 s warm (materializes all entries)", "~4.6 s cold (virtual tree)"]
  - ["Compiler / build read overhead", "Native local filesystem (zero FUSE overhead)", "FUSE daemon + cache pass-through"]
  - ["Best fit", "Managed MacBooks, 10–100k file repos, heavy full-tree builds", "Multi-hundred-thousand-file monorepos where tasks touch <5% of files"]
```

## 5. Try it in 60 seconds

CoW cloning is **on by default** — no flags to remember. Upgrade `gs` and initialize two workspaces on any APFS Mac or XFS/Btrfs Linux machine (you can test right away on the public `sandbox/linux` slice):

```bash
gs upgrade

mkdir -p ~/cow-demo/ws-1 ~/cow-demo/ws-2
(cd ~/cow-demo/ws-1 && gs init sandbox/linux)
(cd ~/cow-demo/ws-2 && gs init sandbox/linux)
```

When reflinks are active, `gs init` reports the cloned count directly:

```text
hydrated 97390 file(s) through cache (97390 hit(s), 0 miss(es)) [97284 copy-on-write]
```

*(The remaining 106 entries in the Linux kernel are symbolic links, which are materialized as validated relative symlinks rather than cloned files.)*

A few practical notes:

- **Keep cache and workspaces on the same volume.** Both APFS `clonefile` and Linux `FICLONE` require source and destination on the same filesystem. If your workspaces live on a secondary disk, point `GS_CLIENT_CACHE_DIR` at a directory on that same volume so reflinks engage.
- **Want to A/B test on your own repo?** Run with `GS_DISABLE_COW=1` to compare standard copies against CoW on the exact same machine and repository.
- **Need even smaller footprints?** Combine CoW workspaces with path-scoped slices ([Start Here](/doc/start)) or [lazy workspaces](/doc/lazy), and see the [CLI reference](/doc/cli) and [agent guide](/doc/agents) for orchestrating many parallel agent workspaces.
