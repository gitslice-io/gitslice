---
title: Mirror, follow, or land through GitHub with one slice setting
dek: Adopt Gitslice alongside GitHub at your own pace — from read-only follower slices and per-user
  GitHub PRs with native local hooks to native Gitslice landing backed by an automatic GitHub mirror.
date: 2026-11-14
readingMinutes: 9
category: Git Compatibility
tags:
  - git
  - feature
keywords:
  - Gitslice
  - Git mirror
  - follower mode
  - land through GitHub
  - GitHub pull requests
  - per-user GitHub identity
  - local pre-commit hooks
  - merge queue
  - GitHub webhook
  - lazy workspaces
  - Git synchronization
  - zero vendor lock-in
imageAlt: Four ways teams use Gitslice alongside GitHub, from read-only follower mode and per-user
  GitHub PRs to native Gitslice landing with automatic GitHub mirroring
highlights:
  - 4 GitHub adoption modes
  - Per-user PR attribution
  - Native local hooks
---

You do not need a flag-day migration to adopt Gitslice alongside GitHub. Teams typically move through four clear modes — or mix them across different slices in the same organization:

1. **Read-only follower (`--mode follow`):** GitHub remains 100% untouched. Gitslice continuously ingests `main` so coding agents, code search, and developers can open instant [lazy workspaces](/doc/lazy) and [copy-on-write shared-storage workspaces](/blogs/cow-shared-storage-workspaces) over a live copy of your repo with zero workflow change.
2. **Land through GitHub PRs (`--mode follow --open-prs`):** GitHub `main`, CODEOWNERS, Actions, and your merge queue stay the source of truth, while humans and agents work in Gitslice workspaces (complete with local `.gitslice/hooks.yaml` pre-create checks). Every draft changeset automatically opens and updates a GitHub PR — attributed to each developer's own GitHub account via `gs auth github` — and transitions to `submitted` as soon as GitHub merges it.
3. **Native landing + GitHub mirror (`--mode push`):** Gitslice becomes the source of truth with fast path-scoped submits, stacked changesets, and native checks, while Gitslice fast-forward pushes every landing and tag to GitHub within seconds as an always-current backup and GitHub Actions / release trigger.
4. **Multi-slice hybrid (mix per slice):** Because mirrors are configured per slice, one org can run follower mode on legacy or compliance-locked repositories and native push mode on fast-moving or agent-heavy slices — and promote any follower slice to push mode later with zero re-import.

All four modes are configured per slice with one setting — no cron job to schedule, no sync script to maintain, and nothing to keep running on your laptop.

```compare
title: Four ways teams use Gitslice alongside GitHub
columns:
  - Mode
  - Source of truth
  - How changes land
  - Best for
  - Slice setting
rows:
  - - 1. Read-only follower
    - GitHub
    - Existing Git / GitHub workflow unchanged
    - Zero-risk start for read-heavy agents, code search, and instant lazy workspaces
    - --mode follow
  - - 2. Land through GitHub PRs
    - GitHub
    - Author in Gitslice -> auto-opened GitHub PR (own handle) -> GitHub merge queue
    - Keeping existing GitHub CODEOWNERS, Actions, and review rules while scaling workspaces & agents
    - --mode follow --open-prs
  - - 3. Native landing + GitHub mirror
    - Gitslice
    - gs create --submit -> fast-forward push to GitHub within seconds
    - High-throughput agent swarms, stacked changesets, and GitHub backup / release Actions
    - --mode push
  - - 4. Multi-slice hybrid
    - Per slice
    - Mix Mode 2 and Mode 3 across slices; promote follow -> push anytime
    - Gradual org-wide rollout with zero flag-day switch or re-import
    - Per-slice mirror setting
```

## 1. One slice, one mirror

In Git terms, a slice behaves like a repository with a main branch and tags, so a mirror maps one slice to one remote repository.

Both the target URL and secret references live in the slice's settings rather than inside versioned config files. A changeset can never redirect your mirror elsewhere, and only account owners and admins can view or update mirror settings.

## 2. Push mode: back up Gitslice to GitHub

To mirror every landing and tag from Gitslice to GitHub, store a token secret and point the slice at the repository:

```bash
gs slice secret set acme/app GITHUB_MIRROR_TOKEN < token.txt
gs slice mirror set acme/app --url https://github.com/acme/app.git --token-secret GITHUB_MIRROR_TOKEN
```

What gets pushed:

- **The main branch.** Every landed commit is mirrored with its author, timestamps, and commit message, plus a `Gitslice-Commit` trailer linking back to the Gitslice commit.
- **Natural repository roots.** If your slice covers one top-level folder such as `/acme/app`, that folder becomes the root of the mirrored repository — matching what contributors expect on GitHub rather than nesting everything under `acme/app/`. Slices spanning multiple folders preserve their full paths.
- **Tags.** Newly created tags are pushed once; existing remote tags are never overwritten or moved.

A backup that can overwrite history isn't much of a backup, so push mode only advances your remote branch via fast-forward pushes:

- **Empty repository:** receives the slice's full commit history on the initial push.
- **Pre-existing mirror:** resumes seamlessly from the shared commit, making it painless to switch away from a custom sync script.
- **Diverged remote history:** if someone commits directly to the GitHub repository outside Gitslice, the mirror pauses instead of force-pushing. Nothing is overwritten; Gitslice records an error explaining that the remote contains commits not created in Gitslice so you can decide how to reconcile them.

## 3. Follower mode: keep GitHub as source of truth

If your team already has a working GitHub pull request workflow, required status checks, CODEOWNERS, and a merge queue, switching everything on day one is a non-starter. Follower mode lets you keep GitHub `main` as the single source of truth while giving humans and coding agents instant [lazy workspaces](/doc/lazy) and CoW checkouts over Gitslice:

```bash
gs slice secret set acme/app GITHUB_TOKEN < token.txt
gs slice secret set acme/app GITHUB_WEBHOOK_SECRET < webhook.txt

gs slice mirror set acme/app \
  --mode follow \
  --url https://github.com/acme/app.git \
  --token-secret GITHUB_TOKEN \
  --webhook-secret GITHUB_WEBHOOK_SECRET \
  --poll-interval 30 \
  --open-prs
```

```mermaid
flowchart LR
  GH["GitHub main"] -->|"push webhook / poll"| GS["Gitslice follower slice"]
  GS -->|"lazy & CoW workspaces"| AG["Coding agents & devs"]
  AG -->|"gs create / gs cs update"| PR["GitHub PR (auto-opened)"]
  PR -->|"required checks & merge queue"| GH
  PR -.->|"pull_request merged webhook"| DONE["Gitslice changeset -> submitted"]
```

How follower mode behaves:

- **Instant webhook wakeups plus polling fallback.** Configure a GitHub webhook pointing to `https://gitslice.io/git/webhooks/github/<account>/<slice>` with the same HMAC secret you stored in `--webhook-secret`, subscribed to **`push`** and **`pull_request`** events. Every push to the followed branch triggers an immediate sync, while pushes to other branches (including mirrored draft branches) are ignored. A lightweight periodic poll (default 60 seconds, configurable with `--poll-interval`) self-heals any missed webhook delivery and transfers nothing when `main` has not moved.
- **Fast initial onboarding and incremental ingestion.** Initial sync ingests the branch tip cleanly so large repositories onboard quickly. Subsequent syncs replay first-parent commits as incremental file deltas, preserving original authors, timestamps, commit messages, and `Git-Commit` metadata. If someone force-pushes the remote branch, Gitslice recovers automatically via a snapshot diff instead of getting stuck.
- **Direct submits to `main` are blocked.** While a slice is in follower mode, direct `gs submit` (and stack submits) targeting paths in that slice are rejected so Gitslice and GitHub can never drift apart. When `--open-prs` is enabled, the error points straight to the open GitHub PR URL.
- **Git LFS and submodules work out of the box.** Follower mode automatically detects Git LFS pointer files, downloads the real binaries via the Git LFS Batch API (up to 256 MiB per object), and materializes pinned `.gitmodules` submodules into the follower slice so builds reading through lazy workspaces run with no `git-lfs` or `git submodule update` on developer laptops. When draft PR branches are pushed back to GitHub, untouched LFS pointers and submodule entries are preserved verbatim so PR diffs stay focused on your actual edits. (For native Gitslice repos, you can simply commit large files and vendored folders directly — see [For Git Users](/doc/git-users).)
- **Zero-reimport promotion when you are ready.** If you later decide to make Gitslice your primary landing path, switch the same mirror from `--mode follow` to `--mode push`. Gitslice keeps the synced commit anchor and resumes pushing to GitHub with no re-import.

## 4. Land through GitHub PRs (`--open-prs`)

Mirroring draft branches (`--mirror-changesets`) was step one; **`--open-prs`** closes the entire pull request loop so coding agents and developers never have to leave Gitslice or break existing GitHub PR tooling:

- **Auto-open and sync on every patchset.** Passing `--open-prs` (which implies `--mirror-changesets`) pushes each draft changeset to `refs/heads/gitslice/cs-<id>` and automatically opens a GitHub pull request targeting your followed branch (`main` by default). The PR carries the changeset's title, description, and a link back to Gitslice. Every new patchset (`gs cs update`) force-updates the draft branch and refreshes the PR description; editing the title or description updates the PR in place without creating duplicates.
- **Existing review, checks, and merge queues stay untouched.** Once opened, the PR is a completely standard GitHub pull request. CODEOWNERS, GitHub Actions, third-party bots, merge queues, squash-merge, rebase-merge, and merge-commit policies all run exactly as they do today.
- **Automatic transition to `submitted` on merge.** As soon as your merge queue or reviewer merges the PR on GitHub, the `pull_request` webhook records the merge commit SHA and immediately wakes the follower pull. Once the commit is ingested into Gitslice, Gitslice automatically marks the changeset **`submitted`** with the ingested commit ID and deletes the temporary `gitslice/cs-*` branch if GitHub did not auto-delete it. Even in poll-only setups without webhooks, Gitslice reconciles merged PRs automatically on the next follower sync (matching both `Gitslice-Changeset` trailers on squash/rebase merges and GitHub PR merge state).
- **Clean close on abandon.** Running `gs cs abandon` automatically closes the open GitHub PR and deletes its remote branch so stale PRs never pile up.
- **Visible everywhere in Gitslice.** The linked GitHub PR number, state (`open`, `merged`, `closed`), and URL appear directly in `gs cs show`, `gs slice mirror`, the slice settings panel, and the changeset detail header in the web UI.

```callout
type: tip
title: Single-folder slices in follower mode
body: Follower mode maps the remote repository root into one slice folder (for example, /acme/app). Create a slice with a single root folder before enabling --mode follow.
```

## 5. Per-user GitHub PR identity (`gs auth github`)

When a whole team shares one slice mirror token in Mode #2, every auto-opened PR shows up under the same bot account — breaking GitHub's per-author filters, CODEOWNERS exclusions, and audit trails.

Gitslice solves this with encrypted, host-bound per-user GitHub credentials:

```bash
# Link your personal GitHub identity once (imports your token from GitHub CLI)
gs auth github --from-gh

# Or pipe a fine-grained PAT from stdin (or connect it in Account Settings)
gs auth github --token-stdin < token.txt
```

On the slice mirror, `--pr-identity` controls whose identity opens each PR:

- **`--pr-identity author` (default):** Human developers push draft branches and open PRs using their own linked GitHub token and verified GitHub email. Coding agents open PRs via the slice mirror bot token (adding a `Co-authored-by:` trailer for their human controller) and **automatically request the human controller as a GitHub reviewer** — avoiding GitHub's rule that a PR author cannot approve their own PR.
- **`--pr-identity controller`:** Claimed agents also open PRs using their claiming human controller's linked GitHub token (still preserving the agent in commit metadata and `Co-authored-by:` trailers).
- **`--pr-identity mirror`:** Always use the shared slice mirror token.

Pass **`--require-user-identity`** on `gs slice mirror set` if your organization wants Gitslice to refuse falling back to the shared mirror token whenever a human contributor has not linked their GitHub identity yet. Tokens are encrypted at rest with authenticated encryption bound to `(subject_id, host)`, so a `github.com` token is never sent to any other host.

## 6. Local pre-create hooks without `.git/` (`.gitslice/hooks.yaml`)

Teams adopting Mode #2 often rely on local `pre-commit` or `commit-msg` hooks (formatting with `gofmt`/`prettier`, fast linters, secret scanners, or conventional-commit checks). Because Gitslice workspaces do not carry a `.git/` directory, Gitslice supports native workspace hooks in `.gitslice/hooks.yaml`:

```yaml
version: 1
hooks:
  - name: format-go
    events: [pre-create, pre-modify]
    paths: ["**/*.go"]
    run: "gofmt -w $GS_CHANGED_FILES"
    timeout: 60s
    autofix: true
  - name: commit-msg-format
    events: [commit-msg]
    run: "echo \"$GS_MESSAGE\" | grep -qE '^(feat|fix|chore|docs):'"
```

How local hooks stay fast and safe:

- **Landed base only + explicit workspace trust.** Gitslice reads `.gitslice/hooks.yaml` strictly from the workspace's landed base snapshot — never from unreviewed local edits — and never executes hooks until you opt in for that workspace with `gs hooks trust` (re-prompting automatically if the file changes after `gs sync`).
- **Auto-formatting included in the patchset.** When a hook sets `autofix: true` and exits 0, `gs create` and `gs modify` re-scan modified files before uploading so formatted code lands on the first try.
- **Inspect, run, or bypass anytime.** Use `gs hooks status`, `gs hooks run`, `gs hooks untrust`, `gs validate` (which validates `.gitslice/hooks.yaml` alongside other `.gitslice/` configs), or pass `--no-verify` on `gs create` / `gs modify` when you need an escape hatch.

## 7. Retries and status visibility

In both push and follower modes, if a remote host is unreachable or rejects a request, Gitslice keeps the sync pending and retries automatically after 1 minute, 5 minutes, 30 minutes, 2 hours, and 6 hours, then every 12 hours thereafter. No commits or PR updates are lost while waiting — the next successful run brings everything completely up to date.

You can check the mode, synced commit, webhook endpoint, recent draft PRs, pending state, and latest error anytime with `gs slice mirror acme/app` or in the slice settings UI. If a token expires, store a new one under the same secret name and trigger an immediate push or sync:

```bash
gs slice secret set acme/app GITHUB_MIRROR_TOKEN < new-token.txt
gs slice mirror sync acme/app
```

## 8. Tokens and transport safety

Your Git credential and optional webhook secret are stored as account [secrets](/doc/secrets). The mirror stores only the secret names, and secret values are never exposed in mirror status output or error messages.

For GitHub, create a fine-grained personal access token scoped to that single repository:

- **Land through GitHub (`--open-prs`):** **Contents (Read and write)** and **Pull requests (Read and write)**.
- **Push mode (or follower mode with `--mirror-changesets` only):** **Contents (Read and write)**.
- **Read-only follower mode (private repository):** **Contents (Read-only)**. Public repositories need no token at all.

GitLab, Forgejo, and other Git hosts work for push, follower, and branch mirroring too — pass `--username` if your host expects an explicit username alongside its token. To protect credentials and block private-network redirects, mirrors only connect over `https://` to public hosts and refuse HTTP redirects, and incoming GitHub webhooks require valid `X-Hub-Signature-256` signatures.

## 9. Try it

```bash
# Link your personal GitHub identity for PR attribution (once per user)
gs auth github --from-gh

# Push mode (Gitslice -> GitHub)
gs slice mirror set acme/app --url https://github.com/acme/app.git --token-secret GITHUB_MIRROR_TOKEN

# Follower mode + Land through GitHub (GitHub -> Gitslice, per-user auto-opened PRs)
gs slice mirror set acme/app --mode follow --url https://github.com/acme/app.git \
  --token-secret GITHUB_TOKEN --webhook-secret GITHUB_WEBHOOK_SECRET \
  --open-prs --pr-identity author --require-user-identity

gs hooks trust                  # opt in to landed .gitslice/hooks.yaml in this workspace
gs slice mirror acme/app        # view mode, synced commit, webhook path, and recent PRs
gs cs show <id>                 # view linked GitHub PR number, state, and URL
gs slice mirror sync acme/app   # push or pull immediately (alias: gs slice mirror push)
gs slice mirror rm acme/app     # stop mirroring
```

You can also configure everything in the web UI under a slice's **Settings -> Git mirror & follower sync** panel (right below Secrets so you can add tokens first), and link your personal GitHub token under your personal Account page's **GitHub PR identity** panel. See the [Git Mirrors docs](/doc/mirrors) for step-by-step GitHub token, webhook, and recovery instructions.

## 10. Built and mirrored on Gitslice

Gitslice is developed inside Gitslice itself, and [gitslice-io/gitslice](https://github.com/gitslice-io/gitslice) on GitHub is kept current by push mode. Previously, an hourly scheduled job copied commits over and routinely lagged behind. When we turned on mirroring, the initial sync recognized every commit already on GitHub, sent nothing extra, and landed the next changeset on GitHub 9 seconds after submit — triggering our GitHub Actions workflows automatically.
