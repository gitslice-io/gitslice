import type { ChangesetStack, ChangesetStackEntry } from "../../api/types";
import { shortChangesetId } from "../../lib/objectId";
import { summarizeApprovals, type ApprovalSummary } from "./approvalSummary";

export interface StackViewRow {
  id: string;
  shortId: string;
  title: string;
  status: string;
  depth: number;
  displayNumber: number;
  parentChangesetId: string;
  isCurrent: boolean;
  needsRestack: boolean;
  approvalSummary: ApprovalSummary | null;
  hasChildren: boolean;
}

export interface StackViewModel {
  stackId: string;
  title: string;
  rows: StackViewRow[];
  currentIndex: number; // 1-based; 0 if current changeset is not in entries
  parentRow: StackViewRow | null;
  childRows: StackViewRow[];
  isBranching: boolean;
  needsRestackCount: number;
  submittedCount: number;
  approvedDraftCount: number;
  draftCount: number;
}

function parseOrder(value: string | number | undefined, fallback: number): number {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "string" && value.trim() !== "") {
    const parsed = Number.parseInt(value, 10);
    if (Number.isFinite(parsed)) return parsed;
  }
  return fallback;
}

function entryId(entry: ChangesetStackEntry): string {
  return (entry.changesetId || entry.changeset?.id || "").trim();
}

function entryParentId(entry: ChangesetStackEntry): string {
  return (entry.parentChangesetId || entry.changeset?.parentChangesetId || "").trim();
}

function isNeedsRestack(entry: ChangesetStackEntry): boolean {
  const state = (entry.state || "").trim().toLowerCase();
  const reason = (entry.changeset?.submitBlockedReason || "").trim();
  return state === "needs_restack" || reason === "NeedsRestack";
}

export function buildStackViewModel(
  stack: ChangesetStack | undefined,
  currentChangesetId: string,
  viewerIdentity?: { account?: string; subjectId?: string }
): StackViewModel | null {
  const rawEntries = (stack?.entries ?? []).filter((entry) => entryId(entry) !== "");
  if (rawEntries.length <= 1) {
    return null;
  }

  const ordered = [...rawEntries].sort((a, b) => {
    const orderDiff = parseOrder(a.displayOrder, Number.MAX_SAFE_INTEGER) - parseOrder(b.displayOrder, Number.MAX_SAFE_INTEGER);
    if (orderDiff !== 0) return orderDiff;
    const depthDiff = parseOrder(a.depth, 0) - parseOrder(b.depth, 0);
    if (depthDiff !== 0) return depthDiff;
    const siblingDiff = parseOrder(a.siblingOrder, 0) - parseOrder(b.siblingOrder, 0);
    if (siblingDiff !== 0) return siblingDiff;
    return entryId(a).localeCompare(entryId(b));
  });

  const entryIds = new Set(ordered.map(entryId));
  const childrenByParent = new Map<string, string[]>();
  let rootCount = 0;

  for (const entry of ordered) {
    const id = entryId(entry);
    const parentId = entryParentId(entry);
    if (parentId && entryIds.has(parentId)) {
      const siblings = childrenByParent.get(parentId) ?? [];
      siblings.push(id);
      childrenByParent.set(parentId, siblings);
    } else {
      rootCount += 1;
    }
  }

  let isBranching = rootCount > 1;
  if (!isBranching) {
    for (const children of childrenByParent.values()) {
      if (children.length > 1) {
        isBranching = true;
        break;
      }
    }
  }

  const parentById = new Map<string, string>();
  for (const entry of ordered) {
    const id = entryId(entry);
    const parentId = entryParentId(entry);
    if (parentId && entryIds.has(parentId)) {
      parentById.set(id, parentId);
    }
  }

  const computeDepth = (id: string, fallbackDepth: number): number => {
    let depth = 0;
    let cursor = parentById.get(id);
    const seen = new Set<string>([id]);
    while (cursor && !seen.has(cursor)) {
      seen.add(cursor);
      depth += 1;
      cursor = parentById.get(cursor);
    }
    return depth > 0 ? depth : Math.max(0, fallbackDepth);
  };

  let currentIndex = 0;
  let needsRestackCount = 0;
  let submittedCount = 0;
  let approvedDraftCount = 0;
  let draftCount = 0;

  const rows: StackViewRow[] = ordered.map((entry, idx) => {
    const id = entryId(entry);
    const parentId = entryParentId(entry);
    const cs = entry.changeset;
    const status = (cs?.status || entry.state || "draft").trim().toLowerCase();
    const needsRestack = status !== "submitted" && status !== "abandoned" && isNeedsRestack(entry);
    const isCurrent = id === currentChangesetId;
    if (isCurrent) {
      currentIndex = idx + 1;
    }
    if (needsRestack) {
      needsRestackCount += 1;
    }
    if (status === "submitted") {
      submittedCount += 1;
    } else if (status === "draft") {
      draftCount += 1;
    }
    const approvalSummary = cs ? summarizeApprovals(cs, viewerIdentity) : null;
    if (
      status === "draft" &&
      approvalSummary &&
      (approvalSummary.badgeTone === "met" || approvalSummary.badgeTone === "approved")
    ) {
      approvedDraftCount += 1;
    }

    return {
      id,
      shortId: shortChangesetId(id) || id,
      title: (cs?.title || "").trim() || "Untitled changeset",
      status,
      depth: computeDepth(id, parseOrder(entry.depth, 0)),
      displayNumber: idx + 1,
      parentChangesetId: parentId,
      isCurrent,
      needsRestack,
      approvalSummary,
      hasChildren: (childrenByParent.get(id)?.length ?? 0) > 0
    };
  });

  const rowById = new Map(rows.map((row) => [row.id, row]));
  const currentRow = rowById.get(currentChangesetId);
  const parentRow = currentRow?.parentChangesetId ? (rowById.get(currentRow.parentChangesetId) ?? null) : null;
  const childRows = (childrenByParent.get(currentChangesetId) ?? [])
    .map((childId) => rowById.get(childId))
    .filter((row): row is StackViewRow => Boolean(row));

  return {
    stackId: stack?.id ?? "",
    title: (stack?.title || "").trim(),
    rows,
    currentIndex,
    parentRow,
    childRows,
    isBranching,
    needsRestackCount,
    submittedCount,
    approvedDraftCount,
    draftCount
  };
}
