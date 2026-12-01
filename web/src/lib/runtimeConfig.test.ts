import { afterEach, describe, expect, it } from "vitest";

import {
  getInternalApiBaseUrl,
  getPublicRuntimeConfig,
  serializeRuntimeConfigScript
} from "./runtimeConfig";

describe("runtimeConfig", () => {
  const nodeEnv = () =>
    (globalThis as { process?: { env?: Record<string, string | undefined> } }).process!.env!;
  const prevEnv = { ...nodeEnv() };

  afterEach(() => {
    const env = nodeEnv();
    for (const key of [
      "PUBLIC_API_BASE_URL",
      "INTERNAL_API_BASE_URL",
      "PUBLIC_GITSLICE_GIT_HTTP_BASE_URL",
      "PUBLIC_AUTH_PROVIDER",
      "PUBLIC_SELF_HOSTED",
      "PUBLIC_CLERK_PUBLISHABLE_KEY"
    ]) {
      if (prevEnv[key] === undefined) {
        delete env[key];
      } else {
        env[key] = prevEnv[key];
      }
    }
  });

  it("reads self-hosted OIDC runtime config from process.env on the server", () => {
    const env = nodeEnv();
    env.PUBLIC_API_BASE_URL = "https://gitslice.corp.internal/";
    env.INTERNAL_API_BASE_URL = "http://gitslice-server:8080/";
    env.PUBLIC_AUTH_PROVIDER = "oidc";

    const cfg = getPublicRuntimeConfig();
    expect(cfg.apiBaseUrl).toBe("https://gitslice.corp.internal");
    expect(cfg.authProvider).toBe("oidc");
    expect(cfg.selfHosted).toBe(true);
    expect(getInternalApiBaseUrl()).toBe("http://gitslice-server:8080");
  });

  it("safely escapes script-breaking characters when serializing window.__GITSLICE_CONFIG__", () => {
    const script = serializeRuntimeConfigScript({
      apiBaseUrl: "https://api.example.com/</script><img",
      gitHttpBaseUrl: "",
      authProvider: "oidc",
      selfHosted: true,
      clerkPublishableKey: ""
    });
    expect(script).not.toContain("</script>");
    expect(script).toContain("\\u003c/script\\u003e");
  });
});
