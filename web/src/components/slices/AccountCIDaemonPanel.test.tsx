import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { AccountCIDaemonPanel } from "./AccountCIDaemonPanel";

const apiMock = vi.hoisted(() => ({
  current: {} as Record<string, unknown>
}));

vi.mock("../../api/useApi", () => ({
  useApi: () => apiMock.current
}));

function renderWithQuery(element: ReactElement) {
  const client = new QueryClient({
    defaultOptions: { mutations: { retry: false }, queries: { retry: false } }
  });
  return render(<QueryClientProvider client={client}>{element}</QueryClientProvider>);
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("AccountCIDaemonPanel", () => {
  it("adds an available online runner to the account pool in one click", async () => {
    const setAccountCIDaemon = vi.fn().mockResolvedValue({
      account: "acme",
      daemonIds: ["daemon_1"],
      daemonNames: ["main-runner"]
    });
    apiMock.current = {
      getAccountCIDaemons: vi.fn().mockResolvedValue({
        account: "acme",
        daemonIds: [],
        daemonNames: []
      }),
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [
          { id: "daemon_1", name: "main-runner", status: "online", runtime: "automation", manageable: true },
          { id: "daemon_2", name: "backup-runner", status: "online", runtime: "automation", manageable: true }
        ]
      }),
      setAccountCIDaemon
    };

    renderWithQuery(<AccountCIDaemonPanel account="acme" canEdit />);

    expect(await screen.findByText(/No default runners configured for @acme/)).toBeInTheDocument();
    fireEvent.click(await screen.findByRole("button", { name: "Add to pool: main-runner" }));

    await waitFor(() =>
      expect(setAccountCIDaemon).toHaveBeenCalledWith({
        account: "acme",
        add: true,
        daemonId: "daemon_1"
      })
    );
    expect(await screen.findByText("Runner pool updated.")).toBeInTheDocument();
  });

  it("shows structured specs, labels, Make primary, and excludes standalone runs_on pollers from pool candidates", async () => {
    const setAccountCIDaemon = vi.fn().mockResolvedValue({
      account: "acme",
      daemonIds: ["daemon_2", "daemon_1"],
      daemonNames: ["devbox", "mac-ci"]
    });
    apiMock.current = {
      getAccountCIDaemons: vi.fn().mockResolvedValue({
        account: "acme",
        daemonIds: ["daemon_1", "daemon_2"],
        daemonNames: ["mac-ci", "devbox"]
      }),
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [
          {
            id: "daemon_1",
            name: "mac-ci",
            status: "online",
            runtime: "automation",
            version: "dev",
            manageable: true,
            metadata: {
              os: "darwin",
              arch: "arm64",
              osVersion: "macOS 15.3",
              cpuCores: 14,
              memoryBytes: String(64 * 1024 * 1024 * 1024),
              containerRuntimes: ["docker"],
              labels: ["macos-builder", "darwin", "arm64"]
            }
          },
          {
            id: "daemon_2",
            name: "devbox",
            status: "online",
            runtime: "automation",
            version: "0.4.38",
            manageable: true
          },
          {
            id: "daemon_vm",
            name: "vm-deployer",
            status: "online",
            runtime: "runner",
            version: "0.2.0",
            manageable: true
          }
        ]
      }),
      setAccountCIDaemon
    };

    renderWithQuery(<AccountCIDaemonPanel account="acme" canEdit />);

    expect(await screen.findByText("Primary")).toBeInTheDocument();
    expect(screen.getByText("Fallback #2")).toBeInTheDocument();
    expect(screen.getByText("macOS 15.3 · arm64")).toBeInTheDocument();
    expect(screen.getByText("14 CPU · 64 GiB")).toBeInTheDocument();
    expect(screen.getByText("Docker")).toBeInTheDocument();
    expect(screen.getByText("dev")).toBeInTheDocument();
    expect(screen.getByText("macos-builder")).toBeInTheDocument();
    // Standalone runs_on poller is not offered as a check pool candidate.
    expect(screen.queryByRole("button", { name: "Add to pool: vm-deployer" })).not.toBeInTheDocument();

    // Promoting a fallback preserves the remaining pool members.
    fireEvent.click(screen.getByRole("button", { name: "Make primary (devbox)" }));
    await waitFor(() => {
      expect(setAccountCIDaemon).toHaveBeenNthCalledWith(1, {
        account: "acme",
        daemonId: "daemon_2"
      });
      expect(setAccountCIDaemon).toHaveBeenNthCalledWith(2, {
        account: "acme",
        add: true,
        daemonId: "daemon_1"
      });
    });
  });
});
