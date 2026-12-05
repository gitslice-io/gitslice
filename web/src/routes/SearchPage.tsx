import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useEffect, useId, useMemo, useState, type FormEvent, type ReactNode } from "react";

import type { SearchCodeMatch, SliceRef } from "../api/types";
import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { Breadcrumb, type Crumb } from "../components/Breadcrumb";
import { PageHeader } from "../components/PageHeader";
import { SliceLoadingBlock, SliceNotice, getErrorMessage } from "../components/slices/SlicePageParts";
import { cn } from "../lib/cn";
import { formatSliceRef, parseSliceRef, sliceBreadcrumbItems, toSliceRouteParams } from "../lib/sliceRoutes";
import { codeSearchQuery } from "../queries/search";
import { useSelection } from "../state/selection";
import type { SearchPageSearch } from "./searchSchemas";

interface FileMatchGroup {
  path: string;
  slice: SliceRef | undefined;
  matches: SearchCodeMatch[];
}

function groupMatchesByFile(matches: readonly SearchCodeMatch[]): FileMatchGroup[] {
  const byPath = new Map<string, FileMatchGroup>();
  const groups: FileMatchGroup[] = [];
  for (const match of matches) {
    const filePath = match.path ?? "";
    if (!filePath) {
      continue;
    }
    let group = byPath.get(filePath);
    if (!group) {
      group = { path: filePath, slice: match.slice, matches: [] };
      byPath.set(filePath, group);
      groups.push(group);
    }
    if (!group.slice && match.slice) {
      group.slice = match.slice;
    }
    group.matches.push(match);
  }
  return groups;
}

function splitFilePath(fullPath: string): { dir: string; name: string } {
  const idx = fullPath.lastIndexOf("/");
  if (idx < 0) {
    return { dir: "", name: fullPath };
  }
  return {
    dir: fullPath.slice(0, idx + 1),
    name: fullPath.slice(idx + 1)
  };
}

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

// Highlight matched text safely as React nodes without innerHTML.
function renderHighlightedSnippet(
  text: string,
  query: string,
  isRegex: boolean,
  caseSensitive: boolean
): ReactNode {
  if (!text || !query) {
    return text;
  }
  let matcher: RegExp | null = null;
  try {
    if (isRegex) {
      // Translate leading RE2 (?i) flag into JS RegExp "i" flag when present.
      let pattern = query;
      let ignoreCase = !caseSensitive;
      if (pattern.startsWith("(?i)")) {
        pattern = pattern.slice(4);
        ignoreCase = true;
      }
      matcher = new RegExp(pattern, ignoreCase ? "gi" : "g");
    } else {
      matcher = new RegExp(escapeRegExp(query), caseSensitive ? "g" : "gi");
    }
  } catch {
    return text;
  }

  const parts: ReactNode[] = [];
  let lastIndex = 0;
  let matchCount = 0;
  for (const m of text.matchAll(matcher)) {
    const start = m.index ?? -1;
    const matched = m[0] ?? "";
    if (start < 0 || matched.length === 0) {
      break;
    }
    if (start > lastIndex) {
      parts.push(text.slice(lastIndex, start));
    }
    parts.push(
      <mark
        className="rounded-xs bg-amber-200/85 px-0.5 text-zinc-950 dark:bg-amber-500/35 dark:text-amber-100"
        key={`${start}-${matchCount}`}
      >
        {matched}
      </mark>
    );
    lastIndex = start + matched.length;
    matchCount++;
    if (matchCount >= 20) {
      break;
    }
  }
  if (matchCount === 0) {
    return text;
  }
  if (lastIndex < text.length) {
    parts.push(text.slice(lastIndex));
  }
  return parts;
}

function shortCommit(commitId: string | undefined): string {
  if (!commitId) {
    return "";
  }
  const clean = commitId.replace(/^sha256:/, "");
  return clean.slice(0, 8);
}

export function SearchPage() {
  const api = useApi();
  const navigate = useNavigate();
  const { isLoaded, isSignedIn } = useAppAuth();
  const { accounts: viewerAccounts } = useSelection();
  const search = useSearch({ from: "/publicApp/search" });

  const queryId = useId();
  const scopeId = useId();
  const pathId = useId();
  const globId = useId();

  const parsedSlice = useMemo(() => parseSliceRef(search.slice), [search.slice]);
  const activeQuery = (search.q ?? "").trim();
  const activeAccount = parsedSlice ? "" : (search.account ?? "").trim();
  const activePath = (search.path ?? "").trim();
  const activeGlob = (search.glob ?? "").trim();
  const activeRegex = Boolean(search.regex);
  const activeCase = Boolean(search.case);
  const activeIgnored = Boolean(search.ignored);

  // Controlled form draft synced with URL search params on navigation.
  const [draftQuery, setDraftQuery] = useState(search.q ?? "");
  const [draftPath, setDraftPath] = useState(search.path ?? "");
  const [draftGlob, setDraftGlob] = useState(search.glob ?? "");
  const [draftScopeInput, setDraftScopeInput] = useState(search.slice ?? search.account ?? "");
  const [draftRegex, setDraftRegex] = useState(activeRegex);
  const [draftCase, setDraftCase] = useState(activeCase);
  const [draftIgnored, setDraftIgnored] = useState(activeIgnored);

  useEffect(() => {
    setDraftQuery(search.q ?? "");
    setDraftPath(search.path ?? "");
    setDraftGlob(search.glob ?? "");
    setDraftScopeInput(search.slice ?? search.account ?? "");
    setDraftRegex(Boolean(search.regex));
    setDraftCase(Boolean(search.case));
    setDraftIgnored(Boolean(search.ignored));
  }, [search.q, search.path, search.glob, search.slice, search.account, search.regex, search.case, search.ignored]);

  const hasScopeForQuery = Boolean(parsedSlice || activeAccount || isSignedIn);

  const searchQuery = useQuery({
    ...codeSearchQuery(api, {
      query: activeQuery,
      ...(parsedSlice ? { slice: parsedSlice } : {}),
      ...(!parsedSlice && activeAccount ? { account: activeAccount } : {}),
      ...(activePath ? { pathPrefix: activePath } : {}),
      ...(activeGlob ? { glob: activeGlob } : {}),
      regex: activeRegex,
      caseSensitive: activeCase,
      includeIgnored: activeIgnored,
      signedIn: Boolean(isSignedIn),
      maxResults: 100
    }),
    enabled: Boolean(isLoaded && activeQuery && hasScopeForQuery)
  });

  const matches = searchQuery.data?.matches ?? [];
  const fileGroups = useMemo(() => groupMatchesByFile(matches), [matches]);

  function applyNavigation(next: SearchPageSearch) {
    void navigate({
      to: "/search",
      search: next
    });
  }

  function resolveDraftScope(rawScope: string): Pick<SearchPageSearch, "slice" | "account"> {
    const trimmed = rawScope.trim().replace(/^@/, "");
    if (!trimmed) {
      return {};
    }
    const asSlice = parseSliceRef(trimmed);
    if (asSlice) {
      return { slice: `${asSlice.account}:${asSlice.slice}` };
    }
    return { account: trimmed };
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const q = draftQuery.trim();
    const scopeParams = parsedSlice
      ? { slice: `${parsedSlice.account}:${parsedSlice.slice}` }
      : resolveDraftScope(draftScopeInput);
    const p = draftPath.trim();
    const g = draftGlob.trim();
    applyNavigation({
      ...(q ? { q } : {}),
      ...scopeParams,
      ...(p ? { path: p } : {}),
      ...(g ? { glob: g } : {}),
      ...(draftRegex ? { regex: true as const } : {}),
      ...(draftCase ? { case: true as const } : {}),
      ...(draftIgnored ? { ignored: true as const } : {})
    });
  }

  function updateScope(nextScope: Pick<SearchPageSearch, "slice" | "account">) {
    const q = draftQuery.trim() || activeQuery;
    const p = draftPath.trim();
    const g = draftGlob.trim();
    applyNavigation({
      ...(q ? { q } : {}),
      ...nextScope,
      ...(p ? { path: p } : {}),
      ...(g ? { glob: g } : {}),
      ...(draftRegex ? { regex: true as const } : {}),
      ...(draftCase ? { case: true as const } : {}),
      ...(draftIgnored ? { ignored: true as const } : {})
    });
  }

  const breadcrumbItems: Crumb[] = [{ label: "Home", to: "/" }];
  if (parsedSlice) {
    breadcrumbItems.push(...sliceBreadcrumbItems(parsedSlice, viewerAccounts));
  } else if (activeAccount) {
    breadcrumbItems.push({
      label: `@${activeAccount}`,
      params: { account: activeAccount },
      to: "/accounts/$account"
    });
  }
  breadcrumbItems.push({ label: "Search" });

  const scopeTitle = parsedSlice
    ? `Search ${parsedSlice.account}:${parsedSlice.slice}`
    : activeAccount
      ? `Search @${activeAccount}`
      : "Search code";

  const accountOptions = useMemo(() => {
    const list = [...viewerAccounts];
    if (activeAccount && !list.includes(activeAccount)) {
      list.unshift(activeAccount);
    }
    return list;
  }, [viewerAccounts, activeAccount]);

  return (
    <section className="mx-auto w-full max-w-[100rem]">
      <PageHeader
        breadcrumb={<Breadcrumb items={breadcrumbItems} />}
        title={
          <h1 className="truncate text-base font-semibold tracking-normal text-zinc-950 dark:text-zinc-50 sm:text-lg">
            {scopeTitle}
          </h1>
        }
      />

      <div className="mb-6 rounded-lg border border-slate-200 bg-white p-4 shadow-2xs dark:border-zinc-800 dark:bg-zinc-900" role="search">
        <form action="/search" className="space-y-3" method="GET" onSubmit={handleSubmit}>
          <div className="flex flex-col gap-2 sm:flex-row">
            <div className="min-w-0 flex-1">
              <label className="sr-only" htmlFor={queryId}>
                Search query
              </label>
              <input
                autoCapitalize="none"
                autoComplete="off"
                autoCorrect="off"
                className="min-h-10 w-full rounded-md border border-slate-300 bg-white px-3 py-2 font-mono text-base text-zinc-950 placeholder:font-sans placeholder:text-slate-400 focus:border-zinc-500 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100 dark:placeholder:text-zinc-500 dark:focus:border-zinc-500 dark:focus-visible:ring-zinc-100/15 sm:text-sm"
                enterKeyHint="search"
                id={queryId}
                name="q"
                onChange={(event) => setDraftQuery(event.target.value)}
                placeholder={
                  draftRegex
                    ? "Regular expression (RE2), e.g. func\\s+Handle\\w+"
                    : "Search code, symbols, or error messages…"
                }
                spellCheck={false}
                type="search"
                value={draftQuery}
              />
            </div>
            <button
              className="inline-flex min-h-10 shrink-0 items-center justify-center rounded-md bg-zinc-950 px-4 py-2 text-sm font-medium text-white transition hover:bg-zinc-800 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-zinc-900 active:scale-[0.99] dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white dark:focus-visible:outline-zinc-100"
              type="submit"
            >
              Search
            </button>
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div className="min-w-0">
              <label
                className="mb-1 block text-xs font-medium text-slate-600 dark:text-zinc-400"
                htmlFor={scopeId}
              >
                Scope
              </label>
              {parsedSlice ? (
                <div className="flex min-h-9 flex-wrap items-center gap-1.5 rounded-md border border-slate-200 bg-slate-50 px-2.5 py-1 text-xs dark:border-zinc-800 dark:bg-zinc-950">
                  <span className="truncate font-mono font-medium text-zinc-900 dark:text-zinc-100">
                    {parsedSlice.account}:{parsedSlice.slice}
                  </span>
                  <button
                    className="ml-auto rounded px-1.5 py-0.5 text-slate-600 transition hover:bg-slate-200 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-100"
                    onClick={() => updateScope({ account: parsedSlice.account })}
                    type="button"
                  >
                    @{parsedSlice.account}
                  </button>
                  {isSignedIn ? (
                    <button
                      className="rounded px-1.5 py-0.5 text-slate-600 transition hover:bg-slate-200 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-100"
                      onClick={() => updateScope({})}
                      type="button"
                    >
                      All
                    </button>
                  ) : null}
                </div>
              ) : isSignedIn && accountOptions.length > 0 ? (
                <select
                  className="min-h-9 w-full rounded-md border border-slate-300 bg-white px-2.5 py-1.5 text-base text-zinc-900 focus:border-zinc-500 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100 sm:text-sm"
                  id={scopeId}
                  name="account"
                  onChange={(event) => {
                    const next = event.target.value;
                    setDraftScopeInput(next);
                    updateScope(next ? { account: next } : {});
                  }}
                  value={activeAccount}
                >
                  <option value="">All accessible accounts</option>
                  {accountOptions.map((acct) => (
                    <option key={acct} value={acct}>
                      @{acct}
                    </option>
                  ))}
                </select>
              ) : (
                <input
                  autoCapitalize="none"
                  autoComplete="off"
                  autoCorrect="off"
                  className="min-h-9 w-full rounded-md border border-slate-300 bg-white px-2.5 py-1.5 font-mono text-base text-zinc-900 placeholder:font-sans placeholder:text-slate-400 focus:border-zinc-500 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100 dark:placeholder:text-zinc-500 sm:text-sm"
                  id={scopeId}
                  name="account"
                  onChange={(event) => setDraftScopeInput(event.target.value)}
                  placeholder="account or account:slice"
                  spellCheck={false}
                  type="text"
                  value={draftScopeInput}
                />
              )}
            </div>

            <div className="min-w-0">
              <label
                className="mb-1 block text-xs font-medium text-slate-600 dark:text-zinc-400"
                htmlFor={pathId}
              >
                Path prefix
              </label>
              <input
                autoCapitalize="none"
                autoComplete="off"
                autoCorrect="off"
                className="min-h-9 w-full rounded-md border border-slate-300 bg-white px-2.5 py-1.5 font-mono text-base text-zinc-900 placeholder:font-sans placeholder:text-slate-400 focus:border-zinc-500 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100 dark:placeholder:text-zinc-500 sm:text-sm"
                id={pathId}
                name="path"
                onChange={(event) => setDraftPath(event.target.value)}
                placeholder="e.g. web/src or /gitslice/service"
                spellCheck={false}
                type="text"
                value={draftPath}
              />
            </div>

            <div className="min-w-0">
              <label
                className="mb-1 block text-xs font-medium text-slate-600 dark:text-zinc-400"
                htmlFor={globId}
              >
                File glob
              </label>
              <input
                autoCapitalize="none"
                autoComplete="off"
                autoCorrect="off"
                className="min-h-9 w-full rounded-md border border-slate-300 bg-white px-2.5 py-1.5 font-mono text-base text-zinc-900 placeholder:font-sans placeholder:text-slate-400 focus:border-zinc-500 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-700 dark:bg-zinc-950 dark:text-zinc-100 dark:placeholder:text-zinc-500 sm:text-sm"
                id={globId}
                name="glob"
                onChange={(event) => setDraftGlob(event.target.value)}
                placeholder="e.g. *.go or **/*.tsx"
                spellCheck={false}
                type="text"
                value={draftGlob}
              />
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-x-5 gap-y-2 pt-0.5 text-sm text-slate-700 dark:text-zinc-300">
            <label className="inline-flex cursor-pointer items-center gap-2 select-none">
              <input
                checked={draftRegex}
                className="size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-600 dark:accent-zinc-100"
                name="regex"
                onChange={(event) => setDraftRegex(event.target.checked)}
                type="checkbox"
                value="1"
              />
              <span>Regex</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-2 select-none">
              <input
                checked={draftCase}
                className="size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-600 dark:accent-zinc-100"
                name="case"
                onChange={(event) => setDraftCase(event.target.checked)}
                type="checkbox"
                value="1"
              />
              <span>Match case</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-2 select-none">
              <input
                checked={draftIgnored}
                className="size-4 rounded border-slate-300 accent-zinc-900 dark:border-zinc-600 dark:accent-zinc-100"
                name="ignored"
                onChange={(event) => setDraftIgnored(event.target.checked)}
                type="checkbox"
                value="1"
              />
              <span>Include ignored files</span>
            </label>
          </div>
        </form>
      </div>

      {!activeQuery ? (
        <div className="rounded-lg border border-dashed border-slate-300 bg-slate-50/70 px-6 py-10 text-center dark:border-zinc-800 dark:bg-zinc-900/40">
          <p className="text-sm font-medium text-zinc-900 dark:text-zinc-100">
            Search source code across slices and accounts
          </p>
          <p className="mt-1 text-sm text-slate-600 dark:text-zinc-400">
            Enter a literal string or enable Regex, and optionally narrow by slice, path prefix, or glob pattern.
          </p>
        </div>
      ) : !isLoaded ? (
        <SliceLoadingBlock />
      ) : !hasScopeForQuery ? (
        <div
          className="rounded-lg border border-amber-200 bg-amber-50/80 px-4 py-4 text-sm text-amber-950 dark:border-amber-900/60 dark:bg-amber-950/30 dark:text-amber-100"
          role="status"
        >
          <p className="font-medium">Choose a public account or slice, or sign in to search your accounts.</p>
          <p className="mt-1 text-amber-900/90 dark:text-amber-200/90">
            Enter an account or slice in the Scope field above (for example{" "}
            <button
              className="font-mono underline decoration-amber-600/60 underline-offset-2 hover:text-zinc-950 dark:hover:text-white"
              onClick={() => updateScope({ account: "gitslice" })}
              type="button"
            >
              gitslice
            </button>
            ), or{" "}
            <Link className="font-medium underline underline-offset-2" reloadDocument to="/login">
              sign in
            </Link>{" "}
            to search across all accounts you belong to.
          </p>
        </div>
      ) : searchQuery.isError ? (
        <SliceNotice title="Search failed" tone="error">
          {getErrorMessage(searchQuery.error)}
        </SliceNotice>
      ) : searchQuery.isPending ? (
        <SliceLoadingBlock />
      ) : (
        <div className="space-y-4">
          <div
            aria-live="polite"
            className="flex flex-wrap items-center justify-between gap-2 text-xs text-slate-600 dark:text-zinc-400"
            role="status"
          >
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-medium text-zinc-900 dark:text-zinc-100">
                {matches.length === 0
                  ? "No matches found"
                  : searchQuery.data?.truncated
                    ? `Showing first ${matches.length} ${matches.length === 1 ? "match" : "matches"} in ${fileGroups.length} ${fileGroups.length === 1 ? "file" : "files"}`
                    : `${matches.length} ${matches.length === 1 ? "match" : "matches"} in ${fileGroups.length} ${fileGroups.length === 1 ? "file" : "files"}`}
              </span>
              {searchQuery.data?.truncated ? (
                <span className="rounded bg-amber-100 px-1.5 py-0.5 font-medium text-amber-900 dark:bg-amber-900/40 dark:text-amber-200">
                  Truncated — narrow your query or path
                </span>
              ) : null}
            </div>
            <div className="flex flex-wrap items-center gap-2 font-mono text-[11px] text-slate-500 dark:text-zinc-500">
              {searchQuery.data?.commitId ? <span>@{shortCommit(searchQuery.data.commitId)}</span> : null}
              {searchQuery.data?.indexSource ? (
                <span>
                  {searchQuery.data.indexSource}
                  {searchQuery.data.shardsTotal
                    ? ` · ${searchQuery.data.shardsRouted ?? 0}/${searchQuery.data.shardsTotal} shards`
                    : ""}
                </span>
              ) : null}
            </div>
          </div>

          {fileGroups.length === 0 ? (
            <div className="rounded-lg border border-slate-200 bg-white px-6 py-10 text-center dark:border-zinc-800 dark:bg-zinc-900">
              <p className="text-sm font-medium text-zinc-900 dark:text-zinc-100">
                No code matched <code className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-xs dark:bg-zinc-800">{activeQuery}</code>
              </p>
              <p className="mt-1 text-sm text-slate-600 dark:text-zinc-400">
                Try broadening the scope, removing path/glob filters, or turning off Match case.
              </p>
            </div>
          ) : (
            <div className="space-y-3">
              {fileGroups.map((group) => {
                const { dir, name } = splitFilePath(group.path);
                const sliceParams = toSliceRouteParams(group.slice);
                const sliceLabel = formatSliceRef(group.slice);
                return (
                  <article
                    className="overflow-hidden rounded-lg border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900"
                    key={group.path}
                  >
                    <header className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-200 bg-slate-50/90 px-3.5 py-2 text-xs dark:border-zinc-800 dark:bg-zinc-950/80">
                      <div className="flex min-w-0 items-center gap-2 font-mono">
                        {sliceParams ? (
                          <Link
                            className="min-w-0 truncate text-zinc-900 transition hover:underline dark:text-zinc-100"
                            params={sliceParams}
                            search={{ path: group.path }}
                            to="/slices/$account/$slice"
                          >
                            <span className="text-slate-500 dark:text-zinc-400">{dir}</span>
                            <span className="font-semibold">{name}</span>
                          </Link>
                        ) : (
                          <span className="min-w-0 truncate text-zinc-900 dark:text-zinc-100">
                            <span className="text-slate-500 dark:text-zinc-400">{dir}</span>
                            <span className="font-semibold">{name}</span>
                          </span>
                        )}
                      </div>
                      <div className="flex shrink-0 items-center gap-2">
                        {sliceParams && sliceLabel ? (
                          <Link
                            className="rounded border border-slate-200 bg-white px-1.5 py-0.5 font-mono text-[11px] text-slate-600 transition hover:border-slate-300 hover:text-zinc-950 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-400 dark:hover:border-zinc-700 dark:hover:text-zinc-100"
                            params={sliceParams}
                            search={{ path: group.path }}
                            to="/slices/$account/$slice"
                          >
                            {sliceLabel}
                          </Link>
                        ) : null}
                        <span className="tabular-nums text-slate-500 dark:text-zinc-500">
                          {group.matches.length} {group.matches.length === 1 ? "line" : "lines"}
                        </span>
                      </div>
                    </header>
                    <ul className="divide-y divide-slate-100 dark:divide-zinc-800/80">
                      {group.matches.map((match, idx) => {
                        const lineNum = match.line ?? 1;
                        const rowSliceParams = toSliceRouteParams(match.slice) ?? sliceParams;
                        const snippet = renderHighlightedSnippet(
                          match.text ?? "",
                          activeQuery,
                          activeRegex,
                          activeCase
                        );
                        const rowClass = cn(
                          "flex items-baseline gap-3 px-3.5 py-1.5 font-mono text-xs leading-6 text-zinc-800 transition dark:text-zinc-200",
                          rowSliceParams &&
                            "hover:bg-slate-50 focus-visible:bg-slate-50 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-zinc-900 dark:hover:bg-zinc-800/60 dark:focus-visible:bg-zinc-800/60 dark:focus-visible:outline-zinc-100"
                        );
                        return (
                          <li key={`${group.path}:${lineNum}:${match.column ?? 0}:${idx}`}>
                            {rowSliceParams ? (
                              <Link
                                className={rowClass}
                                hash={`L${lineNum}`}
                                params={rowSliceParams}
                                search={{ path: group.path }}
                                to="/slices/$account/$slice"
                              >
                                <span className="w-12 shrink-0 select-none text-right tabular-nums text-slate-400 dark:text-zinc-500">
                                  {lineNum}
                                </span>
                                <code className="min-w-0 flex-1 overflow-x-auto whitespace-pre">
                                  {snippet}
                                </code>
                              </Link>
                            ) : (
                              <div className={rowClass}>
                                <span className="w-12 shrink-0 select-none text-right tabular-nums text-slate-400 dark:text-zinc-500">
                                  {lineNum}
                                </span>
                                <code className="min-w-0 flex-1 overflow-x-auto whitespace-pre">
                                  {snippet}
                                </code>
                              </div>
                            )}
                          </li>
                        );
                      })}
                    </ul>
                  </article>
                );
              })}
            </div>
          )}
        </div>
      )}
    </section>
  );
}
