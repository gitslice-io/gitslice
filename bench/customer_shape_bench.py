#!/usr/bin/env python3
"""Customer-shape workspace & build benchmark (#6):

1. Real Go build (`go build ./cmd/gs`) reading through:
   - git worktree (baseline)
   - gs init (CoW shared-storage workspace on reflink filesystem, no FUSE)
   - gs init --lazy (FUSE lazy mount: cold build, warm build, and post-fetch build)
2. Real 97,390-file Linux kernel tree (`sandbox/linux`, 1.55 GiB):
   - git worktree (full checkout)
   - git sparse-checkout (cone mode: mm/ and mm/+include/)
   - gs init (CoW shared-storage workspace on reflink filesystem)
   - gs init --lazy (FUSE lazy mount + cold/warm subsystem C+header read pass)
   Measures spin-up latency, unique per-workspace disk footprint (measured across
   multiple workspaces and projected to 100 workspaces), status latency, and
   real file-read / build-pass latency through the mount.

Usage:
  bench/customer_shape_bench.py --gs /path/to/gs --xfs-root /mnt/xfs-bench \
      [--go-slice gitslice/gitslice] [--go-git /path/to/git/clone] \
      [--linux-slice sandbox/linux] [--linux-git /path/to/linux/clone] \
      [--json bench/results/customer_shape_client.json]
"""
import argparse
import hashlib
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import time


def run(cmd, cwd=None, env=None, check=True):
    start = time.perf_counter()
    proc = subprocess.run(
        cmd,
        cwd=cwd,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    elapsed = time.perf_counter() - start
    if check and proc.returncode != 0:
        raise RuntimeError(
            f"command failed ({proc.returncode}): {' '.join(cmd)}\n"
            f"stdout:\n{proc.stdout[-1500:]}\nstderr:\n{proc.stderr[-1500:]}"
        )
    return elapsed, proc


def fs_used_bytes(path):
    st = os.statvfs(path)
    return (st.f_blocks - st.f_bfree) * st.f_frsize


def du_bytes(path):
    _, proc = run(["du", "-sb", path])
    return int(proc.stdout.split()[0])


def clean_gs_env(home_src, cache_dir, tmp_home):
    os.makedirs(tmp_home, exist_ok=True)
    os.makedirs(cache_dir, exist_ok=True)
    for rel in (".config/gitslice", ".gitslice"):
        src = os.path.join(home_src, rel)
        dst = os.path.join(tmp_home, rel)
        if os.path.exists(src) and not os.path.exists(dst):
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            shutil.copytree(src, dst)
    env = os.environ.copy()
    env["HOME"] = tmp_home
    env["XDG_CACHE_HOME"] = cache_dir
    env["GITSLICE_CACHE_DIR"] = os.path.join(cache_dir, "gitslice")
    env["PATH"] = f"/usr/local/go/bin:/usr/local/bin:{env.get('PATH', '')}"
    return env


def resolve_slice_root(ws_dir, slice_ref):
    parts = slice_ref.strip("/").split("/")
    for cand in (
        os.path.join(ws_dir, *parts),
        os.path.join(ws_dir, parts[-1]),
        os.path.join(ws_dir, parts[0]),
    ):
        if os.path.isdir(cand):
            return cand
    return ws_dir


def unmount_lazy(gs_bin, ws_dir, env):
    try:
        run([gs_bin, "unmount"], cwd=ws_dir, env=env, check=False)
    except Exception:
        pass
    # Ensure FUSE mount is released before cleanup.
    time.sleep(0.2)


def read_subsystem_pass(root_dir, rel_dirs, exts=(".c", ".h")):
    """Read and hash every matching source/header file under rel_dirs, simulating
    a compiler preprocessing & reading a kernel subsystem through the mount."""
    start = time.perf_counter()
    files = 0
    total_bytes = 0
    h = hashlib.sha256()
    for rel in rel_dirs:
        base = os.path.join(root_dir, rel)
        if not os.path.isdir(base):
            continue
        for dirpath, dirnames, filenames in os.walk(base):
            dirnames.sort()
            for name in sorted(filenames):
                if not name.endswith(exts):
                    continue
                fp = os.path.join(dirpath, name)
                if not os.path.isfile(fp) or os.path.islink(fp):
                    continue
                with open(fp, "rb") as f:
                    data = f.read()
                files += 1
                total_bytes += len(data)
                h.update(data[:256])
    elapsed = time.perf_counter() - start
    return {
        "files_read": files,
        "bytes_read": total_bytes,
        "seconds": round(elapsed, 3),
        "mib_per_sec": round((total_bytes / (1024 * 1024)) / max(elapsed, 1e-6), 2),
    }


def bench_real_go_build(gs_bin, work_root, go_slice, go_git_repo, home_src):
    print("\n=== Part 1: Real Go build (go build ./cmd/gs) across workspace modes ===", flush=True)
    results = {"slice": go_slice, "build_cmd": "go build -o /dev/null ./cmd/gs", "modes": {}}
    base_dir = os.path.join(work_root, "go-build-bench")
    os.makedirs(base_dir, exist_ok=True)
    go_mod_cache = subprocess.check_output(["go", "env", "GOMODCACHE"], text=True).strip()

    def run_go_build(repo_dir, gocache_dir):
        env = os.environ.copy()
        env["GOCACHE"] = gocache_dir
        env["GOMODCACHE"] = go_mod_cache
        env["PATH"] = f"/usr/local/go/bin:/usr/local/bin:{env.get('PATH', '')}"
        elapsed, _ = run(["go", "build", "-o", os.devnull, "./cmd/gs"], cwd=repo_dir, env=env)
        return round(elapsed, 3)

    # 1a. Git worktree baseline
    if go_git_repo and os.path.isdir(go_git_repo):
        wt_dir = os.path.join(base_dir, "git-wt")
        before = fs_used_bytes(work_root)
        t_init, _ = run(["git", "worktree", "add", "--detach", wt_dir, "HEAD"], cwd=go_git_repo)
        after = fs_used_bytes(work_root)
        gc_cold = os.path.join(base_dir, "gocache-git-cold")
        t_cold = run_go_build(wt_dir, gc_cold)
        t_warm = run_go_build(wt_dir, gc_cold)
        t_status, _ = run(["git", "status", "--porcelain"], cwd=wt_dir)
        results["modes"]["git_worktree"] = {
            "init_seconds": round(t_init, 3),
            "unique_disk_bytes": max(0, after - before),
            "cold_build_seconds": t_cold,
            "warm_build_seconds": t_warm,
            "status_seconds": round(t_status, 3),
        }
        print(f"  git_worktree: {results['modes']['git_worktree']}", flush=True)
        run(["git", "worktree", "remove", "--force", wt_dir], cwd=go_git_repo, check=False)
        shutil.rmtree(gc_cold, ignore_errors=True)

    # 1b. Gitslice CoW shared-storage workspace (warm cache, no FUSE)
    cow_home = os.path.join(base_dir, "home-cow")
    cow_cache = os.path.join(base_dir, "cache-cow")
    cow_env = clean_gs_env(home_src, cow_cache, cow_home)
    # Pre-warm cache with ws0, then measure ws1 on same reflink FS
    ws0 = os.path.join(base_dir, "gs-cow-warm")
    os.makedirs(ws0, exist_ok=True)
    run([gs_bin, "init", go_slice], cwd=ws0, env=cow_env)

    ws1 = os.path.join(base_dir, "gs-cow-1")
    os.makedirs(ws1, exist_ok=True)
    before = fs_used_bytes(work_root)
    t_init, _ = run([gs_bin, "init", go_slice], cwd=ws1, env=cow_env)
    after = fs_used_bytes(work_root)
    repo_dir = resolve_slice_root(ws1, go_slice)
    gc_cow = os.path.join(base_dir, "gocache-cow")
    t_cold = run_go_build(repo_dir, gc_cow)
    t_warm = run_go_build(repo_dir, gc_cow)
    t_status, _ = run([gs_bin, "status"], cwd=ws1, env=cow_env)
    results["modes"]["gs_cow_workspace"] = {
        "init_seconds": round(t_init, 3),
        "unique_disk_bytes": max(0, after - before),
        "cold_build_seconds": t_cold,
        "warm_build_seconds": t_warm,
        "status_seconds": round(t_status, 3),
    }
    print(f"  gs_cow_workspace: {results['modes']['gs_cow_workspace']}", flush=True)
    shutil.rmtree(gc_cow, ignore_errors=True)

    # 1c. Gitslice lazy FUSE mount (cold cache build -> warm cache build)
    lazy_home = os.path.join(base_dir, "home-lazy")
    lazy_cache = os.path.join(base_dir, "cache-lazy")
    lazy_env = clean_gs_env(home_src, lazy_cache, lazy_home)
    ws_lazy = os.path.join(base_dir, "gs-lazy-1")
    os.makedirs(ws_lazy, exist_ok=True)
    before = fs_used_bytes(work_root)
    t_init, _ = run([gs_bin, "init", "--lazy", go_slice], cwd=ws_lazy, env=lazy_env)
    after = fs_used_bytes(work_root)
    lazy_repo = resolve_slice_root(ws_lazy, go_slice)
    try:
        gc_lazy_cold = os.path.join(base_dir, "gocache-lazy-cold")
        t_cold_fuse = run_go_build(lazy_repo, gc_lazy_cold)
        # Fresh GOCACHE with warm FUSE blob cache (measures pure FUSE read overhead without remote fetches!)
        gc_lazy_warm_blobs = os.path.join(base_dir, "gocache-lazy-warm-blobs")
        t_warm_blobs_fuse = run_go_build(lazy_repo, gc_lazy_warm_blobs)
        # Warm GOCACHE + warm FUSE blob cache (incremental no-op rebuild)
        t_incremental_fuse = run_go_build(lazy_repo, gc_lazy_warm_blobs)
        t_status, _ = run([gs_bin, "status"], cwd=ws_lazy, env=lazy_env)
        results["modes"]["gs_lazy_fuse"] = {
            "init_seconds": round(t_init, 3),
            "unique_disk_bytes_on_mount": max(0, after - before),
            "cold_cache_build_seconds": t_cold_fuse,
            "warm_blob_cache_clean_build_seconds": t_warm_blobs_fuse,
            "warm_incremental_build_seconds": t_incremental_fuse,
            "status_seconds": round(t_status, 3),
        }
        print(f"  gs_lazy_fuse: {results['modes']['gs_lazy_fuse']}", flush=True)
    finally:
        unmount_lazy(gs_bin, ws_lazy, lazy_env)
        shutil.rmtree(os.path.join(base_dir, "gocache-lazy-cold"), ignore_errors=True)
        shutil.rmtree(os.path.join(base_dir, "gocache-lazy-warm-blobs"), ignore_errors=True)

    shutil.rmtree(base_dir, ignore_errors=True)
    return results


def bench_linux_100k(gs_bin, work_root, linux_slice, linux_git_repo, home_src):
    print("\n=== Part 2: Real 97,390-file Linux kernel tree (sandbox/linux) ===", flush=True)
    results = {"slice": linux_slice, "modes": {}}
    base_dir = os.path.join(work_root, "linux-100k-bench")
    os.makedirs(base_dir, exist_ok=True)
    slice_dir_name = linux_slice.split("/")[-1]
    subsystem_dirs = ["mm", "include/linux"]

    # 2a. Git worktree (full checkout) & Git sparse-checkout (mm + include/linux)
    if linux_git_repo and os.path.isdir(linux_git_repo):
        wt_full = os.path.join(base_dir, "git-wt-full")
        before = fs_used_bytes(work_root)
        t_init, _ = run(["git", "worktree", "add", "--detach", wt_full, "HEAD"], cwd=linux_git_repo)
        after = fs_used_bytes(work_root)
        t_status, _ = run(["git", "status", "--porcelain"], cwd=wt_full)
        read_pass = read_subsystem_pass(wt_full, subsystem_dirs)
        unique = max(0, after - before)
        results["modes"]["git_worktree_full"] = {
            "init_seconds": round(t_init, 3),
            "unique_disk_bytes_per_ws": unique,
            "projected_100_ws_gib": round((unique * 100) / (1024**3), 2),
            "status_seconds": round(t_status, 3),
            "subsystem_read_pass": read_pass,
        }
        print(f"  git_worktree_full: {results['modes']['git_worktree_full']}", flush=True)
        run(["git", "worktree", "remove", "--force", wt_full], cwd=linux_git_repo, check=False)

        wt_sparse = os.path.join(base_dir, "git-wt-sparse")
        before = fs_used_bytes(work_root)
        t0 = time.perf_counter()
        run(["git", "worktree", "add", "--no-checkout", "--detach", wt_sparse, "HEAD"], cwd=linux_git_repo)
        run(["git", "sparse-checkout", "init", "--cone"], cwd=wt_sparse)
        run(["git", "sparse-checkout", "set", "mm", "include/linux"], cwd=wt_sparse)
        run(["git", "checkout", "HEAD"], cwd=wt_sparse)
        t_init = time.perf_counter() - t0
        after = fs_used_bytes(work_root)
        t_status, _ = run(["git", "status", "--porcelain"], cwd=wt_sparse)
        read_pass = read_subsystem_pass(wt_sparse, subsystem_dirs)
        unique = max(0, after - before)
        results["modes"]["git_sparse_checkout"] = {
            "init_seconds": round(t_init, 3),
            "unique_disk_bytes_per_ws": unique,
            "projected_100_ws_gib": round((unique * 100) / (1024**3), 2),
            "status_seconds": round(t_status, 3),
            "subsystem_read_pass": read_pass,
        }
        print(f"  git_sparse_checkout: {results['modes']['git_sparse_checkout']}", flush=True)
        run(["git", "worktree", "remove", "--force", wt_sparse], cwd=linux_git_repo, check=False)

    # 2b. Gitslice CoW shared-storage workspaces (using host cache on XFS reflink=1!)
    cow_home = os.path.join(base_dir, "home-cow")
    cow_cache = os.path.join(base_dir, "cache-cow")
    cow_env = clean_gs_env(home_src, cow_cache, cow_home)
    # Seed cache on the same XFS filesystem so FICLONE reflinks succeed.
    # Reuse host ~/.cache/gitslice/objects if present by copying once into cow_cache, or let ws0 hydrate.
    host_obj_cache = os.path.join(home_src, ".cache", "gitslice", "objects")
    target_obj_cache = os.path.join(cow_cache, "gitslice", "objects")
    if os.path.isdir(host_obj_cache):
        os.makedirs(os.path.dirname(target_obj_cache), exist_ok=True)
        # Copy objects into XFS cache once so ws0 doesn't need to redownload 1.5 GiB over the network.
        shutil.copytree(host_obj_cache, target_obj_cache, dirs_exist_ok=True)

    ws_seed = os.path.join(base_dir, "gs-cow-seed")
    os.makedirs(ws_seed, exist_ok=True)
    run([gs_bin, "init", linux_slice], cwd=ws_seed, env=cow_env)

    # Measure 3 fresh CoW workspaces to get accurate incremental unique bytes per workspace.
    before_multi = fs_used_bytes(work_root)
    init_times = []
    for i in range(3):
        wsi = os.path.join(base_dir, f"gs-cow-{i}")
        os.makedirs(wsi, exist_ok=True)
        ti, _ = run([gs_bin, "init", linux_slice], cwd=wsi, env=cow_env)
        init_times.append(ti)
    after_multi = fs_used_bytes(work_root)
    per_ws_unique = max(0, (after_multi - before_multi) // 3)
    ws_sample = os.path.join(base_dir, "gs-cow-0")
    t_status, _ = run([gs_bin, "status"], cwd=ws_sample, env=cow_env)
    read_pass = read_subsystem_pass(resolve_slice_root(ws_sample, linux_slice), subsystem_dirs)
    results["modes"]["gs_cow_shared_storage"] = {
        "init_seconds_median": round(sorted(init_times)[1], 3),
        "init_seconds_all": [round(x, 3) for x in init_times],
        "unique_disk_bytes_per_ws": per_ws_unique,
        "projected_100_ws_gib": round((per_ws_unique * 100) / (1024**3), 2),
        "status_seconds": round(t_status, 3),
        "subsystem_read_pass": read_pass,
    }
    print(f"  gs_cow_shared_storage: {results['modes']['gs_cow_shared_storage']}", flush=True)

    # 2c. Gitslice Lazy FUSE mount on 97,390-file Linux kernel tree
    lazy_home = os.path.join(base_dir, "home-lazy")
    lazy_cache = os.path.join(base_dir, "cache-lazy")
    lazy_env = clean_gs_env(home_src, lazy_cache, lazy_home)
    ws_lazy = os.path.join(base_dir, "gs-lazy-linux")
    os.makedirs(ws_lazy, exist_ok=True)
    before = fs_used_bytes(work_root)
    t_init, _ = run([gs_bin, "init", "--lazy", linux_slice], cwd=ws_lazy, env=lazy_env)
    after = fs_used_bytes(work_root)
    try:
        lazy_tree = resolve_slice_root(ws_lazy, linux_slice)
        # Warm cache pass: pre-seed lazy_cache objects from cow_cache? No, measure REAL cold read first on mm/ (193 files)
        # then warm read on mm/ + include/linux!
        cold_mm = read_subsystem_pass(lazy_tree, ["mm"])
        warm_mm = read_subsystem_pass(lazy_tree, ["mm"])
        t_status, _ = run([gs_bin, "status"], cwd=ws_lazy, env=lazy_env)
        # Also test warm FUSE read pass across mm + include/linux with shared local blob cache
        unmount_lazy(gs_bin, ws_lazy, lazy_env)
        # Mount a second lazy workspace sharing the warm CoW blob cache (realistic laptop with shared cache)
        ws_lazy_warm = os.path.join(base_dir, "gs-lazy-linux-warm")
        os.makedirs(ws_lazy_warm, exist_ok=True)
        before_w = fs_used_bytes(work_root)
        t_init_warm, _ = run([gs_bin, "init", "--lazy", linux_slice], cwd=ws_lazy_warm, env=cow_env)
        after_w = fs_used_bytes(work_root)
        try:
            warm_sub = read_subsystem_pass(resolve_slice_root(ws_lazy_warm, linux_slice), subsystem_dirs)
        finally:
            unmount_lazy(gs_bin, ws_lazy_warm, cow_env)
        unique_lazy = max(0, after - before)
        results["modes"]["gs_lazy_fuse"] = {
            "init_seconds": round(t_init, 3),
            "init_seconds_warm_cache": round(t_init_warm, 3),
            "unique_disk_bytes_on_mount": unique_lazy,
            "projected_100_ws_gib": round((unique_lazy * 100) / (1024**3), 2),
            "status_seconds": round(t_status, 3),
            "cold_mm_read_pass": cold_mm,
            "warm_mm_read_pass": warm_mm,
            "warm_cache_mm_and_include_linux_read_pass": warm_sub,
        }
        print(f"  gs_lazy_fuse: {results['modes']['gs_lazy_fuse']}", flush=True)
    finally:
        unmount_lazy(gs_bin, ws_lazy, lazy_env)

    shutil.rmtree(base_dir, ignore_errors=True)
    return results


def main():
    p = argparse.ArgumentParser(description="Customer-shape workspace & build benchmark (#6)")
    p.add_argument("--gs", default="gs", help="path to gs binary")
    p.add_argument("--xfs-root", required=True, help="working directory on a reflink-capable FS (XFS/Btrfs/APFS)")
    p.add_argument("--go-slice", default="gitslice/gitslice")
    p.add_argument("--go-git", default="", help="local git clone of gitslice for git worktree comparison")
    p.add_argument("--linux-slice", default="sandbox/linux")
    p.add_argument("--linux-git", default="", help="local git clone of linux for git worktree/sparse comparison")
    p.add_argument("--json", default="", help="optional output path for JSON results")
    args = p.parse_args()

    home_src = os.path.expanduser("~")
    report = {
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "os": platform.system(),
            "release": platform.release(),
            "arch": platform.machine(),
            "cpus": os.cpu_count(),
        },
        "go_build_bench": bench_real_go_build(args.gs, args.xfs_root, args.go_slice, args.go_git, home_src),
        "linux_100k_bench": bench_linux_100k(args.gs, args.xfs_root, args.linux_slice, args.linux_git, home_src),
    }

    if args.json:
        os.makedirs(os.path.dirname(os.path.abspath(args.json)), exist_ok=True)
        with open(args.json, "w") as f:
            json.dump(report, f, indent=2)
        print(f"\nWrote benchmark report to {args.json}", flush=True)
    else:
        print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
