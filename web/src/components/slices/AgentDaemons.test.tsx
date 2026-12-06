import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { AgentDaemons } from "./AgentDaemons";

const apiMock = vi.hoisted(() => ({ current: {} as Record<string, unknown> }));

vi.mock("../../api/useApi", () => ({ useApi: () => apiMock.current }));
vi.mock("@clerk/tanstack-react-start", () => ({
  useAuth: () => ({ isLoaded: true, isSignedIn: true })
}));
vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to }: { children: ReactNode; to?: string }) => <a href={to}>{children}</a>
}));

function renderDaemons() {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={queryClient}>
      <AgentDaemons />
    </QueryClientProvider>
  );
}

const ownCi = {
  id: "agent_own",
  account: "nic",
  name: "laptop-ci",
  runtime: "ci",
  version: "0.4.8",
  status: "online",
  mine: true,
  ciSlices: [{ account: "nic", slice: "app" }]
};
const botCi = {
  id: "agent_bot",
  account: "grok-bot",
  name: "grok-bot-ci",
  displayName: "Main CI",
  runtime: "ci",
  status: "offline",
  lastSeenAt: new Date(Date.now() - 3 * 3600 * 1000).toISOString(),
  mine: false,
  ciSlices: []
};

describe("AgentDaemons", () => {
  afterEach(() => {
    cleanup();
    apiMock.current = {};
  });

  it("lists registered CI runners with their names, status, and assigned slices without deprecated conversation copy", async () => {
    apiMock.current = { listDaemons: vi.fn().mockResolvedValue({ daemons: [ownCi, botCi] }) };
    renderDaemons();

    expect(await screen.findByText("laptop-ci")).toBeInTheDocument();
    expect(screen.getByText("online")).toBeInTheDocument();
    expect(screen.getByText("nic/app")).toBeInTheDocument();
    expect(screen.getByText(/v0\.4\.8/)).toBeInTheDocument();
    // Deprecated conversation / checks-only runtime copy is gone.
    expect(screen.queryByText(/agent conversations/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/checks only/i)).not.toBeInTheDocument();
    // A renamed runner shows its new name and what it registers as.
    expect(screen.getByText("Main CI")).toBeInTheDocument();
    expect(screen.getByText(/starts as grok-bot-ci/)).toBeInTheDocument();
    expect(screen.getByText("offline")).toBeInTheDocument();
    expect(screen.getByText(/co-owned/)).toBeInTheDocument();
    expect(screen.getByText(/last seen/)).toBeInTheDocument();
    // Management forms stay tucked away until Manage is clicked.
    expect(screen.queryByLabelText("Display name")).not.toBeInTheDocument();
  });

  it("says how to start a runner when there are none", async () => {
    apiMock.current = { listDaemons: vi.fn().mockResolvedValue({ daemons: [] }) };
    renderDaemons();
    expect(await screen.findByText(/No runners registered yet/)).toBeInTheDocument();
    expect(screen.getAllByText(/gs runner start --name <name>/).length).toBeGreaterThanOrEqual(1);
  });

  it("renames a runner and clears its name via the Manage panel", async () => {
    const renameDaemon = vi.fn().mockResolvedValue({ ...ownCi, displayName: "Laptop" });
    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({ daemons: [ownCi, botCi] }),
      renameDaemon
    };
    renderDaemons();

    fireEvent.click(await screen.findByRole("button", { name: "Manage laptop-ci" }));
    const input = screen.getByLabelText("Display name");
    expect(input).toHaveValue("laptop-ci");
    fireEvent.change(input, { target: { value: "  Laptop  " } });
    fireEvent.click(screen.getByRole("button", { name: "Save name" }));
    await waitFor(() => expect(renameDaemon).toHaveBeenCalledWith({ daemonId: "agent_own", displayName: "Laptop" }));

    // A renamed runner can go back to the name it registers with.
    fireEvent.click(screen.getByRole("button", { name: "Manage Main CI" }));
    fireEvent.click(screen.getByRole("button", { name: "Use grok-bot-ci" }));
    await waitFor(() => expect(renameDaemon).toHaveBeenCalledWith({ daemonId: "agent_bot", displayName: "" }));
  });

  it("shows why a rename was refused", async () => {
    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({ daemons: [ownCi] }),
      renameDaemon: vi.fn().mockRejectedValue(new Error("another daemon of nic is already shown as Laptop"))
    };
    renderDaemons();

    fireEvent.click(await screen.findByRole("button", { name: "Manage laptop-ci" }));
    fireEvent.change(screen.getByLabelText("Display name"), { target: { value: "Laptop" } });
    fireEvent.click(screen.getByRole("button", { name: "Save name" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("already shown as Laptop");
  });

  it("shares a runner with a slice and stops sharing via the Manage panel", async () => {
    const exposeDaemon = vi.fn().mockResolvedValue({ ...ownCi });
    const unexposeDaemon = vi.fn().mockResolvedValue({ ...ownCi });
    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [{ ...ownCi, manageable: true, exposedTo: [{ account: "nic", slice: "app" }] }]
      }),
      exposeDaemon,
      unexposeDaemon
    };
    renderDaemons();

    expect(await screen.findByText(/Shared with 1 slice/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Manage laptop-ci" }));

    expect(screen.getByText(/Shared with \(their owners can choose this runner\)/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Stop sharing laptop-ci with nic/app" }));
    await waitFor(() =>
      expect(unexposeDaemon).toHaveBeenCalledWith({ daemonId: "agent_own", slice: { account: "nic", slice: "app" } })
    );

    const input = screen.getByLabelText("Share laptop-ci with a slice");
    const share = screen.getByRole("button", { name: "Share" });
    expect(share).toBeDisabled();
    fireEvent.change(input, { target: { value: "gitslice:gitslice" } });
    fireEvent.click(share);
    await waitFor(() =>
      expect(exposeDaemon).toHaveBeenCalledWith({ daemonId: "agent_own", slice: { account: "gitslice", slice: "gitslice" } })
    );
  });

  it("says when a runner is shared with no slice inside Manage", async () => {
    apiMock.current = { listDaemons: vi.fn().mockResolvedValue({ daemons: [{ ...ownCi, manageable: true, exposedTo: [] }] }) };
    renderDaemons();
    fireEvent.click(await screen.findByRole("button", { name: "Manage laptop-ci" }));
    expect(screen.getByText(/Not shared with any slice yet/)).toBeInTheDocument();
  });

  it("renders machine specs, purpose labels, group pills, Job runner badge, and edits labels inside Manage", async () => {
    const setDaemonLabels = vi.fn().mockResolvedValue({
      id: "agent_vm",
      account: "gitslice",
      name: "gitslice-prod-vm-deployer",
      runtime: "runner",
      labels: ["prod-vm", "deploy"]
    });
    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [
          {
            id: "agent_vm",
            account: "gitslice",
            name: "gitslice-prod-vm-deployer",
            runtime: "runner",
            version: "0.2.0",
            status: "online",
            mine: true,
            ciSlices: [],
            labels: ["prod-vm"],
            groups: ["@gitslice/prod-vm-runners"],
            metadata: {
              os: "linux",
              arch: "amd64",
              osVersion: "Ubuntu 24.04.2 LTS",
              cpuCores: 4,
              cpuModel: "Intel Xeon E2",
              memoryBytes: String(16 * 1024 * 1024 * 1024),
              diskFreeBytes: String(42 * 1024 * 1024 * 1024),
              containerRuntimes: ["docker"],
              allowHostExec: true,
              checkConcurrency: 2,
              labels: ["prod-vm", "linux", "amd64"],
              hostname: "gitslice-prod-vm"
            }
          }
        ]
      }),
      setDaemonLabels
    };
    renderDaemons();

    expect(await screen.findByText("gitslice-prod-vm-deployer")).toBeInTheDocument();
    expect(screen.getByText("Job runner")).toBeInTheDocument();
    expect(screen.queryByText("runs_on")).not.toBeInTheDocument();
    expect(screen.getByText("Ubuntu 24.04.2 LTS · amd64")).toBeInTheDocument();
    expect(screen.getByText("4 CPU · 16 GiB")).toBeInTheDocument();
    expect(screen.getByText("42 GiB free")).toBeInTheDocument();
    expect(screen.getByText("Docker")).toBeInTheDocument();
    expect(screen.getByText("2 parallel")).toBeInTheDocument();
    expect(screen.getByText("@gitslice/prod-vm-runners")).toBeInTheDocument();
    expect(screen.getByText("prod-vm")).toBeInTheDocument();
    // Redundant OS/arch auto-tags are omitted from purpose label pills.
    expect(screen.queryByText("linux")).not.toBeInTheDocument();
    expect(screen.queryByText("amd64")).not.toBeInTheDocument();
    expect(screen.getByText("Runs targeted automations (e.g. deploys)")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Manage gitslice-prod-vm-deployer" }));
    expect(screen.getByText("gitslice-prod-vm")).toBeInTheDocument();
    expect(screen.getByText("Intel Xeon E2")).toBeInTheDocument();
    expect(screen.getByText("Container + host")).toBeInTheDocument();

    // Quick-add a server-managed label.
    fireEvent.click(screen.getByRole("button", { name: "Quick add label deploy to gitslice-prod-vm-deployer" }));
    await waitFor(() =>
      expect(setDaemonLabels).toHaveBeenCalledWith({
        daemonId: "agent_vm",
        labels: ["prod-vm", "deploy"]
      })
    );
  });

  it("tucks offline runners inside a collapsible disclosure and filters by role or tag", async () => {
    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [
          botCi,
          ownCi,
          {
            id: "agent_deploy",
            account: "gitslice",
            name: "prod-deployer",
            runtime: "runner",
            status: "online",
            labels: ["deploy"],
            groups: ["@gitslice/prod-vm-runners"]
          }
        ]
      })
    };
    renderDaemons();

    expect(await screen.findByText("laptop-ci")).toBeInTheDocument();
    expect(screen.getByText("2 online · 1 offline")).toBeInTheDocument();
    expect(screen.getByText("Offline runners (1)")).toBeInTheDocument();

    // Filter to Job runners only.
    fireEvent.click(screen.getByRole("button", { name: "Job runners" }));
    expect(screen.getByText("prod-deployer")).toBeInTheDocument();
    expect(screen.queryByText("laptop-ci")).not.toBeInTheDocument();
  });

  it("renders inline 24h runner stats strip, low disk warning, uptime in Manage, and expandable Stats panel with window switching", async () => {
    const getDaemonStats = vi.fn().mockImplementation(async ({ window }: { window: string }) => ({
      daemonId: "agent_own",
      window,
      summary: {
        totalRuns: window === "7d" ? 210 : 42,
        passedRuns: window === "7d" ? 200 : 38,
        failedRuns: window === "7d" ? 8 : 2,
        erroredRuns: window === "7d" ? 2 : 0,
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
          checkName: "e2e-cli",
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
          checkName: "e2e-cli",
          status: "passed",
          queueMs: "1800",
          durationMs: "45000",
          createdAt: new Date(Date.now() - 5 * 60 * 1000).toISOString()
        }
      ]
    }));

    apiMock.current = {
      listDaemons: vi.fn().mockResolvedValue({
        daemons: [
          {
            ...ownCi,
            manageable: true,
            metadata: {
              os: "darwin",
              arch: "arm64",
              checkConcurrency: 3,
              diskFreeBytes: String(3 * 1024 * 1024 * 1024),
              uptimeSeconds: String(3 * 3600 + 25 * 60)
            },
            stats24h: {
              totalRuns: 42,
              passedRuns: 38,
              failedRuns: 2,
              erroredRuns: 0,
              runningRuns: 2,
              queuedRuns: 1,
              queueP50Ms: "2100",
              runP50Ms: "48000"
            }
          }
        ]
      }),
      getDaemonStats
    };
    renderDaemons();

    expect(await screen.findByText("2/3 busy")).toBeInTheDocument();
    expect(screen.getByText("1 queued")).toBeInTheDocument();
    expect(screen.getByText(/runs \(24h\) · 95% pass · 2\.1s queue p50 · 48\.0s run p50/)).toBeInTheDocument();
    expect(screen.getByText(/Low disk:/)).toBeInTheDocument();

    // Uptime is surfaced inside the Manage hardware details.
    fireEvent.click(screen.getByRole("button", { name: "Manage laptop-ci" }));
    expect(screen.getByText("3h 25m")).toBeInTheDocument();

    // Expand the Stats panel and verify 24h KPIs, chart, per-check table, and recent run.
    fireEvent.click(screen.getByRole("button", { name: "Stats laptop-ci" }));
    await waitFor(() =>
      expect(getDaemonStats).toHaveBeenCalledWith({ daemonId: "agent_own", window: "24h" })
    );
    expect(await screen.findByText("Runner stats & latency")).toBeInTheDocument();
    expect(screen.getByLabelText("Runner throughput chart")).toBeInTheDocument();
    expect(screen.getAllByText("e2e-cli").length).toBeGreaterThanOrEqual(2);
    expect(screen.getByText("abcdef1234")).toBeInTheDocument();

    // Switch window to 7d.
    fireEvent.click(screen.getByRole("button", { name: "7d" }));
    await waitFor(() =>
      expect(getDaemonStats).toHaveBeenCalledWith({ daemonId: "agent_own", window: "7d" })
    );
    expect(await screen.findByText("210")).toBeInTheDocument();
  });

  it("renders nothing when the runners cannot be listed", async () => {
    apiMock.current = { listDaemons: vi.fn().mockRejectedValue(new Error("unavailable")) };
    const { container } = renderDaemons();
    await waitFor(() => expect(apiMock.current.listDaemons).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });
});
