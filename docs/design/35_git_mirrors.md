# 35. Git Mirrors

## Goal

Let any slice synchronize with an external Git repository (such as GitHub) in
either **push** mode (Gitslice → Git, including optional draft changeset branch
and GitHub PR mirroring) or **follow** mode (Git → Gitslice, ingesting upstream
commits and PR merges). An owner configures the mirror once as a slice setting,
and landings, tags, and draft updates propagate automatically.

## Decisions

1. **Account-root slice manifest, not an in-slice trigger.** A slice is what
   `git clone` gives you: one repository with one main branch (the slice's
   default target) and its tags. A mirror maps one slice to one repository. Its
   declarative config (URL, mode, branch, secret *names*) lives in the
   account-root manifest `//<account>/.gitslice/slices/<slice>.yaml` (outside
   every custom slice's folders, managed through `<account>/home`; see
   `design/43_file_backed_slice_config.md`), and any changeset adding or
   modifying `mirror.url`, `mirror.mode`, `mirror.token_secret`, or
   `mirror.webhook_secret` requires human account owner/admin approval so a
   contributor or agent cannot redirect mirrors. Runtime sync cursors and error
   state stay in Postgres (`slice_git_mirrors`).
2. **The server pushes.** It already keeps a Git projection of every slice for
   `git clone` (design/23), and its image has `git`. A Cloudflare Worker has
   neither `git` nor the CPU time to build packs.
3. **What is pushed is the slice's projection, rooted like `ops/mirror`.**
   When the slice has a single root folder (`//gitslice/gitslice`), that folder
   becomes the repository root, as `ops/mirror -subdir` does and as the Go tag
   copies already assume. A slice of several folders is pushed with full
   paths. History is the first-parent history of the default target; each
   commit keeps its author, committer, dates and message, so it is the same
   commit every time it is computed.
4. **Never force.** The mirror finds its place by the `Gitslice-Commit` and
   `Git-Commit` trailers, exactly as `ops/mirror` does, so an existing mirror
   (ours) is adopted where it stands. If the remote branch has commits that
   did not come from Gitslice, or its tree differs, the push stops and the
   error is shown. An empty or missing branch receives the whole history.
5. **Tags are pushed once.** New tags of the projection are pushed; a tag the
   remote already has is never moved. Go's `<folder>/vX.Y.Z` tag copies stay
   out of the mirror, because its modules live at its root.

## Setting it up

```
gs slice secret set acme/app GITHUB_MIRROR_TOKEN < token.txt
gs slice mirror set acme/app --url https://github.com/acme/app.git \
    --token-secret GITHUB_MIRROR_TOKEN
gs slice mirror acme/app                                   # status
gs slice mirror push acme/app                              # push now
gs slice mirror pause acme/app                             # pause syncing & clear alerts
gs slice mirror resume acme/app                            # resume syncing
gs slice mirror rm acme/app
```

- **The token** is a secret of the slice's account, visible at the slice's
  folders (design/33). For GitHub, a fine-grained token with Contents
  read/write on that one repository. The setting stores the secret's name,
  never the value.
- **The user name** sent with the token defaults to `x-access-token`
  (GitHub). GitLab and others take `--username`.
- **The branch** defaults to `main`.
- **The web app** links directly to `//<account>/.gitslice/slices/<slice>.yaml`
  from Slice Settings ("Configuration") and shows sync status, manual sync,
  and a comparison action for diverged push mirrors with a known last push.
- Owners and admins of the slice's account may see and change it, as for
  other slice settings.

## Mirror alerts, pausing, and dismissal

The bell, notifications page and home inbox show account owners and admins
one action per failing push mirror. The slice code page links to the mirror
settings. Divergence and recognized access errors appear on the first failure.
Other errors appear after the initial failure and three unsuccessful retries.
The inbox exposes the slice, a failure category and comparison availability.
It omits remote URLs, credentials and Git error text. Only an explicit comparison
contacts the remote from the inbox.

The action comes from the current mirror row. It survives marking activity
read and disappears when the mirror recovers, is paused, is dismissed for the
current failure category, or is removed. `SetSliceGitMirrorPaused` pauses or
resumes automatic syncing (and clears alerts while paused) without deleting the
mirror configuration. `DismissSliceGitMirrorAlert` hides the current failure
category from inbox alerts until the mirror recovers, is retried manually, or
fails with a different category; the underlying error remains visible in Slice
Settings. A changed failure category or recovery wakes the inbox without
creating activity on each retry.

## Reconciling a diverged push mirror

An owner calls `ReconcileSliceGitMirror` without `apply` to compare the
projected slice tree with the fetched branch tree. The comparison classifies
the branch into one of four states:

- `already_syncable`: the remote branch is no longer diverged and a normal
  **Push now** can succeed directly.
- `diverged`: the remote branch advanced beyond the last successful push.
- `history_rewritten`: the last successful push is no longer an ancestor of the
  remote tip (for example after a force-push, rebase, or branch recreation).
- `no_prior_push`: the mirror has not pushed before and the remote branch
  already contains commits.

In all diverged states, the comparison still inspects both tips and compares
the projected slice tree against the remote tree:

- When `trees_match` is true, the response returns `preview_id`. Confirming
  with `apply = true`, `mode = "marker"` (default), and that `preview_id`
  appends a single empty commit with the reviewed remote tip as its sole parent,
  the identical tree, and a `Gitslice-Commit` trailer identifying the projected
  native commit.
- When `trees_match` is false, `preview_id` is empty and the response returns a
  domain-separated `overwrite_preview_id`. Owners can either land the remote
  changes in Gitslice and compare again, or explicitly confirm
  `apply = true`, `mode = "overwrite"`, and `preview_id = overwrite_preview_id`
  to append a single fast-forward sync commit whose tree matches Gitslice and
  whose sole parent is the reviewed remote tip (preserving remote history and
  remaining compatible with branch rulesets that forbid force-pushes).

Both apply modes repeat the comparison server-side, recheck slice and mirror
settings, and push with an explicit `--force-with-lease` pinned to the reviewed
remote tip. Only that branch advances. Host protection rules still apply and CI
may run.

The ordinary exporter verifies the commit and advances the sync cursor.
A retry after a lost response cannot append another reconciliation commit to
the same tip. Follow mirrors continue to use their normal import workflow.

## When it pushes

A row in `slice_git_mirrors` holds the setting and its state.
Two counters make the queue: `pending_seq` grows whenever something needs
pushing, `pushed_seq` records what the last good push covered.

- **Marking.** The event dispatcher's drain (`server/internal/events`) already sees every
  recorded event and calls `GitMirrors.FanOut`. For each
  `EventChangesetSubmitted` on the default target, it marks every mirrored
  slice whose paths cover `event.ChangedPaths` (or all mirrored slices if
  `ChangedPaths` is empty), across all accounts. For each `EventTagCreated`, it
  marks only the mirror for `event.SliceID`. Saving the setting and "Push now"
  mark it too.
- **Claiming.** The same drain claims mirrors with `pending_seq > pushed_seq`
  whose retry time has come and whose lease is free, with a 30-minute lease.
- **Running.** Like covers, the push is CPU work, and serverless environments
  give CPU only to a container serving a request, so the server asks itself
  (`POST /git/_internal/mirror`, signed with the internal key) and the push
  runs in that request. Without a self URL (tests, local servers) it runs in
  the drain.
- **Finishing.** A push reads the projection after it read `pending_seq`, so
  a good push sets `pushed_seq` to that value; anything marked during the push
  stays pending and runs next. A failure keeps it pending and retries after 1
  m, 5 m, 30 m, 2 h, 6 h, then every 12 h, with the error shown.

## How a push works

1. Bring the slice's projection up to date (the same code `git fetch` uses).
2. A work repository per slice sits beside the projection
   (`<git cache>/.mirrors/<account>/<slice>.git`). It borrows the
   projection's objects through `objects/info/alternates`, so nothing is
   copied, and it holds `refs/mirror/main` and `refs/mirror/tags/*` set to the
   projection's refs. The projection never sees the remote's objects, so they
   cannot end up in its covers.
3. `ls-remote` reads the remote branch and tags; the branch is fetched.
4. `server/gitmirror` (the exporter, shared with `//gitslice/ops/mirror`) finds
   the sync point and writes the new commits.
5. A lazily built projection has commits and trees but not every file
   ([05_git_compatibility.md](05_git_compatibility.md)). Before pushing, the
   files the new commits need and the remote lacks are listed
   (`rev-list --objects --missing=print`) and read from the object store into
   the projection, as a fetch would.
6. Push the branch (fast-forward only), then the new tags.

The work repository is a cache. A new instance builds it again by fetching
the remote branch; a failed push removes it so the next attempt starts clean,
except when the failure is `gitmirror.ErrDiverged` (where the work repository
is preserved).

## Code

| Part | Code |
| --- | --- |
| Exporter (shared with `//gitslice/ops/mirror`) | `server/gitmirror` |
| Work repository, hydration, credentials | `server/gitcompat/git_mirror.go` |
| Self request `POST /git/_internal/mirror` | `server/gitcompat/internal_http.go` |
| Queue, retries, RPCs | `server/service/git_mirror.go`; hooked into `server/internal/events/dispatcher.go` (`Options.Mirrors`) |
| Storage | `storage.GitMirrorStore` (`server/postgres/git_mirror_store.go`, `server/storage/memory/git_mirrors.go`), `storage.GitHubIdentityStore` (`server/postgres/auth_github.go`, `server/storage/memory/auth_github.go`) |
| CLI | `cli/internal/cmd/slice/mirror.go` (`gs slice mirror`), `cli/internal/cmd/auth/github.go` (`gs auth github`) |
| Web | `//gitslice/web/src/components/slices/SliceGitMirrorPanel.tsx`, `//gitslice/web/src/routes/account/GitHubIdentityPanel.tsx` |
| Tests | `server/gitmirror` (incl. `github_identity_test.go`), `server/gitcompat/git_mirror_test.go`, `server/service/git_mirror_test.go`, `server/service/auth_github_test.go`, `server/postgres/git_mirror_store_test.go`, `tests/cli/slice_git_mirror_test.go` |

## Security

- **Targets** are `https` URLs on public addresses, checked by `server/internal/outbound` (as for automation requests),
  unless the server allows private targets (tests, local). The
  host is resolved before each push, every address must be public, and `git`
  is pinned to the checked address (`http.curloptResolve`), so DNS cannot
  change in between.
  `git` runs with `GIT_ALLOW_PROTOCOL=https`, no redirects, no terminal
  prompt and no system or global config.
- **The token** reaches `git` as an `http.extraHeader` in the environment
  (`GIT_CONFIG_*`), never on the command line, and is removed from any error
  before it is stored or logged.
- **Who can push where.** Only an owner or admin can set the URL, and the
  token is theirs. The server pushes nothing a reader of the slice could not
  already clone.

## Our own repository

`gitslice-io/gitslice` has the pre-cutover history and is fed by the export
workflow. Switching:

1. Create `GITHUB_MIRROR_TOKEN` (Contents read/write on
   `gitslice-io/gitslice` only) on `gitslice/gitslice` (`//gitslice/src`)
   (`gs slice secret set gitslice/gitslice GITHUB_MIRROR_TOKEN`).
2. `gs slice mirror set gitslice/gitslice --url
   https://github.com/gitslice-io/gitslice.git --token-secret
   GITHUB_MIRROR_TOKEN`. The first push adopts the mirror through the
   trailers.
3. Pushes made with a personal token start workflows, unlike pushes made
   with `GITHUB_TOKEN`, so `ci.yml` (push to main) and `release.yml` (push of
   `v*`) start by themselves.
4. Set the repository variable `GITSLICE_EXPORT_ENABLED=false`. The workflow
   stays as a manual fallback.

The ruleset "main is a Gitslice mirror" forbids deletion and non-fast-forward
updates only, so the token's pushes are allowed.

## Follower mode (`--mode follow`)

Teams evaluating Gitslice alongside existing GitHub pull requests and merge
queues can configure a mirror in **follower mode**:

```
gs slice secret set acme/app GITHUB_TOKEN < token.txt
gs slice secret set acme/app GITHUB_WEBHOOK_SECRET < webhook.txt
gs slice mirror set acme/app \
    --mode follow \
    --url https://github.com/acme/app.git \
    --token-secret GITHUB_TOKEN \
    --webhook-secret GITHUB_WEBHOOK_SECRET \
    --mirror-changesets
```

- **Git stays source of truth for `main` (except `.gitslice/` policy).** Direct
  `gs submit` (and stack submits) onto `refs/accounts/<account>/main` for source
  paths covered by a follower slice are blocked with `FailedPrecondition`.
  Changesets that touch only `.gitslice/` policy and automation files are
  allowed to submit directly and are preserved across follower snapshot syncs.
- **Instant wakeups + polling fallback.** GitHub `push` webhooks sent to
  `POST /git/webhooks/github/<account>/<slice>` (verified with
  `X-Hub-Signature-256` against `webhook_secret`) queue an immediate pull. A
  periodic poll (`poll_interval_seconds`, default 60s) also checks `git
  ls-remote` so missed webhooks self-heal with zero fetch traffic when `main`
  has not moved.
- **Incremental first-parent ingestion.** Initial sync fetches `--depth=1` and
  applies a snapshot diff so large repositories onboard quickly. Subsequent
  syncs replay `git rev-list --first-parent --reverse <last>..<head>` as
  incremental tree deltas via `PublishGitImportBatch`, preserving `Git-Commit`
  metadata and original authors (oversized inbound follow-only mirrors use
  tree-digest verification to avoid materializing full trees in memory).
  Force-pushes recover automatically via a snapshot diff.
- **Land through GitHub PRs (`--open-prs`).** Enabling `--open-prs` (which
  implies `--mirror-changesets`) automatically opens and updates a GitHub
  pull request (`server/gitmirror/github_pr.go`) for every mirrored draft
  changeset using the repository's `token_secret` (`Pull requests: Read and
  write`). Updating patchsets or editing title/description updates the PR in
  place; abandoning a changeset closes the PR and deletes the remote draft ref.
  When the PR merges into the followed branch (via GitHub `pull_request`
  webhook, `Gitslice-Changeset` commit trailer match, or poll-time GitHub API
  check), `Runner.reconcileMergedPullRequests` calls
  `ChangesetStore.MarkSubmittedFromExternal` to transition the Gitslice
  changeset to `submitted` with the ingested native commit ID and enqueues
  remote branch cleanup. Linked PR metadata (`ExternalPullRequest`) is hydrated
  on `GetChangeset` / `ListChangesets`, shown in `gs cs show`, `gs slice mirror`,
  and `HeaderCard.tsx`, and included in the follower submit-guard error.
- **Git LFS & submodule hydration.** Follower mode detects Git LFS v1 pointers,
  resolves real binaries through the Git LFS Batch API (up to 256 MiB per object,
  obeying `server/internal/outbound` policy and skipping blobs already stored by SHA-256),
  and recursively materializes pinned `.gitmodules` submodules (up to depth 4,
  resolving relative and SSH URLs under `outbound.Policy` and forwarding parent
  credentials only to the same host). When `--mirror-changesets` pushes a draft
  PR branch back to GitHub, `materializeChangesetTree` preserves untouched LFS
  pointers and `160000` submodule gitlinks from the remote parent commit so PR
  diffs remain clean.
- **Zero-reimport promotion.** Switching `--mode follow` to `--mode push` keeps
  the synced commit state and `Git-Commit` trailers, so Gitslice can take over
  as source of truth without re-importing.

## Per-user GitHub PR identity (`gs auth github`)

When `--open-prs` is enabled, pushing all PRs under the slice's shared mirror
token loses per-author attribution on GitHub. Per-user GitHub identity storage
(PostgreSQL and MySQL/TiDB) adds:

- `user_github_identities(subject_id, host, github_user_id, github_login, github_email, auth_kind, encrypted_token, updated_at)`
  where `encrypted_token` is sealed at rest with `secretbox.Box.SealWithAAD`
  bound to `"user_github_identity\x00" + subject_id + "\x00" + host`.
- `slice_git_mirrors.pr_identity` (`"author"` default, `"controller"`, or
  `"mirror"`) and `slice_git_mirrors.require_user_identity` (`boolean`).

Auth RPCs (`SetGitHubIdentity`, `GetGitHubIdentity`, `DeleteGitHubIdentity` on
`AuthService`) verify user tokens via GitHub `GET /user` and `GET /user/emails`
(rejecting scoped API keys and never echoing the token back). Users manage
identities with `gs auth github [--from-gh | --token-stdin | --status | --delete]`
or in Account Settings (`GitHubIdentityPanel.tsx`).

During mirrored draft PR sync (`Runner.resolveChangesetPRIdentity`), credentials
are strictly host-bound (`normalizeGitHubHost(mirror.URL)` must match `host`):

- **`author` (default):** Human authors push and open PRs using their own linked
  GitHub token and verified email (or fail loudly with an actionable message if
  `require_user_identity` is set and unlinked). Claimed agent changesets push
  and open PRs using the slice mirror bot token (or the agent's own linked bot
  identity if configured), append a `Co-authored-by:` trailer for the claiming
  human controller, note provenance in the PR body, and auto-request the
  controller via `POST /repos/{owner}/{repo}/pulls/{number}/requested_reviewers`
  so the human controller can approve the agent's PR on GitHub.
- **`controller`:** Claimed agents also push and open PRs using their claiming
  controller's linked GitHub token (without self-requesting review).
- **`mirror`:** Always use the shared slice mirror token.

## Not in v1

- Several mirrors per slice, or mirroring other targets than the default.
- SSH remotes and GitHub App installations (a token per repository is
  enough).
