import type { CheckRun, AutomationRun } from "../../api/types";
import { sortCheckRuns } from "../../lib/checkStatus";

export interface AutomationGroup {
  checks: CheckRun[];
  automation: AutomationRun;
}

export interface GroupedAutomation {
  primaryAutomations: AutomationGroup[];
  skippedAutomations: AutomationRun[];
  standaloneChecks: CheckRun[];
}

const finalAutomationStatuses = new Set(["succeeded", "failed", "errored", "canceled", "timed_out"]);

function automationPriority(status?: string): number {
  const s = (status ?? "queued").toLowerCase();
  if (s === "failed" || s === "errored" || s === "timed_out") return 0;
  if (!finalAutomationStatuses.has(s)) return 1;
  if (s === "succeeded") return 2;
  return 3;
}

/**
 * Groups a patchset's automation runs and check runs into an Automations-first view:
 * - Checks whose automationRunId matches an automation run are nested under that automation.
 * - `action: "check"` automations that succeeded with 0 spawned checks (e.g. ancestor
 *   folder automations whose path filters matched nothing) are separated into
 *   `skippedAutomations` so they can be collapsed cleanly.
 * - Any check without a matching automation run stays in `standaloneChecks`.
 */
export function groupAutomationsAndChecks(
  automationRuns: AutomationRun[],
  checkRuns: CheckRun[],
  patchsetId: string
): GroupedAutomation {
  const relevantAutomations = automationRuns.filter(
    (run) => !run.patchsetId || run.patchsetId === patchsetId
  );
  const automationIds = new Set(
    relevantAutomations.map((run) => run.id ?? "").filter(Boolean)
  );

  const checksByAutomation = new Map<string, CheckRun[]>();
  const standaloneChecks: CheckRun[] = [];

  for (const check of checkRuns) {
    const parentId = check.automationRunId ?? "";
    if (parentId && automationIds.has(parentId)) {
      const bucket = checksByAutomation.get(parentId) ?? [];
      bucket.push(check);
      checksByAutomation.set(parentId, bucket);
    } else {
      standaloneChecks.push(check);
    }
  }

  const primaryAutomations: AutomationGroup[] = [];
  const skippedAutomations: AutomationRun[] = [];

  for (const automation of relevantAutomations) {
    const id = automation.id ?? "";
    const checks = sortCheckRuns(checksByAutomation.get(id) ?? []);
    const status = (automation.status ?? "").toLowerCase();
    const isNoopCheckAutomation =
      automation.action === "check" && status === "succeeded" && checks.length === 0;

    if (isNoopCheckAutomation) {
      skippedAutomations.push(automation);
    } else {
      primaryAutomations.push({ automation, checks });
    }
  }

  primaryAutomations.sort(
    (a, b) => automationPriority(a.automation.status) - automationPriority(b.automation.status)
  );

  return {
    primaryAutomations,
    skippedAutomations,
    standaloneChecks: sortCheckRuns(standaloneChecks)
  };
}
