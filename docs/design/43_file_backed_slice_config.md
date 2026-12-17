# 43. File-Backed Slice Configuration

## Goal

Keep declarative slice and folder configuration in version-controlled `.gitslice/` YAML files so humans and agents review, validate (`gs validate`), diff, and audit configuration alongside code — while keeping Slice Settings in the Web UI minimal (security boundaries, runtime operations, and direct links to the governing config files).

## Multi-Directory Slices & Two-Tier File Model

A Gitslice slice is a named projection over **1..N directories** (for example `included_paths: ["//acme/services/billing", "//acme/libs/money"]`), and multiple slices may overlap on the same directory. Because of this, configuration splits cleanly into three layers:

| Layer | Location | Owned Settings | Notes |
|---|---|---|---|
| **Folder policy (unified)** | `<dir>/.gitslice/config.yaml` (plus optional `<dir>/.gitslice/automations/*.yaml` split files; transitional legacy fallback to per-file `<dir>/.gitslice/{automations,owners,merge,cache,hooks,agent,schemas}.yaml`) | `checks`, `automations` (incl. label-first `runs_on`), `defaults`, `services`, `owners`, `merge` (incl. `merge_on_submit`), `cache`, `hooks`, `agent`, `schemas` | Resolved per touched path (nearest ancestor up to `//<account>/.gitslice/`), with `config.yaml` taking precedence over legacy per-file configs in the same folder, independent of which slice authored the change. |
| **Slice manifest** | `//<account>/.gitslice/slices/<slice>.yaml` (lives in `<account>/home`) | **`description`**, **`paths`** (`included_paths`), **`mirror`** (declarative Git mirror spec referencing secret *names* only) | Unambiguous 1:1 file per slice regardless of how many folders it spans; never leaks into sub-slice projections or overlaps other slices. |
| **Control plane (DB)** | Postgres (never in files) | **`visibility`** (`private` / `public`), **Members / RBAC**, **Secret values**, **Runner registrations**, **Lifecycle** (rename / archive / delete + `former_names`), **Mirror runtime state** (`last_pushed_commit`, `pending`, `last_error`) | Authz must run before reading tree blobs; visibility & RBAC need instant revocation without a changeset/CI cycle; secret values and mutable sync cursors do not belong in version history. |

## Folder `merge_on_submit` (`.gitslice/config.yaml`)

`merge.merge_on_submit: true | false` in `.gitslice/config.yaml` (or legacy top-level `merge_on_submit` in `.gitslice/merge.yaml`) controls whether stale changesets auto-merge onto the latest base on land/submit:

```yaml
version: 1
merge:
  merge_on_submit: true
  rules:
    - paths: ["go.sum", "**/go.sum"]
      merge: union
```

Resolution at land/submit time:
1. Read `.gitslice/config.yaml` (falling back to `.gitslice/merge.yaml` when absent) from the landed head commit (never from the draft patchset).
2. For each touched path in the changeset, walk nearest-first up to `//<account>/.gitslice/` and take the first folder whose `merge` config explicitly sets `merge_on_submit`.
3. Across all touched paths, **strictest wins**: if *any* touched path resolves to `false`, auto-merge on submit is disabled. Otherwise if *any* resolves to `true`, it is enabled.
4. When no touched path's folder config sets `merge_on_submit`, fall back to the legacy `Slice.merge_on_submit` column for backwards compatibility.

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
   - Manifests are validated before landing (`SubmitChangeset` / `EnqueueLand` + `gs validate`) and projected from landed commits only.

### File as Source of Truth, DB as Materialized Index

- **On land:** `events.Dispatcher` invokes `projector.Runner.RunRefIncremental` (under `server/internal/projector/`, bounded to 5s inline) before Git mirror and automation fan-out, using commit-watermark diffs (`SliceManifestProjector` implementing `FileProjector` + `O(accounts)` `FullScanProjector`, deferring cold/version-bumped full reconciles to the background runner via `Nudge()`). When `//<account>/.gitslice/slices/<slice>.yaml` lands on the account's default target ref, the projector updates `description`, `included_paths` (bumping `definition_version` / `definition_hash` while preserving `visibility`), and `git_mirror` config (preserving runtime sync cursors unless `url`/`branch`/`mode` changed). Landing a manifest for a new slug auto-provisions the slice as **`private`**.
- **On `CreateSlice` / `RenameSlice` / `DeleteSlice`:** The server commits `//<account>/.gitslice/slices/<slice>.yaml` on create, moves `<old>.yaml` → `<new>.yaml` on rename, and removes `<slice>.yaml` on delete/retire.
- **Migration:** An idempotent server startup backfill (guarded by a distributed lease) and `gitslice-admin migrate-slice-manifests` materialize `//<account>/.gitslice/slices/<slice>.yaml` for every existing slice without creating duplicate commits on subsequent runs.

### Slice Settings UI

Slice Settings keeps only control-plane controls and direct links to governing files:
1. **Visibility & Access** — `private`/`public` toggle and Slice Members (RBAC).
2. **Configuration** — links to `.gitslice/config.yaml` (primary unified folder config) and `//<account>/.gitslice/slices/<slice>.yaml` (plus fallback links to legacy per-file `automations.yaml`, `owners.yaml`, `merge.yaml`), Account Secrets, and Account Runners, plus a read-only Git Mirror sync status strip with **Push now** when a mirror is active.
3. **Lifecycle** — Rename / Archive / Delete (and slice metadata). *Connect an agent* moves to a slice header action.
