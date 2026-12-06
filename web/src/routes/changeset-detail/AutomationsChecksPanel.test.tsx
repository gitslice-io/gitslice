import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../../api/rpcError";
import { groupAutomationsAndChecks } from "./automationGrouping";
import { AutomationsChecksPanel } from "./AutomationsChecksPanel";

const apiMock = vi.hoisted(() => ({
  current: {} as Record<string, unknown>
}));

vi.mock("../../api/useApi", () => ({
  useApi: () => apiMock.current
}));

function renderWithQuery(element: ReactElement) {
  const client = new QueryClient({
    defaultOptions: {
      mutations: { retry: false },
      queries: { retry: false }
    }
  });
  return render(<QueryClientProvider client={client}>{element}</QueryClientProvider>);
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("groupAutomationsAndChecks", () => {
  it("nests checks under their parent automation, collapses 0-check succeeded check automations, and keeps standalone checks", () => {
    const grouped = groupAutomationsAndChecks(
      [
        { id: "arun_web", automationId: "gitslice/web/ci", status: "succeeded", action: "check", patchsetId: "ps_1" },
        { id: "arun_root", automationId: "gitslice/ci", status: "succeeded", action: "check", patchsetId: "ps_1" },
        { id: "arun_hook", automationId: "gitslice/notify", status: "succeeded", action: "http", patchsetId: "ps_1" },
        { id: "arun_err", automationId: "gitslice/broken", status: "errored", action: "check", patchsetId: "ps_1" },
        { id: "arun_old", automationId: "gitslice/web/ci", status: "canceled", action: "check", patchsetId: "ps_0" }
      ],
      [
        { id: "chk_web", checkName: "gitslice/web/build", status: "passed", provenance: "ci", automationRunId: "arun_web" },
        { id: "chk_solo", checkName: "manual/lint", status: "passed", provenance: "self" }
      ],
      "ps_1"
    );

    expect(grouped.primaryAutomations.map((g) => g.automation.id)).toEqual(["arun_err", "arun_web", "arun_hook"]);
    expect(grouped.primaryAutomations.find((g) => g.automation.id === "arun_web")?.checks.map((c) => c.id)).toEqual([
      "chk_web"
    ]);
    expect(grouped.skippedAutomations.map((a) => a.id)).toEqual(["arun_root"]);
    expect(grouped.standaloneChecks.map((c) => c.id)).toEqual(["chk_solo"]);
  });
});

describe("AutomationsChecksPanel", () => {
  it("nests spawned checks inside their automation and collapses 0-check no-op automations", async () => {
    const rerunCheck = vi.fn().mockResolvedValue({ id: "chk_new" });
    const rerunAutomationRun = vi.fn().mockResolvedValue({ id: "arun_new" });
    apiMock.current = {
      listAutomationRuns: vi.fn().mockResolvedValue({
        runs: [
          {
            id: "arun_web",
            automationId: "gitslice/web/ci",
            status: "succeeded",
            eventKind: "changeset.updated",
            action: "check",
            patchsetId: "ps_1"
          },
          {
            id: "arun_root",
            automationId: "gitslice/ci",
            status: "succeeded",
            eventKind: "changeset.updated",
            action: "check",
            patchsetId: "ps_1"
          }
        ]
      }),
      listCheckRuns: vi.fn().mockResolvedValue({
        runs: [
          {
            id: "chk_build",
            checkName: "gitslice/web/build",
            status: "passed",
            provenance: "ci",
            daemonName: "Main CI",
            exitCode: 0,
            automationRunId: "arun_web"
          }
        ]
      }),
      listAutomationRunLogs: vi.fn().mockResolvedValue({ logs: [{ seq: "1", chunk: "dispatched 1 check\n" }] }),
      rerunCheck,
      rerunAutomationRun,
      streamCheckRun: vi.fn(async function* () {
        yield { seq: "1", chunk: "vite build ok\n" };
      })
    };

    renderWithQuery(<AutomationsChecksPanel changesetId="cs_1" patchsetId="ps_1" />);

    expect(await screen.findByText("gitslice/web/ci")).toBeInTheDocument();
    expect(screen.getByText("gitslice/web/build")).toBeInTheDocument();
    expect(screen.getByText("1 automation · 1 check")).toBeInTheDocument();

    // Skipped 0-check automation is summarized in a collapsed footer until expanded.
    expect(screen.getByText(/1 skipped automation/)).toBeInTheDocument();
    expect(screen.queryByText("View log")).not.toBeInTheDocument();

    // Expand nested check logs inline.
    fireEvent.click(screen.getByRole("button", { name: "View logs" }));
    expect(await screen.findByText(/vite build ok/)).toBeInTheDocument();

    // Expand skipped automation footer to inspect gitslice/ci.
    fireEvent.click(screen.getByRole("button", { name: "Show" }));
    expect(screen.getByRole("button", { name: "View log" })).toBeInTheDocument();

    // Rerun the nested CI check vs the automation.
    const webAutomationRow = screen.getByText("gitslice/web/ci").closest("li")!;
    const rerunButtons = within(webAutomationRow).getAllByRole("button", { name: "Rerun" });
    fireEvent.click(rerunButtons[0]);
    await waitFor(() => expect(rerunAutomationRun).toHaveBeenCalledWith({ runId: "arun_web" }));
    fireEvent.click(rerunButtons[1]);
    await waitFor(() => expect(rerunCheck).toHaveBeenCalledWith({ runId: "chk_build" }));
  });

  it("shows standalone checks under a Checks header when no automations ran", async () => {
    apiMock.current = {
      listAutomationRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listCheckRuns: vi.fn().mockResolvedValue({
        runs: [
          {
            id: "run_solo",
            checkName: "backend/test",
            status: "passed",
            provenance: "self",
            exitCode: 0
          }
        ]
      }),
      rerunCheck: vi.fn(),
      streamCheckRun: vi.fn(async function* () {})
    };

    renderWithQuery(<AutomationsChecksPanel changesetId="cs_1" patchsetId="ps_1" />);

    expect(await screen.findByRole("heading", { name: "Checks" })).toBeInTheDocument();
    expect(screen.getByText("backend/test")).toBeInTheDocument();
    expect(screen.queryByText("Other checks")).not.toBeInTheDocument();
  });

  it("tells signed-out viewers to sign in without querying the API", () => {
    const listCheckRuns = vi.fn();
    const listAutomationRuns = vi.fn();
    apiMock.current = { listCheckRuns, listAutomationRuns };

    renderWithQuery(<AutomationsChecksPanel changesetId="cs_1" patchsetId="ps_1" signedOut />);

    expect(screen.getByText("Sign in to see checks")).toBeInTheDocument();
    expect(listCheckRuns).not.toHaveBeenCalled();
    expect(listAutomationRuns).not.toHaveBeenCalled();
  });

  it("still renders checks gracefully when automation runs fail with 503", async () => {
    apiMock.current = {
      listAutomationRuns: vi
        .fn()
        .mockRejectedValue(new RpcError(503, { code: 14, message: "unavailable" })),
      listCheckRuns: vi.fn().mockResolvedValue({
        runs: [{ id: "run_1", checkName: "unit", status: "passed", provenance: "ci" }]
      }),
      rerunCheck: vi.fn(),
      streamCheckRun: vi.fn(async function* () {})
    };

    renderWithQuery(<AutomationsChecksPanel changesetId="cs_1" patchsetId="ps_1" />);
    expect(await screen.findByText("unit")).toBeInTheDocument();
  });

  it("shows the Approve & run CI banner for external patchsets with zero runs and invokes approvePatchsetCI", async () => {
    const approvePatchsetCI = vi.fn().mockResolvedValue({ created: true });
    apiMock.current = {
      approvePatchsetCI,
      listAutomationRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listCheckRuns: vi.fn().mockResolvedValue({ runs: [] })
    };

    renderWithQuery(
      <AutomationsChecksPanel
        canApproveCI
        changesetId="cs_ext"
        ciApprovalStatus={{
          required: true,
          approved: false,
          patchsetId: "ps_ext",
          touchesSensitiveConfig: true,
          sensitivePath: "/gitslice/gitslice/.gitslice/automations.yaml"
        }}
        embedded
        patchsetId="ps_ext"
      />
    );

    expect(await screen.findByTestId("ci-approval-banner")).toBeInTheDocument();
    expect(
      screen.getByText(/External contribution — CI checks are paused/i)
    ).toBeInTheDocument();
    expect(
      screen.getByText("/gitslice/gitslice/.gitslice/automations.yaml")
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Approve & run CI" }));
    await waitFor(() =>
      expect(approvePatchsetCI).toHaveBeenCalledWith({
        changesetId: "cs_ext",
        patchsetId: "ps_ext"
      })
    );
  });

  it("shows the approved CI status note once CI has been approved for the patchset", async () => {
    apiMock.current = {
      listAutomationRuns: vi.fn().mockResolvedValue({ runs: [] }),
      listCheckRuns: vi.fn().mockResolvedValue({ runs: [] })
    };

    renderWithQuery(
      <AutomationsChecksPanel
        changesetId="cs_ext"
        ciApprovalStatus={{
          required: true,
          approved: true,
          patchsetId: "ps_ext",
          approvedBy: "alice"
        }}
        embedded
        patchsetId="ps_ext"
      />
    );

    expect(await screen.findByTestId("ci-approval-approved-note")).toHaveTextContent(
      "Secretless CI approved for this patchset by alice."
    );
    expect(screen.queryByRole("button", { name: "Approve & run CI" })).not.toBeInTheDocument();
  });
});
