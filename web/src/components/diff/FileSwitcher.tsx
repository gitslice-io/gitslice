import { useEffect, useState } from "react";

import { cn } from "../../lib/cn";
import { ChangedFilesTree } from "./ChangedFilesTree";
import type { DiffFile } from "./parseDiff";

interface MobileFileSwitcherProps {
  activeId?: string;
  files: DiffFile[];
  onOpenPicker(): void;
  onSelectFile(id: string): void;
}

interface FilePickerSheetProps {
  activeId?: string;
  files: DiffFile[];
  onClose(): void;
  onSelectFile(id: string): void;
  statsKnownCount?: number;
  totalAdditions: number;
  totalDeletions: number;
  unloadedIds?: ReadonlySet<string>;
  viewedIds?: ReadonlySet<string>;
}

export function MobileFileSwitcher({
  activeId,
  files,
  onOpenPicker,
  onSelectFile
}: MobileFileSwitcherProps) {
  const active = activeFileDetails(files, activeId);

  if (!active) {
    return null;
  }

  const previousFile = active.index > 0 ? files[active.index - 1] : undefined;
  const nextFile =
    active.index < files.length - 1 ? files[active.index + 1] : undefined;

  return (
    <div className="flex min-w-0 flex-1 items-center gap-1.5 lg:hidden">
      <button
        aria-label="Previous file"
        className={fileNavButtonClass(!previousFile)}
        disabled={!previousFile}
        onClick={() => {
          if (previousFile) {
            onSelectFile(previousFile.id);
          }
        }}
        title="Previous file"
        type="button"
      >
        <span aria-hidden="true">◀</span>
      </button>
      <button
        aria-label={`Open file picker, ${active.basename}, ${
          active.index + 1
        } of ${files.length}`}
        className="grid h-9 min-w-0 flex-1 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 rounded-md border border-slate-200 dark:border-zinc-800 bg-slate-50 dark:bg-zinc-950 px-2.5 text-left transition hover:bg-slate-100 dark:hover:bg-zinc-800 active:scale-[0.98]"
        onClick={onOpenPicker}
        type="button"
      >
        <span className="min-w-0 truncate font-mono text-xs font-semibold text-zinc-950 dark:text-zinc-50">
          {active.basename}
        </span>
        <span className="shrink-0 rounded bg-white dark:bg-zinc-900 px-1.5 py-0.5 font-mono text-[11px] text-slate-600 dark:text-zinc-400 shadow-sm">
          {active.index + 1} / {files.length}
        </span>
      </button>
      <button
        aria-label="Next file"
        className={fileNavButtonClass(!nextFile)}
        disabled={!nextFile}
        onClick={() => {
          if (nextFile) {
            onSelectFile(nextFile.id);
          }
        }}
        title="Next file"
        type="button"
      >
        <span aria-hidden="true">▶</span>
      </button>
    </div>
  );
}

export function FilePickerSheet({
  activeId,
  files,
  onClose,
  onSelectFile,
  statsKnownCount,
  totalAdditions,
  totalDeletions,
  unloadedIds,
  viewedIds
}: FilePickerSheetProps) {
  const [entered, setEntered] = useState(false);
  const unknownCount = unloadedIds?.size ?? 0;
  const knownCount = statsKnownCount ?? files.length - unknownCount;

  useEffect(() => {
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";

    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };

    document.addEventListener("keydown", handleKeyDown);

    return () => {
      document.body.style.overflow = previousOverflow;
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, [onClose]);

  useEffect(() => {
    const frame = window.requestAnimationFrame(() => setEntered(true));
    return () => window.cancelAnimationFrame(frame);
  }, []);

  useEffect(() => {
    const desktopQuery = window.matchMedia("(min-width: 1024px)");
    const closeOnDesktop = () => {
      if (desktopQuery.matches) {
        onClose();
      }
    };

    closeOnDesktop();
    desktopQuery.addEventListener("change", closeOnDesktop);

    return () => {
      desktopQuery.removeEventListener("change", closeOnDesktop);
    };
  }, [onClose]);

  const handleSelectFile = (id: string) => {
    onSelectFile(id);
    onClose();
  };

  return (
    <div className="fixed inset-0 z-40 lg:hidden">
      <button
        aria-label="Close file picker"
        className={cn(
          "absolute inset-0 bg-black/30 transition-opacity duration-200",
          entered ? "opacity-100" : "opacity-0"
        )}
        onClick={onClose}
        type="button"
      />
      <div
        aria-labelledby="diff-file-picker-title"
        aria-modal="true"
        className={cn(
          "absolute inset-x-0 bottom-0 z-10 flex max-h-[80dvh] min-h-0 transform flex-col overflow-hidden rounded-t-lg bg-white dark:bg-zinc-900 shadow-xl transition-transform duration-200",
          entered ? "translate-y-0" : "translate-y-full"
        )}
        role="dialog"
      >
        <div className="flex items-center justify-between gap-3 border-b border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 px-4 py-3">
          <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
            <h2
              className="truncate text-sm font-semibold text-zinc-950 dark:text-zinc-50"
              id="diff-file-picker-title"
            >
              Files changed
            </h2>
            {knownCount > 0 ? (
              <div className="flex shrink-0 items-baseline gap-1.5 font-mono text-xs tabular-nums">
                <span className="text-emerald-700 dark:text-emerald-300">+{totalAdditions}</span>
                <span className="text-slate-300 dark:text-zinc-500">/</span>
                <span className="text-rose-700 dark:text-rose-300">-{totalDeletions}</span>
                {unknownCount > 0 ? (
                  <span className="font-sans text-[11px] text-slate-400 dark:text-zinc-500">
                    ({knownCount}/{files.length} loaded)
                  </span>
                ) : null}
              </div>
            ) : null}
          </div>
          <button
            aria-label="Close file picker"
            className="inline-flex min-h-9 min-w-9 shrink-0 items-center justify-center rounded-md text-slate-500 transition hover:bg-slate-100 hover:text-zinc-950 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sky-600 active:scale-[0.98] dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50 [@media(pointer:coarse)]:min-h-11 [@media(pointer:coarse)]:min-w-11"
            onClick={onClose}
            type="button"
          >
            <svg
              aria-hidden="true"
              className="h-4 w-4"
              fill="none"
              stroke="currentColor"
              strokeLinecap="round"
              strokeLinejoin="round"
              strokeWidth="2"
              viewBox="0 0 24 24"
            >
              <path d="M18 6 6 18" />
              <path d="m6 6 12 12" />
            </svg>
          </button>
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto px-3 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom,0px))]">
          <ChangedFilesTree
            activeId={activeId}
            files={files}
            onSelect={handleSelectFile}
            scrollClassName="max-h-none overflow-visible"
            unloadedIds={unloadedIds}
            viewedIds={viewedIds}
          />
        </div>
      </div>
    </div>
  );
}

function fileNavButtonClass(disabled: boolean) {
  return cn(
    "flex h-9 w-9 shrink-0 items-center justify-center rounded-md border border-slate-200 dark:border-zinc-800 bg-white dark:bg-zinc-900 text-xs font-semibold text-slate-700 dark:text-zinc-300 shadow-sm transition active:scale-[0.98]",
    disabled
      ? "cursor-not-allowed opacity-40"
      : "hover:bg-slate-50 dark:hover:bg-zinc-950 hover:text-zinc-950 dark:hover:text-zinc-50"
  );
}

function activeFileDetails(files: DiffFile[], activeId?: string) {
  if (files.length === 0) {
    return undefined;
  }

  const activeIndex = files.findIndex((file) => file.id === activeId);
  const index = activeIndex >= 0 ? activeIndex : 0;
  const file = files[index];

  return {
    basename: basename(file.path),
    index
  };
}

function basename(path: string) {
  const parts = path.split("/").filter(Boolean);
  return parts[parts.length - 1] || path || "unknown";
}
