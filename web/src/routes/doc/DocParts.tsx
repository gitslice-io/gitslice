import { useEffect, useId, useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";

import { ensureCopyCommandListener } from "../../lib/copyCommand";
import {
  docPath,
  getAdjacentDocSections,
  getDocSectionMeta,
  type DocSection,
  type DocSectionMeta
} from "./docData";

export type DocCodeLanguage = "bash" | "yaml" | "json" | "javascript" | "dotenv" | "text";

const LANGUAGE_LABELS: Record<DocCodeLanguage, string> = {
  bash: "sh",
  yaml: "yaml",
  json: "json",
  javascript: "js",
  dotenv: "env",
  text: "text"
};

// Cache highlighted inner <code> HTML across doc route switches so returning to
// a page renders syntax colors synchronously without re-tokenizing.
const highlightCache = new Map<string, string>();

export function extractShikiCodeInnerHtml(shikiHtml: string): string | null {
  const startMatch = /<code[^>]*>/.exec(shikiHtml);
  const endIndex = shikiHtml.lastIndexOf("</code>");
  if (!startMatch || endIndex === -1) {
    return null;
  }
  return shikiHtml.slice(startMatch.index + startMatch[0].length, endIndex);
}

export function CommandBlock({
  children,
  label = "command",
  lang = "bash",
  title
}: {
  children: string;
  label?: string;
  lang?: DocCodeLanguage;
  title?: string;
}) {
  const codeId = useId();
  const cacheKey = `${lang}\0${children}`;
  const [highlighted, setHighlighted] = useState<string | null>(() =>
    lang === "text" ? null : (highlightCache.get(cacheKey) ?? null)
  );

  useEffect(() => {
    ensureCopyCommandListener();
  }, []);

  useEffect(() => {
    if (lang === "text") {
      setHighlighted(null);
      return;
    }
    const cached = highlightCache.get(cacheKey);
    if (cached !== undefined) {
      setHighlighted(cached);
      return;
    }

    let active = true;
    void import("../../components/source/highlight")
      .then(({ highlightToHtml }) => highlightToHtml(children, lang))
      .then((html) => {
        const inner = extractShikiCodeInnerHtml(html);
        if (inner !== null) {
          highlightCache.set(cacheKey, inner);
          if (active) {
            setHighlighted(inner);
          }
        }
      })
      .catch(() => {
        // Keep plain text fallback if highlighting fails to load.
      });

    return () => {
      active = false;
    };
  }, [cacheKey, children, lang]);

  const commandAttrs = {
    command: "--copy",
    commandfor: codeId
  } as Record<string, string>;

  const headerLabel = title ?? (lang !== "text" ? LANGUAGE_LABELS[lang] : undefined);

  return (
    <figure className="doc-code mt-4 overflow-hidden rounded-lg border border-slate-200 bg-slate-50 dark:border-zinc-800 dark:bg-zinc-950">
      <div className="flex items-center justify-between gap-2 border-b border-slate-200/80 bg-white/70 px-3.5 py-1.5 dark:border-zinc-800/90 dark:bg-zinc-900/60">
        <span className="min-w-0 truncate font-mono text-xs text-slate-500 dark:text-zinc-400">
          {headerLabel ?? "plain"}
        </span>
        <span className="doc-copy-wrap relative inline-flex shrink-0 items-center">
          <button
            aria-label={`Copy ${label}`}
            className="doc-copy-button group inline-flex min-h-6 min-w-6 items-center gap-1 rounded px-1.5 py-0.5 text-xs font-medium text-slate-600 transition-[color,background-color] duration-150 hover:bg-slate-200/70 hover:text-zinc-950 focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sky-600 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
            type="button"
            {...commandAttrs}
          >
            <svg
              aria-hidden="true"
              className="h-3.5 w-3.5 group-data-[copied]:hidden"
              fill="none"
              stroke="currentColor"
              strokeLinecap="round"
              strokeLinejoin="round"
              strokeWidth="1.75"
              viewBox="0 0 24 24"
            >
              <rect height="14" rx="2" width="14" x="8" y="8" />
              <path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2" />
            </svg>
            <svg
              aria-hidden="true"
              className="hidden h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400 group-data-[copied]:block"
              fill="none"
              stroke="currentColor"
              strokeLinecap="round"
              strokeLinejoin="round"
              strokeWidth="2"
              viewBox="0 0 24 24"
            >
              <polyline points="20 6 9 17 4 12" />
            </svg>
            <span aria-hidden="true" className="hidden sm:inline group-data-[copied]:hidden">
              Copy
            </span>
            <span aria-hidden="true" className="hidden text-emerald-700 dark:text-emerald-400 sm:group-data-[copied]:inline">
              Copied
            </span>
          </button>
          <span
            className="doc-copy-tip absolute right-0 top-full z-10 mt-1.5 whitespace-nowrap rounded bg-zinc-950 px-2 py-0.5 text-xs font-medium text-white shadow dark:bg-zinc-100 dark:text-zinc-950"
            role="status"
          />
        </span>
      </div>
      <pre
        className="doc-code-pre shiki m-0 overflow-x-auto px-4 py-3 font-mono text-[0.8125rem] leading-6 text-slate-800 dark:text-zinc-200"
        data-language={lang}
        tabIndex={0}
      >
        {highlighted !== null ? (
          <code
            className="block whitespace-pre"
            dangerouslySetInnerHTML={{ __html: highlighted }}
            id={codeId}
          />
        ) : (
          <code className="block whitespace-pre" id={codeId}>
            {children}
          </code>
        )}
      </pre>
    </figure>
  );
}

export function SidebarSectionLink({
  active,
  section
}: {
  active: boolean;
  section: DocSectionMeta;
}) {
  return (
    <Link
      aria-current={active ? "page" : undefined}
      data-doc-active={active ? "true" : undefined}
      className={[
        "-ml-px block border-l-2 py-1.5 pl-3 pr-2.5 text-[0.875rem] leading-5 transition-[color,background-color,border-color] duration-150",
        active
          ? "rounded-r-md border-sky-600 bg-sky-50/90 font-semibold text-sky-950 dark:border-sky-400 dark:bg-sky-950/40 dark:text-sky-100"
          : "border-transparent text-slate-600 hover:border-slate-300 hover:text-zinc-950 dark:text-zinc-400 dark:hover:border-zinc-600 dark:hover:text-zinc-50"
      ].join(" ")}
      to={docPath(section.id)}
    >
      {section.title}
    </Link>
  );
}

export function MobileSectionPill({
  active,
  section
}: {
  active: boolean;
  section: DocSectionMeta;
}) {
  return (
    <Link
      aria-current={active ? "page" : undefined}
      data-doc-active={active ? "true" : undefined}
      className={[
        "block shrink-0 whitespace-nowrap rounded-md border px-3 py-1.5 text-[0.8125rem] font-medium transition-[color,background-color,border-color] duration-150",
        active
          ? "border-zinc-950 bg-zinc-950 text-white dark:border-zinc-100 dark:bg-zinc-100 dark:text-zinc-950"
          : "border-slate-200 bg-white text-slate-700 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
      ].join(" ")}
      to={docPath(section.id)}
    >
      {section.title}
    </Link>
  );
}

export function PageHeader({
  description,
  eyebrow,
  section,
  title
}: {
  description: string;
  eyebrow?: string;
  section?: DocSection;
  title: string;
}) {
  const groupTitle = section ? getDocSectionMeta(section).groupTitle : eyebrow;

  return (
    <header className="border-b border-slate-200 pb-6 dark:border-zinc-800">
      {groupTitle ? (
        <nav
          aria-label="Breadcrumb"
          className="flex items-center gap-2 text-[0.8125rem] font-medium text-slate-500 dark:text-zinc-400"
        >
          <Link className="transition-colors duration-150 hover:text-zinc-950 dark:hover:text-zinc-50" to="/doc">
            Docs
          </Link>
          <span aria-hidden="true" className="text-slate-300 dark:text-zinc-700">
            /
          </span>
          <span className="text-slate-700 dark:text-zinc-300">{groupTitle}</span>
        </nav>
      ) : null}
      <h1 className="mt-2.5 text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50 sm:text-3xl">
        {title}
      </h1>
      <p className="mt-2.5 max-w-[65ch] text-[0.9375rem] leading-7 text-slate-600 dark:text-zinc-400">
        {description}
      </p>
    </header>
  );
}

export const inlineCode =
  "rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[0.8125rem] text-zinc-900 [overflow-wrap:anywhere] dark:bg-zinc-800/90 dark:text-zinc-200";

export function InlineCode({ children }: { children: string }) {
  return <code className={inlineCode}>{children}</code>;
}

export const docTextLinkClass =
  "font-medium text-zinc-950 underline decoration-slate-300 underline-offset-4 transition-[color,text-decoration-color] duration-150 hover:decoration-zinc-950 dark:text-zinc-50 dark:decoration-zinc-600 dark:hover:decoration-zinc-50";

export function DocSectionCard({
  children,
  id,
  title
}: {
  children: ReactNode;
  id?: string;
  title: string;
}) {
  return (
    <section
      className="doc-section mt-9 scroll-mt-20 border-t border-slate-200/80 pt-8 outline-none first-of-type:mt-8 first-of-type:border-t-0 first-of-type:pt-0 dark:border-zinc-800/80"
      id={id}
      tabIndex={id ? -1 : undefined}
    >
      <div className="group flex items-baseline gap-2">
        <h2 className="text-lg font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {title}
        </h2>
        {id ? (
          <a
            aria-label={`Link to ${title}`}
            className="text-sm font-normal text-slate-400 opacity-0 transition-opacity duration-150 hover:text-sky-600 focus-visible:opacity-100 group-hover:opacity-100 dark:text-zinc-500 dark:hover:text-sky-400"
            href={`#${id}`}
          >
            #
          </a>
        ) : null}
      </div>
      <div className="mt-3.5 min-w-0 space-y-3.5 text-[0.9375rem] leading-7 text-slate-700 [overflow-wrap:break-word] dark:text-zinc-300">
        {children}
      </div>
    </section>
  );
}

export function BulletPoint({
  children,
  label
}: {
  children: ReactNode;
  label: ReactNode;
}) {
  return (
    <li className="leading-7">
      <span className="font-semibold text-zinc-950 dark:text-zinc-50">{label}</span> {children}
    </li>
  );
}

export function DocLink({
  children,
  section
}: {
  children: ReactNode;
  section: DocSection;
}) {
  return (
    <Link className={docTextLinkClass} to={docPath(section)}>
      {children}
    </Link>
  );
}

export function DocTable({
  ariaLabel,
  firstColMono = false,
  head,
  rows
}: {
  ariaLabel: string;
  firstColMono?: boolean;
  head: ReadonlyArray<string>;
  rows: ReadonlyArray<ReadonlyArray<ReactNode>>;
}) {
  return (
    <div
      aria-label={ariaLabel}
      className="mt-4 overflow-x-auto rounded-lg border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900"
      role="region"
      tabIndex={0}
    >
      <table className="min-w-full divide-y divide-slate-200 text-left text-sm dark:divide-zinc-800">
        <thead className="bg-slate-50 text-[0.8125rem] font-semibold text-slate-700 dark:bg-zinc-950 dark:text-zinc-300">
          <tr>
            {head.map((col) => (
              <th className="px-4 py-2.5" key={col} scope="col">
                {col}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-slate-100 dark:divide-zinc-800/80">
          {rows.map((cells, index) => {
            const first = cells[0];
            return (
              <tr key={typeof first === "string" ? first : index}>
                {cells.map((cell, colIndex) => (
                  <td
                    className={
                      colIndex === 0
                        ? firstColMono
                          ? "min-w-[8.5rem] max-w-[18rem] px-4 py-3 align-top font-mono text-[0.8125rem] font-medium leading-6 text-zinc-950 [overflow-wrap:anywhere] dark:text-zinc-50"
                          : "min-w-[8.5rem] max-w-[16rem] px-4 py-3 align-top font-medium leading-6 text-zinc-950 [overflow-wrap:break-word] dark:text-zinc-50"
                        : "px-4 py-3 align-top leading-6 text-slate-600 dark:text-zinc-400"
                    }
                    key={colIndex}
                  >
                    {cell}
                  </td>
                ))}
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export function NextDocCard({
  description,
  section,
  title
}: {
  description: string;
  section: DocSection;
  title: string;
}) {
  return (
    <Link
      className="block rounded-lg border border-slate-200 bg-white p-4 transition-[background-color,border-color] duration-150 hover:border-slate-300 hover:bg-slate-50 dark:border-zinc-800 dark:bg-zinc-900 dark:hover:border-zinc-700 dark:hover:bg-zinc-900/80"
      to={docPath(section)}
    >
      <h2 className="text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">{title}</h2>
      <p className="mt-1.5 text-sm leading-6 text-slate-600 dark:text-zinc-400">{description}</p>
    </Link>
  );
}

export function DocPager({ section }: { section: DocSection }) {
  const { prev, next } = getAdjacentDocSections(section);
  if (!prev && !next) {
    return null;
  }

  return (
    <nav
      aria-label="Documentation pagination"
      className="mt-12 grid gap-3 border-t border-slate-200 pt-6 sm:grid-cols-2 dark:border-zinc-800"
    >
      {prev ? (
        <Link
          className="group flex flex-col rounded-lg border border-slate-200 bg-white px-4 py-3.5 text-left transition-[border-color,background-color] duration-150 hover:border-slate-300 hover:bg-slate-50 dark:border-zinc-800 dark:bg-zinc-900 dark:hover:border-zinc-700 dark:hover:bg-zinc-900/80"
          to={docPath(prev.id)}
        >
          <span className="text-[0.8125rem] text-slate-500 dark:text-zinc-400">
            ← Previous · {prev.groupTitle}
          </span>
          <span className="mt-1 text-[0.9375rem] font-semibold text-zinc-950 group-hover:text-sky-700 dark:text-zinc-50 dark:group-hover:text-sky-300">
            {prev.title}
          </span>
        </Link>
      ) : (
        <div />
      )}
      {next ? (
        <Link
          className="group flex flex-col rounded-lg border border-slate-200 bg-white px-4 py-3.5 text-right transition-[border-color,background-color] duration-150 hover:border-slate-300 hover:bg-slate-50 dark:border-zinc-800 dark:bg-zinc-900 dark:hover:border-zinc-700 dark:hover:bg-zinc-900/80"
          to={docPath(next.id)}
        >
          <span className="text-[0.8125rem] text-slate-500 dark:text-zinc-400">
            {next.groupTitle} · Next →
          </span>
          <span className="mt-1 text-[0.9375rem] font-semibold text-zinc-950 group-hover:text-sky-700 dark:text-zinc-50 dark:group-hover:text-sky-300">
            {next.title}
          </span>
        </Link>
      ) : null}
    </nav>
  );
}
