---
name: shipping
description: Verification, landing, and babysit decision playbook for driving changesets cleanly through CI, the land queue, and post-land deployment health checks.
---

# Shipping & Babysit Playbook

Load this playbook when preparing a changeset to push, driving it through CI and `gs land`, or verifying a post-land production rollout.

## 1. Pre-Push Readiness

- Inspect `gs status` and `gs diff --stat` to confirm only intended files changed (no stray binaries, scratch files, or unrelated edits).
- Run the targeted checks for every modified area in `docs/verification/verification-map.md`, plus `gs validate --local`.
- Include the structured `## Verification` receipt from `docs/verification/verification-map.md` in `--description`.

## 2. Land & Babysit Decision Policy

Prefer Gitslice's built-in event-driven primitives (`gs push`, `gs land --wait`, `gs wf rerun --failed --reland --wait`) rather than polling loops or occupying a runner slot just to watch another workflow.

| Condition | Action |
| --- | --- |
| Known infra flake (`dispatch_timeout`, `lease_expired`, transient pull/network error) | Check whether auto-retry already queued; otherwise rerun **at most once** (`gs wf rerun --changeset <id> --failed --reland --wait`). |
| Deterministic test, vet, lint, or parity failure | Inspect `gs wf logs <run-id> --failures`, diagnose root cause, fix locally, re-verify, and push a new patchset. |
| Same check fails twice identically | **Stop retrying.** Escalate with run IDs, failure output, and hypothesis. |
| Base moved / conflict eviction | Run `gs sync`, re-run affected targeted checks, and re-enqueue once. |
| Manual approval or admin override needed | **Stop and notify a human.** Never autonomously use `--override-check` or force-merge without explicit approval. |
| Post-land deploy fails | Report the failing run ID, error tail, and last known healthy revision. Never autonomously run `rollback-*` without explicit confirmation. |

## 3. Distinguish Three Separate Outcomes

Never declare "done" early — report the exact state reached:
1. **Landed:** changeset merged to `refs/accounts/gitslice/main`.
2. **Deployed:** post-submit rollout workflow (`src/deploy-server-vm`, `web/deploy-web`, `workers/deploy-*`) completed with `conclusion=success` (`gs wf runs` / `gs wf logs <wrun_...>`).
3. **Verified healthy:** live service / runner / smoke probe confirmed healthy after rollout (or explicitly state what was not verified).
