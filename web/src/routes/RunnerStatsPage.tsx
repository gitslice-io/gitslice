import { useQuery } from "@tanstack/react-query";
import { useNavigate, useParams, useSearch } from "@tanstack/react-router";

import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { Breadcrumb, type Crumb } from "../components/Breadcrumb";
import { PageHeader } from "../components/PageHeader";
import { RunnerStatsView, RunnerWindowSwitcher } from "../components/slices/RunnerStatsPanel";
import { RunnerIdChip, RunnerStatusPill } from "../components/slices/RunnerUI";
import { getErrorMessage, SliceLoadingBlock, SliceNotice } from "../components/slices/SlicePageParts";
import { daemonName } from "../lib/runners";
import { runnerStatsQuery, type RunnerStatsWindow } from "../queries/runners";
import type { RunnerStatsSearch } from "./searchSchemas";

export function RunnerStatsPage() {
  const api = useApi();
  const { isLoaded, isSignedIn } = useAppAuth();
  const navigate = useNavigate();
  const params = useParams({ strict: false }) as { daemonId?: string };
  const search = useSearch({ strict: false }) as RunnerStatsSearch;
  const daemonId = params.daemonId ?? "";
  const window: RunnerStatsWindow =
    search.window === "7d" || search.window === "30d" ? search.window : "24h";

  const enabled = Boolean(isLoaded && isSignedIn && daemonId);
  const query = useQuery({
    ...runnerStatsQuery(api, daemonId, window),
    enabled,
    retry: false
  });

  const daemon = query.data?.daemon;
  const titleText = daemon ? daemonName(daemon) : daemonId || "Runner";
  const account = daemon?.account ?? "";

  const crumbs: Crumb[] = [{ label: "Home", to: "/" }];
  if (account) {
    crumbs.push({
      label: `@${account}`,
      params: { account },
      search: { tab: "runners" },
      to: "/accounts/$account"
    });
  }
  crumbs.push({ label: titleText });

  function selectWindow(next: RunnerStatsWindow) {
    void navigate({
      params: { daemonId },
      replace: true,
      search: next === "24h" ? {} : { window: next },
      to: "/runners/$daemonId"
    });
  }

  return (
    <section className="mx-auto w-full max-w-5xl">
      <PageHeader
        breadcrumb={<Breadcrumb items={crumbs} />}
        primaryAction={<RunnerWindowSwitcher onChange={selectWindow} window={window} />}
        title={
          <div className="flex flex-wrap items-center gap-2">
            <h1 className="truncate text-base font-semibold tracking-normal text-zinc-950 sm:text-lg dark:text-zinc-50">
              {titleText}
            </h1>
            {daemon ? <RunnerStatusPill online={daemon.status === "online"} /> : null}
            {daemonId ? <RunnerIdChip id={daemonId} /> : null}
          </div>
        }
      />

      <div className="mt-4">
        {!isLoaded || query.isPending ? (
          <SliceLoadingBlock />
        ) : query.isError ? (
          <SliceNotice title="Could not load runner stats">
            {getErrorMessage(query.error)}
          </SliceNotice>
        ) : (
          <RunnerStatsView data={query.data} window={window} />
        )}
      </div>
    </section>
  );
}
