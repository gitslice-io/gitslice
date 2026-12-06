import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import type { Slice, SliceRef } from "../../api/types";
import { useApi } from "../../api/useApi";
import { daemonName, isPoolEligibleDaemon, sortDaemonsOnlineFirst } from "../../lib/daemons";
import { accountCIDaemonsQuery, accountSlicesKeyPrefix } from "../../queries/accounts";
import { sliceDaemonsQuery } from "../../queries/agents";
import { sliceRefKey, slicesKeyPrefix } from "../../queries/slices";
import { RunnerPoolManager } from "./RunnerUI";
import { SlicePanel, getErrorMessage } from "./SlicePageParts";

type SlicePoolAction =
  | { kind: "add"; daemonId: string }
  | { kind: "remove"; daemonId: string }
  | { kind: "promote"; daemonId: string };

export function SliceCIDaemonPanel({
  canEdit,
  routeAccount,
  routeSlice,
  slice
}: {
  canEdit: boolean;
  routeAccount: string;
  routeSlice: string;
  slice: Slice;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const [ciSaveMessage, setCiSaveMessage] = useState<string | null>(null);

  const daemonsQuery = useQuery({
    ...sliceDaemonsQuery(api, { account: routeAccount, slice: routeSlice }),
    enabled: Boolean(slice)
  });

  const accountPoolQuery = useQuery({
    ...accountCIDaemonsQuery(api, routeAccount),
    enabled: Boolean(routeAccount)
  });
  const accountPoolIds = accountPoolQuery.data?.daemonIds ?? [];
  const accountPoolNames = accountPoolQuery.data?.daemonNames ?? [];

  const daemons = sortDaemonsOnlineFirst(daemonsQuery.data ?? []);
  const currentDaemonId = slice.ciDaemonId ?? "";
  const currentDaemonName = slice.ciDaemonName ?? "";
  const poolIds = slice.ciDaemonIds?.length
    ? slice.ciDaemonIds
    : currentDaemonId
      ? [currentDaemonId]
      : [];

  const ciDaemonMutation = useMutation({
    mutationFn: async (action: SlicePoolAction) => {
      const fallbackRef: SliceRef | undefined =
        routeAccount && routeSlice ? { account: routeAccount, slice: routeSlice } : undefined;
      const targetSlice = slice.ref ?? fallbackRef;
      if (!targetSlice?.account || !targetSlice.slice) {
        throw new Error("Slice reference is not available.");
      }
      if (action.kind === "add") {
        return api.setSliceCIDaemon({ daemonId: action.daemonId, add: true, slice: targetSlice });
      }
      if (action.kind === "remove") {
        return api.setSliceCIDaemon({ daemonId: action.daemonId, remove: true, slice: targetSlice });
      }
      let updated = await api.setSliceCIDaemon({ daemonId: action.daemonId, slice: targetSlice });
      for (const otherId of poolIds) {
        if (otherId && otherId !== action.daemonId) {
          updated = await api.setSliceCIDaemon({ daemonId: otherId, add: true, slice: targetSlice });
        }
      }
      return updated;
    },
    onError: () => setCiSaveMessage(null),
    onMutate: () => setCiSaveMessage(null),
    onSuccess: async (updatedSlice) => {
      setCiSaveMessage("Runner pool updated.");
      queryClient.setQueryData(sliceRefKey(routeAccount, routeSlice), updatedSlice);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: sliceRefKey(routeAccount, routeSlice) }),
        queryClient.invalidateQueries({ queryKey: slicesKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: accountSlicesKeyPrefix })
      ]);
    }
  });

  const canUpdate = canEdit && Boolean(slice.ref?.account && slice.ref.slice);
  const disabled = daemonsQuery.isPending || ciDaemonMutation.isPending || !canUpdate;

  const pool = poolIds.map((id, index) => {
    const daemon = daemons.find((item) => item.id === id);
    return {
      id,
      daemon,
      name:
        slice.ciDaemonNames?.[index] ||
        (id === currentDaemonId ? currentDaemonName : "") ||
        daemonName(daemon, id)
    };
  });
  const availableOnline = daemons.filter(
    (daemon) =>
      daemon.status === "online" &&
      isPoolEligibleDaemon(daemon) &&
      Boolean(daemon.id) &&
      !poolIds.includes(daemon.id ?? "")
  );
  const error = daemonsQuery.error
    ? getErrorMessage(daemonsQuery.error)
    : ciDaemonMutation.error
      ? getErrorMessage(ciDaemonMutation.error)
      : "";

  const emptyState =
    accountPoolIds.length > 0 ? (
      <div className="rounded-lg border border-slate-200 bg-slate-50/50 px-3.5 py-3 text-sm text-zinc-900 dark:border-zinc-800 dark:bg-zinc-950/50 dark:text-zinc-100">
        <p>
          Inheriting{" "}
          <Link
            className="font-medium text-sky-700 underline-offset-2 hover:underline dark:text-sky-300"
            params={{ account: routeAccount }}
            to="/accounts/$account"
          >
            @{routeAccount}
          </Link>
          &apos;s default pool:{" "}
          <span className="font-medium">
            {accountPoolIds.map((id, i) => accountPoolNames[i] || id).join(", ")}
          </span>
        </p>
        {canUpdate ? (
          <p className="mt-1 text-xs text-slate-500 dark:text-zinc-400">
            Add a runner below only if this slice needs a custom override.
          </p>
        ) : null}
      </div>
    ) : (
      <p className="rounded-lg border border-dashed border-slate-200 px-3.5 py-3 text-sm text-slate-600 dark:border-zinc-800 dark:text-zinc-400">
        No runner configured for this slice or @{routeAccount}.
      </p>
    );

  return (
    <SlicePanel>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">Runner pool</h2>
        {pool.length > 0 && accountPoolIds.length > 0 ? (
          <span className="text-xs text-slate-500 dark:text-zinc-400">
            Overrides @{routeAccount}&apos;s default pool (remove all to inherit)
          </span>
        ) : null}
      </div>
      <p className="mt-1 text-sm leading-6 text-slate-600 dark:text-zinc-400">
        Inherits{" "}
        <Link
          className="font-medium text-sky-700 underline-offset-2 hover:underline dark:text-sky-300"
          params={{ account: routeAccount }}
          to="/accounts/$account"
        >
          @{routeAccount}
        </Link>
        &apos;s default runners unless overridden here.
      </p>

      <RunnerPoolManager
        availableOnline={availableOnline}
        canEdit={canUpdate}
        disabled={disabled}
        emptyState={emptyState}
        error={error}
        loadingDaemons={daemonsQuery.isPending}
        onAdd={(daemonId) => ciDaemonMutation.mutate({ kind: "add", daemonId })}
        onMakePrimary={(daemonId) => ciDaemonMutation.mutate({ kind: "promote", daemonId })}
        onRemove={(daemonId) => ciDaemonMutation.mutate({ kind: "remove", daemonId })}
        pool={pool}
        saveMessage={ciSaveMessage}
      />
    </SlicePanel>
  );
}
