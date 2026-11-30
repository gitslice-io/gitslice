import { describe, expect, it } from "vitest";

import { blogPostIndex } from "../routes/blog/postIndex";
import { docPath, docSections } from "../routes/doc/docData";
import { buildSitemapEntries, renderSitemapXml, SITE_ORIGIN, sitemapResponse } from "./sitemap";

describe("sitemap", () => {
  it("includes core public pages, all doc sections, and all blog posts without duplicates", () => {
    const entries = buildSitemapEntries();
    const paths = entries.map((entry) => entry.path);

    expect(new Set(paths).size).toBe(paths.length);
    for (const required of [
      "/",
      "/pricing",
      "/security",
      "/changelog",
      "/about",
      "/status",
      "/releases",
      "/privacy",
      "/terms",
      "/slices/gitslice/gitslice",
      "/blogs"
    ]) {
      expect(paths).toContain(required);
    }

    for (const section of docSections) {
      expect(paths).toContain(docPath(section.id));
    }

    for (const post of blogPostIndex) {
      const entry = entries.find((item) => item.path === `/blogs/${post.slug}`);
      expect(entry).toBeDefined();
      expect(entry?.lastmod).toBe(post.date);
    }

    const blogsIndex = entries.find((item) => item.path === "/blogs");
    expect(blogsIndex?.lastmod).toMatch(/^\d{4}-\d{2}-\d{2}$/);
  });

  it("renders valid sitemap 0.9 XML using the canonical origin", () => {
    const xml = renderSitemapXml();

    expect(xml.startsWith('<?xml version="1.0" encoding="UTF-8"?>\n')).toBe(true);
    expect(xml).toContain('<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">');
    expect(xml).toContain(`<loc>${SITE_ORIGIN}/</loc>`);
    expect(xml).toContain(`<loc>${SITE_ORIGIN}/doc</loc>`);
    expect(xml).toContain(`<loc>${SITE_ORIGIN}/doc/cli</loc>`);
    expect(xml).toContain(`<loc>${SITE_ORIGIN}/blogs/${blogPostIndex[0].slug}</loc>`);
    expect(xml).toContain(`<lastmod>${blogPostIndex[0].date}</lastmod>`);
    expect(xml.trimEnd().endsWith("</urlset>")).toBe(true);
  });

  it("serves GET and HEAD for /sitemap.xml and ignores other paths", async () => {
    const getRes = sitemapResponse(new Request("https://gitslice.io/sitemap.xml"));
    expect(getRes).toBeDefined();
    expect(getRes?.status).toBe(200);
    expect(getRes?.headers.get("content-type")).toBe("application/xml; charset=utf-8");
    expect(getRes?.headers.get("cache-control")).toBe("public, max-age=3600");
    const body = await getRes?.text();
    expect(body).toContain(`<loc>${SITE_ORIGIN}/</loc>`);

    const headRes = sitemapResponse(new Request("https://gitslice.io/sitemap.xml", { method: "HEAD" }));
    expect(headRes?.status).toBe(200);
    expect(headRes?.headers.get("content-type")).toBe("application/xml; charset=utf-8");
    expect(await headRes?.text()).toBe("");

    const postRes = sitemapResponse(new Request("https://gitslice.io/sitemap.xml", { method: "POST" }));
    expect(postRes?.status).toBe(405);
    expect(postRes?.headers.get("allow")).toBe("GET, HEAD");

    expect(sitemapResponse(new Request("https://gitslice.io/robots.txt"))).toBeUndefined();
    expect(sitemapResponse(new Request("https://gitslice.io/doc"))).toBeUndefined();
  });
});
