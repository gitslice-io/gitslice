import {
  BulletPoint,
  CommandBlock,
  DocSectionCard,
  DocTable,
  InlineCode,
  NextDocCard,
  PageHeader
} from "./DocParts";
import { conceptCards, lifecycleSteps, sliceRoles } from "./conceptsData";

export function ConceptsDoc() {
  return (
    <div>
      <PageHeader
        eyebrow="Gitslice docs"
        title="Concepts"
        description="Gitslice is native source storage first, Git compatibility second. These core nouns explain how paths, slices, workspaces, permissions, and landings fit together."
      />

      <section className="mt-8 grid gap-4 md:grid-cols-2">
        {conceptCards.map((concept) => (
          <article
            className="rounded-md border border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 p-5"
            key={concept.title}
          >
            <h2 className="text-base font-semibold text-zinc-950 dark:text-zinc-50">
              {concept.title}
            </h2>
            <p className="mt-2 text-sm leading-6 text-slate-600 dark:text-zinc-400">
              {concept.description}
            </p>
          </article>
        ))}
      </section>

      <DocSectionCard title="How the pieces line up">
        <p>
          One mental model covers every command: global paths live under an account, a slice picks
          the paths a person or agent needs, and a workspace checks out or mounts only that slice.
        </p>
        <CommandBlock label="object hierarchy example">{`Global source graph:  /acme/services/payments/...
                      /acme/libs/money/...

Slice acme/payments:  includes /acme/services/payments and /acme/libs/money
Workspace:            ~/work/payments/
                        acme/services/payments/charge.go
                        acme/libs/money/currency.go
Changeset:            edits inside acme/payments -> patchset 1, 2, ... -> native commit on refs/global/main`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard title="Submit lifecycle">
        <div className="grid grid-cols-1 gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
          {lifecycleSteps.map(([title, description]) => (
            <div
              className="rounded-md border border-slate-200 dark:border-zinc-800 bg-slate-50 dark:bg-zinc-950 p-4"
              key={title}
            >
              <h3 className="font-semibold text-zinc-950 dark:text-zinc-50">{title}</h3>
              <p className="mt-2 leading-6 text-slate-600 dark:text-zinc-400">{description}</p>
            </div>
          ))}
        </div>
        <ul className="mt-2 space-y-2">
          <BulletPoint label="Moving bases:">
            By default, if <InlineCode>refs/global/main</InlineCode> advances while a changeset is
            open, run <InlineCode>gs sync</InlineCode> before submitting. Enable{" "}
            <InlineCode>--merge-on-submit on</InlineCode> on a slice to let the server merge
            non-overlapping stale changesets automatically as a new patchset (re-running checks and
            approvals).
          </BulletPoint>
          <BulletPoint label="Hot-file merge rules (.gitslice/merge.yaml):">
            For lockfiles and generated files where even a textually clean 3-way merge can be wrong,
            configure per-path rules in <InlineCode>.gitslice/merge.yaml</InlineCode>:{" "}
            <InlineCode>merge: recheck</InlineCode> requires verification checks on every merged
            patchset, <InlineCode>merge: regenerate</InlineCode> skips text merge and runs your
            regenerator command locally on <InlineCode>gs sync</InlineCode> (or via a CI check with
            automatic patchset writeback on <InlineCode>merge_on_submit</InlineCode>), and{" "}
            <InlineCode>recheck_on_base_change: true</InlineCode> forces a rebase and CI re-run
            whenever that hot file moves on <InlineCode>main</InlineCode> without blocking unrelated
            slices.
          </BulletPoint>
          <BulletPoint label="Advisory path intents:">
            When multiple people or agents edit the same slice in parallel, reserve a path or glob
            with <InlineCode>gs intent &apos;src/billing/**&apos; --for 2h -m &quot;refactor billing&quot;</InlineCode>{" "}
            so overlapping work surfaces warnings in <InlineCode>gs status</InlineCode>,{" "}
            <InlineCode>gs sync</InlineCode>, and <InlineCode>gs create</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard title="Stacked changeset workflow">
        <p>
          Running <InlineCode>gs create</InlineCode> while a draft changeset is active automatically
          stacks the new changeset on top of it (pass <InlineCode>--root</InlineCode> to start an
          independent stack or <InlineCode>--sibling</InlineCode> to branch beside the active
          changeset). Dependency relationships live on the server, not in local Git branch names:
        </p>
        <CommandBlock label="stacked changeset commands">{`gs stack                                # inspect titles, check tallies, approvals, and links
gs up | gs down | gs top | gs bottom    # switch layers cleanly in the workspace
gs cs diff [changeset]                  # diff only this layer against its parent changeset
gs diff --against <other-cs>            # compare overlapping paths against another open changeset
gs move --down | --up | --before <cs>   # swap or splice changesets in one server restack
gs reorder <cs1> <cs2> <cs3>            # reorder a chain from base to top in a single pass
gs restack                              # replay dependents; stops at the first conflicted layer
gs restack --continue                   # upload resolved conflict edits and resume upward
gs submit                               # land base-to-active path, reusing tree-identical checks`}</CommandBlock>
        <ul className="mt-2 space-y-2">
          <BulletPoint label="Automatic promotion on partial landings:">
            When the bottom changeset of a stack lands, open children automatically advance onto the
            landed commit. Running <InlineCode>gs sync</InlineCode> updates the workspace to the
            next open changeset without manual detaching.
          </BulletPoint>
          <BulletPoint label="Zero wasted CI on pure restacks:">
            When a child changeset restacks onto its newly landed parent and produces the exact same
            repository tree, passing check results carry forward automatically instead of running CI
            a second time.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard title="Slice roles and approver groups">
        <p>
          Share any slice with a user, agent, or account group (<InlineCode>@account/name</InlineCode>
          ) without adding them to the owning account:
        </p>
        <DocTable
          ariaLabel="Slice roles and permissions"
          firstColMono
          head={["Role", "Permissions"]}
          rows={sliceRoles}
        />
        <p>
          Slice owners can also require distinct non-author approvals (
          <InlineCode>--required-approvals</InlineCode>), distinct human approvals (
          <InlineCode>--required-human-approvals</InlineCode>), or restrict eligible approvers to
          an account group (<InlineCode>--approvers @acme/reviewers</InlineCode>).
        </p>
      </DocSectionCard>

      <section className="mt-8 grid gap-4 md:grid-cols-2">
        <NextDocCard
          description="Mount large slices on demand and use local checkpoints and forks."
          section="lazy"
          title="Lazy Workspaces"
        />
        <NextDocCard
          description="Define folder-scoped CI checks that run on every patchset and gate submit."
          section="checks"
          title="Set up CI Checks"
        />
      </section>
    </div>
  );
}
