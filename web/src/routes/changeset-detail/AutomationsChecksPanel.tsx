import { useEffect, useMemo, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { RpcError, isDefiniteClientError, isUnauthenticatedError } from "../../api/rpcError";
import { useApi } from "../../api/useApi";
import { cn } from "../../lib/cn";
import {
  automationRunsKey,
  automationRunsQuery,
  checkRunsKeyPrefix,
  checkRunsQuery
} from "../../queries/checks";
import { groupAutomationsAndChecks } from "./automationGrouping";
import { CheckRunItem } from "./CheckRunItem";
import { isTerminalCheckStatus } from "../../lib/checkStatus";
import { errorMessage } from "./status";
import { isFinalAutomationStatus } from "../../components/automations/AutomationRunLog";
import { AutomationGroupRow } from "./AutomationGroupRow";

const POLL_MS = 3500;

interface AutomationsChecksPanelProps {
  changesetId: string;
  embedded?: boolean;
  patchsetId: string;
  signedOut?: boolean;
}

function SignInNotice({ embedded = false }: { embedded?: boolean }) {
  if (embedded) {
    return (
      <div className="flex items-center justify-between gap-3 px-3 py-2.5 text-xs text-slate-500 dark:text-zinc-400 md:px-5">
        <span className="font-semibold uppercase tracking-normal">Automations &amp; Checks</span>
        <span>Sign in to see checks</span>
      </div>
    );
  }
  return (
    <section className="mt-3 rounded-lg border border-dashed border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 px-3 py-3 md:px-5">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-xs font-semibold uppercase tracking-normal text-slate-500 dark:text-zinc-400">
          Automations &amp; Checks
        </h2>
        <span className="text-xs text-slate-500 dark:text-zinc-400">Sign in to see checks</span>
      </div>
    </section>
  );
}

export function AutomationsChecksPanel({
  changesetId,
  embedded = false,
  patchsetId,
  signedOut = false
}: AutomationsChecksPanelProps) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [openCheckId, setOpenCheckId] = useState("");
  const [openAutomationLogId, setOpenAutomationLogId] = useState("");
  const [showSkipped, setShowSkipped] = useState(false);

  const checkQueryOpts = useMemo(
    () => checkRunsQuery(api, changesetId, patchsetId),
    [api, changesetId, patchsetId]
  );
  const automationsKey = useMemo(() => automationRunsKey(changesetId), [changesetId]);

  const checksQuery = useQuery({
    ...checkQueryOpts,
    enabled: Boolean(changesetId && patchsetId) && !signedOut,
    retry: (failures, error) => !isUnauthenticatedError(error) && failures < 3,
    refetchInterval: (query) =>
      query.state.data?.some((run) => !isTerminalCheckStatus(run.status)) ? POLL_MS : false
  });

  const automationsQuery = useQuery({
    ...automationRunsQuery(api, changesetId),
    enabled: Boolean(changesetId) && !signedOut,
    retry: (failures, error) =>
      !isDefiniteClientError(error) &&
      !isUnauthenticatedError(error) &&
      !(error instanceof RpcError && error.status === 503) &&
      failures < 3,
    refetchInterval: (query) =>
      query.state.data?.some((run) => !isFinalAutomationStatus(run.status)) ? POLL_MS : false
  });

  const refreshAll = () =>
    Promise.all([
      queryClient.invalidateQueries({ queryKey: checkQueryOpts.queryKey }),
      queryClient.invalidateQueries({ queryKey: checkRunsKeyPrefix(changesetId) }),
      queryClient.invalidateQueries({ queryKey: automationsKey })
    ]);

  const rerunCheckMutation = useMutation({
    mutationFn: (runId: string) => {
      const run = (checksQuery.data ?? []).find((r) => r.id === runId);
      return run?.automationRunId && (run.provenance === "automation" || run.provenance === "trigger")
        ? api.rerunAutomationRun({ runId: run.automationRunId })
        : api.rerunCheck({ runId });
    },
    onSuccess: refreshAll
  });

  const rerunAutomationMutation = useMutation({
    mutationFn: (runId: string) => api.rerunAutomationRun({ runId }),
    onSuccess: refreshAll
  });

  const cancelAutomationMutation = useMutation({
    mutationFn: (runId: string) => api.cancelAutomationRun({ runId }),
    onSuccess: refreshAll
  });

  const checkRuns = checksQuery.data ?? [];
  const automationRuns = automationsQuery.isError ? [] : (automationsQuery.data ?? []);

  const grouped = useMemo(
    () => groupAutomationsAndChecks(automationRuns, checkRuns, patchsetId),
    [automationRuns, checkRuns, patchsetId]
  );

  const { reset: resetRerunCheck } = rerunCheckMutation;
  const { reset: resetRerunAutomation } = rerunAutomationMutation;
  const { reset: resetCancelAutomation } = cancelAutomationMutation;

  useEffect(() => {
    setOpenCheckId("");
    setOpenAutomationLogId("");
    setShowSkipped(false);
    resetRerunCheck();
    resetRerunAutomation();
    resetCancelAutomation();
  }, [changesetId, patchsetId, resetRerunCheck, resetRerunAutomation, resetCancelAutomation]);

  useEffect(() => {
    if (openCheckId && !checkRuns.some((run) => run.id === openCheckId)) {
      setOpenCheckId("");
    }
  }, [checkRuns, openCheckId]);

  if (!changesetId || !patchsetId) {
    return null;
  }

  if (signedOut) {
    return <SignInNotice embedded={embedded} />;
  }

  if (checksQuery.isError && isUnauthenticatedError(checksQuery.error)) {
    return <SignInNotice embedded={embedded} />;
  }

  const totalAutomations = grouped.primaryAutomations.length + grouped.skippedAutomations.length;
  const totalChecks = checkRuns.length;

  if (
    checksQuery.isPending &&
    (automationsQuery.isPending || automationsQuery.isError) &&
    totalAutomations === 0 &&
    totalChecks === 0
  ) {
    return null;
  }

  if (checksQuery.isError && totalAutomations === 0) {
    if (embedded) {
      return (
        <div className="bg-rose-50/70 dark:bg-rose-950/25 px-3 py-2.5 text-xs text-rose-900 dark:text-rose-200 md:px-5">
          {errorMessage(checksQuery.error)}
        </div>
      );
    }
    return (
      <section className="mt-3 rounded-lg border border-rose-200 dark:border-rose-900/60 bg-rose-50 dark:bg-rose-950/30 px-3 py-3 text-sm text-rose-900 dark:text-rose-200 md:px-5">
        <h2 className="font-semibold">Checks</h2>
        <p className="mt-1">{errorMessage(checksQuery.error)}</p>
      </section>
    );
  }

  if (totalAutomations === 0 && totalChecks === 0) {
    if (embedded) {
      return null;
    }
    return (
      <section className="mt-3 rounded-lg border border-dashed border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 px-3 py-3 md:px-5">
        <div className="flex items-center justify-between gap-3">
          <h2 className="text-xs font-semibold uppercase tracking-normal text-slate-500 dark:text-zinc-400">
            Checks
          </h2>
          <span className="text-xs text-slate-500 dark:text-zinc-400">No checks</span>
        </div>
      </section>
    );
  }

  const hasLive =
    checkRuns.some((run) => !isTerminalCheckStatus(run.status)) ||
    grouped.primaryAutomations.some(({ automation }) => !isFinalAutomationStatus(automation.status));

  const actionError =
    rerunCheckMutation.error ?? rerunAutomationMutation.error ?? cancelAutomationMutation.error;
  const hasAutomations = totalAutomations > 0;
  const heading = hasAutomations ? "Automations" : "Checks";

  const summaryParts: string[] = [];
  if (grouped.primaryAutomations.length > 0) {
    summaryParts.push(
      `${grouped.primaryAutomations.length} automation${grouped.primaryAutomations.length === 1 ? "" : "s"}`
    );
  }
  if (totalChecks > 0) {
    summaryParts.push(`${totalChecks} check${totalChecks === 1 ? "" : "s"}`);
  }

  const toggleCheck = (runId: string) =>
    setOpenCheckId((current) => (current === runId ? "" : runId));
  const toggleAutomationLog = (runId: string) =>
    setOpenAutomationLogId((current) => (current === runId ? "" : runId));

  const panelBody = (
    <>
      {!embedded ? (
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 dark:border-zinc-800 px-3 py-2.5 md:px-5">
          <div className="min-w-0">
            <h2 className="text-xs font-semibold uppercase tracking-normal text-slate-500 dark:text-zinc-400">
              {heading}
            </h2>
            <p className="mt-0.5 truncate text-xs text-slate-500 dark:text-zinc-400">
              Patchset {patchsetId}
            </p>
          </div>
          <div className="flex items-center gap-2">
            {summaryParts.length > 0 ? (
              <span className="text-xs text-slate-500 dark:text-zinc-400">
                {summaryParts.join(" · ")}
              </span>
            ) : null}
            {hasLive ? (
              <span className="inline-flex items-center gap-1.5 rounded-md border border-amber-200 dark:border-amber-900/60 bg-amber-50 dark:bg-amber-950/30 px-2 py-1 text-xs font-semibold text-amber-900 dark:text-amber-200">
                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-amber-500" />
                Live
              </span>
            ) : null}
          </div>
        </div>
      ) : null}

      {actionError ? (
        <p
          className="border-b border-slate-100 dark:border-zinc-800 px-3 py-2 text-sm text-rose-700 dark:text-rose-300 md:px-5"
          role="alert"
        >
          {errorMessage(actionError)}
        </p>
      ) : null}

      {grouped.primaryAutomations.length > 0 ? (
        <ul className="divide-y divide-slate-100 dark:divide-zinc-800">
          {grouped.primaryAutomations.map(({ automation, checks }) => (
            <AutomationGroupRow
              api={api}
              automation={automation}
              cancelPending={cancelAutomationMutation.isPending}
              checks={checks}
              key={automation.id ?? automation.automationId}
              onCancelAutomation={(id) => cancelAutomationMutation.mutate(id)}
              onRerunAutomation={(id) => rerunAutomationMutation.mutate(id)}
              onRerunCheck={(id) => rerunCheckMutation.mutate(id)}
              onToggleAutomationLog={toggleAutomationLog}
              onToggleCheck={toggleCheck}
              openAutomationLogId={openAutomationLogId}
              openCheckId={openCheckId}
              rerunAutomationPending={rerunAutomationMutation.isPending}
              rerunCheckPendingId={
                rerunCheckMutation.isPending ? rerunCheckMutation.variables ?? "" : ""
              }
            />
          ))}
        </ul>
      ) : null}

      {grouped.standaloneChecks.length > 0 ? (
        <div className={cn(grouped.primaryAutomations.length > 0 && "border-t border-slate-100 dark:border-zinc-800")}>
          {hasAutomations ? (
            <div className="border-b border-slate-100 dark:border-zinc-800 bg-slate-50/60 dark:bg-zinc-950/50 px-3 py-1.5 md:px-5">
              <h3 className="text-[11px] font-semibold uppercase tracking-normal text-slate-500 dark:text-zinc-400">
                Other checks
              </h3>
            </div>
          ) : null}
          <div className="divide-y divide-slate-100 dark:divide-zinc-800">
            {grouped.standaloneChecks.map((run) => {
              const runId = run.id ?? "";
              return (
                <CheckRunItem
                  api={api}
                  key={runId || run.checkName || run.status}
                  onRerun={(id) => rerunCheckMutation.mutate(id)}
                  onToggle={toggleCheck}
                  rerunning={rerunCheckMutation.isPending && rerunCheckMutation.variables === runId}
                  run={run}
                  selected={openCheckId === runId}
                />
              );
            })}
          </div>
        </div>
      ) : null}

      {grouped.skippedAutomations.length > 0 ? (
        <div className="border-t border-slate-100 dark:border-zinc-800 bg-slate-50/60 dark:bg-zinc-950/40">
          <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 md:px-5">
            <span className="text-xs text-slate-500 dark:text-zinc-400">
              {grouped.skippedAutomations.length} skipped automation
              {grouped.skippedAutomations.length === 1 ? "" : "s"} (
              <span className="font-mono">
                {grouped.skippedAutomations.map((a) => a.automationId).filter(Boolean).join(", ")}
              </span>
              ) — no matching checks
            </span>
            <button
              aria-expanded={showSkipped}
              className="text-xs font-medium text-slate-600 underline-offset-2 hover:text-zinc-950 hover:underline dark:text-zinc-400 dark:hover:text-zinc-100"
              onClick={() => setShowSkipped((prev) => !prev)}
              type="button"
            >
              {showSkipped ? "Hide" : "Show"}
            </button>
          </div>
          {showSkipped ? (
            <ul className="divide-y divide-slate-100 border-t border-slate-100 dark:divide-zinc-800 dark:border-zinc-800">
              {grouped.skippedAutomations.map((automation) => (
                <AutomationGroupRow
                  api={api}
                  automation={automation}
                  cancelPending={cancelAutomationMutation.isPending}
                  checks={[]}
                  key={automation.id ?? automation.automationId}
                  onCancelAutomation={(id) => cancelAutomationMutation.mutate(id)}
                  onRerunAutomation={(id) => rerunAutomationMutation.mutate(id)}
                  onRerunCheck={(id) => rerunCheckMutation.mutate(id)}
                  onToggleAutomationLog={toggleAutomationLog}
                  onToggleCheck={toggleCheck}
                  openAutomationLogId={openAutomationLogId}
                  openCheckId={openCheckId}
                  rerunAutomationPending={rerunAutomationMutation.isPending}
                  rerunCheckPendingId=""
                />
              ))}
            </ul>
          ) : null}
        </div>
      ) : null}
    </>
  );

  if (embedded) {
    return <div>{panelBody}</div>;
  }

  return (
    <section className="mt-3 rounded-lg border border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 shadow-sm shadow-slate-200/50 dark:shadow-black/50">
      {panelBody}
    </section>
  );
}
