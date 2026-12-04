import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { expect, test } from "@playwright/test";

import { assertNoErrorBoundary, attachPageHealthGuard } from "./helpers";

const baseURL = (process.env.E2E_BASE_URL || "http://localhost:8080").replace(/\/+$/, "");
const serverAddr = process.env.E2E_SERVER_ADDR || new URL(baseURL).host;
const oidcEmail = process.env.OIDC_TEST_EMAIL || "admin@example.com";
const oidcPassword = process.env.OIDC_TEST_PASSWORD || "password";

let gsBinaryPath = "";
let tempRoot = "";
let noopBrowserBinDir = "";

function buildCleanCliEnv(homeDir: string): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...process.env };
  for (const key of [
    "GS_SERVER_ADDR",
    "GITSLICE_GRPC_ADDR",
    "GITSLICE_SERVER_ADDR",
    "GS_WEB_URL",
    "GITSLICE_WEB_URL",
    "GS_GATEWAY_URL",
    "GITSLICE_GATEWAY_URL",
    "GS_CLIENT_CACHE_DIR",
    "GITSLICE_CLIENT_CACHE_DIR",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy"
  ]) {
    delete env[key];
  }
  env.HOME = homeDir;
  env.GS_SERVER_ADDR = serverAddr;
  env.GS_WEB_URL = baseURL;
  env.GS_INSECURE = "1";
  env.GS_NO_UPDATE_CHECK = "1";
  env.GS_DISABLE_SELF_UPDATE = "1";
  env.NO_COLOR = "1";
  env.TERM = "dumb";
  // Prepend no-op `open`/`xdg-open` shims so `gs auth login` never launches a desktop browser tab.
  env.PATH = `${noopBrowserBinDir}${path.delimiter}${env.PATH || ""}`;
  return env;
}

function runGS(homeDir: string, cwd: string, args: string[]): string {
  return execFileSync(gsBinaryPath, args, {
    cwd,
    env: buildCleanCliEnv(homeDir),
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"]
  });
}

test.describe("Self-hosted stack full E2E (OIDC + gs CLI + Web UI)", () => {
  test.beforeAll(() => {
    tempRoot = fs.mkdtempSync(path.join(os.tmpdir(), "gitslice-web-e2e-"));
    noopBrowserBinDir = path.join(tempRoot, "bin");
    fs.mkdirSync(noopBrowserBinDir, { recursive: true });
    for (const tool of ["open", "xdg-open"]) {
      const shim = path.join(noopBrowserBinDir, tool);
      fs.writeFileSync(shim, "#!/bin/sh\nexit 0\n", { mode: 0o755 });
    }

    if (process.env.E2E_GS_BIN && fs.existsSync(process.env.E2E_GS_BIN)) {
      gsBinaryPath = process.env.E2E_GS_BIN;
      return;
    }

    const repoRoot = path.resolve(process.cwd(), "..");
    gsBinaryPath = path.join(tempRoot, "gs");
    execFileSync("go", ["build", "-o", gsBinaryPath, "./cmd/gs"], {
      cwd: repoRoot,
      stdio: "inherit"
    });
  });

  test.afterAll(() => {
    if (tempRoot) {
      fs.rmSync(tempRoot, { recursive: true, force: true });
    }
  });

  test("Dex OIDC login -> gs auth login browser approval -> CLI submit -> Web slice & diff -> OIDC logout", async ({
    page
  }) => {
    const guard = attachPageHealthGuard(page);
    const cliHome = fs.mkdtempSync(path.join(tempRoot, "home-"));
    const workDir = fs.mkdtempSync(path.join(tempRoot, "ws-"));
    const runId = `${Date.now().toString(36)}-${Math.floor(Math.random() * 10_000)}`;

    // 1. Open self-hosted portal and click Sign in with SSO -> Dex login form.
    await page.goto("/", { waitUntil: "load" });
    await assertNoErrorBoundary(page);
    await expect(page.getByRole("link", { name: "Sign in with SSO" })).toBeVisible();
    await page.getByRole("link", { name: "Sign in with SSO" }).click();

    await page.waitForURL(/\/dex\//);
    await page.locator('input[name="login"]').fill(oidcEmail);
    await page.locator('input[name="password"]').fill(oidcPassword);
    await page.locator('button[type="submit"]').click();

    // Redirected back to Gitslice. If this is a brand-new database, complete username selection.
    await page.waitForURL((url) => url.origin === new URL(baseURL).origin && !url.pathname.startsWith("/dex"));
    await page.waitForLoadState("load");

    const chooseUsernameHeading = page.getByRole("heading", { name: "Choose your username" });
    if (await chooseUsernameHeading.isVisible().catch(() => false)) {
      await page.getByLabel("Username").fill("selfhost-admin");
      const submitBtn = page.locator('button[type="submit"]');
      await expect(submitBtn).toBeEnabled();
      await submitBtn.click();
      await expect(chooseUsernameHeading).toBeHidden();
    }

    // Verify signed-in OIDC account menu is visible.
    const accountMenuTrigger = page.locator('button[aria-label^="Account menu:"]');
    await expect(accountMenuTrigger).toBeVisible();
    await assertNoErrorBoundary(page);

    // 2. Start real `gs auth login` in the background, open its printed /cli-login?code=... URL
    //    in this signed-in browser session, and verify both browser approval and CLI completion.
    const cliLoginProc = spawn(
      gsBinaryPath,
      ["auth", "login", "--server", serverAddr, "--web-url", baseURL],
      {
        env: buildCleanCliEnv(cliHome),
        stdio: ["ignore", "pipe", "pipe"]
      }
    );

    let loginOutput = "";
    const approvalUrl = await new Promise<string>((resolve, reject) => {
      const timeout = setTimeout(() => {
        cliLoginProc.kill("SIGTERM");
        reject(new Error(`Timed out waiting for gs auth login URL. Output:\n${loginOutput}`));
      }, 20_000);

      const onChunk = (chunk: Buffer) => {
        loginOutput += chunk.toString("utf8");
        const match = loginOutput.match(/(https?:\/\/[^\s]+\/cli-login\?code=[^\s]+)/);
        if (match) {
          clearTimeout(timeout);
          resolve(match[1]);
        }
      };
      cliLoginProc.stdout.on("data", onChunk);
      cliLoginProc.stderr.on("data", onChunk);
      cliLoginProc.once("exit", (code) => {
        clearTimeout(timeout);
        reject(new Error(`gs auth login exited early (${code}). Output:\n${loginOutput}`));
      });
    });

    const cliExitPromise = new Promise<number>((resolve, reject) => {
      cliLoginProc.once("error", reject);
      cliLoginProc.once("exit", (code) => resolve(code ?? 1));
    });

    await page.goto(approvalUrl, { waitUntil: "load" });
    await expect(page.getByText(/Authorization complete/i)).toBeVisible();
    await assertNoErrorBoundary(page);

    const cliExitCode = await cliExitPromise;
    expect(cliExitCode, `gs auth login failed:\n${loginOutput}`).toBe(0);

    // 3. Use the browser-approved `gs` CLI session to create a slice, submit a file, and inspect it in Web UI.
    const authStatus = JSON.parse(runGS(cliHome, workDir, ["auth", "status", "--json"])) as {
      accounts?: string[];
      signed_in?: boolean;
    };
    expect(authStatus.signed_in).toBe(true);
    const account = authStatus.accounts?.[0];
    expect(account, "Expected signed-in user to have an account").toBeTruthy();

    const sliceName = `web-e2e-${runId}`;
    const sliceRef = `${account}/${sliceName}`;
    const slicePath = `/${account}/${sliceName}`;
    const fileName = `hello-${runId}.md`;
    const fileMarker = `Playwright self-host E2E content ${runId}`;
    const csTitle = `Playwright E2E submit ${runId}`;

    runGS(cliHome, workDir, [
      "slice",
      "create",
      sliceRef,
      "--include",
      slicePath,
      "--visibility",
      "private",
      "--description",
      "Playwright browser + CLI round-trip test slice"
    ]);

    try {
      const wsDir = path.join(workDir, "checkout");
      fs.mkdirSync(wsDir, { recursive: true });
      runGS(cliHome, workDir, ["init", sliceRef, wsDir]);

      const sliceDir = path.join(wsDir, account, sliceName);
      fs.mkdirSync(sliceDir, { recursive: true });
      fs.writeFileSync(
        path.join(sliceDir, fileName),
        `# Self-Hosted Web E2E\n\n${fileMarker}\n`,
        "utf8"
      );

      const createSubmitRaw = runGS(cliHome, wsDir, [
        "create",
        "--all",
        "--message",
        csTitle,
        "--submit",
        "--json"
      ]);
      const createSubmit = JSON.parse(createSubmitRaw) as {
        changeset_id?: string;
        submit?: { status?: string };
      };
      expect(createSubmit.changeset_id).toBeTruthy();
      expect(createSubmit.submit?.status).toBe("submitted");

      // 4. Open the slice in the browser and verify the submitted file & content render cleanly.
      await page.goto(`/slices/${account}/${sliceName}`, { waitUntil: "load" });
      await assertNoErrorBoundary(page);
      await expect(page.getByText(fileName).first()).toBeVisible();
      await page.getByText(fileName).first().click();
      await expect(page.locator("body")).toContainText(fileMarker);
      await assertNoErrorBoundary(page);

      // 5. Open the changeset detail page and verify title, submitted status, and diff content.
      await page.goto(`/cs/${createSubmit.changeset_id}`, { waitUntil: "load" });
      await assertNoErrorBoundary(page);
      await expect(page.locator("body")).toContainText(csTitle);
      await expect(page.locator("body")).toContainText(fileName);
      await expect(page.locator("body")).toContainText(fileMarker);
    } finally {
      // Clean up the ephemeral test slice.
      try {
        runGS(cliHome, workDir, ["slice", "delete", sliceRef, "--yes"]);
      } catch {
        // Best-effort cleanup.
      }
    }

    // Assert the entire authenticated flow (OIDC login, CLI approval, slice view,
    // changeset diff) completed with zero page/console/asset errors before signing out.
    guard.assertClean();

    // 6. Sign out via the OIDC account menu and verify session revocation.
    await expect(accountMenuTrigger).toBeVisible();
    await accountMenuTrigger.click();
    await page.getByRole("menuitem", { name: "Sign out" }).click();

    await page.waitForURL(/\/login/);
    await expect(page.getByRole("link", { name: "Sign in with SSO" })).toBeVisible();
    await assertNoErrorBoundary(page);

    // Verify the server immediately rejects /auth/oidc/token after logout.
    const tokenResp = await page.request.post("/auth/oidc/token", {
      headers: { "X-Gitslice-OIDC-Auth": "1" }
    });
    expect(tokenResp.status()).toBe(401);
    expect(guard.pageErrors).toEqual([]);
    expect(guard.failedAssets).toEqual([]);
  });
});
