import { Link } from "@tanstack/react-router";

import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  docTextLinkClass,
  InlineCode,
  PageHeader
} from "./DocParts";

const comparisonRows: Array<[string, string, string]> = [
  [
    "Parallel workspaces",
    "Each worktree duplicates the full working tree and index on disk and requires its own unique branch.",
    "Branchless workspaces share one local object cache via OS copy-on-write (no FUSE required), or mount on demand with --lazy (kext-less local NFSv3 on macOS, FUSE3 on Linux)."
  ],
  [
    "Stacked changes",
    "One branch per layer; manual git rebase --onto, --force-with-lease, and PR base retargeting.",
    "Server-side changeset stacks across any workspace (gs create --base, gs move --onto) with automatic restacking and zero force-pushes."
  ],
  [
    "Concurrent edits & lockfiles",
    "Line-based diff3 and raw <<<<<<< conflict markers; parallel agents retry on main and hot lockfiles.",
    "Built-in 48-language AST auto-merge, server-side merge on submit, per-path .gitslice/merge.yaml lockfile rules, and structured symbol-level conflicts when resolution is genuinely needed."
  ],
  [
    "Access & blast radius",
    "Repo-wide SSH keys or Git tokens shared across every checkout.",
    "Path-scoped slices, safe contributor roles, and short-lived capability leases bounded to exact path globs and changeset quotas."
  ],
  [
    "Large-repo search & context",
    "Full clone or manual sparse-checkout per worktree; local grep or external indexes that drift behind main.",
    "Path-scoped slices with automatic ancestor guide inheritance, commit-exact code search (gs search, web UI, and MCP), plus zero-checkout MCP tools for small edits."
  ],
  [
    "GitHub compatibility",
    "Native GitHub workflow.",
    "Optional follower mode with auto-opened GitHub PRs (hydrating LFS & submodules), push mirroring back to GitHub, and read-only Git smart-HTTP clones."
  ],
  [
    "Offline simplicity",
    "Built into Git; works 100% offline with zero external services.",
    "Requires a Gitslice server (hosted or self-hosted) to coordinate sync, checks, and landings."
  ]
];

const benchmarkRows: Array<[string, string, string]> = [
  [
    "100 Linux workspaces",
    "238.93 GiB across 100 git worktree checkouts (97,390 files each)",
    "5.68 GiB CoW (97.6% less) · 6.84 GiB lazy (gs status 29 ms)"
  ],
  [
    "100 GiB cold sandbox",
    "Full or partial clone scales with repo size before first read",
    "~203 ms cold --lazy mount (~3 MiB local footprint; streams only opened files)"
  ],
  [
    "Hot lockfiles (12 agents)",
    "330 client retries across 160 landings (strict base, hot p95 3.98 s)",
    "0 client retries · 108 automatic rechecks · 30.1 landings/s (disjoint p50 93 ms)"
  ],
  [
    "AST merge (66 scenarios)",
    "0/42 clean on concurrent edits · 22/24 semantic hazards caught (2 false negatives)",
    "42/42 (100%) clean · 24/24 (0 false negatives) hazards caught across 15 formats"
  ],
  [
    "1M-file monorepo",
    "Clone and git status degrade linearly with working-tree size",
    "read_file p50 1.70 ms · slice_list_files 2.98 ms · 11.4 landings/s on PostgreSQL"
  ]
];

export function VsWorktreesDoc() {
  return (
    <div>
      <PageHeader
        description="Git was designed for one developer working on a few local branches at a time. Gitslice is built for what happens next: parallel coding agents, large repositories, and scoped safety — while keeping GitHub in the loop whenever you want."
        section="vs-worktrees"
        title="vs. Git"
      />

      <DocSectionCard id="the-shift" title="Why Git hurts at agent scale">
        <p>
          Git and <InlineCode>git worktree</InlineCode> are extraordinary tools for their original
          shape: a developer juggling a couple of branches locally, offline-first. Nothing in
          Gitslice tries to fight that.
        </p>
        <p>
          What changed is concurrency. Once a team runs 10 to 100+ parallel coding agents — or works
          inside a large multi-folder repository — four assumptions in Git turn into daily
          operational tax:
        </p>
        <ul className="space-y-2.5">
          <BulletPoint label="Checkout duplication:">
            Every <InlineCode>git worktree</InlineCode> duplicates the entire checked-out tree and
            index on disk and forces a unique branch name per session.
          </BulletPoint>
          <BulletPoint label="Rebase and merge-queue churn:">
            Dependent work turns into manual <InlineCode>git rebase --onto</InlineCode>,
            force-pushes, and PR retargeting. When many agents land against{" "}
            <InlineCode>main</InlineCode>, line-based <InlineCode>diff3</InlineCode> and hot
            lockfiles trap them in retry loops.
          </BulletPoint>
          <BulletPoint label="Repo-wide credentials:">
            Standard Git tokens and SSH keys grant write access to the whole repository, widening
            the blast radius of any autonomous agent mistake.
          </BulletPoint>
          <BulletPoint label="Clone-first code search:">
            Inspecting symbols or editing a single folder still pushes humans and agents to clone
            and index the whole repository locally.
          </BulletPoint>
        </ul>
        <p>
          You do not need a flag-day migration off GitHub to solve these problems. Gitslice can{" "}
          <DocLink section="mirrors">follow an existing GitHub repository</DocLink> so agents get
          fast, scoped workspaces while your team keeps reviewing and merging normal GitHub PRs —
          or you can land natively on Gitslice and fast-forward mirror back to GitHub.
        </p>
      </DocSectionCard>

      <DocSectionCard id="comparison" title="Side-by-side comparison">
        <p>
          How standard Git and <InlineCode>git worktree</InlineCode> compare against Gitslice across
          workspaces, stacking, merging, permissions, and search:
        </p>
        <DocTable
          ariaLabel="Git and git worktree versus Gitslice comparison"
          head={["Area", "Git / git worktree", "Gitslice"]}
          rows={comparisonRows}
        />
      </DocSectionCard>

      <DocSectionCard id="multi-workspace-workflow" title="Parallel workflow, side by side">
        <p>
          Compare running two dependent agent tasks in parallel — setting up isolated checkouts,
          stacking the second change onto the first, landing through checks, and cleaning up:
        </p>
        <CommandBlock
          label="git worktree multi-agent workflow"
          lang="bash"
          title="Git + git worktree (branches, manual rebase, PR loop)"
        >{`# 1. Create a unique branch and full working-tree copy per agent
git worktree add ../wt-a -b agent/a
git worktree add ../wt-b -b agent/b

# 2. Stack Agent B onto Agent A manually and retarget its PR base
git -C ../wt-b rebase --onto agent/a main
git -C ../wt-b push --force-with-lease -u origin agent/b
gh pr edit --base agent/a

# 3. Push, open PR, watch CI, loop on rebases/diff3 conflicts, merge, clean up
git -C ../wt-a push -u origin agent/a && gh pr create --fill
gh pr checks --watch && gh pr merge --rebase
git worktree remove ../wt-a && git branch -D agent/a`}</CommandBlock>
        <CommandBlock
          label="Gitslice multi-workspace workflow"
          lang="bash"
          title="Gitslice (scoped lease, branchless workspaces, server stack, one-shot submit)"
        >{`# 1. Optional: issue a short-lived capability lease scoped to one path glob
gs auth keys create --slice acme/app --write-path "app/auth/**" --max-changesets 1 --expires 30m

# 2. Open branchless parallel workspaces (CoW cache or --lazy mount)
gs init acme/app ./work-a
gs init acme/app ./work-b

# 3. Stack or reparent changesets across workspaces on the server
gs -C ./work-b create --base <cs-a> -m "Add billing retries"
gs move <cs-c> --onto <cs-b>

# 4. Land in one shot (server AST merge + required CI) and remove the workspace
gs -C ./work-a create --all -m "Harden token validation" --submit && gs workspace delete ./work-a`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="No branch choreography:">
            Multiple workspaces check out the same slice without inventing branch names, and any
            open draft can be materialized directly into a fresh directory with{" "}
            <InlineCode>gs init --changeset &lt;id&gt;</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Least-privilege guardrails by default:">
            Bind an agent&apos;s key to specific path globs, changeset limits, and short TTLs — or
            assign the <InlineCode>contributor</InlineCode> role so agents can upload patchsets and
            run CI while a human still approves before submit.
          </BulletPoint>
          <BulletPoint label="Skip local checkouts for small edits:">
            For targeted lookups, config changes, or surgical patches that do not need a local
            build, use commit-exact <InlineCode>gs search</InlineCode> or the zero-checkout{" "}
            <DocLink section="agents">MCP server</DocLink> without initializing a workspace at all.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="benchmarks" title="What it looks like at scale">
        <p>
          Numbers below come from reproducible runs on the 97,390-file Linux kernel tree (
          <InlineCode>sandbox/linux</InlineCode>), real PostgreSQL, and a 66-scenario multi-language
          merge corpus. Full methodology:{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "cow-shared-storage-workspaces" }}
            to="/blogs/$slug"
          >
            Copy-on-Write Shared-Storage Workspaces
          </Link>
          ,{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "self-hosting-agent-scale" }}
            to="/blogs/$slug"
          >
            Self-Hosting Gitslice at Agent Scale
          </Link>
          , and{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "ast-merge-for-coding-agents" }}
            to="/blogs/$slug"
          >
            Fail-Safe AST Merge Across 48 Languages
          </Link>
          .
        </p>
        <DocTable
          ariaLabel="Measured workspace, startup, merge, and scale benchmarks"
          head={["Workload", "Git / strict base", "Gitslice"]}
          rows={benchmarkRows}
        />
      </DocSectionCard>

      <DocSectionCard id="when-git-worktree" title="When plain Git is better">
        <p>
          Not every repository needs another layer of infrastructure. Stick with plain Git and{" "}
          <InlineCode>git worktree</InlineCode> when:
        </p>
        <ul className="space-y-2.5">
          <BulletPoint label="Small repo, 1–3 concurrent sessions:">
            If your repo is a few thousand files and you only run two or three local sessions,{" "}
            <InlineCode>git worktree</InlineCode> has zero setup and negligible disk overhead.
          </BulletPoint>
          <BulletPoint label="Strictly offline or local-only work:">
            Gitslice uses a central server (hosted or self-hosted) to coordinate slices, stacks, and
            landings. If you need disconnected local commit trees without a server, Git is the right
            tool.
          </BulletPoint>
          <BulletPoint label="Tooling that reads .git/ internals directly:">
            Gitslice workspaces intentionally omit <InlineCode>.git/</InlineCode> (using{" "}
            <InlineCode>.gitslice/hooks.yaml</InlineCode> for local hooks and Git smart-HTTP for Git
            clients). If a build script inspects <InlineCode>.git/HEAD</InlineCode> directly and
            cannot be adapted, keep a standard Git clone for that step.
          </BulletPoint>
          <BulletPoint label="Your current PR workflow is already fast:">
            If you are not hitting worktree bloat, merge-queue retries, or agent permission limits,
            plain Git and GitHub are simpler.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="side-by-side" title="Start alongside GitHub">
        <p>
          You can try Gitslice in 60 seconds without moving a single repository, or follow an
          existing GitHub repo so teammates keep reviewing normal GitHub PRs:
        </p>
        <CommandBlock label="try Gitslice alongside GitHub" lang="bash">{`# 1. Install gs + the official Agent Skill
curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh

# 2. Try a CoW or --lazy workspace on the 97k-file Linux kernel slice
gs init sandbox/linux ~/work/linux-cow
gs init --lazy sandbox/linux ~/work/linux-lazy

# 3. Or follow an existing GitHub repo and keep landing through GitHub PRs
gs slice mirror set acme/app --url https://github.com/acme/app.git --mode follow --open-prs`}</CommandBlock>
        <p>
          Next: map your Git habits in <DocLink section="git-users">For Git Users</DocLink>, pick a
          GitHub rollout mode in <DocLink section="mirrors">Git Mirrors</DocLink>, configure agent
          guardrails and MCP in <DocLink section="agents">Agents</DocLink>, or read{" "}
          <Link
            className={docTextLinkClass}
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
