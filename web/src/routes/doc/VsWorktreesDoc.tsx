import { Link } from "@tanstack/react-router";

import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader
} from "./DocParts";

const comparisonRows: Array<[string, string, string]> = [
  [
    "Disk footprint (100 workspaces, 97k files)",
    "~238.9 GiB (each worktree duplicates full working tree + index)",
    "5.68 GiB with CoW shared cache (APFS clonefile / XFS FICLONE) or 6.84 GiB lazy mount"
  ],
  [
    "macOS lazy / virtual checkout setup",
    "Sparse-checkout only; full clone or partial-clone filter required",
    "gs init --lazy defaults to kext-less local NFSv3 loopback (no macFUSE reboot)"
  ],
  [
    "Path scoping & parent context",
    "Manual git sparse-checkout per worktree; full repo metadata underneath",
    "Native path-scoped slices + automatic read-only .gs/ancestor-guides/ inheritance"
  ],
  [
    "Parallel agent landing & hot lockfiles",
    "Repeated git pull --rebase loops and merge-queue retries on go.sum / package-lock.json",
    "Server-side merge_on_submit + .gitslice/merge.yaml hot-file recheck rules (330 -> 0 client retries)"
  ],
  [
    "Multi-harness config & code search",
    "Per-tool dotfiles copied across worktrees; local grep or drifting RAG indexes",
    "Checked-in .gitslice/agent.yaml + commit-exact MCP tools (codebase_map, search_code, find_symbols)"
  ],
  [
    "Zero-server local simplicity",
    "Built into Git; works 100% offline with zero external services",
    "Requires a Gitslice server (hosted or self-hosted) for sync and submit"
  ]
];

const benchmarkRows: Array<[string, string, string]> = [
  [
    "100 Linux kernel workspaces (97,390 files)",
    "238.93 GiB (git worktree)",
    "5.68 GiB CoW (97.6% less) · 6.84 GiB lazy (gs status 29 ms)"
  ],
  [
    "100k files + 25% hot lockfiles (12 concurrent agents, 160 landings)",
    "330 client retries (strict base checks, hot p95 3.98 s, disjoint p50 171 ms)",
    "0 client retries, 108 automatic rechecks, 0 silent unverified merges, 30.1 landings/s (disjoint p50 93 ms)"
  ],
  [
    "1M files / 10k dirs on PostgreSQL",
    "Full clone & status degrade linearly with working-tree size",
    "read_file p50 1.70 ms · slice_list_files 2.98 ms · 11.4 landings/s"
  ]
];

export function VsWorktreesDoc() {
  return (
    <div>
      <PageHeader
        description="Plain git worktree works great for a couple of local branches. Once you scale to 10–100+ parallel coding agents or large monorepos, disk duplication, rebase loops, and stale context hit hard. Here is how Gitslice compares — including when to stick with git worktree."
        section="vs-worktrees"
        title="vs. Git Worktrees"
      />

      <DocSectionCard id="comparison" title="Side-by-side comparison">
        <p>
          Every <InlineCode>git worktree</InlineCode> shares the <InlineCode>.git/objects</InlineCode>{" "}
          pack store, but still writes a full copy of the checked-out files and index for each
          workspace. Gitslice pairs a single content-addressed local object cache with filesystem
          copy-on-write cloning (APFS <InlineCode>clonefile</InlineCode> / Linux XFS &amp; Btrfs{" "}
          <InlineCode>FICLONE</InlineCode>) or on-demand <DocLink section="lazy">lazy mounts</DocLink>,
          plus server-side parallel landing.
        </p>
        <DocTable
          ariaLabel="Git worktrees versus Gitslice comparison"
          head={["Dimension", "git worktree", "Gitslice"]}
          rows={comparisonRows}
        />
      </DocSectionCard>

      <DocSectionCard id="benchmarks" title="Measured benchmarks">
        <p>
          Numbers below come from reproducible customer-shape benchmark runs on real PostgreSQL and
          the 97,390-file Linux kernel tree (<InlineCode>sandbox/linux</InlineCode>). See the full
          methodology in{" "}
          <Link
            className="font-medium text-zinc-950 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-500 dark:text-zinc-100 dark:decoration-zinc-700"
            params={{ slug: "self-hosting-agent-scale" }}
            to="/blogs/$slug"
          >
            Self-Hosting Gitslice at Agent Scale
          </Link>{" "}
          and{" "}
          <Link
            className="font-medium text-zinc-950 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-500 dark:text-zinc-100 dark:decoration-zinc-700"
            params={{ slug: "cow-shared-storage-workspaces" }}
            to="/blogs/$slug"
          >
            Copy-on-Write Shared-Storage Workspaces
          </Link>
          .
        </p>
        <DocTable
          ariaLabel="Measured disk, latency, and hot-file contention benchmarks"
          head={["Workload", "Standard Git / strict base", "Gitslice"]}
          rows={benchmarkRows}
        />
      </DocSectionCard>

      <DocSectionCard id="when-git-worktree" title="When plain git worktree is better">
        <p>
          We do not think every repo needs another tool. Stick with plain{" "}
          <InlineCode>git worktree</InlineCode> when:
        </p>
        <ul className="space-y-2.5">
          <BulletPoint label="Small repo, 1–3 concurrent sessions:">
            If your repo is a few thousand files and you only run two or three agents locally,{" "}
            <InlineCode>git worktree</InlineCode> has zero setup and negligible disk overhead.
          </BulletPoint>
          <BulletPoint label="Strictly offline or local-only workflows:">
            Gitslice uses a central server (hosted or self-hosted) to coordinate slices, changesets,
            and parallel landings. If you need disconnected local commit trees without a server, Git
            is the right tool.
          </BulletPoint>
          <BulletPoint label="Tools that hardcode .git/ internals:">
            Gitslice workspaces intentionally omit <InlineCode>.git/</InlineCode> (using{" "}
            <InlineCode>.gitslice/hooks.yaml</InlineCode> for local hooks and Git smart-HTTP mirrors
            for Git compatibility). If a build script inspects <InlineCode>.git/HEAD</InlineCode>{" "}
            directly and cannot be adapted, keep a standard Git clone for that step.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="side-by-side" title="Run alongside GitHub PRs">
        <p>
          You do not have to migrate your team off GitHub to eliminate worktree disk bloat or
          rebase loops. Follow your existing GitHub repository with a{" "}
          <DocLink section="mirrors">Git mirror</DocLink> and let agents land through normal GitHub
          PRs (<InlineCode>--open-prs</InlineCode>):
        </p>
        <CommandBlock label="try Gitslice alongside GitHub" lang="bash">{`# 1. Install gs + the official Agent Skill
curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh

# 2. Spin up a CoW workspace (or kext-less macOS NFSv3 / Linux FUSE3 lazy mount)
gs init sandbox/linux ~/work/linux-cow
gs init --lazy sandbox/linux ~/work/linux-lazy

# 3. Or follow an existing GitHub repo and keep landing via GitHub PRs
gs slice mirror set acme/app --url https://github.com/acme/app.git --mode follower --open-prs`}</CommandBlock>
        <p>
          Next: configure multi-agent harnesses in{" "}
          <DocLink section="agents">Agents &amp; MCP</DocLink>, inspect every{" "}
          <InlineCode>.gitslice/*.yaml</InlineCode> schema in the{" "}
          <DocLink section="config">Config Reference</DocLink>, or read{" "}
          <Link
            className="font-medium text-zinc-950 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-500 dark:text-zinc-100 dark:decoration-zinc-700"
            params={{ slug: "agent-harnesses-in-large-codebases" }}
            to="/blogs/$slug"
          >
            Coding Agents in Large Codebases
          </Link>
          .
        </p>
      </DocSectionCard>
    </div>
  );
}
