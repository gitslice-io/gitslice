import type { DocSection } from "../../lib/docSections";

export type { DocSection };

export interface DocParams {
  section?: string;
}

export type DocGroupId = "get-started" | "workspaces-agents" | "delivery-security" | "reference";

export interface DocTocItem {
  depth?: 2 | 3;
  id: string;
  title: string;
}

export interface DocSectionMeta {
  description: string;
  groupId: DocGroupId;
  groupTitle: string;
  id: DocSection;
  title: string;
  toc: DocTocItem[];
}

export interface DocNavGroup {
  id: DocGroupId;
  sections: DocSectionMeta[];
  title: string;
}

export const docNavGroups: DocNavGroup[] = [
  {
    id: "get-started",
    title: "Get started",
    sections: [
      {
        id: "start",
        groupId: "get-started",
        groupTitle: "Get started",
        title: "Start Here",
        description: "Install gs, sign in, open your home slice, and land a first changeset.",
        toc: [
          { id: "try-60s", title: "Try in 60 seconds" },
          { id: "first-workflow", title: "First workflow" },
          { id: "good-to-know", title: "Good to know up front" }
        ]
      },
      {
        id: "concepts",
        groupId: "get-started",
        groupTitle: "Get started",
        title: "Concepts",
        description: "Accounts, slices, workspaces, changesets, roles, and native commits.",
        toc: [
          { id: "core-primitives", title: "Core primitives" },
          { id: "how-pieces-line-up", title: "How the pieces line up" },
          { id: "slice-config", title: "File-backed slice config" },
          { id: "submit-lifecycle", title: "Submit lifecycle" },
          { id: "stacked-changesets", title: "Stacked changeset workflow" },
          { id: "slice-roles", title: "Slice roles and approver groups" }
        ]
      },
      {
        id: "git-users",
        groupId: "get-started",
        groupTitle: "Get started",
        title: "For Git Users",
        description: "Map Git habits to Gitslice, import repos, and use slices as Go modules.",
        toc: [
          { id: "git-to-gitslice", title: "Git to Gitslice" },
          { id: "daily-workflow", title: "Familiar workflow, native submit" },
          { id: "local-hooks", title: "Local hooks (.gitslice/hooks.yaml)" },
          { id: "faq", title: "Common questions" }
        ]
      },
      {
        id: "vs-worktrees",
        groupId: "get-started",
        groupTitle: "Get started",
        title: "vs. Git",
        description:
          "How Gitslice compares to Git and git worktree for parallel agents, stacked changes, large repos, and scoped access — including when to stick with plain Git.",
        toc: [
          { id: "the-shift", title: "Why Git hurts at agent scale" },
          { id: "comparison", title: "Side-by-side comparison" },
          { id: "multi-workspace-workflow", title: "Parallel workflow" },
          { id: "benchmarks", title: "What it looks like at scale" },
          { id: "when-git-worktree", title: "When plain Git is better" },
          { id: "side-by-side", title: "Start alongside GitHub" }
        ]
      }
    ]
  },
  {
    id: "workspaces-agents",
    title: "Workspaces & agents",
    sections: [
      {
        id: "lazy",
        groupId: "workspaces-agents",
        groupTitle: "Workspaces & agents",
        title: "Lazy Workspaces",
        description: "Compare CoW checkouts vs. on-demand --lazy mounts (macOS NFSv3, Linux FUSE 3), checkpoints, rewind, and fork.",
        toc: [
          { id: "when-to-use", title: "When to use one" },
          { id: "start", title: "Start" },
          { id: "fetching", title: "How files are fetched" },
          { id: "edits", title: "Where your edits live" },
          { id: "checkpoints", title: "Checkpoints, rewind and fork" },
          { id: "requirements", title: "Requirements" },
          { id: "troubleshooting", title: "Troubleshooting" }
        ]
      },
      {
        id: "agents",
        groupId: "workspaces-agents",
        groupTitle: "Workspaces & agents",
        title: "Agents",
        description: "Agent Skill, single-use invites, capability leases, safe contributor roles, .gitslice/agent.yaml, and 17-tool MCP.",
        toc: [
          { id: "agent-skill", title: "Install the Agent Skill & Plugin" },
          { id: "agent-invites", title: "Option 1: Single-use invite" },
          { id: "agent-signup", title: "Option 2: Self-register" },
          { id: "agent-owner-provision", title: "Option 3: Provision as owner" },
          { id: "agent-runner-daemon", title: "Run a local runner daemon" },
          { id: "guardrails", title: "Keep agents safe" },
          { id: "mcp", title: "MCP server" },
          { id: "agent-harness", title: "Ancestor guides & agent.yaml" },
          { id: "agent-web-login", title: "Sign in to the web UI" }
        ]
      }
    ]
  },
  {
    id: "delivery-security",
    title: "Delivery & security",
    sections: [
      {
        id: "automations",
        groupId: "delivery-security",
        groupTitle: "Delivery & security",
        title: "Automations & CI",
        description: "Define CI checks, Dockerfile builds, sidecar services, bash containers, JS workers, webhooks, templates, and pipelines in .gitslice/automations.yaml.",
        toc: [
          { id: "how-automations-work", title: "How automations work" },
          { id: "automations-yaml", title: "Write an automations.yaml" },
          { id: "bash-containers", title: "Bash containers" },
          { id: "check-actions", title: "CI checks, builds & services" },
          { id: "worker-scripts", title: "Worker scripts" },
          { id: "reusable-templates", title: "Reusable templates" },
          { id: "official-templates", title: "Official catalog" },
          { id: "pipelines", title: "Multi-step pipelines" },
          { id: "inspect-run", title: "Inspect, rerun, and allow" },
          { id: "try-before-landing", title: "Try before landing" }
        ]
      },
      {
        id: "runners",
        groupId: "delivery-security",
        groupTitle: "Delivery & security",
        title: "Runners",
        description: "Run the Gitslice runner daemon for instant local push events (--events-only) and optional containerized CI checks and targeted runs_on jobs.",
        toc: [
          { id: "runner-daemon", title: "The runner daemon" },
          { id: "how-runners-work", title: "How CI execution works" },
          { id: "install-runner", title: "Install and start a runner" },
          { id: "pools-and-exposure", title: "Account pools, failover & exposure" },
          { id: "runs-on-targeting", title: "Labels & runs_on targeting" },
          { id: "standby-doorbell", title: "Idle standby & wake signals" }
        ]
      },
      {
        id: "secrets",
        groupId: "delivery-security",
        groupTitle: "Delivery & security",
        title: "Secrets",
        description: "Encrypted folder-scoped secrets for checks, automations, mirrors, and local env files.",
        toc: [
          { id: "how-secrets-work", title: "How secrets work" },
          { id: "manage-secrets", title: "Add and manage secrets" },
          { id: "slice-secrets", title: "One slice at a time" },
          { id: "access-model", title: "Who can see what" },
          { id: "local-env", title: "Fill a local env file" }
        ]
      },
      {
        id: "mirrors",
        groupId: "delivery-security",
        groupTitle: "Delivery & security",
        title: "Git Mirrors",
        description: "Automatically push a slice to GitHub or follow GitHub main as source of truth.",
        toc: [
          { id: "adoption-modes", title: "Four GitHub adoption modes" },
          { id: "setup", title: "Set up a mirror" },
          { id: "github-token", title: "Create a GitHub token" },
          { id: "what-is-pushed", title: "What is pushed" },
          { id: "when-it-pushes", title: "When it pushes" },
          { id: "follower-mode", title: "Follower mode" },
          { id: "pr-identity", title: "Per-user PR identity" },
          { id: "no-force-push", title: "It never force-pushes" },
          { id: "token-rotation", title: "When the token expires" },
          { id: "security", title: "Security" },
          { id: "limitations", title: "Current limitations" },
          { id: "example", title: "Example: Gitslice itself" }
        ]
      }
    ]
  },
  {
    id: "reference",
    title: "Reference",
    sections: [
      {
        id: "config",
        groupId: "reference",
        groupTitle: "Reference",
        title: "Config Reference",
        description: "Auto-generated YAML schema reference for all .gitslice/*.yaml repository config files.",
        toc: [
          { id: "overview", title: "Overview & shared rules" },
          { id: "validate", title: "Validate locally & in CI" },
          { id: "agent", title: ".gitslice/agent.yaml" },
          { id: "automations", title: ".gitslice/automations.yaml" },
          { id: "hooks", title: ".gitslice/hooks.yaml" },
          { id: "merge", title: ".gitslice/merge.yaml" },
          { id: "owners", title: ".gitslice/owners.yaml" },
          { id: "slice", title: ".gitslice/slices/<slice>.yaml" }
        ]
      },
      {
        id: "cli",
        groupId: "reference",
        groupTitle: "Reference",
        title: "CLI Reference",
        description: "Install options, global flags, and a complete command lookup for daily gs work.",
        toc: [
          { id: "install", title: "Install the gs CLI" },
          { id: "global-flags", title: "Global flags" },
          { id: "auth", title: "Auth & accounts" },
          { id: "setup", title: "Setup & troubleshooting" },
          { id: "workspace", title: "Workspace & lazy mounts" },
          { id: "changesets", title: "Changesets & stacks" },
          { id: "history", title: "History, browse & files" },
          { id: "checks", title: "Folder policy & CI checks" },
          { id: "slices", title: "Slices" },
          { id: "secrets", title: "Secrets" },
          { id: "automations", title: "Automations" },
          { id: "mirrors", title: "Git mirrors" },
          { id: "agents", title: "Agents & MCP" },
          { id: "runners", title: "Runners" }
        ]
      }
    ]
  }
];

export const docSections: DocSectionMeta[] = docNavGroups.flatMap((group) => group.sections);

export function getDocSectionMeta(section: DocSection): DocSectionMeta {
  return docSections.find((item) => item.id === section) ?? docSections[0];
}

export function getAdjacentDocSections(section: DocSection): {
  next?: DocSectionMeta;
  prev?: DocSectionMeta;
} {
  const index = docSections.findIndex((item) => item.id === section);
  if (index === -1) {
    return {};
  }
  return {
    prev: index > 0 ? docSections[index - 1] : undefined,
    next: index < docSections.length - 1 ? docSections[index + 1] : undefined
  };
}

export function docPath(section: DocSection) {
  return section === "start" ? "/doc" : `/doc/${section}`;
}

export function normalizeSection(value: string | undefined): DocSection {
  if (value === "triggers" || value === "checks") {
    return "automations";
  }
  if (
    value === "concepts" ||
    value === "agents" ||
    value === "lazy" ||
    value === "automations" ||
    value === "runners" ||
    value === "secrets" ||
    value === "mirrors" ||
    value === "git-users" ||
    value === "vs-worktrees" ||
    value === "config" ||
    value === "cli"
  ) {
    return value;
  }
  return "start";
}
