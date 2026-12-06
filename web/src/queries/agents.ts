import { queryOptions } from "@tanstack/react-query";

import type { AgentDaemon, GetDaemonStatsResponse, SliceRef } from "../api/types";
import type { ApiClient } from "../api/useApi";

// Agent daemons. The cache holds the arrays, not the wire-level responses;
// every setQueryData goes through these keys so the shape written is the shape
// read.
export const agentDaemonsKey = ["agentDaemons"] as const;

export function agentDaemonsQuery(api: Pick<ApiClient, "listDaemons">) {
  return queryOptions({
    queryKey: agentDaemonsKey,
    queryFn: async (): Promise<AgentDaemon[]> => (await api.listDaemons({})).daemons ?? []
  });
}

// The daemons that can run a slice's checks, for its settings page; under
// the daemons' prefix, so a change to daemons refreshes it too.
export function sliceDaemonsQuery(api: Pick<ApiClient, "listDaemons">, slice: SliceRef) {
  return queryOptions({
    queryKey: [...agentDaemonsKey, "forSlice", slice.account ?? "", slice.slice ?? ""] as const,
    queryFn: async (): Promise<AgentDaemon[]> => (await api.listDaemons({ forSlice: slice })).daemons ?? []
  });
}

export type RunnerStatsWindow = "24h" | "7d" | "30d";

export function daemonStatsQuery(
  api: Pick<ApiClient, "getDaemonStats">,
  daemonId: string,
  window: RunnerStatsWindow
) {
  return queryOptions({
    queryKey: [...agentDaemonsKey, "stats", daemonId, window] as const,
    queryFn: async (): Promise<GetDaemonStatsResponse> =>
      api.getDaemonStats({ daemonId, window })
  });
}
