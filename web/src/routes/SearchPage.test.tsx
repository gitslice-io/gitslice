import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { SearchPageSearch } from "./searchSchemas";

const authState = vi.hoisted(() => ({ current: { isLoaded: true, isSignedIn: true } }));
const selectionState = vi.hoisted(() => ({ accounts: ["gitslice", "acme"] }));
const routeSearch = vi.hoisted(() => ({ current: {} as SearchPageSearch }));
const navigateMock = vi.hoisted(() => vi.fn());
const searchCodeMock = vi.hoisted(() => vi.fn());

vi.mock("../auth/AppAuthProvider", () => ({
  useAppAuth: () => authState.current
}));

vi.mock("../state/selection", () => ({
  useSelection: () => selectionState
}));

vi.mock("../api/useApi", () => ({
  useApi: () => ({ searchCode: searchCodeMock })
}));

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    params,
    search,
    hash,
    to
  }: {
    children: ReactNode;
    params?: Record<string, string>;
    search?: Record<string, unknown>;
    hash?: string;
    to?: string;
  }) => {
    let href = to ?? "#";
    if (params) {
      for (const [k, v] of Object.entries(params)) {
        href = href.replace(`$${k}`, v);
      }
    }
    if (search && typeof search.path === "string") {
      href += `?path=${encodeURIComponent(search.path)}`;
    }
    if (hash) {
      href += `#${hash}`;
    }
    return <a href={href}>{children}</a>;
  },
  useNavigate: () => navigateMock,
  useSearch: () => routeSearch.current
}));

import { SearchPage } from "./SearchPage";

function renderPage() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } }
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <SearchPage />
    </QueryClientProvider>
  );
}

afterEach(() => {
  cleanup();
  authState.current = { isLoaded: true, isSignedIn: true };
  selectionState.accounts = ["gitslice", "acme"];
  routeSearch.current = {};
  navigateMock.mockReset();
  searchCodeMock.mockReset();
});

describe("SearchPage", () => {
  it("renders grouped search results with highlighted snippets and line deep links", async () => {
    routeSearch.current = { q: "BuildShardedIndex", slice: "gitslice:gitslice" };
    searchCodeMock.mockResolvedValue({
      commitId: "sha256:238cd4bbf9160000",
      indexSource: "searchshard",
      shardsTotal: 3,
      shardsRouted: 1,
      truncated: false,
      matches: [
        {
          path: "/gitslice/internal/searchshard/builder.go",
          line: 42,
          column: 6,
          text: "func BuildShardedIndex(ctx context.Context) error {",
          slice: { account: "gitslice", slice: "gitslice" }
        },
        {
          path: "/gitslice/internal/searchshard/builder.go",
          line: 88,
          column: 12,
          text: "\treturn BuildShardedIndex(ctx)",
          slice: { account: "gitslice", slice: "gitslice" }
        }
      ]
    });

    renderPage();

    await waitFor(() => {
      expect(screen.getByRole("status")).toHaveTextContent("2 matches in 1 file");
    });
    expect(searchCodeMock).toHaveBeenCalledWith({
      query: "BuildShardedIndex",
      slice: { account: "gitslice", slice: "gitslice" },
      regex: false,
      caseSensitive: false,
      includeIgnored: false,
      maxResults: 100
    });

    const lineLink = screen.getByRole("link", { name: /42/ });
    expect(lineLink).toHaveAttribute(
      "href",
      "/slices/gitslice/gitslice?path=%2Fgitslice%2Finternal%2Fsearchshard%2Fbuilder.go#L42"
    );
    expect(document.querySelectorAll("mark").length).toBe(2);
  });

  it("prompts anonymous visitors to choose an account or sign in when no scope is set", () => {
    authState.current = { isLoaded: true, isSignedIn: false };
    selectionState.accounts = [];
    routeSearch.current = { q: "SearchCode" };

    renderPage();

    expect(searchCodeMock).not.toHaveBeenCalled();
    expect(screen.getByRole("status")).toHaveTextContent(/Choose a public account or slice/i);
  });

  it("displays an alert when the search RPC returns an error", async () => {
    routeSearch.current = { q: "[broken", regex: true, account: "gitslice" };
    searchCodeMock.mockRejectedValue(new Error("invalid regular expression"));

    renderPage();

    await waitFor(() => {
      expect(screen.getByRole("alert")).toHaveTextContent("invalid regular expression");
    });
  });

  it("submits updated query and filters via router navigation", () => {
    renderPage();
    fireEvent.change(screen.getByLabelText("Search query"), { target: { value: "SearchCode" } });
    fireEvent.change(screen.getByLabelText("Path prefix"), { target: { value: "service" } });
    fireEvent.change(screen.getByLabelText("File glob"), { target: { value: "*.go" } });
    fireEvent.click(screen.getByLabelText("Match case"));
    fireEvent.click(screen.getByRole("button", { name: "Search" }));

    expect(navigateMock).toHaveBeenCalledWith({
      to: "/search",
      search: {
        q: "SearchCode",
        path: "service",
        glob: "*.go",
        case: true
      }
    });
  });
});
