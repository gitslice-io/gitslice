import { describe, expect, it } from "vitest";

import { docSections } from "../doc/docData";
import { estimateReadingMinutes, parseBlogPostFile } from "./frontmatter";
import { codeInfo, headingId, renderPost } from "./renderPost";
import { blogPostIndex, loadPostMarkdown } from "./postIndex";

const ogThumbnails = import.meta.glob<string>("../../../public/blog/og/*.png", {
  eager: true,
  import: "default",
  query: "?inline",
});

const publicBlogAssets = new Set(
  Object.keys(
    import.meta.glob("../../../public/blog/**/*", {
      eager: true,
      import: "default",
      query: "?url",
    }),
  ).map((key) => key.replace(/^\.\.\/\.\.\/\.\.\/public/, "")),
);

const VALID_DOC_SECTIONS = new Set<string>(docSections.map((section) => section.id));
const FORBIDDEN_INTERNAL_INFRA = [/\bCloud Run\b/i, /\bCloudflare Workers\b/i, /\bCloud Build\b/i, /\bscale to zero\b/i];

function readPngDimensionsFromDataUrl(dataUrl: string, label: string): { width: number; height: number } {
  const prefix = "data:image/png;base64,";
  expect(dataUrl.startsWith(prefix), label).toBe(true);
  const bin = atob(dataUrl.slice(prefix.length, prefix.length + 40));
  const bytes = Uint8Array.from(bin, (ch) => ch.charCodeAt(0));
  const view = new DataView(bytes.buffer);
  // PNG signature starts with 0x89504E47; IHDR width/height live at bytes 16..23.
  expect(view.getUint32(0, false), label).toBe(0x89504e47);
  return {
    width: view.getUint32(16, false),
    height: view.getUint32(20, false),
  };
}

describe("renderPost", () => {
  it("gives headings anchors and lists the sections", () => {
    const { html, headings } = renderPost(
      "## 1. One slice, one mirror\n\ntext\n\n## 2. What gets `pushed`\n\n## 2. What gets `pushed`",
    );
    expect(html).toContain(
      '<h2 id="one-slice-one-mirror" class="blog-heading"><a class="blog-anchor" href="#one-slice-one-mirror"',
    );
    expect(headings.map((heading) => heading.id)).toEqual([
      "one-slice-one-mirror",
      "what-gets-pushed",
      "what-gets-pushed-2",
    ]);
    expect(headings[1].text).toBe("2. What gets pushed");
  });

  it("frames code blocks with their language and a copy button, escaping the code", () => {
    const { html } = renderPost(
      "```bash\necho '<b>' && ls\n```\n\n```yaml title=.gitslice/automations.yaml\non: push\n```",
    );
    expect(html).toContain('<span class="blog-code-title">Shell</span>');
    expect(html).toContain(`<code class="language-bash">echo '&lt;b&gt;' &amp;&amp; ls`);
    expect(html).toContain(
      '<span class="blog-code-title">.gitslice/automations.yaml</span><span class="blog-code-lang">YAML</span>',
    );
    expect(html.match(/data-copy/g)).toHaveLength(2);
  });

  it("leaves mermaid blocks to be drawn", () => {
    expect(renderPost("```mermaid\nflowchart LR\n```").html).toContain(
      '<pre class="blog-mermaid"><code class="language-mermaid">',
    );
  });

  it("opens only other sites in a new tab", () => {
    const { html } = renderPost(
      "[docs](/doc/automations) [home](https://gitslice.io/blogs) [cf](https://developers.cloudflare.com/)",
    );
    expect(html).toContain('<a href="/doc/automations">docs</a>');
    expect(html).toContain('<a href="https://gitslice.io/blogs">home</a>');
    expect(html).toContain(
      '<a href="https://developers.cloudflare.com/" target="_blank" rel="noopener noreferrer">cf</a>',
    );
  });

  it("renders every published post", async () => {
    for (const post of blogPostIndex) {
      const markdown = await loadPostMarkdown(post.slug);
      expect(markdown, post.slug).toBeTruthy();
      expect(
        renderPost(markdown ?? "").headings.length,
        post.slug,
      ).toBeGreaterThan(0);
    }
  });

  it("provides SEO metadata and a 1200x630 PNG thumbnail for every post and the blog index", () => {
    const indexKey = "../../../public/blog/og/index.png";
    expect(ogThumbnails[indexKey], `missing ${indexKey}`).toBeTruthy();
    expect(readPngDimensionsFromDataUrl(ogThumbnails[indexKey], indexKey)).toEqual({
      width: 1200,
      height: 630,
    });

    for (const post of blogPostIndex) {
      expect(post.category.trim(), post.slug).not.toBe("");
      expect(post.keywords.length, `${post.slug} keywords`).toBeGreaterThanOrEqual(5);
      expect(post.image, post.slug).toBe(`/blog/og/${post.slug}.png`);
      expect(post.imageAlt.trim(), post.slug).not.toBe("");
      expect(post.highlights.length, `${post.slug} highlights`).toBeGreaterThanOrEqual(2);

      const key = `../../../public${post.image}`;
      expect(ogThumbnails[key], `missing thumbnail ${key}`).toBeTruthy();
      expect(readPngDimensionsFromDataUrl(ogThumbnails[key], post.slug)).toEqual({
        width: 1200,
        height: 630,
      });
    }
  });

  it("enforces editorial, SEO, link, and asset consistency on every post", async () => {
    const slugs = new Set<string>();
    for (let i = 0; i < blogPostIndex.length; i++) {
      const post = blogPostIndex[i];
      expect(slugs.has(post.slug), `duplicate slug ${post.slug}`).toBe(false);
      slugs.add(post.slug);
      expect(post.date, post.slug).toMatch(/^\d{4}-\d{2}-\d{2}$/);
      if (i > 0) {
        expect(blogPostIndex[i - 1].date >= post.date, `posts sorted newest-first at ${post.slug}`).toBe(true);
      }
      expect(post.title.length, `${post.slug} title length`).toBeLessThanOrEqual(120);
      expect(post.dek.length, `${post.slug} dek min length`).toBeGreaterThanOrEqual(80);
      expect(post.dek.length, `${post.slug} dek max length`).toBeLessThanOrEqual(340);
      expect(post.tags.length, `${post.slug} tags`).toBeGreaterThanOrEqual(1);
      expect(post.readingMinutes, `${post.slug} readingMinutes`).toBeGreaterThanOrEqual(1);

      const markdown = (await loadPostMarkdown(post.slug)) ?? "";
      for (const pattern of FORBIDDEN_INTERNAL_INFRA) {
        expect(markdown, `${post.slug} should not mention internal infra ${pattern}`).not.toMatch(pattern);
      }

      // Every Markdown image must have non-empty alt text and exist if local.
      for (const match of markdown.matchAll(/!\[([^\]]*)\]\(([^)]+)\)/g)) {
        const [, alt, src] = match;
        expect(alt.trim(), `${post.slug} image ${src} needs alt text`).not.toBe("");
        if (src.startsWith("/blog/")) {
          expect(publicBlogAssets.has(src), `${post.slug} missing local asset ${src}`).toBe(true);
        }
      }

      // Every /doc/<section> link must point to a real doc section.
      for (const match of markdown.matchAll(/\]\(\/doc\/([a-z0-9-]+)(?:[#?][^)]*)?\)/g)) {
        const section = match[1];
        expect(VALID_DOC_SECTIONS.has(section), `${post.slug} links to unknown /doc/${section}`).toBe(true);
      }
    }
  });
});

describe("frontmatter", () => {
  it("parses YAML frontmatter, defaults image, and auto-estimates readingMinutes", () => {
    const raw = [
      "---",
      "title: Example post",
      "dek: A short summary of the post.",
      "date: 2026-12-01",
      "category: Performance",
      "tags: [performance]",
      "keywords: [Gitslice, benchmark, git, monorepo, agents]",
      "imageAlt: Example card",
      "highlights: [Fast, Reliable]",
      "---",
      "",
      "## 1. Intro",
      "",
      "word ".repeat(440),
    ].join("\n");

    const post = parseBlogPostFile("example-post", raw);
    expect(post.slug).toBe("example-post");
    expect(post.image).toBe("/blog/og/example-post.png");
    expect(post.readingMinutes).toBe(2);
    expect(estimateReadingMinutes("short")).toBe(1);
  });

  it("rejects missing frontmatter", () => {
    expect(() => parseBlogPostFile("bad", "# No frontmatter")).toThrow(/frontmatter/i);
  });
});

describe("declarative visual blocks", () => {
  it("renders metrics, bar-chart, callout, and compare blocks with escaping", () => {
    const md = [
      "```metrics",
      "title: Key numbers",
      "items:",
      "  - label: Agents",
      "    value: '2,000'",
      "    detail: 0 errors",
      "    accent: emerald",
      "```",
      "",
      "```bar-chart",
      "title: Cold mount",
      "scale: log",
      "items:",
      "  - label: Gitslice",
      "    value: 0.2",
      "    display: 0.2 s",
      "    highlight: true",
      "  - label: Git",
      "    value: 180",
      "    display: 180 s",
      "```",
      "",
      "```callout",
      "type: tip",
      "title: Try it",
      "body: Run `gs init --lazy` with **zero** clones and no `<script>`.",
      "```",
      "",
      "```compare",
      "title: Options",
      "columns: [Mode, Disk]",
      "rows:",
      "  - [Lazy, 3 MiB]",
      "```",
    ].join("\n");

    const { html } = renderPost(md);
    expect(html).toContain("blog-metrics");
    expect(html).toContain("blog-accent-emerald");
    expect(html).toContain("blog-barchart");
    expect(html).toContain("blog-bar-highlight");
    expect(html).toContain("blog-callout-tip");
    expect(html).toContain("<code>gs init --lazy</code>");
    expect(html).toContain("<strong>zero</strong>");
    expect(html).toContain("&lt;script&gt;");
    expect(html).toContain("blog-compare");
    expect(html).toContain("<td>3 MiB</td>");
  });
});

describe("headingId / codeInfo", () => {
  it("slugs headings and reads fence info", () => {
    expect(headingId("10. Go &amp; <code>gs</code>!")).toBe("go-gs");
    expect(codeInfo('ts title="web/x.ts"')).toEqual({
      lang: "ts",
      title: "web/x.ts",
    });
    expect(codeInfo(undefined)).toEqual({ lang: "", title: "" });
  });
});
