import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";

import type { AgentDaemon, RunnerStatsBucket, RunnerStatsSummary } from "../../api/types";
import { useApi } from "../../api/useApi";
import { formatByteSize } from "../../lib/daemons";
import { shortChangesetId } from "../../lib/objectId";
import { formatRelativeTime } from "../../lib/time";
import { daemonStatsQuery, type RunnerStatsWindow } from "../../queries/agents";

const WINDOWS: readonly RunnerStatsWindow[] = ["24h", "7d", "30d"];

export function formatDurationMs(rawMs: number | string | undefined): string {
  const ms = typeof rawMs === "string" ? Number(rawMs) : (rawMs ?? 0);
  if (!Number.isFinite(ms) || ms <= 0) {
    return "0s";
  }
  if (ms < 1000) {
    return `${Math.round(ms)}ms`;
  }
  const secs = ms / 1000;
  if (secs < 60) {
    return `${secs.toFixed(1)}s`;
  }
  const mins = Math.floor(secs / 60);
  const remSecs = Math.round(secs % 60);
  if (mins < 60) {
    return `${mins}m ${remSecs}s`;
  }
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  return `${hours}h ${remMins}m`;
}

export function formatUptimeSeconds(rawSeconds: number | string | undefined): string {
  const secs = typeof rawSeconds === "string" ? Number(rawSeconds) : (rawSeconds ?? 0);
  if (!Number.isFinite(secs) || secs <= 0) {
    return "";
  }
  if (secs < 60) {
    return `${Math.round(secs)}s`;
  }
  const mins = Math.floor(secs / 60);
  if (mins < 60) {
    return `${mins}m`;
  }
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  if (hours < 24) {
    return remMins > 0 ? `${hours}h ${remMins}m` : `${hours}h`;
  }
  const days = Math.floor(hours / 24);
  const remHours = hours % 24;
  return remHours > 0 ? `${days}d ${remHours}h` : `${days}d`;
}

function passRatePercent(summary?: RunnerStatsSummary): number | null {
  if (!summary) {
    return null;
  }
  const passed = summary.passedRuns ?? 0;
  const failed = summary.failedRuns ?? 0;
  const completed = passed + failed;
  if (completed === 0) {
    return null;
  }
  return Math.round((passed / completed) * 100);
}

const LOW_DISK_WARN_BYTES = 5 * 1024 * 1024 * 1024;
const LOW_DISK_CRIT_BYTES = 1 * 1024 * 1024 * 1024;

export function RunnerStatsStrip({ daemon }: { daemon: AgentDaemon }) {
  const s = daemon.stats24h;
  const totalRuns = s?.totalRuns ?? 0;
  const running = s?.runningRuns ?? 0;
  const queued = s?.queuedRuns ?? 0;
  const errored = s?.erroredRuns ?? 0;
  const slots = daemon.metadata?.checkConcurrency ?? 0;
  const diskFreeRaw = daemon.metadata?.diskFreeBytes;
  const diskFree = typeof diskFreeRaw === "string" ? Number(diskFreeRaw) : (diskFreeRaw ?? 0);
  const lowDisk = Number.isFinite(diskFree) && diskFree > 0 && diskFree < LOW_DISK_WARN_BYTES;
  const critDisk = Number.isFinite(diskFree) && diskFree > 0 && diskFree < LOW_DISK_CRIT_BYTES;

  if (totalRuns === 0 && running === 0 && queued === 0 && !lowDisk) {
    return null;
  }

  const passPct = passRatePercent(s);
  const errorRate = totalRuns > 0 ? errored / totalRuns : 0;

  return (
    <div className="mt-2 flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[11px] text-slate-600 dark:text-zinc-400">
      {running > 0 ? (
        <span className="inline-flex items-center gap-1 rounded-full bg-sky-50 px-2 py-0.5 font-medium text-sky-800 dark:bg-sky-950/50 dark:text-sky-300">
          <span aria-hidden="true" className="h-1.5 w-1.5 animate-pulse rounded-full bg-sky-500" />
          {slots > 0 ? `${running}/${slots} busy` : `${running} running`}
        </span>
      ) : null}
      {queued > 0 ? (
        <span className="inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-950/40 dark:text-amber-300">
          {queued} queued
        </span>
      ) : null}
      {totalRuns > 0 ? (
        <span className="tabular-nums">
          <strong className="font-medium text-zinc-900 dark:text-zinc-100">{totalRuns}</strong>{" "}
          {totalRuns === 1 ? "run" : "runs"} (24h)
          {passPct !== null ? ` · ${passPct}% pass` : ""}
          {s?.queueP50Ms !== undefined ? ` · ${formatDurationMs(s.queueP50Ms)} queue p50` : ""}
          {s?.runP50Ms ? ` · ${formatDurationMs(s.runP50Ms)} run p50` : ""}
        </span>
      ) : null}
      {errored > 0 && errorRate >= 0.05 ? (
        <span className="inline-flex items-center rounded-full bg-rose-50 px-2 py-0.5 font-medium text-rose-800 dark:bg-rose-950/40 dark:text-rose-300">
          {errored} errored
        </span>
      ) : null}
      {lowDisk ? (
        <span
          className={
            critDisk
              ? "inline-flex items-center rounded-full bg-rose-50 px-2 py-0.5 font-medium text-rose-800 dark:bg-rose-950/40 dark:text-rose-300"
              : "inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-950/40 dark:text-amber-300"
          }
        >
          Low disk: {formatByteSize(diskFree)} free
        </span>
      ) : null}
    </div>
  );
}

function runStatusClass(status: string | undefined): string {
  switch (status) {
    case "passed":
      return "bg-emerald-50 text-emerald-800 dark:bg-emerald-950/40 dark:text-emerald-300";
    case "failed":
      return "bg-rose-50 text-rose-800 dark:bg-rose-950/40 dark:text-rose-300";
    case "errored":
      return "bg-amber-50 text-amber-800 dark:bg-amber-950/40 dark:text-amber-300";
    case "running":
      return "bg-sky-50 text-sky-800 dark:bg-sky-950/40 dark:text-sky-300";
    case "queued":
      return "bg-indigo-50 text-indigo-800 dark:bg-indigo-950/40 dark:text-indigo-300";
    default:
      return "bg-slate-100 text-slate-600 dark:bg-zinc-800 dark:text-zinc-400";
  }
}

function formatBucketLabel(iso: string | undefined, window: RunnerStatsWindow): string {
  if (!iso) {
    return "";
  }
  const dt = new Date(iso);
  if (Number.isNaN(dt.getTime())) {
    return iso;
  }
  if (window === "24h") {
    return dt.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  }
  return dt.toLocaleDateString(undefined, { month: "short", day: "numeric" });
}

function ThroughputBars({
  buckets,
  window
}: {
  buckets: RunnerStatsBucket[];
  window: RunnerStatsWindow;
}) {
  if (buckets.length === 0) {
    return null;
  }
  const maxRuns = Math.max(1, ...buckets.map((b) => b.totalRuns ?? 0));
  return (
    <div>
      <div className="mb-1 flex items-center justify-between text-[11px] text-slate-500 dark:text-zinc-400">
        <span>Throughput ({window === "24h" ? "hourly" : "daily"})</span>
        <span className="tabular-nums">peak {maxRuns} runs/{window === "24h" ? "hr" : "day"}</span>
      </div>
      <div
        aria-label="Runner throughput chart"
        className="flex h-14 items-end gap-0.5 rounded-md border border-slate-200/80 bg-slate-50/70 px-2 py-1.5 dark:border-zinc-800 dark:bg-zinc-950/60"
      >
        {buckets.map((b) => {
          const total = b.totalRuns ?? 0;
          const passed = b.passedRuns ?? 0;
          const failed = b.failedRuns ?? 0;
          const errored = b.erroredRuns ?? 0;
          const other = Math.max(0, total - passed - failed - errored);
          const heightPct = total === 0 ? 4 : Math.max(10, Math.round((total / maxRuns) * 100));
          const title = `${formatBucketLabel(b.bucketStart, window)}: ${total} runs (${passed} passed, ${failed} failed, ${errored} errored)${b.queueP50Ms ? ` · queue p50 ${formatDurationMs(b.queueP50Ms)}` : ""}`;
          return (
            <div
              className="flex h-full flex-1 flex-col justify-end"
              key={b.bucketStart ?? title}
              title={title}
            >
              {total === 0 ? (
                <div className="h-[2px] w-full rounded-sm bg-slate-200 dark:bg-zinc-800" />
              ) : (
                <div
                  className="flex w-full flex-col-reverse overflow-hidden rounded-sm"
                  style={{ height: `${heightPct}%` }}
                >
                  {passed > 0 ? (
                    <div
                      className="w-full bg-emerald-500/85 dark:bg-emerald-500/75"
                      style={{ flexGrow: passed }}
                    />
                  ) : null}
                  {other > 0 ? (
                    <div
                      className="w-full bg-slate-400/70 dark:bg-zinc-600"
                      style={{ flexGrow: other }}
                    />
                  ) : null}
                  {errored > 0 ? (
                    <div
                      className="w-full bg-amber-500/90"
                      style={{ flexGrow: errored }}
                    />
                  ) : null}
                  {failed > 0 ? (
                    <div
                      className="w-full bg-rose-500/90"
                      style={{ flexGrow: failed }}
                    />
                  ) : null}
                </div>
              )}
            </div>
          );
        })}
      </div>
    </div>
  );
}

export function RunnerStatsPanel({ daemonId }: { daemonId: string }) {
  const api = useApi();
  const [window, setWindow] = useState<RunnerStatsWindow>("24h");
  const { data, error, isLoading } = useQuery(daemonStatsQuery(api, daemonId, window));

  const summary = data?.summary;
  const checks = data?.checks ?? [];
  const buckets = data?.buckets ?? [];
  const recentRuns = data?.recentRuns ?? [];
  const passPct = passRatePercent(summary);

  return (
    <div className="mt-3 grid gap-3 border-t border-slate-200 pt-3 dark:border-zinc-800">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-xs font-medium text-zinc-900 dark:text-zinc-100">
          Runner stats &amp; latency
        </p>
        <div
          aria-label="Stats window"
          className="inline-flex rounded-md border border-slate-200 bg-slate-50 p-0.5 dark:border-zinc-800 dark:bg-zinc-950"
          role="group"
        >
          {WINDOWS.map((w) => {
            const active = window === w;
            return (
              <button
                aria-pressed={active}
                className={
                  active
                    ? "rounded px-2 py-0.5 text-[11px] font-medium bg-zinc-900 text-white dark:bg-zinc-100 dark:text-zinc-950"
                    : "rounded px-2 py-0.5 text-[11px] font-medium text-slate-600 hover:text-zinc-900 dark:text-zinc-400 dark:hover:text-zinc-100"
                }
                key={w}
                onClick={() => setWindow(w)}
                type="button"
              >
                {w}
              </button>
            );
          })}
        </div>
      </div>

      {isLoading ? (
        <p className="text-xs text-slate-500 dark:text-zinc-400">Loading runner stats…</p>
      ) : error ? (
        <p className="text-xs text-rose-700 dark:text-rose-300">
          Failed to load stats: {error instanceof Error ? error.message : String(error)}
        </p>
      ) : !summary || (summary.totalRuns ?? 0) === 0 ? (
        <p className="rounded-md border border-dashed border-slate-200 px-3 py-2 text-xs text-slate-500 dark:border-zinc-800 dark:text-zinc-400">
          No check runs recorded on this runner in the last {window}.
        </p>
      ) : (
        <>
          <dl className="grid grid-cols-2 gap-2 sm:grid-cols-4">
            <div className="rounded-md border border-slate-200/80 bg-slate-50/70 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/60">
              <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Runs ({window})</dt>
              <dd className="mt-0.5 text-base font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {summary.totalRuns ?? 0}
              </dd>
              <p className="mt-0.5 text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
                {summary.passedRuns ?? 0} ok · {summary.failedRuns ?? 0} fail
                {(summary.erroredRuns ?? 0) > 0 ? ` · ${summary.erroredRuns} err` : ""}
              </p>
            </div>
            <div className="rounded-md border border-slate-200/80 bg-slate-50/70 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/60">
              <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Pass rate</dt>
              <dd className="mt-0.5 text-base font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {passPct !== null ? `${passPct}%` : "—"}
              </dd>
              <p className="mt-0.5 text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
                busy {formatDurationMs(summary.totalExecMs)}
              </p>
            </div>
            <div className="rounded-md border border-slate-200/80 bg-slate-50/70 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/60">
              <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Queue latency p50</dt>
              <dd className="mt-0.5 text-base font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {formatDurationMs(summary.queueP50Ms)}
              </dd>
              <p className="mt-0.5 text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
                p95 {formatDurationMs(summary.queueP95Ms)} · avg {formatDurationMs(summary.queueMeanMs)}
              </p>
            </div>
            <div className="rounded-md border border-slate-200/80 bg-slate-50/70 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/60">
              <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Run duration p50</dt>
              <dd className="mt-0.5 text-base font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {formatDurationMs(summary.runP50Ms)}
              </dd>
              <p className="mt-0.5 text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
                p95 {formatDurationMs(summary.runP95Ms)} · e2e {formatDurationMs(summary.totalP50Ms)}
              </p>
            </div>
          </dl>

          <ThroughputBars buckets={buckets} window={window} />

          {checks.length > 0 ? (
            <div className="overflow-x-auto rounded-md border border-slate-200/80 dark:border-zinc-800">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-slate-200 bg-slate-50/80 text-[11px] font-medium text-slate-500 dark:border-zinc-800 dark:bg-zinc-950/60 dark:text-zinc-400">
                  <tr>
                    <th className="px-2.5 py-1.5">Check</th>
                    <th className="px-2 py-1.5 text-right">Runs</th>
                    <th className="px-2 py-1.5 text-right">Pass / Fail / Err</th>
                    <th className="px-2 py-1.5 text-right">Queue p50</th>
                    <th className="px-2 py-1.5 text-right">Run p50</th>
                    <th className="px-2 py-1.5 text-right">Run p95</th>
                    <th className="px-2.5 py-1.5 text-right">Busy</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-100 tabular-nums dark:divide-zinc-800/80">
                  {checks.map((c) => (
                    <tr key={c.checkName}>
                      <td className="px-2.5 py-1.5 font-mono text-[11px] text-zinc-900 dark:text-zinc-100">
                        {c.checkName}
                      </td>
                      <td className="px-2 py-1.5 text-right text-slate-700 dark:text-zinc-300">
                        {c.totalRuns ?? 0}
                      </td>
                      <td className="px-2 py-1.5 text-right text-[11px] text-slate-600 dark:text-zinc-400">
                        <span className="text-emerald-700 dark:text-emerald-400">{c.passedRuns ?? 0}</span>
                        {" / "}
                        <span className={(c.failedRuns ?? 0) > 0 ? "text-rose-700 dark:text-rose-400" : ""}>
                          {c.failedRuns ?? 0}
                        </span>
                        {" / "}
                        <span className={(c.erroredRuns ?? 0) > 0 ? "text-amber-700 dark:text-amber-400" : ""}>
                          {c.erroredRuns ?? 0}
                        </span>
                      </td>
                      <td className="px-2 py-1.5 text-right text-slate-600 dark:text-zinc-400">
                        {formatDurationMs(c.queueP50Ms)}
                      </td>
                      <td className="px-2 py-1.5 text-right text-zinc-900 dark:text-zinc-100">
                        {formatDurationMs(c.runP50Ms)}
                      </td>
                      <td className="px-2 py-1.5 text-right text-slate-600 dark:text-zinc-400">
                        {formatDurationMs(c.runP95Ms)}
                      </td>
                      <td className="px-2.5 py-1.5 text-right text-slate-600 dark:text-zinc-400">
                        {formatDurationMs(c.totalExecMs)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}

          {recentRuns.length > 0 ? (
            <div>
              <p className="mb-1 text-[11px] font-medium text-slate-500 dark:text-zinc-400">
                Recent runs
              </p>
              <ul className="divide-y divide-slate-100 rounded-md border border-slate-200/80 text-xs dark:divide-zinc-800/80 dark:border-zinc-800">
                {recentRuns.slice(0, 10).map((run) => (
                  <li
                    className="flex flex-wrap items-center justify-between gap-2 px-2.5 py-1.5"
                    key={run.id}
                  >
                    <div className="flex min-w-0 items-center gap-2">
                      <span
                        className={`inline-flex shrink-0 items-center rounded-full px-1.5 py-0.5 text-[10px] font-medium ${runStatusClass(run.status)}`}
                      >
                        {run.status}
                      </span>
                      <span className="truncate font-mono text-[11px] text-zinc-900 dark:text-zinc-100">
                        {run.checkName}
                      </span>
                      {run.changesetId ? (
                        <Link
                          className="shrink-0 font-mono text-[11px] text-sky-700 underline decoration-sky-300 underline-offset-2 hover:decoration-sky-700 dark:text-sky-300"
                          params={{ id: shortChangesetId(run.changesetId) || run.changesetId }}
                          to="/cs/$id"
                        >
                          {shortChangesetId(run.changesetId) || run.changesetId}
                        </Link>
                      ) : null}
                    </div>
                    <span className="text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
                      q {formatDurationMs(run.queueMs)} · {formatDurationMs(run.durationMs)}
                      {run.createdAt ? ` · ${formatRelativeTime(run.createdAt)}` : ""}
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}
