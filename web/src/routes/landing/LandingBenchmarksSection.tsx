import { useId, useRef, useState, type KeyboardEvent } from "react";
import { Link } from "@tanstack/react-router";

import { LANDING_SOURCE_SLICE, parallelRows, workspaceRows } from "./landingData";

type BenchTabId = "workspaces" | "landing";

const benchTabs: Array<{ id: BenchTabId; label: string }> = [
  { id: "workspaces", label: "Workspaces & Cold Mount (Real Repo)" },
  { id: "landing", label: "Parallel Landing (Git vs Gitslice)" }
];

export function LandingBenchmarksSection() {
  const [activeTab, setActiveTab] = useState<BenchTabId>("workspaces");
  const baseId = useId();
  const tabRefs = useRef<Array<HTMLButtonElement | null>>([]);

  function handleTabKeyDown(event: KeyboardEvent<HTMLButtonElement>, index: number) {
    let nextIndex = -1;
    if (event.key === "ArrowRight") {
      nextIndex = (index + 1) % benchTabs.length;
    } else if (event.key === "ArrowLeft") {
      nextIndex = (index - 1 + benchTabs.length) % benchTabs.length;
    } else if (event.key === "Home") {
      nextIndex = 0;
    } else if (event.key === "End") {
      nextIndex = benchTabs.length - 1;
    }
    if (nextIndex !== -1) {
      event.preventDefault();
      setActiveTab(benchTabs[nextIndex].id);
      tabRefs.current[nextIndex]?.focus();
    }
  }

  return (
    <section
      aria-labelledby="benchmarks-heading"
      className="mx-auto w-full max-w-7xl px-4 pb-20 sm:px-6 sm:pb-24 lg:px-8"
    >
      <div className="border-t border-slate-200/90 pt-16 dark:border-white/10 sm:pt-20">
        <div className="flex flex-col justify-between gap-6 lg:flex-row lg:items-end">
          <div className="max-w-2xl">
            <p className="font-mono text-xs font-medium uppercase tracking-[0.18em] text-sky-600 dark:text-sky-400">
              Measured, not claimed
            </p>
            <h2
              className="mt-3 text-balance text-3xl font-semibold tracking-[-0.035em] text-zinc-950 dark:text-white sm:text-4xl"
              id="benchmarks-heading"
            >
              Real-repo workspaces and parallel landing
            </h2>
            <p className="mt-3 text-pretty text-base leading-7 text-slate-600 dark:text-zinc-400">
              Measured on the 97,390-file Linux kernel tree (Apple M3 Pro APFS &amp; Linux XFS),
              100 GiB cold lazy mounts, and concurrent agent landings. Where Git is faster, the
              table says so.
            </p>
          </div>

          <div
            aria-label="Benchmark views"
            className="flex shrink-0 overflow-x-auto rounded-xl border border-slate-200/90 bg-white p-1 shadow-sm dark:border-white/10 dark:bg-zinc-900/70"
            role="tablist"
            {...({ focusgroup: "tablist nomemory" } as Record<string, string>)}
          >
            {benchTabs.map((tab, index) => {
              const selected = activeTab === tab.id;
              return (
                <button
                  aria-selected={selected}
                  className={[
                    "landing-tab shrink-0 rounded-lg px-3.5 py-2 font-mono text-xs font-medium outline-none transition focus-visible:ring-2 focus-visible:ring-sky-500",
                    selected
                      ? "bg-slate-100 text-zinc-950 dark:bg-zinc-800 dark:text-white"
                      : "text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100"
                  ].join(" ")}
                  id={`${baseId}-tab-${tab.id}`}
                  key={tab.id}
                  onClick={() => setActiveTab(tab.id)}
                  onKeyDown={(e) => handleTabKeyDown(e, index)}
                  ref={(el) => {
                    tabRefs.current[index] = el;
                  }}
                  role="tab"
                  tabIndex={selected ? 0 : -1}
                  type="button"
                  {...(selected ? ({ focusgroupstart: "" } as Record<string, string>) : {})}
                >
                  {tab.label}
                </button>
              );
            })}
          </div>
        </div>

        <div className="mt-8 grid grid-cols-1">
          <div
            aria-labelledby={`${baseId}-tab-workspaces`}
            className="col-start-1 row-start-1 min-w-0"
            hidden={activeTab !== "workspaces"}
            role="tabpanel"
            tabIndex={activeTab === "workspaces" ? 0 : undefined}
          >
            <div className="grid grid-cols-1 items-start gap-8 lg:grid-cols-[minmax(0,0.72fr)_minmax(0,1.28fr)] lg:gap-10">
              <div className="min-w-0">
                <div className="grid grid-cols-2 gap-3">
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      36.5 MiB
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      per 97k-file Linux tree (APFS)
                    </p>
                  </div>
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      203 ms
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      100 GiB cold lazy mount
                    </p>
                  </div>
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      3.6×–5.2×
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      faster warm CoW spin-up
                    </p>
                  </div>
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      0 FUSE
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      required on macOS laptops
                    </p>
                  </div>
                </div>
                <p className="mt-5 text-pretty text-sm leading-6 text-slate-500 dark:text-zinc-400">
                  Measured on a dedicated APFS volume via{" "}
                  <code className="font-mono text-xs">sync</code> +{" "}
                  <code className="font-mono text-xs">df -k</code> (not{" "}
                  <code className="font-mono text-xs">du</code>, which overcounts APFS clones) and
                  on loopback XFS (<code className="font-mono text-xs">reflink=1</code>). Read the{" "}
                  <Link
                    className="font-medium text-zinc-800 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-800 dark:text-zinc-200 dark:decoration-zinc-600 dark:hover:decoration-zinc-200"
                    params={{ slug: "cow-shared-storage-workspaces" }}
                    to="/blogs/$slug"
                  >
                    CoW workspace benchmark
                  </Link>{" "}
                  and{" "}
                  <Link
                    className="font-medium text-zinc-800 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-800 dark:text-zinc-200 dark:decoration-zinc-600 dark:hover:decoration-zinc-200"
                    params={LANDING_SOURCE_SLICE}
                    search={{ path: "/gitslice/gitslice/design/28_benchmarks.md" }}
                    to="/slices/$account/$slice"
                  >
                    full benchmarks
                  </Link>
                  .
                </p>
              </div>

              <div
                aria-label="Real-repository workspace benchmark results"
                className="min-w-0 overflow-x-auto rounded-2xl border border-slate-200/90 bg-white shadow-sm dark:border-white/10 dark:bg-zinc-900/50"
                role="region"
                tabIndex={0}
              >
                <table className="w-full min-w-[38rem] text-left text-sm">
                  <caption className="sr-only">
                    Disk usage and spin-up time for Linux kernel CoW workspaces and 100 GiB lazy
                    cold mounts
                  </caption>
                  <thead>
                    <tr className="border-b border-slate-200/90 bg-slate-50/80 text-xs uppercase tracking-wide text-slate-500 dark:border-white/10 dark:bg-white/[0.02] dark:text-zinc-400">
                      <th className="px-5 py-3.5 font-medium" scope="col">
                        Mode
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Disk / ws
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Spin-up
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Notes
                      </th>
                    </tr>
                  </thead>
                  <tbody className="font-mono text-xs text-zinc-800 tabular-nums dark:text-zinc-200">
                    {workspaceRows.map((row) => (
                      <tr
                        className="border-b border-slate-100 last:border-0 hover:bg-slate-50/70 dark:border-white/[0.06] dark:hover:bg-white/[0.02]"
                        key={`${row.mode}-${row.environment}`}
                      >
                        <th className="px-5 py-3.5 font-sans text-xs font-medium text-zinc-900 dark:text-zinc-100" scope="row">
                          <div>{row.mode}</div>
                          <div className="mt-0.5 font-mono text-[11px] font-normal text-slate-500 dark:text-zinc-400">
                            {row.environment}
                          </div>
                        </th>
                        <td className="px-4 py-3.5 whitespace-nowrap">
                          <span
                            className={
                              row.highlight
                                ? "inline-flex items-center rounded-md border border-emerald-200/80 bg-emerald-50 px-2 py-0.5 font-semibold text-emerald-700 dark:border-emerald-500/25 dark:bg-emerald-500/10 dark:text-emerald-300"
                                : "text-slate-600 dark:text-zinc-400"
                            }
                          >
                            {row.diskPerWs}
                          </span>
                        </td>
                        <td
                          className={
                            row.highlight
                              ? "px-4 py-3.5 whitespace-nowrap font-semibold text-zinc-950 dark:text-white"
                              : "px-4 py-3.5 whitespace-nowrap text-slate-600 dark:text-zinc-400"
                          }
                        >
                          {row.spinUp}
                        </td>
                        <td className="px-4 py-3.5 font-sans text-xs text-slate-600 dark:text-zinc-400">
                          {row.notes}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>
          </div>

          <div
            aria-labelledby={`${baseId}-tab-landing`}
            className="col-start-1 row-start-1 min-w-0"
            hidden={activeTab !== "landing"}
            role="tabpanel"
            tabIndex={activeTab === "landing" ? 0 : undefined}
          >
            <div className="grid grid-cols-1 items-start gap-8 lg:grid-cols-[minmax(0,0.72fr)_minmax(0,1.28fr)] lg:gap-10">
              <div className="min-w-0">
                <div className="grid grid-cols-2 gap-3">
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      120 → 0
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      push retries at 16 agents
                    </p>
                  </div>
                  <div className="rounded-xl border border-slate-200/90 bg-white px-4 py-3.5 dark:border-white/10 dark:bg-zinc-900/60">
                    <p className="font-mono text-xl font-semibold tabular-nums text-zinc-950 dark:text-white">
                      2.2×
                    </p>
                    <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">
                      faster landing across 16 files
                    </p>
                  </div>
                </div>
                <p className="mt-5 text-pretty text-sm leading-6 text-slate-500 dark:text-zinc-400">
                  Medians on a 2-vCPU VM where the Git remote is a local directory (best case for
                  Git retries). At 8 agents on one file, Git is still faster. See the{" "}
                  <Link
                    className="font-medium text-zinc-800 underline decoration-slate-300 underline-offset-4 hover:decoration-zinc-800 dark:text-zinc-200 dark:decoration-zinc-600 dark:hover:decoration-zinc-200"
                    params={{ slug: "benchmarking-gitslice-against-git" }}
                    to="/blogs/$slug"
                  >
                    benchmark write-up
                  </Link>
                  .
                </p>
              </div>

              <div
                aria-label="Parallel landing benchmark results"
                className="min-w-0 overflow-x-auto rounded-2xl border border-slate-200/90 bg-white shadow-sm dark:border-white/10 dark:bg-zinc-900/50"
                role="region"
                tabIndex={0}
              >
                <table className="w-full min-w-[36rem] text-left text-sm">
                  <caption className="sr-only">
                    Time to land, and retries, for agents landing at once
                  </caption>
                  <thead>
                    <tr className="border-b border-slate-200/90 bg-slate-50/80 text-xs uppercase tracking-wide text-slate-500 dark:border-white/10 dark:bg-white/[0.02] dark:text-zinc-400">
                      <th className="px-5 py-3.5 font-medium" scope="col">
                        Scenario
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Agents
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Git: time
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Git: retries
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Gitslice: time
                      </th>
                      <th className="px-4 py-3.5 font-medium" scope="col">
                        Gitslice: retries
                      </th>
                    </tr>
                  </thead>
                  <tbody className="font-mono text-zinc-800 tabular-nums dark:text-zinc-200">
                    {parallelRows.map((row) => (
                      <tr
                        className="border-b border-slate-100 last:border-0 hover:bg-slate-50/70 dark:border-white/[0.06] dark:hover:bg-white/[0.02]"
                        key={`${row.scenario}-${row.agents}`}
                      >
                        <th
                          className="px-5 py-4 font-sans text-xs font-medium text-zinc-900 dark:text-zinc-100"
                          scope="row"
                        >
                          {row.scenario}
                        </th>
                        <td className="px-4 py-4">{row.agents}</td>
                        <td className="px-4 py-4 text-slate-600 dark:text-zinc-400">
                          {row.gitSeconds}
                        </td>
                        <td className="px-4 py-4">
                          <span className="inline-flex min-w-10 items-center justify-center rounded-md border border-rose-200/80 bg-rose-50 px-2 py-0.5 text-xs font-semibold text-rose-700 dark:border-rose-500/25 dark:bg-rose-500/10 dark:text-rose-300">
                            {row.gitRetries}
                          </span>
                        </td>
                        <td className="px-4 py-4 font-semibold text-zinc-950 dark:text-white">
                          {row.gsSeconds}
                        </td>
                        <td className="px-4 py-4">
                          <span className="inline-flex min-w-10 items-center justify-center rounded-md border border-emerald-200/80 bg-emerald-50 px-2 py-0.5 text-xs font-semibold text-emerald-700 dark:border-emerald-500/25 dark:bg-emerald-500/10 dark:text-emerald-300">
                            {row.gsRetries}
                          </span>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}
