#!/usr/bin/env node
/**
 * Post-deploy HTTP/SSR + asset integrity smoke check (plus optional Playwright
 * browser smoke check when Chromium is installed or REQUIRE_BROWSER_SMOKE=1).
 *
 * Usage:
 *   node scripts/post-deploy-smoke.mjs [https://gitslice.io]
 */
import { spawnSync } from "node:child_process";
import process from "node:process";

const baseURL = (process.argv[2] || process.env.SMOKE_BASE_URL || "https://gitslice.io").replace(
  /\/+$/,
  ""
);
const target = process.env.E2E_TARGET || (baseURL.includes("localhost") ? "selfhost" : "prod");

const routes =
  target === "selfhost"
    ? [
        { path: "/", mustContain: ["Sign in with SSO"] },
        { path: "/doc", mustContain: ["Start Here"] },
        { path: "/doc/git-users", mustContain: ["For Git Users"] },
        { path: "/doc/mirrors", mustContain: ["mirror"] },
        { path: "/status", mustContain: ["Status"] }
      ]
    : [
        { path: "/", mustContain: ["Gitslice"] },
        { path: "/doc", mustContain: ["Start Here"] },
        { path: "/doc/git-users", mustContain: ["For Git Users"] },
        { path: "/doc/mirrors", mustContain: ["mirror"] },
        { path: "/blogs", mustContain: ["Blog"] },
        { path: "/status", mustContain: ["Status"] }
      ];

const forbiddenTexts = [
  "Something went wrong",
  "A newer version of Gitslice is live",
  "Couldn't load this page"
];
const assetPattern = /(?:src|href)="(\/assets\/[^"?#]+)"/g;
const ogImagePattern = /<meta[^>]+property="og:image"[^>]+content="([^"]+)"/i;
const twitterCardPattern = /<meta[^>]+name="twitter:card"[^>]+content="([^"]+)"/i;

async function fetchWithRetry(url, attempts = 3) {
  let lastError;
  for (let i = 0; i < attempts; i += 1) {
    try {
      const res = await fetch(url, { redirect: "follow" });
      if (res.status < 500 || i === attempts - 1) {
        return res;
      }
    } catch (err) {
      lastError = err;
    }
    await new Promise((resolve) => setTimeout(resolve, 1000 * (i + 1)));
  }
  throw lastError || new Error(`Failed to fetch ${url}`);
}

async function main() {
  console.log(`==> Post-deploy SSR + asset smoke check against ${baseURL} (${target})`);
  const assets = new Set();
  const ogImages = new Set();

  for (const route of routes) {
    const url = `${baseURL}${route.path}`;
    const res = await fetchWithRetry(url);
    const html = await res.text();
    if (res.status !== 200) {
      throw new Error(`GET ${url} returned HTTP ${res.status}, expected 200`);
    }
    for (const bad of forbiddenTexts) {
      if (html.includes(bad)) {
        throw new Error(`GET ${url} rendered error text "${bad}"`);
      }
    }
    const lower = html.toLowerCase();
    for (const want of route.mustContain) {
      if (!lower.includes(want.toLowerCase())) {
        throw new Error(`GET ${url} SSR HTML missing expected text "${want}"`);
      }
    }
    if (target === "prod" && (route.path === "/" || route.path === "/doc/git-users")) {
      const cardMatch = html.match(twitterCardPattern);
      if (!cardMatch || cardMatch[1] !== "summary_large_image") {
        throw new Error(`GET ${url} missing twitter:card=summary_large_image`);
      }
      const ogMatch = html.match(ogImagePattern);
      if (!ogMatch || !ogMatch[1]) {
        throw new Error(`GET ${url} missing og:image meta tag`);
      }
      ogImages.add(ogMatch[1]);
    }
    for (const match of html.matchAll(assetPattern)) {
      assets.add(match[1]);
    }
    console.log(`  OK  ${route.path}`);
  }

  for (const imageUrl of ogImages) {
    const res = await fetchWithRetry(imageUrl);
    if (res.status !== 200) {
      throw new Error(`GET OG image ${imageUrl} returned HTTP ${res.status}, expected 200`);
    }
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    if (!contentType.includes("image/")) {
      throw new Error(`OG image ${imageUrl} returned unexpected Content-Type "${contentType}"`);
    }
    console.log(`  OK  OG image ${imageUrl} (${contentType})`);
  }

  if (assets.size === 0) {
    throw new Error(`No /assets/* references found in SSR HTML from ${baseURL}`);
  }

  for (const assetPath of assets) {
    const url = `${baseURL}${assetPath}`;
    const res = await fetchWithRetry(url);
    if (res.status !== 200) {
      throw new Error(`GET ${url} returned HTTP ${res.status}, expected 200`);
    }
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    if ((assetPath.endsWith(".js") || assetPath.endsWith(".mjs")) && !contentType.includes("javascript")) {
      throw new Error(`Asset ${assetPath} returned unexpected Content-Type "${contentType}"`);
    }
    if (assetPath.endsWith(".css") && !contentType.includes("text/css")) {
      throw new Error(`Asset ${assetPath} returned unexpected Content-Type "${contentType}"`);
    }
  }
  console.log(`  OK  Verified ${assets.size} hashed /assets/* bundles`);

  if (process.env.SKIP_BROWSER_SMOKE === "1") {
    console.log("==> Skipping Playwright browser smoke check (SKIP_BROWSER_SMOKE=1)");
    return;
  }

  // Run Playwright real-browser public smoke check if Chromium is installed (or required).
  const browserCheck = spawnSync(
    "node",
    [
      "-e",
      "import('@playwright/test').then(async ({chromium}) => { const fs = await import('node:fs'); process.exit(fs.existsSync(chromium.executablePath()) ? 0 : 2); }).catch(() => process.exit(2))"
    ],
    { stdio: "ignore" }
  );
  if (browserCheck.status !== 0) {
    if (process.env.REQUIRE_BROWSER_SMOKE === "1") {
      throw new Error(
        "Playwright Chromium binary is not installed and REQUIRE_BROWSER_SMOKE=1 (run `pnpm exec playwright install chromium`)"
      );
    }
    console.log(
      "==> Playwright Chromium binary not installed; skipping browser smoke check (run `pnpm exec playwright install chromium` or set REQUIRE_BROWSER_SMOKE=1 to enforce)"
    );
    return;
  }

  console.log(`==> Running Playwright public browser smoke check against ${baseURL}`);
  const run = spawnSync(
    "pnpm",
    ["exec", "playwright", "test", "--project=public-desktop", "--project=public-mobile"],
    {
      stdio: "inherit",
      env: {
        ...process.env,
        E2E_BASE_URL: baseURL,
        E2E_TARGET: target
      }
    }
  );
  if (run.status !== 0) {
    throw new Error(`Playwright browser smoke check failed with exit code ${run.status}`);
  }
}

main().catch((err) => {
  console.error(`FAIL: ${err instanceof Error ? err.message : String(err)}`);
  process.exit(1);
});
