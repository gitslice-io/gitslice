import { blogPostIndex } from "../routes/blog/postIndex";
import { docPath, docSections } from "../routes/doc/docData";

export const SITE_ORIGIN = "https://gitslice.io";

export interface SitemapEntry {
  path: string;
  lastmod?: string;
}

const STATIC_PATHS: readonly string[] = [
  "/",
  "/pricing",
  "/security",
  "/changelog",
  "/about",
  "/status",
  "/releases",
  "/privacy",
  "/terms",
  "/slices/gitslice/gitslice"
];

const ISO_DATE_RE = /^\d{4}-\d{2}-\d{2}$/;

function latestBlogDate(): string | undefined {
  let latest: string | undefined;
  for (const post of blogPostIndex) {
    if (!ISO_DATE_RE.test(post.date)) {
      continue;
    }
    if (!latest || post.date > latest) {
      latest = post.date;
    }
  }
  return latest;
}

export function buildSitemapEntries(): SitemapEntry[] {
  const entries: SitemapEntry[] = [];
  const seen = new Set<string>();

  const add = (entry: SitemapEntry) => {
    if (seen.has(entry.path)) {
      return;
    }
    seen.add(entry.path);
    entries.push(entry);
  };

  for (const path of STATIC_PATHS) {
    add({ path });
  }

  for (const section of docSections) {
    add({ path: docPath(section.id) });
  }

  const blogLastmod = latestBlogDate();
  add(blogLastmod ? { path: "/blogs", lastmod: blogLastmod } : { path: "/blogs" });

  for (const post of blogPostIndex) {
    const entry: SitemapEntry = { path: `/blogs/${encodeURIComponent(post.slug)}` };
    if (ISO_DATE_RE.test(post.date)) {
      entry.lastmod = post.date;
    }
    add(entry);
  }

  return entries;
}

function escapeXml(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&apos;");
}

export function renderSitemapXml(origin = SITE_ORIGIN): string {
  const base = origin.replace(/\/+$/, "");
  const urls = buildSitemapEntries().map((entry) => {
    const loc = `${base}${entry.path}`;
    const lastmod = entry.lastmod ? `\n    <lastmod>${escapeXml(entry.lastmod)}</lastmod>` : "";
    return `  <url>\n    <loc>${escapeXml(loc)}</loc>${lastmod}\n  </url>`;
  });

  return (
    `<?xml version="1.0" encoding="UTF-8"?>\n` +
    `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">\n` +
    `${urls.join("\n")}\n` +
    `</urlset>\n`
  );
}

export function sitemapResponse(request: Request): Response | undefined {
  const url = new URL(request.url);
  if (url.pathname !== "/sitemap.xml") {
    return undefined;
  }
  if (request.method !== "GET" && request.method !== "HEAD") {
    return new Response("Method Not Allowed", {
      status: 405,
      headers: { Allow: "GET, HEAD" }
    });
  }

  return new Response(request.method === "HEAD" ? null : renderSitemapXml(), {
    status: 200,
    headers: {
      "Content-Type": "application/xml; charset=utf-8",
      "Cache-Control": "public, max-age=3600"
    }
  });
}
