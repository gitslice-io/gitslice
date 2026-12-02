import { parseBlogPostFile, type BlogPost, type BlogPostMeta } from "./frontmatter";

export type { BlogPost, BlogPostMeta };

// Every Markdown file in ./content/*.md is discovered automatically at build
// time from its YAML frontmatter — adding a new post requires no edits here.
const rawPostModules = import.meta.glob<string>("./content/*.md", {
  eager: true,
  import: "default",
  query: "?raw"
});

const allPosts: BlogPost[] = Object.entries(rawPostModules)
  .map(([filePath, raw]) => {
    const slug = filePath.replace(/^.*\/([^/]+)\.md$/, "$1");
    return parseBlogPostFile(slug, raw);
  })
  .sort((left, right) => right.date.localeCompare(left.date) || left.slug.localeCompare(right.slug));

const postsBySlug = new Map<string, BlogPost>(allPosts.map((post) => [post.slug, post]));

export const blogPostIndex: BlogPostMeta[] = allPosts.map(({ markdown: _markdown, ...meta }) => meta);

export function getPostMeta(slug: string): BlogPostMeta | undefined {
  const post = postsBySlug.get(slug);
  if (!post) {
    return undefined;
  }
  const { markdown: _markdown, ...meta } = post;
  return meta;
}

export async function loadPostMarkdown(slug: string): Promise<string | undefined> {
  return postsBySlug.get(slug)?.markdown;
}

export async function loadPost(slug: string): Promise<BlogPost | undefined> {
  return postsBySlug.get(slug);
}
