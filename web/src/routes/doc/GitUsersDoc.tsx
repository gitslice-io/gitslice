import {
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader
} from "./DocParts";
import { gitQuestions, gitTranslations } from "./gitUsersData";

export function GitUsersDoc() {
  return (
    <div>
      <PageHeader
        description="Start here if your muscle memory is built around repos, branches, local commits, and pull requests. Gitslice keeps familiar boundaries while simplifying the write and review path."
        section="git-users"
        title="For Git Users"
      />

      <DocSectionCard id="git-to-gitslice" title="Git to Gitslice">
        <DocTable
          ariaLabel="Git to Gitslice terminology mapping"
          head={["Git habit or term", "Gitslice equivalent"]}
          rows={gitTranslations}
        />
      </DocSectionCard>

      <DocSectionCard id="daily-workflow" title="Familiar workflow, native submit">
        <CommandBlock label="daily workflow commands" lang="bash">{`gs auth login
gs init <account>/<slice> ~/work/project
cd ~/work/project
# edit files under <account>/...
gs status
gs diff
gs create --all --message "change title"
gs submit`}</CommandBlock>
        <p>
          The key shift: you do not create local commits or manage feature branches before review.
          Your changeset is the review unit (updated with <InlineCode>gs modify</InlineCode>), and{" "}
          <InlineCode>gs submit</InlineCode> creates the accepted native commit on{" "}
          <InlineCode>refs/global/main</InlineCode>. Need to bring an existing Git repo over first?
          Run{" "}
          <InlineCode>gs import &lt;repo-url&gt; --mount /&lt;account&gt;/&lt;project&gt;</InlineCode>{" "}
          or <InlineCode>gs migrate github &lt;owner/repo&gt;</InlineCode>, and optionally attach a{" "}
          <DocLink section="mirrors">Git mirror</DocLink> to keep GitHub in sync after every
          landing.
        </p>
      </DocSectionCard>

      <section
        className="doc-section mt-9 scroll-mt-20 border-t border-slate-200/80 pt-8 outline-none dark:border-zinc-800/80"
        id="faq"
        tabIndex={-1}
      >
        <p className="text-lg font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          Common questions
        </p>
        <div className="mt-4 grid gap-4 md:grid-cols-2">
          {gitQuestions.map((item) => (
            <article
              className="min-w-0 rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900"
              key={item.question}
            >
              <h2 className="text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
                {item.question}
              </h2>
              <p className="mt-1.5 text-sm leading-6 text-slate-600 [overflow-wrap:anywhere] dark:text-zinc-400">
                {item.answer}
              </p>
            </article>
          ))}
        </div>
      </section>
    </div>
  );
}
