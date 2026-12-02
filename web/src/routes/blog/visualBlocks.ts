import { parse as parseYaml } from "yaml";

export const VISUAL_BLOCK_LANGS = new Set(["metrics", "bar-chart", "callout", "compare"]);

const ACCENTS = new Set(["sky", "emerald", "violet", "amber", "rose"]);
const CALLOUT_TYPES = new Set(["note", "tip", "warning", "benchmark"]);

function escapeHtml(text: string): string {
  return String(text)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

// Inline markdown-lite for callout bodies: `code` and **bold**.
function renderInline(text: string): string {
  return escapeHtml(text)
    .replace(/`([^`]+)`/g, "<code>$1</code>")
    .replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
}

function parseBlockObject(lang: string, raw: string): Record<string, unknown> {
  const parsed = parseYaml(raw);
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(`Blog "${lang}" block must contain a YAML mapping.`);
  }
  return parsed as Record<string, unknown>;
}

function renderMetricsBlock(raw: string): string {
  const data = parseBlockObject("metrics", raw);
  const items = Array.isArray(data.items) ? data.items : [];
  if (items.length === 0) {
    throw new Error('Blog "metrics" block requires a non-empty "items" array.');
  }
  const title = typeof data.title === "string" && data.title.trim() ? data.title.trim() : "";
  const cards = items
    .map((entry) => {
      const item = (entry && typeof entry === "object" ? entry : {}) as Record<string, unknown>;
      const label = typeof item.label === "string" ? item.label.trim() : "";
      const value = item.value != null ? String(item.value).trim() : "";
      const detail = typeof item.detail === "string" ? item.detail.trim() : "";
      const accent =
        typeof item.accent === "string" && ACCENTS.has(item.accent) ? ` blog-accent-${item.accent}` : "";
      if (!label || !value) {
        throw new Error('Each item in a "metrics" block requires "label" and "value".');
      }
      return (
        `<div class="blog-metric-card${accent}">` +
        `<div class="blog-metric-label">${escapeHtml(label)}</div>` +
        `<div class="blog-metric-value">${escapeHtml(value)}</div>` +
        (detail ? `<div class="blog-metric-detail">${escapeHtml(detail)}</div>` : "") +
        `</div>`
      );
    })
    .join("");

  return (
    `<section class="blog-visual blog-metrics not-prose">` +
    (title ? `<div class="blog-visual-header"><div class="blog-visual-title">${escapeHtml(title)}</div></div>` : "") +
    `<div class="blog-metrics-grid">${cards}</div>` +
    `</section>\n`
  );
}

function renderBarChartBlock(raw: string): string {
  const data = parseBlockObject("bar-chart", raw);
  const items = Array.isArray(data.items) ? data.items : [];
  if (items.length === 0) {
    throw new Error('Blog "bar-chart" block requires a non-empty "items" array.');
  }
  const title = typeof data.title === "string" && data.title.trim() ? data.title.trim() : "";
  const subtitle = typeof data.subtitle === "string" && data.subtitle.trim() ? data.subtitle.trim() : "";
  const unit = typeof data.unit === "string" ? data.unit.trim() : "";
  const scale = data.scale === "log" ? "log" : "linear";

  const parsedItems = items.map((entry) => {
    const item = (entry && typeof entry === "object" ? entry : {}) as Record<string, unknown>;
    const label = typeof item.label === "string" ? item.label.trim() : "";
    const value = Number(item.value);
    if (!label || !Number.isFinite(value) || value < 0) {
      throw new Error('Each item in a "bar-chart" block requires "label" and non-negative numeric "value".');
    }
    const display =
      typeof item.display === "string" && item.display.trim()
        ? item.display.trim()
        : unit
          ? `${value} ${unit}`
          : String(value);
    const note = typeof item.note === "string" ? item.note.trim() : "";
    const highlight = Boolean(item.highlight);
    return { label, value, display, note, highlight };
  });

  const maxVal = Math.max(...parsedItems.map((i) => i.value), 0);
  const minPositive = Math.min(...parsedItems.filter((i) => i.value > 0).map((i) => i.value), 1);

  const widthPct = (val: number): number => {
    if (maxVal <= 0 || val <= 0) return 2;
    if (scale === "log") {
      const floor = Math.min(minPositive / 2, maxVal / 100);
      const num = Math.log10(val / floor);
      const den = Math.log10(maxVal / floor);
      return den > 0 ? Math.max(4, Math.min(100, (num / den) * 100)) : 100;
    }
    return Math.max(3, Math.min(100, (val / maxVal) * 100));
  };

  const rows = parsedItems
    .map((item) => {
      const pct = widthPct(item.value).toFixed(1);
      const hi = item.highlight ? " blog-bar-highlight" : "";
      return (
        `<div class="blog-bar-row${hi}">` +
        `<div class="blog-bar-meta">` +
        `<span class="blog-bar-label">${escapeHtml(item.label)}</span>` +
        `<span class="blog-bar-value">${escapeHtml(item.display)}</span>` +
        `</div>` +
        `<div class="blog-bar-track"><div class="blog-bar-fill" style="width:${pct}%"></div></div>` +
        (item.note ? `<div class="blog-bar-note">${escapeHtml(item.note)}</div>` : "") +
        `</div>`
      );
    })
    .join("");

  return (
    `<figure class="blog-visual blog-barchart not-prose">` +
    (title || subtitle
      ? `<figcaption class="blog-visual-header">` +
        (title ? `<div class="blog-visual-title">${escapeHtml(title)}</div>` : "") +
        (subtitle ? `<div class="blog-visual-subtitle">${escapeHtml(subtitle)}</div>` : "") +
        `</figcaption>`
      : "") +
    `<div class="blog-barchart-rows">${rows}</div>` +
    `</figure>\n`
  );
}

function renderCalloutBlock(raw: string): string {
  const data = parseBlockObject("callout", raw);
  const type = typeof data.type === "string" && CALLOUT_TYPES.has(data.type) ? data.type : "note";
  const title = typeof data.title === "string" ? data.title.trim() : "";
  const body = typeof data.body === "string" ? data.body.trim() : "";
  if (!body) {
    throw new Error('Blog "callout" block requires a non-empty "body".');
  }
  const badge = type.charAt(0).toUpperCase() + type.slice(1);
  return (
    `<aside class="blog-visual blog-callout blog-callout-${type} not-prose">` +
    `<div class="blog-callout-head">` +
    `<span class="blog-callout-badge">${escapeHtml(badge)}</span>` +
    (title ? `<span class="blog-callout-title">${escapeHtml(title)}</span>` : "") +
    `</div>` +
    `<p class="blog-callout-body">${renderInline(body)}</p>` +
    `</aside>\n`
  );
}

function renderCompareBlock(raw: string): string {
  const data = parseBlockObject("compare", raw);
  const title = typeof data.title === "string" && data.title.trim() ? data.title.trim() : "";
  const columns = Array.isArray(data.columns) ? data.columns.map(String) : [];
  const rows = Array.isArray(data.rows) ? data.rows : [];
  if (columns.length < 2 || rows.length === 0) {
    throw new Error('Blog "compare" block requires at least 2 "columns" and 1 row in "rows".');
  }

  const headCells = columns.map((col) => `<th>${escapeHtml(col)}</th>`).join("");
  const bodyRows = rows
    .map((row) => {
      if (!Array.isArray(row)) {
        throw new Error('Each entry in a "compare" block "rows" must be an array.');
      }
      const cells = columns
        .map((_, idx) => `<td>${renderInline(row[idx] != null ? String(row[idx]) : "")}</td>`)
        .join("");
      return `<tr>${cells}</tr>`;
    })
    .join("");

  return (
    `<figure class="blog-visual blog-compare not-prose">` +
    (title ? `<figcaption class="blog-visual-header"><div class="blog-visual-title">${escapeHtml(title)}</div></figcaption>` : "") +
    `<div class="blog-compare-scroll"><table><thead><tr>${headCells}</tr></thead><tbody>${bodyRows}</tbody></table></div>` +
    `</figure>\n`
  );
}

export function renderVisualBlock(lang: string, raw: string): string | null {
  switch (lang) {
    case "metrics":
      return renderMetricsBlock(raw);
    case "bar-chart":
      return renderBarChartBlock(raw);
    case "callout":
      return renderCalloutBlock(raw);
    case "compare":
      return renderCompareBlock(raw);
    default:
      return null;
  }
}
