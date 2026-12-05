import { Link } from "@tanstack/react-router";

import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  InlineCode,
  NextDocCard,
  PageHeader,
  docTextLinkClass
} from "./DocParts";
import { startSteps } from "./startHereData";

const LINUX_STARTER_COMMANDS = `curl -fsSL https://gitslice.io/install.sh | sh && gs auth login
gs init --lazy sandbox/linux ~/linux-demo
cd ~/linux-demo
echo "// hello from gitslice" >> sandbox/linux/init/main.c
gs create --all -m "try lazy workspace on linux"`;

export function StartHereDoc() {
  return (
    <div>
      <PageHeader
        description="Get productive in five minutes. Gitslice gives you repository-like slices over a single global source graph, and changesets are how work is reviewed and landed."
        section="start"
        title="Start Here"
      />

      <DocSectionCard id="try-60s" title="Try in 60 seconds: Linux kernel lazy workspace">
        <p>
          Mount ~97,000 Linux kernel files on demand from the public{" "}
          <Link
            className={docTextLinkClass}
            params={{ account: "sandbox", slice: "linux" }}
            to="/slices/$account/$slice"
          >
            sandbox/linux
          </Link>{" "}
          slice without cloning gigabytes, edit one file, and open a draft changeset. Works out of
          the box on macOS (built-in local NFSv3, no macFUSE required) and Linux with FUSE 3. Any
          signed-in user can propose draft changesets on public slices (only maintainers can
          submit).
        </p>
        <CommandBlock label="Linux lazy starter commands" lang="bash">
          {LINUX_STARTER_COMMANDS}
        </CommandBlock>
        <p className="text-[0.8125rem] leading-6 text-slate-500 dark:text-zinc-400">
          On Windows or Linux containers without <InlineCode>/dev/fuse</InlineCode>, use the scoped
          subsystem slice{" "}
          <Link
            className={docTextLinkClass}
            params={{ account: "sandbox", slice: "linux-mm" }}
            to="/slices/$account/$slice"
          >
            sandbox/linux-mm
          </Link>{" "}
          with <InlineCode>gs init sandbox/linux-mm ~/linux-mm</InlineCode>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="first-workflow" title="First workflow">
        <ol className="mt-2 space-y-7">
          {startSteps.map((step, index) => (
            <li className="flex gap-3.5 text-[0.9375rem] leading-7" key={step.title}>
              <span className="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-zinc-950 text-xs font-semibold tabular-nums text-white dark:bg-zinc-100 dark:text-zinc-950">
                {index + 1}
              </span>
              <div className="min-w-0 flex-1">
                <h3 className="text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
                  {step.title}
                </h3>
                <p className="mt-1 text-slate-600 dark:text-zinc-400">{step.description}</p>
                <CommandBlock label={step.label} lang="bash">
                  {step.command}
                </CommandBlock>
                {step.note ? (
                  <p className="mt-2.5 text-[0.8125rem] leading-6 text-slate-500 dark:text-zinc-400">
                    {step.note}
                  </p>
                ) : null}
              </div>
            </li>
          ))}
        </ol>
      </DocSectionCard>

      <DocSectionCard id="good-to-know" title="Good to know up front">
        <ul className="space-y-2.5">
          <BulletPoint label="Keep GitHub if you want:">
            You do not have to migrate a repository off GitHub to use Gitslice. Follow an existing
            GitHub repo with <DocLink section="mirrors">Git Mirrors</DocLink> (
            <InlineCode>--mode follow --open-prs</InlineCode>) so teammates keep reviewing and
            merging normal GitHub PRs.
          </BulletPoint>
          <BulletPoint label="Private by default:">
            New slices, including your home slice, are visible only to signed-in members of your
            account. Share a slice with teammates or agents via{" "}
            <InlineCode>gs slice share</InlineCode>, or make it publicly readable with{" "}
            <InlineCode>gs slice update &lt;account&gt;/&lt;slice&gt; --visibility public</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Large slices & parallel workspaces:">
            Standard <InlineCode>gs init</InlineCode> uses copy-on-write from a shared local cache,
            and <InlineCode>gs init --lazy</InlineCode> mounts slices on demand (macOS NFSv3, Linux
            FUSE 3) without downloading untouched files. See{" "}
            <DocLink section="lazy">Lazy Workspaces</DocLink>.
          </BulletPoint>
          <BulletPoint label="Other install paths:">
            Need Windows binaries, <InlineCode>go install</InlineCode>, or a verified source build?
            See the <DocLink section="cli">CLI Reference</DocLink>.
          </BulletPoint>
        </ul>

        <div className="mt-6 grid gap-3 sm:grid-cols-2">
          <NextDocCard
            description="Learn how accounts, slices, workspaces, changesets, and roles fit together."
            section="concepts"
            title="Understand the model"
          />
          <NextDocCard
            description="Coming from Git? Translate repos, branches, PRs, search, and imports."
            section="git-users"
            title="Read the Git guide"
          />
          <NextDocCard
            description="See where Git hurts at agent scale, measured benchmarks, and when plain Git is better."
            section="vs-worktrees"
            title="Compare vs. Git"
          />
          <NextDocCard
            description="Connect coding agents with single-use invites, scoped leases, contributor roles, or MCP."
            section="agents"
            title="Work with agents"
          />
        </div>
      </DocSectionCard>
    </div>
  );
}
