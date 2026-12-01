import { auth } from "@clerk/tanstack-react-start/server";

import {
  readAgentSessionCookie,
  toPublicAgentSession,
  type AgentSessionPublic
} from "../lib/agentSession";
import {
  OIDC_AUTH_HEADER,
  type OidcSessionPublic,
  type OidcTokenResponseBody
} from "../lib/oidcSession";
import { getInternalApiBaseUrl, getPublicRuntimeConfig } from "../lib/runtimeConfig";
import { hasOidcSessionCookie, hasSessionCookie } from "../lib/sessionCookie";
import { createApiClient } from "./client";
import type { ApiClient } from "./useApi";

async function readServerCookieHeader(): Promise<string> {
  const { getRequestHeader } = await import("@tanstack/react-start/server");
  return getRequestHeader("cookie") ?? "";
}

async function readServerAgentCookie() {
  return readAgentSessionCookie(await readServerCookieHeader());
}

async function readServerOidcSession(): Promise<OidcTokenResponseBody | null> {
  const cookieHeader = await readServerCookieHeader();
  if (!hasOidcSessionCookie(cookieHeader)) {
    return null;
  }
  const base = getInternalApiBaseUrl();
  if (!base) {
    return null;
  }
  try {
    const response = await fetch(`${base}/auth/oidc/token`, {
      method: "POST",
      redirect: "follow",
      headers: {
        cookie: cookieHeader,
        [OIDC_AUTH_HEADER]: "1"
      }
    });
    if (!response.ok) {
      return null;
    }
    const body = (await response.json()) as Partial<OidcTokenResponseBody>;
    if (typeof body.token !== "string" || !body.token || !body.session?.subjectId) {
      return null;
    }
    return { token: body.token, session: body.session };
  } catch {
    return null;
  }
}

async function readServerClerkAuth() {
  if (getPublicRuntimeConfig().authProvider !== "clerk") {
    return { isAuthenticated: false as const, getToken: async () => null as string | null };
  }
  return auth();
}

// getServerOidcSession returns public metadata for an active OIDC web session
// cookie during SSR (never the raw bearer token).
export async function getServerOidcSession(): Promise<OidcSessionPublic | null> {
  if (getPublicRuntimeConfig().authProvider !== "oidc") {
    return null;
  }
  const resolved = await readServerOidcSession();
  return resolved ? resolved.session : null;
}

// getServerAgentSession returns public metadata for an active agent web session
// cookie during SSR, or null when unauthenticated or signed in via human auth.
// Never returns the raw bearer token.
export async function getServerAgentSession(): Promise<AgentSessionPublic | null> {
  if ((await readServerClerkAuth()).isAuthenticated) {
    return null;
  }
  if (getPublicRuntimeConfig().authProvider === "oidc" && (await readServerOidcSession()) !== null) {
    return null;
  }
  const session = await readServerAgentCookie();
  return session ? toPublicAgentSession(session) : null;
}

export async function createServerApiClient(
  baseUrl = getInternalApiBaseUrl()
): Promise<ApiClient> {
  const authState = await readServerClerkAuth();
  const oidcSession =
    !authState.isAuthenticated && getPublicRuntimeConfig().authProvider === "oidc"
      ? await readServerOidcSession()
      : null;
  const agentSession =
    authState.isAuthenticated || oidcSession ? null : await readServerAgentCookie();

  return createApiClient({
    baseUrl,
    // connect-web calls fetch with `redirect: "error"`, which the Cloudflare
    // Workers runtime rejects outright ("follow"/"manual" only), failing every
    // SSR RPC. The API never redirects, so following is equivalent.
    fetch: (input, init) => fetch(input, { ...init, redirect: "follow" }),
    getToken: async () => {
      if (authState.isAuthenticated) {
        return authState.getToken();
      }
      if (oidcSession) {
        return oidcSession.token;
      }
      return agentSession?.token ?? null;
    }
  });
}

// isAnonymousRequest says the request being rendered has no session at all:
// the server did not authenticate it and it carries no cookie of one.
export async function isAnonymousRequest(): Promise<boolean> {
  if (await isServerSignedIn()) {
    return false;
  }
  return !hasSessionCookie(await readServerCookieHeader());
}

// isServerSignedIn says whether the request being rendered is signed in (via
// Clerk, OIDC, or an agent web session cookie), so the server render can
// prefetch what only a signed-in viewer needs.
export async function isServerSignedIn(): Promise<boolean> {
  if ((await readServerClerkAuth()).isAuthenticated) {
    return true;
  }
  if (getPublicRuntimeConfig().authProvider === "oidc" && (await readServerOidcSession()) !== null) {
    return true;
  }
  return (await readServerAgentCookie()) !== null;
}
