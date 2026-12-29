# 43. File-Backed Slice & Folder Configuration

## Goal

Keep declarative slice and folder configuration in version-controlled `.gitslice/` YAML files so humans and agents review, validate (`gs validate`), diff, and audit configuration alongside code — while keeping Slice Settings in the Web UI minimal (security boundaries, runtime operations, and direct links to the governing config files).

## Multi-Directory Slices & Three-Layer Configuration Model

A Gitslice slice is a named projection over **1..N directories** (for example `included_paths: ["//acme/services/billing", "//acme/libs/money"]`), and multiple slices may overlap on the same directory. Because of this, configuration splits cleanly into three layers:

| Layer | Location | Owned Settings | Notes |
|---|---|---|---|
| **Folder policy & checks (`version: 2`)** | `<dir>/.gitslice/config.yaml` and `<dir>/.gitslice/workflows/<name>.yaml` | `owners`, `merge` (incl. `merge_on_submit`), `cache`, `hooks`, `agent`, `schemas`, `defaults`, `services`, `checks` (in `config.yaml`), plus standalone workflows (`on:`, `runs_on:`, `bash:`/`worker:`/`http:`/`agent:`/`steps:`/`uses:`) in `workflows/<name>.yaml` | Resolved per touched path (nearest ancestor up to `//<account>/.gitslice/`), independent of which slice authored the change. Standalone reusable templates (`version: 2`, `kind: template`) live outside `.gitslice/` (e.g. `//gitslice/templates/*`). Legacy `version: 1` configs, `automations:`, `.gitslice/automations/*.yaml`, and `.gitslice/checks.yaml` are retired. |
| **Slice manifest (`version: 1`)** | `//<account>/.gitslice/slices/<slice>.yaml` (lives in `<account>/home`) | **`description`**, **`paths`** (`included_paths`), **`mirror`** (declarative Git mirror spec referencing secret *names* only) | Unambiguous 1:1 file per slice regardless of how many folders it spans; never leaks into sub-slice projections or overlaps other slices. |
| **Control plane (DB)** | PostgreSQL / MySQL 8.4+ / TiDB (never in files) | **`visibility`** (`private` / `public`), **Members / RBAC**, **Secret values**, **Runner registrations & pools**, **Workflow slice grants (`workflow_slice_grants`)**, **Lifecycle** (rename / archive / delete + `former_names`), **Mirror runtime state** (`last_pushed_commit`, `pending`, `last_error`) | Authz must run before reading tree blobs; visibility, RBAC, and slice grants need instant revocation without a changeset/CI cycle; secret values and mutable sync cursors do not belong in version history. |

## Folder `merge_on_submit` (`.gitslice/config.yaml`)

`merge.merge_on_submit: true | false` in `version: 2` `.gitslice/config.yaml` controls whether stale changesets auto-merge onto the latest base on land/submit:

```yaml
version: 2
merge:
  merge_on_submit: true
  rules:
    - paths: ["go.sum", "**/go.sum"]
      merge: union
```

Resolution at land/submit time:
1. Read `.gitslice/config.yaml` from the landed head commit (never from the draft patchset).
2. For each touched path in the changeset, walk nearest-first up to `//<account>/.gitslice/` and take the first folder whose `merge` config explicitly sets `merge_on_submit`.
3. Across all touched paths, **strictest wins**: if *any* touched path resolves to `false`, auto-merge on submit is disabled. Otherwise if *any* resolves to `true`, it is enabled.
4. When no touched path's folder config sets `merge_on_submit`, fall back to `Slice.merge_on_submit`.

## Slice Manifest (`//<account>/.gitslice/slices/<slice>.yaml`)

```yaml
version: 1
description: Billing service and shared money library
paths:
  - //acme/services/billing
  - //acme/libs/money
mirror:
  mode: push
  url: https://github.com/acme/billing.git
  branch: main
  username: x-access-token
  token_secret: GITHUB_MIRROR_TOKEN
  mirror_changesets: true
  open_pull_requests: true
  pr_identity: author
```

### Security Model

1. **Account-root ownership & `.gitslice/**` protection:**
   - Every path matching `//<account>/.gitslice/slices/<slice>.yaml` is governed by `requireGitsliceApproval`, verifying account owner/admin status on `<account>` (the path's own root account).
   - `paths` must all be canonical subdirectories under `//<account>/<dir>` (single-slash `/<account>/<dir>` is accepted as a backwards-compatible input alias and normalized internally to `/<account>/<dir>`; custom slices cannot include the account root `//<account>` or `//<account>/.gitslice/**`). The `home` slice's `paths` is locked to `["//<account>"]` (stored internally as `["/<account>"]`).
   - Deleting a manifest file for an existing active slice is rejected on submit (use lifecycle `DeleteSlice` / `gs slice delete`, which cleans up the manifest file alongside safety checks for open changesets).
2. **Human-admin escalation gate on exfiltration transitions (`require_human: 1`):**
   - Regular manifest edits (e.g. changing `description`, or editing `paths` on a `private` unshared slice) follow the standard `.gitslice/**` rule (account owner/admin).
   - Because agents owned by an admin can satisfy standard `.gitslice/**` approval, **at least one human account owner/admin** must author or approve any patchset that:
     - adds any new path to a **`public`** slice or a slice shared with external members, or
     - adds or changes `mirror.url`, `mirror.mode`, `mirror.token_secret`, or `mirror.webhook_secret`.
3. **Secret visibility & landed-base evaluation:**
   - `mirror.token_secret` and `mirror.webhook_secret` store secret *names* only and are verified against folder-scoped secret visibility (`docs/design/33_secrets.md`) at submit time and push time.
   - Manifests and `version: 2` folder/workflow configs are validated before landing (`SubmitChangeset` / `EnqueueLand` + `gs validate`) and projected from landed commits only.

### File as Source of Truth, DB as Materialized Index

- **On land:** `events.Dispatcher` invokes `projector.Runner.RunRefIncremental` (under `server/internal/projector/`, bounded to 5s inline) before Git mirror and workflow event fan-out, using commit-watermark diffs (`SliceManifestProjector` and `WorkflowProjector` implementing `FileProjector` + `O(accounts)` `FullScanProjector`, deferring cold/version-bumped full reconciles to the background runner via `Nudge()`). When `//<account>/.gitslice/slices/<slice>.yaml` lands on the account's default target ref, `SliceManifestProjector` updates `description`, `included_paths` (bumping `definition_version` / `definition_hash` while preserving `visibility`), and `git_mirror` config (preserving runtime sync cursors unless `url`/`branch`/`mode` changed). Landing a manifest for a new slug auto-provisions the slice as **`private`**. When `.gitslice/config.yaml` or `.gitslice/workflows/*.yaml` lands, `WorkflowProjector` compiles immutable `workflow_revisions` and updates `workflow_definitions`, `workflow_definition_triggers`, `workflow_definition_checks`, `workflow_schedules`, and `workflow_inbound_webhooks` (recording any compile errors in `workflow_definition_problems`).
- **On `CreateSlice` / `RenameSlice` / `DeleteSlice`:** The server commits `//<account>/.gitslice/slices/<slice>.yaml` on create, moves `<old>.yaml` → `<new>.yaml` on rename, and removes `<slice>.yaml` on delete/retire.
- **Migration:** An idempotent server startup backfill (guarded by a distributed lease) and `gitslice-admin migrate-slice-manifests` materialize `//<account>/.gitslice/slices/<slice>.yaml` for every existing slice without creating duplicate commits on subsequent runs.

### Slice Settings UI

Slice Settings keeps only control-plane controls and direct links to governing files:
1. **Visibility & Access** — `private`/`public` toggle and Slice Members (RBAC).
2. **Configuration** — links to `.gitslice/config.yaml` (`version: 2` folder policy & checks), `.gitslice/workflows/` (standalone workflows), `//<account>/.gitslice/slices/<slice>.yaml` (slice manifest), Account Secrets, Account Runners & Pools, and Workflow Slice Grants, plus a read-only Git Mirror sync status strip with **Push now** when a mirror is active.
3. **Lifecycle** — Rename / Archive / Delete (and slice metadata). *Connect an agent* lives in the slice header.
