import { expect, type Page } from "@playwright/test";

export interface PageHealthGuard {
  assertClean: () => void;
  consoleErrors: string[];
  failedAssets: string[];
  pageErrors: string[];
}

export function attachPageHealthGuard(
  page: Page,
  options?: { allowAssetFailure?: RegExp }
): PageHealthGuard {
  const pageErrors: string[] = [];
  const consoleErrors: string[] = [];
  const failedAssets: string[] = [];

  page.on("pageerror", (error) => {
    pageErrors.push(error.message || String(error));
  });

  page.on("console", (msg) => {
    if (msg.type() !== "error") {
      return;
    }
    const text = msg.text();
    const locUrl = msg.location().url || "";
    // Signed-out OIDC pages probe POST /auth/oidc/token to check for an HttpOnly
    // session cookie; a 401 response there is expected when no user is signed in.
    if (locUrl.includes("/auth/oidc/token") && text.includes("401")) {
      return;
    }
    if (options?.allowAssetFailure && options.allowAssetFailure.test(text)) {
      return;
    }
    consoleErrors.push(text);
  });

  page.on("response", (response) => {
    const url = response.url();
    if (!url.includes("/assets/")) {
      return;
    }
    if (response.status() >= 400) {
      if (options?.allowAssetFailure && options.allowAssetFailure.test(url)) {
        return;
      }
      failedAssets.push(`${response.status()} ${url}`);
    }
  });

  return {
    pageErrors,
    consoleErrors,
    failedAssets,
    assertClean() {
      expect(pageErrors, `Uncaught page errors:\n${pageErrors.join("\n")}`).toEqual([]);
      expect(consoleErrors, `Console errors:\n${consoleErrors.join("\n")}`).toEqual([]);
      expect(failedAssets, `Failed /assets/* responses:\n${failedAssets.join("\n")}`).toEqual([]);
    }
  };
}

export async function assertNoErrorBoundary(page: Page): Promise<void> {
  const bodyText = await page.locator("body").innerText();
  expect(bodyText, "Page rendered an error boundary").not.toContain("Something went wrong");
  expect(bodyText, "Page rendered stale-chunk error fallback").not.toContain(
    "A newer version of Gitslice is live"
  );
  // Also fail if TanStack's default raw error button ever appears.
  await expect(page.getByRole("button", { name: "Show Error" })).toHaveCount(0);
}

export async function readRuntimeConfig(page: Page): Promise<{
  authProvider?: string;
  selfHosted?: boolean;
}> {
  return page.evaluate(() => {
    const cfg = (window as unknown as { __GITSLICE_CONFIG__?: Record<string, unknown> })
      .__GITSLICE_CONFIG__;
    return {
      authProvider: typeof cfg?.authProvider === "string" ? cfg.authProvider : undefined,
      selfHosted: Boolean(cfg?.selfHosted)
    };
  });
}
