export function LandingArchitectureSection() {
  return (
    <section
      aria-labelledby="architecture-heading"
      className="mx-auto w-full max-w-7xl px-4 pb-20 sm:px-6 sm:pb-24 lg:px-8"
    >
      <div className="border-t border-slate-200/90 pt-16 dark:border-white/10 sm:pt-20">
        <div className="max-w-3xl">
          <p className="font-mono text-xs font-medium uppercase tracking-[0.18em] text-sky-600 dark:text-sky-400">
            How it scales
          </p>
          <h2
            className="mt-3 text-balance text-3xl font-semibold tracking-[-0.035em] text-zinc-950 dark:text-white sm:text-4xl"
            id="architecture-heading"
          >
            Fix every bottleneck from laptop disk to landing.
          </h2>
        </div>

        <div className="mt-10 grid grid-cols-1 gap-5 lg:grid-cols-2">
          <div className="min-w-0 rounded-2xl border border-slate-200/90 bg-white/85 p-6 dark:border-white/10 dark:bg-zinc-900/50 sm:p-7">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-base font-semibold text-zinc-950 dark:text-white">
                Where plain Git stalls with agent fleets
              </h3>
              <span className="rounded-full border border-rose-200 bg-rose-50 px-2.5 py-0.5 font-mono text-xs font-medium text-rose-700 dark:border-rose-500/30 dark:bg-rose-500/10 dark:text-rose-300">
                Disk + clone + rebase tax
              </span>
            </div>
            <p className="mt-2 text-pretty text-sm leading-6 text-slate-600 dark:text-zinc-400">
              Every worktree duplicates every file, cold cloud sandboxes wait minutes to clone,
              clean text merges still break lockfiles, and concurrent pushes loop on rebase.
            </p>
            <div className="mt-5 space-y-2 font-mono text-xs">
              {[
                { stage: "laptop worktrees", state: "1.9 GiB × N full copies → SSD full" },
                { stage: "cloud sandboxes", state: "minutes to clone 100 GiB before line 1" },
                { stage: "hot lockfiles", state: "clean 3-way text merge silently corrupts" },
                { stage: "concurrent pushes", state: "O(n²) pull → rebase → retest retries" }
              ].map((row) => (
                <div
                  className="flex flex-col gap-1 rounded-lg border border-slate-200/80 bg-slate-50 px-3 py-2 dark:border-white/[0.07] dark:bg-zinc-950/70 sm:flex-row sm:items-center sm:justify-between sm:gap-3"
                  key={row.stage}
                >
                  <span className="shrink-0 text-zinc-700 dark:text-zinc-300">{row.stage}</span>
                  <span className="text-rose-600 dark:text-rose-300 sm:truncate">{row.state}</span>
                </div>
              ))}
            </div>
          </div>

          <div className="min-w-0 rounded-2xl border border-sky-200/90 bg-white p-6 shadow-sm dark:border-sky-500/25 dark:bg-zinc-900/70 sm:p-7">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-base font-semibold text-zinc-950 dark:text-white">
                How Gitslice scales each layer
              </h3>
              <span className="rounded-full border border-emerald-200 bg-emerald-50 px-2.5 py-0.5 font-mono text-xs font-medium text-emerald-700 dark:border-emerald-500/30 dark:bg-emerald-500/10 dark:text-emerald-300">
                Adopt incrementally
              </span>
            </div>
            <p className="mt-2 text-pretty text-sm leading-6 text-slate-600 dark:text-zinc-400">
              Start alongside GitHub with zero workflow change, pick CoW on laptops and lazy FUSE in
              ephemeral sandboxes, and protect hot files with deterministic rules.
            </p>
            <div className="mt-5 space-y-2 font-mono text-xs">
              {[
                { stage: "laptop CoW", state: "36.5 MiB / 97k files · APFS/XFS · no FUSE" },
                { stage: "cloud --lazy", state: "203 ms cold mount · streams opened files" },
                { stage: "hot lockfiles", state: "merge.yaml: regenerate + recheck on merge" },
                { stage: "landing", state: "GitHub PRs today · 0-retry parallel tomorrow" }
              ].map((row) => (
                <div
                  className="flex flex-col gap-1 rounded-lg border border-slate-200/80 bg-slate-50 px-3 py-2 dark:border-white/[0.07] dark:bg-zinc-950/70 sm:flex-row sm:items-center sm:justify-between sm:gap-3"
                  key={row.stage}
                >
                  <span className="shrink-0 text-zinc-800 dark:text-zinc-200">{row.stage}</span>
                  <span className="shrink-0 text-emerald-700 dark:text-emerald-300">
                    {row.state}
                  </span>
                </div>
              ))}
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}
