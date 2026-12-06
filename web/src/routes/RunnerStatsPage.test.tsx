import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { RunnerStatsPage } from "./RunnerStatsPage";

const apiMock = vi.hoisted(() => ({ current: {} as Record<string, unknown> }));
const routerState = vi.hoisted(() => ({
  params: { daemonId: "daemon_123" } as Record<string, string>,
  search: {} as Record<string, unknown>,
  navigate: vi.fn()
}));

vi.mock("../api/useApi", () => ({ useApi: () => apiMock.current }));
vi.mock("../auth/AppAuthProvider", () => ({
  useAppAuth: () => ({ isLoaded: true, isSignedIn: true })
}));
vi.mock("../state/homeTarget", () => ({
  useHomeTarget: () => ({ to: "/", params: undefined })
}));
vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to }: { children: ReactNode; to?: string }) => <a href={to}>{children}</a>,
  useNavigate: () => routerState.navigate,
  useParams: () => routerState.params,
  useSearch: () => routerState.search
}));

function renderPage() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={queryClient}>
      <RunnerStatsPage />
    </QueryClientProvider>
  );
}

describe("RunnerStatsPage", () => {
  afterEach(() => {
    cleanup();
    apiMock.current = {};
    routerState.params = { daemonId: "daemon_123" };
    routerState.search = {};
    routerState.navigate.mockReset();
  });

  it("renders runner header, specs, KPIs, throughput chart, per-check breakdown, and recent runs", async () => {
    const getRunnerStats = vi.fn().mockResolvedValue({
      daemonId: "daemon_123",
      window: "24h",
      daemon: {
        id: "daemon_123",
        account: "gitslice",
        name: "mac-studio-ci",
        displayName: "Mac Studio CI",
        status: "online",
        version: "0.9.1",
        metadata: {
          os: "darwin",
          arch: "arm64",
          cpuCores: 14,
          memoryBytes: String(36 * 1024 * 1024 * 1024),
          diskFreeBytes: String(120 * 1024 * 1024 * 1024),
          checkConcurrency: 3,
          uptimeSeconds: String(5 * 3600 + 12 * 60)
        }
      },
      summary: {
        totalRuns: 42,
        passedRuns: 38,
        failedRuns: 2,
        erroredRuns: 0,
        runningRuns: 1,
        queuedRuns: 0,
        queueP50Ms: "2100",
        queueP95Ms: "5400",
        queueMeanMs: "2600",
        runP50Ms: "48000",
        runP95Ms: "120000",
        totalP50Ms: "51000",
        totalExecMs: "1800000"
      },
      checks: [
        {
          checkName: "src/e2e-cli",
          totalRuns: 18,
          passedRuns: 17,
          failedRuns: 1,
          erroredRuns: 0,
          queueP50Ms: "1900",
          runP50Ms: "62000",
          runP95Ms: "110000",
          totalExecMs: "1120000"
        }
      ],
      buckets: [
        {
          bucketStart: "2026-12-06T07:00:00Z",
          totalRuns: 12,
          passedRuns: 11,
          failedRuns: 1,
          erroredRuns: 0,
          queueP50Ms: "2000"
        },
        {
          bucketStart: "2026-12-06T08:00:00Z",
          totalRuns: 30,
          passedRuns: 27,
          failedRuns: 1,
          erroredRuns: 0,
          queueP50Ms: "2100"
        }
      ],
      recentRuns: [
        {
          id: "run_1",
          changesetId: "cs_abcdef123456",
          checkName: "src/e2e-cli",
          status: "passed",
          queueMs: "1800",
          durationMs: "45000",
          createdAt: new Date(Date.now() - 5 * 60 * 1000).toISOString()
        }
      ]
    });
    apiMock.current = { getRunnerStats };

    renderPage();

    await waitFor(() =>
      expect(getRunnerStats).toHaveBeenCalledWith({ daemonId: "daemon_123", window: "24h" })
    );
    expect(await screen.findByRole("heading", { name: "Mac Studio CI" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "@gitslice" })).toHaveAttribute(
      "href",
      "/accounts/$account"
    );
    expect(screen.getByText("Uptime 5h 12m")).toBeInTheDocument();
    expect(screen.getByText("1/3 busy")).toBeInTheDocument();
    expect(screen.getByText("42")).toBeInTheDocument();
    expect(screen.getByText("95%")).toBeInTheDocument();
    expect(screen.getByLabelText("Runner throughput chart")).toBeInTheDocument();
    expect(screen.getAllByText("src/e2e-cli").length).toBeGreaterThanOrEqual(2);
    expect(screen.getByRole("link", { name: "abcdef1234" })).toHaveAttribute("href", "/cs/$id");

    // Switching window updates the URL search param.
    fireEvent.click(screen.getByRole("button", { name: "7d" }));
    expect(routerState.navigate).toHaveBeenCalledWith({
      params: { daemonId: "daemon_123" },
      replace: true,
      search: { window: "7d" },
      to: "/runners/$daemonId"
    });
  });

  it("reads the window from search params and shows an error notice when stats cannot load", async () => {
    routerState.search = { window: "30d" };
    const getRunnerStats = vi.fn().mockRejectedValue(new Error("runner not found"));
    apiMock.current = { getRunnerStats };

    renderPage();

    await waitFor(() =>
      expect(getRunnerStats).toHaveBeenCalledWith({ daemonId: "daemon_123", window: "30d" })
    );
    expect(await screen.findByText("Could not load runner stats")).toBeInTheDocument();
    expect(screen.getByText(/runner not found/)).toBeInTheDocument();
  });
});
