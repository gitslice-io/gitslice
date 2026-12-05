import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

const auth = vi.hoisted(() => ({ current: { isLoaded: true, isSignedIn: false } }));
const routerLocation = vi.hoisted(() => ({ pathname: "/", search: {} as Record<string, unknown> }));
const navigateMock = vi.hoisted(() => vi.fn());

vi.mock("@clerk/tanstack-react-start", () => ({
  useAuth: () => auth.current,
  UserButton: () => <span>user</span>
}));

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, "aria-label": ariaLabel }: { children: ReactNode; "aria-label"?: string }) => (
    <a aria-label={ariaLabel} href="#">
      {children}
    </a>
  ),
  useNavigate: () => navigateMock,
  useRouterState: ({ select }: { select?: (state: { location: typeof routerLocation }) => unknown } = {}) =>
    select ? select({ location: routerLocation }) : routerLocation.pathname
}));

vi.mock("../state/selection", () => ({ useSelection: () => ({ account: "" }) }));

// The theme toggle and claims notice are not under test here.
vi.mock("./ThemeToggle", () => ({ ThemeToggle: () => null }));
vi.mock("./ClaimsNotice", () => ({ ClaimsNotice: () => null }));
vi.mock("./InvitationsNotice", () => ({ InvitationsNotice: () => null }));

import { TopBar } from "./TopBar";

afterEach(() => {
  cleanup();
  routerLocation.pathname = "/";
  routerLocation.search = {};
  navigateMock.mockReset();
});

describe("TopBar", () => {
  it("links the blog for visitors", () => {
    auth.current = { isLoaded: true, isSignedIn: false };
    render(<TopBar />);
    expect(screen.getByRole("link", { name: "Blog" })).toBeInTheDocument();
  });

  it("drops the blog once signed in", () => {
    auth.current = { isLoaded: true, isSignedIn: true };
    render(<TopBar />);
    expect(screen.queryByRole("link", { name: "Blog" })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Docs" })).toBeInTheDocument();
  });

  it("has no Conversations entry while conversations are not offered", () => {
    for (const signedIn of [false, true]) {
      auth.current = { isLoaded: true, isSignedIn: signedIn };
      render(<TopBar />);
      expect(screen.queryByRole("link", { name: /Conversations/ })).not.toBeInTheDocument();
      expect(screen.getByRole("link", { name: /Home/ })).toBeInTheDocument();
      cleanup();
    }
  });

  it("shows the name of the page you are on beside its icon, and leaves the others to screen readers on a phone", () => {
    auth.current = { isLoaded: true, isSignedIn: false };
    render(<TopBar />);
    // On "/", Home is the current page: its label is visible at every width.
    expect(screen.getByText("Home")).not.toHaveClass("sr-only");
    // The others show only their icon below sm, but are still named.
    expect(screen.getByText("Docs")).toHaveClass("sr-only", "sm:not-sr-only");
    expect(screen.getByText("Blog")).toHaveClass("sr-only", "sm:not-sr-only");
  });

  it("layers above sticky page headers (z-30) and below drawer backdrops (z-40)", () => {
    auth.current = { isLoaded: true, isSignedIn: true };
    render(<TopBar />);
    expect(screen.getByRole("banner")).toHaveClass("relative", "z-[35]");
  });

  it("scopes the top-bar code search to the active slice and navigates on submit", () => {
    auth.current = { isLoaded: true, isSignedIn: true };
    routerLocation.pathname = "/slices/gitslice/gitslice";
    render(<TopBar />);
    const input = screen.getByRole("searchbox", { name: "Search code" });
    expect(input).toHaveAttribute("placeholder", "Search gitslice:gitslice…");
    fireEvent.change(input, { target: { value: "SearchCode" } });
    fireEvent.submit(input.closest("form")!);
    expect(navigateMock).toHaveBeenCalledWith({
      to: "/search",
      search: { q: "SearchCode", slice: "gitslice:gitslice" }
    });
  });
});
