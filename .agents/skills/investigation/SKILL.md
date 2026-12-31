---
name: investigation
description: Evidence-first investigation playbook for debugging unfamiliar subsystems, production incidents, performance regressions, or ambiguous failures before editing code.
---

# Investigation Playbook

Load this playbook when diagnosing a production incident, flaky CI failure, performance regression, or unclear system behavior. Do **not** edit code until the root cause is backed by evidence.

## 1. Frame the Exact Question

- State the observed symptom, scope/blast radius, affected commits or versions, and what evidence would falsify each explanation.
- Check whether an active outage or queue drain makes restarts or deploys unsafe before touching any running service.

## 2. Gather Primary Evidence

- Read source code, logs (`gs wf logs <run-id> --failures`), recent commits (`gs log`), open drafts (`gs cs list`), and attached transcripts (`ChangesetService/GetPatchsetConversation`) directly.
- Build a concrete UTC timeline tying observed events (deploys, reconnects, timeouts, errors) to exact file paths and line numbers.
- Separate **verified facts** (directly observed in logs, SQL, or code) from **hypotheses** (inferred but not yet proven).

## 3. Test Competing Explanations

- List at least 2 plausible explanations when the cause is non-obvious, and actively try to falsify your favorite hypothesis before concluding.
- Distinguish primary root causes from secondary/historical noise (e.g., older failures originating before an earlier fix).

## 4. Report Clearly & Recommend the Smallest Next Action

Structure the findings concisely:
1. **Impact & Status:** concrete counts, affected scope, and whether immediate mitigation is needed (or unsafe).
2. **Root Cause & Evidence:** exact timeline and `file:line` defects.
3. **Unverified / Residual Uncertainty:** what was not reproduced locally yet.
4. **Prioritized Fixes & Required Regression Tests:** separate P0 (immediate / backwards-compatible) from P1 (follow-up consistency / cleanup).

If transitioning to implementation, switch to `.agents/skills/bug-fix/SKILL.md`.
