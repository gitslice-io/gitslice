import { describe, expect, it } from "vitest";

import { blogPostIndex } from "../routes/blog/postIndex";
import {
  DEFAULT_OG_IMAGE_PATH,
  SITE_DESCRIPTION,
  SITE_TITLE,
  accountHead,
  blogListHead,
  blogPostHead,
  changesetHead,
  changesetPageTitle,
  defaultOgImageUrl,
  homeHead,
  shortHash,
  sliceHead,
  staticPageHead
} from "./socialMeta";

const base = {
  account: "sunny",
  slice: "ryujinx-neo",
  description: "Mirror of Ryujinx_Neo by Sunshinin11, MIT license",
  path: "",
  origin: "https://gitslice.io/"
};

function tag(head: { meta: ReturnType<typeof sliceHead>["meta"] }, key: string) {
  const found = head.meta.find(
    (meta) => ("property" in meta && meta.property === key) || ("name" in meta && meta.name === key)
  );
  return found && "content" in found ? found.content : undefined;
}

function title(head: { meta: ReturnType<typeof sliceHead>["meta"] }) {
  const found = head.meta.find((meta) => "title" in meta);
  return found && "title" in found ? found.title : undefined;
}

describe("homeHead", () => {
  it("emits descriptive homepage title, snippet-sized description, OG card, canonical link, and JSON-LD", () => {
    const head = homeHead();
    expect(title(head)).toBe(SITE_TITLE);
    expect(SITE_TITLE.length).toBeLessThanOrEqual(60);
    expect(tag(head, "description")).toBe(SITE_DESCRIPTION);
    expect(SITE_DESCRIPTION.length).toBeGreaterThanOrEqual(120);
    expect(SITE_DESCRIPTION.length).toBeLessThanOrEqual(160);
    expect(tag(head, "og:title")).toBe(SITE_TITLE);
    expect(tag(head, "og:description")).toBe(SITE_DESCRIPTION);
    expect(tag(head, "og:url")).toBe("https://gitslice.io/");
    expect(DEFAULT_OG_IMAGE_PATH).toBe("/og-default.png");
    expect(tag(head, "og:image")).toBe(defaultOgImageUrl());
    expect(tag(head, "og:image")).toMatch(/^https:\/\/gitslice\.io\/og-default\.png\?v=[0-9a-z]+$/);
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "twitter:image")).toBe(defaultOgImageUrl());
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/" }]);

    expect(head.scripts).toHaveLength(1);
    expect(head.scripts[0].type).toBe("application/ld+json");
    const parsed = JSON.parse(head.scripts[0].children);
    expect(parsed["@graph"][0]["@type"]).toBe("WebSite");
    expect(parsed["@graph"][1]["@type"]).toBe("SoftwareApplication");
    expect(parsed["@graph"][1].description).toBe(SITE_DESCRIPTION);
  });
});

describe("sliceHead", () => {
  it("describes the slice like a GitHub repository page", () => {
    const head = sliceHead(base);
    expect(title(head)).toBe("sunny/ryujinx-neo: Mirror of Ryujinx_Neo by Sunshinin11, MIT license · Gitslice");
    expect(tag(head, "og:title")).toBe("sunny/ryujinx-neo");
    expect(tag(head, "og:description")).toBe(base.description);
    expect(tag(head, "description")).toBe(base.description);
    expect(tag(head, "og:url")).toBe("https://gitslice.io/slices/sunny/ryujinx-neo");
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "og:image")).toMatch(/^https:\/\/gitslice\.io\/og\/slices\/sunny\/ryujinx-neo\.png\?v=[0-9a-z]+$/);
    expect(tag(head, "twitter:image")).toBe(tag(head, "og:image"));
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/slices/sunny/ryujinx-neo" }]);
  });

  it("names the open path, links to it, and marks deep file views noindex", () => {
    const root = sliceHead(base);
    expect(tag(root, "robots")).toBeUndefined();

    const head = sliceHead({ ...base, path: "/sunny/ryujinx-neo/README.md" });
    expect(title(head)).toBe("sunny/ryujinx-neo/README.md · sunny/ryujinx-neo · Gitslice");
    expect(tag(head, "robots")).toBe("noindex, follow");
    expect(tag(head, "og:url")).toBe(
      "https://gitslice.io/slices/sunny/ryujinx-neo?path=%2Fsunny%2Fryujinx-neo%2FREADME.md"
    );
  });

  it("falls back to a generic description and clips a long one", () => {
    const plain = sliceHead({ ...base, description: "" });
    expect(title(plain)).toBe("sunny/ryujinx-neo · Gitslice");
    expect(tag(plain, "og:description")).toBe("sunny/ryujinx-neo on Gitslice: browse its files, history and changesets.");

    const long = sliceHead({ ...base, description: "word ".repeat(200) });
    const description = tag(long, "og:description") ?? "";
    expect(description.length).toBeLessThanOrEqual(300);
    expect(description.endsWith("…")).toBe(true);
  });

  it("changes the image URL when the description changes, so caches refetch it", () => {
    const before = tag(sliceHead(base), "og:image");
    const after = tag(sliceHead({ ...base, description: "New words" }), "og:image");
    expect(before).not.toBe(after);
    expect(shortHash("a")).toBe(shortHash("a"));
  });
});

const changeset = {
  handle: "97048df407",
  title: "web: show author pictures in changesets, history and blame",
  description:
    "Author names in the byline now have the author's **picture** in front, see [the doc](https://x.test).\n\n- AuthorLabel does it\n- a second paragraph",
  status: "submitted",
  author: "sunny",
  account: "gitslice",
  slice: "gitslice",
  fileCount: 6,
  origin: "https://gitslice.io/"
};

describe("changesetHead", () => {
  it("titles the page with the changeset, its slice and the site", () => {
    const head = changesetHead(changeset);
    expect(title(head)).toBe("web: show author pictures in changesets, history and blame · gitslice/gitslice · Gitslice");
    expect(tag(head, "og:title")).toBe("web: show author pictures in changesets, history and blame");
    expect(tag(head, "og:url")).toBe("https://gitslice.io/cs/97048df407");
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/cs/97048df407" }]);
  });

  it("says what it is, then the start of its own description in plain words", () => {
    const description = tag(changesetHead(changeset), "og:description");
    expect(description).toBe(
      "Landed changeset 97048df407 by sunny in gitslice/gitslice, 6 files changed. Author names in the byline now have the author's picture in front, see the doc."
    );
    expect(tag(changesetHead(changeset), "description")).toBe(description);
  });

  it("uses the slice's card as its picture", () => {
    expect(tag(changesetHead(changeset), "og:image")).toBe("https://gitslice.io/og/slices/gitslice/gitslice.png");
    expect(tag(changesetHead(changeset), "twitter:card")).toBe("summary_large_image");
  });

  it("words each status, singular files, and a changeset with no description or author", () => {
    const one = changesetHead({ ...changeset, status: "open", description: "", author: "", fileCount: 1 });
    expect(tag(one, "og:description")).toBe("Open changeset 97048df407 in gitslice/gitslice, 1 file changed.");
    expect(tag(changesetHead({ ...changeset, status: "abandoned" }), "og:description")).toMatch(/^Abandoned changeset/);
    expect(tag(changesetHead({ ...changeset, status: "draft", fileCount: 0 }), "og:description")).toMatch(
      /^Draft changeset 97048df407 by sunny in gitslice\/gitslice\. /
    );
  });

  it("names an untitled changeset, clips a long title and description, and survives a missing slice", () => {
    expect(title(changesetHead({ ...changeset, title: "  " }))).toMatch(/^Untitled changeset · /);
    const long = changesetHead({ ...changeset, title: "t".repeat(300), description: "d".repeat(900) });
    expect((tag(long, "og:title") ?? "").length).toBeLessThanOrEqual(100);
    expect((tag(long, "og:description") ?? "").length).toBeLessThanOrEqual(300);

    const noSlice = changesetHead({ ...changeset, account: "", slice: "" });
    expect(tag(noSlice, "og:description")).toMatch(/^Landed changeset 97048df407 by sunny, 6 files changed\./);
    expect(tag(noSlice, "og:image")).toBe(defaultOgImageUrl());
    expect(title(noSlice)).toBe("web: show author pictures in changesets, history and blame · Gitslice");
  });

  it("skips a code block as the description's start", () => {
    const head = changesetHead({ ...changeset, description: "```\nnot this\n```\n\nThis one." });
    expect(tag(head, "og:description")).toMatch(/ This one\.$/);
  });
});

describe("changesetPageTitle", () => {
  it("matches the head's title", () => {
    expect(changesetPageTitle("fix it", "a", "b")).toBe("fix it · a/b · Gitslice");
    expect(changesetPageTitle("", "", "")).toBe("Untitled changeset · Gitslice");
  });
});

describe("blogPostHead", () => {
  it("emits large-image social card, SEO keywords, article tags, and JSON-LD for every post", () => {
    const post = blogPostIndex[0];
    const head = blogPostHead(post);

    expect(title(head)).toBe(`${post.title} · Gitslice`);
    expect(tag(head, "description")).toBe(post.dek);
    expect(tag(head, "keywords")).toContain("Gitslice");
    expect(tag(head, "keywords")).toContain(post.keywords[1]);
    expect(tag(head, "robots")).toContain("max-image-preview:large");
    expect(tag(head, "og:type")).toBe("article");
    expect(tag(head, "og:site_name")).toBe("Gitslice");
    expect(tag(head, "og:url")).toBe(`https://gitslice.io/blogs/${post.slug}`);
    expect(tag(head, "og:image")).toMatch(
      new RegExp(`^https://gitslice\\.io/blog/og/${post.slug}\\.png\\?v=[0-9a-z]+$`)
    );
    expect(tag(head, "og:image:secure_url")).toBe(tag(head, "og:image"));
    expect(tag(head, "og:image:type")).toBe("image/png");
    expect(tag(head, "og:image:width")).toBe("1200");
    expect(tag(head, "og:image:height")).toBe("630");
    expect(tag(head, "og:image:alt")).toBe(post.imageAlt);
    expect(tag(head, "article:published_time")).toBe(post.date);
    expect(tag(head, "article:section")).toBe(post.category);
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "twitter:image")).toBe(tag(head, "og:image"));
    expect(tag(head, "twitter:image:alt")).toBe(post.imageAlt);
    expect(head.links).toEqual([{ rel: "canonical", href: `https://gitslice.io/blogs/${post.slug}` }]);

    const articleTags = head.meta
      .filter((m) => "property" in m && m.property === "article:tag")
      .map((m) => ("content" in m ? m.content : ""));
    expect(articleTags).toEqual(post.tags);

    expect(head.scripts).toHaveLength(1);
    expect(head.scripts?.[0].type).toBe("application/ld+json");
    const parsed = JSON.parse(head.scripts?.[0].children ?? "{}");
    expect(parsed["@graph"][0]["@type"]).toBe("BlogPosting");
    expect(parsed["@graph"][0].headline).toBe(post.title);
    expect(parsed["@graph"][0].articleSection).toBe(post.category);
    expect(parsed["@graph"][0].image.url).toBe(tag(head, "og:image"));
    expect(parsed["@graph"][1]["@type"]).toBe("BreadcrumbList");
  });

  it("marks missing blog posts noindex", () => {
    const head = blogPostHead(undefined);
    expect(tag(head, "robots")).toBe("noindex, follow");
  });
});

describe("blogListHead", () => {
  it("emits index thumbnail, keywords, canonical link, and Blog JSON-LD", () => {
    const head = blogListHead(blogPostIndex);
    expect(title(head)).toBe("Blog · Gitslice");
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "og:image")).toMatch(/^https:\/\/gitslice\.io\/blog\/og\/index\.png\?v=[0-9a-z]+$/);
    expect(tag(head, "twitter:image")).toBe(tag(head, "og:image"));
    expect(tag(head, "keywords")).toContain("Gitslice blog");
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/blogs" }]);

    const parsed = JSON.parse(head.scripts[0].children);
    expect(parsed["@type"]).toBe("Blog");
    expect(parsed.blogPost).toHaveLength(blogPostIndex.length);
  });
});

describe("staticPageHead and accountHead", () => {
  it("emits summary_large_image and default OG thumbnail on doc and static pages", () => {
    const head = staticPageHead("For Git Users · Docs", "Map Git habits to Gitslice.", "/doc/git-users");
    expect(title(head)).toBe("For Git Users · Docs · Gitslice");
    expect(tag(head, "og:url")).toBe("https://gitslice.io/doc/git-users");
    expect(tag(head, "og:image")).toBe(defaultOgImageUrl());
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "twitter:image")).toBe(defaultOgImageUrl());
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/doc/git-users" }]);
    expect(tag(head, "robots")).toBeUndefined();
  });

  it("emits optional robots directive when configured on staticPageHead", () => {
    const head = staticPageHead(
      "Search",
      "Search source code across slices and accounts on Gitslice.",
      "/search",
      undefined,
      { robots: "noindex, nofollow" }
    );
    expect(tag(head, "robots")).toBe("noindex, nofollow");
    expect(head.links).toEqual([{ rel: "canonical", href: "https://gitslice.io/search" }]);
  });

  it("emits summary_large_image and account-specific metadata on account pages", () => {
    const head = accountHead("gitslice");
    expect(title(head)).toBe("gitslice · Gitslice");
    expect(tag(head, "og:url")).toBe("https://gitslice.io/accounts/gitslice");
    expect(tag(head, "og:image")).toBe(defaultOgImageUrl());
    expect(tag(head, "twitter:card")).toBe("summary_large_image");
    expect(tag(head, "twitter:image")).toBe(defaultOgImageUrl());
  });
});
