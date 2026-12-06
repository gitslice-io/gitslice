import { Suspense, lazy, useEffect, useRef, type ComponentType } from "react";
import { useParams } from "@tanstack/react-router";

import {
  type DocParams,
  type DocSection,
  docNavGroups,
  docSections,
  getDocSectionMeta,
  normalizeSection
} from "./doc/docData";
import { DocPager, MobileSectionPill, SidebarSectionLink } from "./doc/DocParts";
import { DocSearch } from "./doc/DocSearch";
import { DocToc, MobileDocToc } from "./doc/DocToc";

const lazyDocSections: Record<DocSection, ComponentType> = {
  start: lazy(() => import("./doc/StartHereDoc").then((m) => ({ default: m.StartHereDoc }))),
  concepts: lazy(() => import("./doc/ConceptsDoc").then((m) => ({ default: m.ConceptsDoc }))),
  agents: lazy(() => import("./doc/AgentsDoc").then((m) => ({ default: m.AgentsDoc }))),
  lazy: lazy(() => import("./doc/LazyWorkspacesDoc").then((m) => ({ default: m.LazyWorkspacesDoc }))),
  automations: lazy(() => import("./doc/AutomationsDoc").then((m) => ({ default: m.AutomationsDoc }))),
  runners: lazy(() => import("./doc/RunnersDoc").then((m) => ({ default: m.RunnersDoc }))),
  secrets: lazy(() => import("./doc/SecretsDoc").then((m) => ({ default: m.SecretsDoc }))),
  mirrors: lazy(() => import("./doc/MirrorsDoc").then((m) => ({ default: m.MirrorsDoc }))),
  "git-users": lazy(() => import("./doc/GitUsersDoc").then((m) => ({ default: m.GitUsersDoc }))),
  "vs-worktrees": lazy(() => import("./doc/VsWorktreesDoc").then((m) => ({ default: m.VsWorktreesDoc }))),
  config: lazy(() => import("./doc/ConfigReferenceDoc").then((m) => ({ default: m.ConfigReferenceDoc }))),
  cli: lazy(() => import("./doc/CliReferenceDoc").then((m) => ({ default: m.CliReferenceDoc })))
};

export function DocPage() {
  const params = useParams({ strict: false }) as DocParams;
  const section = normalizeSection(params.section);
  const meta = getDocSectionMeta(section);
  const ActiveSection = lazyDocSections[section];
  const mobileNavRef = useRef<HTMLElement>(null);
  const articleRef = useRef<HTMLElement>(null);

  // Keep the active section pill visible in the mobile horizontal nav strip.
  useEffect(() => {
    const frame = window.requestAnimationFrame(() => {
      const nav = mobileNavRef.current;
      if (!nav || nav.scrollWidth <= nav.clientWidth) {
        return;
      }
      const active = nav.querySelector<HTMLElement>('[data-doc-active="true"]');
      if (!active) {
        return;
      }
      const navRect = nav.getBoundingClientRect();
      const activeRect = active.getBoundingClientRect();
      const delta = activeRect.left - navRect.left - (navRect.width - activeRect.width) / 2;
      nav.scrollLeft = Math.max(0, nav.scrollLeft + delta);
    });
    return () => window.cancelAnimationFrame(frame);
  }, [section]);

  return (
    <section className="mx-auto grid w-full max-w-[92rem] grid-cols-1 gap-8 lg:grid-cols-[14.5rem_minmax(0,1fr)] xl:grid-cols-[14.5rem_minmax(0,1fr)_13.5rem] xl:gap-10">
      <aside className="min-w-0 lg:sticky lg:top-6 lg:self-start lg:max-h-[calc(100dvh-3rem)] lg:overflow-y-auto lg:pr-2">
        <DocSearch />
        <nav
          aria-label="Documentation sections"
          className="-mx-2 flex flex-nowrap gap-2 overflow-x-auto px-2 pb-1 lg:hidden"
          ref={mobileNavRef}
        >
          {docSections.map((item) => (
            <MobileSectionPill active={section === item.id} key={item.id} section={item} />
          ))}
        </nav>

        <nav aria-label="Documentation sidebar" className="hidden space-y-6 lg:block">
          {docNavGroups.map((group) => (
            <div key={group.id}>
              <p className="text-[0.8125rem] font-semibold text-zinc-950 dark:text-zinc-100">
                {group.title}
              </p>
              <ul className="mt-2 space-y-0.5 border-l border-slate-200 dark:border-zinc-800">
                {group.sections.map((item) => (
                  <li key={item.id}>
                    <SidebarSectionLink active={section === item.id} section={item} />
                  </li>
                ))}
              </ul>
            </div>
          ))}
        </nav>
      </aside>

      <article className="min-w-0 w-full max-w-3xl" ref={articleRef}>
        <MobileDocToc items={meta.toc} />
        <Suspense fallback={<div aria-hidden className="min-h-32" />}>
          <ActiveSection />
        </Suspense>
        <DocPager section={section} />
      </article>

      <DocToc containerRef={articleRef} items={meta.toc} sectionKey={section} />
    </section>
  );
}
