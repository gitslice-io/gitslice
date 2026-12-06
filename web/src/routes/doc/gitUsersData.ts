export const gitTranslations: Array<[string, string]> = [
  ["Git repository", "Slice (a named projection over one or more folders)"],
  ["git clone <url>", "gs init <account>/<slice> [dir] (CoW shared cache; add --lazy for on-demand mounts)"],
  ["Working tree", "Workspace (bound to one slice, with account-rooted paths)"],
  ["Pull request", "Changeset (the review and submit unit for one slice)"],
  ["Local commit / push to PR branch", "Patchset created by gs create or updated with gs modify"],
  ["Merged commit on main", "Immutable native commit created automatically on submit"],
  ["main branch", "Latest accepted tree at refs/global/main"],
  ["git pull / git rebase", "gs sync (or set merge_on_submit: true in .gitslice/merge.yaml for non-overlapping auto-merges)"],
  [
    "Stacked branches / git rebase -i",
    "Stacked changesets (gs stack, gs up/down, gs move --up|--down|--before, gs reorder, gs restack --continue)"
  ],
  ["git stash / git reset", "gs checkpoint, gs rewind, and gs restore (in lazy workspaces)"],
  ["git tag", "gs tag create <name> / gs tag list"],
  ["git log / git blame", "gs log / gs blame <path>"],
  ["git grep / GitHub code search", "gs search <query> (plus web UI /search and MCP search_code / find_symbols / find_references)"],
  ["GitHub Actions / CI config", ".gitslice/automations.yaml"],
  ["Git hooks (.git/hooks, pre-commit, husky)", ".gitslice/hooks.yaml + gs hooks trust (bypass with --no-verify on gs create/modify)"],
  ["Git LFS (large binaries)", "Commit binaries directly — Gitslice hydrates blobs on demand (up to 256 MiB per file)"],
  ["Git submodules", "Normal folders + slices (or automatic materialization in Git follower mode)"],
  ["Clone URL", "https://gitslice.io/git/<account>/<slice>.git when Git HTTP is enabled"]
];

export const gitQuestions = [
  {
    question: "Do I still make local commits?",
    answer:
      "In normal Gitslice workflows, no. You edit files, create a changeset (gs create), update it with new patchsets if needed (gs modify), and submit it (gs submit). Gitslice creates the accepted native commit once validation passes."
  },
  {
    question: "How do I import an existing Git repository?",
    answer:
      "You do not have to migrate off GitHub to start: attach a follower mirror (--mode follow --open-prs) to keep GitHub as source of truth while landing through normal PRs. When you want to import a repo into Gitslice, run gs migrate github <owner/repo> or gs import <git-url-or-local-path> --mount /<account>/<project> (shallow by default; pass --deep and optionally --max-commits to preserve commit history with automatic resume)."
  },
  {
    question: "What happens if main moves while I'm working?",
    answer:
      "Run gs sync to bring your workspace onto the latest base and merge local edits. Folder owners can also set merge_on_submit: true in .gitslice/merge.yaml so non-overlapping stale changesets are merged server-side as a fresh patchset (re-running checks and approvals) when submitted."
  },
  {
    question: "Can I use a slice as a Go module?",
    answer:
      "Yes. Any slice with one included folder is served as the Go module gitslice.io/<account>/<slice>, rooted at that folder. Declare that module path in go.mod, tag releases with gs tag create v1.0.0, and consumers can run go get gitslice.io/<account>/<slice>@v1.0.0. For private slices, add a Gitslice token to ~/.netrc for gitslice.io and set GOPRIVATE=gitslice.io/<account>/*."
  },
  {
    question: "What replaces a pull request?",
    answer:
      "A changeset. It is scoped to one authoring slice, holds immutable patchsets as you iterate, shows inline diffs, check runs, and automation logs, and is the unit submit validation accepts or rejects."
  },
  {
    question: "Where is main?",
    answer:
      "The accepted tree lives at the native ref refs/global/main. In the web UI you will see it labeled latest or main tree."
  },
  {
    question: "Can one change touch multiple repositories?",
    answer:
      "A changeset can touch any path included in its authoring slice. Instead of coordinating multi-repo PRs, define a slice that includes all the folders you want to change atomically."
  },
  {
    question: "How do stacked changesets work when a base layer changes or lands?",
    answer:
      "Modifying a base changeset with gs modify automatically restacks open dependents on the server (stopping at the first conflicted layer so you can fix it and run gs restack --continue). Reorder layers anytime with gs move --up/--down/--before or gs reorder without force-pushing branches. When a bottom layer lands, open children automatically advance onto the landed commit and reuse passing CI checks whenever the resulting repository tree is unchanged."
  },
  {
    question: "Can I still clone with Git or keep a GitHub backup?",
    answer:
      "Yes. Read-only Git smart-HTTP cloning works via the Clone dropdown on any slice page (git clone https://gitslice.io/git/<account>/<slice>.git), and Git Mirrors support both push mode (Gitslice to GitHub) and follower mode (GitHub stays source of truth while Gitslice ingests main continuously)."
  },
  {
    question: "How are Git LFS and large binary files handled?",
    answer:
      "In native Gitslice slices, you do not need Git LFS — commit binary files directly. Blobs live in a content-addressed object store and lazy workspaces only download files they actually open, so unread binaries cost zero disk space. Current limits are 256 MiB per file for streaming uploads (64 MiB for unary reads, 100 MiB for non-LFS Git imports). When following a GitHub repository with --mode follow, Gitslice automatically detects Git LFS pointer files, downloads the real binaries via the Git LFS Batch API (up to 256 MiB per object), and preserves untouched LFS pointers on mirrored draft PR branches."
  },
  {
    question: "What about Git submodules?",
    answer:
      "In native Gitslice, commit shared or vendored code as normal folders and compose views with slices — giving atomic cross-folder commits without detached-HEAD submodule pointers. When following a GitHub repository in --mode follow, Gitslice automatically reads .gitmodules and materializes pinned submodule trees into the follower slice so builds work out of the box, while preserving untouched 160000 submodule gitlinks on mirrored draft PR branches."
  },
  {
    question: "How do local pre-commit hooks work without .git/?",
    answer:
      "Define local pre-create, pre-modify, and commit-msg hooks in .gitslice/hooks.yaml (with doublestar paths filters, timeouts, and autofix: true re-scanning). Hooks are always loaded from the landed base snapshot and require explicit opt-in per workspace via gs hooks trust. Pass --no-verify to gs create or gs modify when you need to bypass them."
  }
];
