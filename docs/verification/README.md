# Gitslice Verification Feature Map

Executable, user-POV verification journeys linked from `src/.agents/skills/verify-gitslice/SKILL.md` (and sibling runbook `src/.agents/skills/selfhost-e2e/SKILL.md`).

For fast per-area local test commands and the standard `## Verification` changeset receipt format, see [verification-map.md](verification-map.md).

## Journeys

| # | Journey | Surfaces Exercised | Primary Harnesses |
| --- | --- | --- | --- |
| 1 | [Create, modify, check, and land a changeset](01-changeset-lifecycle.md) | `gs` CLI, changeset/patchset storage, v2 checks & logs, land/submit queue | `gs` CLI, `src/tests/cli/changeset_workflow_test.go`, `src/tests/cli/check_command_test.go` |
| 2 | [Dispatch a runner job, inspect evidence/artifacts, and recover from failure](02-runner-evidence-recovery.md) | `gs runner start`, `gs workflow`, artifact bridge & `/v1/artifacts/{run_id}/{name}`, cache restore, cancel & restart recovery | `gs runner`, `gs wf`, `src/tests/cli/runnerd_e2e_test.go` |
| 3 | [Authenticate through the CLI and verify the resulting changeset in the browser](03-cli-auth-browser-verify.md) | Dex OIDC, `gs auth login` `/cli-login?code=...` approval, CLI submit, web slice/changeset diff/comment/submit, OIDC logout | `src/deploy/docker-compose/smoke-test.sh`, `src/tests/selfhost/selfhost_e2e_test.go`, `web/e2e/selfhost-e2e.spec.ts`, `src/server/selfhost_e2e_test.go`, `src/tests/climem/auth_web_login_test.go` |

## Why Journeys Live in `src/docs/verification/`

1. **Skill symlink projection safety:** `gs workspace agent-setup` (`src/cli/internal/worktree/agent_setup.go`) projects individual `SKILL.md` symlinks into depth-3 harness paths (`.claude/skills/<skill>/SKILL.md`, `.codex/skills/<skill>/SKILL.md`, `.agent/skills/<skill>/SKILL.md`, `.opencode/skills/<skill>/SKILL.md`, `.pi/skills/<skill>/SKILL.md`) without symlinking sibling directories. Keeping journeys under `src/docs/verification/` ensures `../../../docs/verification/<file>.md` resolves identically from canonical `src/.agents/skills/verify-gitslice/SKILL.md` and every projected symlink.
2. **Docs consistency automation:** `.gitslice/workflows/daily-docs-consistency.yaml` already allows `src/docs/**` and `src/**/SKILL.md`, so automated consistency audits can keep both the skill entry point and the journey map synchronized without widening permissions.

## Proof Conventions

- Follow `src/.agents/skills/verify-gitslice/SKILL.md` for **Launch**, **Doctor**, **Evidence**, and **Cleanup**.
- Store all logs, JSON outputs, downloaded artifacts, and screenshots in `${EVIDENCE_DIR}` outside disposable workspaces/containers and confirm `${EVIDENCE_DIR}` survives teardown.
- If a precondition is missing in the current environment (for example, `docker compose` is absent on a host), report the failure or stand-in caveat explicitly in the run summary and record environment nuances in the journey's `Gotchas` section — never weaken assertions to force a pass.
