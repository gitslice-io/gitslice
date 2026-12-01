import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

const auth = vi.hoisted(() => ({ current: { isLoaded: true, isSignedIn: true } }));
const api = vi.hoisted(() => ({ listMyInvitations: vi.fn() }));

vi.mock("../auth/AppAuthProvider", () => ({ useAppAuth: () => auth.current }));
vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to, ...rest }: { children: ReactNode; to: string }) => (
    <a href={to} {...rest}>
      {children}
    </a>
  )
}));
vi.mock("../api/useApi", () => ({ useApi: () => api }));

import { InvitationsNotice } from "./InvitationsNotice";

function renderNotice() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <InvitationsNotice />
    </QueryClientProvider>
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("InvitationsNotice", () => {
  it("links to /invitations while invitations are pending", async () => {
    auth.current = { isLoaded: true, isSignedIn: true };
    api.listMyInvitations.mockResolvedValue({
      invitations: [
        { account: "gitslice", username: "antigravity-nic", role: "admin", invitedBy: "slices" },
        { account: "labs", username: "slices", role: "writer", invitedBy: "boss" }
      ]
    });
    renderNotice();
    const link = await screen.findByRole("link", { name: "2 invitations: review" });
    expect(link).toHaveAttribute("href", "/invitations");
  });

  it("shows nothing when there are no pending invitations or signed out", async () => {
    api.listMyInvitations.mockResolvedValue({ invitations: [] });
    renderNotice();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(screen.queryByRole("link")).not.toBeInTheDocument();

    cleanup();
    auth.current = { isLoaded: true, isSignedIn: false };
    renderNotice();
    expect(api.listMyInvitations).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
  });
});
