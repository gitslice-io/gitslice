// Rendering of diagram sources (Mermaid, Graphviz DOT) to SVG. Both engines are
// large and load on first use. The SVG is shown through an <img> with a data
// URL, which cannot run scripts or load anything, so the diagram source is
// never trusted with the page.

// Both engines are served as static files (public/vendor, copied by
// scripts/copy-vendor.mjs) and imported by URL on first use, so they cost the
// build nothing.
type Mermaid = typeof import("mermaid").default;
type VizModule = typeof import("@viz-js/viz");

const MERMAID_URL = "/vendor/mermaid/mermaid.esm.min.mjs";
const VIZ_URL = "/vendor/viz/viz.js";

let mermaidCount = 0;
// Mermaid uses global singleton state for initialize/render, so serialize calls
// when a Markdown document contains multiple ```mermaid blocks.
let mermaidQueue: Promise<unknown> = Promise.resolve();

export function renderMermaid(source: string, dark: boolean): Promise<string> {
  const run = mermaidQueue.then(async () => {
    const { default: mermaid } = (await import(/* @vite-ignore */ MERMAID_URL)) as { default: Mermaid };
    mermaid.initialize({
      class: { htmlLabels: false },
      flowchart: { htmlLabels: false },
      htmlLabels: false,
      securityLevel: "strict",
      startOnLoad: false,
      theme: dark ? "dark" : "default"
    });
    mermaidCount += 1;
    const { svg } = await mermaid.render(`diagram-${mermaidCount}`, source);
    return svg;
  });
  // Keep the queue alive even if one diagram has a syntax error.
  mermaidQueue = run.catch(() => undefined);
  return run;
}

export async function renderDot(source: string): Promise<string> {
  const { instance } = (await import(/* @vite-ignore */ VIZ_URL)) as VizModule;
  const viz = await instance();
  return viz.renderString(source, { format: "svg" });
}

// prepareStandaloneSvg converts rendered SVG markup into strictly well-formed
// standalone XML suitable for <img src="data:image/svg+xml;...">:
// - closes HTML void tags (like <br> inside Mermaid <foreignObject> labels)
//   and resolves HTML entities via HTML5 parsing + XMLSerializer
// - ensures xmlns="http://www.w3.org/2000/svg" is declared
// - derives numeric width/height from viewBox when Mermaid emits width="100%"
//   so browsers compute accurate naturalWidth/naturalHeight on <img>.
export function prepareStandaloneSvg(svg: string): string {
  const trimmed = svg.trim();
  if (!trimmed) {
    return trimmed;
  }

  if (typeof document !== "undefined" && typeof XMLSerializer !== "undefined") {
    const wrapper = document.createElement("div");
    wrapper.innerHTML = trimmed;
    const svgEl = wrapper.querySelector("svg");
    if (svgEl) {
      if (trimmed.includes("xlink:") && !svgEl.getAttribute("xmlns:xlink")) {
        svgEl.setAttributeNS("http://www.w3.org/2000/xmlns/", "xmlns:xlink", "http://www.w3.org/1999/xlink");
      }
      const viewBox = svgEl.getAttribute("viewBox");
      if (viewBox) {
        const parts = viewBox.trim().split(/[\s,]+/).map(Number);
        if (
          parts.length === 4 &&
          Number.isFinite(parts[2]) &&
          parts[2] > 0 &&
          Number.isFinite(parts[3]) &&
          parts[3] > 0
        ) {
          const widthAttr = svgEl.getAttribute("width")?.trim() ?? "";
          const heightAttr = svgEl.getAttribute("height")?.trim() ?? "";
          if (!widthAttr || widthAttr.endsWith("%")) {
            svgEl.setAttribute("width", String(Math.ceil(parts[2])));
          }
          if (!heightAttr || heightAttr.endsWith("%")) {
            svgEl.setAttribute("height", String(Math.ceil(parts[3])));
          }
        }
      }
      return new XMLSerializer().serializeToString(svgEl);
    }
  }

  return trimmed
    .replace(/<(br|hr)(\s[^>]*)?(?<!\/)>/gi, "<$1$2/>")
    .replace(/&nbsp;/g, "&#160;");
}

export function svgDataUrl(svg: string) {
  const standalone = prepareStandaloneSvg(svg);
  const bytes = new TextEncoder().encode(standalone);
  let binary = "";
  for (const byte of bytes) {
    binary += String.fromCharCode(byte);
  }
  return `data:image/svg+xml;base64,${window.btoa(binary)}`;
}

export function isDarkTheme() {
  return typeof document !== "undefined" && document.documentElement.classList.contains("dark");
}
