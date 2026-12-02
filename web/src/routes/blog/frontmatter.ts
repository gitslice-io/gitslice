import { parse as parseYaml } from "yaml";

export interface BlogPostMeta {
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

export interface BlogPost extends BlogPostMeta {
  markdown: string;
}

const FRONTMATTER_RE = /^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/;
const WORDS_PER_MINUTE = 220;

export function estimateReadingMinutes(markdown: string): number {
  const plain = markdown
    .replace(/```[\s\S]*?```/g, " ")
    .replace(/`[^`]*`/g, " ")
    .replace(/!\[[^\]]*\]\([^)]*\)/g, " ")
    .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
    .replace(/[#>*_~|]/g, " ");
  const words = plain.trim().split(/\s+/).filter(Boolean).length;
  return Math.max(1, Math.round(words / WORDS_PER_MINUTE));
}

function asString(value: unknown, field: string, slug: string): string {
  if (typeof value !== "string" || !value.trim()) {
    throw new Error(`Blog post "${slug}" is missing required string frontmatter field "${field}".`);
  }
  return value.trim();
}

function asStringList(value: unknown, field: string, slug: string): string[] {
  if (!Array.isArray(value)) {
    throw new Error(`Blog post "${slug}" is missing required array frontmatter field "${field}".`);
  }
  return value
    .map((item) => (typeof item === "string" ? item.trim() : ""))
    .filter(Boolean);
}

export function parseBlogPostFile(slug: string, raw: string): BlogPost {
  const match = raw.match(FRONTMATTER_RE);
  if (!match) {
    throw new Error(`Blog post "${slug}" is missing YAML frontmatter delimited by ---.`);
  }
  const [, yamlText, body] = match;
  const parsed = parseYaml(yamlText);
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(`Blog post "${slug}" has invalid YAML frontmatter.`);
  }
  const data = parsed as Record<string, unknown>;
  const markdown = body.trim();
  const readingMinutes =
    typeof data.readingMinutes === "number" && Number.isFinite(data.readingMinutes) && data.readingMinutes > 0
      ? Math.round(data.readingMinutes)
      : estimateReadingMinutes(markdown);
  const image =
    typeof data.image === "string" && data.image.trim()
      ? data.image.trim()
      : `/blog/og/${slug}.png`;

  return {
    slug,
    title: asString(data.title, "title", slug),
    dek: asString(data.dek, "dek", slug),
    date: asString(data.date, "date", slug),
    readingMinutes,
    category: asString(data.category, "category", slug),
    tags: asStringList(data.tags, "tags", slug),
    keywords: asStringList(data.keywords, "keywords", slug),
    image,
    imageAlt: asString(data.imageAlt, "imageAlt", slug),
    highlights: asStringList(data.highlights, "highlights", slug),
    markdown
  };
}
