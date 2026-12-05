import { useEffect, useId, useMemo, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";

import type { ChangesetStack } from "../../api/types";
import { cn } from "../../lib/cn";
import { humanizeStatus, statusClass } from "../../lib/changesetStatus";
import { buildStackViewModel, type StackViewRow } from "./stackTree";

const DEFAULT_DESKTOP_EXPAND_LIMIT = 5;

// Static Tailwind indentation maps for branching stacks so classes are never purged
// and deep trees stay readable on 375px phones (capped at 3 levels on mobile, 5 on lg+).
const BRANCH_INDENT_CLASSES: readonly string[] = [
  "",
  "pl-3 lg:pl-4",
  "pl-6 lg:pl-8",
  "pl-9 lg:pl-12",
  "pl-9 lg:pl-16",
  "pl-9 lg:pl-20"
];

function branchIndentClass(depth: number, isBranching: boolean): string {
  if (!isBranching || depth <= 0) return "";
  return BRANCH_INDENT_CLASSES[Math.min(depth, BRANCH_INDENT_CLASSES.length - 1)] ?? "";
}

export function StackStrip({
  currentChangesetId,
  stack,
  viewerIdentity
}: {
  currentChangesetId: string;
  stack: ChangesetStack | undefined;
  viewerIdentity?: { account?: string; subjectId?: string };
}) {
  const model = useMemo(
    () => buildStackViewModel(stack, currentChangesetId, viewerIdentity),
    [stack, currentChangesetId, viewerIdentity]
  );
  const listId = useId();
  const [manualOpen, setManualOpen] = useState<boolean | null>(null);
  const activeRowRef = useRef<HTMLLIElement | null>(null);

  // Reset manual toggle when switching to a different stack.
  useEffect(() => {
    setManualOpen(null);
  }, [model?.stackId]);

  const rowCount = model?.rows.length ?? 0;
  useEffect(() => {
    if (manualOpen === true && rowCount > 6) {
      const el = activeRowRef.current;
      if (el && typeof el.scrollIntoView === "function") {
        el.scrollIntoView({ block: "nearest" });
      }
    }
  }, [manualOpen, rowCount, currentChangesetId]);

  if (!model) {
    return null;
  }

  const defaultDesktopOpen = model.rows.length <= DEFAULT_DESKTOP_EXPAND_LIMIT;
  const listVisibilityClass =
    manualOpen === null
      ? defaultDesktopOpen
        ? "hidden lg:block"
        : "hidden"
      : manualOpen
        ? "block"
        : "hidden";
  const chevronRotateClass =
    manualOpen === null
      ? defaultDesktopOpen
        ? "lg:rotate-90"
        : ""
      : manualOpen
        ? "rotate-90"
        : "";

  const handleToggle = () => {
    setManualOpen((prev) => {
      if (prev !== null) return !prev;
      const isDesktop =
        typeof window !== "undefined" &&
        typeof window.matchMedia === "function" &&
        window.matchMedia("(min-width: 1024px)").matches;
      const currentlyOpen = defaultDesktopOpen && isDesktop;
      return !currentlyOpen;
    });
  };

  const singleChild = model.childRows.length === 1 ? model.childRows[0] : null;
  const hasMultipleChildren = model.childRows.length > 1;
  const positionLabel =
    model.currentIndex > 0
      ? `${model.currentIndex} of ${model.rows.length}`
      : `${model.rows.length} layers`;

  return (
    <div
      className="border-t border-slate-100 dark:border-zinc-800"
      data-testid="stack-strip"
    >
      <div className="flex items-center justify-between gap-2 px-3 py-1.5 md:px-5 md:py-2">
        <button
          aria-controls={listId}
          aria-expanded={manualOpen === null ? undefined : manualOpen}
          className="flex min-h-[32px] min-w-0 flex-1 items-center gap-2 rounded text-left text-xs transition hover:text-zinc-950 dark:hover:text-zinc-50"
          onClick={handleToggle}
          type="button"
        >
          <svg
            aria-hidden="true"
            className={cn(
              "h-3.5 w-3.5 shrink-0 text-slate-400 transition-transform dark:text-zinc-500",
              chevronRotateClass
            )}
            fill="none"
            stroke="currentColor"
            strokeLinecap="round"
            strokeLinejoin="round"
            strokeWidth="2.2"
            viewBox="0 0 16 16"
          >
            <path d="m6 4 4 4-4 4" />
          </svg>

          <svg
            aria-hidden="true"
            className="h-3.5 w-3.5 shrink-0 text-slate-500 dark:text-zinc-400"
            fill="none"
            stroke="currentColor"
            strokeLinecap="round"
            strokeLinejoin="round"
            strokeWidth="1.8"
            viewBox="0 0 24 24"
          >
            <path d="m12 3 9 4.5-9 4.5-9-4.5Z" />
            <path d="m3 12 9 4.5 9-4.5" />
            <path d="m3 16.5 9 4.5 9-4.5" />
          </svg>

          <span className="shrink-0 font-medium text-zinc-900 dark:text-zinc-100">
            Stack
          </span>

          <span className="shrink-0 rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[11px] font-medium text-slate-700 dark:bg-zinc-800 dark:text-zinc-300">
            {positionLabel}
          </span>

          {model.needsRestackCount > 0 ? (
            <span className="inline-flex min-w-0 items-center gap-1 truncate font-medium text-amber-800 dark:text-amber-200">
              <span
                aria-hidden="true"
                className="inline-block h-1.5 w-1.5 shrink-0 rounded-full bg-amber-500"
              />
              <span className="truncate">
                {model.needsRestackCount} needs restack
              </span>
            </span>
          ) : model.submittedCount > 0 && model.submittedCount < model.rows.length ? (
            <span className="hidden truncate font-medium text-emerald-700 dark:text-emerald-300 sm:inline">
              · {model.submittedCount}/{model.rows.length} submitted
            </span>
          ) : model.approvedDraftCount > 0 ? (
            <span className="hidden truncate font-medium text-emerald-700 dark:text-emerald-300 sm:inline">
              · {model.approvedDraftCount}/{model.draftCount} approved
            </span>
          ) : model.isBranching ? (
            <span className="hidden truncate text-slate-500 dark:text-zinc-400 sm:inline">
              · Branching
            </span>
          ) : null}
        </button>

        <nav
          aria-label="Stack layer navigation"
          className="flex shrink-0 items-center gap-1"
        >
          {model.parentRow ? (
            <Link
              aria-label={`Base changeset: ${model.parentRow.title}`}
              className="inline-flex h-8 min-w-[36px] items-center justify-center gap-1 rounded border border-slate-200 bg-white px-2 text-xs font-medium text-slate-700 transition hover:border-slate-300 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-200 dark:hover:border-zinc-600 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
              params={{ id: model.parentRow.shortId }}
              title={`Base: ${model.parentRow.title}`}
              to="/cs/$id"
            >
              <ArrowUpIcon />
              <span className="hidden sm:inline">Base</span>
            </Link>
          ) : (
            <span
              aria-disabled="true"
              className="inline-flex h-8 min-w-[36px] cursor-not-allowed items-center justify-center gap-1 rounded border border-slate-200/70 px-2 text-xs font-medium text-slate-300 dark:border-zinc-800 dark:text-zinc-600"
              title="At base of stack"
            >
              <ArrowUpIcon />
              <span className="hidden sm:inline">Base</span>
            </span>
          )}

          {singleChild ? (
            <Link
              aria-label={`Next changeset: ${singleChild.title}`}
              className="inline-flex h-8 min-w-[36px] items-center justify-center gap-1 rounded border border-slate-200 bg-white px-2 text-xs font-medium text-slate-700 transition hover:border-slate-300 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-200 dark:hover:border-zinc-600 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
              params={{ id: singleChild.shortId }}
              title={`Next: ${singleChild.title}`}
              to="/cs/$id"
            >
              <span className="hidden sm:inline">Next</span>
              <ArrowDownIcon />
            </Link>
          ) : hasMultipleChildren ? (
            <button
              aria-label={`Show ${model.childRows.length} child branches`}
              className="inline-flex h-8 min-w-[36px] items-center justify-center gap-1 rounded border border-slate-200 bg-white px-2 text-xs font-medium text-slate-700 transition hover:border-slate-300 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-200 dark:hover:border-zinc-600 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
              onClick={() => setManualOpen(true)}
              title={`${model.childRows.length} child branches — expand stack`}
              type="button"
            >
              <span>{model.childRows.length}</span>
              <span className="hidden sm:inline">branches</span>
              <ArrowDownIcon />
            </button>
          ) : (
            <span
              aria-disabled="true"
              className="inline-flex h-8 min-w-[36px] cursor-not-allowed items-center justify-center gap-1 rounded border border-slate-200/70 px-2 text-xs font-medium text-slate-300 dark:border-zinc-800 dark:text-zinc-600"
              title="At top of stack"
            >
              <span className="hidden sm:inline">Next</span>
              <ArrowDownIcon />
            </span>
          )}
        </nav>
      </div>

      <div
        className={cn(
          "border-t border-slate-100 bg-slate-50/40 dark:border-zinc-800 dark:bg-zinc-950/30",
          listVisibilityClass
        )}
        id={listId}
      >
        <ol
          aria-label="Changeset stack"
          className={cn(
            "divide-y divide-slate-100/80 dark:divide-zinc-800/70",
            model.rows.length > 6 && "max-h-72 overflow-y-auto"
          )}
        >
          {model.rows.map((row, idx) => (
            <StackEntryItem
              isBranching={model.isBranching}
              isFirst={idx === 0}
              isLast={idx === model.rows.length - 1}
              key={row.id}
              row={row}
              rowRef={row.isCurrent ? activeRowRef : undefined}
            />
          ))}
        </ol>
      </div>
    </div>
  );
}

function StackEntryItem({
  isBranching,
  isFirst,
  isLast,
  row,
  rowRef
}: {
  isBranching: boolean;
  isFirst: boolean;
  isLast: boolean;
  row: StackViewRow;
  rowRef?: React.Ref<HTMLLIElement>;
}) {
  const indent = branchIndentClass(row.depth, isBranching);
  const approvalTone = row.approvalSummary?.badgeTone ?? "none";
  const showApproval =
    row.status === "draft" &&
    row.approvalSummary &&
    (approvalTone === "met" || approvalTone === "approved" || approvalTone === "needed");

  const content = (
    <div className={cn("flex min-w-0 flex-1 items-start gap-2.5 lg:items-center", indent)}>
      <div className="relative flex w-4 shrink-0 flex-col items-center self-stretch pt-1 lg:pt-0 lg:justify-center">
        {!isFirst && !isBranching ? (
          <span
            aria-hidden="true"
            className="absolute top-0 bottom-1/2 w-px bg-slate-200 dark:bg-zinc-700"
          />
        ) : null}
        {!isLast && !isBranching ? (
          <span
            aria-hidden="true"
            className="absolute top-1/2 bottom-0 w-px bg-slate-200 dark:bg-zinc-700"
          />
        ) : null}
        {isBranching && row.depth > 0 ? (
          <span
            aria-hidden="true"
            className="absolute -left-2 top-2 h-px w-2 bg-slate-300 dark:bg-zinc-700 lg:top-1/2"
          />
        ) : null}
        <StackNodeDot row={row} />
      </div>

      <div className="min-w-0 flex-1 lg:flex lg:items-center lg:justify-between lg:gap-3">
        <div className="flex min-w-0 items-baseline gap-1.5">
          <span className="shrink-0 font-mono text-[11px] text-slate-400 dark:text-zinc-500">
            {row.displayNumber}.
          </span>
          <span
            className={cn(
              "min-w-0 break-words text-[13px] leading-snug lg:truncate lg:text-sm",
              row.isCurrent
                ? "font-semibold text-zinc-950 dark:text-zinc-50"
                : "font-medium text-slate-700 group-hover:text-zinc-950 dark:text-zinc-300 dark:group-hover:text-zinc-50"
            )}
            title={row.title}
          >
            {row.title}
          </span>
          {row.isCurrent ? (
            <span className="hidden shrink-0 rounded bg-zinc-900/10 px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide text-zinc-700 dark:bg-zinc-100/15 dark:text-zinc-200 sm:inline-block">
              Current
            </span>
          ) : null}
        </div>

        <div className="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-1 text-[11px] lg:mt-0 lg:shrink-0 lg:flex-nowrap lg:gap-2">
          <span className="font-mono text-slate-500 dark:text-zinc-400">
            {row.shortId}
          </span>

          <span
            className={cn(
              "inline-flex rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none",
              statusClass(row.status)
            )}
          >
            {humanizeStatus(row.status)}
          </span>

          {row.needsRestack ? (
            <span className="inline-flex items-center gap-1 rounded border border-amber-200 bg-amber-50 px-1.5 py-0.5 text-[10px] font-semibold leading-none text-amber-800 dark:border-amber-900/60 dark:bg-amber-950/40 dark:text-amber-200">
              Needs restack
            </span>
          ) : null}

          {showApproval && row.approvalSummary ? (
            <span
              className={cn(
                "inline-flex items-center gap-1 text-[11px] font-medium",
                approvalTone === "met" || approvalTone === "approved"
                  ? "text-emerald-700 dark:text-emerald-300"
                  : "text-amber-800 dark:text-amber-200"
              )}
            >
              {approvalTone === "met" || approvalTone === "approved" ? "✓" : "•"}{" "}
              {row.approvalSummary.badgeLabel}
            </span>
          ) : null}
        </div>
      </div>
    </div>
  );

  const rowClassName = cn(
    "group flex min-h-[44px] w-full items-center px-3 py-2 transition lg:min-h-0 lg:px-5 lg:py-2",
    row.isCurrent
      ? "border-l-2 border-zinc-900 bg-slate-100/80 dark:border-zinc-100 dark:bg-zinc-800/70"
      : "border-l-2 border-transparent hover:bg-slate-100/60 dark:hover:bg-zinc-800/40"
  );

  return (
    <li ref={rowRef}>
      {row.isCurrent ? (
        <div aria-current="page" className={rowClassName}>
          {content}
        </div>
      ) : (
        <Link
          className={rowClassName}
          params={{ id: row.shortId }}
          to="/cs/$id"
        >
          {content}
        </Link>
      )}
    </li>
  );
}

function StackNodeDot({ row }: { row: StackViewRow }) {
  if (row.status === "submitted") {
    return (
      <span
        aria-hidden="true"
        className={cn(
          "relative z-10 inline-flex h-2.5 w-2.5 rounded-full bg-emerald-500",
          row.isCurrent && "ring-2 ring-emerald-500/30 ring-offset-1 ring-offset-white dark:ring-offset-zinc-900"
        )}
      />
    );
  }
  if (row.status === "abandoned") {
    return (
      <span
        aria-hidden="true"
        className="relative z-10 inline-flex h-2 w-2 rounded-full bg-slate-300 dark:bg-zinc-600"
      />
    );
  }
  if (row.needsRestack) {
    return (
      <span
        aria-hidden="true"
        className={cn(
          "relative z-10 inline-flex h-2.5 w-2.5 rounded-full border-2 border-amber-500 bg-amber-100 dark:bg-amber-950",
          row.isCurrent && "ring-2 ring-amber-500/30 ring-offset-1 ring-offset-white dark:ring-offset-zinc-900"
        )}
      />
    );
  }
  if (row.isCurrent) {
    return (
      <span
        aria-hidden="true"
        className="relative z-10 inline-flex h-2.5 w-2.5 rounded-full bg-zinc-900 ring-2 ring-zinc-900/20 ring-offset-1 ring-offset-white dark:bg-zinc-100 dark:ring-zinc-100/25 dark:ring-offset-zinc-900"
      />
    );
  }
  return (
    <span
      aria-hidden="true"
      className="relative z-10 inline-flex h-2 w-2 rounded-full border-2 border-slate-400 bg-white dark:border-zinc-500 dark:bg-zinc-900"
    />
  );
}

function ArrowUpIcon() {
  return (
    <svg
      aria-hidden="true"
      className="h-3.5 w-3.5 shrink-0"
      fill="none"
      stroke="currentColor"
      strokeLinecap="round"
      strokeLinejoin="round"
      strokeWidth="2"
      viewBox="0 0 16 16"
    >
      <path d="M8 12V4M4.5 7.5 8 4l3.5 3.5" />
    </svg>
  );
}

function ArrowDownIcon() {
  return (
    <svg
      aria-hidden="true"
      className="h-3.5 w-3.5 shrink-0"
      fill="none"
      stroke="currentColor"
      strokeLinecap="round"
      strokeLinejoin="round"
      strokeWidth="2"
      viewBox="0 0 16 16"
    >
      <path d="M8 4v8M4.5 8.5 8 12l3.5-3.5" />
    </svg>
  );
}
