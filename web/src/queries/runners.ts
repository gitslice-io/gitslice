import { queryOptions } from "@tanstack/react-query";

import type { AgentDaemon, GetDaemonStatsResponse, SliceRef } from "../api/types";
import type { ApiClient } from "../api/useApi";

// Agent daemons. The cache holds the arrays, not the wire-level responses;
// every setQueryData goes through these keys so the shape written is the shape
// read.
export const runnersKey = ["runners"] as const;

export function runnersQuery(api: Pick<ApiClient, "listRunners">) {
  return queryOptions({
    queryKey: runnersKey,
    queryFn: async (): Promise<AgentDaemon[]> => (await api.listRunners({})).daemons ?? []
  });
}

// The daemons that can run a slice's checks, for its settings page; under
// the daemons' prefix, so a change to daemons refreshes it too.
export function sliceRunnersQuery(api: Pick<ApiClient, "listRunners">, slice: SliceRef) {
  return queryOptions({
    queryKey: [...runnersKey, "forSlice", slice.account ?? "", slice.slice ?? ""] as const,
    queryFn: async (): Promise<AgentDaemon[]> => (await api.listRunners({ forSlice: slice })).daemons ?? []
  });
}

export type RunnerStatsWindow = "24h" | "7d" | "30d";

export function runnerStatsQuery(
  api: Pick<ApiClient, "getRunnerStats">,
  daemonId: string,
  window: RunnerStatsWindow
) {
  return queryOptions({
    queryKey: [...runnersKey, "stats", daemonId, window] as const,
    queryFn: async (): Promise<GetDaemonStatsResponse> =>
      api.getRunnerStats({ daemonId, window })
  });
}
