# Blog posts

Every post is a single Markdown file at `content/<slug>.md` with YAML
frontmatter, automatically discovered by `postIndex.ts` (sorted newest-first)
and published at `https://gitslice.io/blogs/<slug>`.

## Creating a new post

```bash
cd web
pnpm run blog:new my-post-slug --title "My Post Title" --category "Performance"
# edit src/routes/blog/content/my-post-slug.md
pnpm run blog:og
pnpm exec vitest run src/routes/blog src/lib/socialMeta.test.ts
```

### Frontmatter schema

Required YAML frontmatter fields (validated in CI):

- `title`: Post title (≤ 120 chars).
- `dek`: 1–2 sentence summary (80–340 chars; used for meta description and OG/X preview).
- `date`: Publish date in `YYYY-MM-DD`.
- `category`: Section label (e.g. `Self-Hosting`, `CI & GitHub`, `Workflows`, `Automations`, `Performance`, `Git Compatibility`, `Benchmarks`, `Agents`, `Architecture`).
- `tags`: 1–3 short tags.
- `keywords`: At least 5 search keywords for `<meta name="keywords">` and JSON-LD.
- `imageAlt`: Descriptive alt text for the 1200×630 social thumbnail.
- `highlights`: 2–3 short chips rendered on the 1200×630 OG card.
- `readingMinutes` *(optional)*: Auto-estimated from word count if omitted.
- `image` *(optional)*: Defaults to `/blog/og/<slug>.png`.

## Audience: users, not us

The blog is written for people who use Gitslice. Describe what a feature
does for them, how to use it, and what to expect. Do not describe how we run
or build the service:

- No hosting or infrastructure: Cloud Run, Cloudflare Workers, R2, Neon,
  Cloud Build, instances, CPU throttling, scale to zero, and so on.
- No server internals: internal endpoints and self requests, queues, leases,
  migrations, table names, cache directories, package or file paths in our
  source, and design doc numbers.
- Keep user-visible behavior: commands, settings, limits, retry schedules,
  error messages, what is pushed or stored, and security guarantees a user
  relies on (stated as guarantees, not as how they are implemented).

If a detail only makes sense to someone reading our source, it belongs in
`design/`, not in a post. Before landing, reread the post as a user would and
cut anything they can't act on.

## Style and reusable visual blocks

Plain, direct sentences; numbered `##` sections; code blocks for commands.
Every fenced block names its language (`bash`, `yaml`, `go`, ...) so it is
highlighted; add `title=<file>` after the language to label a file
(`yaml title=.gitslice/automations.yaml`). Link to the docs (`/doc/...`) for
reference material instead of repeating it.

For consistent, light/dark-theme-aware visuals without hand-coding SVGs, use:

- ```` ```mermaid ```` — flowcharts and architecture diagrams.
- ```` ```metrics ```` — responsive KPI stat cards (`title`, `items: [{ label, value, detail, accent }]`).
- ```` ```bar-chart ```` — proportional horizontal bar chart (`title`, `subtitle`, `scale: linear|log`, `items: [{ label, value, display, highlight, note }]`).
- ```` ```callout ```` — highlighted callout (`type: note|tip|warning|benchmark`, `title`, `body`).
- ```` ```compare ```` — structured comparison table (`title`, `columns`, `rows`).

`renderPost.ts` renders posts on the server, and `renderPost.test.ts` enforces
frontmatter, SEO lengths, `/doc/...` links, image alt text, internal-term
rules, and 1200×630 PNG thumbnails in CI.
