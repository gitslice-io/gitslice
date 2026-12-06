import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type FormEvent } from "react";

import type { Slice, SliceDefinition } from "../../api/types";
import { useApi } from "../../api/useApi";
import { shortHash } from "../../lib/objectId";
import { accountSlicesKeyPrefix } from "../../queries/accounts";
import { sliceRefKey, slicesKeyPrefix } from "../../queries/slices";
import {
  VISIBILITY_OPTIONS,
  toVisibilityOption,
  type VisibilityOption
} from "./SliceDefinitionForm";
import {
  SliceMetadataGrid,
  SliceNotice,
  SlicePanel,
  getErrorMessage
} from "./SlicePageParts";

/**
 * Control-plane visibility & identity panel for Slice Settings.
 * Visibility is an access-control boundary managed outside versioned files.
 */
export function SliceVisibilityPanel({
  canEdit,
  isReloading,
  onReload,
  routeAccount,
  routeSlice,
  slice
}: {
  canEdit: boolean;
  isReloading: boolean;
  onReload: () => void;
  routeAccount: string;
  routeSlice: string;
  slice: Slice;
}) {
  const api = useApi();
  const queryClient = useQueryClient();
  const initialVisibility = toVisibilityOption(slice.definition?.visibility);
  const [visibility, setVisibility] = useState<VisibilityOption>(initialVisibility);
  const [saveMessage, setSaveMessage] = useState<string | null>(null);
  const [conflictMessage, setConflictMessage] = useState<string | null>(null);

  useEffect(() => {
    setVisibility(toVisibilityOption(slice.definition?.visibility));
  }, [slice.definitionHash, slice.id, slice.definition?.visibility]);

  const updateMutation = useMutation({
    mutationFn: async (nextVisibility: VisibilityOption) => {
      if (!slice.id) {
        throw new Error("Slice has no internal id.");
      }
      const definition: SliceDefinition = {
        ...(slice.definition ?? {}),
        includedPaths: slice.definition?.includedPaths ?? [],
        sliceId: slice.definition?.sliceId || slice.id,
        visibility: nextVisibility
      };
      return api.updateSliceDefinition({
        definition,
        expectedDefinitionHash: slice.definitionHash,
        sliceId: slice.id
      });
    },
    onError: (error) => {
      setSaveMessage(null);
      if (isHashConflict(error)) {
        setConflictMessage(
          "The slice definition changed on the server. The latest state has been reloaded; review it and save again."
        );
        void queryClient.invalidateQueries({
          queryKey: sliceRefKey(routeAccount, routeSlice)
        });
      }
    },
    onSuccess: async () => {
      setConflictMessage(null);
      setSaveMessage("Visibility saved.");
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: sliceRefKey(routeAccount, routeSlice)
        }),
        queryClient.invalidateQueries({ queryKey: slicesKeyPrefix }),
        queryClient.invalidateQueries({ queryKey: accountSlicesKeyPrefix })
      ]);
    }
  });

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setSaveMessage(null);
    setConflictMessage(null);
    updateMutation.mutate(visibility);
  }

  const isDirty = visibility !== initialVisibility;

  return (
    <div className="space-y-6">
      <SlicePanel>
        <SliceMetadataGrid
          rows={[
            {
              label: "Slice id",
              value: <code className="font-mono text-xs">{slice.id ?? ""}</code>
            },
            {
              label: "Version",
              value: slice.definition?.version ?? "unknown"
            },
            {
              label: "Definition hash",
              value: (
                <code className="font-mono text-xs" title={slice.definitionHash}>
                  {slice.definitionHash ? shortHash(slice.definitionHash) : "none"}
                </code>
              )
            },
            {
              label: "Visibility",
              value: slice.definition?.visibility || "unspecified"
            }
          ]}
        />
      </SlicePanel>

      {canEdit ? (
        <SlicePanel>
          <form className="space-y-4" onSubmit={handleSubmit}>
            <div className="flex flex-wrap items-start justify-between gap-4">
              <div className="min-w-0 max-w-2xl">
                <h2 className="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                  Visibility
                </h2>
                <p className="mt-1 text-sm leading-6 text-slate-600 dark:text-zinc-400">
                  Controls who can view and clone this slice. Visibility is enforced by the server
                  before reading repository files and cannot be changed via YAML config.
                </p>
              </div>
              <div className="flex items-center gap-2">
                <label className="sr-only" htmlFor="slice-visibility-select">
                  Visibility
                </label>
                <select
                  aria-label="Visibility"
                  className="rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-zinc-900 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-100"
                  disabled={updateMutation.isPending}
                  id="slice-visibility-select"
                  onChange={(event) => {
                    setSaveMessage(null);
                    setVisibility(toVisibilityOption(event.target.value));
                  }}
                  value={visibility}
                >
                  {VISIBILITY_OPTIONS.map((option) => (
                    <option key={option} value={option}>
                      {option}
                    </option>
                  ))}
                </select>
                <button
                  className="rounded-md bg-zinc-950 px-3.5 py-1.5 text-sm font-semibold text-white transition hover:bg-zinc-800 disabled:cursor-not-allowed disabled:bg-slate-200 disabled:text-slate-500 dark:bg-zinc-100 dark:text-zinc-950 dark:hover:bg-white dark:disabled:bg-zinc-700 dark:disabled:text-zinc-400"
                  disabled={updateMutation.isPending || !isDirty}
                  type="submit"
                >
                  {updateMutation.isPending ? "Saving..." : "Save visibility"}
                </button>
                <button
                  className="rounded-md border border-slate-300 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition hover:bg-slate-50 dark:border-zinc-700 dark:bg-zinc-900 dark:text-zinc-300 dark:hover:bg-zinc-950"
                  disabled={isReloading}
                  onClick={onReload}
                  type="button"
                >
                  Reload
                </button>
              </div>
            </div>

            {updateMutation.isError && !conflictMessage ? (
              <SliceNotice title="Could not save visibility" tone="error">
                {getErrorMessage(updateMutation.error)}
              </SliceNotice>
            ) : null}

            {conflictMessage ? (
              <SliceNotice title="Definition hash conflict" tone="error">
                {conflictMessage}
              </SliceNotice>
            ) : null}

            {saveMessage ? (
              <SliceNotice title={saveMessage} tone="success">
                The slice visibility has been updated.
              </SliceNotice>
            ) : null}
          </form>
        </SlicePanel>
      ) : null}
    </div>
  );
}

function isHashConflict(error: unknown) {
  const maybeError = error as {
    code?: string | number;
    message?: string;
    status?: number;
  };
  const text = `${maybeError.code ?? ""} ${maybeError.message ?? ""}`.toLowerCase();
  return (
    maybeError.status === 409 ||
    text.includes("conflict") ||
    text.includes("definition hash") ||
    text.includes("expected_definition_hash") ||
    text.includes("stale")
  );
}
