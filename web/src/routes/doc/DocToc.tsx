import { useEffect, useRef } from "react";

import type { DocTocItem } from "./docData";

function supportsScrollTargetGroup(): boolean {
  return (
    typeof CSS !== "undefined" &&
    typeof CSS.supports === "function" &&
    CSS.supports("scroll-target-group: auto")
  );
}

export function DocToc({
  containerRef,
  items,
  sectionKey
}: {
  containerRef: React.RefObject<HTMLElement | null>;
  items: DocTocItem[];
  sectionKey: string;
}) {
  const navRef = useRef<HTMLElement>(null);

  useEffect(() => {
    const nav = navRef.current;
    if (!nav || items.length === 0) {
      return;
    }

    const links = Array.from(nav.querySelectorAll<HTMLAnchorElement>("a[href^='#']"));
    if (links.length === 0) {
      return;
    }

    if (supportsScrollTargetGroup()) {
      const syncAriaCurrent = () => {
        const currentLink = nav.querySelector<HTMLAnchorElement>("a:target-current");
        for (const link of links) {
          if (link === currentLink) {
            link.setAttribute("aria-current", "true");
          } else {
            link.removeAttribute("aria-current");
          }
        }
      };
      syncAriaCurrent();
      document.addEventListener("scrollend", syncAriaCurrent);
      return () => {
        document.removeEventListener("scrollend", syncAriaCurrent);
      };
    }

    if (typeof IntersectionObserver === "undefined") {
      return;
    }

    const setActiveId = (activeId: string) => {
      for (const link of links) {
        const isActive = link.getAttribute("href") === `#${activeId}`;
        link.classList.toggle("target-current", isActive);
        if (isActive) {
          link.setAttribute("aria-current", "true");
        } else {
          link.removeAttribute("aria-current");
        }
      }
    };

    let observer: IntersectionObserver | null = null;
    let mutationObserver: MutationObserver | null = null;

    const attach = (): boolean => {
      const targets = items
        .map((item) => document.getElementById(item.id))
        .filter((el): el is HTMLElement => el !== null);

      if (targets.length === 0) {
        return false;
      }

      observer?.disconnect();
      setActiveId(targets[0].id);

      observer = new IntersectionObserver(
        (entries) => {
          const visible = entries.filter((entry) => entry.isIntersecting);
          if (visible.length === 0) {
            return;
          }
          visible.sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
          const topId = visible[0].target.getAttribute("id");
          if (topId) {
            setActiveId(topId);
          }
        },
        { rootMargin: "-12% 0px -68% 0px", threshold: 0 }
      );

      for (const target of targets) {
        observer.observe(target);
      }

      return targets.length === items.length;
    };

    if (!attach() && containerRef.current && typeof MutationObserver !== "undefined") {
      mutationObserver = new MutationObserver(() => {
        if (attach()) {
          mutationObserver?.disconnect();
        }
      });
      mutationObserver.observe(containerRef.current, { childList: true, subtree: true });
    }

    return () => {
      observer?.disconnect();
      mutationObserver?.disconnect();
    };
  }, [containerRef, items, sectionKey]);

  if (items.length === 0) {
    return null;
  }

  return (
    <aside className="hidden xl:block xl:sticky xl:top-6 xl:self-start xl:max-h-[calc(100dvh-3rem)] xl:overflow-y-auto">
      <p className="text-[0.8125rem] font-semibold text-zinc-950 dark:text-zinc-100">
        On this page
      </p>
      <nav
        aria-label="On this page"
        className="doc-toc-nav mt-3 border-l border-slate-200 dark:border-zinc-800"
        ref={navRef}
      >
        <ul className="space-y-1">
          {items.map((item) => (
            <li key={item.id}>
              <a
                className={[
                  "doc-toc-link -ml-px block border-l-2 border-transparent py-1 text-[0.8125rem] leading-5 text-slate-600 transition-[color,border-color] duration-150 hover:border-slate-300 hover:text-zinc-950 dark:text-zinc-400 dark:hover:border-zinc-600 dark:hover:text-zinc-50",
                  item.depth === 3 ? "pl-6" : "pl-3"
                ].join(" ")}
                href={`#${item.id}`}
              >
                {item.title}
              </a>
            </li>
          ))}
        </ul>
      </nav>
    </aside>
  );
}

export function MobileDocToc({ items }: { items: DocTocItem[] }) {
  if (items.length === 0) {
    return null;
  }

  return (
    <details className="readiness-details mb-6 rounded-md border border-slate-200 bg-white dark:border-zinc-800 dark:bg-zinc-900 xl:hidden">
      <summary className="flex cursor-pointer items-center justify-between px-4 py-2.5 text-[0.8125rem] font-medium text-zinc-950 select-none dark:text-zinc-100">
        <span>On this page</span>
        <svg
          aria-hidden="true"
          className="readiness-chevron h-4 w-4 text-slate-500 dark:text-zinc-400"
          fill="none"
          stroke="currentColor"
          strokeLinecap="round"
          strokeLinejoin="round"
          strokeWidth="1.75"
          viewBox="0 0 24 24"
        >
          <polyline points="9 18 15 12 9 6" />
        </svg>
      </summary>
      <nav aria-label="On this page (mobile)" className="border-t border-slate-200 px-4 py-3 dark:border-zinc-800">
        <ul className="space-y-1.5">
          {items.map((item) => (
            <li key={item.id}>
              <a
                className={[
                  "block text-[0.8125rem] leading-5 text-slate-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-50",
                  item.depth === 3 ? "pl-3" : ""
                ].join(" ")}
                href={`#${item.id}`}
              >
                {item.title}
              </a>
            </li>
          ))}
        </ul>
      </nav>
    </details>
  );
}
