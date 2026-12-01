import { Link } from "@tanstack/react-router";

import type { TreeEntry } from "../../api/types";
import { BrandMark } from "../../components/BrandMark";
import { ThemeToggle } from "../../components/ThemeToggle";
import { CopyButton } from "../../components/ui/CopyButton";
import {
  entryDisplayName,
  formatSize,
  normalizeRepositoryPath,
  sortEntries
} from "../../components/source/sourceUtils";
import { shortHash } from "../../lib/objectId";
import { readerHref, readerSplatFromPath } from "../../lib/readerRoutes";
import type { SliceRouteParams } from "../../lib/sliceRoutes";

interface ReaderHeaderProps {
  account: string;
  at?: string;
  selectedPath: string;
  slice: string;
}

export function ReaderHeader({
  account,
  at,
  selectedPath,
  slice
}: ReaderHeaderProps) {
  const sliceRef = { account, slice };
  const sliceSearch = {
    ...(selectedPath ? { path: selectedPath } : {}),
    ...(at ? { at } : {})
  };
  const splat = readerSplatFromPath(selectedPath);

  function shareUrl() {
    const href = readerHref(sliceRef, selectedPath, at);
    return typeof window !== "undefined" ? `${window.location.origin}${href}` : href;
  }

  return (
    <header className="sticky top-0 z-30 border-b border-slate-200/80 bg-white/90 backdrop-blur transition-colors duration-200 dark:border-zinc-800/80 dark:bg-zinc-950/90">
      <div className="mx-auto flex h-12 w-full max-w-5xl items-center justify-between gap-3 px-4 sm:px-6">
        <div className="flex min-w-0 items-center gap-2 text-xs sm:text-sm">
          <Link
            aria-label="Gitslice home"
            className="inline-flex shrink-0 items-center gap-1.5 font-semibold text-zinc-950 transition hover:opacity-80 dark:text-zinc-50"
            to="/"
          >
            <BrandMark className="size-5" />
            <span className="max-sm:sr-only">Gitslice</span>
          </Link>
          <span
            aria-hidden="true"
            className="select-none text-slate-300 dark:text-zinc-700"
          >
            /
          </span>
          <Link
            className="min-w-0 truncate font-medium text-slate-600 transition hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-50"
            params={sliceRef}
            search={sliceSearch}
            title={`Open ${account}/${slice} in Gitslice`}
            to="/slices/$account/$slice"
          >
            {account}/{slice}
          </Link>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {at ? (
            <span className="hidden items-center gap-1.5 rounded-full border border-amber-200 bg-amber-50 px-2.5 py-0.5 text-xs font-medium text-amber-800 dark:border-amber-900/60 dark:bg-amber-950/40 dark:text-amber-200 md:inline-flex">
              <span className="font-mono">{shortHash(at)}</span>
              {splat ? (
                <Link
                  className="underline underline-offset-2 hover:opacity-80"
                  params={{ ...sliceRef, _splat: splat }}
                  search={{}}
                  to="/read/$account/$slice/$"
                >
                  Latest
                </Link>
              ) : (
                <Link
                  className="underline underline-offset-2 hover:opacity-80"
                  params={sliceRef}
                  search={{}}
                  to="/read/$account/$slice"
                >
                  Latest
                </Link>
              )}
            </span>
          ) : null}

          <CopyButton
            ariaLabel="Copy reader link"
            className="max-sm:hidden rounded-md px-2.5 py-1 text-xs font-medium text-slate-600 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
            copiedLabel="Link copied"
            label="Copy link"
            title="Copy shareable reader link"
            value={shareUrl}
            variant="unstyled"
          />

          <Link
            className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 transition hover:border-slate-300 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:border-zinc-700 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
            params={sliceRef}
            search={sliceSearch}
            to="/slices/$account/$slice"
          >
            <span>Open in Gitslice</span>
            <span aria-hidden="true">→</span>
          </Link>

          <ThemeToggle className="size-8" />
        </div>
      </div>
    </header>
  );
}

interface ReaderPathTrailProps {
  at?: string;
  onSelectPath(path: string): void;
  path: string;
  sliceRef: SliceRouteParams;
}

export function ReaderPathTrail({
  at,
  onSelectPath,
  path,
  sliceRef
}: ReaderPathTrailProps) {
  const parts = normalizeRepositoryPath(path).split("/").filter(Boolean);
  if (parts.length === 0) {
    return null;
  }

  return (
    <nav
      aria-label="Document path"
      className="mb-4 flex flex-wrap items-center gap-1 font-mono text-xs text-slate-400 dark:text-zinc-500"
    >
      {parts.map((part, index) => {
        const segmentPath = `/${parts.slice(0, index + 1).join("/")}`;
        const isLast = index === parts.length - 1;
        return (
          <span className="inline-flex items-center gap-1" key={segmentPath}>
            {index > 0 ? <span aria-hidden="true">/</span> : null}
            {isLast ? (
              <span className="text-slate-600 dark:text-zinc-400">{part}</span>
            ) : (
              <a
                className="transition hover:text-zinc-950 hover:underline dark:hover:text-zinc-100"
                href={readerHref(sliceRef, segmentPath, at)}
                onClick={(event) => {
                  if (
                    event.defaultPrevented ||
                    event.button !== 0 ||
                    event.metaKey ||
                    event.ctrlKey ||
                    event.shiftKey ||
                    event.altKey
                  ) {
                    return;
                  }
                  event.preventDefault();
                  onSelectPath(segmentPath);
                }}
              >
                {part}
              </a>
            )}
          </span>
        );
      })}
    </nav>
  );
}

interface ReaderDirectoryIndexProps {
  at?: string;
  entries: TreeEntry[];
  onSelectPath(path: string): void;
  selectedPath: string;
  sliceRef: SliceRouteParams;
  title: string;
}

export function ReaderDirectoryIndex({
  at,
  entries,
  onSelectPath,
  selectedPath,
  sliceRef,
  title
}: ReaderDirectoryIndexProps) {
  const sorted = sortEntries(entries);
  const parts = normalizeRepositoryPath(selectedPath).split("/").filter(Boolean);
  const parentPath = parts.length > 1 ? `/${parts.slice(0, -1).join("/")}` : parts.length === 1 ? "" : null;

  function open(event: React.MouseEvent<HTMLAnchorElement>, targetPath: string) {
    if (
      event.defaultPrevented ||
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) {
      return;
    }
    event.preventDefault();
    onSelectPath(targetPath);
  }

  return (
    <div>
      <h1 className="text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50 sm:text-3xl">
        {title}
      </h1>
      {sorted.length === 0 ? (
        <p className="mt-6 text-sm text-slate-500 dark:text-zinc-400">
          This folder is empty.
        </p>
      ) : (
        <ul className="mt-6 divide-y divide-slate-100 border-y border-slate-200 dark:divide-zinc-900 dark:border-zinc-800">
          {parentPath !== null ? (
            <li>
              <a
                className="flex items-center justify-between gap-3 py-2.5 text-sm text-slate-500 transition hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-50"
                href={readerHref(sliceRef, parentPath, at)}
                onClick={(event) => open(event, parentPath)}
              >
                <span className="font-mono">..</span>
                <span className="text-xs">Parent folder</span>
              </a>
            </li>
          ) : null}
          {sorted.map((entry) => {
            const entryPath = normalizeRepositoryPath(entry.path ?? "");
            const isDir = entry.kind === "ENTRY_KIND_DIRECTORY";
            const name = entryDisplayName(entry);
            return (
              <li key={entryPath}>
                <a
                  className="group flex items-center justify-between gap-3 py-2.5 text-sm transition hover:text-sky-700 dark:hover:text-sky-300"
                  href={readerHref(sliceRef, entryPath, at)}
                  onClick={(event) => open(event, entryPath)}
                >
                  <span className="flex min-w-0 items-center gap-2.5">
                    <span
                      aria-hidden="true"
                      className="shrink-0 text-slate-400 dark:text-zinc-500"
                    >
                      {isDir ? "📁" : "📄"}
                    </span>
                    <span className="truncate font-medium text-zinc-900 group-hover:text-sky-700 dark:text-zinc-100 dark:group-hover:text-sky-300">
                      {isDir ? `${name}/` : name}
                    </span>
                  </span>
                  {!isDir && entry.size ? (
                    <span className="shrink-0 font-mono text-xs text-slate-400 dark:text-zinc-500">
                      {formatSize(entry.size)}
                    </span>
                  ) : null}
                </a>
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

export function ReaderSkeleton() {
  return (
    <div aria-label="Loading document" className="space-y-4 py-2">
      <div className="h-8 w-2/3 animate-pulse rounded bg-slate-200 dark:bg-zinc-800" />
      <div className="h-4 w-full animate-pulse rounded bg-slate-100 dark:bg-zinc-900" />
      <div className="h-4 w-5/6 animate-pulse rounded bg-slate-100 dark:bg-zinc-900" />
      <div className="h-4 w-4/6 animate-pulse rounded bg-slate-100 dark:bg-zinc-900" />
    </div>
  );
}

interface ReaderFooterProps {
  account: string;
  at?: string;
  commitId?: string;
  selectedPath: string;
  slice: string;
}

export function ReaderFooter({
  account,
  at,
  commitId,
  selectedPath,
  slice
}: ReaderFooterProps) {
  const sliceRef = { account, slice };
  const sliceSearch = {
    ...(selectedPath ? { path: selectedPath } : {}),
    ...(at ? { at } : {})
  };

  return (
    <footer className="border-t border-slate-100 dark:border-zinc-900">
      <div className="mx-auto flex w-full max-w-5xl flex-wrap items-center justify-between gap-2 px-4 py-5 text-xs text-slate-400 dark:text-zinc-500 sm:px-6">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span>
            Source:{" "}
            <Link
              className="text-slate-600 transition hover:text-zinc-950 hover:underline dark:text-zinc-400 dark:hover:text-zinc-100"
              params={sliceRef}
              search={sliceSearch}
              to="/slices/$account/$slice"
            >
              {account}/{slice}
            </Link>
          </span>
          {commitId ? (
            <>
              <span aria-hidden="true">·</span>
              <span className="font-mono" title={commitId}>
                {shortHash(commitId)}
              </span>
            </>
          ) : null}
        </div>
        <Link
          className="transition hover:text-zinc-950 dark:hover:text-zinc-100"
          to="/"
        >
          Gitslice
        </Link>
      </div>
    </footer>
  );
}
