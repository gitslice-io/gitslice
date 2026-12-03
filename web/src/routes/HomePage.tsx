import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect } from "react";

import { accountHomeIsProfile, kindLabel } from "../lib/accounts";
import { PageHeader } from "../components/PageHeader";
import { LazyStarterCard } from "../components/slices/LazyStarterCard";
import { PendingClaims } from "../components/slices/PendingClaims";
import { PendingInvitations } from "../components/slices/PendingInvitations";
import { SlicesList } from "../components/slices/SlicesList";
import { SharedSlices } from "../components/slices/SharedSlices";
import { useSelection } from "../state/selection";

export function HomePage() {
  const navigate = useNavigate();
  const { activeAccount, activeMembership } = useSelection();
  const personal = (activeMembership?.kind ?? "personal") === "personal";
  // An organization's or agent's Home is its profile page, so each account has
  // one page (old links and the Home button land there too).
  const showProfile = Boolean(activeAccount) && accountHomeIsProfile(activeMembership?.kind ?? "personal");
  useEffect(() => {
    if (showProfile) {
      void navigate({ to: "/accounts/$account", params: { account: activeAccount }, replace: true });
    }
  }, [showProfile, activeAccount, navigate]);

  if (showProfile) {
    return null;
  }

  const quickActionClass =
    "rounded-md border border-slate-200 bg-white px-2.5 py-1.5 text-xs font-medium text-slate-700 transition hover:border-slate-300 hover:bg-slate-50 hover:text-zinc-950 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:border-zinc-700 dark:hover:bg-zinc-800 dark:hover:text-zinc-50";

  return (
    <section className="mx-auto w-full min-w-0 max-w-[100rem]">
      <PageHeader
        primaryAction={
          personal && activeAccount ? (
            <Link
              className={quickActionClass}
              params={{ account: activeAccount }}
              to="/accounts/$account"
            >
              Manage account
            </Link>
          ) : undefined
        }
        title={
          <h1 className="truncate text-base font-semibold tracking-normal text-zinc-950 dark:text-zinc-50 sm:text-lg">
            {personal || !activeAccount ? "Home" : `${activeAccount} · ${kindLabel(activeMembership?.kind ?? "")}`}
          </h1>
        }
      />
      <div className="mt-2 grid grid-cols-[minmax(0,1fr)] gap-8">
        <PendingInvitations />
        {personal ? <PendingClaims /> : null}
        <SlicesList />
        {personal ? <SharedSlices /> : null}
        {personal ? <LazyStarterCard /> : null}
      </div>
    </section>
  );
}
