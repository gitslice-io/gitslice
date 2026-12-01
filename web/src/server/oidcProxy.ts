// Proxies same-origin /auth/oidc/* requests to gitslice-server so OIDC state
// and session cookies stay HttpOnly on the web origin while all OIDC client
// secrets live strictly on gitslice-server.
export async function handleOidcProxyRequest(
  request: Request,
  apiBaseUrl: string
): Promise<Response | null> {
  const url = new URL(request.url);
  if (url.pathname !== "/auth/oidc" && !url.pathname.startsWith("/auth/oidc/")) {
    return null;
  }
  const base = apiBaseUrl.replace(/\/+$/, "");
  if (!base) {
    return new Response(JSON.stringify({ error: "API backend URL is not configured" }), {
      status: 503,
      headers: {
        "Cache-Control": "no-store",
        "Content-Type": "application/json"
      }
    });
  }

  const target = `${base}${url.pathname}${url.search}`;
  const headers = new Headers();
  for (const name of [
    "accept",
    "content-type",
    "cookie",
    "origin",
    "sec-fetch-site",
    "user-agent",
    "x-gitslice-oidc-auth"
  ]) {
    const val = request.headers.get(name);
    if (val) {
      headers.set(name, val);
    }
  }
  headers.set("x-forwarded-host", request.headers.get("x-forwarded-host") || url.host);
  headers.set(
    "x-forwarded-proto",
    request.headers.get("x-forwarded-proto") || url.protocol.replace(/:$/, "")
  );

  const init: RequestInit & { duplex?: "half" } = {
    method: request.method,
    headers,
    redirect: "manual"
  };
  if (request.method !== "GET" && request.method !== "HEAD" && request.body !== null) {
    init.body = request.body;
    init.duplex = "half";
  }

  const upstream = await fetch(target, init);
  const outHeaders = new Headers();
  upstream.headers.forEach((value, key) => {
    const lower = key.toLowerCase();
    if (lower === "set-cookie" || lower === "transfer-encoding" || lower === "content-encoding") {
      return;
    }
    outHeaders.append(key, value);
  });
  const getSetCookie = (upstream.headers as Headers & { getSetCookie?: () => string[] }).getSetCookie;
  if (typeof getSetCookie === "function") {
    for (const cookie of getSetCookie.call(upstream.headers)) {
      outHeaders.append("set-cookie", cookie);
    }
  } else {
    const single = upstream.headers.get("set-cookie");
    if (single) {
      outHeaders.append("set-cookie", single);
    }
  }
  if (!outHeaders.has("cache-control")) {
    outHeaders.set("cache-control", "no-store");
  }
  return new Response(upstream.body, {
    status: upstream.status,
    statusText: upstream.statusText,
    headers: outHeaders
  });
}
