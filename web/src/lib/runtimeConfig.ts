export type WebAuthProvider = "clerk" | "oidc";

export interface PublicRuntimeConfig {
  apiBaseUrl: string;
  gitHttpBaseUrl: string;
  authProvider: WebAuthProvider;
  selfHosted: boolean;
  clerkPublishableKey: string;
}

declare global {
  interface Window {
    __GITSLICE_CONFIG__?: Partial<PublicRuntimeConfig>;
  }
}

function readNodeEnv(name: string): string | undefined {
  const proc = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process;
  return proc?.env?.[name];
}

function readMetaEnv(name: string): string | undefined {
  const env = import.meta.env as unknown as Record<string, string | undefined>;
  return env?.[name];
}

function firstNonEmpty(...values: (string | undefined)[]): string {
  for (const v of values) {
    if (typeof v === "string" && v.trim() !== "") {
      return v.trim();
    }
  }
  return "";
}

function parseBoolFlag(raw: string): boolean | undefined {
  const normalized = raw.trim().toLowerCase();
  if (normalized === "1" || normalized === "true" || normalized === "yes" || normalized === "on") {
    return true;
  }
  if (normalized === "0" || normalized === "false" || normalized === "no" || normalized === "off") {
    return false;
  }
  return undefined;
}

function normalizeAuthProvider(raw: string): WebAuthProvider {
  return raw.trim().toLowerCase() === "oidc" ? "oidc" : "clerk";
}

// getPublicRuntimeConfig returns the safe browser-visible configuration.
// On SSR it reads Node process.env first (falling back to build-time VITE_*);
// in the browser it reads the SSR-injected window.__GITSLICE_CONFIG__ payload
// first so one prebuilt web container image works for any self-hosted domain.
export function getPublicRuntimeConfig(): PublicRuntimeConfig {
  if (typeof window !== "undefined" && window.__GITSLICE_CONFIG__) {
    const win = window.__GITSLICE_CONFIG__;
    const authProvider = normalizeAuthProvider(
      win.authProvider ?? firstNonEmpty(readMetaEnv("VITE_AUTH_PROVIDER"), "clerk")
    );
    const selfHosted =
      typeof win.selfHosted === "boolean"
        ? win.selfHosted
        : parseBoolFlag(firstNonEmpty(readMetaEnv("VITE_SELF_HOSTED"))) ?? authProvider === "oidc";
    return {
      apiBaseUrl: (win.apiBaseUrl ?? readMetaEnv("VITE_API_BASE_URL") ?? "").replace(/\/+$/, ""),
      gitHttpBaseUrl: (
        win.gitHttpBaseUrl ??
        readMetaEnv("VITE_GITSLICE_GIT_HTTP_BASE_URL") ??
        ""
      ).replace(/\/+$/, ""),
      authProvider,
      selfHosted,
      clerkPublishableKey:
        win.clerkPublishableKey ?? readMetaEnv("VITE_CLERK_PUBLISHABLE_KEY") ?? ""
    };
  }

  const authProvider = normalizeAuthProvider(
    firstNonEmpty(readNodeEnv("PUBLIC_AUTH_PROVIDER"), readMetaEnv("VITE_AUTH_PROVIDER"), "clerk")
  );
  const explicitSelfHosted = parseBoolFlag(
    firstNonEmpty(readNodeEnv("PUBLIC_SELF_HOSTED"), readMetaEnv("VITE_SELF_HOSTED"))
  );
  const apiBaseUrl = firstNonEmpty(
    readNodeEnv("PUBLIC_API_BASE_URL"),
    readMetaEnv("VITE_API_BASE_URL")
  ).replace(/\/+$/, "");
  const gitHttpBaseUrl = firstNonEmpty(
    readNodeEnv("PUBLIC_GITSLICE_GIT_HTTP_BASE_URL"),
    readMetaEnv("VITE_GITSLICE_GIT_HTTP_BASE_URL")
  ).replace(/\/+$/, "");
  const clerkPublishableKey = firstNonEmpty(
    readNodeEnv("PUBLIC_CLERK_PUBLISHABLE_KEY"),
    readMetaEnv("VITE_CLERK_PUBLISHABLE_KEY")
  );

  return {
    apiBaseUrl,
    gitHttpBaseUrl,
    authProvider,
    selfHosted: explicitSelfHosted ?? authProvider === "oidc",
    clerkPublishableKey
  };
}

// getInternalApiBaseUrl returns the backend URL used by server-side loaders
// and same-origin reverse proxies (/auth/oidc/*, /auth/agent/*, /git/*, /mcp).
// In Kubernetes/Docker Compose, INTERNAL_API_BASE_URL points directly at the
// internal gitslice-server Service so SSR traffic avoids hairpinning TLS.
export function getInternalApiBaseUrl(): string {
  return firstNonEmpty(
    readNodeEnv("INTERNAL_API_BASE_URL"),
    readNodeEnv("PUBLIC_API_BASE_URL"),
    readMetaEnv("VITE_API_BASE_URL")
  ).replace(/\/+$/, "");
}

// serializeRuntimeConfigScript produces an inline <script> body that hydrates
// window.__GITSLICE_CONFIG__ before client JS runs.
export function serializeRuntimeConfigScript(config: PublicRuntimeConfig): string {
  const safeJson = JSON.stringify(config)
    .replace(/</g, "\\u003c")
    .replace(/>/g, "\\u003e")
    .replace(/&/g, "\\u0026")
    .replace(/\u2028/g, "\\u2028")
    .replace(/\u2029/g, "\\u2029");
  return `window.__GITSLICE_CONFIG__=${safeJson};`;
}
