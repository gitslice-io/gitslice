import type { Changeset, Patchset } from "../api/types";
import { shortHash, shortPatchsetId } from "./objectId";

export { shortPatchsetId };

export const FULL_DIFF_PATH_LIMIT = 20;

export function changedPathsForDiff(from?: Patchset, to?: Patchset) {
  const paths = new Set<string>();
  [from, to].forEach((patchset) => {
    patchset?.fileEdits?.forEach((edit) => {
      if (edit.path) {
        paths.add(edit.path);
      }
      if (edit.oldPath) {
        paths.add(edit.oldPath);
      }
    });
  });
  return Array.from(paths).sort();
}

export type TimelineHandle = "from" | "to";

export interface TimelineStep {
  id: string;
  label: string;
  patchset?: Patchset;
}

export function sortedPatchsets(changeset?: Changeset) {
  return [...(changeset?.patchsets || [])].sort((left, right) => {
    const leftNumber = numericPatchsetNumber(left);
    const rightNumber = numericPatchsetNumber(right);
    if (leftNumber !== rightNumber) {
      return leftNumber - rightNumber;
    }

    return patchsetKey(left).localeCompare(patchsetKey(right));
  });
}

export function numericPatchsetNumber(patchset: Patchset) {
  const number = Number(patchset.number);
  return Number.isFinite(number) ? number : Number.MAX_SAFE_INTEGER;
}

export function patchsetKey(patchset: Patchset) {
  return (
    patchset.id ||
    `${patchset.number || "unknown"}-${patchset.createdAt || ""}-${
      patchset.baseCommitId || patchset.basePatchsetId || ""
    }`
  );
}

export function findPatchset(patchsets: Patchset[], patchsetId: string) {
  return patchsets.find((patchset) => patchset.id === patchsetId);
}

export function patchsetOptionLabel(patchset?: Patchset) {
  if (!patchset) {
    return "";
  }
  if (patchset.number !== undefined && patchset.number !== "") {
    return `Patchset ${patchset.number}`;
  }

  const shortId = shortPatchsetId(patchset.id || "");
  return shortId ? `Patchset ${shortId}` : "Patchset";
}

export function patchsetDotLabel(patchset: Patchset) {
  if (patchset.number !== undefined && patchset.number !== "") {
    return `P${patchset.number}`;
  }

  const shortId = shortPatchsetId(patchset.id || "");
  return shortId ? `P${shortId}` : "P";
}

export function shortCommit(commitId: string) {
  return shortHash(commitId);
}

export function timelineIndexForValue(
  steps: TimelineStep[],
  value: string,
  fallback: number
) {
  if (!value) {
    return 0;
  }

  const index = steps.findIndex((step) => step.id === value);
  return index >= 0 ? index : fallback;
}

export function timelinePosition(index: number, maxIndex: number) {
  if (maxIndex <= 0) {
    return "0%";
  }
  return `${(index / maxIndex) * 100}%`;
}

export function handleTransform(index: number, maxIndex: number) {
  if (index <= 0) {
    return "translateX(0)";
  }
  if (maxIndex > 0 && index >= maxIndex) {
    return "translateX(-100%)";
  }
  return "translateX(-50%)";
}

export function clamp(value: number, min: number, max: number) {
  return Math.min(max, Math.max(min, value));
}
