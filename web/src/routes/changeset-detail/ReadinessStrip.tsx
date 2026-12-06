import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";

import { RpcError, isDefiniteClientError, isUnauthenticatedError } from "../../api/rpcError";
import type { CheckRun, AutomationRun, PatchsetCIApprovalStatus } from "../../api/types";
import { useApi } from "../../api/useApi";
import { cn } from "../../lib/cn";
import { checkRunsQuery, automationRunsQuery } from "../../queries/checks";
import { ApprovalsCard } from "./ApprovalsCard";
import type { ApprovalSummary } from "./approvalSummary";
import { groupAutomationsAndChecks } from "./automationGrouping";
import { isTerminalCheckStatus } from "../../lib/checkStatus";
import { isFinalAutomationStatus } from "../../components/automations/AutomationRunLog";
import { AutomationsChecksPanel } from "./AutomationsChecksPanel";

const POLL_MS = 3500;

interface ChecksSummary {
  label: string;
  tone: "passed" | "running" | "failed" | "muted";
  live: boolean;
}

export function summarizeChecksAndAutomations(
  checkRuns: readonly CheckRun[],
  primaryAutomations: readonly { automation: AutomationRun; checks: CheckRun[] }[],
  signedOut: boolean
): ChecksSummary | null {
  if (signedOut) {
    return { label: "Sign in for checks", tone: "muted", live: false };
  }

  const totalChecks = checkRuns.length;
  const totalAutomations = primaryAutomations.length;
  if (totalChecks === 0 && totalAutomations === 0) {
    return null;
  }

  const failedChecks = checkRuns.filter((run) => {
    const s = (run.status ?? "").toLowerCase();
    return s === "failed" || s === "errored" || s === "timed_out" || s === "canceled";
  }).length;
  const failedAutomations = primaryAutomations.filter(({ automation }) => {
    const s = (automation.status ?? "").toLowerCase();
    return s === "failed" || s === "errored" || s === "timed_out" || s === "canceled";
  }).length;
  const runningChecks = checkRuns.filter((run) => !isTerminalCheckStatus(run.status)).length;
  const runningAutomations = primaryAutomations.filter(
    ({ automation }) => !isFinalAutomationStatus(automation.status)
  ).length;
  const passedChecks = checkRuns.filter((run) => {
    const s = (run.status ?? "").toLowerCase();
    return s === "passed" || s === "succeeded";
  }).length;

  const live = runningChecks > 0 || runningAutomations > 0;

  if (failedChecks > 0) {
    return {
      label: `${failedChecks}/${totalChecks} check${totalChecks === 1 ? "" : "s"} failed`,
      tone: "failed",
      live
    };
  }
  if (failedAutomations > 0) {
    return {
      label: `${failedAutomations} automation${failedAutomations === 1 ? "" : "s"} failed`,
      tone: "failed",
      live
    };
  }
  if (live) {
    if (totalChecks > 0) {
      return {
        label: `Checks ${passedChecks}/${totalChecks}`,
        tone: "running",
        live: true
      };
    }
    return { label: "Automations running", tone: "running", live: true };
  }
  if (totalChecks > 0) {
    return {
      label: `${passedChecks}/${totalChecks} check${totalChecks === 1 ? "" : "s"} passed`,
      tone: "passed",
      live: false
    };
  }
  return {
    label: `${totalAutomations} automation${totalAutomations === 1 ? "" : "s"} succeeded`,
    tone: "passed",
    live: false
  };
}

export function ReadinessStrip({
  approvalSummary,
  canApproveCI = false,
  changesetId,
  ciApprovalStatus,
  patchsetId,
  pathPrefix,
  signedOut = false,
  terminal = false
}: {
  approvalSummary: ApprovalSummary;
  canApproveCI?: boolean;
  changesetId: string;
  ciApprovalStatus?: PatchsetCIApprovalStatus;
  patchsetId: string;
  pathPrefix?: string;
  signedOut?: boolean;
  terminal?: boolean;
}) {
  const api = useApi();

  const checkQueryOpts = useMemo(
    () => checkRunsQuery(api, changesetId, patchsetId),
    [api, changesetId, patchsetId]
  );
  const automationQueryOpts = useMemo(
    () => automationRunsQuery(api, changesetId),
    [api, changesetId]
  );

  const checksQuery = useQuery({
    ...checkQueryOpts,
    enabled: Boolean(changesetId && patchsetId) && !signedOut,
    retry: (failures, error) => !isUnauthenticatedError(error) && failures < 3,
    refetchInterval: (query) =>
      query.state.data?.some((run) => !isTerminalCheckStatus(run.status)) ? POLL_MS : false
  });

  const automationsQuery = useQuery({
    ...automationQueryOpts,
    enabled: Boolean(changesetId) && !signedOut,
    retry: (failures, error) =>
      !isDefiniteClientError(error) &&
      !isUnauthenticatedError(error) &&
      !(error instanceof RpcError && error.status === 503) &&
      failures < 3,
    refetchInterval: (query) =>
      query.state.data?.some((run) => !isFinalAutomationStatus(run.status)) ? POLL_MS : false
  });

  const checkRuns = checksQuery.data ?? [];
  const automationRuns = automationsQuery.isError ? [] : (automationsQuery.data ?? []);
  const grouped = useMemo(
    () => groupAutomationsAndChecks(automationRuns, checkRuns, patchsetId),
    [automationRuns, checkRuns, patchsetId]
  );

  const ciApprovalApplies = Boolean(
    ciApprovalStatus?.required &&
      (!ciApprovalStatus.patchsetId || ciApprovalStatus.patchsetId === patchsetId)
  );
  const ciApprovalPending = Boolean(!terminal && ciApprovalApplies && !ciApprovalStatus?.approved);

  const checksSignedOut =
    signedOut || (checksQuery.isError && isUnauthenticatedError(checksQuery.error));
  const rawChecksSummary = summarizeChecksAndAutomations(
    checkRuns,
    grouped.primaryAutomations,
    checksSignedOut
  );
  const checksSummary: ChecksSummary | null =
    rawChecksSummary ??
    (ciApprovalPending
      ? { label: "CI awaiting approval", tone: "running", live: false }
      : null);

  const showApprovals =
    !terminal &&
    (approvalSummary.hasRequirements || approvalSummary.currentApprovals.length > 0);
  const showChecks =
    Boolean(changesetId && patchsetId) &&
    (ciApprovalApplies ||
      checksSignedOut ||
      checksQuery.isError ||
      checkRuns.length > 0 ||
      grouped.primaryAutomations.length > 0 ||
      grouped.skippedAutomations.length > 0);

  if (!showApprovals && !showChecks) {
    return null;
  }

  return (
    <details
      className="readiness-details border-t border-slate-100 dark:border-zinc-800"
      open={ciApprovalPending || undefined}
    >
      <summary className="flex cursor-pointer select-none items-center justify-between gap-2 px-3 py-2 text-xs transition hover:bg-slate-50/80 dark:hover:bg-zinc-800/40 md:px-5">
        <div className="flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1">
          <svg
            aria-hidden="true"
            className="readiness-chevron h-3.5 w-3.5 shrink-0 text-slate-400 dark:text-zinc-500"
            fill="none"
            stroke="currentColor"
            strokeLinecap="round"
            strokeLinejoin="round"
            strokeWidth="2.2"
            viewBox="0 0 16 16"
          >
            <path d="m6 4 4 4-4 4" />
          </svg>

          {showApprovals ? (
            <span
              className={cn(
                "inline-flex items-center gap-1.5 font-medium",
                approvalSummary.badgeTone === "met" || approvalSummary.badgeTone === "approved"
                  ? "text-emerald-700 dark:text-emerald-300"
                  : approvalSummary.badgeTone === "needed"
                    ? "text-amber-800 dark:text-amber-200"
                    : "text-slate-600 dark:text-zinc-400"
              )}
            >
              <StatusGlyph
                tone={
                  approvalSummary.badgeTone === "met" || approvalSummary.badgeTone === "approved"
                    ? "passed"
                    : approvalSummary.badgeTone === "needed"
                      ? "needed"
                      : "muted"
                }
              />
              <span>{approvalSummary.badgeLabel}</span>
            </span>
          ) : null}

          {showApprovals && checksSummary ? (
            <span aria-hidden="true" className="text-slate-400 dark:text-zinc-600">
              ·
            </span>
          ) : null}

          {checksSummary ? (
            <span
              className={cn(
                "inline-flex items-center gap-1.5 font-medium",
                checksSummary.tone === "passed" && "text-emerald-700 dark:text-emerald-300",
                checksSummary.tone === "running" && "text-amber-800 dark:text-amber-200",
                checksSummary.tone === "failed" && "text-rose-700 dark:text-rose-300",
                checksSummary.tone === "muted" && "text-slate-500 dark:text-zinc-400"
              )}
            >
              <StatusGlyph
                live={checksSummary.live}
                tone={checksSummary.tone === "running" ? "needed" : checksSummary.tone}
              />
              <span>{checksSummary.label}</span>
            </span>
          ) : null}
        </div>
      </summary>

      <div className="border-t border-slate-100 bg-slate-50/40 dark:border-zinc-800 dark:bg-zinc-950/30">
        {showApprovals ? (
          <ApprovalsCard
            embedded
            pathPrefix={pathPrefix}
            summary={approvalSummary}
            terminal={terminal}
          />
        ) : null}
        {showChecks ? (
          <div className={cn(showApprovals && "border-t border-slate-100 dark:border-zinc-800")}>
            <AutomationsChecksPanel
              canApproveCI={canApproveCI}
              changesetId={changesetId}
              ciApprovalStatus={ciApprovalStatus}
              embedded
              patchsetId={patchsetId}
              signedOut={signedOut}
              terminal={terminal}
            />
          </div>
        ) : null}
      </div>
    </details>
  );
}

function StatusGlyph({
  live = false,
  tone
}: {
  live?: boolean;
  tone: "passed" | "needed" | "failed" | "muted";
}) {
  if (tone === "passed") {
    return (
      <svg
        aria-hidden="true"
        className="h-3.5 w-3.5 shrink-0"
        fill="none"
        stroke="currentColor"
        strokeLinecap="round"
        strokeLinejoin="round"
        strokeWidth="2.5"
        viewBox="0 0 24 24"
      >
        <polyline points="20 6 9 17 4 12" />
      </svg>
    );
  }
  if (tone === "failed") {
    return (
      <span
        aria-hidden="true"
        className="inline-block h-2 w-2 shrink-0 rounded-full bg-rose-500"
      />
    );
  }
  if (tone === "needed") {
    return (
      <span
        aria-hidden="true"
        className={cn(
          "inline-block h-2 w-2 shrink-0 rounded-full bg-amber-500",
          live && "animate-pulse"
        )}
      />
    );
  }
  return (
    <span
      aria-hidden="true"
      className="inline-block h-1.5 w-1.5 shrink-0 rounded-full bg-slate-400 dark:bg-zinc-500"
    />
  );
}
