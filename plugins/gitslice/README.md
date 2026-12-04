# Official Gitslice Agent Plugin

This directory is the official, self-contained Gitslice agent plugin bundle for
coding agents. It ships:

- **`.claude-plugin/plugin.json`** — Claude Code plugin manifest.
- **`skills/gitslice/SKILL.md`** — Canonical Gitslice workflow skill (slices,
  stacked changesets, ancestor guides, `.gitslice/hooks.yaml`,
  `.gitslice/agent.yaml`, and MCP).
- **`.mcp.json`** — Pre-wired local stdio MCP server (`gs mcp`).
- **`hooks/hooks.json`** — Lightweight Claude Code lifecycle hooks that surface
  `gs context`, inherited `.gs/ancestor-guides/`, `gs hooks status`, and
  offline `gs status --local` inside Gitslice workspaces (instant no-op
  elsewhere).

## Prerequisites

Install the `gs` CLI (checksum-verified, no Go toolchain required):

```sh
curl -fsSL https://gitslice.io/install.sh | sh
```

## Installing Across Coding Agent Harnesses

### Claude Code

Install the plugin bundle directly from this directory:

```sh
claude --plugin-dir ./plugins/gitslice
```

Or copy/install only the skill into your project or home directory:

```sh
gs skill install --target claude
# Project-local:
mkdir -p .claude/skills/gitslice && cp plugins/gitslice/skills/gitslice/SKILL.md .claude/skills/gitslice/SKILL.md
```

### Codex

Codex discovers project skills under `.agents/skills/<name>/SKILL.md` and
`.codex/skills/<name>/SKILL.md`:

```sh
gs skill install --target codex
# Project-local (cross-agent standard + Codex):
gs skill install --project
mkdir -p .codex/skills/gitslice && cp plugins/gitslice/skills/gitslice/SKILL.md .codex/skills/gitslice/SKILL.md
```

### Antigravity (AGY)

Antigravity discovers project skills under `.agent/skills/<name>/SKILL.md` (and
`.gemini/skills/<name>/SKILL.md` where configured):

```sh
mkdir -p .agent/skills/gitslice && cp plugins/gitslice/skills/gitslice/SKILL.md .agent/skills/gitslice/SKILL.md
# User-level:
gs skill install --target gemini
```

### OpenCode

OpenCode discovers project skills under `.opencode/skills/<name>/SKILL.md`:

```sh
mkdir -p .opencode/skills/gitslice && cp plugins/gitslice/skills/gitslice/SKILL.md .opencode/skills/gitslice/SKILL.md
```

### Pi

Pi discovers project skills under `.pi/skills/<name>/SKILL.md`:

```sh
mkdir -p .pi/skills/gitslice && cp plugins/gitslice/skills/gitslice/SKILL.md .pi/skills/gitslice/SKILL.md
```

### Project-Wide Setup via `.gitslice/agent.yaml`

Slices that define `.gitslice/agent.yaml` can project settings and skill links
for all five harnesses in one command:

```sh
gs workspace agent-setup --harness all
# Preview changes without writing files:
gs workspace agent-setup --harness all --dry-run
```

## MCP Server Configuration

`.mcp.json` defaults to the local stdio server (`gs mcp`), which automatically
uses your active `gs` auth session and workspace slice.

For zero-checkout hosted Streamable HTTP MCP, point your client at
`https://gitslice.io/mcp`:

```json
{
  "mcpServers": {
    "gitslice": {
      "url": "https://gitslice.io/mcp?slice=acme/payments",
      "headers": {
        "Authorization": "Bearer gsk_..."
      }
    }
  }
}
```
