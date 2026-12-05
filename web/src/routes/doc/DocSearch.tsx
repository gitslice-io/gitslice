import { useId, useMemo, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";

import { docPath, docSections, type DocSection } from "./docData";

interface DocSearchItem {
  anchor?: string;
  id: string;
  kind: "Page" | "Section" | "CLI" | "Config";
  section: DocSection;
  sectionTitle: string;
  snippet: string;
  text: string;
  title: string;
}

function buildCoreIndex(): DocSearchItem[] {
  const items: DocSearchItem[] = [];
  for (const page of docSections) {
    items.push({
      id: `page:${page.id}`,
      kind: "Page",
      section: page.id,
      sectionTitle: page.groupTitle,
      snippet: page.description,
      text: `${page.title} ${page.description} ${page.groupTitle}`.toLowerCase(),
      title: page.title
    });
    for (const toc of page.toc) {
      items.push({
        anchor: toc.id,
        id: `toc:${page.id}#${toc.id}`,
        kind: "Section",
        section: page.id,
        sectionTitle: page.title,
        snippet: page.title,
        text: `${toc.title} ${page.title} ${toc.id}`.toLowerCase(),
        title: toc.title
      });
    }
  }
  return items;
}

const CORE_INDEX: DocSearchItem[] = buildCoreIndex();

let extendedIndexPromise: Promise<DocSearchItem[]> | null = null;

function loadExtendedIndex(): Promise<DocSearchItem[]> {
  if (!extendedIndexPromise) {
    extendedIndexPromise = Promise.all([
      import("./cliReferenceData"),
      import("./configReferenceData.generated")
    ]).then(([cliMod, cfgMod]) => {
      const extra: DocSearchItem[] = [];
      for (const group of cliMod.commandGroups) {
        for (const [command, description] of group.commands) {
          extra.push({
            anchor: group.id,
            id: `cli:${group.id}:${command}`,
            kind: "CLI",
            section: "cli",
            sectionTitle: `CLI · ${group.title}`,
            snippet: description,
            text: `${command} ${description} ${group.title}`.toLowerCase(),
            title: command
          });
        }
      }
      for (const file of cfgMod.generatedConfigFiles) {
        const rootFields = file.objects[0]?.fields ?? [];
        for (const field of rootFields) {
          extra.push({
            anchor: file.slug,
            id: `cfg:${file.slug}:${field.key}`,
            kind: "Config",
            section: "config",
            sectionTitle: file.title,
            snippet: field.description,
            text: `${file.title} ${field.key} ${field.description}`.toLowerCase(),
            title: `${file.slug}: ${field.key}`
          });
        }
      }
      return extra;
    });
  }
  return extendedIndexPromise;
}

function scoreMatch(item: DocSearchItem, tokens: string[]): number {
  for (const token of tokens) {
    if (!item.text.includes(token)) {
      return 0;
    }
  }
  const titleLower = item.title.toLowerCase();
  let score = item.kind === "Page" ? 40 : item.kind === "Section" ? 30 : 20;
  for (const token of tokens) {
    if (titleLower === token) {
      score += 50;
    } else if (titleLower.startsWith(token)) {
      score += 25;
    } else if (titleLower.includes(token)) {
      score += 12;
    }
  }
  return score;
}

export function DocSearch() {
  const inputId = useId();
  const [query, setQuery] = useState("");
  const [extendedItems, setExtendedItems] = useState<DocSearchItem[]>([]);
  const firstResultRef = useRef<HTMLAnchorElement>(null);

  const ensureExtendedLoaded = () => {
    if (extendedItems.length > 0) {
      return;
    }
    void loadExtendedIndex()
      .then((items) => setExtendedItems(items))
      .catch(() => {
        // Core index remains usable even if chunk fails to load.
      });
  };

  const results = useMemo(() => {
    const trimmed = query.trim().toLowerCase();
    if (!trimmed) {
      return [];
    }
    const tokens = trimmed.split(/\s+/).filter(Boolean);
    const corpus = extendedItems.length > 0 ? [...CORE_INDEX, ...extendedItems] : CORE_INDEX;
    const scored: Array<{ item: DocSearchItem; score: number }> = [];
    for (const item of corpus) {
      const score = scoreMatch(item, tokens);
      if (score > 0) {
        scored.push({ item, score });
      }
    }
    scored.sort((a, b) => b.score - a.score);
    return scored.slice(0, 8).map((entry) => entry.item);
  }, [extendedItems, query]);

  const hasQuery = query.trim().length > 0;

  return (
    <div className="mb-4" role="search">
      <label className="sr-only" htmlFor={inputId}>
        Filter documentation
      </label>
      <div className="relative">
        <svg
          aria-hidden="true"
          className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400 dark:text-zinc-500"
          fill="none"
          stroke="currentColor"
          strokeLinecap="round"
          strokeLinejoin="round"
          strokeWidth="2"
          viewBox="0 0 24 24"
        >
          <circle cx="11" cy="11" r="8" />
          <path d="m21 21-4.3-4.3" />
        </svg>
        <input
          autoComplete="off"
          className="w-full rounded-md border border-slate-200 bg-white py-1.5 pl-8 pr-7 text-[0.8125rem] text-zinc-900 placeholder:text-slate-400 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-sky-600 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-100 dark:placeholder:text-zinc-500 dark:focus-visible:outline-sky-400"
          id={inputId}
          onChange={(event) => {
            ensureExtendedLoaded();
            setQuery(event.target.value);
          }}
          onFocus={ensureExtendedLoaded}
          onKeyDown={(event) => {
            if (event.key === "Escape") {
              setQuery("");
              return;
            }
            if (event.key === "Enter") {
              if (event.nativeEvent.isComposing || event.keyCode === 229) {
                return;
              }
              if (firstResultRef.current) {
                event.preventDefault();
                firstResultRef.current.click();
              }
            }
          }}
          placeholder="Filter docs, CLI, config…"
          spellCheck={false}
          type="search"
          value={query}
        />
        {hasQuery ? (
          <button
            aria-label="Clear documentation filter"
            className="absolute right-1.5 top-1/2 inline-flex h-5 w-5 -translate-y-1/2 items-center justify-center rounded text-slate-400 hover:bg-slate-100 hover:text-zinc-900 focus-visible:outline focus-visible:outline-2 focus-visible:outline-sky-600 dark:text-zinc-500 dark:hover:bg-zinc-800 dark:hover:text-zinc-100"
            onClick={() => setQuery("")}
            type="button"
          >
            <svg
              aria-hidden="true"
              className="h-3.5 w-3.5"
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
        ) : null}
      </div>

      {hasQuery ? (
        <div className="mt-2 rounded-lg border border-slate-200 bg-white shadow-sm dark:border-zinc-800 dark:bg-zinc-900">
          <p className="sr-only" role="status">
            {results.length === 0
              ? "No documentation matches found."
              : `${results.length} documentation ${results.length === 1 ? "match" : "matches"} found.`}
          </p>
          {results.length === 0 ? (
            <p className="px-3 py-2.5 text-xs text-slate-500 dark:text-zinc-400">
              No matching pages, commands, or config keys.
            </p>
          ) : (
            <ul className="divide-y divide-slate-100 dark:divide-zinc-800/80">
              {results.map((item, index) => (
                <li key={item.id}>
                  <Link
                    className="block px-3 py-2 text-left transition-colors hover:bg-slate-50 focus-visible:bg-slate-50 focus-visible:outline-none dark:hover:bg-zinc-800/70 dark:focus-visible:bg-zinc-800/70"
                    hash={item.anchor}
                    onClick={() => setQuery("")}
                    ref={index === 0 ? firstResultRef : undefined}
                    to={docPath(item.section)}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="min-w-0 truncate text-xs font-semibold text-zinc-950 dark:text-zinc-50">
                        {item.title}
                      </span>
                      <span className="shrink-0 rounded bg-slate-100 px-1.5 py-0.5 text-[0.6875rem] font-medium text-slate-600 dark:bg-zinc-800 dark:text-zinc-400">
                        {item.kind}
                      </span>
                    </div>
                    <p className="mt-0.5 truncate text-[0.75rem] text-slate-500 dark:text-zinc-400">
                      {item.kind === "Page" ? item.snippet : `${item.sectionTitle} · ${item.snippet}`}
                    </p>
                  </Link>
                </li>
              ))}
            </ul>
          )}
        </div>
      ) : null}
    </div>
  );
}
