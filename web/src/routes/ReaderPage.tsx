import { useQuery } from "@tanstack/react-query";
import { useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useCallback, useEffect, useMemo } from "react";

import { useApi } from "../api/useApi";
import { useAppAuth } from "../auth/AppAuthProvider";
import { SliceAccessNotice } from "../components/slices/SliceAccessNotice";
import { SliceNotice } from "../components/slices/SlicePageParts";
import { BinaryViewer } from "../components/source/BinaryViewer";
import { ImageViewer, imageMimeTypeFromPath } from "../components/source/ImageViewer";
import { MarkdownViewer } from "../components/source/MarkdownViewer";
import { SourceCodeViewer } from "../components/source/SourceCodeViewer";
import {
  binaryKindFromPath,
  decodeBase64File,
  entryDisplayName,
  isSliceProjectionDirectoryPath,
  normalizeRepositoryPath,
  syntheticDirectoryEntry
} from "../components/source/sourceUtils";
import { useRepoImageLoader } from "../components/source/useRepoImageLoader";
import { README_MAX_BYTES } from "../lib/readme";
import {
  extractHtmlTitle,
  htmlStartsWithH1,
  isMarkdownFilePath,
  readerPathFromSplat,
  readerSplatFromPath
} from "../lib/readerRoutes";
import { projectRoot } from "../lib/repoLinks";
import { toSliceRouteParams } from "../lib/sliceRoutes";
import {
  globalRefQuery,
  sliceDirectoryQuery,
  sliceFileQuery,
  slicePathQuery,
  sliceRefQuery,
  sliceRenderedFileQuery
} from "../queries/slices";
import { useFolderReadme } from "./slice-detail/nestedReadme";
import {
  ReaderDirectoryIndex,
  ReaderFooter,
  ReaderHeader,
  ReaderPathTrail,
  ReaderSkeleton
} from "./reader/ReaderChrome";

interface ReaderRouteParams {
  account?: string;
  slice?: string;
  _splat?: string;
  $?: string;
}

interface ReaderRouteSearch {
  at?: string;
}

export function ReaderPage() {
  const api = useApi();
  const navigate = useNavigate();
  const { isLoaded, isSignedIn } = useAppAuth();
  const params = useParams({ strict: false }) as ReaderRouteParams;
  const search = useSearch({ strict: false }) as ReaderRouteSearch;

  const routeAccount = params.account ?? "";
  const routeSlice = params.slice ?? "";
  const selectedPath = readerPathFromSplat(params._splat ?? params.$);
  const at = search.at ?? "";
  const routeSliceRef = useMemo(
    () =>
      routeAccount && routeSlice
        ? { account: routeAccount, slice: routeSlice }
        : undefined,
    [routeAccount, routeSlice]
  );

  const sliceQuery = useQuery({
    ...sliceRefQuery(api, routeAccount, routeSlice),
    enabled: Boolean(isLoaded && routeSliceRef)
  });

  const latestQuery = useQuery({
    ...globalRefQuery(api),
    enabled: Boolean(isLoaded && routeSliceRef && !at && !sliceQuery.isError)
  });

  const slice = sliceQuery.data;
  const sliceRef = slice?.ref ?? routeSliceRef;
  const sliceRouteParams = toSliceRouteParams(sliceRef);
  const commitId = at || (latestQuery.data?.commitId ?? "");
  const includedPaths = slice?.definition?.includedPaths ?? [];

  // Redirect old slice name to canonical slice name after a rename.
  const currentSliceName = slice?.ref?.slice ?? "";
  useEffect(() => {
    if (
      !currentSliceName ||
      !routeSlice ||
      currentSliceName === routeSlice ||
      !sliceRouteParams
    ) {
      return;
    }
    const splat = readerSplatFromPath(selectedPath);
    const nextSearch = at ? { at } : {};
    if (splat) {
      void navigate({
        params: { ...sliceRouteParams, _splat: splat },
        replace: true,
        search: nextSearch,
        to: "/read/$account/$slice/$"
      });
    } else {
      void navigate({
        params: sliceRouteParams,
        replace: true,
        search: nextSearch,
        to: "/read/$account/$slice"
      });
    }
  }, [at, currentSliceName, navigate, routeSlice, selectedPath, sliceRouteParams]);

  const openReaderPath = useCallback(
    (nextPath: string) => {
      if (!sliceRouteParams) {
        return;
      }
      const splat = readerSplatFromPath(nextPath);
      const nextSearch = at ? { at } : {};
      if (splat) {
        void navigate({
          params: { ...sliceRouteParams, _splat: splat },
          search: nextSearch,
          to: "/read/$account/$slice/$"
        });
      } else {
        void navigate({
          params: sliceRouteParams,
          search: nextSearch,
          to: "/read/$account/$slice"
        });
      }
    },
    [at, navigate, sliceRouteParams]
  );

  const isProjectedDirectory = isSliceProjectionDirectoryPath(
    selectedPath,
    includedPaths
  );

  const pathQuery = useQuery({
    enabled: Boolean(
      commitId &&
        selectedPath &&
        !isProjectedDirectory &&
        sliceRef?.account &&
        sliceRef?.slice
    ),
    ...slicePathQuery(api, sliceRef, commitId, selectedPath)
  });

  const entry = isProjectedDirectory
    ? syntheticDirectoryEntry(selectedPath)
    : pathQuery.data?.entry;
  const isDirectory = entry?.kind === "ENTRY_KIND_DIRECTORY";
  const isFile = entry?.kind === "ENTRY_KIND_FILE";

  const directoryQuery = useQuery({
    enabled: Boolean(
      commitId && sliceRef?.account && sliceRef?.slice && isDirectory
    ),
    ...sliceDirectoryQuery(api, sliceRef, commitId, selectedPath, {
      allowMissingDirectory: isProjectedDirectory
    })
  });

  const folderEntries =
    isDirectory && !directoryQuery.isPending && !directoryQuery.error
      ? (directoryQuery.data ?? [])
      : [];
  const { loading: readmeLoading, readme: folderReadme } = useFolderReadme(
    commitId,
    sliceRef,
    folderEntries
  );

  // Determine the Markdown document to render (either the selected file or a
  // folder's README).
  const activeMarkdownEntry = isFile && entry && isMarkdownFilePath(entry.path ?? selectedPath)
    ? entry
    : isDirectory && folderReadme
      ? folderReadme
      : undefined;
  const activeMarkdownPath = activeMarkdownEntry
    ? normalizeRepositoryPath(activeMarkdownEntry.path ?? selectedPath)
    : "";
  const activeMarkdownTooLarge = activeMarkdownEntry
    ? Number(activeMarkdownEntry.size ?? 0) > README_MAX_BYTES
    : false;

  const renderedQuery = useQuery({
    enabled: Boolean(
      commitId &&
        sliceRef?.account &&
        sliceRef?.slice &&
        activeMarkdownPath &&
        !activeMarkdownTooLarge
    ),
    ...sliceRenderedFileQuery(api, sliceRef, commitId, activeMarkdownPath),
    staleTime: Number.POSITIVE_INFINITY
  });

  // Read raw file bytes for non-Markdown files, or as a fallback for Markdown
  // files that are too large for RenderFile or fail server rendering.
  const rawFilePath =
    isFile && !activeMarkdownEntry
      ? normalizeRepositoryPath(entry?.path ?? selectedPath)
      : activeMarkdownEntry && (activeMarkdownTooLarge || renderedQuery.isError)
        ? activeMarkdownPath
        : "";

  const fileQuery = useQuery({
    enabled: Boolean(
      commitId && sliceRef?.account && sliceRef?.slice && rawFilePath
    ),
    ...sliceFileQuery(api, sliceRef, commitId, rawFilePath),
    staleTime: Number.POSITIVE_INFINITY
  });

  const loadImage = useRepoImageLoader(commitId, sliceRef);

  const renderedHtml = renderedQuery.data?.html ?? "";
  const docTitle = useMemo(
    () => (renderedHtml ? extractHtmlTitle(renderedHtml) : ""),
    [renderedHtml]
  );

  // Keep the browser tab title accurate across client-side reader navigation.
  useEffect(() => {
    if (typeof document === "undefined" || !routeAccount || !routeSlice) {
      return;
    }
    const displayAccount = sliceRef?.account || routeAccount;
    const displaySlice = sliceRef?.slice || routeSlice;
    const sliceName = `${displayAccount}/${displaySlice}`;
    const basename =
      normalizeRepositoryPath(activeMarkdownPath || selectedPath)
        .split("/")
        .filter(Boolean)
        .pop() ?? "";
    const heading = docTitle || basename;
    document.title = heading
      ? `${heading} · ${sliceName} · Gitslice`
      : `${sliceName} · Gitslice`;
  }, [activeMarkdownPath, docTitle, routeAccount, routeSlice, selectedPath, sliceRef]);

  const headerAccount = sliceRef?.account || routeAccount;
  const headerSlice = sliceRef?.slice || routeSlice;
  const activeSliceRef = sliceRouteParams ?? { account: routeAccount, slice: routeSlice };

  let content: JSX.Element;
  let wideContainer = false;

  if (!isLoaded || sliceQuery.isPending) {
    content = <ReaderSkeleton />;
  } else if (sliceQuery.isError) {
    content = (
      <SliceAccessNotice
        error={sliceQuery.error}
        isSignedIn={Boolean(isLoaded && isSignedIn)}
        sliceKey={`${routeAccount}/${routeSlice}`}
      />
    );
  } else if (!slice) {
    content = (
      <SliceNotice title="Slice not found">
        No slice was returned for {routeAccount}/{routeSlice}.
      </SliceNotice>
    );
  } else if ((!at && latestQuery.isPending) || pathQuery.isLoading) {
    content = <ReaderSkeleton />;
  } else if (!at && latestQuery.error) {
    content = (
      <SliceNotice title="Could not resolve latest source" tone="error">
        {latestQuery.error.message}
      </SliceNotice>
    );
  } else if (!commitId) {
    content = (
      <SliceNotice title="Missing commit">
        The latest global state did not return a commit id.
      </SliceNotice>
    );
  } else if (pathQuery.error) {
    content = (
      <SliceNotice title="Could not resolve path" tone="error">
        {pathQuery.error.message}
      </SliceNotice>
    );
  } else if (!entry) {
    content = (
      <SliceNotice title="Path not found">
        No source entry was returned for {selectedPath || "slice root"}.
      </SliceNotice>
    );
  } else if (isDirectory && (directoryQuery.isPending || readmeLoading)) {
    content = <ReaderSkeleton />;
  } else if (isDirectory && directoryQuery.error) {
    content = (
      <SliceNotice title="Could not list directory" tone="error">
        {directoryQuery.error.message}
      </SliceNotice>
    );
  } else if (activeMarkdownEntry) {
    const directory = activeMarkdownPath.slice(0, activeMarkdownPath.lastIndexOf("/"));
    const linkConfig = {
      directory,
      loadImage,
      onOpenPath: openReaderPath,
      root: projectRoot(includedPaths, activeMarkdownPath)
    };
    const showFallbackHeading =
      Boolean(renderedHtml) && !htmlStartsWithH1(renderedHtml);
    const filename = entryDisplayName(activeMarkdownEntry);

    if (!activeMarkdownTooLarge && renderedQuery.isPending) {
      content = <ReaderSkeleton />;
    } else if (!activeMarkdownTooLarge && !renderedQuery.isError) {
      content = (
        <article>
          {selectedPath ? (
            <ReaderPathTrail
              at={at}
              onSelectPath={openReaderPath}
              path={selectedPath}
              sliceRef={activeSliceRef}
            />
          ) : null}
          {showFallbackHeading ? (
            <h1 className="mb-6 text-3xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
              {filename}
            </h1>
          ) : null}
          {renderedHtml.trim() ? (
            <MarkdownViewer
              html={renderedHtml}
              links={linkConfig}
              variant="reader"
            />
          ) : (
            <p className="text-sm text-slate-500 dark:text-zinc-400">
              {filename} is empty.
            </p>
          )}
        </article>
      );
    } else if (fileQuery.isPending) {
      content = <ReaderSkeleton />;
    } else if (fileQuery.error) {
      content = (
        <SliceNotice title="Could not load document" tone="error">
          {fileQuery.error.message}
        </SliceNotice>
      );
    } else {
      const markdownSource = decodeBase64File(fileQuery.data?.data);
      content = (
        <article>
          {selectedPath ? (
            <ReaderPathTrail
              at={at}
              onSelectPath={openReaderPath}
              path={selectedPath}
              sliceRef={activeSliceRef}
            />
          ) : null}
          {markdownSource.trim() ? (
            <MarkdownViewer
              links={linkConfig}
              source={markdownSource}
              variant="reader"
            />
          ) : (
            <p className="text-sm text-slate-500 dark:text-zinc-400">
              {filename} is empty.
            </p>
          )}
        </article>
      );
    }
  } else if (isDirectory) {
    const folderTitle = selectedPath
      ? entryDisplayName(entry)
      : `${headerAccount}/${headerSlice}`;
    content = (
      <div>
        {selectedPath ? (
          <ReaderPathTrail
            at={at}
            onSelectPath={openReaderPath}
            path={selectedPath}
            sliceRef={activeSliceRef}
          />
        ) : null}
        <ReaderDirectoryIndex
          at={at}
          entries={folderEntries}
          onSelectPath={openReaderPath}
          selectedPath={selectedPath}
          sliceRef={activeSliceRef}
          title={folderTitle}
        />
      </div>
    );
  } else if (isFile) {
    const filePath = normalizeRepositoryPath(entry.path ?? selectedPath);
    const filename = entryDisplayName(entry);
    const isImage = Boolean(imageMimeTypeFromPath(filePath));
    const binaryKind = binaryKindFromPath(filePath);
    wideContainer = !isImage;

    if (fileQuery.isPending) {
      content = <ReaderSkeleton />;
    } else if (fileQuery.error) {
      content = (
        <SliceNotice title="Could not read file" tone="error">
          {fileQuery.error.message}
        </SliceNotice>
      );
    } else {
      const fileData = fileQuery.data?.data ?? "";
      const fileContent = decodeBase64File(fileData);
      content = (
        <div>
          <ReaderPathTrail
            at={at}
            onSelectPath={openReaderPath}
            path={filePath}
            sliceRef={activeSliceRef}
          />
          <h1 className="mb-5 text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {filename}
          </h1>
          {isImage ? (
            <ImageViewer data={fileData} path={filePath} />
          ) : binaryKind ? (
            <BinaryViewer data={fileData} kind={binaryKind} path={filePath} />
          ) : (
            <SourceCodeViewer
              code={fileContent}
              fill
              hidePath
              path={filePath}
              repo={{
                commitId,
                includedPaths,
                onOpenPath: openReaderPath,
                slice: sliceRef
              }}
            />
          )}
        </div>
      );
    }
  } else {
    content = (
      <SliceNotice title="Unsupported entry">
        This path cannot be displayed in reader mode.
      </SliceNotice>
    );
  }

  return (
    <div className="flex min-h-[100dvh] flex-col bg-white text-zinc-900 transition-colors duration-200 dark:bg-zinc-950 dark:text-zinc-100">
      <a
        className="sr-only focus:not-sr-only focus:fixed focus:left-4 focus:top-4 focus:z-50 focus:rounded-md focus:bg-zinc-950 focus:px-3.5 focus:py-2 focus:text-sm focus:font-semibold focus:text-white focus:outline-none focus:ring-2 focus:ring-sky-500 dark:focus:bg-white dark:focus:text-zinc-950"
        href="#reader-main"
      >
        Skip to main content
      </a>

      <ReaderHeader
        account={headerAccount}
        at={at}
        selectedPath={selectedPath}
        slice={headerSlice}
      />

      <main
        className="flex-1 px-5 py-8 outline-none sm:px-8 sm:py-12"
        id="reader-main"
        tabIndex={-1}
      >
        <div
          className={
            wideContainer
              ? "mx-auto w-full max-w-5xl"
              : "mx-auto w-full max-w-3xl"
          }
        >
          {content}
        </div>
      </main>

      <ReaderFooter
        account={headerAccount}
        at={at}
        commitId={commitId}
        selectedPath={selectedPath}
        slice={headerSlice}
      />
    </div>
  );
}
