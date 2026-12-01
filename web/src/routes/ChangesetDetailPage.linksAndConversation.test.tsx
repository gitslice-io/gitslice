import "@testing-library/jest-dom/vitest";

import { cleanup, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../api/rpcError";
import { ChangesetDetailPage } from "./ChangesetDetailPage";
import {
  apiMock,
  changeset,
  cleanupChangesetTestHooks,
  makeChangesetApi,
  renderChangesetRoute,
  resetChangesetTestHooks,
  routerMock
} from "./changesetDetailTestHelpers";

vi.mock("../api/useApi", async () => {
  const { apiMock } = await import("./changesetDetailTestHelpers");
  return {
    useApi: () => apiMock.current
  };
});

vi.mock("@clerk/tanstack-react-start", () => ({
  useAuth: () => ({
    isLoaded: true,
    isSignedIn: true
  })
}));

vi.mock("@tanstack/react-router", async () => {
  const [React, { makeRouterLink, routerMock }] = await Promise.all([
    import("react"),
    import("./changesetDetailTestHelpers")
  ]);
  return {
    Link: makeRouterLink,
    useNavigate: () => routerMock.navigate,
    useParams: () => routerMock.params,
    useRouter: () => ({ history: { back: routerMock.back, push: vi.fn() } }),
    useSearch: () =>
      React.useSyncExternalStore(
        routerMock.subscribe,
        () => routerMock.search,
        () => routerMock.search
      )
  };
});

vi.mock("../state/selection", async () => {
  const { selectionMock } = await import("./changesetDetailTestHelpers");
  return {
    useSelection: () => selectionMock.current
  };
});

vi.mock("../components/diff/DiffViewer", async () => {
  const { MockDiffViewer } = await import("./changesetDetailTestHelpers");
  return {
    DiffViewer: MockDiffViewer
  };
});

describe("changeset detail links and errors", () => {
  beforeEach(() => resetChangesetTestHooks());
  afterEach(() => cleanupChangesetTestHooks());

  it("moves a link made from a landed commit's id to the changeset's own link", async () => {
    routerMock.params = { id: "2d15cca3e1b1" };
    const api = makeChangesetApi();
    api.diffChangeset = vi.fn().mockResolvedValue({ changedPaths: [], diff: "" });
    api.getChangeset = vi
      .fn()
      .mockResolvedValue(changeset("cs_cf52df6ccbcb849a1b29b76c6b98335f", "add expenses"));
    apiMock.current = api;

    renderChangesetRoute(<ChangesetDetailPage />);

    expect(await screen.findByText("add expenses")).toBeInTheDocument();
    expect(api.getChangeset).toHaveBeenCalledWith({ changesetId: "2d15cca3e1b1" });
    await waitFor(() =>
      expect(routerMock.navigate).toHaveBeenCalledWith(
        expect.objectContaining({ params: { id: "cf52df6ccb" }, replace: true, to: "/cs/$id" })
      )
    );
  });

  it("says why a changeset did not load", async () => {
    for (const [status, title, action] of [
      [404, "No changeset 2d15cca3e1b1", null],
      [403, "You can't see this changeset", "Claim agents"],
      [401, "Sign in to see this changeset", "Sign in"],
      [500, "Unable to load changeset", null]
    ] as const) {
      routerMock.params = { id: "2d15cca3e1b1" };
      const api = makeChangesetApi();
      api.getChangeset = vi.fn().mockRejectedValue(new RpcError(status, { message: "nope" }));
      apiMock.current = api;
      renderChangesetRoute(<ChangesetDetailPage />);
      expect(await screen.findByRole("heading", { name: title })).toBeInTheDocument();
      if (action) {
        expect(screen.getByRole("link", { name: action })).toBeInTheDocument();
      }
      cleanup();
    }
  });

  it("keeps a changeset's own link", async () => {
    routerMock.params = { id: "cf52df6ccb" };
    const api = makeChangesetApi();
    api.diffChangeset = vi.fn().mockResolvedValue({ changedPaths: [], diff: "" });
    api.getChangeset = vi
      .fn()
      .mockResolvedValue(changeset("cs_cf52df6ccbcb849a1b29b76c6b98335f", "add expenses"));
    apiMock.current = api;

    renderChangesetRoute(<ChangesetDetailPage />);

    expect(await screen.findByText("add expenses")).toBeInTheDocument();
    expect(routerMock.navigate).not.toHaveBeenCalledWith(expect.objectContaining({ to: "/cs/$id" }));
  });

  it("names the browser tab after the changeset once it has loaded", async () => {
    routerMock.params = { id: "cf52df6ccb" };
    const api = makeChangesetApi();
    api.diffChangeset = vi.fn().mockResolvedValue({ changedPaths: [], diff: "" });
    api.getChangeset = vi
      .fn()
      .mockResolvedValue(changeset("cs_cf52df6ccbcb849a1b29b76c6b98335f", "add expenses"));
    apiMock.current = api;
    document.title = "Gitslice";

    renderChangesetRoute(<ChangesetDetailPage />);

    expect(await screen.findByText("add expenses")).toBeInTheDocument();
    await waitFor(() => expect(document.title).toBe("add expenses · acme/payment · Gitslice"));
  });
});
