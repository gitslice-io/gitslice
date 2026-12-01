import "@testing-library/jest-dom/vitest";

import { fireEvent, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../api/rpcError";
import {
  apiMock,
  authMock,
  cleanupSlicePagesHooks,
  expectHealthy,
  flushAsync,
  renderSliceRoute,
  resetSlicePagesHooks,
  routerMock
} from "./slicePagesTestHelpers";

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    params,
    search,
    to,
    ...rest
  }: {
    children: ReactNode;
    params?: Record<string, string>;
    search?: Record<string, string>;
    to?: string;
  }) => {
    let href = to ?? "#";
    if (params) {
      for (const [k, v] of Object.entries(params)) {
        href = href.replace(`$${k}`, v);
      }
      if (params._splat) {
        href = href.replace("/$", `/${params._splat}`);
      }
    }
    if (search && Object.keys(search).length > 0) {
      href += `?${new URLSearchParams(search).toString()}`;
    }
    return (
      <a href={href} {...rest}>
        {children}
      </a>
    );
  },
  useNavigate: () => routerMock.navigate,
  useParams: () => routerMock.params,
  useSearch: () => routerMock.search
}));

vi.mock("../api/useApi", () => ({
  useApi: () => apiMock.current
}));

vi.mock("../auth/AppAuthProvider", () => ({
  useAppAuth: () => authMock.current
}));

import { ReaderPage } from "./ReaderPage";

let consoleError: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: false,
    media: query,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn()
  }));
  consoleError = resetSlicePagesHooks();
});

afterEach(() => {
  vi.unstubAllGlobals();
  cleanupSlicePagesHooks(consoleError);
});

describe("ReaderPage", () => {
  it("renders a Markdown file with a minimal header linking back to Gitslice and keeps relative links in reader mode", async () => {
    routerMock.params = {
      account: "nic",
      slice: "home",
      _splat: "nic/PRIVACY.md"
    };
    apiMock.current.resolvePath = vi.fn().mockResolvedValue({
      entry: {
        kind: "ENTRY_KIND_FILE",
        name: "PRIVACY.md",
        path: "/nic/PRIVACY.md",
        size: "128"
      }
    });
    apiMock.current.readFile = vi.fn().mockResolvedValue({
      data: btoa("# Privacy Policy\n\nSee [Terms](./TERMS.md) for details.\n")
    });

    renderSliceRoute(<ReaderPage />);

    expect(
      await screen.findByRole("heading", { level: 1, name: "Privacy Policy" })
    ).toBeInTheDocument();

    // Header links back to the full slice view for this file.
    const openLink = screen.getByRole("link", { name: /Open in Gitslice/i });
    expect(openLink).toHaveAttribute(
      "href",
      "/slices/nic/home?path=%2Fnic%2FPRIVACY.md"
    );

    // Clicking a relative Markdown link navigates within /read/...
    fireEvent.click(screen.getByRole("link", { name: "Terms" }));
    expect(routerMock.navigate).toHaveBeenCalledWith({
      params: { account: "nic", slice: "home", _splat: "nic/TERMS.md" },
      search: {},
      to: "/read/$account/$slice/$"
    });

    await flushAsync();
    expectHealthy(consoleError);
  });

  it("renders the nested README at the slice root", async () => {
    routerMock.params = { account: "nic", slice: "home" };
    apiMock.current.listDirectory = vi.fn().mockImplementation(async ({ path }: { path: string }) => {
      if (!path || path === "/") {
        return {
          entries: [{ kind: "ENTRY_KIND_DIRECTORY", name: "nic", path: "/nic" }]
        };
      }
      return {
        entries: [
          {
            kind: "ENTRY_KIND_FILE",
            name: "README.md",
            path: "/nic/README.md",
            size: "64"
          }
        ]
      };
    });
    apiMock.current.readFile = vi.fn().mockResolvedValue({
      data: btoa("# Welcome\n\nRoot folder documentation.\n")
    });

    renderSliceRoute(<ReaderPage />);

    expect(
      await screen.findByRole("heading", { level: 1, name: "Welcome" })
    ).toBeInTheDocument();
    expect(screen.getByText("Root folder documentation.")).toBeInTheDocument();

    await flushAsync();
    expectHealthy(consoleError);
  });

  it("renders a clean directory index when a folder has no README and navigates within /read/", async () => {
    routerMock.params = { account: "nic", slice: "home", _splat: "nic/docs" };
    apiMock.current.resolvePath = vi.fn().mockResolvedValue({
      entry: { kind: "ENTRY_KIND_DIRECTORY", name: "docs", path: "/nic/docs" }
    });
    apiMock.current.listDirectory = vi.fn().mockResolvedValue({
      entries: [
        { kind: "ENTRY_KIND_FILE", name: "guide.md", path: "/nic/docs/guide.md", size: "512" },
        { kind: "ENTRY_KIND_DIRECTORY", name: "api", path: "/nic/docs/api" }
      ]
    });

    renderSliceRoute(<ReaderPage />);

    expect(
      await screen.findByRole("heading", { level: 1, name: "docs" })
    ).toBeInTheDocument();

    const guideLink = screen.getByRole("link", { name: /guide\.md/ });
    expect(guideLink).toHaveAttribute("href", "/read/nic/home/nic/docs/guide.md");
    fireEvent.click(guideLink);
    expect(routerMock.navigate).toHaveBeenCalledWith({
      params: { account: "nic", slice: "home", _splat: "nic/docs/guide.md" },
      search: {},
      to: "/read/$account/$slice/$"
    });

    await flushAsync();
    expectHealthy(consoleError);
  });

  it("falls back to client-side Markdown rendering when RenderFile fails", async () => {
    routerMock.params = { account: "nic", slice: "home", _splat: "nic/LARGE.md" };
    apiMock.current.resolvePath = vi.fn().mockResolvedValue({
      entry: {
        kind: "ENTRY_KIND_FILE",
        name: "LARGE.md",
        path: "/nic/LARGE.md",
        size: "128"
      }
    });
    apiMock.current.renderFile = vi
      .fn()
      .mockRejectedValue(new RpcError(412, { code: "failed_precondition" }));
    apiMock.current.readFile = vi.fn().mockResolvedValue({
      data: btoa("# Client Fallback\n\nLoaded via readFile.\n")
    });

    renderSliceRoute(<ReaderPage />);

    await waitFor(() => {
      expect(screen.getByText("Loaded via readFile.")).toBeInTheDocument();
    });
    expectHealthy(consoleError);
  });

  it("preserves pinned commit (?at=) in header links and shows a Latest link", async () => {
    routerMock.params = { account: "nic", slice: "home", _splat: "nic/PRIVACY.md" };
    routerMock.search = { at: "sha256:abcdef1234567890" };
    apiMock.current.resolvePath = vi.fn().mockResolvedValue({
      entry: {
        kind: "ENTRY_KIND_FILE",
        name: "PRIVACY.md",
        path: "/nic/PRIVACY.md",
        size: "32"
      }
    });
    apiMock.current.readFile = vi.fn().mockResolvedValue({
      data: btoa("# Pinned Policy\n")
    });

    renderSliceRoute(<ReaderPage />);

    expect(
      await screen.findByRole("heading", { level: 1, name: "Pinned Policy" })
    ).toBeInTheDocument();
    expect(apiMock.current.getRef).not.toHaveBeenCalled();
    expect(screen.getByRole("link", { name: "Latest" })).toHaveAttribute(
      "href",
      "/read/nic/home/nic/PRIVACY.md"
    );
    expect(screen.getByRole("link", { name: /Open in Gitslice/i })).toHaveAttribute(
      "href",
      "/slices/nic/home?path=%2Fnic%2FPRIVACY.md&at=sha256%3Aabcdef1234567890"
    );
  });

  it("shows a clear sign-in notice for a private slice", async () => {
    routerMock.params = { account: "nic", slice: "secret", _splat: "nic/PRIVACY.md" };
    apiMock.current.resolveSlice = vi
      .fn()
      .mockRejectedValue(new RpcError(401, { code: "unauthenticated" }));

    renderSliceRoute(<ReaderPage />);

    expect(await screen.findByText("This slice is private")).toBeInTheDocument();
    expectHealthy(consoleError);
  });
});
