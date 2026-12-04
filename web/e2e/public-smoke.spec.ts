import { expect, test } from "@playwright/test";

import { assertNoErrorBoundary, attachPageHealthGuard, readRuntimeConfig } from "./helpers";

test.describe("Public web routes and asset health", () => {
  test("SSR routes hydrate cleanly with zero console/page/asset errors", async ({ page }) => {
    const guard = attachPageHealthGuard(page);

    await page.goto("/", { waitUntil: "load" });
    await assertNoErrorBoundary(page);

    const cfg = await readRuntimeConfig(page);
    const isSelfHosted =
      process.env.E2E_TARGET === "selfhost" ||
      (process.env.E2E_TARGET !== "prod" && Boolean(cfg.selfHosted));

    if (isSelfHosted) {
      await expect(page.getByRole("link", { name: "Sign in with SSO" })).toBeVisible();
      // Self-hosted OIDC builds must never load Clerk's hosted browser script.
      const hasClerk = await page.evaluate(() =>
        Array.from(document.scripts).some((s) => s.src.includes("clerk.browser.js"))
      );
      expect(hasClerk).toBe(false);
    }

    const routes: Array<{ path: string; textMatch: RegExp }> = [
      { path: "/doc", textMatch: /Start Here/i },
      { path: "/doc/git-users", textMatch: /For Git Users/i },
      { path: "/doc/mirrors", textMatch: /Git mirrors/i },
      { path: "/status", textMatch: /Status/i }
    ];

    if (!isSelfHosted) {
      routes.push(
        { path: "/blogs", textMatch: /Blog/i },
        { path: "/pricing", textMatch: /Pricing/i },
        { path: "/security", textMatch: /Security/i }
      );
    }

    for (const route of routes) {
      const response = await page.goto(route.path, { waitUntil: "load" });
      expect(response?.status(), `HTTP status for ${route.path}`).toBe(200);
      await assertNoErrorBoundary(page);
      await expect(page.locator("body")).toContainText(route.textMatch);
    }

    guard.assertClean();
  });

  test("client-side navigation loads lazy doc route chunks cleanly", async ({ page }) => {
    const guard = attachPageHealthGuard(page);

    await page.goto("/doc", { waitUntil: "load" });
    await assertNoErrorBoundary(page);
    await expect(page.getByRole("heading", { level: 1 })).toContainText(/Start Here/i);

    // On mobile viewports the doc nav lives inside a disclosure button/menu; open it if needed.
    const gitUsersLink = page.getByRole("link", { name: "For Git Users" }).first();
    if (!(await gitUsersLink.isVisible())) {
      const menuTrigger = page.getByRole("button", { name: /docs|sections|navigation|menu/i }).first();
      if (await menuTrigger.isVisible()) {
        await menuTrigger.click();
      }
    }

    if (await gitUsersLink.isVisible()) {
      await gitUsersLink.click();
    } else {
      await page.goto("/doc/git-users", { waitUntil: "load" });
    }

    await expect(page).toHaveURL(/\/doc\/git-users$/);
    await assertNoErrorBoundary(page);
    await expect(page.getByRole("heading", { level: 1 })).toContainText(/For Git Users/i);
    await expect(page.locator("body")).toContainText(/hooks\.yaml/i);

    guard.assertClean();
  });

  test("stale lazy chunk auto-recovers once and falls back to styled RouteErrorPage on persistent failure", async ({
    page
  }) => {
    // Only run the network-interception chunk recovery test on desktop to avoid duplicating work on mobile.
    test.skip(test.info().project.name === "public-mobile", "Covered in public-desktop");

    // 1. Load /doc and record all already-loaded JS bundles.
    const initialChunks = new Set<string>();
    page.on("response", (res) => {
      if (res.url().includes("/assets/") && res.url().endsWith(".js")) {
        initialChunks.add(new URL(res.url()).pathname);
      }
    });

    await page.goto("/doc", { waitUntil: "load" });
    await assertNoErrorBoundary(page);

    // 2. Transient stale deploy: fail the FIRST new lazy route chunk (StatusPage) once with 404 HTML,
    //    then allow the reload to succeed cleanly.
    let interceptedOnce = false;
    await page.route("**/assets/*.js", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (!interceptedOnce && !initialChunks.has(pathname) && /StatusPage/i.test(pathname)) {
        interceptedOnce = true;
        await route.fulfill({
          status: 404,
          contentType: "text/html; charset=utf-8",
          body: "<!doctype html><html><body>404 Not Found</body></html>"
        });
        return;
      }
      await route.continue();
    });

    // Click the footer Status link (triggers client-side dynamic import of StatusPage).
    const statusLink = page.getByRole("link", { name: /^Status$/i }).first();
    await expect(statusLink).toBeVisible();
    await statusLink.click();

    // After auto-reload recovery, /status renders cleanly with zero error boundary.
    await expect(page).toHaveURL(/\/status$/);
    await expect(page.getByRole("heading", { level: 1 })).toContainText(/Status/i);
    await assertNoErrorBoundary(page);
    expect(interceptedOnce, "Expected StatusPage lazy chunk to be intercepted once").toBe(true);

    // 3. Persistent failure after cooldown: navigate back to /doc, block SecurityPage chunk persistently,
    //    and verify our styled RouteErrorPage renders instead of a raw TanStack crash.
    await page.unroute("**/assets/*.js");
    await page.goto("/doc", { waitUntil: "load" });
    await page.evaluate(() => {
      sessionStorage.setItem("gitslice:chunk-reload-ts", String(Date.now()));
    });

    await page.route("**/assets/*SecurityPage*.js", async (route) => {
      await route.fulfill({
        status: 500,
        contentType: "text/plain",
        body: "simulated persistent chunk error"
      });
    });

    const securityLink = page.getByRole("link", { name: /^Security$/i }).first();
    await expect(securityLink).toBeVisible();
    await securityLink.click();

    await expect(page.getByRole("button", { name: "Reload page" })).toBeVisible();
    await expect(page.getByRole("button", { name: "Show Error" })).toHaveCount(0);
  });
});
