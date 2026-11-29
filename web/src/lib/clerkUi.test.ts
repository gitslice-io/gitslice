// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

import { CLERK_UI_ATTRIBUTE, clerkUiInDocument, clerkUiWanted, reloadForClerkUi } from "./clerkUi";

describe("clerkUiWanted", () => {
  it("is wanted on the pages that show Clerk's cards", () => {
    for (const path of ["/login", "/login/sso-callback", "/signup", "/signup/verify", "/cli-login"]) {
      expect(clerkUiWanted(path, ""), path).toBe(true);
    }
  });

  it("is not wanted by a visitor with no session on any other page", () => {
    for (const path of ["/", "/doc", "/blogs/x", "/slices/a/b", "/cs/123", "/loginx", "/accounts/login"]) {
      expect(clerkUiWanted(path, "gitslice_welcome=1; __client_uat=0"), path).toBe(false);
    }
  });

  it("is wanted wherever the request may be signed in with Clerk, but not for agent-only sessions", () => {
    expect(clerkUiWanted("/slices/a/b", "__session=abc")).toBe(true);
    expect(clerkUiWanted("/", "__client_uat=1790000000")).toBe(true);
    expect(clerkUiWanted("/slices/a/b", "gs_agent_session=eyJ0b2tlbiI6Imdza18xIn0")).toBe(false);
    expect(clerkUiWanted("/agent-login", "")).toBe(false);
  });
});

describe("clerkUiInDocument", () => {
  afterEach(() => {
    document.documentElement.removeAttribute(CLERK_UI_ATTRIBUTE);
    window.sessionStorage.clear();
    vi.restoreAllMocks();
  });

  it("is true unless the server said the document has none", () => {
    expect(clerkUiInDocument()).toBe(true);
    document.documentElement.setAttribute(CLERK_UI_ATTRIBUTE, "1");
    expect(clerkUiInDocument()).toBe(true);
    document.documentElement.setAttribute(CLERK_UI_ATTRIBUTE, "0");
    expect(clerkUiInDocument()).toBe(false);
  });

  it("clears the reload guard whenever Clerk UI is present so later sign-outs can reload again", () => {
    const reloadSpy = vi.fn();
    const origLocation = window.location;
    Object.defineProperty(window, "location", {
      configurable: true,
      value: { ...origLocation, pathname: "/login", search: "", reload: reloadSpy }
    });

    try {
      // First visit without Clerk UI triggers a reload and sets the guard.
      document.documentElement.setAttribute(CLERK_UI_ATTRIBUTE, "0");
      expect(reloadForClerkUi()).toBe(true);
      expect(reloadSpy).toHaveBeenCalledTimes(1);
      // Duplicate reload on the same address while still missing Clerk UI is blocked.
      expect(reloadForClerkUi()).toBe(false);

      // Once the reloaded document includes Clerk UI, the guard is cleared.
      document.documentElement.setAttribute(CLERK_UI_ATTRIBUTE, "1");
      expect(clerkUiInDocument()).toBe(true);

      // A second sign-out landing on a document without Clerk UI reloads cleanly again.
      document.documentElement.setAttribute(CLERK_UI_ATTRIBUTE, "0");
      expect(reloadForClerkUi()).toBe(true);
      expect(reloadSpy).toHaveBeenCalledTimes(2);
    } finally {
      Object.defineProperty(window, "location", {
        configurable: true,
        value: origLocation
      });
    }
  });
});
