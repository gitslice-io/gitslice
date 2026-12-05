// What a shared slice link shows: the page title and the Open Graph and
// Twitter card tags link previews read (Slack, X, Discord, LinkedIn...).
// Crawlers do not run scripts, so these are in the server-rendered <head>.

import { readerHref } from "./readerRoutes";

export interface BlogPostSocial {
  slug: string;
  title: string;
  dek: string;
  date: string;
  readingMinutes: number;
  category: string;
  tags: string[];
  keywords: string[];
  image: string;
  imageAlt: string;
  highlights: string[];
}

export interface SliceSocial {
  account: string;
  slice: string;
  description: string;
  // The repository path open on the page, or "" for the slice itself.
  path: string;
  // The site's origin, such as https://gitslice.io; tags need absolute URLs.
  origin: string;
}

type HeadMeta = { title: string } | { name: string; content: string } | { property: string; content: string };
type HeadScript = { type: string; children: string };

const DESCRIPTION_LIMIT = 300;
const SITE_ORIGIN = "https://gitslice.io";
const BLOG_LIST_IMAGE = "/blog/og/index.png";
const BLOG_LIST_DESCRIPTION =
  "Product updates, benchmarks, self-hosting guides, and engineering notes from Gitslice — Git-compatible source infrastructure built for parallel teams and coding agents.";
const BLOG_LIST_KEYWORDS = [
  "Gitslice blog",
  "self-hosted Git",
  "coding agents",
  "AI agent source control",
  "monorepo infrastructure",
  "stacked changesets",
  "lazy workspaces",
  "GitHub Actions CI",
  "Git mirrors",
  "version control benchmarks"
];

export const SITE_TITLE = "Gitslice — Version Control for Teams & Coding Agents";

export const SITE_DESCRIPTION =
  "Git-compatible version control for teams and coding agents. Instant lazy workspaces, path-scoped slices, conflict-free parallel landing, and GitHub mirroring.";

export const DEFAULT_OG_IMAGE_PATH = "/og-default.png";
export const DEFAULT_OG_IMAGE_ALT =
  "Gitslice — Git-compatible version control for teams and coding agents";

export function defaultOgImageUrl(origin = SITE_ORIGIN): string {
  const base = origin.replace(/\/+$/, "");
  const version = shortHash(`${SITE_TITLE}\n${SITE_DESCRIPTION}`);
  return `${base}${DEFAULT_OG_IMAGE_PATH}?v=${version}`;
}

export function defaultSocialImageMeta(origin = SITE_ORIGIN, alt = DEFAULT_OG_IMAGE_ALT): HeadMeta[] {
  const image = defaultOgImageUrl(origin);
  return [
    { property: "og:image", content: image },
    { property: "og:image:secure_url", content: image },
    { property: "og:image:type", content: "image/png" },
    { property: "og:image:width", content: "1200" },
    { property: "og:image:height", content: "630" },
    { property: "og:image:alt", content: alt },
    { name: "twitter:card", content: "summary_large_image" },
    { name: "twitter:image", content: image },
    { name: "twitter:image:alt", content: alt }
  ];
}

const HOME_KEYWORDS = [
  "Gitslice",
  "Git-compatible version control",
  "coding agents",
  "AI agent source control",
  "lazy workspaces",
  "path-scoped slices",
  "parallel landing",
  "stacked changesets",
  "GitHub mirroring",
  "monorepo"
];

export function homeHead(origin = SITE_ORIGIN): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
  scripts: HeadScript[];
} {
  const base = origin.replace(/\/+$/, "");
  const url = `${base}/`;
  const image = defaultOgImageUrl(base);
  const imageAlt = DEFAULT_OG_IMAGE_ALT;

  const structuredData = {
    "@context": "https://schema.org",
    "@graph": [
      {
        "@type": "WebSite",
        name: "Gitslice",
        url,
        description: SITE_DESCRIPTION
      },
      {
        "@type": "SoftwareApplication",
        name: "Gitslice",
        url,
        applicationCategory: "DeveloperApplication",
        operatingSystem: "Linux, macOS, Windows",
        license: "https://www.apache.org/licenses/LICENSE-2.0",
        description: SITE_DESCRIPTION,
        sameAs: ["https://github.com/gitslice-io/gitslice"],
        publisher: {
          "@type": "Organization",
          name: "Gitslice",
          url: base,
          logo: {
            "@type": "ImageObject",
            url: `${base}/brand/gitslice-mark.png`
          }
        }
      }
    ]
  };

  return {
    meta: [
      { title: SITE_TITLE },
      { name: "description", content: SITE_DESCRIPTION },
      { name: "keywords", content: HOME_KEYWORDS.join(", ") },
      { name: "robots", content: "index, follow, max-image-preview:large, max-snippet:-1" },
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:locale", content: "en_US" },
      { property: "og:title", content: SITE_TITLE },
      { property: "og:description", content: SITE_DESCRIPTION },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:secure_url", content: image },
      { property: "og:image:type", content: "image/png" },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: imageAlt },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: SITE_TITLE },
      { name: "twitter:description", content: SITE_DESCRIPTION },
      { name: "twitter:image", content: image },
      { name: "twitter:image:alt", content: imageAlt }
    ],
    links: [{ rel: "canonical", href: url }],
    scripts: [jsonLdScript(structuredData)]
  };
}

export function staticPageHead(
  title: string,
  description: string,
  path: string,
  origin = SITE_ORIGIN,
  options?: { robots?: string }
): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
} {
  const base = origin.replace(/\/+$/, "");
  const fullTitle = `${title} · Gitslice`;
  const url = `${base}${path}`;
  return {
    meta: [
      { title: fullTitle },
      { name: "description", content: description },
      ...(options?.robots ? [{ name: "robots", content: options.robots }] : []),
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:title", content: fullTitle },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { name: "twitter:title", content: fullTitle },
      { name: "twitter:description", content: description },
      ...defaultSocialImageMeta(base)
    ],
    links: [{ rel: "canonical", href: url }]
  };
}

export function accountHead(
  account: string,
  origin = SITE_ORIGIN
): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
} {
  const clean = account.trim();
  const title = clean ? `${clean} · Gitslice` : SITE_TITLE;
  const description = clean
    ? `Browse public slices, repositories, and activity for ${clean} on Gitslice.`
    : SITE_DESCRIPTION;
  const base = origin.replace(/\/+$/, "");
  const url = clean ? `${base}/accounts/${encodeURIComponent(clean)}` : `${base}/`;
  return {
    meta: [
      { title },
      { name: "description", content: description },
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:title", content: title },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { name: "twitter:title", content: title },
      { name: "twitter:description", content: description },
      ...defaultSocialImageMeta(base)
    ],
    links: [{ rel: "canonical", href: url }]
  };
}

export function sliceHead(social: SliceSocial): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
} {
  const name = `${social.account}/${social.slice}`;
  const description = clip(
    social.description.trim() || `${name} on Gitslice: browse its files, history and changesets.`
  );
  const relativePath = social.path.replace(/^\/+/, "");
  const title = relativePath
    ? `${relativePath} · ${name} · Gitslice`
    : social.description.trim()
      ? `${name}: ${clip(social.description.trim(), 120)} · Gitslice`
      : `${name} · Gitslice`;
  const origin = social.origin.replace(/\/+$/, "");
  const pagePath = `/slices/${encodeURIComponent(social.account)}/${encodeURIComponent(social.slice)}`;
  const url = `${origin}${pagePath}${relativePath ? `?path=${encodeURIComponent(social.path)}` : ""}`;
  // The version changes with what the card shows, so a site that cached the
  // old image fetches the new one after the description changes.
  const image = `${origin}/og/slices/${encodeURIComponent(social.account)}/${encodeURIComponent(social.slice)}.png?v=${shortHash(
    `${name}\n${social.description}`
  )}`;
  const ogTitle = relativePath ? `${relativePath} · ${name}` : name;

  return {
    meta: [
      { title },
      { name: "description", content: description },
      ...(relativePath ? [{ name: "robots", content: "noindex, follow" }] : []),
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:title", content: ogTitle },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: `${name} on Gitslice` },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: ogTitle },
      { name: "twitter:description", content: description },
      { name: "twitter:image", content: image }
    ],
    links: [{ rel: "canonical", href: url }]
  };
}

export interface ReaderSocial {
  account: string;
  slice: string;
  description: string;
  // The repository path requested in the URL, or "" for the slice root.
  path: string;
  // First heading extracted from a rendered Markdown document, if any.
  documentTitle?: string;
  // First paragraph extracted from a rendered Markdown document, if any.
  documentSummary?: string;
  // Pinned commit (?at=), if any.
  at?: string;
  origin: string;
}

// What a shared /read/... link shows: the document's own title and summary
// when rendered from Markdown, falling back to the filename and slice
// description.
export function readerHead(social: ReaderSocial): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
} {
  const name = `${social.account}/${social.slice}`;
  const relativePath = social.path.replace(/^\/+/, "");
  const basename = relativePath.split("/").filter(Boolean).pop() ?? "";
  const docTitle = social.documentTitle?.trim() ?? "";
  const heading = docTitle || basename || name;
  const pageTitle = heading === name
    ? `${name} · Gitslice`
    : `${clip(heading, 100)} · ${name} · Gitslice`;
  const description = clip(
    social.documentSummary?.trim() ||
      social.description.trim() ||
      (basename ? `${basename} from ${name} on Gitslice.` : `${name} on Gitslice.`)
  );
  const origin = social.origin.replace(/\/+$/, "");
  const url = `${origin}${readerHref({ account: social.account, slice: social.slice }, social.path, social.at)}`;
  const image = `${origin}/og/slices/${encodeURIComponent(social.account)}/${encodeURIComponent(social.slice)}.png?v=${shortHash(
    `${name}\n${social.description}`
  )}`;

  const pinnedCommit = (social.at ?? "").trim();

  return {
    meta: [
      { title: pageTitle },
      { name: "description", content: description },
      ...(pinnedCommit ? [{ name: "robots", content: "noindex, follow" }] : []),
      { property: "og:type", content: "article" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:title", content: clip(heading, 100) },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: `${name} on Gitslice` },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: clip(heading, 100) },
      { name: "twitter:description", content: description },
      { name: "twitter:image", content: image }
    ],
    links: [{ rel: "canonical", href: url }]
  };
}

export interface ChangesetSocial {
  // The id in the changeset's link: /cs/{handle}.
  handle: string;
  title: string;
  // Markdown; only its first paragraph is used.
  description: string;
  status: string;
  author: string;
  account: string;
  slice: string;
  // How many files the changeset changes; 0 when not known.
  fileCount: number;
  origin: string;
}

// What a shared changeset link shows: its title as the page title, and a
// description that says what it is (status, author, slice, size) followed by
// the start of its own description. The picture is the slice's card. A page
// is only rendered with these for a viewer who can read the changeset, so a
// private changeset's link shows none of it.
export function changesetHead(social: ChangesetSocial): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
} {
  const sliceName = social.account && social.slice ? `${social.account}/${social.slice}` : "";
  const title = social.title.trim() || "Untitled changeset";
  const status = statusWord(social.status);
  const facts =
    `${status} changeset ${social.handle}` +
    (social.author ? ` by ${social.author}` : "") +
    (sliceName ? ` in ${sliceName}` : "") +
    (social.fileCount > 0 ? `, ${social.fileCount} ${social.fileCount === 1 ? "file" : "files"} changed` : "") +
    ".";
  const intro = firstParagraph(social.description);
  const description = clip(intro ? `${facts} ${intro}` : facts);
  const origin = social.origin.replace(/\/+$/, "");
  const url = `${origin}/cs/${encodeURIComponent(social.handle)}`;
  // The slice's card; the static default card when the changeset names no slice.
  const image = sliceName
    ? `${origin}/og/slices/${encodeURIComponent(social.account)}/${encodeURIComponent(social.slice)}.png`
    : defaultOgImageUrl(origin);
  const pageTitle = changesetPageTitle(title, social.account, social.slice);

  return {
    meta: [
      { title: pageTitle },
      { name: "description", content: description },
      { property: "og:type", content: "article" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:title", content: clip(title, 100) },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: `${sliceName || "Gitslice"} on Gitslice` },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: clip(title, 100) },
      { name: "twitter:description", content: description },
      { name: "twitter:image", content: image }
    ],
    links: [{ rel: "canonical", href: url }]
  };
}

// The page title of a changeset, for the tab and history: the same as the
// head's. Used when the page learns of the changeset after it was routed.
export function changesetPageTitle(title: string, account: string, slice: string): string {
  const name = account && slice ? ` · ${account}/${slice}` : "";
  return `${clip(title.trim() || "Untitled changeset", 100)}${name} · Gitslice`;
}

function statusWord(status: string): string {
  switch (status.toLowerCase()) {
    case "submitted":
    case "merged":
      return "Landed";
    case "abandoned":
      return "Abandoned";
    case "open":
    case "published":
      return "Open";
    default:
      return "Draft";
  }
}

// The first paragraph of Markdown text as plain words: no headings, list
// markers, code fences or emphasis, which a preview shows as noise.
function firstParagraph(markdown: string): string {
  const paragraph = markdown
    .trim()
    .split(/\n\s*\n/)
    .map((block) => block.trim())
    .find((block) => block && !block.startsWith("```"));
  return (paragraph ?? "")
    .replace(/^#{1,6}\s+/gm, "")
    .replace(/^\s*(?:[-*+]|\d+\.)\s+/gm, "")
    .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
    .replace(/[`*_~]/g, "")
    .replace(/\s+/g, " ")
    .trim();
}

function clip(text: string, limit = DESCRIPTION_LIMIT): string {
  const flat = text.replace(/\s+/g, " ").trim();
  if (flat.length <= limit) {
    return flat;
  }
  return `${flat.slice(0, limit - 1).trimEnd()}…`;
}

// shortHash is a small stable hash (FNV-1a) for cache-busting URLs.
export function shortHash(text: string): string {
  let hash = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) {
    hash ^= text.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return (hash >>> 0).toString(36);
}

function jsonLdScript(data: Record<string, unknown>): HeadScript {
  return {
    type: "application/ld+json",
    children: JSON.stringify(data).replace(/</g, "\\u003c")
  };
}

function mergeKeywords(keywords: readonly string[], tags: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of [...keywords, ...tags]) {
    const trimmed = raw.trim();
    if (!trimmed) {
      continue;
    }
    const key = trimmed.toLowerCase();
    if (seen.has(key)) {
      continue;
    }
    seen.add(key);
    out.push(trimmed);
  }
  return out;
}

export function blogListHead(
  posts: readonly BlogPostSocial[],
  origin = SITE_ORIGIN
): {
  meta: HeadMeta[];
  links: Array<{ rel: string; href: string }>;
  scripts: HeadScript[];
} {
  const base = origin.replace(/\/+$/, "");
  const url = `${base}/blogs`;
  const latest = posts[0]?.date ?? "";
  const image = `${base}${BLOG_LIST_IMAGE}?v=${shortHash(`${latest}\n${posts.length}`)}`;
  const imageAlt = "Gitslice Engineering Blog — product updates, agent-scale benchmarks, and self-hosting guides";
  const keywords = mergeKeywords(
    BLOG_LIST_KEYWORDS,
    posts.flatMap((post) => post.tags)
  );

  const structuredData = {
    "@context": "https://schema.org",
    "@type": "Blog",
    name: "Gitslice Blog",
    description: BLOG_LIST_DESCRIPTION,
    url,
    publisher: {
      "@type": "Organization",
      name: "Gitslice",
      url: base,
      logo: {
        "@type": "ImageObject",
        url: `${base}/brand/gitslice-mark.png`
      }
    },
    blogPost: posts.map((post) => ({
      "@type": "BlogPosting",
      headline: post.title,
      description: post.dek,
      datePublished: post.date,
      url: `${base}/blogs/${encodeURIComponent(post.slug)}`,
      image: `${base}${post.image}`,
      keywords: mergeKeywords(post.keywords, post.tags).join(", ")
    }))
  };

  return {
    meta: [
      { title: "Blog · Gitslice" },
      { name: "description", content: BLOG_LIST_DESCRIPTION },
      { name: "keywords", content: keywords.join(", ") },
      { name: "robots", content: "index, follow, max-image-preview:large, max-snippet:-1" },
      { property: "og:type", content: "website" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:locale", content: "en_US" },
      { property: "og:title", content: "Gitslice Blog" },
      { property: "og:description", content: BLOG_LIST_DESCRIPTION },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:secure_url", content: image },
      { property: "og:image:type", content: "image/png" },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: imageAlt },
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: "Gitslice Blog" },
      { name: "twitter:description", content: BLOG_LIST_DESCRIPTION },
      { name: "twitter:image", content: image },
      { name: "twitter:image:alt", content: imageAlt }
    ],
    links: [{ rel: "canonical", href: url }],
    scripts: [jsonLdScript(structuredData)]
  };
}

export function blogPostHead(
  post: BlogPostSocial | undefined,
  origin = SITE_ORIGIN
): {
  meta: HeadMeta[];
  links?: Array<{ rel: string; href: string }>;
  scripts?: HeadScript[];
} {
  if (!post) {
    return {
      meta: [
        { title: "Post not found · Blog · Gitslice" },
        { name: "robots", content: "noindex, follow" }
      ]
    };
  }

  const base = origin.replace(/\/+$/, "");
  const url = `${base}/blogs/${encodeURIComponent(post.slug)}`;
  const description = clip(post.dek);
  const imageVersion = shortHash(`${post.slug}\n${post.title}\n${post.date}\n${post.highlights.join("|")}`);
  const image = `${base}${post.image}?v=${imageVersion}`;
  const keywords = mergeKeywords(post.keywords, post.tags);

  const structuredData = {
    "@context": "https://schema.org",
    "@graph": [
      {
        "@type": "BlogPosting",
        headline: post.title,
        description,
        image: {
          "@type": "ImageObject",
          url: image,
          width: 1200,
          height: 630
        },
        datePublished: post.date,
        dateModified: post.date,
        articleSection: post.category,
        keywords: keywords.join(", "),
        timeRequired: `PT${Math.max(1, Math.round(post.readingMinutes))}M`,
        inLanguage: "en-US",
        mainEntityOfPage: {
          "@type": "WebPage",
          "@id": url
        },
        author: {
          "@type": "Organization",
          name: "Gitslice",
          url: base
        },
        publisher: {
          "@type": "Organization",
          name: "Gitslice",
          url: base,
          logo: {
            "@type": "ImageObject",
            url: `${base}/brand/gitslice-mark.png`
          }
        }
      },
      {
        "@type": "BreadcrumbList",
        itemListElement: [
          {
            "@type": "ListItem",
            position: 1,
            name: "Home",
            item: `${base}/`
          },
          {
            "@type": "ListItem",
            position: 2,
            name: "Blog",
            item: `${base}/blogs`
          },
          {
            "@type": "ListItem",
            position: 3,
            name: post.title,
            item: url
          }
        ]
      }
    ]
  };

  return {
    meta: [
      { title: `${post.title} · Gitslice` },
      { name: "description", content: description },
      { name: "keywords", content: keywords.join(", ") },
      { name: "author", content: "Gitslice" },
      { name: "robots", content: "index, follow, max-image-preview:large, max-snippet:-1" },
      { property: "og:type", content: "article" },
      { property: "og:site_name", content: "Gitslice" },
      { property: "og:locale", content: "en_US" },
      { property: "og:title", content: post.title },
      { property: "og:description", content: description },
      { property: "og:url", content: url },
      { property: "og:image", content: image },
      { property: "og:image:secure_url", content: image },
      { property: "og:image:type", content: "image/png" },
      { property: "og:image:width", content: "1200" },
      { property: "og:image:height", content: "630" },
      { property: "og:image:alt", content: post.imageAlt },
      { property: "article:published_time", content: post.date },
      { property: "article:modified_time", content: post.date },
      { property: "article:section", content: post.category },
      ...post.tags.map((tag) => ({ property: "article:tag", content: tag })),
      { name: "twitter:card", content: "summary_large_image" },
      { name: "twitter:title", content: post.title },
      { name: "twitter:description", content: description },
      { name: "twitter:image", content: image },
      { name: "twitter:image:alt", content: post.imageAlt }
    ],
    links: [{ rel: "canonical", href: url }],
    scripts: [jsonLdScript(structuredData)]
  };
}
