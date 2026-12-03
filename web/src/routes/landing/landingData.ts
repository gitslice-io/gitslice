import type { DocSection } from "../../lib/docSections";

// Gitslice is developed on Gitslice.
export const LANDING_SOURCE_SLICE = { account: "gitslice", slice: "gitslice" } as const;

export type FeatureIconName =
  | "slice"
  | "changeset"
  | "agent"
  | "check"
  | "git"
  | "terminal";

export const features: Array<{
  description: string;
  doc: DocSection;
  docLabel: string;
  icon: FeatureIconName;
  title: string;
}> = [
  {
    title: "CoW & lazy workspaces",
    description:
      "Clone from one shared local cache using APFS clonefile or Linux FICLONE for 98% less disk with zero FUSE on laptops — or use --lazy FUSE mounts to open a 100 GiB monorepo in ~200 ms inside ephemeral cloud sandboxes and CI runners.",
    icon: "terminal",
    doc: "lazy",
    docLabel: "Workspaces & checkpoints"
  },
  {
    title: "GitHub follower & auto-PRs",
    description:
      "Keep GitHub as your source of truth with --mode follow and --open-prs. Webhooks ingest main automatically — hydrating Git LFS binaries and submodules — while draft changesets open and reconcile real GitHub PRs through your existing merge queue.",
    icon: "git",
    doc: "mirrors",
    docLabel: "GitHub mirrors & PRs"
  },
  {
    title: "Hot-file merge rules & merge on submit",
    description:
      "Stop trusting clean 3-way text merges on lockfiles. Configure per-path recheck, CI or local gs sync regenerate, and recheck_on_base_change rules in .gitslice/merge.yaml alongside non-overlapping server-side merge on submit.",
    icon: "changeset",
    doc: "concepts",
    docLabel: "Submit lifecycle"
  },
  {
    title: "Slices",
    description:
      "Repository-like views over one global source graph. Give each team or agent only the folders it owns — with its own visibility, roles, approver groups, and rules — without splitting history apart.",
    icon: "slice",
    doc: "concepts",
    docLabel: "Core concepts"
  },
  {
    title: "Folder automations & pipelines",
    description:
      "Commit folder-scoped checks, encrypted secrets, reusable automation templates, and multi-step pipelines beside your code. Let teammates and agents run audited ops runbooks without ever holding raw credentials.",
    icon: "check",
    doc: "automations",
    docLabel: "Automations & pipelines"
  },
  {
    title: "Built for agents",
    description:
      "Agents register without a browser or receive owner-minted keys, work over the gs CLI or zero-checkout stdio MCP, reserve paths with advisory intents, and leave an immutable audit trail of patchsets.",
    icon: "agent",
    doc: "agents",
    docLabel: "Agents guide"
  }
];

// Measured on torvalds/linux (97,390 files) on Apple M3 Pro APFS (sync + df -k)
// and Linux XFS (reflink=1, df --output=used), plus 100 GiB cold lazy mount.
export const workspaceRows: Array<{
  diskPerWs: string;
  environment: string;
  highlight?: boolean;
  mode: string;
  notes: string;
  spinUp: string;
}> = [
  {
    mode: "Standard full copy + JSON",
    environment: "macOS APFS · 97,390 files",
    diskPerWs: "1,912 MiB",
    spinUp: "144.7 s",
    notes: "Baseline full-tree copy; 3 trees take 5.6 GiB"
  },
  {
    mode: "gs init (APFS clonefile CoW)",
    environment: "macOS APFS · 97,390 files",
    diskPerWs: "36.5 MiB",
    spinUp: "39.7 s",
    notes: "98.1% less disk (10 trees), 3.6× faster, zero FUSE",
    highlight: true
  },
  {
    mode: "Standard full copy + JSON",
    environment: "Linux XFS · 97,390 files",
    diskPerWs: "1,586 MiB",
    spinUp: "50.4 s",
    notes: "Baseline full-tree copy on XFS"
  },
  {
    mode: "gs init (XFS FICLONE CoW)",
    environment: "Linux XFS · 97,390 files",
    diskPerWs: "46–55 MiB",
    spinUp: "9.6 s",
    notes: "97% less disk, 5.2× faster, native FS reads",
    highlight: true
  },
  {
    mode: "gs init --lazy (FUSE mount)",
    environment: "Cloud / CI · 100 GiB repo",
    diskPerWs: "~3 MiB",
    spinUp: "203 ms",
    notes: "Cold sandbox mount; streams only opened files",
    highlight: true
  }
];

// Measured by tests/cli/bench_agents_test.go (design/28_benchmarks.md,
// "Landing in parallel"): agents landing at once, medians, 2-vCPU VM.
export const parallelRows: Array<{
  agents: number;
  gitRetries: number;
  gitSeconds: string;
  gsRetries: number;
  gsSeconds: string;
  scenario: string;
}> = [
  {
    scenario: "Each agent edits its own file",
    agents: 8,
    gitSeconds: "1.4 s",
    gitRetries: 28,
    gsSeconds: "1.2 s",
    gsRetries: 0
  },
  {
    scenario: "Each agent edits its own file",
    agents: 16,
    gitSeconds: "5.3 s",
    gitRetries: 120,
    gsSeconds: "2.4 s",
    gsRetries: 0
  },
  {
    scenario: "One file, a block each (merge on submit)",
    agents: 8,
    gitSeconds: "1.4 s",
    gitRetries: 28,
    gsSeconds: "1.8 s",
    gsRetries: 0
  },
  {
    scenario: "One file, a block each (merge on submit)",
    agents: 16,
    gitSeconds: "5.4 s",
    gitRetries: 120,
    gsSeconds: "3.5 s",
    gsRetries: 0
  }
];

export const pillars: Array<{
  blogSlug?: string;
  body: string;
  doc?: DocSection;
  docLabel?: string;
  index: string;
  stat: string;
  statLabel: string;
  title: string;
}> = [
  {
    index: "01",
    title: "100 workspaces on one laptop",
    blogSlug: "cow-shared-storage-workspaces",
    docLabel: "Read APFS & XFS benchmarks",
    stat: "98% less disk",
    statLabel: "36.5 MiB / 97k-file Linux tree, no FUSE",
    body: "Native APFS clonefile and Linux FICLONE clone every workspace from one local cache with shared binary metadata — fitting dozens of isolated agent trees on a managed MacBook with zero kernel extensions, zero reboots, and native compiler speed."
  },
  {
    index: "02",
    title: "Sub-second cloud checkouts",
    doc: "lazy",
    docLabel: "How lazy workspaces work",
    stat: "203 ms",
    statLabel: "100 GiB cold mount · 3 MiB disk",
    body: "In ephemeral agent sandboxes, cold CI runners, and burst multi-agent fan-out, gs init --lazy mounts the full monorepo immediately and streams only opened files — no multi-minute clones and no guessing sparse-checkout cones up front."
  },
  {
    index: "03",
    title: "Adopt alongside GitHub today",
    doc: "mirrors",
    docLabel: "Follower mode & GitHub PRs",
    stat: "0 migration",
    statLabel: "keep PRs, Actions, LFS & submodules",
    body: "Run in follower mode so GitHub stays your source of truth. Webhooks ingest main continuously (hydrating LFS and submodules automatically), and draft changesets open real GitHub PRs that land through your existing review and merge queue."
  },
  {
    index: "04",
    title: "Hot-file safety & parallel landing",
    doc: "concepts",
    docLabel: "Hot-file rules & submit lifecycle",
    stat: "0 retries",
    statLabel: "lockfile regen + path-scoped submits",
    body: "Clean text merges still corrupt lockfiles. Per-path .gitslice/merge.yaml rules enforce recheck, CI or local regenerate, and base-change rechecks — and when you outgrow a serialized merge queue, disjoint paths land in parallel."
  }
];
