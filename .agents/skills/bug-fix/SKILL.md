---
name: bug-fix
description: Disciplined root-cause bug-fix playbook (reproduce first, isolate root cause, add regression test, minimal fix, verify, and emit a verification receipt).
---

# Bug-Fix Playbook

Load this playbook when fixing a bug, regression, race condition, or production incident.

## 1. Reproduce Before Editing

- Replicate the failure on the pre-fix tree with the narrowest executable test or reproducer from `docs/verification/verification-map.md`.
- For flaky, interactive, or concurrency bugs, require repeated or `-race` runs (`-count=3+` / `-race`) rather than a single pass.
- If the bug cannot be reproduced, stop and switch to `.agents/skills/investigation/SKILL.md` — do **not** push speculative fixes.

## 2. Isolate Root Cause

- Trace the failure to its invariant violation rather than adding defensive band-aids or null checks at the symptom site.
- Check sibling code paths and storage backends (e.g., Memory, PostgreSQL, MySQL 8.0, TiDB; server + CLI protocol compatibility) for the same defect class.
- Ask what existing code, workaround, or stale state transition can be simplified or deleted rather than layered over.

## 3. Pin with a Regression Test

- Write a focused test of **behavior, not implementation wiring**, that fails before the fix and passes after.
- Place storage contract regressions in `server/storage/storagetest/conformance.go` when behavior must hold across Memory, Postgres, MySQL, and TiDB.

## 4. Apply the Minimal Fix

- Keep the diff tightly scoped to the root cause; avoid drive-by refactors or unrelated formatting churn.
- Preserve backwards compatibility across deployed CLI/runner versions unless an explicit breaking change is requested.

## 5. Verify & Emit Receipt

- Re-run the exact failing reproducer (confirming fail -> pass) plus the targeted commands for the touched area in `docs/verification/verification-map.md`.
- Include the structured `## Verification` receipt from `docs/verification/verification-map.md` in the changeset description (`gs push --description ...`).
- When ready to land, follow `.agents/skills/shipping/SKILL.md`.
