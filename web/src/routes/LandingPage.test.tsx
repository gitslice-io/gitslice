import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    className,
    params,
    to
  }: {
    children: ReactNode;
    className?: string;
    params?: Record<string, string>;
    to: string;
  }) => {
    let href = to;
    for (const [key, value] of Object.entries(params ?? {})) {
      href = href.replace(`$${key}`, value);
    }
    return (
      <a className={className} href={href}>
        {children}
      </a>
    );
  }
}));
vi.mock("../components/ThemeToggle", () => ({ ThemeToggle: () => null }));

import { LandingPage } from "./LandingPage";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("LandingPage", () => {
  it("links to the source, GitHub mirror, trust pages, and contact email", () => {
    render(<LandingPage />);
    expect(screen.getByRole("link", { name: "gitslice/gitslice" })).toHaveAttribute(
      "href",
      "/slices/gitslice/gitslice"
    );
    const footer = within(screen.getByRole("navigation", { name: "Footer" }));
    expect(footer.getByRole("link", { name: "Source" })).toHaveAttribute("href", "/slices/gitslice/gitslice");
    expect(footer.getByRole("link", { name: "GitHub Mirror" })).toHaveAttribute(
      "href",
      "https://github.com/gitslice-io/gitslice"
    );
    expect(footer.getByRole("link", { name: "Blog" })).toHaveAttribute("href", "/blogs");
    expect(footer.getByRole("link", { name: "Docs" })).toHaveAttribute("href", "/doc");
    expect(footer.getByRole("link", { name: "Security" })).toHaveAttribute("href", "/security");
    expect(footer.getByRole("link", { name: "Pricing" })).toHaveAttribute("href", "/pricing");
    expect(footer.getByRole("link", { name: "Changelog" })).toHaveAttribute("href", "/changelog");
    expect(footer.getByRole("link", { name: "Status" })).toHaveAttribute("href", "/status");
    expect(footer.getByRole("link", { name: "About" })).toHaveAttribute("href", "/about");
    expect(footer.getByRole("link", { name: "Privacy" })).toHaveAttribute("href", "/privacy");
    expect(footer.getByRole("link", { name: "Terms" })).toHaveAttribute("href", "/terms");
    const header = within(screen.getByRole("navigation", { name: "Landing page" }));
    expect(header.getByRole("link", { name: "Blog" })).toHaveAttribute("href", "/blogs");
    expect(header.getByRole("link", { name: "Docs" })).toHaveAttribute("href", "/doc");
    expect(header.getByRole("link", { name: "Pricing" })).toHaveAttribute("href", "/pricing");
    expect(header.getByRole("link", { name: "Security" })).toHaveAttribute("href", "/security");
    expect(footer.getByRole("link", { name: "contact@gitslice.io" })).toHaveAttribute(
      "href",
      "mailto:contact@gitslice.io"
    );
  });

  it("switches product interface preview tabs with keyboard and click", () => {
    render(<LandingPage />);
    const tablist = screen.getByRole("tablist", { name: "Product interface views" });
    const reviewTab = within(tablist).getByRole("tab", { name: "Changeset & Server Gates" });
    const autoTab = within(tablist).getByRole("tab", { name: "Folder Policy & Pipelines" });
    const mirrorTab = within(tablist).getByRole("tab", { name: "Zero-Lock-In Git Mirror" });

    expect(reviewTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Changeset & Server Gates" })).toBeVisible();

    fireEvent.keyDown(reviewTab, { key: "ArrowRight" });
    expect(autoTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Folder Policy & Pipelines" })).toBeVisible();

    fireEvent.click(mirrorTab);
    expect(mirrorTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Zero-Lock-In Git Mirror" })).toBeVisible();
  });

  it("leads with 100-agent workspaces, zero migration, and all four core pillars", () => {
    render(<LandingPage />);
    expect(
      screen.getByRole("heading", {
        level: 1,
        name: "Workspaces that scale to 100 agents. Zero migration."
      })
    ).toBeInTheDocument();
    const pillars = within(screen.getByRole("region", { name: /Built for how coding agents/ }));
    for (const title of [
      "100 workspaces on one laptop",
      "Sub-second cloud checkouts",
      "Adopt alongside GitHub today",
      "Hot-file safety & parallel landing"
    ]) {
      expect(pillars.getByRole("heading", { name: title })).toBeInTheDocument();
    }
    expect(screen.getByRole("heading", { name: "Slices" })).toBeInTheDocument();
    expect(
      screen.getByRole("heading", { name: "Hot-file merge rules & merge on submit" })
    ).toBeInTheDocument();
  });

  it("shows real-repo workspace benchmarks by default and switches to parallel landing benchmarks", () => {
    render(<LandingPage />);

    // Tab 1 (default): Real-repository workspace benchmarks (Linux kernel APFS/XFS CoW + 100 GiB lazy mount).
    const wsTable = within(
      screen.getByRole("table", { name: /Linux kernel CoW workspaces/ })
    );
    const apfsRow = within(wsTable.getByRole("row", { name: /APFS clonefile CoW/ }));
    expect(apfsRow.getByText("36.5 MiB")).toBeInTheDocument();
    expect(apfsRow.getByText("39.7 s")).toBeInTheDocument();
    const lazyRow = within(wsTable.getByRole("row", { name: /FUSE mount/ }));
    expect(lazyRow.getByText("~3 MiB")).toBeInTheDocument();
    expect(lazyRow.getByText("203 ms")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "CoW workspace benchmark" })).toHaveAttribute(
      "href",
      "/blogs/cow-shared-storage-workspaces"
    );
    expect(screen.getByRole("link", { name: "full benchmarks" })).toHaveAttribute(
      "href",
      "/slices/gitslice/gitslice"
    );

    // Tab 2: Parallel landing retries table (including honest disclosure where Git is faster).
    const benchTablist = screen.getByRole("tablist", { name: "Benchmark views" });
    const landingTab = within(benchTablist).getByRole("tab", {
      name: "Parallel Landing (Git vs Gitslice)"
    });
    fireEvent.click(landingTab);
    expect(landingTab).toHaveAttribute("aria-selected", "true");

    const table = within(screen.getByRole("table", { name: /retries/ }));
    const row16 = within(table.getByRole("row", { name: /own file 16/ }));
    expect(row16.getByText("120")).toBeInTheDocument();
    expect(row16.getByText("5.3 s")).toBeInTheDocument();
    expect(row16.getByText("2.4 s")).toBeInTheDocument();
    expect(row16.getByText("0")).toBeInTheDocument();
    const same8 = within(table.getByRole("row", { name: /One file.* 8 / }));
    expect(same8.getByText("1.4 s")).toBeInTheDocument();
    expect(same8.getByText("1.8 s")).toBeInTheDocument();
    expect(screen.getByText(/local directory/)).toBeInTheDocument();
  });

  it("does not promise a workspace in a second", () => {
    const { container } = render(<LandingPage />);
    expect(container.textContent).not.toMatch(/in (about )?a second/i);
  });

  it("switches hero workflow tabs with pointer and keyboard navigation", () => {
    render(<LandingPage />);
    const tablist = screen.getByRole("tablist", { name: "Gitslice workflow examples" });
    const ghTab = within(tablist).getByRole("tab", { name: "Alongside GitHub" });
    const lazyTab = within(tablist).getByRole("tab", { name: "Cloud & Lazy" });
    const mcpTab = within(tablist).getByRole("tab", { name: "Parallel & MCP" });

    expect(ghTab).toHaveAttribute("aria-selected", "true");
    expect(lazyTab).toHaveAttribute("aria-selected", "false");
    expect(screen.getByRole("tabpanel", { name: "Alongside GitHub" })).toBeVisible();

    fireEvent.keyDown(ghTab, { key: "ArrowRight" });
    expect(lazyTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Cloud & Lazy" })).toBeVisible();

    fireEvent.click(mcpTab);
    expect(mcpTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "Parallel & MCP" })).toBeVisible();
  });

  it("copies the install command and agent prompt via accessible copy buttons", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText }
    });

    render(<LandingPage />);
    const installBtn = screen.getByRole("button", { name: "Copy install command" });
    fireEvent.click(installBtn);

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith("curl -fsSL https://gitslice.io/install.sh | sh");
    });

    const promptBtn = screen.getByRole("button", { name: "Copy agent prompt" });
    fireEvent.click(promptBtn);

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith(
        "Read https://gitslice.io/llms.txt, install gs, and register yourself under my email."
      );
    });
  });

  it("bounds grid tracks and scrollable containers on narrow mobile viewports", () => {
    const { container } = render(<LandingPage />);
    const heroSection = container.querySelector("main > section");
    expect(heroSection).toHaveClass("grid-cols-1");
    expect(heroSection?.firstElementChild).toHaveClass("min-w-0");

    const wsBenchRegion = screen.getByRole("region", {
      name: "Real-repository workspace benchmark results"
    });
    expect(wsBenchRegion).toHaveClass("min-w-0", "overflow-x-auto");
    expect(wsBenchRegion.parentElement).toHaveClass("grid-cols-1");
  });
});
