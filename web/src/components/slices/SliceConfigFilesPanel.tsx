import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import type { Slice, SliceRef } from "../../api/types";
import { useApi } from "../../api/useApi";
import { shortHash } from "../../lib/objectId";
import { sliceGitMirrorKey, sliceGitMirrorQuery } from "../../queries/slices";
import { Timestamp } from "../Timestamp";
import { Button } from "../ui/Button";
import { SliceNotice, SlicePanel, getErrorMessage } from "./SlicePageParts";

/**
 * Links-only configuration summary for file-backed slice & folder settings
 * (docs/design/43_file_backed_slice_config.md). Configuration edits happen in
 * version-controlled .gitslice/ YAML files; this panel links directly to each
 * governing file and surfaces read-only Git mirror sync status + Push now.
 */
export function SliceConfigFilesPanel({
  canManageAccountSettings,
  routeAccount,
  routeSlice,
  slice
}: {
  canManageAccountSettings: boolean;
  routeAccount: string;
  routeSlice: string;
  slice: Slice;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const account = slice.ref?.account || routeAccount;
  const sliceName = slice.ref?.slice || routeSlice;
  const settingsSlice: SliceRef | undefined =
    account && sliceName ? { account, slice: sliceName } : undefined;
  const includedPaths = slice.definition?.includedPaths ?? [];
  const manifestPath = `/${account}/.gitslice/slices/${sliceName}.yaml`;

  // When a slice spans a single directory, link folder policy files directly
  // inside that directory; for multi-directory slices, point to the account
  // root folder where account-wide defaults live.
  const policyRoot =
    includedPaths.length === 1 ? includedPaths[0] : `/${account}`;
  const policySlice = includedPaths.length === 1 ? sliceName : "home";

  const [pushMessage, setPushMessage] = useState("");
  const [pushError, setPushError] = useState("");

  const mirrorQuery = useQuery({
    ...sliceGitMirrorQuery(api, settingsSlice ?? { account: "", slice: "" }),
    enabled: Boolean(canManageAccountSettings && settingsSlice),
    refetchInterval: (query) => (query.state.data?.pending ? 3000 : false)
  });

  const mirror = mirrorQuery.data ?? null;

  const pushMutation = useMutation({
    mutationFn: () => {
      if (!settingsSlice) {
        throw new Error("Slice reference is not available.");
      }
      return api.pushSliceGitMirror({ slice: settingsSlice });
    },
    onSuccess: async (updated) => {
      setPushError("");
      setPushMessage("Mirror sync queued.");
      if (settingsSlice) {
        queryClient.setQueryData(sliceGitMirrorKey(settingsSlice), updated);
        await queryClient.invalidateQueries({ queryKey: sliceGitMirrorKey(settingsSlice) });
      }
    },
    onError: (err) => {
      setPushMessage("");
      setPushError(getErrorMessage(err));
    }
  });

  const configLinks = [
    {
      path: manifestPath,
      slice: "home",
      title: "Slice manifest",
      description: "Description, included folder paths, and Git mirror settings (admin-gated)."
    },
    {
      path: `${policyRoot}/.gitslice/merge.yaml`,
      slice: policySlice,
      title: "Merge policy",
      description: "Conflict resolution rules and merge_on_submit (strictest false wins across folders)."
    },
    {
      path: `${policyRoot}/.gitslice/automations.yaml`,
      slice: policySlice,
      title: "Automations & CI",
      description: "Required checks, triggers, and runs_on runner label routing."
    },
    {
      path: `${policyRoot}/.gitslice/owners.yaml`,
      slice: policySlice,
      title: "Code owners & approvals",
      description: "Per-path reviewers, required approvals, and human-review gates."
    }
  ];

  return (
    <SlicePanel>
      <div className="space-y-5">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0 max-w-2xl">
            <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              Configuration files
            </h2>
            <p className="mt-1 text-sm leading-6 text-slate-600 dark:text-zinc-400">
              Declarative slice and folder settings live in version-controlled{" "}
              <code className="font-mono text-xs">.gitslice/</code> YAML files so changes are
              validated with <code className="font-mono text-xs">gs validate</code>, reviewed, and
              audited alongside code.
            </p>
          </div>
          {canManageAccountSettings ? (
            <div className="flex flex-wrap items-center gap-2">
              <Link
                className="shrink-0 rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
                params={{ account }}
                to="/accounts/$account/secrets"
              >
                Manage folder secrets
              </Link>
              <Link
                className="shrink-0 rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
                params={{ account }}
                to="/accounts/$account"
              >
                Account runners
              </Link>
            </div>
          ) : null}
        </div>

        {includedPaths.length > 0 ? (
          <div className="flex flex-wrap items-center gap-1.5 text-xs text-slate-600 dark:text-zinc-400">
            <span className="font-medium text-zinc-700 dark:text-zinc-300">Included paths:</span>
            {includedPaths.map((p) => (
              <code
                className="rounded border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-xs text-zinc-800 dark:border-zinc-800 dark:bg-zinc-950 dark:text-zinc-200"
                key={p}
              >
                {p}
              </code>
            ))}
          </div>
        ) : null}

        <div className="divide-y divide-slate-200 overflow-hidden rounded-lg border border-slate-200 dark:divide-zinc-800 dark:border-zinc-800">
          {configLinks.map((item) => (
            <div
              className="flex flex-wrap items-center justify-between gap-3 bg-white px-4 py-3 dark:bg-zinc-950/40"
              key={item.path}
            >
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-sm font-medium text-zinc-950 dark:text-zinc-50">
                    {item.title}
                  </span>
                  <code className="truncate font-mono text-xs text-slate-600 dark:text-zinc-400">
                    {item.path}
                  </code>
                </div>
                <p className="mt-0.5 text-xs text-slate-600 dark:text-zinc-400">
                  {item.description}
                </p>
              </div>
              <Link
                className="shrink-0 rounded-md border border-slate-300 bg-white px-2.5 py-1 text-xs font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-200 dark:hover:bg-zinc-800"
                params={{ account, slice: item.slice }}
                search={{ path: item.path }}
                to="/slices/$account/$slice"
              >
                Open file
              </Link>
            </div>
          ))}
        </div>

        {mirror ? (
          <div className="rounded-lg border border-slate-200 bg-slate-50/70 p-4 dark:border-zinc-800 dark:bg-zinc-900/50">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <h3 className="text-xs font-semibold uppercase tracking-wide text-slate-600 dark:text-zinc-400">
                    Git mirror ({mirror.mode || "push"})
                  </h3>
                  {mirror.pending ? (
                    <span className="rounded-full bg-amber-100 px-2 py-0.5 text-[11px] font-medium text-amber-800 dark:bg-amber-950 dark:text-amber-200">
                      Syncing
                    </span>
                  ) : mirror.lastError ? (
                    <span className="rounded-full bg-red-100 px-2 py-0.5 text-[11px] font-medium text-red-800 dark:bg-red-950 dark:text-red-200">
                      Error
                    </span>
                  ) : (
                    <span className="rounded-full bg-emerald-100 px-2 py-0.5 text-[11px] font-medium text-emerald-800 dark:bg-emerald-950 dark:text-emerald-200">
                      Synced
                    </span>
                  )}
                </div>
                <p className="break-all font-mono text-xs text-zinc-900 dark:text-zinc-100">
                  {mirror.url}
                  {mirror.branch ? ` (${mirror.branch})` : ""}
                </p>
                <p className="text-xs text-slate-600 dark:text-zinc-400">
                  {mirror.lastPushedCommit ? (
                    <>
                      Last synced commit{" "}
                      <code className="font-mono">{shortHash(mirror.lastPushedCommit)}</code>
                      {mirror.lastPushedAt ? (
                        <>
                          {" "}
                          <Timestamp value={mirror.lastPushedAt} />
                        </>
                      ) : null}
                      .{" "}
                    </>
                  ) : null}
                  Edit mirror configuration in{" "}
                  <code className="font-mono">{manifestPath}</code>.
                </p>
              </div>
              <Button
                disabled={pushMutation.isPending}
                onClick={() => pushMutation.mutate()}
                size="sm"
                variant="secondary"
              >
                {pushMutation.isPending ? "Syncing..." : "Push now"}
              </Button>
            </div>
            {mirror.lastError ? (
              <div className="mt-3">
                <SliceNotice title="Last mirror sync error" tone="error">
                  {mirror.lastError}
                </SliceNotice>
              </div>
            ) : null}
            {pushError ? (
              <div className="mt-3">
                <SliceNotice title="Could not trigger mirror sync" tone="error">
                  {pushError}
                </SliceNotice>
              </div>
            ) : pushMessage ? (
              <p className="mt-2 text-xs text-emerald-700 dark:text-emerald-300">{pushMessage}</p>
            ) : null}
          </div>
        ) : null}
      </div>
    </SlicePanel>
  );
}
