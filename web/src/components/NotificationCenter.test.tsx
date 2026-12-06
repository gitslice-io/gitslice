import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

const auth = vi.hoisted(() => ({
  current: { authKind: "clerk", isLoaded: true, isSignedIn: true }
}));
const selection = vi.hoisted(() => ({
  current: {
    memberships: [{ account: "alice", kind: "personal" }],
    setActiveAccount: vi.fn()
  }
}));
const api = vi.hoisted(() => ({
  acceptClaim: vi.fn(),
  listNotifications: vi.fn(),
  markAllNotificationsRead: vi.fn(),
  markNotificationRead: vi.fn(),
  respondToInvitation: vi.fn()
}));

vi.mock("../auth/AppAuthProvider", () => ({ useAppAuth: () => auth.current }));
vi.mock("../state/selection", () => ({ useSelection: () => selection.current }));
vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    onClick,
    to,
    ...rest
  }: {
    children: ReactNode;
    onClick?: () => void;
    to: string;
  }) => (
    <a
      href={to}
      onClick={(event) => {
        event.preventDefault();
        onClick?.();
      }}
      {...rest}
    >
      {children}
    </a>
  )
}));
vi.mock("../api/useApi", () => ({ useApi: () => api }));

import { NotificationCenter, notificationPanelPlace } from "./NotificationCenter";

function renderCenter() {
  const client = new QueryClient({
    defaultOptions: {
      mutations: { retry: false },
      queries: { retry: false }
    }
  });
  return render(
    <QueryClientProvider client={client}>
      <NotificationCenter />
    </QueryClientProvider>
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("NotificationCenter", () => {
  it("renders nothing when signed out", () => {
    auth.current = { authKind: "clerk", isLoaded: true, isSignedIn: false };
    renderCenter();
    expect(screen.queryByRole("button", { name: /Notifications/i })).not.toBeInTheDocument();
    expect(api.listNotifications).not.toHaveBeenCalled();
  });

  it("unifies unread notifications, pending agent claims, and pending invitations in one popover", async () => {
    auth.current = { authKind: "clerk", isLoaded: true, isSignedIn: true };
    api.listNotifications.mockResolvedValue({
      actionableCount: 3,
      unreadCount: 1,
      pendingClaims: [
        {
          agentSubjectId: "user_bot",
          account: "my-bot",
          agentDisplayName: "My Bot",
          requestedSlice: { account: "gitslice", slice: "gitslice" }
        }
      ],
      pendingInvitations: [
        {
          account: "acme-org",
          username: "alice",
          role: "admin",
          invitedBy: "bob"
        }
      ],
      notifications: [
        {
          id: "notif_1",
          kind: "changeset.approved",
          title: "bob approved your changeset",
          body: "Fix parser edge case",
          href: "/cs/abcd123456",
          read: false,
          createdAt: new Date().toISOString()
        },
        {
          id: "notif_2",
          kind: "changeset.ci_approval_needed",
          title: "External patchset needs CI approval",
          body: "Update README",
          href: "/cs/efgh789012",
          read: true,
          createdAt: new Date().toISOString()
        }
      ]
    });
    api.acceptClaim.mockResolvedValue({ account: "my-bot" });
    api.respondToInvitation.mockResolvedValue({});
    api.markNotificationRead.mockResolvedValue({ id: "notif_1", read: true });
    api.markAllNotificationsRead.mockResolvedValue({ updatedCount: "1" });

    renderCenter();

    expect(await screen.findByTestId("notification-badge")).toHaveTextContent("3");

    const trigger = screen.getByRole("button", {
      name: "Notifications (3 unread or pending)"
    });
    fireEvent.click(trigger);

    expect(screen.getByRole("dialog", { name: "Notification center" })).toBeInTheDocument();
    expect(screen.getByText("Claim agent My Bot")).toBeInTheDocument();
    expect(screen.getByText("Join acme-org")).toBeInTheDocument();
    expect(screen.getByText("bob approved your changeset")).toBeInTheDocument();

    // Accept pending claim inline.
    const acceptButtons = screen.getAllByRole("button", { name: "Accept" });
    fireEvent.click(acceptButtons[0]);
    await waitFor(() =>
      expect(api.acceptClaim).toHaveBeenCalledWith({
        agentSubjectId: "user_bot",
        grantRequestedSlice: true
      })
    );

    // Decline pending organization invitation inline.
    fireEvent.click(screen.getByRole("button", { name: "Decline" }));
    await waitFor(() =>
      expect(api.respondToInvitation).toHaveBeenCalledWith({
        account: "acme-org",
        accept: false
      })
    );

    // Mark all read.
    fireEvent.click(screen.getByRole("button", { name: "Mark all read" }));
    await waitFor(() => expect(api.markAllNotificationsRead).toHaveBeenCalledWith({}));

    // Clicking an unread notification marks it read and closes the popover.
    fireEvent.click(screen.getByRole("link", { name: /bob approved your changeset/i }));
    await waitFor(() =>
      expect(api.markNotificationRead).toHaveBeenCalledWith({ id: "notif_1" })
    );
    expect(screen.queryByRole("dialog", { name: "Notification center" })).not.toBeInTheDocument();
  });

  it("closes the popover when Escape is pressed", async () => {
    auth.current = { authKind: "clerk", isLoaded: true, isSignedIn: true };
    api.listNotifications.mockResolvedValue({
      actionableCount: 0,
      unreadCount: 0,
      pendingClaims: [],
      pendingInvitations: [],
      notifications: []
    });

    renderCenter();

    const trigger = await screen.findByRole("button", { name: "Notifications" });
    fireEvent.click(trigger);
    expect(screen.getByText("You're all caught up.")).toBeInTheDocument();

    fireEvent.keyDown(document, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "Notification center" })).not.toBeInTheDocument();
  });

  it("clamps the popover inside narrow mobile viewports and right-aligns on desktop", () => {
    // Mobile phone (375x812) with the bell button mid-bar (right=235):
    // must clamp left to the 8px gutter instead of overflowing off the left edge.
    const mobile = notificationPanelPlace({ bottom: 52, right: 235 }, 375, 812);
    expect(mobile.left).toBe(8);
    expect(mobile.width).toBe(359);
    expect(mobile.left + mobile.width).toBeLessThanOrEqual(375 - 8);
    expect(mobile.top).toBe(60);

    // Desktop (1280x800) with the bell button near the right edge (right=1120):
    // right-aligns to the button at the full 384px width.
    const desktop = notificationPanelPlace({ bottom: 56, right: 1120 }, 1280, 800);
    expect(desktop.width).toBe(384);
    expect(desktop.left).toBe(1120 - 384);
    expect(desktop.top).toBe(64);
  });
});
