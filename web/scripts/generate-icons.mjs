#!/usr/bin/env node
// Generates full-bleed, mask-safe PNG and ICO favicons / app icons from
// public/brand/gitslice-mark.png using headless Chrome for high-quality
// downsampling and anti-aliasing.
//
// Usage (from web/):
//   node scripts/generate-icons.mjs

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webRoot = path.resolve(__dirname, "..");
const publicDir = path.join(webRoot, "public");
const markPath = path.join(publicDir, "brand", "gitslice-mark.png");

const CHROME_CANDIDATES = [
  process.env.CHROME_BIN,
  "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  "/Applications/Chromium.app/Contents/MacOS/Chromium",
  "google-chrome",
  "chromium",
  "chromium-browser"
].filter(Boolean);

function findChrome() {
  for (const candidate of CHROME_CANDIDATES) {
    if (candidate.startsWith("/") && fs.existsSync(candidate)) {
      return candidate;
    }
    try {
      execFileSync("which", [candidate], { stdio: "ignore" });
      return candidate;
    } catch {
      // keep searching
    }
  }
  throw new Error("Could not find Google Chrome or Chromium. Set CHROME_BIN to its path.");
}

// Builds a single-entry PNG-in-ICO file (supported by all modern browsers and crawlers).
function buildIcoFromPng(pngBuf, size) {
  const header = Buffer.alloc(6);
  header.writeUInt16LE(0, 0); // reserved
  header.writeUInt16LE(1, 2); // type = ICO
  header.writeUInt16LE(1, 4); // count = 1

  const entry = Buffer.alloc(16);
  entry.writeUInt8(size >= 256 ? 0 : size, 0);
  entry.writeUInt8(size >= 256 ? 0 : size, 1);
  entry.writeUInt8(0, 2); // palette
  entry.writeUInt8(0, 3); // reserved
  entry.writeUInt16LE(1, 4); // planes
  entry.writeUInt16LE(32, 6); // bpp
  entry.writeUInt32LE(pngBuf.length, 8);
  entry.writeUInt32LE(header.length + entry.length, 12);

  return Buffer.concat([header, entry, pngBuf]);
}

function renderIconHtml(size, markDataUri) {
  // Full-bleed zinc-950 (#09090b) background so circular crops (Google Search)
  // and OS masks (iOS/Android) never show white slivers or double-rounded corners.
  // gitslice-mark.png (512x512) already has ~12% inner margin around the S-mark;
  // sizing the image to 74% puts the visible S-mark at ~65% height (~17.5% padding),
  // safely inside Google Search's circular crop and Android's maskable safe zone.
  const imgSize = Math.round(size * 0.76);
  return `<!doctype html>
<html>
<head>
<meta charset="utf-8" />
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  html, body {
    width: ${size}px;
    height: ${size}px;
    overflow: hidden;
    background: #09090b;
    display: flex;
    align-items: center;
    justify-content: center;
  }
  img {
    width: ${imgSize}px;
    height: ${imgSize}px;
    filter: invert(1);
    image-rendering: -webkit-optimize-contrast;
  }
</style>
</head>
<body>
  <img src="${markDataUri}" alt="" />
</body>
</html>`;
}

function screenshotIcon(chromeBin, size, markDataUri, outPath) {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "gitslice-icon-"));
  const htmlPath = path.join(tmpDir, "icon.html");
  try {
    fs.writeFileSync(htmlPath, renderIconHtml(size, markDataUri), "utf8");
    execFileSync(
      chromeBin,
      [
        "--headless=new",
        "--disable-gpu",
        "--no-sandbox",
        "--hide-scrollbars",
        "--force-device-scale-factor=1",
        `--window-size=${size},${size}`,
        `--screenshot=${outPath}`,
        `file://${htmlPath}`
      ],
      { stdio: "pipe" }
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
}

function main() {
  const chromeBin = findChrome();
  const markDataUri = `data:image/png;base64,${fs.readFileSync(markPath).toString("base64")}`;

  const targets = [
    { file: "favicon-48.png", size: 48 },
    { file: "favicon-96.png", size: 96 },
    { file: "apple-touch-icon.png", size: 180 },
    { file: "icon-192.png", size: 192 },
    { file: "icon-512.png", size: 512 }
  ];

  for (const { file, size } of targets) {
    const outPath = path.join(publicDir, file);
    screenshotIcon(chromeBin, size, markDataUri, outPath);
    console.log(`Generated public/${file} (${size}x${size})`);
  }

  // Keep /favicon.png at 96x96 (Google's 48px-multiple requirement) for backwards compatibility.
  fs.copyFileSync(path.join(publicDir, "favicon-96.png"), path.join(publicDir, "favicon.png"));
  console.log("Updated public/favicon.png (96x96)");

  // Write /favicon.ico wrapping the crisp 48x48 PNG.
  const png48 = fs.readFileSync(path.join(publicDir, "favicon-48.png"));
  fs.writeFileSync(path.join(publicDir, "favicon.ico"), buildIcoFromPng(png48, 48));
  console.log("Generated public/favicon.ico (48x48 PNG-in-ICO)");
}

main();
