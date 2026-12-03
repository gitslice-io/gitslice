// Link-preview images (/og/...), account pictures (/avatars/...), and public
// repository images (/repo-images/...) are served by the API server from the
// site's own address and cached at Cloudflare's edge, so crawlers, account
// lists, and README pages load images over the same connection without
// waiting on client JS or hitting the API on repeat views.

const imagePrefixes = ["/og/", "/avatars/", "/repo-images/"];
const repoImagePrefix = "/repo-images/";

type EdgeCache = {
  match(request: Request): Promise<Response | undefined>;
  put(request: Request, response: Response): Promise<void>;
};

export async function socialImageResponse(
  request: Request,
  apiBase: string,
  cache: EdgeCache | undefined = edgeCache()
): Promise<Response | null> {
  const url = new URL(request.url);
  if (!imagePrefixes.some((prefix) => url.pathname.startsWith(prefix)) || !apiBase) {
    return null;
  }
  if (request.method !== "GET" && request.method !== "HEAD") {
    return new Response("method not allowed", { status: 405 });
  }
  // /repo-images/ paths are already pinned to an immutable commit, so ignore
  // arbitrary query strings to avoid splitting the edge cache.
  const search = url.pathname.startsWith(repoImagePrefix) ? "" : url.search;
  // One cache entry per image and version, whatever the method or headers.
  const key = new Request(`${url.origin}${url.pathname}${search}`, { method: "GET" });
  const cached = await cache?.match(key);
  if (cached) {
    return request.method === "HEAD" ? new Response(null, cached) : cached;
  }
  const upstream = await fetch(`${apiBase.replace(/\/+$/, "")}${url.pathname}${search}`, {
    redirect: "follow"
  });
  const response = new Response(upstream.body, upstream);
  if (upstream.ok && cache) {
    await cache.put(key, response.clone());
  }
  return request.method === "HEAD" ? new Response(null, response) : response;
}

function edgeCache(): EdgeCache | undefined {
  const caches = (globalThis as { caches?: { default?: EdgeCache } }).caches;
  return caches?.default;
}
