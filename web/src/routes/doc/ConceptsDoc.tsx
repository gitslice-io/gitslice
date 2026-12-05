import {
  BulletPoint,
  CommandBlock,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader
} from "./DocParts";
import { conceptCards, lifecycleSteps, sliceRoles } from "./conceptsData";

export function ConceptsDoc() {
  return (
    <div>
      <PageHeader
        description="Gitslice is native source storage first, Git compatibility second. These core nouns explain how paths, slices, workspaces, permissions, and landings fit together."
        section="concepts"
        title="Concepts"
      />

      <DocSectionCard id="core-primitives" title="Core primitives">
        <div className="grid gap-4 md:grid-cols-2">
          {conceptCards.map((concept) => (
            <article
              className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900"
              key={concept.title}
            >
              <h3 className="text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
                {concept.title}
              </h3>
              <p className="mt-1.5 text-sm leading-6 text-slate-600 dark:text-zinc-400">
                {concept.description}
              </p>
            </article>
          ))}
        </div>
      </DocSectionCard>

      <DocSectionCard id="how-pieces-line-up" title="How the pieces line up">
        <p>
          One mental model covers every command: global paths live under an account, a slice picks
          the paths a person or agent needs, and a workspace checks out or mounts only that slice.
        </p>
        <CommandBlock label="object hierarchy example" lang="text" title="Source graph hierarchy">{`Global source graph:  /acme/services/payments/...
                      /acme/libs/money/...

Slice acme/payments:  includes /acme/services/payments and /acme/libs/money
Workspace:            ~/work/payments/
                        acme/services/payments/charge.go
                        acme/libs/money/currency.go
Changeset:            edits inside acme/payments -> patchset 1, 2, ... -> native commit on refs/global/main`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="submit-lifecycle" title="Submit lifecycle">
        <div className="grid grid-cols-1 gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
          {lifecycleSteps.map(([title, description]) => (
            <div
              className="rounded-lg border border-slate-200 bg-white p-3.5 dark:border-zinc-800 dark:bg-zinc-900"
              key={title}
            >
              <h3 className="font-semibold text-zinc-950 dark:text-zinc-50">{title}</h3>
              <p className="mt-1.5 leading-6 text-slate-600 dark:text-zinc-400">{description}</p>
            </div>
          ))}
        </div>
        <ul className="mt-2 space-y-2.5">
          <BulletPoint label="Moving bases:">
            By default, if <InlineCode>refs/global/main</InlineCode> advances while a changeset is
            open, run <InlineCode>gs sync</InlineCode> before submitting. Enable{" "}
            <InlineCode>--merge-on-submit on</InlineCode> on a slice to let the server merge
            non-overlapping stale changesets automatically as a new patchset (re-running checks and
            approvals).
          </BulletPoint>
          <BulletPoint label="Merge policies & hot-file rules (.gitslice/merge.yaml):">
            Configure per-folder and per-path merge strategies in{" "}
            <InlineCode>.gitslice/merge.yaml</InlineCode> (nearest file wins, first matching rule
            applies): <InlineCode>merge: ast</InlineCode> (the implicit default) runs 3-way line
            merge with AST/structural auto-merge fallback (and optional{" "}
            <InlineCode>recheck: [...]</InlineCode> verification),{" "}
            <InlineCode>merge: line</InlineCode> restricts a folder or glob to strict 3-way text
            merge (disabling AST auto-merge), and <InlineCode>merge: fail</InlineCode> never
            auto-merges when both sides modified a file. For lockfiles and generated files,{" "}
            <InlineCode>merge: recheck</InlineCode> requires verification checks on every merged
            patchset, <InlineCode>merge: regenerate</InlineCode> skips text merge and runs your
            regenerator command locally on <InlineCode>gs sync</InlineCode> (or via a CI check with
            automatic patchset writeback on <InlineCode>merge_on_submit</InlineCode>), and{" "}
            <InlineCode>recheck_on_base_change: true</InlineCode> forces a rebase and CI re-run
            whenever a matching file moves on <InlineCode>main</InlineCode> without blocking
            unrelated slices.
          </BulletPoint>
          <BulletPoint label="Advisory path intents:">
            When multiple people or agents edit the same slice in parallel, reserve a path or glob
            with <InlineCode>gs intent &apos;src/billing/**&apos; --for 2h -m &quot;refactor billing&quot;</InlineCode>{" "}
            so overlapping work surfaces warnings in <InlineCode>gs status</InlineCode>,{" "}
            <InlineCode>gs sync</InlineCode>, and <InlineCode>gs create</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="stacked-changesets" title="Stacked changeset workflow">
        <p>
          Running <InlineCode>gs create</InlineCode> while a draft changeset is active automatically
          stacks the new changeset on top of it (pass <InlineCode>--root</InlineCode> to start an
          independent stack or <InlineCode>--sibling</InlineCode> to branch beside the active
          changeset). Dependency relationships live on the server, not in local Git branch names:
        </p>
        <CommandBlock label="stacked changeset commands" lang="bash">{`gs init --changeset <cs> [dir]          # materialize an open changeset into a fresh workspace
gs create --base <cs> -m "next layer"   # stack onto any open changeset across workspaces
gs stack                                # inspect titles, check tallies, approvals, and links
gs up | gs down | gs top | gs bottom    # switch layers cleanly in the workspace
gs cs diff [changeset]                  # diff only this layer against its parent changeset
gs diff --against <other-cs>            # compare overlapping paths against another open changeset
gs move --down | --up | --before <cs>   # swap or splice changesets in one server restack
gs move [cs] --onto <cs-in-other-stack> # reparent a subtree across open stacks on the same slice
gs reorder <cs1> <cs2> <cs3>            # reorder a chain from base to top in a single pass
gs restack                              # replay dependents; stops at the first conflicted layer
gs restack --continue                   # upload resolved conflict edits and resume upward
gs submit                               # land base-to-active path, reusing tree-identical checks`}</CommandBlock>
        <ul className="mt-2 space-y-2.5">
          <BulletPoint label="Cross-workspace & cross-stack composition:">
            Agents and teammates can spin up a fresh workspace directly on an open changeset with{" "}
            <InlineCode>gs init --changeset &lt;id-or-handle&gt;</InlineCode>, attach a new child to
            any open changeset via <InlineCode>gs create --base &lt;cs&gt;</InlineCode>, or reparent
            a subtree onto another open stack in the same slice with{" "}
            <InlineCode>gs move [cs] --onto &lt;cs&gt;</InlineCode>.
          </BulletPoint>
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

      <DocSectionCard id="slice-roles" title="Slice roles and approver groups">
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
        <p>
          For folder-scoped governance in <InlineCode>.gitslice/owners.yaml</InlineCode>, set{" "}
          <InlineCode>require_human_review_for_agents: true</InlineCode> (at file or rule level) so
          agent-authored changesets require at least one human approval while leaving
          human-authored changesets unaffected, and set{" "}
          <InlineCode>protect_agent_harness: true</InlineCode> to require human owner approval on
          agent guides (<InlineCode>AGENTS.md</InlineCode>, <InlineCode>CLAUDE.md</InlineCode>),
          skill directories (<InlineCode>.claude/**</InlineCode>,{" "}
          <InlineCode>.agents/**</InlineCode>, <InlineCode>.codex/**</InlineCode>,{" "}
          <InlineCode>.agent/**</InlineCode>, <InlineCode>.gemini/**</InlineCode>,{" "}
          <InlineCode>.opencode/**</InlineCode>, <InlineCode>.pi/**</InlineCode>), and harness
          config files (<InlineCode>.gitslice/hooks.yaml</InlineCode>,{" "}
          <InlineCode>checks.yaml</InlineCode>, <InlineCode>owners.yaml</InlineCode>,{" "}
          <InlineCode>agent.yaml</InlineCode>).
        </p>
        <CommandBlock label="owners.yaml agent governance example" lang="yaml" title=".gitslice/owners.yaml">{`version: 1
require_human_review_for_agents: true
protect_agent_harness: true
owners:
  - paths: ["billing/**"]
    owners: ["@acme/billing", "alice"]
    require: 1
    require_human_review_for_agents: true`}</CommandBlock>
      </DocSectionCard>
    </div>
  );
}
