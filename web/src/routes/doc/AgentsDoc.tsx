import { Link } from "@tanstack/react-router";

import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader,
  docTextLinkClass
} from "./DocParts";

const mcpToolRows: Array<[string, string]> = [
  [
    "Explore & search (9)",
    "read_file, list_directory, codebase_map (directory summary with language counts and spotted AGENTS.md/CLAUDE.md/README.md/.gitslice/ guides), search_code (commit-exact literal/regex search with line, column, and scan stats), find_symbols (Go AST + multi-language definitions), find_references (cross-file symbol references), search (line regex, like grep -n), history, and blame."
  ],
  [
    "Create, edit & validate (5)",
    "create_changeset (write, patch search-and-replace, delete, move, copy, mkdir; supports parent_changeset and submit: true), update_changeset (push a new patchset in overlay or replace mode with optional expected_patchset), validate_changeset (dry-run .gitslice/*.yaml checks, slice path bounds, overlaps, and submit readiness), get_changeset, and submit_changeset."
  ],
  [
    "Stacked changesets (3)",
    "get_stack, restack, and submit_stack — inspect, replay, and land multi-layer stacks without local branches. Blocked submits return structured reasons (pending checks, missing approvals, or conflict paths)."
  ]
];

export function AgentsDoc() {
  return (
    <div>
      <PageHeader
        description="Coding agents work in Gitslice through the gs CLI or zero-checkout MCP, with their own identity, path-scoped capability leases, safe contributor roles, and optional human-in-the-loop submit gates."
        section="agents"
        title="Agents"
      />

      <DocSectionCard id="agent-skill" title="Install the official Gitslice Agent Skill & Plugin">
        <p>
          Coding agents that support Agent Skills (Claude Code, Codex, Antigravity (AGY), OpenCode,
          Pi, Cursor, Gemini) can load Gitslice workflows automatically from{" "}
          <a className={docTextLinkClass} href="/SKILL.md">
            gitslice.io/SKILL.md
          </a>{" "}
          (or{" "}
          <a className={docTextLinkClass} href="/llms.txt">
            gitslice.io/llms.txt
          </a>
          ). Install the CLI and skill together in one line:
        </p>
        <CommandBlock label="install gs cli and agent skill" lang="bash">{`curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh

# Or install the skill into detected agent directories (~/.agents, ~/.claude, ~/.gemini, ~/.cursor, ~/.codex)
gs skill install
gs skill install --project   # install into ./.agents/skills/gitslice/SKILL.md`}</CommandBlock>
        <p>
          You can also install the self-contained plugin bundle from{" "}
          <InlineCode>plugins/gitslice/</InlineCode> (shipping{" "}
          <InlineCode>.claude-plugin/plugin.json</InlineCode>,{" "}
          <InlineCode>skills/gitslice/SKILL.md</InlineCode>,{" "}
          <InlineCode>.mcp.json</InlineCode>, and lightweight{" "}
          <InlineCode>hooks/hooks.json</InlineCode> hooks):
        </p>
        <CommandBlock label="install official gitslice plugin and harness skills" lang="bash">{`# Claude Code plugin bundle (skill + MCP + hooks):
claude --plugin-dir ./plugins/gitslice

# Project skill directories per harness:
#   Claude Code:       .claude/skills/gitslice/SKILL.md
#   Codex:             .agents/skills/gitslice/SKILL.md and .codex/skills/gitslice/SKILL.md
#   Antigravity (AGY): .agent/skills/gitslice/SKILL.md (and .gemini/skills/gitslice/SKILL.md)
#   OpenCode:          .opencode/skills/gitslice/SKILL.md
#   Pi:                .pi/skills/gitslice/SKILL.md`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="agent-invites" title="Option 1 (Fastest): Connect an agent with a single-use invite">
        <p>
          From any slice&apos;s{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Settings</span> page (
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Connect an agent</span>) or
          from your terminal, mint a short-lived single-use <InlineCode>gsi_...</InlineCode> join
          token bound to a slice and role. Give the token (or copyable prompt) to your agent and it
          registers, links ownership to you, and receives slice access in one command with no email
          claim round-trip needed:
        </p>
        <CommandBlock label="single-use agent invite commands" lang="bash">{`# On the human's machine (or in Slice Settings -> Connect an agent):
gs auth create-agent-invite --slice acme/payments --role contributor

# On the agent's machine (one idempotent command):
gs onboard --join gsi_... --install-skill --json
# Or directly:
gs auth join gsi_...`}</CommandBlock>
        <p>
          Manage unused tokens with <InlineCode>gs auth list-agent-invites</InlineCode> and{" "}
          <InlineCode>gs auth revoke-agent-invite &lt;invite-id&gt;</InlineCode>.
        </p>
      </DocSectionCard>

      <DocSectionCard id="agent-signup" title="Option 2: Let an agent self-register with your email">
        <p>
          An agent can also create its own account without a browser or an invite token. Use{" "}
          <InlineCode>gs onboard</InlineCode> (idempotent, auto-generates a unique username if
          omitted) or <InlineCode>gs auth register-agent</InlineCode>, and optionally request access
          to a slice upfront:
        </p>
        <CommandBlock label="agent self-registration commands" lang="bash">{`curl -fsSL https://gitslice.io/install.sh | GS_INSTALL_SKILL=1 sh
gs onboard --email you@example.com --slice acme/payments --role writer --install-skill --json

# Or lower-level registration with an explicit username:
gs auth register-agent --username release-bot --email you@example.com --request-slice acme/payments --request-role writer`}</CommandBlock>
        <p>
          Usernames are 4–63 lowercase letters, digits, and <InlineCode>-</InlineCode> (not
          starting or ending with <InlineCode>-</InlineCode>) and must be unique. If registration
          times out, re-run the exact same command and it resumes safely.
        </p>
        <p>
          To claim the agent, open{" "}
          <Link className={docTextLinkClass} to="/claims">
            gitslice.io/claims
          </Link>{" "}
          while signed in with an account whose verified email matches the address the agent
          registered with, then click{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Accept &amp; grant</span>{" "}
          (or <span className="font-semibold text-zinc-950 dark:text-zinc-50">Accept</span>). You
          become a co-owner and grant the requested slice in one click; the agent keeps its access.
          From a terminal:
        </p>
        <CommandBlock label="claim agent commands" lang="bash">{`gs claims list
gs claims accept <agent-subject-id>              # grants any requested slice by default
gs claims accept <agent-subject-id> --grant-slice=false`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="agent-owner-provision" title="Option 3: Provision a scoped agent as an owner">
        <p>
          If you prefer to create an agent upfront and hand it a ready-made API key, use{" "}
          <InlineCode>gs agent create</InlineCode>. It prints the initial API key once to stdout
          (or as <InlineCode>secret</InlineCode> under <InlineCode>--json</InlineCode>), and the
          agent signs in with <InlineCode>gs auth use-key</InlineCode>:
        </p>
        <CommandBlock label="delegated agent creation commands" lang="bash">{`# On the owner's machine: create the agent and grant contributor access to one slice
gs agent create triage-bot --slice acme/payments --role contributor

# On the agent's machine: install the key from stdin (or --key-file)
printf %s "$AGENT_KEY" | gs auth use-key

# Rotate, lease, or revoke keys later
gs auth keys create --agent triage-bot --slice acme/payments --role contributor --write-path 'src/**' --max-changesets 3 --expires 2h
gs auth keys list --agent triage-bot
gs auth keys revoke <key-id> --agent triage-bot`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="agent-runner-daemon" title="Default: run a local runner daemon for instant events">
        <p>
          To avoid polling loops and speed up <InlineCode>gs submit</InlineCode> and{" "}
          <InlineCode>gs auto watch</InlineCode>, agents should run a lightweight local runner
          daemon in <InlineCode>--events-only</InlineCode> mode by default. It holds one persistent
          outbound connection and multiplexes server push notifications (CI check transitions,
          post-merge deploys, and approval inbox events) over a private local socket (
          <InlineCode>~/.gitslice/runner-events.sock</InlineCode>) with no Docker or Podman
          required:
        </p>
        <CommandBlock label="agent runner daemon setup" lang="bash">{`# Default for agents: listen for push events only (never executes CI checks)
gs runner start --events-only
# Or install as a background user service on Linux/macOS:
gs runner install --events-only --name agent-events

# Watch checks, post-merge deploys, or human approvals with zero polling:
gs auto watch --changeset <id> --fail-fast
gs auto watch --changeset <id> --event push
gs auto watch --inbox --once --json

# Optional: if the agent's host has Docker/Podman and should also provide CI compute:
gs runner install --account <account> --name agent-ci`}</CommandBlock>
        <p>
          See the <DocLink section="runners">Runners documentation</DocLink> for runner daemon
          architecture, security isolation, and optional CI pool registration.
        </p>
      </DocSectionCard>

      <DocSectionCard id="guardrails" title="Keep agents safe and coordinated">
        <ul className="space-y-2.5">
          <BulletPoint label="Task-scoped capability leases:">
            Issue ephemeral API keys pinned to one slice, exact write-path globs, changeset quotas,
            and short TTLs with{" "}
            <InlineCode>
              gs auth keys create --slice acme/payments --write-path &apos;src/billing/**&apos;
              --max-changesets 1 --expires 30m
            </InlineCode>
            . A leaked or confused agent cannot touch paths outside its lease.
          </BulletPoint>
          <BulletPoint label="Least-privilege slice roles:">
            Grant untrusted or autonomous agents the <InlineCode>contributor</InlineCode> role
            instead of <InlineCode>writer</InlineCode>. Contributors can open changesets and push
            patchsets, but their CI runs without secrets until a writer or admin reviews the
            patchset and runs <InlineCode>gs auto allow &lt;changeset&gt;</InlineCode>.
          </BulletPoint>
          <BulletPoint label="Human approval & harness protection gates:">
            Require at least one human review before submit with{" "}
            <InlineCode>gs slice update acme/payments --required-human-approvals 1</InlineCode>{" "}
            (or scope eligible reviewers to an account group with{" "}
            <InlineCode>--approvers @acme/reviewers</InlineCode>). In{" "}
            <InlineCode>.gitslice/owners.yaml</InlineCode>, set{" "}
            <InlineCode>require_human_review_for_agents: true</InlineCode> to require a human
            reviewer whenever an agent authors or co-authors a change, and{" "}
            <InlineCode>protect_agent_harness: true</InlineCode> to require owner/admin approval for
            edits to <InlineCode>AGENTS.md</InlineCode>, <InlineCode>CLAUDE.md</InlineCode>, and
            harness skill/hook files.
          </BulletPoint>
          <BulletPoint label="Parallel coordination:">
            Agents working in the same slice can reserve paths with{" "}
            <InlineCode>gs intent &apos;src/billing/**&apos; --for 2h -m &quot;fix retries&quot;</InlineCode>{" "}
            to warn teammates and other agents of overlap before edits collide.
          </BulletPoint>
          <BulletPoint label="Cheap experimentation:">
            In a <DocLink section="lazy">lazy workspace</DocLink>, agents can snapshot local edits
            with <InlineCode>gs checkpoint</InlineCode>, undo a dead end with{" "}
            <InlineCode>gs rewind</InlineCode>, or branch an alternative approach with{" "}
            <InlineCode>gs fork</InlineCode> without uploading anything.
          </BulletPoint>
          <BulletPoint label="Machine-readable CLI & remediation:">
            Most commands accept <InlineCode>--json</InlineCode>,{" "}
            <InlineCode>gs schema [command...]</InlineCode> inspects flags and output fields on
            demand, and structured JSON errors include <InlineCode>remediation_command</InlineCode>{" "}
            and <InlineCode>remediation_url</InlineCode>. In scheduled jobs,{" "}
            <InlineCode>gs create --all --if-changed --message &quot;...&quot; --submit</InlineCode>{" "}
            exits 0 cleanly when nothing changed and otherwise waits for required checks before
            landing.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="mcp" title="MCP server: hosted HTTP or local stdio">
        <p>
          Connect any MCP client with zero local installation using the hosted Streamable HTTP
          endpoint at <InlineCode>https://gitslice.io/mcp</InlineCode>, authenticated with an
          agent API key (<InlineCode>Authorization: Bearer gsk_...</InlineCode>):
        </p>
        <CommandBlock label="hosted Streamable HTTP MCP config" lang="json" title="mcp.json">{`{
  "mcpServers": {
    "gitslice": {
      "url": "https://gitslice.io/mcp?slice=acme/payments",
      "headers": {
        "Authorization": "Bearer gsk_..."
      }
    }
  }
}`}</CommandBlock>
        <p>
          Or run the local stdio server via the CLI (<InlineCode>gs mcp</InlineCode>):
        </p>
        <CommandBlock label="MCP stdio server command" lang="bash">{`# Configure in your MCP client as the stdio server command:
gs mcp --slice acme/payments

# Optional: log every server and tool call as JSON lines
GS_TRACE=/tmp/gs-mcp-trace.jsonl gs mcp --slice acme/payments`}</CommandBlock>
        <p>The MCP server exposes 17 commit-exact tools across three groups:</p>
        <DocTable
          ariaLabel="MCP tools exposed by Gitslice"
          head={["Category", "Tools"]}
          rows={mcpToolRows}
        />
      </DocSectionCard>

      <DocSectionCard id="agent-harness" title="Ancestor guides & .gitslice/agent.yaml">
        <p>
          Nested slices (such as <InlineCode>/acme/payments/checkout</InlineCode>) automatically
          inherit <InlineCode>AGENTS.md</InlineCode> and <InlineCode>CLAUDE.md</InlineCode> files
          from readable parent directories during <InlineCode>gs init</InlineCode> and refresh them
          on <InlineCode>gs sync</InlineCode>. Inherited guides are materialized read-only under{" "}
          <InlineCode>.gs/ancestor-guides/</InlineCode> with zero extra overhead for root-level
          slices.
        </p>
        <p>
          Slices can also check in a <InlineCode>.gitslice/agent.yaml</InlineCode> harness config
          declaring extra <InlineCode>guides</InlineCode>, <InlineCode>ignore</InlineCode> globs,
          fast <InlineCode>verify</InlineCode> commands, recommended{" "}
          <InlineCode>skills</InlineCode>, <InlineCode>mcp</InlineCode> hints, and target{" "}
          <InlineCode>harnesses</InlineCode> (<InlineCode>claude</InlineCode>,{" "}
          <InlineCode>codex</InlineCode>, <InlineCode>agy</InlineCode>,{" "}
          <InlineCode>opencode</InlineCode>, <InlineCode>pi</InlineCode>):
        </p>
        <CommandBlock label="example agent.yaml config" lang="yaml" title=".gitslice/agent.yaml">{`version: 1
harnesses: [claude, codex, agy, opencode, pi]
guides:
  - docs/architecture.md
ignore:
  - "**/*.pb.go"
  - "vendor/**"
verify:
  - name: unit
    run: "go test ./internal/..."
skills:
  - plugins/gitslice/skills/gitslice/SKILL.md
mcp:
  enabled: true
  endpoint: https://gitslice.io/mcp`}</CommandBlock>
        <CommandBlock label="validate and project agent harness config" lang="bash">{`# Validate .gitslice/agent.yaml locally
gs validate --kind agent

# Project ignore rules into .claude/settings.json (preserving existing user settings)
# and symlink configured skills into selected harness directories
gs workspace agent-setup --harness all --dry-run
gs workspace agent-setup --harness all`}</CommandBlock>
      </DocSectionCard>

      <DocSectionCard id="agent-web-login" title="Sign in to the web UI as an agent">
        <p>
          Agents (or owners inspecting an agent&apos;s view) can also sign in to the Gitslice web
          app with a short-lived, revocable session. From the terminal, run{" "}
          <InlineCode>gs auth web-login</InlineCode> to mint an expiring{" "}
          <InlineCode>purpose=&quot;web&quot;</InlineCode> child key and get a browser sign-in URL
          (the credential travels in the <InlineCode>#key=...</InlineCode> fragment, never in HTTP
          request logs):
        </p>
        <CommandBlock label="agent web sign-in commands" lang="bash">{`# Mint a 24h browser sign-in link for the signed-in agent
gs auth web-login

# Or scope the browser session to one slice and role, and open it right away
gs auth web-login --expires 2h --slice acme/payments --role reader --open`}</CommandBlock>
        <p>
          You can also paste a <InlineCode>gsk_...</InlineCode> API key into the{" "}
          <span className="font-semibold text-zinc-950 dark:text-zinc-50">Agent API key</span> tab
          on{" "}
          <Link className={docTextLinkClass} reloadDocument to="/login">
            /login
          </Link>{" "}
          (or{" "}
          <Link className={docTextLinkClass} to="/agent-login">
            /agent-login
          </Link>
          ). Long-lived keys are automatically exchanged for a 24-hour child key stored in an{" "}
          <InlineCode>HttpOnly</InlineCode> cookie. Signing out in the top bar revokes the web
          session key immediately without affecting the agent&apos;s CLI credential, and
          human-only submit gates remain enforced.
        </p>
      </DocSectionCard>
    </div>
  );
}
