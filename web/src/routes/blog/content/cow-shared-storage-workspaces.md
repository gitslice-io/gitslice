---
title: "100 Agent Workspaces on One Laptop Without FUSE (or a 4 TB SSD Upgrade)"
dek: "Ten coding agent worktrees should not trigger macOS's 'startup disk is almost full' panic modal. APFS clonefile & Linux reflinks cut disk up to 98% and spin up 97k files in 12s — zero FUSE."
date: 2026-12-03
category: Performance
tags:
  - Performance
  - Workspaces
  - Benchmarks
keywords:
  - copy-on-write workspaces
  - APFS clonefile benchmark
  - macOS Apple Silicon M3 Pro APFS
  - Linux FICLONE reflink
  - coding agent worktrees
  - macOS workspaces without FUSE
  - monorepo disk usage
  - Gitslice benchmarks
  - Linux kernel checkout benchmark
imageAlt: "Copy-on-write workspaces in Gitslice: 98% less disk on macOS APFS, 12x faster spin-up on 97,390 Linux kernel files, 5.4 GiB for 100 trees, and zero FUSE required"
highlights:
  - 98% Less Disk on APFS
  - 12x Faster Spin-Up on Mac
  - Zero FUSE / No Reboot
---

Running five, twenty, or a hundred coding agents in parallel feels like the future right up until macOS slides in that cheerful little notification: *"Your startup disk is almost full."*

Your merge queue did not buckle. Your CI did not flake. What broke was your laptop SSD — the one Apple priced like oceanfront real estate in Malibu — because every traditional worktree quietly writes another byte-for-byte copy of every tracked file in your repo. On a 1.9 GiB repository like the Linux kernel, ten parallel agent workspaces burn nearly 19 GiB of disk before a single build cache or `node_modules` folder even shows up to finish the job. A hundred workspaces will flatten a 256 GB laptop in minutes.

[Lazy workspaces](/doc/lazy) solve this by fetching files on demand over FUSE, which is awesome — unless your laptop is a managed corporate MacBook. On a managed Mac, installing macFUSE means approving a system extension, rebooting into Recovery Mode, and filing an IT ticket that will be lovingly triaged sometime next fiscal year.

Today, standard `gs init`, `gs sync`, and `gs workspace hydrate` workspaces automatically use **copy-on-write (CoW) reflinks** from your shared local cache, **APFS directory-level tree templates** on macOS, **CoW-shared binary workspace metadata**, and **parallel `gs status` walks**. Every agent gets a real, isolated, writable local directory on your native filesystem — with zero kernel extensions, zero reboots, zero IT tickets, and no FUSE layer sitting in front of your compiler.

```metrics
title: Measured on 97,390 Linux Kernel Files (macOS APFS & Linux XFS)
items:
  - label: Disk / Workspace (APFS)
    value: "35.6 MiB"
    detail: Down from 1,912 MiB across 10 trees (98.1% less)
    accent: emerald
  - label: APFS Spin-Up (97k Files)
    value: "12.1 s"
    detail: Down from 144.7 s (12x faster; 9.6 s on Linux XFS)
    accent: sky
  - label: Parallel gs status (APFS)
    value: "0.44–0.78 s"
    detail: Down from 2.72 s warm / 15.4 s cold
    accent: amber
  - label: Unique .gs Data Blocks
    value: "0 B – 1.2 MiB"
    detail: Both base_snapshot.bin & stat_cache.bin CoW-shared (down from 47.2 MiB JSON)
    accent: violet
```

## 1. How copy-on-write workspaces work (without upsetting IT)

Every Gitslice workspace on your machine already shares a single content-addressed local object cache. Previously, creating a new workspace read every cached file into memory and wrote a brand-new byte-for-byte copy into the workspace directory — faithfully telling your NVMe SSD to store the exact same 97,390 files over and over again like a photocopier with a stuck button.

Now, `gs` clones files straight out of the shared local cache using native filesystem reflinks:

- **macOS (APFS):** Uses `clonefile(2)` natively — built into stock macOS since High Sierra with no macFUSE, no kernel extension, and no reboot. On fresh `gs init` checkouts, `gs` trims per-file hydration down to just `clonefile(2)` + `fchmodat` (eliminating redundant `stat` and ancestor re-walks), and caches a CoW-backed clean directory template per `(slice, commit)` so workspaces 2 through 100 clone the entire directory tree in a single kernel `clonefile(2)` call per top-level entry.
- **Linux (XFS with `reflink=1`, Btrfs, bcachefs):** Uses the `FICLONE` ioctl across parallel directory-sorted workers.
- **Other filesystems (ext4, tmpfs, cross-device mounts, Windows):** Probes on the first file, realizes reflinks are not available, and falls back transparently to fast kernel/streamed copies with zero configuration.

```mermaid
flowchart LR
  Cache["Shared Local Cache\nOne copy of every file + base snapshot\n(+ APFS tree template on macOS)"]
  W1["Agent Workspace 1\nCoW reflinks · own inodes"]
  W2["Agent Workspace 2\nCoW reflinks · own inodes"]
  WN["Agent Workspace N\nCoW reflinks · own inodes"]

  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> W1
  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> W2
  Cache -- "APFS clonefile / Linux FICLONE\n(0 extra data blocks)" --> WN
```

Every cloned file gets its own inode and writable permissions (`0644` or `0755`), **never a hardlink**. (Nothing ruins a Friday afternoon quite like Agent #7 running a formatter and silently mutating Agents #1 through #6 plus your local cache.) The moment an agent edits a file in Workspace 1, the filesystem allocates new blocks only for that modified file. The shared cache and every other workspace stay completely untouched.

## 2. The sneaky 47 MiB JSON tax hiding in `.gs/`

Once we turned on reflinks and ran our first Linux kernel benchmark, we popped the champagne a little too early. Yes, 97,390 files of C source code dropped from **1,586–1,912 MiB** per workspace down to under **100 MiB** — and then we looked closely at what was left.

Roughly *half* of the remaining disk usage was not even filesystem inodes. It was **47.2 MiB of plain JSON metadata** sitting inside `.gs/` (`base_snapshot.json` and `stat_cache.json`) in every single workspace. Nothing says "elite systems engineering" quite like saving 1.8 GiB with kernel reflinks and then setting 47 MiB on fire with repeated quotes and curly braces.

We eliminated that overhead in two steps:

1. **CoW-shared binary base snapshots (`.gs/base_snapshot.bin`):** Instead of serializing every workspace's base tree into ~28–30 MB of JSON, `gs` writes one compact zstd-compressed, prefix-coded binary snapshot into the shared cache and CoW-clones it into each workspace at the same slice and commit. For 97,390 files, the snapshot shrinks from **29.7 MB to 4.14 MiB** — and workspaces 2 through 100 share those exact extents (**0 extra data blocks** and zero re-encoding).
2. **Base-elided binary stat cache (`.gs/stat_cache.bin`):** Right after `gs init` — and for 99.9% of files during normal work — a file's content hash is identical to its base snapshot entry. The binary stat cache stores sorted prefix-coded paths, sizes, and delta-encoded modification times, skipping redundant 32-byte hashes whenever they match the base snapshot. For 97,390 Linux kernel files, the stat cache shrinks from **19.8 MB to 896 KiB on Linux and 1.17 MiB on macOS** — and on macOS APFS tree-cloned workspaces, `.gs/stat_cache.bin` is CoW-cloned from the template too (**0 extra data blocks** until a file changes).

Existing workspaces with legacy JSON metadata keep working without a hiccup and upgrade automatically on their next sync or scan.

## 3. Benchmarks on a real MacBook Pro (Apple M3 Pro, APFS) — and Linux XFS

Synthetic random-byte fixtures are great for hiding ugly real-world details like nested directory trees, 100,000 tiny header files, and actual path-prefix compression. We benchmarked two real repositories on both **macOS APFS** (an Apple M3 Pro MacBook Pro with 18 GiB RAM running macOS 26.3.1) and **Linux XFS (`reflink=1`)**:

1. **`gitslice/gitslice`** — ~2,150 files (~25 MiB per checkout), 20 warm workspaces.
2. **`sandbox/linux`** (a real shallow import of `torvalds/linux`) — **97,390 files** (~1.9 GiB per checkout), 3 and 10 warm workspaces.

One quick macOS measuring tip before you look at the numbers: **do not trust `du` on APFS clones.** macOS `du` happily counts every cloned file's full size in every workspace, as if `clonefile(2)` were a rumor it refuses to believe. To measure actual allocated blocks with zero background noise from Spotlight, browser caches, or OS updates, we ran our macOS benchmarks on a dedicated APFS volume with Spotlight disabled and measured `sync` + `df -k` deltas (matching our loopback XFS `df --output=used` methodology on Linux).

*(Fun real-world aside: when we first tried running the pre-CoW standard-copy baseline on this MacBook Pro, the laptop only had ~6 GiB free while macOS was preparing a system update in the background. Three standard Linux kernel checkouts literally would not fit on the SSD without clearing 17 GiB of old check caches first — while ten APFS CoW Linux kernel workspaces fit with gigabytes to spare. That also shamed us into teaching `gs cache status` and `gs cache prune` to track and auto-prune `check-cache` too. Sometimes a benchmark writes its own punchline.)*

```bar-chart
title: macOS APFS — Actual Disk Added for 3 Full Linux Kernel Workspaces (97,390 Files Each)
subtitle: Measured via sync + df -k on an Apple M3 Pro (macOS 26.3.1, APFS); lower is better
unit: MiB
scale: linear
items:
  - label: Pre-CoW standard copy + JSON metadata
    value: 5735
    display: "5,735 MiB (1,912 MiB / ws)"
    note: 3x full data copies + 3x 47.2 MiB JSON metadata
  - label: Parallel copy + binary meta (GS_DISABLE_COW=1)
    value: 5643
    display: "5,643 MiB (1,881 MiB / ws)"
    note: Binary metadata saves ~31 MiB / ws; file data still eats 5.6 GiB
  - label: APFS clonefile + shared binary metadata
    value: 123
    display: "123 MiB (40.9 MiB / ws)"
    highlight: true
    note: "97.9% less disk (47x smaller) — drops to 35.6 MiB / ws across 10 workspaces"
```

```bar-chart
title: Warm Workspace Spin-Up Time on the Linux Kernel (97,390 Files)
subtitle: Average wall-clock time per gs init sandbox/linux workspace; lower is better
unit: s
scale: linear
items:
  - label: macOS APFS — Pre-CoW standard copy + JSON
    value: 144.7
    display: "144.7 s / workspace"
    note: Serial copy + re-hash + 47.2 MiB JSON write (isolated APFS volume)
  - label: macOS APFS — Parallel copy, no CoW (GS_DISABLE_COW=1)
    value: 56.9
    display: "56.9 s / workspace"
    note: "Starts at 27.6 s on ws 1, slows to 76.9 s by ws 3 under 5.6 GiB write pressure"
  - label: macOS APFS — Per-file clonefile (2 syscalls/file, 8 workers)
    value: 17.0
    display: "16.4–17.5 s steady-state"
    note: "Down from 39.7 s after removing ~1M redundant stats & ancestor walks"
  - label: macOS APFS — Directory tree template clonefile (default)
    value: 12.1
    display: "12.1 s / workspace (10.2 s best)"
    highlight: true
    note: "12x faster than pre-CoW — single-syscall directory clone + CoW metadata"
  - label: Linux XFS — Pre-CoW standard copy + JSON
    value: 50.4
    display: "50.4 s / workspace"
    note: Serial copy + full re-hash + 47.3 MiB JSON write
  - label: Linux XFS — FICLONE + shared binary meta
    value: 9.6
    display: "9.6 s / workspace"
    highlight: true
    note: "5.2x faster — parallel FICLONE + shared snapshot clone"
```

Two details jumped right off those charts:

1. **The SSD write-cache cliff:** On `GS_DISABLE_COW=1`, Workspace 1 finished in **27.6 s** while the SSD write buffer was fresh, slowed to **66.1 s** on Workspace 2, and crawled to **76.9 s** on Workspace 3 after dumping 5.6 GiB of redundant copies onto the drive. With APFS `clonefile(2)`, each workspace writes almost zero data blocks, staying fast all the way through Workspace 10.
2. **Syscalls matter even when copies are free:** Our first macOS CoW build took **39.7 s** on 97,390 files because it ran ~13 syscalls per file (re-statting source files, re-walking parent directories for symlinks, and opening/statting/chmodding/re-statting every file) across 16 workers contending on APFS's catalog lock. Trimming per-file hydration to `clonefile(2)` + `fchmodat` across 8 directory-sorted workers cut steady-state per-file time to **16.4–17.5 s** — and adding an APFS directory-level tree template cut warm `gs init` all the way down to **12.1 s** (**10.2 s** best) on 97,390 files and **222 ms** on `gitslice/gitslice`!

Here is the full macOS APFS breakdown:

```compare
title: macOS APFS Benchmark Summary (Apple M3 Pro, macOS 26.3.1)
columns: [Workload, Metric, Before (Standard Copy), After (Optimized APFS CoW), Improvement]
rows:
  - ["gitslice/gitslice (~2,150 files, 20 ws)", "Actual disk added", "497.9 MiB (24.9 MiB/ws)", "16.7 MiB (0.83 MiB/ws)", "30x smaller (96.6% less)"]
  - ["gitslice/gitslice (~2,150 files, 20 ws)", "Avg spin-up / ws", "1,374 ms", "222 ms (215 ms median)", "6.2x faster"]
  - ["gitslice/gitslice (~2,150 files)", "gs status (parallel walk)", "26.9 ms", "16.6 ms (15.2 ms median)", "1.6x faster"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Actual disk added", "5,735 MiB (1,912 MiB/ws)", "122.8 MiB (40.9 MiB/ws)", "47x smaller (97.9% less)"]
  - ["sandbox/linux (97,390 files, 10 ws)", "Actual disk added (19 GiB apparent)", "~19,117 MiB est.", "356.1 MiB (35.6 MiB/ws)", "54x smaller (98.1% less)"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Avg spin-up / workspace", "144.7 s", "12.1 s (13.1 s 10-ws median)", "12x faster"]
  - ["sandbox/linux (97,390 files)", "Unique .gs data blocks / ws", "47.2 MiB JSON", "0 B shared (1.17 MiB on edit)", "40x+ smaller"]
  - ["sandbox/linux (97,390 files)", "gs status (warm / hot)", "2.72 s (15.4 s cold)", "0.78 s warm / 0.44 s hot (2.2 s cold)", "3.5x–6.2x faster"]
```

And here is the Linux XFS (`reflink=1`) breakdown side by side — with a surprise twist: **APFS actually beat XFS on per-workspace disk overhead** (**0.83 MiB/ws** vs **1.3 MiB/ws** on `gitslice/gitslice`, and **35.6 MiB/ws** vs **54.8 MiB/ws** across ten Linux kernel workspaces):

```compare
title: Linux XFS (reflink=1) Benchmark Summary
columns: [Workload, Metric, Before (Standard Copy), After (XFS CoW + Binary Meta), Improvement]
rows:
  - ["gitslice/gitslice (2,142 files, 20 ws)", "Actual disk added", "498 MiB (24.9 MiB/ws)", "26 MiB (1.3 MiB/ws)", "19x smaller (95% less)"]
  - ["gitslice/gitslice (2,142 files, 20 ws)", "Avg spin-up / workspace", "664 ms", "196 ms", "3.4x faster"]
  - ["gitslice/gitslice (2,142 files)", "gs status", "73 ms", "39 ms", "1.9x faster"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Actual disk added", "4,759 MiB (1,586 MiB/ws)", "140 MiB (46 MiB/ws)", "34x smaller (97.1% less)"]
  - ["sandbox/linux (97,390 files, 10 ws)", "Actual disk added (19 GiB apparent)", "~15,860 MiB est.", "548 MiB (54.8 MiB/ws)", "29x smaller (96.5% less)"]
  - ["sandbox/linux (97,390 files, 3 ws)", "Avg spin-up / workspace", "50.4 s", "9.6 s", "5.2x faster"]
  - ["sandbox/linux (97,390 files)", "Unique .gs metadata / ws", "47.3 MiB", "896 KiB (+ 0 B shared snapshot)", "53x smaller"]
  - ["sandbox/linux (97,390 files)", "gs status", "3.25 s", "1.28 s", "2.5x faster"]
```

```callout
type: benchmark
title: What 100 Full Linux Kernel Workspaces Cost on One Laptop
body: "On macOS APFS, ten full Linux workspaces (973,900 files, **~19 GiB** apparent size) added just **356.1 MiB** beyond the single **1.95 GiB** shared cache + tree template. Extrapolated to **100 full Linux kernel workspaces** (190 GiB apparent), total disk usage lands around **5.4 GiB** instead of **~189 GiB** (and around **7.4 GiB** instead of **~160 GiB** on Linux XFS) — with native local filesystem reads for every compiler and test runner."
```

Because we trust kernels more than vibes, we verified physical extent sharing directly on both operating systems:

- **On macOS APFS (`fcntl(F_LOG2PHYS_EXT)`):** Across two `sandbox/linux` workspaces, `sandbox/linux/MAINTAINERS` had distinct inodes (`354923` vs `458646`, both `nlink=1`) pointing to the **exact same physical byte offset (`174,039,040`)**. Writing to Workspace 1 immediately allocated a new offset (`2,491,408,384`) for Workspace 1 while Workspace 2 stayed pinned at `174,039,040`, bit-for-bit unchanged. Both `.gs/base_snapshot.bin` (`2,128,289,792`) and `.gs/stat_cache.bin` (`2,132,631,552`) also shared identical physical offsets across workspaces with distinct inodes.
- **On Linux XFS (`filefrag -v`):** Both checked-out source files and `.gs/base_snapshot.bin` carry the `shared` extent flag across workspaces, and modifying Workspace 1 leaves Workspace 2 untouched.

```callout
type: note
title: Bonus Bug Caught by Actually Running This on a Mac
body: "Running 10 parallel Linux kernel checkouts on stock case-insensitive APFS immediately tripped a classic Linux-on-Mac landmine: the Linux kernel ships 13 case-colliding path pairs like `ipt_TTL.h` / `ipt_ttl.h` and `xt_MARK.h` / `xt_mark.h`. When two hydration workers cloned them in the same millisecond, the loser hit `EEXIST` on `clonefile(2)` and fell back to `O_WRONLY` while the winner's freshly cloned file still carried the cache's `0400` read-only mode for a few microseconds — triggering `permission denied`. `gs` now retries `EEXIST` via a temp clone + `fchmodat` + atomic `rename`, and `gs init` warns you whenever a slice has case-colliding paths on a case-insensitive disk."
```

## 4. CoW workspaces vs. lazy FUSE mounts

You now have two complementary workspace modes depending on your machine, your IT department's mood, and your repo size:

```compare
title: Choosing Between CoW Workspaces and Lazy Mounts
columns: [Capability, Standard Workspace (CoW), Lazy Workspace (gs init --lazy)]
rows:
  - ["macOS setup", "Zero setup (stock APFS)", "Requires macFUSE + reboot"]
  - ["Linux setup", "Zero setup on XFS/Btrfs (auto-fallback on ext4)", "Requires FUSE3"]
  - ["Disk for 100 workspaces (100k files)", "1x cache + filesystem metadata (~5.4 GiB APFS / ~7.4 GiB XFS)", "Near-zero until files are read"]
  - ["First-file spin-up on 100k files", "~9.6 s XFS / ~12.1 s APFS warm (materializes all entries)", "~4.6 s cold (virtual tree)"]
  - ["Compiler / build read overhead", "Native local filesystem (zero FUSE overhead)", "FUSE daemon + cache pass-through"]
  - ["Best fit", "Managed MacBooks, 10–100k file repos, heavy full-tree builds", "Multi-hundred-thousand-file monorepos where tasks touch <5% of files"]
```

## 5. Try it in 60 seconds (no IT ticket required)

CoW cloning is **on by default** — no flags to memorize, no config files to edit. Upgrade `gs` and initialize two workspaces on any APFS Mac or XFS/Btrfs Linux box (you can test immediately on the public `sandbox/linux` slice):

```bash
gs upgrade

mkdir -p ~/cow-demo/ws-1 ~/cow-demo/ws-2
(cd ~/cow-demo/ws-1 && gs init sandbox/linux)
(cd ~/cow-demo/ws-2 && gs init sandbox/linux)
```

When reflinks are active, `gs init` prints the cloned count right in the hydration summary:

```text
hydrated 97390 file(s) through cache (97390 hit(s), 0 miss(es)) [97284 copy-on-write]
```

*(The remaining 106 entries in the Linux kernel are symbolic links, which are materialized as validated relative symlinks rather than cloned files.)*

A few practical notes before you spin up your own 100-agent swarm:

- **Verify CoW in one command with `gs doctor`.** `gs doctor` now probes live copy-on-write cloning between your local cache and workspace, and warns you if `GS_DISABLE_COW=1` is set or if your cache and workspaces live on different volumes.
- **Check `df -h`, not `du -sh`, on macOS.** Finder and `du` report the *apparent* size of APFS clones, which makes it look like CoW did nothing even when your free space barely moved. Watch `df -h` (after `sync`) to see what APFS actually allocated.
- **Keep your cache and workspaces on the same volume (and keep it tidy).** Both APFS `clonefile` and Linux `FICLONE` require source and destination on the same filesystem — if your workspaces live on a secondary drive, point `GS_CLIENT_CACHE_DIR` at that volume. Use `gs cache status` and `gs cache prune` to inspect and trim objects, snapshots, tree templates, and `check-cache`.
- **Want to A/B test on your own repo?** Run with `GS_DISABLE_COW=1` to compare standard copies against CoW on the exact same machine and repository (just make sure you have more than 6 GiB free first).
- **Need an even smaller footprint?** Combine CoW workspaces with path-scoped slices ([Start Here](/doc/start)) or [lazy workspaces](/doc/lazy) (which now default to kext-less local NFSv3 loopback on macOS), compare trade-offs in [Gitslice vs. Git Worktrees](/doc/vs-worktrees), and read [Fail-Safe AST Merge Across 48 Languages](/blogs/ast-merge-for-coding-agents), [Coding Agents in Large Codebases](/blogs/agent-harnesses-in-large-codebases), the [Config Reference](/doc/config), and the [CLI reference](/doc/cli) for orchestrating parallel agent workspaces without melting your SSD.
