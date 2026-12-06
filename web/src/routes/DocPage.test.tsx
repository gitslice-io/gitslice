import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { docNavGroups, docSections } from "./doc/docData";
import { DocPage } from "./DocPage";

const params = vi.hoisted(() => ({ current: {} as { section?: string } }));

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    hash,
    params: _linkParams,
    reloadDocument: _reloadDocument,
    to,
    ...rest
  }: {
    children: ReactNode;
    hash?: string;
    params?: Record<string, string>;
    reloadDocument?: boolean;
    to?: string;
  } & Record<string, unknown>) => (
    <a {...rest} href={hash ? `${to ?? ""}#${hash}` : (to ?? "#")}>
      {children}
    </a>
  ),
  useParams: () => params.current
}));

describe("DocPage", () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("renders Start Here with grouped sidebar hierarchy, breadcrumb, TOC, and syntax-highlighted copyable code", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText }
    });

    params.current = {};
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Start Here" })).toBeInTheDocument();
    expect(
      screen.getByRole("heading", { level: 2, name: "Try in 60 seconds: Linux kernel lazy workspace" })
    ).toBeInTheDocument();
    expect(screen.getByText(/gs init --lazy sandbox\/linux ~\/linux-demo/)).toBeInTheDocument();
    expect(screen.getByText(/gs init <you>\/home ~\/work\/home/)).toBeInTheDocument();

    // Grouped sidebar hierarchy
    const sidebar = screen.getByRole("navigation", { name: "Documentation sidebar" });
    for (const group of docNavGroups) {
      expect(within(sidebar).getByText(group.title)).toBeInTheDocument();
    }

    // Breadcrumb reflects hierarchy
    const breadcrumb = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(breadcrumb).getByText("Docs")).toBeInTheDocument();
    expect(within(breadcrumb).getByText("Get started")).toBeInTheDocument();

    // Pagination leads to Concepts next
    const pager = screen.getByRole("navigation", { name: "Documentation pagination" });
    expect(within(pager).getByRole("link", { name: /Concepts/ })).toHaveAttribute(
      "href",
      "/doc/concepts"
    );

    // Wait for Shiki syntax highlighting to populate token spans
    await waitFor(() => {
      const highlightedLines = document.querySelectorAll(".doc-code pre code .line");
      expect(highlightedLines.length).toBeGreaterThan(0);
    });

    // Copy still produces exact raw command text after Shiki highlighting
    const copyBtn = screen.getByRole("button", { name: "Copy install commands" });
    fireEvent.click(copyBtn);

    await waitFor(() => {
      expect(writeText).toHaveBeenCalledWith(
        "curl -fsSL https://gitslice.io/install.sh | sh\ngs version"
      );
    });
    await waitFor(() => {
      expect(copyBtn).toHaveAttribute("data-copied", "");
    });
  });

  it("documents core concepts, slice roles, and advisory path intents", async () => {
    params.current = { section: "concepts" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Concepts" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "File-backed slice configuration" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Slice roles and approver groups" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "contributor" })).toBeInTheDocument();
    expect(screen.getByText(/gs intent/)).toBeInTheDocument();
  });

  it("documents Agents: self-signup, delegated creation with --agent revoke, web sign-in, capability leases, and all 17 MCP tools", async () => {
    params.current = { section: "agents" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Agents" })).toBeInTheDocument();
    expect(screen.getByText(/gs auth register-agent --username release-bot/)).toBeInTheDocument();
    expect(screen.getByText(/gs agent create triage-bot --slice acme\/payments --role contributor/)).toBeInTheDocument();
    expect(screen.getByText(/gs auth keys revoke <key-id> --agent triage-bot/)).toBeInTheDocument();
    expect(screen.getByText(/gs auth web-login --expires 2h --slice acme\/payments --role reader --open/)).toBeInTheDocument();
    expect(screen.getByText(/gs mcp --slice acme\/payments/)).toBeInTheDocument();
    expect(screen.getByText(/17 commit-exact tools/)).toBeInTheDocument();
    expect(screen.getByText(/find_references/)).toBeInTheDocument();
    expect(screen.getByText(/get_stack, restack, and submit_stack/)).toBeInTheDocument();
    expect(screen.getByText(/gs auto allow <changeset>/)).toBeInTheDocument();
  });

  it("documents Git mirrors: setup, updated Settings panel names, token, retries and recovery", async () => {
    params.current = { section: "mirrors" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Git Mirrors" })).toBeInTheDocument();
    expect(screen.getByText(/gs slice mirror set acme\/app --url https:\/\/github.com\/acme\/app.git/)).toBeInTheDocument();
    expect(screen.getAllByText("/<account>/.gitslice/slices/<slice>.yaml").length).toBeGreaterThan(0);
    expect(screen.getByText("Configuration")).toBeInTheDocument();
    expect(
      screen.getByText("https://gitslice.io/git/webhooks/github/<account>/<slice>")
    ).toHaveClass("[overflow-wrap:anywhere]");
    expect(screen.getByRole("heading", { level: 2, name: "It never force-pushes" })).toBeInTheDocument();
    expect(screen.getByText(/after 1 minute,\s+5 minutes, 30 minutes/)).toBeInTheDocument();
  });

  it("documents secrets: scope, masking, access including contributors, and local env files", async () => {
    params.current = { section: "secrets" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Secrets" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "Account owners and admins" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "Slice contributors" })).toBeInTheDocument();
    expect(screen.getByText(/gs secret env env.prod.template/)).toBeInTheDocument();
    expect(screen.getByText(/gitslice-secret:CLOUDFLARE_API_TOKEN/)).toBeInTheDocument();
  });

  it("aliases /doc/checks to Automations & CI and covers unified CI checks, defaults, secrets, and gs auto commands", async () => {
    params.current = { section: "checks" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Automations & CI" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "CI checks, Dockerfile builds & services" })).toBeInTheDocument();
    expect(screen.getAllByText("Secrets").length).toBeGreaterThan(0);
    expect(screen.getAllByText(/gs auto allow \[changeset\]/).length).toBeGreaterThan(0);
    expect(screen.getByText(/not valid under/i)).toBeInTheDocument();
  });

  it("documents Runners: runner daemon modes, gs runner install, pools, labels, runs_on targeting, and doorbell standby", async () => {
    params.current = { section: "runners" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Runners" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "The runner daemon: how it works" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Install and start a runner" })).toBeInTheDocument();
    expect(screen.getAllByText(/gs runner start --events-only/).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/gs runner install --account <account> --name my-runner/).length).toBeGreaterThan(0);
    expect(screen.getByText(/gs runner label <runner-id> ci linux prod-vm/)).toBeInTheDocument();
    expect(screen.getByText(/GITSLICE_RUNNER_DETACH_AFTER=0/)).toBeInTheDocument();
  });

  it("documents automations: all 5 action types, collapse-queued, wait_for_callback, bash containers, and signatures", async () => {
    params.current = { section: "automations" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Automations & CI" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "reveal" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "egress" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "required" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "defaults / services" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "CI checks, Dockerfile builds & services" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "gs.revealSecret(name)" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "gs.runToken()" })).toBeInTheDocument();
    expect(screen.getAllByText(/sha256=<hex>/).length).toBeGreaterThan(0);
    expect(screen.getByText(/Bash automations on Cloudflare Containers/)).toBeInTheDocument();
    expect(screen.getAllByText(/collapse-queued/).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/wait_for_callback: true/).length).toBeGreaterThan(0);
  });

  it("documents Git migration, sync, and Go modules for Git users", async () => {
    params.current = { section: "git-users" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "For Git Users" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "How do I import an existing Git repository?" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Can I use a slice as a Go module?" })).toBeInTheDocument();
  });

  it("lists accurate global flags (without --server) and setup, sync, MCP, intent, and create --submit in the CLI reference", async () => {
    params.current = { section: "cli" };
    render(<DocPage />);
    expect(await screen.findByText("gs doctor [account/slice]")).toBeInTheDocument();
    expect(screen.queryByText("brew install gitslice-io/tap/gitslice")).not.toBeInTheDocument();
    expect(screen.queryByRole("cell", { name: "--server <host:port>" })).not.toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "--template <tmpl>" })).toBeInTheDocument();
    expect(screen.getByText('gs feedback "<message>" --category bug|idea|docs')).toBeInTheDocument();
    expect(screen.getByText("gs completion bash|zsh|fish|powershell")).toBeInTheDocument();
    expect(screen.getByText("gs validate [path...]")).toBeInTheDocument();
    expect(screen.getByText("gs create --all --message <title> --submit")).toBeInTheDocument();
    expect(screen.getByText("gs reorder <cs1> <cs2> [cs3...]")).toBeInTheDocument();
    expect(screen.getByText("gs restack [--continue]")).toBeInTheDocument();
    expect(screen.getByText("gs sync")).toBeInTheDocument();
    expect(screen.getByText("gs mcp [--slice <account>/<slice>]")).toBeInTheDocument();
    expect(screen.getByText("gs intent <glob> --for 2h -m <note>")).toBeInTheDocument();
  });

  it("documents lazy workspaces: fetching, edits, checkpoints, --yes discard, and requirements", async () => {
    params.current = { section: "lazy" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Lazy Workspaces" })).toBeInTheDocument();
    for (const name of ["How files are fetched", "Where your edits live", "Checkpoints, rewind and fork", "Requirements"]) {
      expect(screen.getByRole("heading", { level: 2, name })).toBeInTheDocument();
    }
    expect(screen.getByText("GS_READAHEAD=off")).toBeInTheDocument();
    expect(screen.getByText(/gs mount discard <dir> --yes/)).toBeInTheDocument();
    expect(screen.getByText(/gs fork 3 ~\/work\/payments-b/)).toBeInTheDocument();
  });

  it("lists the checkpoint commands in the CLI reference", async () => {
    params.current = { section: "cli" };
    render(<DocPage />);
    expect(await screen.findByText("gs checkpoint [-m <message>]")).toBeInTheDocument();
    expect(screen.getByText("gs rewind [checkpoint]")).toBeInTheDocument();
    expect(screen.getByText("gs fork <checkpoint> <dir>")).toBeInTheDocument();
  });

  it("renders the proto-generated Config Reference for all .gitslice/*.yaml files without internal proto fields", async () => {
    params.current = { section: "config" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Config Reference" })).toBeInTheDocument();
    for (const heading of [
      ".gitslice/agent.yaml",
      ".gitslice/automations.yaml",
      ".gitslice/hooks.yaml",
      ".gitslice/merge.yaml",
      ".gitslice/owners.yaml",
      ".gitslice/slices/<slice>.yaml"
    ]) {
      expect(screen.getByRole("heading", { level: 2, name: heading })).toBeInTheDocument();
    }
    expect(screen.getByText("proto/config/v1/automations.proto")).toBeInTheDocument();
    expect(screen.getAllByText("AutomationDefaults").length).toBeGreaterThan(0);
    expect(screen.getByText("regenerate:<check>")).toBeInTheDocument();
    expect(screen.queryByText("timeout_ms")).not.toBeInTheDocument();
    expect(screen.queryByText("timeout_explicit")).not.toBeInTheDocument();
    expect(screen.queryByText("has_default")).not.toBeInTheDocument();
    expect(screen.queryByText("secret_bindings")).not.toBeInTheDocument();
  });

  it(
    "matches every right-rail TOC entry to an existing section element ID on every doc page",
    async () => {
      for (const meta of docSections) {
        cleanup();
        params.current = { section: meta.id };
        render(<DocPage />);
        expect(await screen.findByRole("heading", { level: 1, name: meta.title })).toBeInTheDocument();

        const tocNav = screen.getByRole("navigation", { name: "On this page" });
        for (const item of meta.toc) {
          const link = within(tocNav).getByRole("link", { name: item.title });
          expect(link).toHaveAttribute("href", `#${item.id}`);
          const target = document.getElementById(item.id);
          expect(target, `missing #${item.id} on ${meta.id}`).not.toBeNull();
          expect(target).toHaveAttribute("tabindex", "-1");
        }
      }
    },
    15_000
  );

  it("scrolls the active section pill into view when the mobile nav overflows horizontally", async () => {
    let rafCallback: FrameRequestCallback | null = null;
    vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafCallback = cb;
      return 1;
    });
    vi.spyOn(window, "cancelAnimationFrame").mockImplementation(() => {});

    params.current = { section: "cli" };
    render(<DocPage />);
    const nav = screen.getByRole("navigation", { name: "Documentation sections" });
    const cliLink = nav.querySelector<HTMLElement>('[data-doc-active="true"]');
    expect(cliLink).not.toBeNull();

    Object.defineProperty(nav, "scrollWidth", { configurable: true, value: 1200 });
    Object.defineProperty(nav, "clientWidth", { configurable: true, value: 360 });
    nav.scrollLeft = 0;
    nav.getBoundingClientRect = () =>
      ({ left: 0, width: 360, top: 0, right: 360, bottom: 40, height: 40, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    cliLink!.getBoundingClientRect = () =>
      ({ left: 1000, width: 120, top: 0, right: 1120, bottom: 40, height: 40, x: 1000, y: 0, toJSON: () => ({}) }) as DOMRect;

    expect(rafCallback).not.toBeNull();
    rafCallback!(0);
    // Centers the 120px pill inside the 360px strip: 1000 - (360 - 120) / 2 = 880.
    expect(nav.scrollLeft).toBe(880);
  });

  it("documents Gitslice vs. Git with benchmarks, honest trade-offs, and zero-migration GitHub adoption", async () => {
    params.current = { section: "vs-worktrees" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "vs. Git" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Why Git hurts at agent scale" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Side-by-side comparison" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "What it looks like at scale" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "When plain Git is better" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2, name: "Start alongside GitHub" })).toBeInTheDocument();
    expect(screen.getByText(/238\.93 GiB/)).toBeInTheDocument();
    expect(screen.getByText(/kext-less local NFSv3 on macOS/)).toBeInTheDocument();
    const tryCode = Array.from(document.querySelectorAll("code")).find((el) =>
      el.textContent?.includes("--mode follow --open-prs")
    );
    expect(tryCode).toBeDefined();
  });

  it("documents CoW vs. lazy modes, --lazy-tree, and macOS kext-less NFSv3 default", async () => {
    params.current = { section: "lazy" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Lazy Workspaces" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "gs init (CoW checkout)" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: "gs init --lazy --lazy-tree" })).toBeInTheDocument();
    expect(screen.getAllByText(/kext-less local NFSv3 loopback/).length).toBeGreaterThan(0);
  });

  it("documents all 7 merge.yaml strategies in Concepts", async () => {
    params.current = { section: "concepts" };
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Concepts" })).toBeInTheDocument();
    for (const strategy of ["ast (default)", "line", "union", "newest", "recheck", "regenerate", "fail"]) {
      expect(screen.getByRole("cell", { name: strategy })).toBeInTheDocument();
    }
  });

  it("filters docs pages, CLI commands, and config keys from the sidebar search box", async () => {
    params.current = {};
    render(<DocPage />);
    expect(await screen.findByRole("heading", { level: 1, name: "Start Here" })).toBeInTheDocument();

    const searchInput = screen.getByLabelText("Filter documentation");
    fireEvent.focus(searchInput);
    fireEvent.change(searchInput, { target: { value: "gs search" } });

    await waitFor(() => {
      const cliLink = screen.getByRole("link", { name: /gs search <query>/ });
      expect(cliLink).toHaveAttribute("href", "/doc/cli#history");
    });

    fireEvent.keyDown(searchInput, { key: "Escape" });
    expect(searchInput).toHaveValue("");
  });
});
