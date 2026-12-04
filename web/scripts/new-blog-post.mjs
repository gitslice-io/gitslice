#!/usr/bin/env node
// Scaffolds a new blog post in src/routes/blog/content/<slug>.md with valid
// YAML frontmatter and numbered sections.
//
// Usage (from web/):
//   pnpm run blog:new my-post-slug --title "My Post Title" --category "Feature"

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webRoot = path.resolve(__dirname, "..");
const contentDir = path.join(webRoot, "src", "routes", "blog", "content");

function parseArgs(argv) {
  let slug = "";
  let title = "";
  let category = "Feature";
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "--title" && argv[i + 1]) {
      title = argv[++i];
    } else if (arg === "--category" && argv[i + 1]) {
      category = argv[++i];
    } else if (!arg.startsWith("-") && !slug) {
      slug = arg;
    }
  }
  return { slug, title, category };
}

function main() {
  const { slug, title, category } = parseArgs(process.argv.slice(2));
  if (!slug || !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(slug)) {
    console.error("Usage: pnpm run blog:new <kebab-case-slug> [--title \"...\"] [--category \"...\"]");
    process.exit(1);
  }
  const outPath = path.join(contentDir, `${slug}.md`);
  if (fs.existsSync(outPath)) {
    console.error(`Post already exists: ${path.relative(webRoot, outPath)}`);
    process.exit(1);
  }

  const today = new Date().toISOString().slice(0, 10);
  const resolvedTitle =
    title ||
    slug
      .split("-")
      .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
      .join(" ");

  const template = `---
title: "${resolvedTitle.replace(/"/g, '\\"')}"
dek: "Write a 1–2 sentence summary (80–300 chars) explaining what shipped, why it matters to users, and the headline takeaway."
date: ${today}
category: ${category}
tags:
  - feature
keywords:
  - Gitslice
  - Git-compatible VCS
  - coding agents
  - monorepo
  - ${slug.replace(/-/g, " ")}
imageAlt: "${resolvedTitle.replace(/"/g, '\\"')} — Gitslice engineering blog"
highlights:
  - First headline metric
  - Second headline takeaway
  - Third headline takeaway
---

Open with 1–2 direct paragraphs explaining the user problem and what changed.

\`\`\`metrics
title: Key takeaways
items:
  - label: Metric one
    value: "10x"
    detail: Short context
    accent: sky
  - label: Metric two
    value: "0"
    detail: Short context
    accent: emerald
\`\`\`

## 1. What changed

Describe user-visible behavior, commands, and limits. Link to \`/doc/...\` for reference details.

\`\`\`bash
gs init <account>:<slice>
\`\`\`

## 2. How to try it

\`\`\`callout
type: tip
title: Try it now
body: Install the CLI from \`/doc/cli\` and run \`gs init\` to test this workflow.
\`\`\`
`;

  fs.writeFileSync(outPath, template, "utf8");
  console.log(`Created ${path.relative(webRoot, outPath)}`);
  console.log("Next steps:");
  console.log("  1. Fill in frontmatter (dek, tags, keywords, highlights) and article body.");
  console.log("  2. Generate the 1200x630 OG thumbnail: pnpm run blog:og");
  console.log("  3. Verify editorial, SEO, and link checks: pnpm exec vitest run src/routes/blog");
}

main();
