---
title: Mirror or follow any GitHub repository with one slice setting
dek: Push every Gitslice landing and tag to GitHub, or run in follower mode so GitHub stays the source
  of truth while agents read from lazy workspaces and open PR branches — with zero flag-day migration.
date: 2026-11-14
readingMinutes: 6
category: Git Compatibility
tags:
  - git
  - feature
keywords:
  - Gitslice
  - Git mirror
  - follower mode
  - GitHub webhook
  - GitHub backup
  - automatic Git push
  - lazy workspaces
  - Git synchronization
  - fast-forward push
  - zero vendor lock-in
imageAlt: Slice Git mirrors supporting both push mode (Gitslice to GitHub) and follower mode (GitHub to
  Gitslice with webhooks and draft PR branches)
highlights:
  - Push or follow mode
  - GitHub webhook sync
  - Zero flag-day switch
---

Teams adopting Gitslice generally sit in one of two places:

- **Gitslice as source of truth (`--mode push`):** your code lands on Gitslice, and you want an automatic, up-to-date copy on GitHub as an independent backup, for people browsing where they already look, or to run GitHub Actions workflows.
- **GitHub as source of truth (`--mode follow`):** you want to try Gitslice alongside existing GitHub pull requests, required checks, and merge queues without a flag-day switch. Gitslice continuously ingests GitHub `main` so agents can use [lazy workspaces](/doc/lazy) immediately, while direct submits to `main` are blocked.

Both modes are configured on any slice with one setting — no cron job to schedule, no sync script to maintain, and nothing to keep running on your laptop.

```compare
title: Push mode vs. Follower mode
columns:
  - Capability
  - Push mode (--mode push)
  - Follower mode (--mode follow)
rows:
  - - Source of truth for main
    - Gitslice
    - GitHub / remote Git host
  - - Sync direction
    - Gitslice -> Git (fast-forward only)
    - Git -> Gitslice (first-parent deltas)
  - - Trigger
    - Every landing and new tag
    - GitHub push webhook + periodic poll
  - - Direct gs submit to main
    - Allowed
    - Blocked (prevents split-brain)
  - - Draft PR branches (--mirror-changesets)
    - Optional
    - Optional (land through GitHub PRs)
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

If your team already has a working GitHub pull request workflow and merge queue, switching everything on day one is a non-starter. Follower mode lets you keep GitHub `main` as the single source of truth while giving humans and coding agents instant [lazy workspaces](/doc/lazy) over Gitslice:

```bash
gs slice secret set acme/app GITHUB_TOKEN < token.txt
gs slice secret set acme/app GITHUB_WEBHOOK_SECRET < webhook.txt

gs slice mirror set acme/app \
  --mode follow \
  --url https://github.com/acme/app.git \
  --token-secret GITHUB_TOKEN \
  --webhook-secret GITHUB_WEBHOOK_SECRET \
  --poll-interval 30 \
  --mirror-changesets
```

```mermaid
flowchart LR
  GH["GitHub main"] -->|"push webhook / poll"| GS["Gitslice follower slice"]
  GS -->|"lazy workspaces"| AG["Coding agents & devs"]
  AG -->|"gs create (draft changeset)"| BR["GitHub gitslice/cs-* branch"]
  BR -->|"PR checks & merge queue"| GH
```

How follower mode behaves:

- **Instant webhook wakeups plus polling fallback.** Configure a GitHub `push` webhook pointing to `https://gitslice.io/git/webhooks/github/<account>/<slice>` with the same HMAC secret you stored in `--webhook-secret`. Every push to the followed branch triggers an immediate sync, while pushes to other branches (including mirrored draft branches) are ignored. A lightweight periodic poll (default 60 seconds, configurable with `--poll-interval`) self-heals any missed webhook delivery and transfers nothing when `main` has not moved.
- **Fast initial onboarding and incremental ingestion.** Initial sync ingests the branch tip cleanly so large repositories onboard quickly. Subsequent syncs replay first-parent commits as incremental file deltas, preserving original authors, timestamps, commit messages, and `Git-Commit` metadata. If someone force-pushes the remote branch, Gitslice recovers automatically via a snapshot diff instead of getting stuck.
- **Direct submits to `main` are blocked.** While a slice is in follower mode, direct `gs submit` (and stack submits) targeting paths in that slice are rejected so Gitslice and GitHub can never drift apart.
- **Draft changesets and PR branches still work.** Pair `--mode follow` with `--mirror-changesets` and every `gs create` or `gs modify` pushes a draft branch (`refs/heads/gitslice/cs-<id>`) to GitHub. Your team reviews and merges it through existing GitHub PR checks and merge queues, and the follower ingests the merged commit right back into Gitslice.
- **Git LFS and submodules work out of the box.** Follower mode automatically detects Git LFS pointer files, downloads the real binaries via the Git LFS Batch API (up to 256 MiB per object), and materializes pinned `.gitmodules` submodules into the follower slice so builds reading through lazy workspaces run with no `git-lfs` or `git submodule update` on developer laptops. When `--mirror-changesets` pushes a draft PR branch back to GitHub, untouched LFS pointers and submodule entries are preserved verbatim so PR diffs stay focused on your actual edits. (For native Gitslice repos, you can simply commit large files and vendored folders directly — see [For Git Users](/doc/git-users).)
- **Zero-reimport promotion when you are ready.** If you later decide to make Gitslice your primary landing path, switch the same mirror from `--mode follow` to `--mode push`. Gitslice keeps the synced commit anchor and resumes pushing to GitHub with no re-import.

```callout
type: tip
title: Single-folder slices in follower mode
body: Follower mode maps the remote repository root into one slice folder (for example, /acme/app). Create a slice with a single root folder before enabling --mode follow.
```

## 4. Retries and status visibility

In both push and follower modes, if a remote host is unreachable or rejects a request, Gitslice keeps the sync pending and retries automatically after 1 minute, 5 minutes, 30 minutes, 2 hours, and 6 hours, then every 12 hours thereafter. No commits are lost while waiting — the next successful run brings everything completely up to date.

You can check the mode, synced commit, webhook endpoint, pending state, and latest error anytime with `gs slice mirror acme/app` or in the slice settings UI. If a token expires, store a new one under the same secret name and trigger an immediate push or sync:

```bash
gs slice secret set acme/app GITHUB_MIRROR_TOKEN < new-token.txt
gs slice mirror sync acme/app
```

## 5. Tokens and transport safety

Your Git credential and optional webhook secret are stored as account [secrets](/doc/secrets). The mirror stores only the secret names, and secret values are never exposed in mirror status output or error messages.

For GitHub, create a fine-grained personal access token scoped to that single repository:

- **Push mode (or follower mode with `--mirror-changesets`):** **Contents (Read and write)**.
- **Read-only follower mode (private repository):** **Contents (Read-only)**. Public repositories need no token at all.

GitLab, Forgejo, and other Git hosts work too — pass `--username` if your host expects an explicit username alongside its token. To protect credentials and block private-network redirects, mirrors only connect over `https://` to public hosts and refuse HTTP redirects, and incoming GitHub webhooks require valid `X-Hub-Signature-256` signatures.

## 6. Try it

```bash
# Push mode (Gitslice -> GitHub)
gs slice mirror set acme/app --url https://github.com/acme/app.git --token-secret GITHUB_MIRROR_TOKEN

# Follower mode (GitHub -> Gitslice)
gs slice mirror set acme/app --mode follow --url https://github.com/acme/app.git \
  --token-secret GITHUB_TOKEN --webhook-secret GITHUB_WEBHOOK_SECRET --mirror-changesets

gs slice mirror acme/app        # view mode, last synced commit, webhook path, and errors
gs slice mirror sync acme/app   # push or pull immediately (alias: gs slice mirror push)
gs slice mirror rm acme/app     # stop mirroring
```

You can also configure everything in the web UI under a slice's **Settings -> Git mirror & follower sync** panel (right below Secrets so you can add tokens first). See the [Git Mirrors docs](/doc/mirrors) for step-by-step GitHub token, webhook, and recovery instructions.

## 7. Built and mirrored on Gitslice

Gitslice is developed inside Gitslice itself, and [gitslice-io/gitslice](https://github.com/gitslice-io/gitslice) on GitHub is kept current by push mode. Previously, an hourly scheduled job copied commits over and routinely lagged behind. When we turned on mirroring, the initial sync recognized every commit already on GitHub, sent nothing extra, and landed the next changeset on GitHub 9 seconds after submit — triggering our GitHub Actions workflows automatically.
