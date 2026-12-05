import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement, ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { OwnedAgents } from "./OwnedAgents";
import { SlicesList } from "./SlicesList";

const apiMock = vi.hoisted(() => ({
  current: {} as Record<string, unknown>
}));

const authMock = vi.hoisted(() => ({
  current: { isLoaded: true, isSignedIn: true }
}));

vi.mock("../../api/useApi", () => ({
  useApi: () => apiMock.current
}));

vi.mock("@clerk/tanstack-react-start", () => ({
  useAuth: () => authMock.current
}));

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children }: { children: ReactNode }) => <a href="#">{children}</a>,
  useSearch: () => ({})
}));

vi.mock("../../state/selection", () => ({
  useSelection: () => ({
    account: "nic",
    accounts: ["nic", "heibot"],
    activeAccount: "nic",
    activeMembership: { account: "nic", kind: "personal", role: "owner" },
    memberships: [
      { account: "nic", kind: "personal", role: "owner" },
      { account: "heibot", kind: "agent", role: "owner" }
    ],
    setActiveAccount: () => undefined,
    error: null,
    isLoading: false,
    needsUsername: false,
    subjectId: "user_1"
  })
}));

function renderWithQuery(element: ReactElement) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } }
  });
  return render(
    <QueryClientProvider client={queryClient}>{element}</QueryClientProvider>
  );
}

const heibot = {
  agentSubjectId: "agent_1",
  agentDisplayName: "hei",
  account: "heibot",
  registeredAt: "2026-09-30T01:53:48Z",
  claimedAt: "2026-09-30T02:01:48Z",
  lastActiveAt: ""
};

describe("OwnedAgents", () => {
  afterEach(() => {
    cleanup();
    authMock.current = { isLoaded: true, isSignedIn: true };
  });

  it("lists owned agents and collapses the connect-agent panel until toggled", async () => {
    apiMock.current = {
      listAgentInvites: vi.fn().mockResolvedValue({ invites: [] }),
      listOwnedAgents: vi.fn().mockResolvedValue({ agents: [heibot] })
    };
    renderWithQuery(<OwnedAgents />);
    expect(await screen.findByText("hei")).toBeInTheDocument();
    expect(screen.getByText("heibot/home")).toBeInTheDocument();
    expect(screen.getByText(/never active/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Generate join token" })).not.toBeInTheDocument();

    const toggle = screen.getByRole("button", { name: "Connect agent" });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(toggle);
    expect(screen.getByRole("button", { name: "Hide join token" })).toHaveAttribute("aria-expanded", "true");
    expect(await screen.findByRole("button", { name: "Generate join token" })).toBeInTheDocument();
  });

  it("shows how to get an agent when there are none", async () => {
    apiMock.current = {
      listOwnedAgents: vi.fn().mockResolvedValue({ agents: [] })
    };
    renderWithQuery(<OwnedAgents />);
    expect(await screen.findByText(/No agents yet/)).toBeInTheDocument();
  });

  it("renders nothing when the lookup fails", async () => {
    const listOwnedAgents = vi.fn().mockRejectedValue(new Error("unavailable"));
    apiMock.current = { listOwnedAgents };
    const { container } = renderWithQuery(<OwnedAgents />);
    await waitFor(() => expect(listOwnedAgents).toHaveBeenCalled());
    await waitFor(() => expect(container).toBeEmptyDOMElement());
  });

  it("renders nothing when signed out", () => {
    authMock.current = { isLoaded: true, isSignedIn: false };
    const listOwnedAgents = vi.fn();
    apiMock.current = { listOwnedAgents };
    const { container } = renderWithQuery(<OwnedAgents />);
    expect(container).toBeEmptyDOMElement();
    expect(listOwnedAgents).not.toHaveBeenCalled();
  });
});

describe("SlicesList on Home", () => {
  afterEach(() => cleanup());

  it("lists only the active account's slices, not your agents'", async () => {
    const listSlices = vi.fn(({ account }: { account: string }) =>
      Promise.resolve({
        slices: [
          {
            id: `slice_${account}_home`,
            ref: { account, slice: "home" },
            definition: { includedPaths: [`/${account}`], visibility: "private" }
          }
        ]
      })
    );
    const listOwnedAgents = vi.fn().mockResolvedValue({ agents: [heibot] });
    apiMock.current = { listOwnedAgents, listSlices };
    renderWithQuery(<SlicesList />);
    expect(await screen.findByRole("heading", { name: "Slices" })).toBeInTheDocument();
    await waitFor(() => expect(listSlices).toHaveBeenCalledTimes(1));
    expect(listSlices).toHaveBeenCalledWith(expect.objectContaining({ account: "nic" }));
    expect(listOwnedAgents).not.toHaveBeenCalled();
    expect(screen.queryByText("agent")).not.toBeInTheDocument();

    // The home slice is featured in the Monorepo card above Slices,
    // matching AccountPage, and stacks vertically on mobile viewports.
    const monorepo = screen.getByRole("region", { name: "Monorepo" });
    expect(monorepo).toBeInTheDocument();
    expect(monorepo.firstElementChild).toHaveClass("flex-col", "lg:flex-row");
    expect(within(monorepo).getByRole("button", { name: "About Monorepo" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Browse /nic" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Changesets" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Folder policy" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "About Slices" })).toBeInTheDocument();
  });
});
