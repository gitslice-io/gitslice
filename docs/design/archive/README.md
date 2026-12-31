# Archived Design Documents

Documents in this directory are historical records of past designs, shelved
investigations, removed features, or specs that have been consolidated into the
active design documents under [`design/`](../). They are kept for archaeological
reference and should not be treated as the current specification.

Note: `10_execution_log.md` (later `docs/execution_log.md`) was retired in favor
of native Gitslice changeset descriptions and commit history (`gs log`).

| Archived file | Status / Reason | Superseded by |
| --- | --- | --- |
| `08_mvp_implementation.md` | Historical MVP implementation blueprint | [`01_gitslice_architecture_design.md`](../01_gitslice_architecture_design.md), [`02_storage.md`](../02_storage.md), [`03_core_api.md`](../03_core_api.md) |
| `09_execution_plan.md` | Historical MVP phase-by-phase rollout plan | Native commit & changeset history (`gs log`) |
| `14_web_style_guide.md` | Historical editorial web style guide | [`11_web_interface_design.md`](../11_web_interface_design.md) |
| `17_continuous_integration.md` | Consolidated into unified Workflows & Checks spec (`.gitslice/checks.yaml` retired) | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `18_agent_workspace_preupload.md` | Historical proposal (partial capture diagnostics shipped; rest superseded) | [`04_cli_design.md`](../04_cli_design.md), [`16_bring_your_own_agent.md`](../16_bring_your_own_agent.md) |
| `19_object_storage_wal.md` | Shelved (2026-08-20; throughput issue was a measurement artifact) | [`02_storage.md`](../02_storage.md), [`28_benchmarks.md`](../28_benchmarks.md) |
| `20_agent_signup_and_claim.md` | Consolidated into unified account & auth spec | [`12_account_auth.md`](../12_account_auth.md) |
| `22_agents_on_artifacts.md` | Historical Oct 2026 Cloudflare competition prototype (`workers/agents/`) | [`16_bring_your_own_agent.md`](../16_bring_your_own_agent.md), [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `23_large_git_projection.md` | Shelved / partial (initial steps landed; remainder unbuilt) | [`05_git_compatibility.md`](../05_git_compatibility.md) |
| `24_webhooks.md` | Removed (2026-11-17; replaced by workflow `http` actions; `internal/events` & `internal/outbound` kept) | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `25_feedback.md` | Folded into core API and CLI specs | [`03_core_api.md`](../03_core_api.md), [`04_cli_design.md`](../04_cli_design.md) |
| `26_slice_members.md` | Consolidated into unified account & auth spec | [`12_account_auth.md`](../12_account_auth.md) |
| `29_slice_lifecycle.md` | Folded into architecture and CLI specs | [`01_gitslice_architecture_design.md`](../01_gitslice_architecture_design.md), [`04_cli_design.md`](../04_cli_design.md) |
| `31_ci_daemon.md` | Consolidated into unified Workflows & Checks spec | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `32_ci_dispatch_on_cloudflare.md` | Consolidated into unified Workflows & Checks spec | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `34_automations.md` | Superseded by Workflows & Checks v2 clean-break cutover | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `34_triggers.md` | Consolidated & superseded by Workflows & Checks v2 | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `37_automations_and_containers.md` | Consolidated into unified Workflows & Checks spec | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `38_reusable_automations_and_pipelines.md` | Consolidated into unified Workflows & Checks spec | [`34_workflows_and_checks.md`](../34_workflows_and_checks.md) |
| `40_agent_onboarding.md` | Folded into auth, CLI, and core API specs | [`12_account_auth.md`](../12_account_auth.md), [`04_cli_design.md`](../04_cli_design.md), [`03_core_api.md`](../03_core_api.md) |
| `41_single_vm_deployment.md` | Point-in-time migration proposal; live deployment architecture folded into operations spec | [`21_self_hosting.md`](../21_self_hosting.md) |
