import { Link } from "@tanstack/react-router";

import cliReleasesData from "./cliReleases.json";
import {
  RELEASES_URL,
  SitePageHeader
} from "./site/SitePageChrome";
import type { DocSection } from "./doc/docData";

interface CliReleaseEntry {
  tag: string;
  date: string;
  commit?: string;
  summary: string;
  items: string[];
}

const cliReleases: CliReleaseEntry[] = Array.isArray(cliReleasesData.releases)
  ? cliReleasesData.releases
  : [];

interface ChangelogEntry {
  date: string;
  category: string;
  title: string;
  summary: string;
  items: string[];
  blogSlug?: string;
  docSection?: DocSection;
}

const entries: ChangelogEntry[] = [
  {
    date: "2026-11-30",
    category: "Git Mirrors & CI",
    title: "Draft changeset mirroring & GitHub Actions CI gating",
    summary:
      "Mirror open draft changesets to temporary GitHub branches, trigger existing GitHub Actions workflows, and gate gs submit with one reusable automation template.",
    items: [
      "Added --mirror-changesets and --changeset-ref-prefix to gs slice mirror set (and the Slice Settings -> Mirror to Git UI toggle) to mirror open patchsets to refs/heads/gitslice/cs-<id> and delete branches automatically on submit or abandon.",
      "Added the changeset.mirrored automation event delivering event.mirror metadata (git_sha, ref, remote_url, branch, owner, repo) to folder automations.",
      "Published the reusable /gitslice/automations/github-actions-ci standalone automation template to poll GitHub Check Runs and report automation-owned Gitslice checks that natively block gs submit via required_checks.",
      "Updated SKILL.md and llms.txt to advertise stacked changesets and parallel CI as the default multi-step agent workflow."
    ],
    blogSlug: "github-actions-ci-gating",
    docSection: "mirrors"
  },
  {
    date: "2026-11-29",
    category: "Changesets & CLI",
    title: "Stacked changeset reorders, guided restack --continue & tree-identical CI reuse",
    summary:
      "Server-native stack restructuring, bottom-up conflict resolution, automatic child promotion on partial landings, and zero wasted CI on pure restacks.",
    items: [
      "Added gs stack, gs diff --against, gs move --up|--down|--before, and gs reorder <cs1> <cs2> ... with cycle-free single-pass server restacking.",
      "Added gs restack / gs restack --continue to pause at the first conflicted layer, verify conflict markers are resolved, and resume upward.",
      "Open stack children now advance automatically onto newly landed parent commits, reusing passing CI check runs whenever the resulting repository tree is unchanged.",
      "gs submit now streams check durations and pass/total counts, fast-fails immediately on failing folder-required checks, and inlines failing check log tails."
    ],
    blogSlug: "stacked-changesets",
    docSection: "concepts"
  },
  {
    date: "2026-11-21",
    category: "Automations",
    title: "Reusable automation templates & multi-step pipelines",
    summary:
      "Publish versioned standalone automation templates from any folder and chain sequential steps with typed outputs.",
    items: [
      "action.uses calls reusable templates across folders or public slices (pinned by slice tag or commit SHA) with caller-bounded secret, reveal, egress, network, and timeout ceilings.",
      "action.steps runs up to 20 sequential steps with if: success|failure|always and ${{ steps.<id>.outputs.<key> }} interpolation.",
      "Added gs auto inspect <uses-ref>, gs.setOutput / gs-auto set-output, and expandable pipeline step logs in CLI and web UI."
    ],
    blogSlug: "folder-automations",
    docSection: "automations"
  },
  {
    date: "2026-11-19",
    category: "Automations",
    title: "Folder automations, manual runbooks & ephemeral shell containers",
    summary:
      "Run event-driven workflows and audited manual runbooks with typed inputs, folder-scoped sealed secrets, and isolated containers.",
    items: [
      "Added .gitslice/automations.yaml with http, worker, bash, and check actions.",
      "Added typed manual inputs, role/human-only/confirm guards, and the web UI RunAutomationModal.",
      "Added unified folder Policy drawer combining owners, checks, automations, secrets, and CI runners."
    ],
    blogSlug: "folder-automations",
    docSection: "automations"
  },
  {
    date: "2026-11-18",
    category: "Performance",
    title: "ABFS-inspired lazy workspaces: delta syncs, bounded cache & 6x faster deletes",
    summary:
      "Improved FUSE-mounted lazy workspaces for large repositories and concurrent agent runs.",
    items: [
      "gs sync now transfers only changed files instead of full manifests.",
      "Added bounded local object caches with gs cache prune --max <size>.",
      "Reduced bulk deletion of 10,000 mounted files from 15.9 s to 2.6 s."
    ],
    blogSlug: "what-we-learned-from-abfs",
    docSection: "lazy"
  },
  {
    date: "2026-11-14",
    category: "Git Compatibility",
    title: "Automatic Slice Git Mirrors",
    summary:
      "Mirror any slice to GitHub, GitLab, or any Git host automatically on every landing and tag.",
    items: [
      "Fast-forward-only pushes prevent accidental history overwrites; diverged remotes pause safely with clear status.",
      "Natural single-folder root mapping so mirrored repositories look native on GitHub.",
      "Automatic exponential retry schedule and gs slice mirror push for immediate sync."
    ],
    blogSlug: "slice-git-mirrors",
    docSection: "mirrors"
  },
  {
    date: "2026-11-03",
    category: "Performance",
    title: "Prebuilt Git covers: cold clones in 5 seconds & single-request CI checkouts",
    summary:
      "Dramatically accelerated Git clone performance and CI archive hydration for slices.",
    items: [
      "Prebuilt compressed covers bring cold clones of gitslice/gitslice down to 5.1 s.",
      "CI checkouts hydrate the slice tree in a single request."
    ],
    blogSlug: "pando-style-git-covers",
    docSection: "git-users"
  },
  {
    date: "2026-10-13",
    category: "Agents",
    title: "Agent accounts, stdio MCP server & advisory path intents",
    summary:
      "First-class source control workflows for fleets of autonomous coding agents.",
    items: [
      "Added headless agent signup (gs auth register-agent) and owner-minted delegated agent keys.",
      "Added gs mcp stdio server for workspace-less editing and gs intent for advisory path reservations."
    ],
    blogSlug: "agent-scale-source-control",
    docSection: "agents"
  }
];

export function ChangelogPage() {
  return (
    <article className="mx-auto w-full max-w-4xl pb-16">
      <SitePageHeader
        description="Recent product releases, performance milestones, and platform updates shipped on Gitslice."
        eyebrow="Changelog"
        title="What we've shipped"
      />

      <div className="mt-6 flex flex-wrap items-center gap-4 text-xs text-slate-600 dark:text-zinc-400">
        <span>Looking for downloadable CLI release binaries and SHA-256 checksums?</span>
        <a
          className="font-medium text-sky-700 underline underline-offset-4 dark:text-sky-300"
          href={RELEASES_URL}
        >
          Browse Gitslice CLI releases →
        </a>
      </div>

      {cliReleases.length > 0 ? (
        <section aria-labelledby="cli-releases-heading" className="mt-10">
          <div className="flex flex-wrap items-baseline justify-between gap-2 border-b border-slate-200 pb-3 dark:border-zinc-800">
            <h2
              className="font-mono text-xs font-semibold uppercase tracking-widest text-sky-700 dark:text-sky-300"
              id="cli-releases-heading"
            >
              CLI Releases
            </h2>
            <a
              className="text-xs font-medium text-slate-600 underline underline-offset-4 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
              href={RELEASES_URL}
            >
              Latest binaries &amp; checksums →
            </a>
          </div>
          <ol>
            {cliReleases.map((release) => (
              <li
                className="grid gap-x-10 gap-y-2 border-b border-slate-200 py-6 dark:border-zinc-800 sm:grid-cols-[9rem_1fr]"
                key={release.tag}
              >
                <div className="pt-0.5">
                  <a
                    className="inline-block font-mono text-sm font-semibold text-sky-700 underline-offset-4 hover:underline dark:text-sky-300"
                    href={`/releases/tag/${release.tag}`}
                  >
                    gs {release.tag}
                  </a>
                  <time
                    className="mt-1 block font-mono text-xs tabular-nums text-slate-500 dark:text-zinc-400"
                    dateTime={release.date}
                  >
                    {release.date}
                  </time>
                  {release.commit ? (
                    <code className="mt-1.5 inline-block rounded border border-slate-200 bg-slate-50 px-1.5 py-0.5 font-mono text-[11px] text-slate-600 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300">
                      {release.commit.slice(0, 12)}
                    </code>
                  ) : null}
                </div>
                <div className="min-w-0">
                  <p className="text-sm font-medium leading-6 text-zinc-900 dark:text-zinc-100">
                    {release.summary}
                  </p>
                  {release.items.length > 0 ? (
                    <ul className="mt-2.5 list-disc space-y-1 pl-5 text-sm leading-6 text-slate-700 dark:text-zinc-300">
                      {release.items.map((item) => (
                        <li key={item}>{item}</li>
                      ))}
                    </ul>
                  ) : null}
                  <div className="mt-3 flex flex-wrap items-center gap-4 text-xs font-medium">
                    <a
                      className="text-sky-700 underline underline-offset-4 dark:text-sky-300"
                      href={`/releases/tag/${release.tag}`}
                    >
                      Download {release.tag} →
                    </a>
                  </div>
                </div>
              </li>
            ))}
          </ol>
        </section>
      ) : null}

      <section aria-labelledby="milestones-heading" className="mt-10">
        <div className="border-b border-slate-200 pb-3 dark:border-zinc-800">
          <h2
            className="font-mono text-xs font-semibold uppercase tracking-widest text-slate-500 dark:text-zinc-400"
            id="milestones-heading"
          >
            Platform Milestones
          </h2>
        </div>
        <ol>
          {entries.map((entry) => (
            <li
              className="grid gap-x-10 gap-y-2 border-b border-slate-200 py-8 dark:border-zinc-800 sm:grid-cols-[9rem_1fr]"
              key={`${entry.date}-${entry.title}`}
            >
              <div className="pt-1">
                <time
                  className="block font-mono text-xs font-medium tabular-nums text-slate-500 dark:text-zinc-400"
                  dateTime={entry.date}
                >
                  {entry.date}
                </time>
                <span className="mt-2 inline-block rounded-full border border-slate-200 bg-slate-50 px-2.5 py-0.5 text-[11px] font-medium text-slate-700 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300">
                  {entry.category}
                </span>
              </div>
              <div className="min-w-0">
                <h3 className="text-lg font-semibold tracking-tight text-zinc-950 dark:text-zinc-50 sm:text-xl">
                  {entry.title}
                </h3>
                <p className="mt-2 text-sm leading-6 text-slate-600 dark:text-zinc-400">
                  {entry.summary}
                </p>
                <ul className="mt-3 list-disc space-y-1.5 pl-5 text-sm leading-6 text-slate-700 dark:text-zinc-300">
                  {entry.items.map((item) => (
                    <li key={item}>{item}</li>
                  ))}
                </ul>
                <div className="mt-4 flex flex-wrap items-center gap-4 text-xs font-medium">
                  {entry.blogSlug ? (
                    <Link
                      className="text-sky-700 underline underline-offset-4 dark:text-sky-300"
                      params={{ slug: entry.blogSlug }}
                      to="/blogs/$slug"
                    >
                      Read announcement →
                    </Link>
                  ) : null}
                  {entry.docSection ? (
                    <Link
                      className="text-slate-600 underline underline-offset-4 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
                      params={{ section: entry.docSection }}
                      to="/doc/$section"
                    >
                      Documentation →
                    </Link>
                  ) : null}
                </div>
              </div>
            </li>
          ))}
        </ol>
      </section>
    </article>
  );
}
