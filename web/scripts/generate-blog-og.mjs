#!/usr/bin/env node
// Generates 1200x630 Open Graph / X summary_large_image PNG thumbnails for
// every blog post in src/routes/blog/postIndex.ts plus the /blogs index card.
//
// Usage (from web/):
//   node scripts/generate-blog-og.mjs

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parse as parseYaml } from "yaml";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webRoot = path.resolve(__dirname, "..");
const outDir = path.join(webRoot, "public", "blog", "og");
const brandMarkPath = path.join(webRoot, "public", "brand", "gitslice-mark-96.png");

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

// Match internal/socialcard/card.go accent palette.
const CATEGORY_ACCENTS = {
  "Git-Compatible": { solid: "#09090b", bg: "#f1f5f9", border: "#cbd5e1" },
  "Self-Hosting": { solid: "#0369a1", bg: "#f0f9ff", border: "#bae6fd" },
  "CI & GitHub": { solid: "#047857", bg: "#ecfdf5", border: "#a7f3d0" },
  Workflows: { solid: "#6d28d9", bg: "#f5f3ff", border: "#ddd6fe" },
  Automations: { solid: "#0f766e", bg: "#f0fdfa", border: "#99f6e4" },
  Performance: { solid: "#b45309", bg: "#fffbeb", border: "#fde68a" },
  "Git Compatibility": { solid: "#0369a1", bg: "#f0f9ff", border: "#bae6fd" },
  Benchmarks: { solid: "#be123c", bg: "#fff1f2", border: "#fecdd3" },
  Agents: { solid: "#6d28d9", bg: "#f5f3ff", border: "#ddd6fe" },
  Architecture: { solid: "#0f766e", bg: "#f0fdfa", border: "#99f6e4" },
  "Engineering Blog": { solid: "#0369a1", bg: "#f0f9ff", border: "#bae6fd" }
};

function escapeHtml(text) {
  return String(text)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function formatDate(iso) {
  if (!iso) return "";
  const [year, month, day] = iso.split("-").map(Number);
  const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  return `${months[(month || 1) - 1]} ${day}, ${year}`;
}

function titleFontSize(title) {
  if (title.length <= 54) return 52;
  if (title.length <= 78) return 46;
  if (title.length <= 98) return 42;
  return 38;
}

function renderCardHtml({
  title,
  dek,
  category,
  date,
  readingMinutes,
  tags,
  highlights,
  urlPath,
  brandDataUri,
  brandSection = "Blog",
  footerMeta
}) {
  const accent = CATEGORY_ACCENTS[category] ?? CATEGORY_ACCENTS["Engineering Blog"];
  const fontSize = titleFontSize(title);
  const metaItems =
    footerMeta ??
    [
      date ? formatDate(date) : null,
      readingMinutes ? `${readingMinutes} min read` : null,
      ...(tags ?? []).slice(0, 2).map((t) => `#${t}`)
    ].filter(Boolean);

  const highlightHtml = (highlights ?? [])
    .slice(0, 3)
    .map(
      (item) => `
      <div class="chip">
        <span class="chip-dot" style="background:${accent.solid}"></span>
        <span>${escapeHtml(item)}</span>
      </div>`
    )
    .join("");

  return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  html, body {
    width: 1200px;
    height: 630px;
    overflow: hidden;
    background: #ffffff;
    font-family: -apple-system, BlinkMacSystemFont, "SF Pro Display", "Inter", "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
    color: #09090b;
    -webkit-font-smoothing: antialiased;
  }
  .card {
    position: relative;
    width: 1200px;
    height: 630px;
    background: linear-gradient(180deg, #ffffff 0%, #f8fafc 100%);
    padding: 54px 72px 62px 72px;
    display: flex;
    flex-direction: column;
    justify-content: space-between;
  }
  .grid-bg {
    position: absolute;
    top: 0;
    right: 0;
    width: 460px;
    height: 290px;
    background-image: radial-gradient(rgba(148, 163, 184, 0.34) 1.5px, transparent 1.5px);
    background-size: 22px 22px;
    -webkit-mask-image: radial-gradient(ellipse at top right, black 10%, transparent 72%);
    mask-image: radial-gradient(ellipse at top right, black 10%, transparent 72%);
    pointer-events: none;
  }
  .top {
    position: relative;
    z-index: 1;
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .brand {
    display: flex;
    align-items: center;
    gap: 14px;
  }
  .brand img {
    width: 40px;
    height: 40px;
    border-radius: 10px;
  }
  .brand-name {
    font-size: 25px;
    font-weight: 700;
    letter-spacing: -0.025em;
    color: #09090b;
  }
  .brand-sep {
    color: #cbd5e1;
    font-weight: 400;
    margin: 0 2px;
  }
  .brand-section {
    font-size: 23px;
    font-weight: 500;
    color: #64748b;
    letter-spacing: -0.015em;
  }
  .category {
    display: inline-flex;
    align-items: center;
    padding: 8px 18px;
    border-radius: 999px;
    font-size: 18px;
    font-weight: 600;
    letter-spacing: -0.01em;
    color: ${accent.solid};
    background: ${accent.bg};
    border: 1.5px solid ${accent.border};
  }
  .main {
    position: relative;
    z-index: 1;
    margin-top: 22px;
    flex: 1;
    display: flex;
    flex-direction: column;
    justify-content: center;
  }
  h1 {
    font-size: ${fontSize}px;
    font-weight: 700;
    line-height: 1.13;
    letter-spacing: -0.032em;
    color: #09090b;
    max-width: 1040px;
    display: -webkit-box;
    -webkit-line-clamp: 3;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .dek {
    margin-top: 20px;
    font-size: 22px;
    line-height: 1.46;
    color: #475569;
    max-width: 1020px;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .chips {
    margin-top: 28px;
    display: flex;
    flex-wrap: wrap;
    gap: 12px;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 10px;
    padding: 10px 18px;
    border-radius: 12px;
    background: #ffffff;
    border: 1.5px solid #e2e8f0;
    box-shadow: 0 1px 2px rgba(15, 23, 42, 0.04);
    font-size: 18px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    color: #0f172a;
    letter-spacing: -0.01em;
  }
  .chip-dot {
    width: 9px;
    height: 9px;
    border-radius: 999px;
    flex-shrink: 0;
  }
  .footer {
    position: relative;
    z-index: 1;
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding-top: 22px;
    border-top: 1.5px solid #e2e8f0;
  }
  .meta {
    display: flex;
    align-items: center;
    gap: 12px;
    font-size: 19px;
    font-weight: 500;
    color: #64748b;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .meta-dot {
    color: #cbd5e1;
  }
  .url {
    font-size: 19px;
    font-weight: 600;
    color: #09090b;
    font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, monospace;
    letter-spacing: -0.02em;
    white-space: nowrap;
  }
  .accent-bar {
    position: absolute;
    left: 0;
    right: 0;
    bottom: 0;
    height: 14px;
    background: ${accent.solid};
  }
</style>
</head>
<body>
  <div class="card">
    <div class="grid-bg"></div>
    <div class="top">
      <div class="brand">
        <img src="${brandDataUri}" alt="" />
        <span class="brand-name">Gitslice</span>${
          brandSection
            ? `
        <span class="brand-sep">/</span>
        <span class="brand-section">${escapeHtml(brandSection)}</span>`
            : ""
        }
      </div>
      <div class="category">${escapeHtml(category)}</div>
    </div>
    <div class="main">
      <h1>${escapeHtml(title)}</h1>
      <p class="dek">${escapeHtml(dek)}</p>
      ${highlightHtml ? `<div class="chips">${highlightHtml}</div>` : ""}
    </div>
    <div class="footer">
      <div class="meta">${metaItems.map((m) => `<span>${escapeHtml(m)}</span>`).join('<span class="meta-dot">·</span>')}</div>
      <div class="url">${escapeHtml(urlPath)}</div>
    </div>
    <div class="accent-bar"></div>
  </div>
</body>
</html>`;
}

async function loadPosts() {
  const contentDir = path.join(webRoot, "src", "routes", "blog", "content");
  const files = fs.readdirSync(contentDir).filter((name) => name.endsWith(".md"));
  const posts = files.map((file) => {
    const slug = file.replace(/\.md$/, "");
    const raw = fs.readFileSync(path.join(contentDir, file), "utf8");
    const match = raw.match(/^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/);
    if (!match) {
      throw new Error(`Blog post "${slug}" is missing YAML frontmatter.`);
    }
    const data = parseYaml(match[1]) ?? {};
    const body = match[2] ?? "";
    const words = body.replace(/```[\s\S]*?```/g, " ").trim().split(/\s+/).filter(Boolean).length;
    return {
      slug,
      title: String(data.title ?? ""),
      dek: String(data.dek ?? ""),
      date: String(data.date ?? ""),
      readingMinutes:
        typeof data.readingMinutes === "number" && data.readingMinutes > 0
          ? Math.round(data.readingMinutes)
          : Math.max(1, Math.round(words / 220)),
      category: String(data.category ?? "Engineering Blog"),
      tags: Array.isArray(data.tags) ? data.tags.map(String) : [],
      highlights: Array.isArray(data.highlights) ? data.highlights.map(String) : []
    };
  });
  return posts.sort((a, b) => b.date.localeCompare(a.date) || a.slug.localeCompare(b.slug));
}

function screenshotHtml(chromeBin, html, outputPath) {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "gitslice-og-"));
  const htmlPath = path.join(tmpDir, "card.html");
  try {
    fs.writeFileSync(htmlPath, html, "utf8");
    execFileSync(
      chromeBin,
      [
        "--headless=new",
        "--disable-gpu",
        "--no-sandbox",
        "--hide-scrollbars",
        "--force-device-scale-factor=1",
        "--window-size=1200,630",
        `--screenshot=${outputPath}`,
        `file://${htmlPath}`
      ],
      { stdio: "pipe" }
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
}

async function main() {
  const chromeBin = findChrome();
  const posts = await loadPosts();
  fs.mkdirSync(outDir, { recursive: true });
  const brandDataUri = `data:image/png;base64,${fs.readFileSync(brandMarkPath).toString("base64")}`;

  const cards = [
    {
      filename: "index.png",
      title: "Gitslice Engineering Blog",
      dek: "Product updates, agent-scale benchmarks, self-hosting guides, and architecture notes for Git-compatible source infrastructure.",
      category: "Engineering Blog",
      date: posts[0]?.date ?? "",
      readingMinutes: 0,
      tags: ["self-hosting", "agents", "benchmarks"],
      highlights: ["Instant lazy mounts", "2,000+ concurrent agents", "Continuous Git mirrors"],
      urlPath: "gitslice.io/blogs"
    },
    ...posts.map((post) => ({
      filename: `${post.slug}.png`,
      title: post.title,
      dek: post.dek,
      category: post.category,
      date: post.date,
      readingMinutes: post.readingMinutes,
      tags: post.tags,
      highlights: post.highlights,
      urlPath: "gitslice.io/blogs"
    }))
  ];

  const defaultCardPath = path.join(webRoot, "public", "og-default.png");
  const defaultCardHtml = renderCardHtml({
    title: "Version Control for Teams & Coding Agents",
    dek: "Instant lazy workspaces, path-scoped slices, conflict-free parallel landing, and continuous GitHub mirroring.",
    category: "Git-Compatible",
    highlights: ["Instant lazy mounts", "Path-scoped slices", "GitHub mirroring"],
    urlPath: "gitslice.io",
    brandDataUri,
    brandSection: "",
    footerMeta: ["Open Source", "Self-Hostable", "Git-Compatible"]
  });
  screenshotHtml(chromeBin, defaultCardHtml, defaultCardPath);
  const defaultSizeKb = (fs.statSync(defaultCardPath).size / 1024).toFixed(1);
  console.log(`Generated ${path.relative(webRoot, defaultCardPath)} (${defaultSizeKb} KB)`);

  for (const card of cards) {
    const html = renderCardHtml({ ...card, brandDataUri });
    const outPath = path.join(outDir, card.filename);
    screenshotHtml(chromeBin, html, outPath);
    const sizeKb = (fs.statSync(outPath).size / 1024).toFixed(1);
    console.log(`Generated ${path.relative(webRoot, outPath)} (${sizeKb} KB)`);
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
