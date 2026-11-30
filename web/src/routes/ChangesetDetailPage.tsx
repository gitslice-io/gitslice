import { useQuery } from "@tanstack/react-query";
import {
  useNavigate,
  useParams,
  useRouter,
  useSearch
} from "@tanstack/react-router";
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState
} from "react";

import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { Breadcrumb } from "../components/Breadcrumb";
import { type ViewMode } from "../components/diff/diffViewShared";
import { DiffViewer } from "../components/diff/DiffViewer";
import { type DiffFile } from "../components/diff/parseDiff";
import { MobileDetailsProvider } from "../components/MobileDetails";
import { PageHeader } from "../components/PageHeader";
import { cn } from "../lib/cn";
import { conversationsEnabled } from "../lib/features";
import { shortChangesetId } from "../lib/objectId";
import { useChangesetPermissions } from "../lib/permissions";
import { changesetPageTitle } from "../lib/socialMeta";
import { useMediaQuery } from "../lib/useMediaQuery";
import {
  changesetQuery as changesetQuery_,
  dependentChangesetsQuery,
  stackQuery as stackQuery_,
  type DependentChangeset
} from "../queries/changesets";
import { useSelection } from "../state/selection";
import {
  ChangesetSkeleton,
  ConversationDrawer,
  HeaderCard,
  PageMessage,
  PatchsetComparePanel,
  ReadinessStrip,
  summarizeApprovals
} from "./changeset-detail";
import { ChangesetLoadError } from "./changeset-detail/ChangesetLoadError";
import { samePath } from "./changeset-detail/diffFiles";
import {
  FileVersionDrawer,
  fileVersionSides,
  type FileVersionSide,
  type FileVersionTarget
} from "./changeset-detail/FileVersionDrawer";
import { sortedPatchsets } from "../lib/patchsets";
import {
  changesetBreadcrumbItems,
  changesetSliceSearch,
  isTerminalStatus
} from "./changeset-detail/status";
import { useChangesetActions } from "./changeset-detail/useChangesetActions";
import { usePatchsetDiffComparison } from "./changeset-detail/usePatchsetDiffComparison";

const NO_DEPENDENTS: DependentChangeset[] = [];

export function ChangesetDetailPage() {
  const api = useApi();
  const { isLoaded, isSignedIn } = useAppAuth();
  const viewerSignedOut = isLoaded && !isSignedIn;
  const {
    account: viewerAccount,
    accounts: viewerAccounts,
    subjectId: viewerSubjectId
  } = useSelection();
  const params = useParams({ from: "/publicApp/cs/$id" });
  const changesetId = params.id ?? "";
  const navigate = useNavigate();
  const router = useRouter();
  const search = useSearch({ from: "/publicApp/cs/$id" });
  const [detailsOpen, setDetailsOpen] = useState(false);
  const conversationOpen = conversationsEnabled && Boolean(search.conversation);
  const isWide = useMediaQuery("(min-width: 1280px)");

  const changesetQuery = useQuery({
    ...changesetQuery_(api, changesetId),
    enabled: Boolean(isLoaded && changesetId),
    refetchInterval: (query) =>
      query.state.data?.status === "pending_publish" ? 2500 : false
  });

  const changeset = changesetQuery.data;
  const authoringSlice = changeset?.authoringSlice;
  const changesetPermissions = useChangesetPermissions(changeset);

  const pageTitle = changeset
    ? changesetPageTitle(changeset.title ?? "", authoringSlice?.account ?? "", authoringSlice?.slice ?? "")
    : "";
  useEffect(() => {
    if (pageTitle) {
      document.title = pageTitle;
    }
  }, [pageTitle]);

  useEffect(() => {
    const id = changeset?.id ?? "";
    const requested = changesetId.toLowerCase().replace(/^cs_/, "");
    if (!id || !requested || id.replace(/^cs_/, "").startsWith(requested)) {
      return;
    }
    void navigate({
      params: { id: shortChangesetId(id) },
      replace: true,
      search,
      to: "/cs/$id"
    });
  }, [changeset?.id, changesetId, navigate, search]);

  const sliceChangesetsQuery = useQuery({
    enabled: Boolean(
      changeset?.id && authoringSlice?.account && authoringSlice?.slice
    ),
    ...dependentChangesetsQuery(api, authoringSlice, changeset?.id ?? "")
  });

  const stackId = changeset?.stackId ?? "";
  const stackQuery = useQuery({
    ...stackQuery_(api, stackId),
    enabled: Boolean(
      isLoaded && isSignedIn && stackId && typeof api.getStack === "function"
    )
  });

  const dependentChangesets = sliceChangesetsQuery.data ?? NO_DEPENDENTS;
  const canonicalChangesetId = changeset?.id || changesetId;
  const sliceSearch = changeset ? changesetSliceSearch(changeset) : "";

  const {
    patchsets,
    fromPatchset,
    selectedToPatchset,
    selectedFromPatchset,
    selectedToPatchsetMetadata,
    changedPaths,
    fileMetadataByPath,
    usesLazyFileDiffs,
    comparisonKey,
    diffQuery,
    fileStates,
    requestFileDiff,
    retryFileDiff
  } = usePatchsetDiffComparison({
    api,
    changeset,
    canonicalChangesetId,
    fromSearch: search.from,
    toSearch: search.to,
    focusFilePath: search.file
  });

  const updateCompareSearch = useCallback(
    (next: { from?: string; to?: string }) => {
      void navigate({
        params: { id: changesetId },
        replace: true,
        search: (prev) => {
          const merged = { ...prev, ...next };
          for (const key of ["from", "to"] as const) {
            if (!merged[key]) {
              delete merged[key];
            }
          }
          return merged;
        },
        to: "/cs/$id"
      });
    },
    [changesetId, navigate]
  );
  const handleFromPatchsetChange = useCallback(
    (value: string) => updateCompareSearch({ from: value }),
    [updateCompareSearch]
  );
  const handleToPatchsetChange = useCallback(
    (value: string) => updateCompareSearch({ to: value }),
    [updateCompareSearch]
  );

  const conversationOpenedInAppRef = useRef(false);
  useEffect(() => {
    if (!conversationOpen) {
      conversationOpenedInAppRef.current = false;
    }
  }, [conversationOpen]);

  const openConversation = useCallback(() => {
    conversationOpenedInAppRef.current = true;
    void navigate({
      params: { id: changesetId },
      search: (prev) => ({
        ...prev,
        conversation: true
      }),
      to: "/cs/$id"
    });
  }, [changesetId, navigate]);
  const closeConversation = useCallback(() => {
    if (!conversationOpen) {
      return;
    }
    if (conversationOpenedInAppRef.current) {
      conversationOpenedInAppRef.current = false;
      router.history.back();
      return;
    }
    void navigate({
      params: { id: changesetId },
      replace: true,
      search: (prev) => {
        const next = { ...prev };
        delete next.conversation;
        return next;
      },
      to: "/cs/$id"
    });
  }, [changesetId, conversationOpen, navigate, router.history]);
  const toggleConversation = useCallback(() => {
    if (conversationOpen) {
      closeConversation();
      return;
    }
    openConversation();
  }, [closeConversation, conversationOpen, openConversation]);

  const [viewedFile, setViewedFile] = useState<FileVersionTarget>();
  const fileViewPath = search.view ?? "";
  const fileViewTarget = useMemo<FileVersionTarget | undefined>(() => {
    if (!fileViewPath) {
      return undefined;
    }
    if (viewedFile && samePath(viewedFile.path, fileViewPath)) {
      return viewedFile;
    }
    const metadataPath = changedPaths.find((path) => samePath(path, fileViewPath));
    return { path: fileViewPath, ...(metadataPath ? fileMetadataByPath.get(metadataPath) : {}) };
  }, [changedPaths, fileMetadataByPath, fileViewPath, viewedFile]);
  const fileViewSide: FileVersionSide =
    search.side ??
    (fileVersionSides(fileViewTarget?.changeKind).original ? "original" : "changed");
  const fileViewOpenedInAppRef = useRef(false);
  useEffect(() => {
    if (!fileViewPath) {
      fileViewOpenedInAppRef.current = false;
    }
  }, [fileViewPath]);

  const openFileView = useCallback(
    (file: DiffFile) => {
      fileViewOpenedInAppRef.current = true;
      setViewedFile({ changeKind: file.changeKind, oldPath: file.oldPath, path: file.path });
      void navigate({
        params: { id: changesetId },
        search: (prev) => ({
          ...prev,
          side: fileVersionSides(file.changeKind).original ? "original" : "changed",
          view: file.path
        }),
        to: "/cs/$id"
      });
    },
    [changesetId, navigate]
  );
  const setFileViewSide = useCallback(
    (side: FileVersionSide) => {
      void navigate({
        params: { id: changesetId },
        replace: true,
        search: (prev) => ({ ...prev, side }),
        to: "/cs/$id"
      });
    },
    [changesetId, navigate]
  );
  const diffViewMode: ViewMode = search.diff === "split" ? "split" : "unified";
  const setDiffViewMode = useCallback(
    (mode: ViewMode) => {
      void navigate({
        params: { id: changesetId },
        replace: true,
        search: (prev) => ({
          ...prev,
          diff: mode === "split" ? ("split" as const) : undefined
        }),
        to: "/cs/$id"
      });
    },
    [changesetId, navigate]
  );
  const closeFileView = useCallback(() => {
    if (!fileViewPath) {
      return;
    }
    if (fileViewOpenedInAppRef.current) {
      fileViewOpenedInAppRef.current = false;
      router.history.back();
      return;
    }
    void navigate({
      params: { id: changesetId },
      replace: true,
      search: (prev) => {
        const next = { ...prev };
        delete next.view;
        delete next.side;
        return next;
      },
      to: "/cs/$id"
    });
  }, [changesetId, fileViewPath, navigate, router.history]);

  const {
    abandonReason,
    setAbandonReason,
    actionError,
    actionBusy,
    approvePending,
    approveStackPending,
    mergePending,
    abandonPending,
    approve,
    approveStack,
    merge,
    submitAbandon,
    saveInfo
  } = useChangesetActions({
    api,
    changeset,
    changesetId,
    canonicalChangesetId
  });

  if (!changesetId) {
    return (
      <PageMessage
        title="Missing changeset"
        message="No changeset id was provided."
      />
    );
  }

  if (!isLoaded || changesetQuery.isPending) {
    return <ChangesetSkeleton />;
  }

  if (changesetQuery.isError) {
    return (
      <ChangesetLoadError
        changesetId={changesetId}
        error={changesetQuery.error}
        signedIn={Boolean(isLoaded && isSignedIn)}
      />
    );
  }

  if (!changeset) {
    return (
      <PageMessage
        title="Changeset not found"
        message="The API returned no changeset."
      />
    );
  }

  const terminal = isTerminalStatus(changeset.status);
  const pathPrefix =
    authoringSlice?.account && authoringSlice?.slice
      ? `/${authoringSlice.account}/${authoringSlice.slice}/`
      : undefined;
  const viewerIdentity = {
    account: viewerAccount ?? viewerAccounts?.[0],
    subjectId: viewerSubjectId
  };
  const approvalSummary = summarizeApprovals(changeset, viewerIdentity);
  const canApprove =
    !terminal &&
    changesetPermissions.canReview &&
    !changesetPermissions.isAuthor &&
    !approvalSummary.viewerHasApproved;
  const stackEntries = stackQuery.data?.entries ?? [];
  const approvableStackIds =
    !terminal && changesetPermissions.canReview && stackEntries.length > 1
      ? stackEntries
          .map((entry) => entry.changeset)
          .filter((entryCs): entryCs is NonNullable<typeof entryCs> => {
            if (!entryCs?.id || entryCs.status !== "draft" || !entryCs.currentPatchsetId) {
              return false;
            }
            const entrySummary = summarizeApprovals(entryCs, viewerIdentity);
            return !entrySummary.viewerHasApproved;
          })
          .map((entryCs) => entryCs.id as string)
      : [];
  const showApproveStack =
    approvableStackIds.length > 1 ||
    (approvableStackIds.length === 1 && approvableStackIds[0] !== canonicalChangesetId);
  return (
    <MobileDetailsProvider
      onToggle={() => setDetailsOpen((open) => !open)}
      open={detailsOpen}
    >
      <section className="mx-auto w-full max-w-[100rem]">
        <PageHeader
          className={cn(!detailsOpen && "max-lg:hidden")}
          breadcrumb={
            <Breadcrumb
              items={changesetBreadcrumbItems({
                changeset,
                sliceSearch,
                viewerAccounts
              })}
            />
          }
        />

        <HeaderCard
          abandonReason={abandonReason}
          actionBusy={actionBusy}
          actionError={actionError}
          abandonPending={abandonPending}
          approvalSummary={approvalSummary}
          approvePending={approvePending}
          approveStackCount={showApproveStack ? approvableStackIds.length : 0}
          approveStackPending={approveStackPending}
          canAbandon={changesetPermissions.canAbandon}
          canApprove={canApprove}
          canSubmit={changesetPermissions.canSubmit}
          changeset={changeset}
          dependentChangesets={dependentChangesets}
          mergePending={mergePending}
          onAbandon={submitAbandon}
          onAbandonReasonChange={setAbandonReason}
          onApprove={approve}
          onApproveStack={
            showApproveStack && stackId
              ? () => approveStack(stackId, approvableStackIds)
              : undefined
          }
          onMerge={merge}
          onSaveInfo={changesetPermissions.canEditInfo ? saveInfo : undefined}
          patchsetCompare={
            <PatchsetComparePanel
              conversationOpen={conversationOpen}
              currentPatchsetId={changeset.currentPatchsetId}
              fromPatchset={fromPatchset}
              onFromPatchsetChange={handleFromPatchsetChange}
              onToPatchsetChange={handleToPatchsetChange}
              onToggleConversation={conversationsEnabled ? toggleConversation : undefined}
              patchsets={patchsets}
              toPatchset={selectedToPatchset}
            />
          }
          readiness={
            <ReadinessStrip
              approvalSummary={approvalSummary}
              changesetId={canonicalChangesetId}
              patchsetId={selectedToPatchset}
              pathPrefix={pathPrefix}
              signedOut={viewerSignedOut}
              terminal={terminal}
            />
          }
          terminal={terminal}
        />

        <div className={cn(isWide && conversationOpen && "flex items-start gap-3")}>
          <div className={cn(isWide && conversationOpen && "min-w-0 flex-1")}>
            <DiffViewer
              diffResponse={diffQuery.data}
              error={diffQuery.error}
              fileStates={fileStates}
              focusFilePath={search.file}
              isError={diffQuery.isError}
              isLoading={!usesLazyFileDiffs && diffQuery.isPending}
              key={comparisonKey}
              onFileNeeded={requestFileDiff}
              onFileRetry={retryFileDiff}
              onViewFile={openFileView}
              onViewModeChange={setDiffViewMode}
              pathPrefix={pathPrefix}
              viewedScope={canonicalChangesetId}
              viewMode={diffViewMode}
            />
          </div>
          <ConversationDrawer
            docked={isWide}
            enabled={conversationsEnabled && Boolean(isLoaded)}
            fromPatchsetId={fromPatchset}
            onClose={closeConversation}
            open={conversationOpen}
            patchsets={patchsets}
            selectedPatchsetId={selectedToPatchset}
          />
        </div>
        <FileVersionDrawer
          api={api}
          changedLabel={selectedFromPatchset ? `Patchset ${selectedToPatchsetMetadata?.number ?? ""}` : "Changed"}
          changedTreeId={selectedToPatchsetMetadata?.resultTreeId}
          onClose={closeFileView}
          onSideChange={setFileViewSide}
          originalLabel={selectedFromPatchset ? `Patchset ${selectedFromPatchset.number ?? ""}` : "Original"}
          originalTreeId={
            selectedFromPatchset ? selectedFromPatchset.resultTreeId : selectedToPatchsetMetadata?.baseTreeId
          }
          side={fileViewSide}
          slice={authoringSlice}
          target={fileViewTarget}
        />
      </section>
    </MobileDetailsProvider>
  );
}

export { sortedPatchsets };
