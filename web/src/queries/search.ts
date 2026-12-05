import { queryOptions } from "@tanstack/react-query";

import type { SliceRef } from "../api/types";
import type { ApiClient } from "../api/useApi";

export interface CodeSearchQueryParams {
  query: string;
  slice?: SliceRef;
  account?: string;
  pathPrefix?: string;
  glob?: string;
  regex: boolean;
  caseSensitive: boolean;
  includeIgnored: boolean;
  signedIn: boolean;
  maxResults?: number;
}

export function codeSearchQueryKey(params: CodeSearchQueryParams) {
  return [
    "codeSearch",
    params.query,
    params.slice ? `${params.slice.account ?? ""}:${params.slice.slice ?? ""}` : "",
    params.account ?? "",
    params.pathPrefix ?? "",
    params.glob ?? "",
    params.regex,
    params.caseSensitive,
    params.includeIgnored,
    params.signedIn
  ] as const;
}

export function codeSearchQuery(
  api: Pick<ApiClient, "searchCode">,
  params: CodeSearchQueryParams
) {
  return queryOptions({
    queryKey: codeSearchQueryKey(params),
    queryFn: () =>
      api.searchCode({
        query: params.query,
        ...(params.slice ? { slice: params.slice } : {}),
        ...(!params.slice && params.account ? { account: params.account } : {}),
        ...(params.pathPrefix ? { pathPrefix: params.pathPrefix } : {}),
        ...(params.glob ? { glob: params.glob } : {}),
        regex: params.regex,
        caseSensitive: params.caseSensitive,
        includeIgnored: params.includeIgnored,
        maxResults: params.maxResults ?? 100
      }),
    retry: false,
    staleTime: 15_000
  });
}
