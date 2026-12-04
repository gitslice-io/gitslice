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
    await screen.findAllByRole("option", { name: "GITHUB_MIRROR_TOKEN" });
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
      mode: "push",
      webhookSecret: "",
      pollIntervalSeconds: 0,
      mirrorChangesets: false,
      changesetRefPrefix: "",
      openPullRequests: false,
      prIdentity: "author",
      requireUserIdentity: false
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
      mode: "push",
      webhookSecret: "",
      pollIntervalSeconds: 0,
      mirrorChangesets: true,
      changesetRefPrefix: "ci/cs-",
      openPullRequests: false,
      prIdentity: "author",
      requireUserIdentity: false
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

  it("sets up follower mode with webhook secret and poll interval", async () => {
    api.getSliceGitMirror.mockRejectedValue(new RpcError(404, { code: "not_found", message: "none" }));
    const saved = {
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      mode: "follow",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      webhookSecret: "DEPLOY_KEY",
      webhookPath: "/git/webhooks/github/acme/app",
      pollIntervalSeconds: 30,
      root: "/acme/app",
      pending: true
    };
    api.setSliceGitMirror.mockResolvedValue(saved);
    renderPanel();

    fireEvent.change(await screen.findByLabelText("Sync direction"), { target: { value: "follow" } });
    fireEvent.change(screen.getByLabelText("Repository URL"), { target: { value: "https://github.com/acme/app.git" } });
    await screen.findAllByRole("option", { name: "GITHUB_MIRROR_TOKEN" });
    fireEvent.change(screen.getByLabelText("Token secret"), { target: { value: "GITHUB_MIRROR_TOKEN" } });
    fireEvent.change(screen.getByLabelText("GitHub webhook secret (optional)"), { target: { value: "DEPLOY_KEY" } });
    fireEvent.change(screen.getByLabelText("Poll interval (seconds)"), { target: { value: "30" } });

    api.getSliceGitMirror.mockResolvedValue(saved);
    fireEvent.click(screen.getByRole("button", { name: "Start following" }));

    expect(await screen.findByText("Saved. Follower sync starts in a moment.")).toBeInTheDocument();
    expect(api.setSliceGitMirror).toHaveBeenCalledWith({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "",
      username: "",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mode: "follow",
      webhookSecret: "DEPLOY_KEY",
      pollIntervalSeconds: 30,
      mirrorChangesets: false,
      changesetRefPrefix: "",
      openPullRequests: false,
      prIdentity: "author",
      requireUserIdentity: false
    });
    expect(await screen.findByText("Sync pending")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Sync now" })).toBeInTheDocument();
  });

  it("shows why saving failed", async () => {
    api.getSliceGitMirror.mockRejectedValue(new RpcError(404, { code: "not_found", message: "none" }));
    api.setSliceGitMirror.mockRejectedValue(new Error("url: the URL must start with https://"));
    renderPanel();
    fireEvent.change(await screen.findByLabelText("Repository URL"), { target: { value: "https://x.example/a.git" } });
    fireEvent.click(screen.getByRole("button", { name: "Start mirroring" }));
    expect(await screen.findByText("url: the URL must start with https://")).toBeInTheDocument();
  });

  it("enables auto-opened GitHub pull requests and renders PR links on recent drafts", async () => {
    const existing = {
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      mode: "follow",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mirrorChangesets: true,
      openPullRequests: false,
      changesetMirrors: [
        {
          changesetId: "cs_1122334455",
          action: "push",
          ref: "refs/heads/gitslice/cs-1122334455",
          pending: false,
          lastGitSha: "abcdef1234567890",
          prNumber: 42,
          prUrl: "https://github.com/acme/app/pull/42",
          prState: "open"
        }
      ]
    };
    const updated = { ...existing, openPullRequests: true };
    api.getSliceGitMirror.mockResolvedValue(existing);
    api.setSliceGitMirror.mockResolvedValue(updated);
    renderPanel();

    const prLink = await screen.findByRole("link", { name: /PR #42 \(open\)/i });
    expect(prLink).toHaveAttribute("href", "https://github.com/acme/app/pull/42");

    const openPRCheckbox = screen.getByLabelText(/Auto-open GitHub Pull Requests/i);
    expect(openPRCheckbox).not.toBeChecked();
    fireEvent.click(openPRCheckbox);

    fireEvent.change(screen.getByLabelText("PR author identity"), { target: { value: "controller" } });
    fireEvent.click(screen.getByLabelText(/Require linked GitHub identity/i));

    api.getSliceGitMirror.mockResolvedValue({ ...updated, prIdentity: "controller", requireUserIdentity: true });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    expect(await screen.findByText("Saved. Follower sync starts in a moment.")).toBeInTheDocument();
    expect(api.setSliceGitMirror).toHaveBeenCalledWith({
      slice,
      url: "https://github.com/acme/app.git",
      branch: "main",
      username: "",
      tokenSecret: "GITHUB_MIRROR_TOKEN",
      mode: "follow",
      webhookSecret: "",
      pollIntervalSeconds: 0,
      mirrorChangesets: true,
      changesetRefPrefix: "",
      openPullRequests: true,
      prIdentity: "controller",
      requireUserIdentity: true
    });
  });
});
