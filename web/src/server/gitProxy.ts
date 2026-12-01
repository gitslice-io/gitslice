import { getInternalApiBaseUrl } from "../lib/runtimeConfig";

export function gitProxyTarget(request: Request): string | null {
  const url = new URL(request.url);
  if (url.pathname !== "/git" && !url.pathname.startsWith("/git/")) {
    return null;
  }

  const base = getInternalApiBaseUrl();
  if (!base) {
    return null;
  }

  return `${base}${url.pathname}${url.search}`;
}
