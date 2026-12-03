import "@testing-library/jest-dom/vitest";

import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { hydrateRoot } from "react-dom/client";
import { renderToString } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";

import { DiffViewer, type DiffViewerFileState } from "./DiffViewer";
import { diffFileId, parseDiff } from "./parseDiff";

describe("DiffViewer", () => {
  afterEach(() => {
    cleanup();
  });

  it("renders binary and too-large server stubs as meta rows in both views", () => {
    const diff = [
      "diff --git a/image.png b/image.png",
      "Binary files a/image.png and b/image.png differ",
      "diff --git a/big-output.txt b/big-output.txt",
      "Diff too large to render: big-output.txt (8.4 MB)",
      ""
    ].join("\n");

    render(
      <DiffViewer
        diffResponse={{
          changedPaths: ["big-output.txt", "image.png"],
          diff
        }}
        error={null}
        isError={false}
        isLoading={false}
      />
    );

    expect(
      screen.getByText("Binary files a/image.png and b/image.png differ")
    ).toBeInTheDocument();
    expect(
      screen.getByText("Diff too large to render: big-output.txt (8.4 MB)")
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "split" }));

    expect(
      screen.getByText("Binary files a/image.png and b/image.png differ")
    ).toBeInTheDocument();
    expect(
      screen.getByText("Diff too large to render: big-output.txt (8.4 MB)")
    ).toBeInTheDocument();
  });

  it("wraps long lines to the panel width instead of scrolling sideways", () => {
    const long = `const x = "${"a".repeat(400)}";`;
    const diff = [
      "diff --git a/long.ts b/long.ts",
      "--- a/long.ts",
      "+++ b/long.ts",
      "@@ -1 +1 @@",
      "-const x = 1;",
      `+${long}`,
      ""
    ].join("\n");

    const { container } = render(
      <DiffViewer
        diffResponse={{ changedPaths: ["long.ts"], diff }}
        error={null}
        isError={false}
        isLoading={false}
      />
    );

    const expectWrapped = (text: string) => {
      expect(container.querySelector(".overflow-x-auto")).toBeNull();
      expect(container.querySelector(".min-w-max, .w-max")).toBeNull();
      expect(screen.getByText(text)).toHaveClass(
        "whitespace-pre-wrap",
        "[overflow-wrap:anywhere]"
      );
    };

    expectWrapped(`+${long}`);
    fireEvent.click(screen.getByRole("button", { name: "split" }));
    expectWrapped(long);
  });

  it("renders the view mode it is given, from the server render on, and reports toggles", async () => {
    const diff = [
      "diff --git a/a.ts b/a.ts",
      "--- a/a.ts",
      "+++ b/a.ts",
      "@@ -1 +1 @@",
      "-const a = 1;",
      "+const a = 2;",
      ""
    ].join("\n");
    const onViewModeChange = vi.fn();
    const viewer = (
      <DiffViewer
        diffResponse={{ changedPaths: ["a.ts"], diff }}
        error={null}
        isError={false}
        isLoading={false}
        onViewModeChange={onViewModeChange}
        viewMode="split"
      />
    );
    const container = document.createElement("div");
    container.innerHTML = renderToString(viewer);
    document.body.appendChild(container);
    expect(within(container).getByRole("button", { name: "split" })).toHaveAttribute("aria-pressed", "true");

    const onRecoverableError = vi.fn();
    const root = await act(async () => hydrateRoot(container, viewer, { onRecoverableError }));

    expect(onRecoverableError).not.toHaveBeenCalled();
    expect(within(container).getByRole("button", { name: "split" })).toHaveAttribute("aria-pressed", "true");
    // Split rows show the line without its +/- marker.
    expect(within(container).getByText("const a = 2;")).toBeInTheDocument();
    expect(within(container).queryByText("+const a = 2;")).toBeNull();

    // The owner of the mode decides; the viewer only reports the choice.
    fireEvent.click(within(container).getByRole("button", { name: "unified" }));
    expect(onViewModeChange).toHaveBeenCalledWith("unified");
    expect(within(container).getByRole("button", { name: "split" })).toHaveAttribute("aria-pressed", "true");

    act(() => root.unmount());
    container.remove();
  });

  it("offers each file in full, with its change kind and old path", () => {
    const diff = [
      "diff --git a/old.go b/new.go",
      "similarity index 90%",
      "rename from old.go",
      "rename to new.go",
      "--- a/old.go",
      "+++ b/new.go",
      "@@ -1 +1 @@",
      "-package old",
      "+package new",
      ""
    ].join("\n");
    const onViewFile = vi.fn();

    render(
      <DiffViewer
        diffResponse={{ changedPaths: ["new.go"], diff }}
        error={null}
        isError={false}
        isLoading={false}
        onViewFile={onViewFile}
      />
    );

    fireEvent.click(screen.getByRole("button", { name: "View file" }));
    expect(onViewFile).toHaveBeenCalledWith(
      expect.objectContaining({ changeKind: "renamed", oldPath: "old.go", path: "new.go" })
    );
  });

  it("guards diffs with over 5,000 changed lines until Show diff is clicked", () => {
    const addedLines = Array.from(
      { length: 5001 },
      (_, index) => `+added ${index + 1}`
    );
    const diff = [
      "diff --git a/large.txt b/large.txt",
      "--- a/large.txt",
      "+++ b/large.txt",
      "@@ -0,0 +1,5001 @@",
      ...addedLines,
      ""
    ].join("\n");

    render(
      <DiffViewer
        diffResponse={{ changedPaths: ["large.txt"], diff }}
        error={null}
        isError={false}
        isLoading={false}
      />
    );

    expect(screen.getByText("Large diff (5001 changed lines)")).toBeInTheDocument();
    expect(screen.queryByText("+added 1")).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Show diff" }));

    expect(screen.getByText("+added 1")).toBeInTheDocument();
  });

  it("renders a small edit inside a 5,000+ line file without Large diff guard", () => {
    const contextLines = Array.from(
      { length: 5001 },
      (_, index) => ` context ${index + 1}`
    );
    const diff = [
      "diff --git a/log.md b/log.md",
      "--- a/log.md",
      "+++ b/log.md",
      "@@ -1,5001 +1,5002 @@",
      ...contextLines,
      "+tail-marker",
      ""
    ].join("\n");

    render(
      <DiffViewer
        diffResponse={{ changedPaths: ["log.md"], diff }}
        error={null}
        isError={false}
        isLoading={false}
      />
    );

    expect(screen.queryByText(/Large diff/)).not.toBeInTheDocument();
    expect(screen.getByText("+tail-marker")).toBeInTheDocument();
  });

  it("keeps a path-backed panel id stable while its lazy diff loads", () => {
    const path = "src/parser.ts";
    const pending: DiffViewerFileState[] = [
      { changeKind: "modified", path, status: "pending" }
    ];
    const { rerender } = render(
      <DiffViewer
        error={null}
        fileStates={pending}
        isError={false}
        isLoading={false}
      />
    );
    const panel = screen.getByRole("article");

    expect(panel).toHaveAttribute("id", diffFileId(path));
    expect(
      screen.getByText("Diff loads as this file nears the viewport.")
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Diff not loaded yet")).toBeInTheDocument();

    const file = parseDiff(
      [
        "diff --git a/src/parser.ts b/src/parser.ts",
        "--- a/src/parser.ts",
        "+++ b/src/parser.ts",
        "@@ -1 +1 @@",
        "-old",
        "+new",
        ""
      ].join("\n"),
      [path]
    )[0];
    rerender(
      <DiffViewer
        error={null}
        fileStates={[{ file, path, status: "loaded" }]}
        isError={false}
        isLoading={false}
      />
    );

    expect(screen.getByRole("article")).toHaveAttribute("id", diffFileId(path));
    expect(screen.getByText("+new")).toBeInTheDocument();
  });

  it("retries a failed per-file diff from its inline error body", () => {
    const onFileRetry = vi.fn();
    const path = "src/broken.ts";

    render(
      <DiffViewer
        error={null}
        fileStates={[
          {
            error: new Error("Unable to load this file."),
            path,
            status: "error"
          }
        ]}
        isError={false}
        isLoading={false}
        onFileRetry={onFileRetry}
      />
    );

    expect(screen.getByText("Unable to load this file.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(onFileRetry).toHaveBeenCalledWith(path);
  });

  it("shows ellipsis instead of +0 -0 in the mobile file picker for pending files without stats", () => {
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: vi.fn().mockReturnValue({
        addEventListener: vi.fn(),
        matches: false,
        removeEventListener: vi.fn()
      }),
      writable: true
    });
    const loadedFile = parseDiff(
      [
        "diff --git a/src/a.ts b/src/a.ts",
        "--- a/src/a.ts",
        "+++ b/src/a.ts",
        "@@ -1 +1,2 @@",
        "-old",
        "+new 1",
        "+new 2",
        ""
      ].join("\n"),
      ["src/a.ts"]
    )[0];

    render(
      <DiffViewer
        error={null}
        fileStates={[
          { file: loadedFile, path: "src/a.ts", status: "loaded" },
          { path: "src/b.ts", status: "pending" }
        ]}
        isError={false}
        isLoading={false}
      />
    );

    fireEvent.click(screen.getByRole("button", { name: /Open file picker/ }));
    const dialog = screen.getByRole("dialog", { name: "Files changed" });
    expect(within(dialog).getByText("(1/2 loaded)")).toBeInTheDocument();
    expect(within(dialog).getByLabelText("Diff not loaded yet")).toBeInTheDocument();
    expect(within(dialog).queryByText("+0")).not.toBeInTheDocument();
  });

  it("displays server-provided line stats and full totals for pending files in desktop and mobile views", () => {
    Object.defineProperty(window, "matchMedia", {
      configurable: true,
      value: vi.fn().mockReturnValue({
        addEventListener: vi.fn(),
        matches: false,
        removeEventListener: vi.fn()
      }),
      writable: true
    });
    const loadedFile = parseDiff(
      [
        "diff --git a/src/a.ts b/src/a.ts",
        "--- a/src/a.ts",
        "+++ b/src/a.ts",
        "@@ -1 +1,2 @@",
        "-old",
        "+new 1",
        "+new 2",
        ""
      ].join("\n"),
      ["src/a.ts"]
    )[0];

    render(
      <DiffViewer
        error={null}
        fileStates={[
          { file: loadedFile, path: "src/a.ts", status: "loaded" },
          {
            changeKind: "added",
            path: "src/b.ts",
            stats: { additions: 42, deletions: 0 },
            status: "pending"
          }
        ]}
        isError={false}
        isLoading={false}
      />
    );

    // Total reflects both the loaded file (+2 -1) and the pending file with stats (+42 -0).
    expect(screen.getByText("+44")).toBeInTheDocument();
    expect(screen.queryByText(/loaded\)/)).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Diff not loaded yet")).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /Open file picker/ }));
    const dialog = screen.getByRole("dialog", { name: "Files changed" });
    expect(within(dialog).getByText("+44")).toBeInTheDocument();
    expect(within(dialog).getByText("+42")).toBeInTheDocument();
    expect(within(dialog).queryByText(/loaded\)/)).not.toBeInTheDocument();
  });
});
