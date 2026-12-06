import type { ReactNode } from "react";

import type { AgentDaemon } from "../../api/types";
import {
  daemonName,
  formatDaemonVersion,
  runnerGroups,
  runnerLabels,
  runnerSpecChips,
  shortDaemonId
} from "../../lib/daemons";
import { Button } from "../ui/Button";
import { CopyButton } from "../ui/CopyButton";

export function RunnerStatusPill({ online }: { online: boolean }) {
  return (
    <span
      className={
        online
          ? "inline-flex shrink-0 items-center gap-1.5 rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-800 dark:bg-emerald-950/40 dark:text-emerald-300"
          : "inline-flex shrink-0 items-center gap-1.5 rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-600 dark:bg-zinc-800 dark:text-zinc-400"
      }
    >
      <span
        aria-hidden="true"
        className={
          online
            ? "h-1.5 w-1.5 rounded-full bg-emerald-500"
            : "h-1.5 w-1.5 rounded-full bg-slate-400"
        }
      />
      {online ? "online" : "offline"}
    </span>
  );
}

export function RunnerIdChip({ id }: { id: string }) {
  if (!id) {
    return null;
  }
  return (
    <span className="inline-flex items-center gap-1 text-[11px] text-slate-400 dark:text-zinc-500">
      <code className="font-mono" title={id}>
        {shortDaemonId(id)}
      </code>
      <CopyButton
        ariaLabel={`Copy runner ID ${id}`}
        className="h-5 px-1.5 text-[10px] text-slate-500 hover:text-zinc-900 dark:text-zinc-400 dark:hover:text-zinc-100"
        copiedLabel="Copied"
        label="Copy ID"
        size="xs"
        value={id}
        variant="ghost"
      />
    </span>
  );
}

export function RunnerSpecBadges({
  daemon,
  compact = false
}: {
  daemon?: AgentDaemon;
  compact?: boolean;
}) {
  if (!daemon) {
    return null;
  }
  const chips = runnerSpecChips(daemon.metadata, { compact });
  const version = formatDaemonVersion(daemon.version);
  const groups = runnerGroups(daemon);
  const labels = runnerLabels(daemon);

  if (chips.length === 0 && !version && groups.length === 0 && labels.length === 0) {
    return null;
  }

  return (
    <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
      {chips.map((chip) => (
        <span
          className="inline-flex items-center rounded-md border border-slate-200/80 bg-slate-50 px-1.5 py-0.5 text-[11px] text-slate-700 dark:border-zinc-700/80 dark:bg-zinc-800/70 dark:text-zinc-300"
          key={chip.key}
          title={chip.title}
        >
          {chip.label}
        </span>
      ))}
      {version ? (
        <span className="inline-flex items-center rounded-md border border-slate-200/80 bg-white px-1.5 py-0.5 font-mono text-[11px] text-slate-600 dark:border-zinc-700/80 dark:bg-zinc-900 dark:text-zinc-400">
          {version}
        </span>
      ) : null}
      {groups.map((group) => (
        <span
          className="inline-flex items-center rounded bg-violet-50 px-1.5 py-0.5 font-mono text-[11px] text-violet-800 dark:bg-violet-950/40 dark:text-violet-300"
          key={group}
          title="Runner fleet group"
        >
          {group}
        </span>
      ))}
      {labels.map((label) => (
        <span
          className="inline-flex items-center rounded bg-sky-50 px-1.5 py-0.5 font-mono text-[11px] text-sky-800 dark:bg-sky-950/40 dark:text-sky-300"
          key={label}
          title="Purpose label"
        >
          {label}
        </span>
      ))}
    </div>
  );
}

export interface RunnerPoolMember {
  id: string;
  name: string;
  daemon?: AgentDaemon;
}

export function RunnerPoolManager({
  pool,
  availableOnline,
  canEdit,
  disabled,
  loadingDaemons,
  emptyState,
  onAdd,
  onRemove,
  onMakePrimary,
  error,
  saveMessage
}: {
  pool: RunnerPoolMember[];
  availableOnline: AgentDaemon[];
  canEdit: boolean;
  disabled: boolean;
  loadingDaemons: boolean;
  emptyState: ReactNode;
  onAdd: (daemonId: string) => void;
  onRemove: (daemonId: string) => void;
  onMakePrimary?: (daemonId: string) => void;
  error?: string;
  saveMessage?: string | null;
}) {
  return (
    <div className="mt-4 grid gap-4">
      {pool.length > 0 ? (
        <ol className="grid gap-2">
          {pool.map((member, index) => {
            const isPrimary = index === 0;
            const online = member.daemon?.status === "online";
            return (
              <li
                className="flex flex-wrap items-start justify-between gap-3 rounded-lg border border-slate-200 bg-slate-50/50 px-3.5 py-3 dark:border-zinc-800 dark:bg-zinc-950/50"
                key={member.id}
              >
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span
                      className={
                        isPrimary
                          ? "inline-flex shrink-0 items-center rounded-md bg-zinc-900 px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide text-white dark:bg-zinc-100 dark:text-zinc-950"
                          : "inline-flex shrink-0 items-center rounded-md border border-slate-200 bg-white px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide text-slate-600 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-400"
                      }
                    >
                      {isPrimary ? "Primary" : `Fallback #${index + 1}`}
                    </span>
                    <span className="break-words text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {member.name}
                    </span>
                    {member.daemon ? <RunnerStatusPill online={online} /> : null}
                  </div>
                  <div className="mt-1">
                    <RunnerIdChip id={member.id} />
                  </div>
                  <RunnerSpecBadges compact daemon={member.daemon} />
                </div>

                {canEdit ? (
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                    {!isPrimary && onMakePrimary ? (
                      <Button
                        aria-label={`Make primary (${member.name})`}
                        disabled={disabled}
                        onClick={() => onMakePrimary(member.id)}
                        size="xs"
                        type="button"
                        variant="secondary"
                      >
                        Make primary
                      </Button>
                    ) : null}
                    <Button
                      aria-label={`Remove ${member.name}`}
                      disabled={disabled}
                      onClick={() => onRemove(member.id)}
                      size="xs"
                      type="button"
                      variant="ghost"
                    >
                      Remove
                    </Button>
                  </div>
                ) : null}
              </li>
            );
          })}
        </ol>
      ) : (
        emptyState
      )}

      {canEdit ? (
        <div className="border-t border-slate-200/80 pt-3 dark:border-zinc-800">
          <div className="flex items-center justify-between gap-2">
            <p className="text-xs font-medium text-slate-600 dark:text-zinc-400">
              {pool.length > 0 ? "Add another online runner" : "Available online runners"}
            </p>
            {loadingDaemons ? (
              <span className="text-xs text-slate-500 dark:text-zinc-400">Loading runners…</span>
            ) : null}
          </div>

          {!loadingDaemons && availableOnline.length > 0 ? (
            <ul className="mt-2 grid gap-2">
              {availableOnline.map((daemon) => {
                const name = daemonName(daemon, daemon.id ?? "");
                return (
                  <li
                    className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed border-slate-300 bg-white px-3 py-2.5 dark:border-zinc-700 dark:bg-zinc-900/60"
                    key={daemon.id ?? name}
                  >
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                          {name}
                        </span>
                        <RunnerStatusPill online />
                        {daemon.account ? (
                          <span className="text-xs text-slate-500 dark:text-zinc-400">
                            @{daemon.account}
                          </span>
                        ) : null}
                      </div>
                      <RunnerSpecBadges compact daemon={daemon} />
                    </div>
                    <Button
                      aria-label={`Add to pool: ${name}`}
                      disabled={disabled || !daemon.id}
                      onClick={() => {
                        if (daemon.id) {
                          onAdd(daemon.id);
                        }
                      }}
                      size="xs"
                      type="button"
                      variant="secondary"
                    >
                      + Add to pool
                    </Button>
                  </li>
                );
              })}
            </ul>
          ) : !loadingDaemons && pool.length === 0 ? (
            <p className="mt-2 text-xs leading-5 text-slate-500 dark:text-zinc-400">
              No online runners available yet. On a machine with Docker, run{" "}
              <code className="font-mono text-zinc-800 dark:text-zinc-200">
                gs agent start --automation --name &lt;name&gt; --concurrency &lt;n&gt;
              </code>{" "}
              and it will appear here to add in one click.
            </p>
          ) : !loadingDaemons ? (
            <p className="mt-1.5 text-xs text-slate-500 dark:text-zinc-400">
              All online check runners are already in this pool.
            </p>
          ) : null}
        </div>
      ) : null}

      {error ? (
        <p
          className="rounded-md border border-rose-200 bg-rose-50 px-3 py-2 text-sm text-rose-900 dark:border-rose-900/60 dark:bg-rose-950/30 dark:text-rose-200"
          role="alert"
        >
          {error}
        </p>
      ) : saveMessage ? (
        <p
          className="rounded-md border border-emerald-200 bg-emerald-50 px-3 py-2 text-sm text-emerald-900 dark:border-emerald-900/60 dark:bg-emerald-950/30 dark:text-emerald-200"
          role="status"
        >
          {saveMessage}
        </p>
      ) : null}
    </div>
  );
}
