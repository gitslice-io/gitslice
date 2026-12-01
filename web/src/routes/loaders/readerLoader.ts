import { isNotFound } from "@tanstack/react-router";
import type { QueryClient } from "@tanstack/react-query";

import type { Slice } from "../../api/types";
import type { ApiClient } from "../../api/useApi";
import {
  findNestedReadme,
  findReadmeEntry,
  onlyDirectory,
  README_MAX_BYTES
} from "../../lib/readme";
import {
  extractHtmlSummary,
  extractHtmlTitle,
  isMarkdownFilePath,
  readerPathFromSplat
} from "../../lib/readerRoutes";
import {
  isSliceProjectionDirectoryPath,
  normalizeRepositoryPath
} from "../../lib/repoPaths";
import type { ReaderSocial } from "../../lib/socialMeta";
import { nestedReadmeQueryKey } from "../../queries/repository";
import {
  globalRefQuery,
  sliceDirectoryQuery,
  sliceFileQuery,
  slicePathQuery,
  sliceRefKey,
  sliceRefQuery,
  sliceRenderedFileQuery,
  sliceRenderedFileQueryKey
} from "../../queries/slices";
import { lookupOrNotFound } from "../layouts";
import { SLICE_PATH_PREFETCH_BUDGET_MS } from "./sliceDetailLoader";

export function readerSocial(
  slice: Slice,
  params: { account: string; slice: string },
  path: string,
  origin: string,
  extra?: { at?: string; documentSummary?: string; documentTitle?: string }
): ReaderSocial {
  return {
    account: slice.ref?.account || params.account,
    slice: slice.ref?.slice || params.slice,
    description: slice.description ?? "",
    path,
    origin,
    ...(extra?.at ? { at: extra.at } : {}),
    ...(extra?.documentTitle ? { documentTitle: extra.documentTitle } : {}),
    ...(extra?.documentSummary ? { documentSummary: extra.documentSummary } : {})
  };
}

export interface PrefetchReaderOptions {
  queryClient: QueryClient;
  api: ApiClient;
  account: string;
  slice: string;
  selectedPath: string;
  at?: string;
  origin: string;
  lookup?: <T>(fn: () => Promise<T>) => Promise<T>;
  budgetMs?: number;
}

export async function prefetchReaderSSR({
  queryClient,
  api,
  account,
  slice: sliceName,
  selectedPath,
  at = "",
  origin,
  lookup = lookupOrNotFound,
  budgetMs = SLICE_PATH_PREFETCH_BUDGET_MS
}: PrefetchReaderOptions): Promise<ReaderSocial | undefined> {
  const ref = { account, slice: sliceName };
  const [slice, latest] = await Promise.all([
    lookup(() => queryClient.ensureQueryData(sliceRefQuery(api, account, sliceName))),
    at ? Promise.resolve(undefined) : queryClient.ensureQueryData(globalRefQuery(api))
  ]);

  let documentTitle = "";
  let documentSummary = "";

  const commitId = at || (latest?.commitId ?? "");
  const sliceRef = slice.ref ?? ref;
  const includedPaths = slice.definition?.includedPaths ?? [];

  if (!commitId) {
    return readerSocial(slice, { account, slice: sliceName }, selectedPath, origin, { at });
  }

  const recordRenderedMeta = (html: string | undefined) => {
    if (!html) {
      return;
    }
    documentTitle = extractHtmlTitle(html);
    documentSummary = extractHtmlSummary(html);
  };

  const listing = (path: string) =>
    queryClient.ensureQueryData(
      sliceDirectoryQuery(api, sliceRef, commitId, path, {
        allowMissingDirectory: isSliceProjectionDirectoryPath(path, includedPaths)
      })
    );

  const loadFolderReadme = async (path: string) => {
    const entries = await listing(path);
    const readme = await findNestedReadme(entries, listing);
    const only = findReadmeEntry(entries) ? undefined : onlyDirectory(entries);
    if (only) {
      queryClient.setQueryData(
        nestedReadmeQueryKey(sliceRef, commitId, normalizeRepositoryPath(only.path ?? "")),
        readme ?? null
      );
    }
    if (!readme) {
      return;
    }
    const readmePath = normalizeRepositoryPath(readme.path ?? "");
    if (Number(readme.size ?? 0) > README_MAX_BYTES) {
      await queryClient.ensureQueryData(sliceFileQuery(api, sliceRef, commitId, readmePath));
      return;
    }
    try {
      const rendered = await queryClient.ensureQueryData(
        sliceRenderedFileQuery(api, sliceRef, commitId, readmePath)
      );
      recordRenderedMeta(rendered?.html);
    } catch {
      await queryClient.ensureQueryData(sliceFileQuery(api, sliceRef, commitId, readmePath));
    }
  };

  const work: Promise<unknown>[] = [];

  if (selectedPath && !isSliceProjectionDirectoryPath(selectedPath, includedPaths)) {
    const looksMarkdown = isMarkdownFilePath(selectedPath);
    const optimisticRenderKey = sliceRenderedFileQueryKey(sliceRef, commitId, selectedPath);
    if (looksMarkdown) {
      void queryClient
        .prefetchQuery(sliceRenderedFileQuery(api, sliceRef, commitId, selectedPath))
        .catch(() => undefined);
    } else if (/[^/]\.[^/]+$/.test(selectedPath)) {
      void queryClient
        .prefetchQuery(sliceFileQuery(api, sliceRef, commitId, selectedPath))
        .catch(() => undefined);
    } else {
      void listing(selectedPath).catch(() => undefined);
    }

    work.push(
      queryClient
        .ensureQueryData(slicePathQuery(api, sliceRef, commitId, selectedPath))
        .then(async (resolved): Promise<void> => {
          const kind = resolved.entry?.kind;
          if (kind === "ENTRY_KIND_DIRECTORY") {
            if (looksMarkdown) {
              queryClient.removeQueries({ exact: true, queryKey: optimisticRenderKey });
            }
            await loadFolderReadme(selectedPath);
            return;
          }
          if (kind === "ENTRY_KIND_FILE") {
            const filePath = normalizeRepositoryPath(resolved.entry?.path ?? selectedPath);
            const tooLargeForRender = Number(resolved.entry?.size ?? 0) > README_MAX_BYTES;
            if (isMarkdownFilePath(filePath) && !tooLargeForRender) {
              try {
                const rendered = await queryClient.ensureQueryData(
                  sliceRenderedFileQuery(api, sliceRef, commitId, filePath)
                );
                recordRenderedMeta(rendered?.html);
                return;
              } catch {
                // Fall back to reading raw bytes if RenderFile rejects the file.
              }
            }
            if (looksMarkdown) {
              queryClient.removeQueries({ exact: true, queryKey: optimisticRenderKey });
            }
            await queryClient.ensureQueryData(sliceFileQuery(api, sliceRef, commitId, filePath));
          }
        })
    );
  } else {
    work.push(loadFolderReadme(selectedPath));
  }

  await Promise.race([
    Promise.allSettled(work),
    new Promise((resolve) => setTimeout(resolve, budgetMs))
  ]);

  return readerSocial(slice, { account, slice: sliceName }, selectedPath, origin, {
    at,
    documentSummary,
    documentTitle
  });
}

export async function loadReaderPage({
  context,
  deps,
  params
}: {
  context: { queryClient: QueryClient };
  deps: { at?: string };
  params: { account: string; slice: string; _splat?: string };
}): Promise<{ social: ReaderSocial | undefined }> {
  const selectedPath = readerPathFromSplat(params._splat);
  let social: ReaderSocial | undefined;
  if (!import.meta.env.SSR && params.account && params.slice) {
    const known = context.queryClient.getQueryData(sliceRefKey(params.account, params.slice));
    if (known) {
      social = readerSocial(known, params, selectedPath, window.location.origin, {
        at: deps.at
      });
    }
  }
  if (import.meta.env.SSR && params.account && params.slice) {
    try {
      const { createServerApiClient } = await import("../../api/serverApi");
      const { getRequestUrl } = await import("@tanstack/react-start/server");
      const api = await createServerApiClient();
      social = await prefetchReaderSSR({
        queryClient: context.queryClient,
        api,
        account: params.account,
        slice: params.slice,
        selectedPath,
        at: deps.at,
        origin: getRequestUrl().origin
      });
    } catch (error) {
      if (isNotFound(error)) {
        throw error;
      }
    }
  }
  return { social };
}
