import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState, type FormEvent } from "react";

import type { Changeset } from "../../api/types";
import type { ApiClient } from "../../api/useApi";
import { changesetKey } from "../../queries/changesets";
import { errorMessage, mergeErrorMessage } from "./status";

export function useChangesetActions({
  api,
  changeset,
  changesetId,
  canonicalChangesetId
}: {
  api: ApiClient;
  changeset: Changeset | undefined;
  changesetId: string;
  canonicalChangesetId: string;
}) {
  const queryClient = useQueryClient();
  const [abandonReason, setAbandonReason] = useState("");
  const [actionError, setActionError] = useState("");
  const activeChangesetIdRef = useRef(changesetId);
  activeChangesetIdRef.current = changesetId;

  useEffect(() => {
    setActionError("");
    setAbandonReason("");
  }, [changesetId]);

  const invalidateChangeset = async (targetChangesetId: string) => {
    await queryClient.invalidateQueries({
      queryKey: changesetKey(targetChangesetId)
    });
  };

  const mergeMutation = useMutation({
    mutationFn: async (vars: {
      targetChangesetId: string;
      canonicalId: string;
      patchsetId: string;
    }) => {
      if (!vars.canonicalId) {
        throw new Error("This changeset did not return an id.");
      }
      if (!vars.patchsetId) {
        throw new Error("This changeset has no current patchset to merge.");
      }

      return api.submitChangeset({
        changesetId: vars.canonicalId,
        expectedCurrentPatchsetId: vars.patchsetId
      });
    },
    onError: (error, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError(mergeErrorMessage(error));
      }
    },
    onMutate: () => setActionError(""),
    onSuccess: async (_data, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError("");
      }
      await invalidateChangeset(vars.targetChangesetId);
    }
  });

  const saveInfo = async (title: string, description: string) => {
    const targetChangesetId = changesetId;
    const targetCanonicalId = canonicalChangesetId;
    if (!targetCanonicalId) {
      throw new Error("This changeset did not return an id.");
    }
    await api.updateChangesetInfo({
      changesetId: targetCanonicalId,
      description,
      title
    });
    await invalidateChangeset(targetChangesetId);
  };

  const approveMutation = useMutation({
    mutationFn: async (vars: { targetChangesetId: string; canonicalId: string }) => {
      if (!vars.canonicalId) {
        throw new Error("This changeset did not return an id.");
      }
      return api.approveChangeset({
        changesetId: vars.canonicalId
      });
    },
    onError: (error, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError(errorMessage(error));
      }
    },
    onMutate: () => setActionError(""),
    onSuccess: async (_data, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError("");
      }
      await invalidateChangeset(vars.targetChangesetId);
    }
  });

  const abandonMutation = useMutation({
    mutationFn: async (vars: {
      targetChangesetId: string;
      canonicalId: string;
      reason: string;
    }) => {
      if (!vars.canonicalId) {
        throw new Error("This changeset did not return an id.");
      }

      return api.abandonChangeset({
        changesetId: vars.canonicalId,
        reason: vars.reason
      });
    },
    onError: (error, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError(errorMessage(error));
      }
    },
    onMutate: () => setActionError(""),
    onSuccess: async (_data, vars) => {
      if (activeChangesetIdRef.current === vars.targetChangesetId) {
        setActionError("");
        setAbandonReason("");
      }
      await invalidateChangeset(vars.targetChangesetId);
    }
  });

  const submitAbandon = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    abandonMutation.mutate({
      targetChangesetId: changesetId,
      canonicalId: canonicalChangesetId,
      reason: abandonReason.trim()
    });
  };

  const mergePending =
    mergeMutation.isPending && mergeMutation.variables?.targetChangesetId === changesetId;
  const approvePending =
    approveMutation.isPending && approveMutation.variables?.targetChangesetId === changesetId;
  const abandonPending =
    abandonMutation.isPending && abandonMutation.variables?.targetChangesetId === changesetId;

  return {
    abandonReason,
    setAbandonReason,
    actionError,
    actionBusy: mergePending || abandonPending || approvePending,
    approvePending,
    mergePending,
    abandonPending,
    approve: () =>
      approveMutation.mutate({
        targetChangesetId: changesetId,
        canonicalId: canonicalChangesetId
      }),
    merge: () =>
      mergeMutation.mutate({
        targetChangesetId: changesetId,
        canonicalId: canonicalChangesetId,
        patchsetId: changeset?.currentPatchsetId ?? ""
      }),
    submitAbandon,
    saveInfo
  };
}
