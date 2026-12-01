import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../../api/rpcError";
import { SliceGitMirrorPanel } from "./SliceGitMirrorPanel";

const api = vi.hoisted(() => ({
  getSliceGitMirror: vi.fn(),
  setSliceGitMirror: vi.fn(),
  pushSliceGitMirror: vi.fn(),
  deleteSliceGitMirror: vi.fn(),
  listSliceSecrets: vi.fn()
}));
vi.mock("../../api/useApi", () => ({ useApi: () => api }));

const slice = { account: "acme", slice: "app" };

function renderPanel() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <SliceGitMirrorPanel slice={slice} />
    </QueryClientProvider>
  );
}

beforeEach(() => {
  vi.resetAllMocks();
  api.listSliceSecrets.mockResolvedValue({ secrets: [{ name: "GITHUB_MIRROR_TOKEN" }, { name: "DEPLOY_KEY" }] });
});
afterEach(cleanup);

describe("SliceGitMirrorPanel", () => {
  it("sets up a mirror with a token secret", async () => {
    api.getSliceGitMirror.mockRejectedValue(new RpcError(404, { code: "not_found", message: "this slice has no Git mirror" }));
    const saved = {
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      root: "/acme/app",
      pending: true
    };
    api.setSliceGitMirror.mockResolvedValue(saved);
    renderPanel();

    const url = await screen.findByLabelText("Repository URL");
    fireEvent.change(url, { target: { value: "https://github.com/acme/app.git" } });
    await screen.findByRole("option", { name: "GITHUB_MIRROR_TOKEN" });
    fireEvent.change(screen.getByLabelText("Token secret"), { target: { value: "GITHUB_MIRROR_TOKEN" } });
    api.getSliceGitMirror.mockResolvedValue(saved);
    fireEvent.click(screen.getByRole("button", { name: "Start mirroring" }));

    expect(await screen.findByText("Saved. The first push starts in a moment.")).toBeInTheDocument();
    expect(api.setSliceGitMirror).toHaveBeenCalledWith({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "",
      username: "",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mirrorChangesets: false,
      changesetRefPrefix: ""
    });
    expect(await screen.findByText("Push pending")).toBeInTheDocument();
    expect(screen.getByText("/acme/app")).toBeInTheDocument();
  });

  it("toggles draft changeset mirroring and saves custom branch prefix", async () => {
    const existing = {
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mirrorChangesets: false,
      changesetRefPrefix: ""
    };
    const updated = {
      ...existing,
      mirrorChangesets: true,
      changesetRefPrefix: "ci/cs-"
    };
    api.getSliceGitMirror.mockResolvedValue(existing);
    api.setSliceGitMirror.mockResolvedValue(updated);
    renderPanel();

    const checkbox = await screen.findByLabelText(/Mirror draft changesets/i);
    expect(checkbox).not.toBeChecked();
    fireEvent.click(checkbox);

    const prefix = await screen.findByLabelText("Changeset branch prefix");
    fireEvent.change(prefix, { target: { value: "ci/cs-" } });

    api.getSliceGitMirror.mockResolvedValue(updated);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    expect(await screen.findByText("Saved. The first push starts in a moment.")).toBeInTheDocument();
    expect(api.setSliceGitMirror).toHaveBeenCalledWith({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      username: "",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mirrorChangesets: true,
      changesetRefPrefix: "ci/cs-"
    });
    expect(await screen.findByText(/Draft changesets mirror to/i)).toBeInTheDocument();
    expect(screen.getAllByText(/refs\/heads\/ci\/cs-<id>/).length).toBeGreaterThanOrEqual(2);
  });

  it("shows a failing push and pushes again on request", async () => {
    api.getSliceGitMirror.mockResolvedValue({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      pending: true,
      failures: 2,
      lastError: "main has 1 commit(s) after abc that did not come from Gitslice",
      lastPushedCommit: "0123456789abcdef",
      lastPushedAt: "2026-11-13T12:00:00Z"
    });
    api.pushSliceGitMirror.mockResolvedValue({ slice, url: "https://github.com/acme/app.git", pending: true });
    renderPanel();

    expect(await screen.findByText("Push failing")).toBeInTheDocument();
    expect(screen.getByText(/did not come from Gitslice/)).toBeInTheDocument();
    expect(screen.getByText("0123456789ab")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();

    fireEvent.click(screen.getByRole("button", { name: "Push now" }));
    expect(await screen.findByText("Push queued.")).toBeInTheDocument();
    expect(api.pushSliceGitMirror).toHaveBeenCalledWith({ slice });
  });

  it("renders recent draft changeset mirror tasks and errors", async () => {
    api.getSliceGitMirror.mockResolvedValue({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mirrorChangesets: true,
      changesetMirrors: [
        {
          changesetId: "cs_abcdef123456",
          action: "push",
          ref: "refs/heads/gitslice/cs-abcdef1234",
          pending: true,
          failures: 1,
          lastError: "remote rejected: refusing to update workflow without workflow scope"
        },
        {
          changesetId: "cs_999988887777",
          action: "push",
          ref: "refs/heads/gitslice/cs-9999888877",
          pending: false,
          lastGitSha: "deadbeef1234567890"
        }
      ]
    });
    renderPanel();

    expect(await screen.findByText("Recent draft changeset mirrors")).toBeInTheDocument();
    expect(screen.getByText(/refusing to update workflow without workflow scope/)).toBeInTheDocument();
    expect(screen.getByText("deadbeef1234")).toBeInTheDocument();
  });

  it("shows why saving failed", async () => {
    api.getSliceGitMirror.mockRejectedValue(new RpcError(404, { code: "not_found", message: "none" }));
    api.setSliceGitMirror.mockRejectedValue(new Error("url: the URL must start with https://"));
    renderPanel();
    fireEvent.change(await screen.findByLabelText("Repository URL"), { target: { value: "https://x.example/a.git" } });
    fireEvent.click(screen.getByRole("button", { name: "Start mirroring" }));
    expect(await screen.findByText("url: the URL must start with https://")).toBeInTheDocument();
  });
});
