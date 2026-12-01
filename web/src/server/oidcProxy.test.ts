import { afterEach, describe, expect, it, vi } from "vitest";

import { handleOidcProxyRequest } from "./oidcProxy";

describe("handleOidcProxyRequest", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("ignores non-OIDC paths", async () => {
    const res = await handleOidcProxyRequest(
      new Request("https://gitslice.corp/slices"),
      "http://gitslice-server:8080"
    );
    expect(res).toBeNull();
  });

  it("proxies /auth/oidc/* to internal backend with forwarded headers and preserves Set-Cookie", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(null, {
        status: 302,
        headers: {
          Location: "https://idp.corp/authorize?state=1",
          "Set-Cookie": "gs_oidc_state=abc; Path=/; HttpOnly; SameSite=Lax"
        }
      })
    );

    const res = await handleOidcProxyRequest(
      new Request("https://gitslice.corp/auth/oidc/login?return_to=%2Fslices", {
        headers: { cookie: "other=1" }
      }),
      "http://gitslice-server:8080/"
    );

    expect(res).not.toBeNull();
    expect(res!.status).toBe(302);
    expect(res!.headers.get("location")).toBe("https://idp.corp/authorize?state=1");
    expect(res!.headers.get("set-cookie")).toContain("gs_oidc_state=abc");
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [target, init] = fetchSpy.mock.calls[0];
    expect(target).toBe("http://gitslice-server:8080/auth/oidc/login?return_to=%2Fslices");
    const forwarded = init?.headers as Headers;
    expect(forwarded.get("x-forwarded-host")).toBe("gitslice.corp");
    expect(forwarded.get("x-forwarded-proto")).toBe("https");
    expect(forwarded.get("cookie")).toBe("other=1");
  });
});
