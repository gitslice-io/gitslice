import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to }: { children: React.ReactNode; to: string }) => <a href={to}>{children}</a>
}));

const tryReloadMock = vi.fn(() => false);
vi.mock("../lib/chunkRecovery", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/chunkRecovery")>();
  return {
    ...actual,
    tryReloadStaleChunk: () => tryReloadMock()
  };
});

import { RouteErrorPage } from "./RouteErrorPage";

afterEach(() => {
  cleanup();
  tryReloadMock.mockReset();
});

describe("RouteErrorPage", () => {
  it("triggers stale-chunk reload and renders update guidance for dynamic import failures", () => {
    render(
      <RouteErrorPage
        error={new TypeError("Failed to fetch dynamically imported module: https://gitslice.io/assets/GitUsersDoc-old.js")}
        info={{ componentStack: "" }}
        reset={vi.fn()}
      />
    );

    expect(tryReloadMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText("A newer version of Gitslice is live")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Reload page" })).toBeInTheDocument();
  });

  it("renders a styled error view with retry button for non-chunk errors", () => {
    const reset = vi.fn();
    render(
      <RouteErrorPage
        error={new Error("Unexpected render failure")}
        info={{ componentStack: "" }}
        reset={reset}
      />
    );

    expect(tryReloadMock).not.toHaveBeenCalled();
    expect(screen.getByText("Something went wrong")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(reset).toHaveBeenCalledTimes(1);
  });
});
