import { Link, useNavigate, useRouterState } from "@tanstack/react-router";
import { useEffect, useId, useRef, useState, type FormEvent } from "react";

import { cn } from "../lib/cn";
import { validateSearchPageSearch, type SearchPageSearch } from "../lib/searchQuery";

interface ContextualScope {
  slice?: string;
  account?: string;
  placeholder: string;
}

export function deriveSearchScope(pathname: string, currentSearch?: SearchPageSearch): ContextualScope {
  if (pathname === "/search" && currentSearch) {
    if (currentSearch.slice) {
      return {
        slice: currentSearch.slice,
        placeholder: `Search ${currentSearch.slice}…`
      };
    }
    if (currentSearch.account) {
      return {
        account: currentSearch.account,
        placeholder: `Search @${currentSearch.account}…`
      };
    }
    return { placeholder: "Search code…" };
  }

  const sliceMatch = /^\/slices\/([^/]+)\/([^/]+)/.exec(pathname);
  if (sliceMatch && sliceMatch[1] !== "new") {
    const account = decodeURIComponent(sliceMatch[1]);
    const slice = decodeURIComponent(sliceMatch[2]);
    return {
      slice: `${account}:${slice}`,
      placeholder: `Search ${account}:${slice}…`
    };
  }

  const accountMatch = /^\/accounts\/([^/]+)/.exec(pathname);
  if (accountMatch) {
    const account = decodeURIComponent(accountMatch[1]);
    return {
      account,
      placeholder: `Search @${account}…`
    };
  }

  return { placeholder: "Search code…" };
}

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
    return true;
  }
  return target.isContentEditable;
}

function SearchIcon({ className }: { className?: string }) {
  return (
    <svg
      aria-hidden="true"
      className={cn("size-4 shrink-0", className)}
      fill="none"
      stroke="currentColor"
      strokeLinecap="round"
      strokeLinejoin="round"
      strokeWidth={1.8}
      viewBox="0 0 24 24"
    >
      <circle cx="11" cy="11" r="7" />
      <path d="m20 20-3.5-3.5" />
    </svg>
  );
}

export function TopBarSearch({ pathname }: { pathname: string }) {
  const inputId = useId();
  const inputRef = useRef<HTMLInputElement>(null);
  const navigate = useNavigate();
  const rawSearch = useRouterState({
    select: (state) => state.location.search as Record<string, unknown> | undefined
  });
  const currentSearch =
    pathname === "/search" && rawSearch && typeof rawSearch === "object"
      ? validateSearchPageSearch(rawSearch)
      : undefined;

  const scope = deriveSearchScope(pathname, currentSearch);
  const [value, setValue] = useState(currentSearch?.q ?? "");
  const [focused, setFocused] = useState(false);

  // Keep the bar synchronized when navigating to/from /search or editing filters on /search.
  useEffect(() => {
    if (pathname === "/search") {
      setValue(currentSearch?.q ?? "");
    }
  }, [pathname, currentSearch?.q]);

  // Press "/" or Cmd/Ctrl+K outside editable fields to focus code search.
  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if (event.isComposing || event.keyCode === 229) {
        return;
      }
      const isCmdK = (event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k";
      const isSlash = event.key === "/" && !event.metaKey && !event.ctrlKey && !event.altKey;
      if (!isCmdK && !isSlash) {
        return;
      }
      if (isSlash && isEditableElement(event.target)) {
        return;
      }
      const input = inputRef.current;
      if (!input || input.offsetParent === null) {
        return;
      }
      event.preventDefault();
      input.focus();
      input.select();
    }
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  function buildSearchParams(qText: string): SearchPageSearch {
    const trimmed = qText.trim();
    const preserved = pathname === "/search" ? currentSearch : undefined;
    return {
      ...(trimmed ? { q: trimmed } : {}),
      ...(scope.slice ? { slice: scope.slice } : {}),
      ...(!scope.slice && scope.account ? { account: scope.account } : {}),
      ...(preserved?.path ? { path: preserved.path } : {}),
      ...(preserved?.glob ? { glob: preserved.glob } : {}),
      ...(preserved?.regex ? { regex: true as const } : {}),
      ...(preserved?.case ? { case: true as const } : {}),
      ...(preserved?.ignored ? { ignored: true as const } : {})
    };
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    void navigate({
      to: "/search",
      search: buildSearchParams(value)
    });
  }

  const isSearchActive = pathname === "/search";
  const mobileSearchParams: SearchPageSearch = {
    ...(scope.slice ? { slice: scope.slice } : {}),
    ...(!scope.slice && scope.account ? { account: scope.account } : {})
  };

  return (
    <>
      <Link
        aria-current={isSearchActive ? "page" : undefined}
        aria-label="Search code"
        className={cn(
          "inline-flex min-h-9 min-w-9 items-center justify-center rounded-md px-2 py-1.5 text-slate-600 transition hover:bg-slate-100 hover:text-zinc-950 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-zinc-900 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50 dark:focus-visible:outline-zinc-100 sm:hidden",
          isSearchActive &&
            "bg-zinc-950 text-white hover:bg-zinc-950 hover:text-white dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white dark:hover:text-zinc-950"
        )}
        search={mobileSearchParams}
        to="/search"
      >
        <SearchIcon />
      </Link>
      <div className="hidden min-w-0 sm:block sm:w-48 md:w-64 lg:w-80" role="search">
        <form
          action="/search"
          className="group relative flex items-center"
          method="GET"
          onSubmit={handleSubmit}
        >
          <label className="sr-only" htmlFor={inputId}>
            Search code
          </label>
          {scope.slice ? <input name="slice" type="hidden" value={scope.slice} /> : null}
          {!scope.slice && scope.account ? <input name="account" type="hidden" value={scope.account} /> : null}
          <button
            aria-label="Search code"
            className="absolute left-1 inline-flex size-7 items-center justify-center rounded text-slate-400 transition hover:text-zinc-700 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-zinc-900 dark:text-zinc-500 dark:hover:text-zinc-200 dark:focus-visible:outline-zinc-100"
            type="submit"
          >
            <SearchIcon />
          </button>
          <input
            autoCapitalize="none"
            autoComplete="off"
            autoCorrect="off"
            className="min-h-9 w-full rounded-md border border-slate-200 bg-slate-50/80 py-1.5 pl-8 pr-8 text-base text-zinc-950 placeholder:text-slate-400 transition focus:border-zinc-400 focus:bg-white focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-900/15 dark:border-zinc-800 dark:bg-zinc-900/80 dark:text-zinc-100 dark:placeholder:text-zinc-500 dark:focus:border-zinc-600 dark:focus:bg-zinc-900 dark:focus-visible:ring-zinc-100/15 sm:text-sm"
            enterKeyHint="search"
            id={inputId}
            name="q"
            onBlur={() => setFocused(false)}
            onChange={(event) => setValue(event.target.value)}
            onFocus={() => setFocused(true)}
            placeholder={scope.placeholder}
            ref={inputRef}
            spellCheck={false}
            type="search"
            value={value}
          />
          {!focused && value === "" ? (
            <kbd
              aria-hidden="true"
              className="pointer-events-none absolute right-2 hidden rounded border border-slate-200 bg-white px-1.5 py-0.5 font-mono text-[11px] leading-none text-slate-400 dark:border-zinc-700 dark:bg-zinc-800 dark:text-zinc-400 md:inline-flex"
            >
              /
            </kbd>
          ) : null}
        </form>
      </div>
    </>
  );
}
