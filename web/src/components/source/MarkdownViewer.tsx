import { useEffect, useRef, useState, type MouseEvent } from "react";

import { isDarkTheme, renderMermaid, svgDataUrl } from "../../lib/diagram";
import { markRepoImages, resolvePictures, resolveRepoLink } from "../../lib/repoLinks";
import { sanitizeHtml } from "../../lib/sanitize";
import { THEME_CHANGE_EVENT } from "../../theme";

const PROSE_CLASS =
  "prose prose-slate dark:prose-invert prose-sm max-w-none [&_:not(pre)>code]:[overflow-wrap:anywhere] prose-a:text-sky-700 dark:prose-a:text-sky-300 prose-a:underline [&_a:has(>img)]:no-underline prose-img:inline-block prose-img:my-1 prose-img:align-middle prose-code:text-zinc-900 dark:prose-code:text-zinc-100 prose-code:before:content-none prose-code:after:content-none prose-pre:border prose-pre:border-slate-200 dark:prose-pre:border-zinc-800 prose-pre:bg-slate-50 dark:prose-pre:bg-zinc-950 prose-pre:text-zinc-900 dark:prose-pre:text-zinc-100";

const READER_PROSE_CLASS =
  "prose prose-slate dark:prose-invert max-w-none prose-headings:font-semibold prose-headings:tracking-tight prose-h1:text-3xl prose-h1:leading-tight sm:prose-h1:text-4xl prose-h2:mt-10 prose-h2:border-b prose-h2:border-slate-200 dark:prose-h2:border-zinc-800 prose-h2:pb-2 prose-p:leading-7 prose-a:text-sky-700 dark:prose-a:text-sky-300 prose-a:underline prose-a:underline-offset-2 [&_a:has(>img)]:no-underline prose-img:inline-block prose-img:my-1 prose-img:align-middle prose-code:text-zinc-900 dark:prose-code:text-zinc-100 prose-code:before:content-none prose-code:after:content-none [&_:not(pre)>code]:rounded [&_:not(pre)>code]:bg-slate-100 dark:[&_:not(pre)>code]:bg-zinc-800/80 [&_:not(pre)>code]:px-1.5 [&_:not(pre)>code]:py-0.5 [&_:not(pre)>code]:text-[0.875em] [&_:not(pre)>code]:font-normal [&_:not(pre)>code]:[overflow-wrap:anywhere] prose-pre:border prose-pre:border-slate-200 dark:prose-pre:border-zinc-800 prose-pre:bg-slate-50 dark:prose-pre:bg-zinc-900 prose-pre:text-zinc-900 dark:prose-pre:text-zinc-100";

interface MarkdownRenderState {
  error: boolean;
  html: string | null;
}

interface MarkdownViewerProps {
  // The document's Markdown, rendered and sanitized here, in the browser.
  source?: string;
  // Or the document already rendered and sanitized by the server
  // (RenderFile), shown as it is on the first render (on the server and in
  // the browser alike, so a server-rendered page hydrates without a
  // mismatch), then with its <picture>s resolved for the site's theme.
  html?: string;
  // When the document lives in a repository directory, its relative links open
  // that path in the app (instead of resolving against the page's own address),
  // and its relative images are loaded from the repository with loadImage
  // (a data: URL, or null when the file cannot be shown). Without loadImage, or
  // when it gives null, an image shows its alt text.
  links?: {
    directory: string;
    // The project root its root-absolute image paths ("/img/x.png") are
    // relative to; without one they are left alone.
    root?: string | null;
    onOpenPath(path: string): void;
    loadImage?(path: string): Promise<string | null>;
  };
  // "compact" fits inside code-browser panels; "reader" uses larger editorial
  // typography for standalone /read/... pages.
  variant?: "compact" | "reader";
}

export function MarkdownViewer({
  source = "",
  html: serverHtml,
  links,
  variant = "compact"
}: MarkdownViewerProps): JSX.Element {
  const proseClass = variant === "reader" ? READER_PROSE_CLASS : PROSE_CLASS;
  const wrapperClass = variant === "reader" ? "" : "p-4";
  const [rendered, setRendered] = useState<MarkdownRenderState>({
    error: false,
    html: serverHtml ?? null
  });
  const imageDirectory = links?.directory;
  const imageRoot = links?.root;
  // A <picture> shows the image for the site's theme, so a toggle re-renders.
  const [dark, setDark] = useState(isDarkTheme);
  useEffect(() => {
    const sync = () => setDark(isDarkTheme());
    window.addEventListener(THEME_CHANGE_EVENT, sync);
    return () => window.removeEventListener(THEME_CHANGE_EVENT, sync);
  }, []);

  useEffect(() => {
    if (serverHtml === undefined) {
      return;
    }
    // Already safe: only the theme's choice of picture is left to make.
    const html = resolvePictures(serverHtml, dark);
    setRendered((current) => (current.html === html && !current.error ? current : { error: false, html }));
  }, [serverHtml, dark]);

  useEffect(() => {
    if (serverHtml !== undefined) {
      return;
    }
    let active = true;

    async function renderMarkdown() {
      setRendered({ error: false, html: null });

      try {
        const { marked } = await import("marked");
        const parsed = marked(source, { async: false });
        const sanitized = resolvePictures(await sanitizeHtml(parsed), dark);
        // The browser must not request a repository image from the page's own
        // address, where it does not exist: mark it before it is inserted.
        const html = imageDirectory === undefined ? sanitized : markRepoImages(sanitized, imageDirectory, imageRoot);

        if (active) {
          setRendered({ error: false, html });
        }
      } catch {
        if (active) {
          setRendered({ error: true, html: null });
        }
      }
    }

    renderMarkdown();

    return () => {
      active = false;
    };
  }, [source, imageDirectory, imageRoot, dark, serverHtml]);

  const container = useRef<HTMLDivElement>(null);
  const linkDirectory = links?.directory;
  const openPath = links?.onOpenPath;
  // Read through a ref so a loader that changes identity does not reload every
  // image of the document.
  const loadImage = useRef(links?.loadImage);
  loadImage.current = links?.loadImage;

  function followRelativeLink(event: MouseEvent<HTMLElement>) {
    if (
      !openPath ||
      linkDirectory === undefined ||
      event.defaultPrevented ||
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) {
      return;
    }
    const anchor = (event.target as HTMLElement | null)?.closest("a");
    const path = anchor ? resolveRepoLink(linkDirectory, anchor.getAttribute("href")) : null;
    if (!path) {
      return;
    }
    event.preventDefault();
    openPath(path);
  }

  // A relative image points at a repository file. It is loaded through the
  // API; one that cannot be shown is replaced by its alt text.
  useEffect(() => {
    const root = container.current;
    if (!root || rendered.html === null) {
      return;
    }
    let active = true;
    const loads = new Map<string, Promise<string | null>>();
    for (const image of Array.from(root.querySelectorAll<HTMLImageElement>("img[data-repo-image]"))) {
      const path = image.getAttribute("data-repo-image") ?? "";
      let load = loads.get(path);
      if (!load) {
        const loader = loadImage.current;
        load = loader ? loader(path).catch(() => null) : Promise.resolve(null);
        loads.set(path, load);
      }
      load.then((url) => {
        if (!active || !image.isConnected) {
          return;
        }
        if (url) {
          image.setAttribute("src", url);
          image.removeAttribute("data-repo-image");
          return;
        }
        const stand = document.createElement("span");
        stand.className = "text-slate-500 dark:text-zinc-400";
        stand.textContent = image.getAttribute("alt") ? `[${image.getAttribute("alt")}]` : "";
        image.replaceWith(stand);
      });
    }
    return () => {
      active = false;
    };
  }, [rendered.html]);

  // Fenced ```mermaid blocks become diagrams. The diagram is shown as an image
  // (see lib/diagram), so the block's text is never trusted as markup.
  useEffect(() => {
    const root = container.current;
    if (!root || rendered.html === null) {
      return;
    }
    const blocks = Array.from(root.querySelectorAll<HTMLElement>("pre > code.language-mermaid"));
    let active = true;
    for (const block of blocks) {
      const pre = block.parentElement;
      renderMermaid(block.textContent ?? "", isDarkTheme()).then(
        (svg) => {
          if (!active || !pre?.isConnected) {
            return;
          }
          const image = document.createElement("img");
          image.alt = "Mermaid diagram";
          image.className = "h-auto max-w-full rounded-md bg-white p-2 dark:bg-zinc-950";
          // Sized to the diagram, not to the page (see DiagramViewer).
          image.addEventListener("load", () => {
            if (image.naturalWidth > 0) {
              image.style.width = `${image.naturalWidth}px`;
            }
          });
          // Never leave a broken image icon if a browser rejects the SVG data URL.
          image.addEventListener("error", () => {
            if (active && image.isConnected) {
              image.replaceWith(pre);
            }
          });
          image.src = svgDataUrl(svg);
          pre.replaceWith(image);
        },
        () => undefined // the block stays as source
      );
    }
    return () => {
      active = false;
    };
  }, [rendered.html]);

  if (rendered.html !== null) {
    return (
      <div className={wrapperClass} onClick={followRelativeLink} ref={container}>
        <div
          className={proseClass}
          dangerouslySetInnerHTML={{ __html: rendered.html }}
        />
      </div>
    );
  }

  // Not rendered yet (the server's HTML, and the browser until the renderer
  // has loaded): the text as plain paragraphs in the rendered document's own
  // box. Prose keeps its height when the Markdown replaces it, so what is
  // below does not move; raw source in one unwrapped line did.
  if (!rendered.error) {
    return (
      <div className={wrapperClass}>
        <div className={proseClass}>
          {source
            .split(/\n\s*\n/)
            .filter((paragraph) => paragraph.trim() !== "")
            .map((paragraph, index) => (
              <p key={index}>{paragraph}</p>
            ))}
        </div>
      </div>
    );
  }

  return (
    <div>
      {rendered.error ? (
        <div className="border-b border-slate-200 dark:border-zinc-800 bg-amber-50 dark:bg-amber-950/30 px-4 py-3 text-xs text-amber-800 dark:text-amber-200">
          Markdown preview unavailable. Showing raw source.
        </div>
      ) : null}
      <pre className="min-w-max overflow-visible bg-white dark:bg-zinc-900 p-4 text-sm leading-6 text-zinc-900 dark:text-zinc-100">
        <code>{source}</code>
      </pre>
    </div>
  );
}
