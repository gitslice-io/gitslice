import { normalizeRelativePath } from "./repoPaths";
import type { SliceRouteParams } from "./sliceRoutes";

// readerSplatFromPath turns a repository path ("/a/b/PRIVACY.md") into the
// relative splat carried in /read/$account/$slice/$ ("a/b/PRIVACY.md").
export function readerSplatFromPath(path: string | undefined): string {
  return normalizeRelativePath(path ?? "");
}

// readerPathFromSplat turns a route splat ("a/b/PRIVACY.md") back into the
// repository path the slice APIs expect ("/a/b/PRIVACY.md"), or "" for root.
export function readerPathFromSplat(splat: string | undefined): string {
  const relative = normalizeRelativePath(splat ?? "");
  return relative ? `/${relative}` : "";
}

function encodePathSegments(relativePath: string): string {
  return relativePath
    .split("/")
    .filter(Boolean)
    .map((segment) => encodeURIComponent(segment))
    .join("/");
}

// readerHref builds a clean shareable reader URL:
//   /read/<account>/<slice>/<path/to/file.md>[?at=<commit>]
export function readerHref(
  ref: SliceRouteParams,
  path?: string,
  at?: string
): string {
  const base = `/read/${encodeURIComponent(ref.account)}/${encodeURIComponent(ref.slice)}`;
  const splat = readerSplatFromPath(path);
  const pathname = splat ? `${base}/${encodePathSegments(splat)}` : base;
  const trimmedAt = at?.trim() ?? "";
  return trimmedAt ? `${pathname}?at=${encodeURIComponent(trimmedAt)}` : pathname;
}

// sliceViewHref builds the full Gitslice slice browser URL corresponding to a
// reader page, preserving both path and pinned commit.
export function sliceViewHref(
  ref: SliceRouteParams,
  path?: string,
  at?: string
): string {
  const base = `/slices/${encodeURIComponent(ref.account)}/${encodeURIComponent(ref.slice)}`;
  const params = new URLSearchParams();
  const normalizedPath = readerPathFromSplat(path);
  if (normalizedPath) {
    params.set("path", normalizedPath);
  }
  const trimmedAt = at?.trim() ?? "";
  if (trimmedAt) {
    params.set("at", trimmedAt);
  }
  const query = params.toString();
  return query ? `${base}?${query}` : base;
}

// isMarkdownFilePath reports whether a repository path is a Markdown document
// that the server's RenderFile RPC can render.
export function isMarkdownFilePath(path: string): boolean {
  const lower = path.toLowerCase();
  return lower.endsWith(".md") || lower.endsWith(".markdown");
}

function decodeHtmlEntities(text: string): string {
  return text
    .replace(/&amp;/g, "&")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&quot;/g, '"')
    .replace(/&#39;|&apos;/g, "'")
    .replace(/&#(\d+);/g, (_, code: string) => {
      const n = Number(code);
      return Number.isFinite(n) ? String.fromCodePoint(n) : "";
    })
    .replace(/&#x([0-9a-f]+);/gi, (_, hex: string) => {
      const n = Number.parseInt(hex, 16);
      return Number.isFinite(n) ? String.fromCodePoint(n) : "";
    });
}

function stripTags(html: string): string {
  return decodeHtmlEntities(html.replace(/<[^>]*>/g, " "))
    .replace(/\s+/g, " ")
    .trim();
}

// extractHtmlTitle reads the first <h1> text from rendered Markdown HTML for
// page titles and link previews.
export function extractHtmlTitle(html: string): string {
  const match = /<h1\b[^>]*>([\s\S]*?)<\/h1>/i.exec(html);
  return match ? stripTags(match[1]) : "";
}

// extractHtmlSummary reads the first non-empty <p> text from rendered Markdown
// HTML for meta descriptions and link previews.
export function extractHtmlSummary(html: string): string {
  const pattern = /<p\b[^>]*>([\s\S]*?)<\/p>/gi;
  let match: RegExpExecArray | null;
  while ((match = pattern.exec(html)) !== null) {
    const text = stripTags(match[1]);
    if (text) {
      return text;
    }
  }
  return "";
}

// htmlStartsWithH1 reports whether rendered Markdown begins with an <h1>
// heading, so ReaderPage avoids duplicating a title above the document.
export function htmlStartsWithH1(html: string): boolean {
  return /^\s*(?:<!--[\s\S]*?-->\s*)*<h1\b/i.test(html);
}
