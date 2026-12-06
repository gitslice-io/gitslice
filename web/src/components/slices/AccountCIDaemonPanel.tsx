import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import type { AgentDaemon } from "../../api/types";
import { useApi } from "../../api/useApi";
import { daemonName, formatRunnerSpec, runnerLabels } from "../../lib/daemons";
import { accountCIDaemonsKey, accountCIDaemonsQuery } from "../../queries/accounts";
import { agentDaemonsKey, agentDaemonsQuery } from "../../queries/agents";
import { InfoPopover } from "../ui/InfoPopover";
import { SlicePanel, getErrorMessage } from "./SlicePageParts";

type AccountCIDaemonChange = { daemonId: string; add?: boolean; remove?: boolean };

const selectClass =
  "min-w-0 rounded-md border border-slate-300 dark:border-zinc-700 bg-white dark:bg-zinc-900 px-3 py-2 text-sm text-zinc-950 dark:text-zinc-50 outline-none transition focus:border-zinc-500 focus:ring-2 focus:ring-zinc-200 dark:focus:ring-zinc-700 disabled:cursor-not-allowed disabled:bg-slate-100 dark:disabled:bg-zinc-800 disabled:text-slate-500 dark:disabled:text-zinc-400";

export function AccountCIDaemonPanel({
  account,
  canEdit,
  className = "mt-10"
}: {
  account: string;
  canEdit: boolean;
  className?: string;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [saveMessage, setSaveMessage] = useState<string | null>(null);

  const poolQuery = useQuery({
    ...accountCIDaemonsQuery(api, account),
    enabled: Boolean(account)
  });

  const allDaemonsQuery = useQuery({
    ...agentDaemonsQuery(api),
    enabled: Boolean(account && canEdit && typeof api.listDaemons === "function")
  });

  const mutation = useMutation({
    mutationFn: (change: AccountCIDaemonChange) =>
      api.setAccountCIDaemon({ account, ...change }),
    onError: () => setSaveMessage(null),
    onMutate: () => setSaveMessage(null),
    onSuccess: async (updated) => {
      setSaveMessage("Runner pool updated.");
      queryClient.setQueryData(accountCIDaemonsKey(account), updated);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: accountCIDaemonsKey(account) }),
        queryClient.invalidateQueries({ queryKey: agentDaemonsKey })
      ]);
    }
  });

  const poolIds = poolQuery.data?.daemonIds ?? [];
  const poolNames = poolQuery.data?.daemonNames ?? [];
  const daemons = (allDaemonsQuery.data ?? []).filter((d) => d.manageable !== false);
  const onlineDaemons = daemons.filter(
    (d) => d.status === "online" && d.runtime?.toLowerCase() !== "runner"
  );
  const primaryId = poolIds[0] ?? "";
  const primaryDaemon = daemons.find((d) => d.id === primaryId);
  const primaryIsOnline = onlineDaemons.some((d) => d.id === primaryId);

  const pool = poolIds.map((id, index) => {
    const daemon = daemons.find((d) => d.id === id);
    return {
      id,
      daemon,
      name: poolNames[index] || daemonName(daemon, id)
    };
  });
  const backups = onlineDaemons.filter((d) => d.id && !poolIds.includes(d.id));
  const disabled = poolQuery.isPending || allDaemonsQuery.isPending || mutation.isPending || !canEdit;

  const error = poolQuery.error
    ? getErrorMessage(poolQuery.error)
    : allDaemonsQuery.error
      ? getErrorMessage(allDaemonsQuery.error)
      : mutation.error
        ? getErrorMessage(mutation.error)
        : "";

  if (!canEdit && pool.length === 0) {
    return null;
  }

  return (
    <section aria-label="Default runner pool" className={className || undefined}>
      <SlicePanel>
        <div className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(16rem,24rem)] lg:items-start">
          <div className="min-w-0">
            <div className="flex items-center gap-1.5">
              <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                Default runner pool
              </h2>
              <InfoPopover docSection="automations" label="About default runner pool">
                Containerized <span className="font-mono">.gitslice/automations.yaml</span> actions
                under <span className="font-mono">/{account}</span> run on the first online runner
                here unless a slice sets its own override.
              </InfoPopover>
            </div>
            <p className="mt-3 text-xs font-semibold uppercase tracking-normal text-slate-500 dark:text-zinc-400">
              {pool.length > 1 ? "Pool" : "Current"}
            </p>
            {pool.length > 1 ? (
              <ol className="mt-1 grid gap-2.5">
                {pool.map((member, index) => (
                  <li className="flex items-start justify-between gap-3" key={member.id}>
                    <PoolMemberSummary
                      daemon={member.daemon}
                      id={member.id}
                      index={index + 1}
                      name={member.name}
                    />
                    {canEdit ? (
                      <button
                        className="shrink-0 rounded-md border border-slate-300 bg-white px-2 py-1 text-xs font-medium text-slate-700 transition hover:bg-slate-50 disabled:opacity-60 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
                        disabled={disabled}
                        onClick={() => mutation.mutate({ daemonId: member.id, remove: true })}
                        type="button"
                      >
                        Remove
                      </button>
                    ) : null}
                  </li>
                ))}
              </ol>
            ) : pool.length === 1 ? (
              <div className="mt-1">
                <PoolMemberSummary
                  daemon={pool[0].daemon}
                  id={pool[0].id}
                  name={pool[0].name}
                />
              </div>
            ) : (
              <p className="mt-1 text-sm text-slate-600 dark:text-zinc-400">
                No account runners configured
              </p>
            )}
          </div>

          {canEdit ? (
            <div className="grid gap-2">
              <label className="grid gap-1.5 text-sm font-medium text-zinc-800 dark:text-zinc-200">
                Account runner
                <select
                  aria-label="Account runner"
                  className={selectClass}
                  disabled={disabled}
                  onChange={(event) => mutation.mutate({ daemonId: event.target.value })}
                  value={primaryId}
                >
                  <option value="">None</option>
                  {primaryId && !primaryIsOnline ? (
                    <option value={primaryId}>
                      {daemonLabel(primaryDaemon, pool[0]?.name || primaryId)} (current)
                    </option>
                  ) : null}
                  {onlineDaemons.map((daemon) => (
                    <option key={daemon.id ?? daemon.name} value={daemon.id ?? ""}>
                      {daemonLabel(daemon, daemon.id ?? "")}
                    </option>
                  ))}
                </select>
              </label>

              {primaryId && backups.length > 0 ? (
                <label className="grid gap-1.5 text-sm font-medium text-zinc-800 dark:text-zinc-200">
                  Add backup runner
                  <select
                    aria-label="Add backup runner"
                    className={selectClass}
                    disabled={disabled}
                    onChange={(event) => {
                      if (event.target.value) {
                        mutation.mutate({ daemonId: event.target.value, add: true });
                      }
                    }}
                    value=""
                  >
                    <option value="">Choose a runner</option>
                    {backups.map((daemon) => (
                      <option key={daemon.id} value={daemon.id}>
                        {daemonLabel(daemon, daemon.id ?? "")}
                      </option>
                    ))}
                  </select>
                </label>
              ) : null}

              {allDaemonsQuery.isPending ? (
                <p className="text-xs text-slate-500 dark:text-zinc-400">Loading runners…</p>
              ) : onlineDaemons.length === 0 ? (
                <p className="text-xs leading-5 text-slate-500 dark:text-zinc-400">
                  No online runners found. Start one with{" "}
                  <code className="font-mono">gs agent start --automation --name &lt;name&gt;</code>.
                </p>
              ) : null}

              {error ? (
                <p className="rounded-md border border-rose-200 dark:border-rose-900/60 bg-rose-50 dark:bg-rose-950/30 px-3 py-2 text-sm text-rose-900 dark:text-rose-200">
                  {error}
                </p>
              ) : saveMessage ? (
                <p className="rounded-md border border-emerald-200 dark:border-emerald-900/60 bg-emerald-50 dark:bg-emerald-950/30 px-3 py-2 text-sm text-emerald-900 dark:text-emerald-200">
                  {saveMessage}
                </p>
              ) : null}
            </div>
          ) : null}
        </div>
      </SlicePanel>
    </section>
  );
}

function PoolMemberSummary({
  daemon,
  id,
  index,
  name
}: {
  daemon?: AgentDaemon;
  id: string;
  index?: number;
  name: string;
}) {
  const online = daemon?.status === "online";
  const spec = formatRunnerSpec(daemon?.metadata, { compact: true });
  const labels = runnerLabels(daemon);
  const version = daemon?.version ? `v${daemon.version.replace(/^v/, "")}` : "";
  const specLine = [spec, version].filter(Boolean).join(" · ");

  return (
    <div className="min-w-0">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="break-words text-sm font-medium text-zinc-950 dark:text-zinc-50">
          {index ? `${index}. ${name}` : name}
        </span>
        {daemon ? (
          <span
            className={
              online
                ? "inline-flex shrink-0 items-center gap-1 rounded-full bg-emerald-50 px-1.5 py-0.5 text-[10px] font-medium text-emerald-800 dark:bg-emerald-950/40 dark:text-emerald-300"
                : "inline-flex shrink-0 items-center gap-1 rounded-full bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-600 dark:bg-zinc-800 dark:text-zinc-400"
            }
          >
            <span
              aria-hidden="true"
              className={online ? "h-1.5 w-1.5 rounded-full bg-emerald-500" : "h-1.5 w-1.5 rounded-full bg-slate-400"}
            />
            {online ? "online" : "offline"}
          </span>
        ) : null}
      </div>
      <code className="mt-0.5 block break-all font-mono text-xs text-slate-500 dark:text-zinc-400">
        {id}
      </code>
      {specLine ? (
        <p className="mt-0.5 text-xs text-slate-500 dark:text-zinc-400">{specLine}</p>
      ) : null}
      {labels.length > 0 ? (
        <div className="mt-1 flex flex-wrap gap-1">
          {labels.map((label) => (
            <span
              className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[10px] text-slate-700 dark:bg-zinc-800 dark:text-zinc-300"
              key={label}
            >
              {label}
            </span>
          ))}
        </div>
      ) : null}
    </div>
  );
}

function daemonLabel(daemon: AgentDaemon | undefined, fallback: string) {
  if (!daemon) {
    return fallback;
  }
  const name = daemonName(daemon, fallback);
  const spec = formatRunnerSpec(daemon.metadata, { compact: true });
  const version = daemon.version ? `v${daemon.version.replace(/^v/, "")}` : "";
  const detail = [
    spec,
    spec ? version : [daemon.runtime?.toLowerCase() === "ci" ? "" : daemon.runtime, daemon.version].filter(Boolean).join(" ")
  ]
    .filter(Boolean)
    .join(" · ");
  return detail ? `${name} - ${detail}` : name;
}
