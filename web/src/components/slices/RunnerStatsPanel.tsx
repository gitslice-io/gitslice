import { Link } from "@tanstack/react-router";

import type {
  AgentDaemon,
  GetDaemonStatsResponse,
  RunnerCheckStat,
  RunnerStatsBucket,
  RunnerStatsSummary
} from "../../api/types";
import { formatByteSize } from "../../lib/runners";
import { shortChangesetId } from "../../lib/objectId";
import { formatRelativeTime } from "../../lib/time";
import type { RunnerStatsWindow } from "../../queries/runners";
import { RunnerSpecBadges } from "./RunnerUI";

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

function diskStatus(daemon?: AgentDaemon): { freeBytes: number; low: boolean; crit: boolean } {
  const raw = daemon?.metadata?.diskFreeBytes;
  const freeBytes = typeof raw === "string" ? Number(raw) : (raw ?? 0);
  const valid = Number.isFinite(freeBytes) && freeBytes > 0;
  return {
    freeBytes: valid ? freeBytes : 0,
    low: valid && freeBytes < LOW_DISK_WARN_BYTES,
    crit: valid && freeBytes < LOW_DISK_CRIT_BYTES
  };
}

export function RunnerWindowSwitcher({
  window,
  onChange
}: {
  window: RunnerStatsWindow;
  onChange: (next: RunnerStatsWindow) => void;
}) {
  return (
    <div
      aria-label="Stats window"
      className="inline-flex rounded-md border border-slate-200 bg-white p-0.5 shadow-xs dark:border-zinc-800 dark:bg-zinc-900"
      role="group"
    >
      {WINDOWS.map((w) => {
        const active = window === w;
        return (
          <button
            aria-pressed={active}
            className={
              active
                ? "min-h-7 rounded px-2.5 py-1 text-xs font-medium bg-zinc-900 text-white dark:bg-zinc-100 dark:text-zinc-950"
                : "min-h-7 rounded px-2.5 py-1 text-xs font-medium text-slate-600 transition hover:text-zinc-900 dark:text-zinc-400 dark:hover:text-zinc-100"
            }
            key={w}
            onClick={() => onChange(w)}
            type="button"
          >
            {w}
          </button>
        );
      })}
    </div>
  );
}

export function RunnerStatsStrip({ daemon }: { daemon: AgentDaemon }) {
  const s = daemon.stats24h;
  const totalRuns = s?.totalRuns ?? 0;
  const running = s?.runningRuns ?? 0;
  const queued = s?.queuedRuns ?? 0;
  const errored = s?.erroredRuns ?? 0;
  const slots = daemon.metadata?.checkConcurrency ?? 0;
  const disk = diskStatus(daemon);

  if (totalRuns === 0 && running === 0 && queued === 0 && !disk.low) {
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
      {disk.low ? (
        <span
          className={
            disk.crit
              ? "inline-flex items-center rounded-full bg-rose-50 px-2 py-0.5 font-medium text-rose-800 dark:bg-rose-950/40 dark:text-rose-300"
              : "inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-950/40 dark:text-amber-300"
          }
        >
          Low disk: {formatByteSize(disk.freeBytes)} free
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

function ThroughputChartCard({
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
  const firstLabel = formatBucketLabel(buckets[0]?.bucketStart, window);
  const midLabel = formatBucketLabel(buckets[Math.floor(buckets.length / 2)]?.bucketStart, window);
  const lastLabel = formatBucketLabel(buckets[buckets.length - 1]?.bucketStart, window);

  return (
    <section className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div>
          <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
            Throughput ({window === "24h" ? "hourly" : "daily"})
          </h2>
          <p className="text-xs tabular-nums text-slate-500 dark:text-zinc-400">
            Peak {maxRuns} {maxRuns === 1 ? "run" : "runs"}/{window === "24h" ? "hr" : "day"}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-3 text-[11px] text-slate-500 dark:text-zinc-400">
          <span className="inline-flex items-center gap-1.5">
            <span aria-hidden="true" className="h-2 w-2 rounded-xs bg-emerald-500" />
            Passed
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span aria-hidden="true" className="h-2 w-2 rounded-xs bg-rose-500" />
            Failed
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span aria-hidden="true" className="h-2 w-2 rounded-xs bg-amber-500" />
            Errored
          </span>
        </div>
      </div>

      <div
        aria-label="Runner throughput chart"
        className="flex h-28 items-end gap-1 rounded-md border border-slate-200/80 bg-slate-50/70 px-2.5 py-2 sm:h-32 dark:border-zinc-800 dark:bg-zinc-950/60"
      >
        {buckets.map((b) => {
          const total = b.totalRuns ?? 0;
          const passed = b.passedRuns ?? 0;
          const failed = b.failedRuns ?? 0;
          const errored = b.erroredRuns ?? 0;
          const other = Math.max(0, total - passed - failed - errored);
          const heightPct = total === 0 ? 3 : Math.max(8, Math.round((total / maxRuns) * 100));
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
                    <div className="w-full bg-amber-500/90" style={{ flexGrow: errored }} />
                  ) : null}
                  {failed > 0 ? (
                    <div className="w-full bg-rose-500/90" style={{ flexGrow: failed }} />
                  ) : null}
                </div>
              )}
            </div>
          );
        })}
      </div>

      <div className="mt-1.5 flex items-center justify-between text-[11px] tabular-nums text-slate-500 dark:text-zinc-400">
        <span>{firstLabel}</span>
        <span>{midLabel}</span>
        <span>{lastLabel}</span>
      </div>
    </section>
  );
}

function PerCheckBreakdown({ checks }: { checks: RunnerCheckStat[] }) {
  if (checks.length === 0) {
    return null;
  }

  return (
    <section className="rounded-lg border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900">
      <div className="border-b border-slate-200 px-4 py-3 dark:border-zinc-800">
        <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
          By check ({checks.length})
        </h2>
      </div>

      {/* Stacked card layout on mobile (< sm) to avoid horizontal table scrolling. */}
      <ul className="divide-y divide-slate-100 sm:hidden dark:divide-zinc-800/80">
        {checks.map((c) => (
          <li className="grid gap-2 px-4 py-3" key={c.checkName}>
            <div className="flex items-start justify-between gap-2">
              <span className="break-all font-mono text-xs font-medium text-zinc-950 dark:text-zinc-50">
                {c.checkName}
              </span>
              <span className="shrink-0 text-xs tabular-nums text-slate-600 dark:text-zinc-400">
                <span className="font-medium text-emerald-700 dark:text-emerald-400">
                  {c.passedRuns ?? 0} ok
                </span>
                {(c.failedRuns ?? 0) > 0 ? (
                  <>
                    {" · "}
                    <span className="font-medium text-rose-700 dark:text-rose-400">
                      {c.failedRuns} fail
                    </span>
                  </>
                ) : null}
                {(c.erroredRuns ?? 0) > 0 ? (
                  <>
                    {" · "}
                    <span className="font-medium text-amber-700 dark:text-amber-400">
                      {c.erroredRuns} err
                    </span>
                  </>
                ) : null}
              </span>
            </div>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-1.5 text-xs tabular-nums">
              <div className="flex items-center justify-between gap-2">
                <dt className="text-slate-500 dark:text-zinc-400">Runs</dt>
                <dd className="font-medium text-zinc-900 dark:text-zinc-100">{c.totalRuns ?? 0}</dd>
              </div>
              <div className="flex items-center justify-between gap-2">
                <dt className="text-slate-500 dark:text-zinc-400">Queue p50</dt>
                <dd className="text-slate-700 dark:text-zinc-300">
                  {formatDurationMs(c.queueP50Ms)}
                </dd>
              </div>
              <div className="flex items-center justify-between gap-2">
                <dt className="text-slate-500 dark:text-zinc-400">Run p50 / p95</dt>
                <dd className="text-zinc-900 dark:text-zinc-100">
                  {formatDurationMs(c.runP50Ms)} / {formatDurationMs(c.runP95Ms)}
                </dd>
              </div>
              <div className="flex items-center justify-between gap-2">
                <dt className="text-slate-500 dark:text-zinc-400">Busy</dt>
                <dd className="text-slate-700 dark:text-zinc-300">
                  {formatDurationMs(c.totalExecMs)}
                </dd>
              </div>
            </dl>
          </li>
        ))}
      </ul>

      {/* Clean aligned table on sm+ viewports. */}
      <div className="hidden overflow-x-auto sm:block">
        <table className="w-full text-left text-xs">
          <thead className="border-b border-slate-200 bg-slate-50/80 text-[11px] font-medium text-slate-500 dark:border-zinc-800 dark:bg-zinc-950/60 dark:text-zinc-400">
            <tr>
              <th className="px-4 py-2">Check</th>
              <th className="px-3 py-2 text-right">Runs</th>
              <th className="px-3 py-2 text-right">Pass / Fail / Err</th>
              <th className="px-3 py-2 text-right">Queue p50</th>
              <th className="px-3 py-2 text-right">Run p50</th>
              <th className="px-3 py-2 text-right">Run p95</th>
              <th className="px-4 py-2 text-right">Busy</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100 tabular-nums dark:divide-zinc-800/80">
            {checks.map((c) => (
              <tr key={c.checkName}>
                <td className="px-4 py-2.5 font-mono text-xs text-zinc-900 dark:text-zinc-100">
                  {c.checkName}
                </td>
                <td className="px-3 py-2.5 text-right text-slate-700 dark:text-zinc-300">
                  {c.totalRuns ?? 0}
                </td>
                <td className="px-3 py-2.5 text-right text-xs text-slate-600 dark:text-zinc-400">
                  <span className="text-emerald-700 dark:text-emerald-400">
                    {c.passedRuns ?? 0}
                  </span>
                  {" / "}
                  <span className={(c.failedRuns ?? 0) > 0 ? "text-rose-700 dark:text-rose-400" : ""}>
                    {c.failedRuns ?? 0}
                  </span>
                  {" / "}
                  <span
                    className={(c.erroredRuns ?? 0) > 0 ? "text-amber-700 dark:text-amber-400" : ""}
                  >
                    {c.erroredRuns ?? 0}
                  </span>
                </td>
                <td className="px-3 py-2.5 text-right text-slate-600 dark:text-zinc-400">
                  {formatDurationMs(c.queueP50Ms)}
                </td>
                <td className="px-3 py-2.5 text-right font-medium text-zinc-900 dark:text-zinc-100">
                  {formatDurationMs(c.runP50Ms)}
                </td>
                <td className="px-3 py-2.5 text-right text-slate-600 dark:text-zinc-400">
                  {formatDurationMs(c.runP95Ms)}
                </td>
                <td className="px-4 py-2.5 text-right text-slate-600 dark:text-zinc-400">
                  {formatDurationMs(c.totalExecMs)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

export function RunnerStatsView({
  data,
  window
}: {
  data: GetDaemonStatsResponse;
  window: RunnerStatsWindow;
}) {
  const daemon = data.daemon;
  const summary = data.summary;
  const checks = data.checks ?? [];
  const buckets = data.buckets ?? [];
  const recentRuns = data.recentRuns ?? [];
  const passPct = passRatePercent(summary);
  const uptime = formatUptimeSeconds(daemon?.metadata?.uptimeSeconds);
  const slots = daemon?.metadata?.checkConcurrency ?? 0;
  const running = summary?.runningRuns ?? 0;
  const queued = summary?.queuedRuns ?? 0;
  const disk = diskStatus(daemon);

  return (
    <div className="grid gap-6">
      {daemon ? (
        <section className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 text-xs text-slate-600 dark:text-zinc-400">
            {daemon.version ? <span className="font-mono">v{daemon.version}</span> : null}
            {uptime ? <span>Uptime {uptime}</span> : null}
            <span>
              {daemon.status === "online"
                ? "Connected"
                : daemon.lastSeenAt
                  ? `Last seen ${formatRelativeTime(daemon.lastSeenAt)}`
                  : "Offline"}
            </span>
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
            {disk.low ? (
              <span
                className={
                  disk.crit
                    ? "inline-flex items-center rounded-full bg-rose-50 px-2 py-0.5 font-medium text-rose-800 dark:bg-rose-950/40 dark:text-rose-300"
                    : "inline-flex items-center rounded-full bg-amber-50 px-2 py-0.5 font-medium text-amber-800 dark:bg-amber-950/40 dark:text-amber-300"
                }
              >
                Low disk: {formatByteSize(disk.freeBytes)} free
              </span>
            ) : null}
          </div>
          <RunnerSpecBadges daemon={daemon} />
        </section>
      ) : null}

      {!summary || (summary.totalRuns ?? 0) === 0 ? (
        <div className="rounded-lg border border-dashed border-slate-300 bg-white px-4 py-8 text-center text-sm text-slate-500 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-400">
          No check runs recorded on this runner in the last {window}.
        </div>
      ) : (
        <>
          <dl className="grid grid-cols-2 gap-3 lg:grid-cols-4">
            <div className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
              <dt className="text-xs text-slate-500 dark:text-zinc-400">Runs ({window})</dt>
              <dd className="mt-1 text-2xl font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {summary.totalRuns ?? 0}
              </dd>
              <p className="mt-1 text-xs tabular-nums text-slate-500 dark:text-zinc-400">
                {summary.passedRuns ?? 0} ok · {summary.failedRuns ?? 0} fail
                {(summary.erroredRuns ?? 0) > 0 ? ` · ${summary.erroredRuns} err` : ""}
              </p>
            </div>
            <div className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
              <dt className="text-xs text-slate-500 dark:text-zinc-400">Pass rate</dt>
              <dd className="mt-1 text-2xl font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {passPct !== null ? `${passPct}%` : "—"}
              </dd>
              <p className="mt-1 text-xs tabular-nums text-slate-500 dark:text-zinc-400">
                Busy {formatDurationMs(summary.totalExecMs)}
              </p>
            </div>
            <div className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
              <dt className="text-xs text-slate-500 dark:text-zinc-400">Queue latency p50</dt>
              <dd className="mt-1 text-2xl font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {formatDurationMs(summary.queueP50Ms)}
              </dd>
              <p className="mt-1 text-xs tabular-nums text-slate-500 dark:text-zinc-400">
                p95 {formatDurationMs(summary.queueP95Ms)} · avg{" "}
                {formatDurationMs(summary.queueMeanMs)}
              </p>
            </div>
            <div className="rounded-lg border border-slate-200 bg-white p-4 dark:border-zinc-800 dark:bg-zinc-900">
              <dt className="text-xs text-slate-500 dark:text-zinc-400">Run duration p50</dt>
              <dd className="mt-1 text-2xl font-semibold tabular-nums text-zinc-950 dark:text-zinc-50">
                {formatDurationMs(summary.runP50Ms)}
              </dd>
              <p className="mt-1 text-xs tabular-nums text-slate-500 dark:text-zinc-400">
                p95 {formatDurationMs(summary.runP95Ms)} · e2e {formatDurationMs(summary.totalP50Ms)}
              </p>
            </div>
          </dl>

          <ThroughputChartCard buckets={buckets} window={window} />

          <PerCheckBreakdown checks={checks} />

          {recentRuns.length > 0 ? (
            <section className="rounded-lg border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900">
              <div className="border-b border-slate-200 px-4 py-3 dark:border-zinc-800">
                <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                  Recent runs ({recentRuns.length})
                </h2>
              </div>
              <ul className="divide-y divide-slate-100 text-xs dark:divide-zinc-800/80">
                {recentRuns.map((run) => (
                  <li
                    className="flex flex-col gap-1 px-4 py-2.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3"
                    key={run.id}
                  >
                    <div className="flex min-w-0 flex-wrap items-center gap-2">
                      <span
                        className={`inline-flex shrink-0 items-center rounded-full px-2 py-0.5 text-[11px] font-medium ${runStatusClass(run.status)}`}
                      >
                        {run.status}
                      </span>
                      <span className="min-w-0 truncate font-mono text-xs text-zinc-900 dark:text-zinc-100">
                        {run.checkName}
                      </span>
                      {run.changesetId ? (
                        <Link
                          className="shrink-0 font-mono text-xs text-sky-700 underline decoration-sky-300 underline-offset-2 hover:decoration-sky-700 dark:text-sky-300"
                          params={{ id: shortChangesetId(run.changesetId) || run.changesetId }}
                          to="/cs/$id"
                        >
                          {shortChangesetId(run.changesetId) || run.changesetId}
                        </Link>
                      ) : null}
                    </div>
                    <span className="shrink-0 text-xs tabular-nums text-slate-500 dark:text-zinc-400">
                      queue {formatDurationMs(run.queueMs)} · run {formatDurationMs(run.durationMs)}
                      {run.createdAt ? ` · ${formatRelativeTime(run.createdAt)}` : ""}
                    </span>
                  </li>
                ))}
              </ul>
            </section>
          ) : null}
        </>
      )}
    </div>
  );
}
