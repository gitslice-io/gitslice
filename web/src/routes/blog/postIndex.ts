export interface BlogPostMeta {
  slug: string;
  title: string;
  dek: string;
  date: string;
  readingMinutes: number;
  category: string;
  tags: string[];
  keywords: string[];
  image: string;
  imageAlt: string;
  highlights: string[];
}

export interface BlogPost extends BlogPostMeta {
  markdown: string;
}

export const blogPostIndex: BlogPostMeta[] = [
  {
    slug: "self-hosting-agent-scale",
    title: "Self-hosting Gitslice: give 2,000 coding agents an instant interface to your existing Git repo",
    dek: "Run Gitslice in your own VPC or Kubernetes cluster with any OIDC provider, any S3-compatible store, and PostgreSQL — mounting a 100 GiB monorepo in 203 ms, landing 1,000–2,000 concurrent agents at up to 297.9 commits/s, and continuously mirroring every change back to Git.",
    date: "2026-12-01",
    readingMinutes: 5,
    category: "Self-Hosting",
    tags: ["self-hosting", "agents", "benchmarks"],
    keywords: [
      "Gitslice",
      "self-hosted Git",
      "coding agents",
      "AI agent source control",
      "monorepo scaling",
      "Docker Compose",
      "Kubernetes Helm",
      "OIDC authentication",
      "S3 object storage",
      "PostgreSQL",
      "Git mirror",
      "lazy workspace",
      "concurrent commits benchmark"
    ],
    image: "/blog/og/self-hosting-agent-scale.png",
    imageAlt: "Self-hosting Gitslice for 2,000 concurrent coding agents with 203 ms cold mount and 297.9 commits/s throughput",
    highlights: ["2,000 agents · 0 errors", "297.9 commits/s", "203 ms · 100 GiB mount"]
  },
  {
    slug: "github-actions-ci-gating",
    title: "Keep your GitHub Actions, try Gitslice with zero risk",
    dek: "Draft changeset mirroring pushes every open patchset to a temporary branch on GitHub, runs your existing GitHub Actions workflows, and gates gs submit on the result — so teams can adopt Gitslice in minutes without rewriting CI or leaving GitHub behind.",
    date: "2026-11-30",
    readingMinutes: 6,
    category: "CI & GitHub",
    tags: ["ci", "git", "feature"],
    keywords: [
      "Gitslice",
      "GitHub Actions",
      "CI gating",
      "draft changeset mirroring",
      "Git compatibility",
      "pull request migration",
      "continuous integration",
      "branch protection",
      "monorepo CI",
      "gs submit"
    ],
    image: "/blog/og/github-actions-ci-gating.png",
    imageAlt: "Keep your GitHub Actions workflows and gate gs submit with draft changeset mirroring on Gitslice",
    highlights: ["Draft mirroring", "Zero CI rewrite", "Gated gs submit"]
  },
  {
    slug: "stacked-changesets",
    title: "Stacked changesets without branches: server-side restacking, instant reorders, and zero wasted CI",
    dek: "Break large features into small, reviewable changesets that stack natively on the server — with one-command reorders, guided bottom-up conflict resolution, automatic child promotion as layers land, and cryptographic check reuse so pure restacks never re-run passing CI.",
    date: "2026-11-29",
    readingMinutes: 6,
    category: "Workflows",
    tags: ["changesets", "feature", "agents"],
    keywords: [
      "Gitslice",
      "stacked changesets",
      "stacked diffs",
      "stacked PRs",
      "branchless workflow",
      "server-side restacking",
      "code review",
      "CI check reuse",
      "conflict resolution",
      "agent workflows"
    ],
    image: "/blog/og/stacked-changesets.png",
    imageAlt: "Stacked changesets without branches: server-side restacking, instant reorders, and cryptographic CI check reuse on Gitslice",
    highlights: ["Server-side restack", "1-command reorder", "Zero wasted CI"]
  },
  {
    slug: "folder-automations",
    title: "Folder automations: event workflows, safe manual runbooks, reusable templates, and pipelines",
    dek: "Define folder-scoped automations right beside your code in .gitslice/automations.yaml — from event hooks and isolated shell runbooks to version-pinned reusable templates and multi-step pipelines — without ever handing raw secrets to contributors or agents.",
    date: "2026-11-21",
    readingMinutes: 5,
    category: "Automations",
    tags: ["automations", "feature"],
    keywords: [
      "Gitslice",
      "folder automations",
      "monorepo workflows",
      "automations.yaml",
      "safe runbooks",
      "encrypted secrets",
      "reusable templates",
      "CI/CD pipelines",
      "agent security",
      "event hooks"
    ],
    image: "/blog/og/folder-automations.png",
    imageAlt: "Folder-scoped automations in .gitslice/automations.yaml with isolated runbooks, templates, and encrypted secrets",
    highlights: ["Folder-scoped YAML", "No raw secrets", "Reusable pipelines"]
  },
  {
    slug: "what-we-learned-from-abfs",
    title: "What we learned from Google's ABFS: smaller syncs, a bounded cache, faster deletes",
    dek: "We compared lazy workspaces with the virtual file system Android engineers use for huge source trees. Syncs now transfer only changed files, local caches stay bounded, and deleting 10,000 files in a mount dropped from 15.9 s to 2.6 s.",
    date: "2026-11-18",
    readingMinutes: 6,
    category: "Performance",
    tags: ["performance", "lazy-workspaces"],
    keywords: [
      "Gitslice",
      "ABFS",
      "virtual file system",
      "FUSE mount",
      "lazy workspaces",
      "monorepo performance",
      "bounded cache",
      "incremental sync",
      "fast file deletes",
      "Android build file system"
    ],
    image: "/blog/og/what-we-learned-from-abfs.png",
    imageAlt: "Lazy workspace performance improvements inspired by Google ABFS: incremental syncs, bounded cache, and 6x faster deletes",
    highlights: ["15.9 s → 2.6 s deletes", "Bounded local cache", "Delta-only syncs"]
  },
  {
    slug: "slice-git-mirrors",
    title: "Back up any slice to GitHub with one setting",
    dek: "Keep an automatic copy of any slice in a GitHub repository — or any Git host. Every landing and tag pushes within seconds, with nothing to maintain and no force-pushes.",
    date: "2026-11-14",
    readingMinutes: 4,
    category: "Git Compatibility",
    tags: ["git", "feature"],
    keywords: [
      "Gitslice",
      "Git mirror",
      "GitHub backup",
      "automatic Git push",
      "monorepo slicing",
      "Git synchronization",
      "fast-forward push",
      "zero vendor lock-in",
      "slice export"
    ],
    image: "/blog/og/slice-git-mirrors.png",
    imageAlt: "Automatic slice Git mirrors pushing every landing and tag to GitHub or any Git host with no force-pushes",
    highlights: ["One-setting mirror", "Seconds to push", "No force-pushes"]
  },
  {
    slug: "pando-style-git-covers",
    title: "What we borrowed from OpenAI's Pando: a cold clone from a timeout to 5 seconds",
    dek: "Fresh clones used to read every historical file on the fly and time out past 100 s. Prebuilt compressed covers and single-request CI checkouts fixed it: 5.1 s for a cold clone, and 1 request for a CI checkout.",
    date: "2026-11-03",
    readingMinutes: 6,
    category: "Performance",
    tags: ["performance", "git"],
    keywords: [
      "Gitslice",
      "OpenAI Pando",
      "Git clone performance",
      "cold clone optimization",
      "packfile covers",
      "single-request CI checkout",
      "Git HTTP protocol",
      "monorepo clone speed",
      "zstd compression"
    ],
    image: "/blog/og/pando-style-git-covers.png",
    imageAlt: "Pando-style prebuilt compressed Git covers cutting cold clones from 100s+ timeouts to 5.1 seconds on Gitslice",
    highlights: ["100s+ → 5.1 s clone", "1-request CI checkout", "Prebuilt covers"]
  },
  {
    slug: "benchmarking-gitslice-against-git",
    title: "Benchmarking Gitslice against Git: where we win, where we lose, and what 455 seconds taught us",
    dek: "We timed import, commit, and checkout against Git on identical fixtures. Focused slice checkouts already beat Git, bulk import is still 3x slower, and removing per-file round trips cut a real-network checkout from 455 s to 2.7 s.",
    date: "2026-10-15",
    readingMinutes: 6,
    category: "Benchmarks",
    tags: ["performance", "benchmarks"],
    keywords: [
      "Gitslice",
      "Git benchmark",
      "version control benchmarks",
      "slice checkout speed",
      "monorepo checkout",
      "network latency optimization",
      "Git vs Gitslice",
      "commit performance",
      "bulk import benchmark"
    ],
    image: "/blog/og/benchmarking-gitslice-against-git.png",
    imageAlt: "Benchmarking Gitslice against Git: focused slice checkouts and cutting real-network checkout from 455 s to 2.7 s",
    highlights: ["455 s → 2.7 s checkout", "Beats Git on slices", "Reproducible suite"]
  },
  {
    slug: "agent-scale-source-control",
    title: "Source control at agent scale: Scion, Origin, and Gitslice",
    dek: "Anthropic built an internal VCS for coding agents, and Cursor built a Git forge around them. Here is where Gitslice fits — slices over one source graph, Git at the edges, open source — and how to point your agents at it.",
    date: "2026-10-13",
    readingMinutes: 5,
    category: "Agents",
    tags: ["agents", "architecture"],
    keywords: [
      "Gitslice",
      "agent-scale source control",
      "coding agents VCS",
      "Anthropic Scion",
      "Cursor Origin",
      "open source VCS",
      "parallel AI agents",
      "source graph",
      "Git-compatible VCS"
    ],
    image: "/blog/og/agent-scale-source-control.png",
    imageAlt: "Source control at agent scale: comparing Scion, Origin, and Gitslice slices over one source graph",
    highlights: ["One source graph", "Git at the edges", "Open source"]
  },
  {
    slug: "native-source-graph",
    title: "A native source graph, with Git at the boundary",
    dek: "Gitslice does not run a Git server underneath. Inside, it is one content-addressed source graph indexed for overlapping views and per-path concurrency, with Git projected at the edges.",
    date: "2026-08-19",
    readingMinutes: 6,
    category: "Architecture",
    tags: ["architecture", "storage"],
    keywords: [
      "Gitslice",
      "native source graph",
      "content-addressed storage",
      "per-path concurrency",
      "overlapping slices",
      "Git projection",
      "monorepo architecture",
      "version control internals",
      "distributed VCS"
    ],
    image: "/blog/og/native-source-graph.png",
    imageAlt: "Gitslice native source graph architecture: content-addressed storage, overlapping slices, and Git at the boundary",
    highlights: ["Content-addressed", "Per-path concurrency", "Git at the boundary"]
  }
];

const postMarkdownLoaders: Record<string, () => Promise<{ markdown: string }>> = {
  "self-hosting-agent-scale": () => import("./content/self-hosting-agent-scale"),
  "github-actions-ci-gating": () => import("./content/github-actions-ci-gating"),
  "stacked-changesets": () => import("./content/stacked-changesets"),
  "folder-automations": () => import("./content/folder-automations"),
  "what-we-learned-from-abfs": () => import("./content/what-we-learned-from-abfs"),
  "slice-git-mirrors": () => import("./content/slice-git-mirrors"),
  "pando-style-git-covers": () => import("./content/pando-style-git-covers"),
  "benchmarking-gitslice-against-git": () => import("./content/benchmarking-gitslice-against-git"),
  "agent-scale-source-control": () => import("./content/agent-scale-source-control"),
  "native-source-graph": () => import("./content/native-source-graph")
};

export function getPostMeta(slug: string): BlogPostMeta | undefined {
  return blogPostIndex.find((post) => post.slug === slug);
}

export async function loadPostMarkdown(slug: string): Promise<string | undefined> {
  const loader = postMarkdownLoaders[slug];
  if (!loader) {
    return undefined;
  }
  const mod = await loader();
  return mod.markdown;
}

export async function loadPost(slug: string): Promise<BlogPost | undefined> {
  const meta = getPostMeta(slug);
  if (!meta) {
    return undefined;
  }
  const markdown = await loadPostMarkdown(slug);
  if (markdown === undefined) {
    return undefined;
  }
  return { ...meta, markdown };
}
