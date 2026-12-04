import { describe, expect, it } from "vitest";

import {
  extractHtmlSummary,
  extractHtmlTitle,
  htmlStartsWithH1,
  isMarkdownFilePath,
  readerHref,
  readerPathFromSplat,
  readerSplatFromPath,
  sliceViewHref
} from "./readerRoutes";
import { readerHead } from "./socialMeta";

describe("readerRoutes", () => {
  it("converts between repository paths and route splats", () => {
    expect(readerSplatFromPath("/antigravity-nic/chrome-agent-bridge/PRIVACY.md")).toBe(
      "antigravity-nic/chrome-agent-bridge/PRIVACY.md"
    );
    expect(readerSplatFromPath("/")).toBe("");
    expect(readerSplatFromPath("")).toBe("");

    expect(readerPathFromSplat("antigravity-nic/chrome-agent-bridge/PRIVACY.md")).toBe(
      "/antigravity-nic/chrome-agent-bridge/PRIVACY.md"
    );
    expect(readerPathFromSplat("")).toBe("");
    expect(readerPathFromSplat(undefined)).toBe("");
  });

  it("builds clean reader and slice URLs while encoding segments", () => {
    const ref = { account: "antigravity-nic", slice: "chrome-agent-mcp" };
    expect(readerHref(ref)).toBe("/read/antigravity-nic/chrome-agent-mcp");
    expect(
      readerHref(ref, "/antigravity-nic/chrome-agent-bridge/PRIVACY.md")
    ).toBe(
      "/read/antigravity-nic/chrome-agent-mcp/antigravity-nic/chrome-agent-bridge/PRIVACY.md"
    );
    expect(
      readerHref(ref, "/docs/my guide.md", "commit_123")
    ).toBe(
      "/read/antigravity-nic/chrome-agent-mcp/docs/my%20guide.md?at=commit_123"
    );

    expect(sliceViewHref(ref)).toBe("/slices/antigravity-nic/chrome-agent-mcp");
    expect(
      sliceViewHref(ref, "/antigravity-nic/chrome-agent-bridge/PRIVACY.md", "c1")
    ).toBe(
      "/slices/antigravity-nic/chrome-agent-mcp?path=%2Fantigravity-nic%2Fchrome-agent-bridge%2FPRIVACY.md&at=c1"
    );
  });

  it("detects Markdown paths and extracts HTML title/summary", () => {
    expect(isMarkdownFilePath("/PRIVACY.md")).toBe(true);
    expect(isMarkdownFilePath("/notes/guide.MARKDOWN")).toBe(true);
    expect(isMarkdownFilePath("/main.ts")).toBe(false);

    const html =
      "<h1>Privacy &amp; <code>Data</code> Policy</h1>\n<p>We collect <strong>no</strong> telemetry.</p>";
    expect(extractHtmlTitle(html)).toBe("Privacy & Data Policy");
    expect(extractHtmlSummary(html)).toBe("We collect no telemetry.");
    expect(htmlStartsWithH1(html)).toBe(true);
    expect(htmlStartsWithH1("<p>Intro</p><h1>Later</h1>")).toBe(false);
  });
});

describe("readerHead", () => {
  it("uses extracted document title and summary when present", () => {
    const head = readerHead({
      account: "antigravity-nic",
      slice: "chrome-agent-mcp",
      description: "Fallback slice description",
      path: "/antigravity-nic/chrome-agent-bridge/PRIVACY.md",
      documentTitle: "Privacy Policy",
      documentSummary: "How Chrome Agent Bridge handles your data.",
      origin: "https://gitslice.io"
    });

    expect(head.meta).toContainEqual({
      title: "Privacy Policy · antigravity-nic/chrome-agent-mcp · Gitslice"
    });
    expect(head.meta).toContainEqual({
      property: "og:title",
      content: "Privacy Policy"
    });
    expect(head.meta).toContainEqual({
      property: "og:description",
      content: "How Chrome Agent Bridge handles your data."
    });
    expect(head.links).toEqual([
      {
        rel: "canonical",
        href: "https://gitslice.io/read/antigravity-nic/chrome-agent-mcp/antigravity-nic/chrome-agent-bridge/PRIVACY.md"
      }
    ]);
  });

  it("falls back to filename and slice description when no heading is extracted", () => {
    const head = readerHead({
      account: "acme",
      slice: "docs",
      description: "Product documentation",
      path: "/docs/changelog.txt",
      origin: "https://gitslice.io"
    });

    expect(head.meta).toContainEqual({
      title: "changelog.txt · acme/docs · Gitslice"
    });
    expect(head.meta).toContainEqual({
      name: "description",
      content: "Product documentation"
    });
    expect(head.meta).not.toContainEqual({
      name: "robots",
      content: "noindex, follow"
    });
  });

  it("marks commit-pinned reader snapshots noindex", () => {
    const head = readerHead({
      account: "acme",
      slice: "docs",
      description: "Product documentation",
      path: "/docs/changelog.txt",
      at: "abc123def456",
      origin: "https://gitslice.io"
    });

    expect(head.meta).toContainEqual({
      name: "robots",
      content: "noindex, follow"
    });
  });
});
