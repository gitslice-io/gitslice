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
    "Cross-workspace stacking",
    "Unique branch per worktree; manual git rebase --onto, --force-with-lease, and PR base retargeting",
    "Branchless workspaces; gs create --base <cs> and gs move <cs> --onto <other-cs> stack across workspaces on the server"
  ],
  [
    "AST-aware auto-merge & conflict hunks",
    "Line-based diff3 (or client-side .gitattributes drivers installed on every machine); raw <<<<<<< text markers",
    "Built-in 48-language pure-Go AST merge + ValidateMerged on server & gs sync, .gitslice/merge.yaml policies, and symbol-enriched ConflictHunks"
  ],
  [
    "Parallel agent landing & hot lockfiles",
    "Repeated git pull --rebase loops and merge-queue retries on go.sum / package-lock.json",
    "Server-side merge_on_submit + .gitslice/merge.yaml hot-file recheck rules (330 -> 0 client retries)"
  ],
  [
    "Per-workspace write isolation (capability leases)",
    "Repo-wide SSH keys or Git tokens shared across every worktree",
    "Task-scoped capability leases via gs auth keys create --slice ... --write-path <glob> --max-changesets 1 --expires 30m"
  ],
  [
    "Multi-harness config & code search",
    "Per-tool dotfiles copied across worktrees; local grep or drifting RAG indexes",
    "Checked-in .gitslice/agent.yaml + commit-exact MCP tools (codebase_map, search_code, find_symbols, find_references, create_changeset, update_changeset op: \"patch\", validate_changeset)"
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
    "AST auto-merge eval (66 scenarios, 15 formats)",
    "0/42 (0%) clean on concurrent edits; 22/24 semantic hazards caught (2 FNs)",
    "42/42 (100%) clean · 24/24 (0 FNs) hazards caught · Go 2,315L 53.3 ms / TS 2,311L 44.6 ms / JSON 1,985L 26.6 ms in-process"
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
        description="Plain git worktree works great for a couple of local branches. Once you scale to 10–100+ parallel coding agents or large monorepos, disk duplication, branch choreography, line-based merge conflicts, and repo-wide tokens hit hard. Here is how Gitslice's multi-workspace workflow compares — including when to stick with git worktree."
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
          plus branchless cross-workspace stacking, built-in AST auto-merge, and task-scoped
          capability leases.
        </p>
        <DocTable
          ariaLabel="Git worktrees versus Gitslice comparison"
          head={["Dimension", "git worktree", "Gitslice"]}
          rows={comparisonRows}
        />
      </DocSectionCard>

      <DocSectionCard id="multi-workspace-workflow" title="Multi-workspace workflow: side by side">
        <p>
          Disk usage is only half the story. When multiple coding agents work concurrently on the
          same repository, friction compounds across checkout setup, stacking dependent changes,
          resolving adjacent edits, scoping credentials, and landing work. Compare the end-to-end
          loop:
        </p>
        <CommandBlock
          label="git worktree multi-agent workflow"
          lang="bash"
          title="git worktree (branches + manual rebase + PR loop)"
        >{`# 1. Every worktree requires its own unique branch (cannot share a branch)
git worktree add ../wt-a -b agent/a
git worktree add ../wt-b -b agent/b

# 2. Stack Agent B onto Agent A manually and retarget its PR base
git -C ../wt-b rebase --onto agent/a main
git -C ../wt-b push --force-with-lease -u origin agent/b
gh pr edit --base agent/a

# 3. Push, open PR, watch checks, loop on rebases/diff3 conflicts, merge, and clean up
git -C ../wt-a push -u origin agent/a && gh pr create --fill
gh pr checks --watch && gh pr merge --rebase
git worktree remove ../wt-a && git branch -D agent/a`}</CommandBlock>
        <CommandBlock
          label="Gitslice multi-workspace workflow"
          lang="bash"
          title="Gitslice (branchless workspaces + server stacking + one-shot submit)"
        >{`# 1. Scope an agent workspace to a single task with an expiring capability lease
gs auth keys create --slice acme/app --write-path "app/auth/**" --max-changesets 1 --expires 30m

# 2. Spin up branchless parallel checkouts (shared object cache) or materialize any draft
gs init acme/app ./work-a
gs init acme/app ./work-b
gs init --changeset <cs-id> ./work-review

# 3. Stack or reparent across workspaces on the server with zero branches
gs -C ./work-b create --base <cs-a> -m "Add billing retries"
gs move <cs-c> --onto <cs-b>

# 4. Land in one shot (server AST auto-merge + required CI checks) and clean up
gs -C ./work-a create --all -m "Harden token validation" --submit && gs workspace delete ./work-a`}</CommandBlock>
        <ul className="space-y-2.5">
          <BulletPoint label="Parallel checkouts with zero branch choreography:">
            <InlineCode>git worktree add ../wt-a -b agent/a</InlineCode> requires a unique branch
            per worktree and refuses to check out the same branch twice. Gitslice workspaces (
            <InlineCode>gs init acme/app ./work-a</InlineCode> and{" "}
            <InlineCode>./work-b</InlineCode>) are branchless, share one local object cache via CoW
            clones or <DocLink section="lazy">lazy mounts</DocLink>, and let you materialize any
            open draft and its stack base directly with{" "}
            <InlineCode>gs init --changeset &lt;id&gt;</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Cross-workspace stacking:">
            Instead of manual <InlineCode>git rebase --onto</InlineCode>,{" "}
            <InlineCode>--force-with-lease</InlineCode>, and PR base retargeting, agents attach and
            reparent changesets across workspaces directly on the server using{" "}
            <InlineCode>gs create --base &lt;any-cs&gt;</InlineCode> and{" "}
            <InlineCode>gs move &lt;cs&gt; --onto &lt;other-cs&gt;</InlineCode> with zero branches.
          </BulletPoint>
          <BulletPoint label="Built-in 48-language AST auto-merge & structured conflict hunks:">
            Git defaults to line-based <InlineCode>diff3</InlineCode> (or client-side{" "}
            <InlineCode>.gitattributes</InlineCode> drivers that must be installed on every machine
            and runner). Gitslice runs pure-Go semistructured AST merge plus post-line-merge{" "}
            <InlineCode>ValidateMerged</InlineCode> across 48 language and format families
            identically in both server <InlineCode>merge_on_submit</InlineCode>/
            <InlineCode>Restack</InlineCode> and local <InlineCode>gs sync</InlineCode>, with
            per-folder <InlineCode>.gitslice/merge.yaml</InlineCode> policies (
            <InlineCode>ast</InlineCode>, <InlineCode>line</InlineCode>,{" "}
            <InlineCode>fail</InlineCode>, <InlineCode>recheck</InlineCode>,{" "}
            <InlineCode>regenerate</InlineCode>; see{" "}
            <DocLink section="config">Config Reference</DocLink>). When a true conflict remains,{" "}
            <InlineCode>gs sync --json</InlineCode> and MCP <InlineCode>get_changeset</InlineCode>{" "}
            return symbol-enriched <InlineCode>ConflictHunk</InlineCode> objects instead of raw{" "}
            <InlineCode>&lt;&lt;&lt;&lt;&lt;&lt;&lt;</InlineCode> markers.
          </BulletPoint>
          <BulletPoint label="One-shot landing & cleanup:">
            Collapse <InlineCode>git push</InlineCode> → <InlineCode>gh pr create</InlineCode> →{" "}
            <InlineCode>gh pr checks --watch</InlineCode> → rebase loop →{" "}
            <InlineCode>gh pr merge</InlineCode> → <InlineCode>git worktree remove</InlineCode> →{" "}
            <InlineCode>git branch -D</InlineCode> into{" "}
            <InlineCode>
              gs create --all -m &quot;...&quot; --submit &amp;&amp; gs workspace delete ./work-a
            </InlineCode>
            . Required CI checks stream live and land the changeset automatically on green.
          </BulletPoint>
          <BulletPoint label="Per-workspace blast-radius isolation:">
            Plain worktrees share repo-wide Git tokens or SSH keys. Gitslice lets you issue
            task-scoped capability leases with{" "}
            <InlineCode>
              gs auth keys create --slice acme/app --write-path &quot;app/auth/**&quot;
              --max-changesets 1 --expires 30m
            </InlineCode>
            , restricting each workspace to exact path globs, changeset quotas, and short TTLs.
          </BulletPoint>
          <BulletPoint label="Zero-workspace MCP path:">
            For quick edits, config fixes, or code investigation that do not require a local build
            checkout, skip workspaces entirely via <DocLink section="agents">MCP</DocLink>:
            commit-exact <InlineCode>find_symbols</InlineCode> and{" "}
            <InlineCode>find_references</InlineCode>, surgical changes via{" "}
            <InlineCode>create_changeset</InlineCode> and <InlineCode>update_changeset</InlineCode>{" "}
            (<InlineCode>op: &quot;patch&quot;</InlineCode>), and dry-run preflight checks via{" "}
            <InlineCode>validate_changeset</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="benchmarks" title="Measured benchmarks">
        <p>
          Numbers below come from reproducible customer-shape benchmark runs on real PostgreSQL, the
          97,390-file Linux kernel tree (<InlineCode>sandbox/linux</InlineCode>), and our
          66-scenario multi-language merge corpus. See the full methodology in{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "self-hosting-agent-scale" }}
            to="/blogs/$slug"
          >
            Self-Hosting Gitslice at Agent Scale
          </Link>
          ,{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "cow-shared-storage-workspaces" }}
            to="/blogs/$slug"
          >
            Copy-on-Write Shared-Storage Workspaces
          </Link>
          , and{" "}
          <Link
            className={docTextLinkClass}
            params={{ slug: "ast-merge-for-coding-agents" }}
            to="/blogs/$slug"
          >
            Fail-Safe AST Merge Across 48 Languages for Parallel Coding Agents
          </Link>
          .
        </p>
        <DocTable
          ariaLabel="Measured disk, latency, AST merge, and hot-file contention benchmarks"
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
