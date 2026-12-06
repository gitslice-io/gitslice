export const conceptCards = [
  {
    title: "One monorepo per account",
    description:
      "Every account (/nic, /acme) has one unified monorepo. Checks, automations, path owners, and secrets live on folders inside it and cascade downward — regardless of which slice you use to edit them."
  },
  {
    title: "Slices (Views)",
    description:
      "A slice is a named view over one or more subdirectories under /<account>/<dir> (the account root /<account> and /<account>/.gitslice/** are reserved for <account>:home). Declarative settings (description, included paths, Git mirror) live in /<account>/.gitslice/slices/<slice>.yaml, while visibility and member roles stay in Slice Settings. CLI commands accept account/slice and account:slice interchangeably."
  },
  {
    title: "Workspaces",
    description:
      "A workspace is bound to one slice and places files at their full account-rooted paths (for example, ~/work/payments/acme/payments/...). Use gs init for a copy-on-write shared-cache checkout or gs init --lazy for an on-demand mount (macOS NFSv3, Linux FUSE 3)."
  },
  {
    title: "Changesets and patchsets",
    description:
      "A changeset is the review and landing unit for one authoring slice (cross-slice changesets are intentionally disallowed). Each update via gs modify uploads a new immutable patchset, keeping revision history and re-running applicable checks."
  },
  {
    title: "Dependent changesets",
    description:
      "Break large features into small, reviewable changesets that stack inside a slice. Inspect with gs stack, navigate with gs up / gs down / gs top / gs bottom, reorder with gs move --up|--down|--before or gs reorder, resolve conflicts bottom-up with gs restack --continue, and land an entire path in one gs submit."
  },
  {
    title: "Folder-scoped submit gates",
    description:
      "Before a changeset lands, the server enforces folder-level required checks (.gitslice/automations.yaml), path-owner and require_human rules (.gitslice/owners.yaml), plus any slice-level settings. Once accepted, Gitslice publishes an immutable native commit on refs/global/main."
  }
];

export const lifecycleSteps: Array<[string, string]> = [
  ["Draft", "Iterate locally and upload patchsets with gs create and gs modify."],
  ["Pending publish", "Submit validation passed; queued to land on main."],
  ["Submitted", "Included in the accepted tree as a native commit."],
  ["Abandoned", "Closed without landing via gs cs abandon; history stays inspectable."]
];

export const mergePolicyRows: Array<[string, string]> = [
  [
    "ast (default)",
    "3-way line merge with built-in 48-language AST/structural auto-merge fallback and post-merge validation (supports optional recheck: [...] checks)."
  ],
  [
    "line",
    "Strict 3-way line merge only (disables AST auto-merge for matching paths)."
  ],
  [
    "union",
    "Combines both sides' line additions (useful for append-only files such as go.sum)."
  ],
  [
    "newest",
    "Takes the newer incoming version without attempting a text merge (useful for generated artifacts such as *.pb.go)."
  ],
  [
    "recheck",
    "Allows merging, then requires listed verification checks on every merged patchset before submit."
  ],
  [
    "regenerate",
    "Skips text merge and runs your regenerator command on gs sync, or via a CI check with automatic patchset writeback on merge_on_submit."
  ],
  [
    "fail",
    "Never auto-merges when both sides modified the file (ideal for database migrations or hand-curated files)."
  ]
];

export const sliceRoles: Array<[string, string]> = [
  ["reader", "Read files, inspect history, and clone via Git HTTP when enabled."],
  [
    "contributor",
    "Propose changesets and upload patchsets. CI checks run without secrets until a writer or admin allows the patchset."
  ],
  ["writer", "Submit changesets, approve reviews, create tags, and run CI with secrets."],
  [
    "admin",
    "Everything a writer can do, plus manage slice members (slice settings, runners, and secrets remain with account owners and admins)."
  ]
];
