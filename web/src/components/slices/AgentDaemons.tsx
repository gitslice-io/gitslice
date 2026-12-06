import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState, type FormEvent } from "react";

import type { AgentDaemon, SliceRef } from "../../api/types";
import { useApi } from "../../api/useApi";
import { useAppAuth } from "../../auth/AppAuthProvider";
import { agentDaemonsKey, agentDaemonsQuery } from "../../queries/agents";
import { checkRunsAllKeyPrefix } from "../../queries/checks";
import { sliceRefKeyPrefix } from "../../queries/slices";
import {
  daemonName,
  formatByteSize,
  isInAnyPool,
  isStandaloneJobRunner,
  runnerGroups,
  runnerLabels,
  sortDaemonsOnlineFirst
} from "../../lib/daemons";
import { toSliceRouteParams } from "../../lib/sliceRoutes";
import { formatRelativeTime } from "../../lib/time";
import { Button } from "../ui/Button";
import { InfoPopover } from "../ui/InfoPopover";
import { Input } from "../ui/Input";
import { RunnerIdChip, RunnerSpecBadges, RunnerStatusPill } from "./RunnerUI";
import { formatUptimeSeconds, RunnerStatsStrip } from "./RunnerStatsPanel";
import { getErrorMessage } from "./SlicePageParts";

const MAX_NAME_LENGTH = 64;
const LABEL_SUGGESTIONS = ["ci", "deploy", "prod", "gpu", "macos"] as const;

// parseSliceInput reads "account/slice" or "account:slice".
function parseSliceInput(input: string): SliceRef | null {
  const match = /^([^/:\s]+)[/:]([^/:\s]+)$/.exec(input.trim());
  return match ? { account: match[1], slice: match[2] } : null;
}

type RunnerFilter =
  | { kind: "all" }
  | { kind: "ci_pool" }
  | { kind: "job_runners" }
  | { kind: "tag"; value: string };

// AgentDaemons lists the registered runners you started with
// `gs runner start --name <name>` (and those of agents/accounts
// you administer), sorted online-first with purpose filters, server-managed
// label editing, and offline runners tucked in a native <details> disclosure.
export function AgentDaemons() {
  const api = useApi();
  const { isLoaded, isSignedIn } = useAppAuth();
  const [filter, setFilter] = useState<RunnerFilter>({ kind: "all" });
  const enabled = Boolean(isLoaded && isSignedIn);
  const query = useQuery({
    ...agentDaemonsQuery(api),
    enabled,
    retry: false
  });
  if (!enabled || query.isPending || query.isError) {
    return null;
  }
  const sorted = sortDaemonsOnlineFirst(query.data ?? []);
  const hasPoolRunners = sorted.some((d) => isInAnyPool(d));
  const hasJobRunners = sorted.some((d) => isStandaloneJobRunner(d));

  const filterTags: string[] = [];
  const seenTag = new Set<string>();
  for (const daemon of sorted) {
    for (const group of runnerGroups(daemon)) {
      if (!seenTag.has(group)) {
        seenTag.add(group);
        filterTags.push(group);
      }
    }
    for (const label of runnerLabels(daemon)) {
      if (!seenTag.has(label)) {
        seenTag.add(label);
        filterTags.push(label);
      }
    }
  }

  const filtered = sorted.filter((daemon) => {
    switch (filter.kind) {
      case "all":
        return true;
      case "ci_pool":
        return isInAnyPool(daemon);
      case "job_runners":
        return isStandaloneJobRunner(daemon);
      case "tag":
        return (
          runnerGroups(daemon).includes(filter.value) ||
          runnerLabels(daemon).includes(filter.value)
        );
    }
  });
  const onlineDaemons = filtered.filter((d) => d.status === "online");
  const offlineDaemons = filtered.filter((d) => d.status !== "online");
  const showFilterBar = sorted.length > 1 && (hasPoolRunners || hasJobRunners || filterTags.length > 0);

  const filterPillClass = (active: boolean) =>
    active
      ? "inline-flex items-center rounded-full bg-zinc-900 px-2.5 py-1 text-xs font-medium text-white dark:bg-zinc-100 dark:text-zinc-950"
      : "inline-flex items-center rounded-full border border-slate-200 bg-white px-2.5 py-1 text-xs font-medium text-slate-600 transition hover:bg-slate-50 hover:text-zinc-900 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-100";

  return (
    <section aria-labelledby="runners-heading">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-1.5">
          <h2
            className="text-sm font-semibold text-zinc-950 dark:text-zinc-50"
            id="runners-heading"
          >
            Registered runners
          </h2>
          <InfoPopover docSection="runners" label="About registered runners">
            Machines running{" "}
            <code className="font-mono text-[11px]">
              gs runner start --name &lt;name&gt;
            </code>{" "}
            or <code className="font-mono text-[11px]">gs runner poll</code> — yours and those of
            agents and accounts you administer. Assign labels inside Manage to route CI checks or
            deploy automations to specific machines.
          </InfoPopover>
        </div>
        {sorted.length > 0 ? (
          <span className="text-xs text-slate-500 dark:text-zinc-400">
            {onlineDaemons.length} online
            {offlineDaemons.length > 0 ? ` · ${offlineDaemons.length} offline` : ""}
          </span>
        ) : null}
      </div>

      {showFilterBar ? (
        <div aria-label="Filter runners" className="mt-2.5 flex flex-wrap items-center gap-1.5" role="group">
          <button
            aria-pressed={filter.kind === "all"}
            className={filterPillClass(filter.kind === "all")}
            onClick={() => setFilter({ kind: "all" })}
            type="button"
          >
            All ({sorted.length})
          </button>
          {hasPoolRunners ? (
            <button
              aria-pressed={filter.kind === "ci_pool"}
              className={filterPillClass(filter.kind === "ci_pool")}
              onClick={() => setFilter({ kind: "ci_pool" })}
              type="button"
            >
              CI pool
            </button>
          ) : null}
          {hasJobRunners ? (
            <button
              aria-pressed={filter.kind === "job_runners"}
              className={filterPillClass(filter.kind === "job_runners")}
              onClick={() => setFilter({ kind: "job_runners" })}
              type="button"
            >
              Job runners
            </button>
          ) : null}
          {filterTags.map((tag) => {
            const active = filter.kind === "tag" && filter.value === tag;
            return (
              <button
                aria-pressed={active}
                className={`${filterPillClass(active)} font-mono`}
                key={tag}
                onClick={() => setFilter(active ? { kind: "all" } : { kind: "tag", value: tag })}
                type="button"
              >
                {tag}
              </button>
            );
          })}
        </div>
      ) : null}

      <div className="mt-3 grid gap-3">
        {sorted.length === 0 ? (
          <div className="rounded-lg border border-dashed border-slate-300 p-4 text-sm leading-6 text-slate-600 dark:border-zinc-700 dark:text-zinc-400">
            No runners registered yet. On a machine that should run checks and folder automations,
            run{" "}
            <code className="font-mono text-xs">
              gs runner start --name &lt;name&gt;
            </code>{" "}
            and it appears here.
          </div>
        ) : filtered.length === 0 ? (
          <div className="rounded-lg border border-dashed border-slate-200 p-4 text-xs text-slate-500 dark:border-zinc-800 dark:text-zinc-400">
            No runners match this filter.{" "}
            <button
              className="font-medium text-sky-700 underline underline-offset-2 dark:text-sky-300"
              onClick={() => setFilter({ kind: "all" })}
              type="button"
            >
              Show all runners
            </button>
          </div>
        ) : (
          <>
            {onlineDaemons.length > 0 ? (
              <ul className="divide-y divide-slate-200 overflow-hidden rounded-lg border border-slate-200 bg-white shadow-sm shadow-slate-200/50 dark:divide-zinc-800 dark:border-zinc-800 dark:bg-zinc-900 dark:shadow-black/50">
                {onlineDaemons.map((daemon) => (
                  <RunnerRow daemon={daemon} key={daemon.id ?? daemon.name} />
                ))}
              </ul>
            ) : null}

            {offlineDaemons.length > 0 ? (
              <details
                className="group overflow-hidden rounded-lg border border-slate-200 bg-white/70 dark:border-zinc-800 dark:bg-zinc-900/60"
                open={onlineDaemons.length === 0}
              >
                <summary className="flex cursor-pointer list-none items-center justify-between gap-2 px-4 py-2.5 text-xs font-medium text-slate-600 transition hover:bg-slate-50 dark:text-zinc-400 dark:hover:bg-zinc-800/50 [&::-webkit-details-marker]:hidden">
                  <span>Offline runners ({offlineDaemons.length})</span>
                  <span
                    aria-hidden="true"
                    className="text-[11px] text-slate-400 transition group-open:rotate-180 dark:text-zinc-500"
                  >
                    ▾
                  </span>
                </summary>
                <ul className="divide-y divide-slate-200 border-t border-slate-200 dark:divide-zinc-800 dark:border-zinc-800">
                  {offlineDaemons.map((daemon) => (
                    <RunnerRow daemon={daemon} key={daemon.id ?? daemon.name} />
                  ))}
                </ul>
              </details>
            ) : null}
          </>
        )}
      </div>
    </section>
  );
}

function RunnerRow({ daemon }: { daemon: AgentDaemon }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [managing, setManaging] = useState(false);
  const [name, setName] = useState("");
  const [labelInput, setLabelInput] = useState("");
  const shown = daemonName(daemon);
  const renamed = Boolean(daemon.displayName) && daemon.displayName !== daemon.name;
  const online = daemon.status === "online";
  const ciSlices = daemon.ciSlices ?? [];
  const ciAccounts = daemon.ciAccounts ?? [];
  const exposedTo = daemon.exposedTo ?? [];
  const serverLabels = daemon.labels ?? [];
  const manageable = daemon.manageable !== false;
  const standalone = isStandaloneJobRunner(daemon);
  const inPool = isInAnyPool(daemon);
  const [exposeInput, setExposeInput] = useState("");
  const exposeRef = parseSliceInput(exposeInput);

  const refreshDaemons = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: agentDaemonsKey }),
      queryClient.invalidateQueries({ queryKey: sliceRefKeyPrefix })
    ]);
  };
  const expose = useMutation({
    mutationFn: (slice: SliceRef) => api.exposeDaemon({ daemonId: daemon.id, slice }),
    onSuccess: async () => {
      setExposeInput("");
      await refreshDaemons();
    }
  });
  const unexpose = useMutation({
    mutationFn: (slice: SliceRef) => api.unexposeDaemon({ daemonId: daemon.id, slice }),
    onSuccess: refreshDaemons
  });
  const updateLabels = useMutation({
    mutationFn: (labels: string[]) => api.setDaemonLabels({ daemonId: daemon.id, labels }),
    onSuccess: async () => {
      setLabelInput("");
      await refreshDaemons();
    }
  });
  const rename = useMutation({
    mutationFn: (displayName: string) =>
      api.renameDaemon({ daemonId: daemon.id, displayName }),
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: agentDaemonsKey }),
        queryClient.invalidateQueries({ queryKey: sliceRefKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: checkRunsAllKeyPrefix })
      ]);
    }
  });

  function toggleManage() {
    if (!managing) {
      rename.reset();
      expose.reset();
      unexpose.reset();
      updateLabels.reset();
      setLabelInput("");
      setName(daemon.displayName || daemon.name || "");
    }
    setManaging((open) => !open);
  }

  function submitRename(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const next = name.trim();
    if (!next || next === shown) {
      return;
    }
    rename.mutate(next);
  }

  function addLabel(raw: string) {
    const clean = raw.trim().toLowerCase();
    if (!clean) {
      return;
    }
    const existing = serverLabels.map((l) => l.toLowerCase());
    if (existing.includes(clean)) {
      setLabelInput("");
      return;
    }
    updateLabels.mutate([...serverLabels, clean]);
  }

  function removeLabel(target: string) {
    updateLabels.mutate(serverLabels.filter((l) => l.toLowerCase() !== target.toLowerCase()));
  }

  const metaParts: string[] = [];
  if (daemon.account) {
    metaParts.push(`@${daemon.account}`);
  }
  if (renamed) {
    metaParts.push(`starts as ${daemon.name}`);
  }
  metaParts.push(
    online
      ? "connected"
      : daemon.lastSeenAt
        ? `last seen ${formatRelativeTime(daemon.lastSeenAt)}`
        : "never seen"
  );
  if (daemon.mine === false) {
    metaParts.push("co-owned");
  }

  const unusedSuggestions = LABEL_SUGGESTIONS.filter(
    (suggestion) => !serverLabels.some((l) => l.toLowerCase() === suggestion)
  );

  return (
    <li className="px-4 py-3.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <p className="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50" title={shown}>
            {shown}
          </p>
          <RunnerStatusPill online={online} />
          {inPool ? (
            <span className="inline-flex shrink-0 items-center rounded-full bg-zinc-100 px-2 py-0.5 text-[11px] font-medium text-zinc-700 dark:bg-zinc-800 dark:text-zinc-300">
              CI pool
            </span>
          ) : null}
          {standalone ? (
            <span
              className="inline-flex shrink-0 items-center rounded-full bg-amber-50 px-2 py-0.5 text-[11px] font-medium text-amber-800 dark:bg-amber-950/40 dark:text-amber-300"
              title="Polls for targeted automations (such as deploys)"
            >
              Job runner
            </span>
          ) : null}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {manageable && daemon.id ? (
            <Link
              aria-label={`Stats ${shown}`}
              className="inline-flex items-center justify-center rounded-md border border-slate-200 bg-white px-2.5 py-1 text-xs font-medium text-zinc-900 shadow-xs transition hover:bg-slate-50 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sky-600 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-100 dark:hover:bg-zinc-800"
              params={{ daemonId: daemon.id }}
              to="/runners/$daemonId"
            >
              Stats
            </Link>
          ) : null}
          <Button
            aria-expanded={managing}
            aria-label={`Manage ${shown}`}
            onClick={toggleManage}
            size="xs"
            variant="secondary"
          >
            {managing ? "Done" : "Manage"}
          </Button>
        </div>
      </div>

      <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-slate-500 dark:text-zinc-400">
        <span>{metaParts.join(" · ")}</span>
        {daemon.id ? <RunnerIdChip id={daemon.id} /> : null}
      </div>

      <RunnerSpecBadges daemon={daemon} />
      <RunnerStatsStrip daemon={daemon} />

      <p className="mt-1.5 text-xs text-slate-500 dark:text-zinc-400">
        {ciAccounts.length === 0 && ciSlices.length === 0 ? (
          standalone
            ? "Runs targeted automations (e.g. deploys)"
            : "Not assigned to an account or slice"
        ) : (
          <>
            {ciAccounts.length > 0 ? (
              <>
                Default runner for{" "}
                {ciAccounts.map((acct, index) => (
                  <span key={acct}>
                    {index > 0 ? ", " : ""}
                    <Link
                      className="underline decoration-slate-300 underline-offset-2 hover:decoration-slate-700"
                      params={{ account: acct }}
                      to="/accounts/$account"
                    >
                      @{acct}
                    </Link>
                  </span>
                ))}
                {ciSlices.length > 0 ? " · " : ""}
              </>
            ) : null}
            {ciSlices.length > 0 ? (
              <>
                Assigned to{" "}
                {ciSlices.map((ref, index) => {
                  const params = toSliceRouteParams(ref);
                  const label = `${ref.account}/${ref.slice}`;
                  return (
                    <span key={label}>
                      {index > 0 ? ", " : ""}
                      {params ? (
                        <Link
                          className="underline decoration-slate-300 underline-offset-2 hover:decoration-slate-700"
                          params={params}
                          to="/slices/$account/$slice/settings"
                        >
                          {label}
                        </Link>
                      ) : (
                        label
                      )}
                    </span>
                  );
                })}
              </>
            ) : null}
          </>
        )}
        {manageable && !managing && exposedTo.length > 0 ? (
          <>
            {" · "}Shared with {exposedTo.length} {exposedTo.length === 1 ? "slice" : "slices"}
          </>
        ) : null}
      </p>

      {managing ? (
        <div className="mt-3 grid gap-4 border-t border-slate-200 pt-3 dark:border-zinc-800 sm:grid-cols-2">
          {daemon.metadata ? (
            <dl className="grid grid-cols-2 gap-x-4 gap-y-1.5 rounded-md border border-slate-200 bg-slate-50/70 p-2.5 text-xs dark:border-zinc-800 dark:bg-zinc-950/60 sm:col-span-2 sm:grid-cols-4">
              {daemon.metadata.hostname ? (
                <div>
                  <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Host</dt>
                  <dd
                    className="truncate font-mono text-zinc-900 dark:text-zinc-100"
                    title={daemon.metadata.hostname}
                  >
                    {daemon.metadata.hostname}
                  </dd>
                </div>
              ) : null}
              {daemon.metadata.cpuModel ? (
                <div className="col-span-2">
                  <dt className="text-[11px] text-slate-500 dark:text-zinc-400">CPU</dt>
                  <dd
                    className="truncate text-zinc-900 dark:text-zinc-100"
                    title={daemon.metadata.cpuModel}
                  >
                    {daemon.metadata.cpuModel}
                  </dd>
                </div>
              ) : null}
              {formatByteSize(daemon.metadata.diskFreeBytes) ? (
                <div>
                  <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Free disk</dt>
                  <dd className="text-zinc-900 dark:text-zinc-100">
                    {formatByteSize(daemon.metadata.diskFreeBytes)}
                  </dd>
                </div>
              ) : null}
              {formatUptimeSeconds(daemon.metadata.uptimeSeconds) ? (
                <div>
                  <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Uptime</dt>
                  <dd className="text-zinc-900 dark:text-zinc-100">
                    {formatUptimeSeconds(daemon.metadata.uptimeSeconds)}
                  </dd>
                </div>
              ) : null}
              <div>
                <dt className="text-[11px] text-slate-500 dark:text-zinc-400">Execution</dt>
                <dd className="text-zinc-900 dark:text-zinc-100">
                  {daemon.metadata.allowHostExec ? "Container + host" : "Container only"}
                </dd>
              </div>
            </dl>
          ) : null}

          {manageable && typeof api.setDaemonLabels === "function" ? (
            <div className="grid content-start gap-2 text-xs text-slate-600 dark:text-zinc-400 sm:col-span-2">
              <p className="font-medium text-zinc-800 dark:text-zinc-200">Purpose labels</p>
              <p>
                Tag this runner (for example <code className="font-mono">ci</code>,{" "}
                <code className="font-mono">deploy</code>, <code className="font-mono">gpu</code>)
                to route checks or deploy automations to it without restarting.
              </p>
              {serverLabels.length > 0 ? (
                <ul className="flex flex-wrap gap-1.5">
                  {serverLabels.map((label) => (
                    <li
                      className="inline-flex items-center gap-1 rounded-md border border-sky-200 bg-sky-50 px-2 py-0.5 font-mono text-sky-900 dark:border-sky-900/60 dark:bg-sky-950/40 dark:text-sky-200"
                      key={label}
                    >
                      <span>{label}</span>
                      <button
                        aria-label={`Remove label ${label} from ${shown}`}
                        className="ml-0.5 text-sky-600 hover:text-rose-700 dark:text-sky-300 dark:hover:text-rose-300"
                        disabled={updateLabels.isPending}
                        onClick={() => removeLabel(label)}
                        type="button"
                      >
                        ×
                      </button>
                    </li>
                  ))}
                </ul>
              ) : null}
              <form
                className="flex flex-wrap items-center gap-2"
                onSubmit={(event) => {
                  event.preventDefault();
                  addLabel(labelInput);
                }}
              >
                <Input
                  aria-label={`Add label to ${shown}`}
                  className="h-8 max-w-xs px-2 font-mono text-xs"
                  onChange={(event) => setLabelInput(event.target.value)}
                  placeholder="deploy, prod-vm, gpu…"
                  value={labelInput}
                />
                <Button
                  disabled={updateLabels.isPending || !labelInput.trim()}
                  size="xs"
                  type="submit"
                  variant="secondary"
                >
                  {updateLabels.isPending ? "Saving…" : "Add label"}
                </Button>
                {unusedSuggestions.length > 0 ? (
                  <div className="flex flex-wrap items-center gap-1">
                    {unusedSuggestions.map((suggestion) => (
                      <button
                        aria-label={`Quick add label ${suggestion} to ${shown}`}
                        className="rounded border border-dashed border-slate-300 px-1.5 py-0.5 font-mono text-[11px] text-slate-600 transition hover:border-slate-400 hover:text-zinc-900 disabled:opacity-50 dark:border-zinc-700 dark:text-zinc-400 dark:hover:border-zinc-500 dark:hover:text-zinc-100"
                        disabled={updateLabels.isPending}
                        key={suggestion}
                        onClick={() => addLabel(suggestion)}
                        type="button"
                      >
                        +{suggestion}
                      </button>
                    ))}
                  </div>
                ) : null}
              </form>
              {updateLabels.error ? (
                <p className="text-xs text-rose-700 dark:text-rose-300" role="alert">
                  {getErrorMessage(updateLabels.error)}
                </p>
              ) : null}
            </div>
          ) : null}

          <form className="grid content-start gap-2" onSubmit={submitRename}>
            <label className="grid gap-1 text-xs font-medium text-zinc-800 dark:text-zinc-200">
              Display name
              <Input
                className="h-8 px-2"
                maxLength={MAX_NAME_LENGTH}
                onChange={(event) => setName(event.target.value)}
                value={name}
              />
            </label>
            {rename.error ? (
              <p className="text-xs text-rose-700 dark:text-rose-300" role="alert">
                {getErrorMessage(rename.error)}
              </p>
            ) : null}
            <div className="flex flex-wrap items-center gap-2">
              <Button
                disabled={rename.isPending || !name.trim() || name.trim() === shown}
                size="xs"
                type="submit"
                variant="primary"
              >
                {rename.isPending ? "Saving…" : "Save name"}
              </Button>
              {renamed ? (
                <Button
                  className="underline underline-offset-2"
                  disabled={rename.isPending}
                  onClick={() => rename.mutate("")}
                  size="xs"
                  variant="ghost"
                >
                  Use {daemon.name}
                </Button>
              ) : null}
            </div>
          </form>

          {manageable ? (
            <div className="grid content-start gap-2 text-xs text-slate-600 dark:text-zinc-400">
              <p className="font-medium text-zinc-800 dark:text-zinc-200">Share with slices</p>
              <p>
                {exposedTo.length === 0
                  ? "Not shared with any slice yet."
                  : "Shared with (their owners can choose this runner):"}
              </p>
              {exposedTo.length > 0 ? (
                <ul className="flex flex-wrap gap-1.5">
                  {exposedTo.map((ref) => {
                    const label = `${ref.account}/${ref.slice}`;
                    return (
                      <li
                        className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-slate-50 px-2 py-0.5 text-zinc-800 dark:border-zinc-700 dark:bg-zinc-800 dark:text-zinc-200"
                        key={label}
                      >
                        <span>{label}</span>
                        <button
                          aria-label={`Stop sharing ${shown} with ${label}`}
                          className="ml-0.5 text-slate-500 hover:text-rose-700 dark:text-zinc-400 dark:hover:text-rose-300"
                          disabled={unexpose.isPending}
                          onClick={() => unexpose.mutate(ref)}
                          type="button"
                        >
                          ×
                        </button>
                      </li>
                    );
                  })}
                </ul>
              ) : null}
              <form
                className="flex items-center gap-2"
                onSubmit={(event) => {
                  event.preventDefault();
                  if (exposeRef) {
                    expose.mutate(exposeRef);
                  }
                }}
              >
                <Input
                  aria-label={`Share ${shown} with a slice`}
                  className="h-8 px-2 text-xs"
                  onChange={(event) => setExposeInput(event.target.value)}
                  placeholder="account/slice"
                  value={exposeInput}
                />
                <Button
                  disabled={expose.isPending || !exposeRef}
                  size="xs"
                  type="submit"
                  variant="secondary"
                >
                  {expose.isPending ? "Sharing…" : "Share"}
                </Button>
              </form>
              {expose.error || unexpose.error ? (
                <p className="text-xs text-rose-700 dark:text-rose-300" role="alert">
                  {getErrorMessage(expose.error ?? unexpose.error)}
                </p>
              ) : null}
            </div>
          ) : null}
        </div>
      ) : null}
    </li>
  );
}
