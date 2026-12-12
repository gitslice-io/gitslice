# Auto-Fix Issue #{{event.issue.number}}: {{event.issue.title}}

You are running inside an isolated disposable workspace of `gitslice:gitslice` triggered by the `auto-fix` label on issue #{{event.issue.number}}.

## Issue Details
- **Title:** {{event.issue.title}}
- **Author:** {{event.issue.author}}
- **Description:**
{{event.issue.body}}

## Instructions
1. Read `AGENTS.md` and inspect the relevant packages before editing.
2. Reproduce the bug or implement the requested fix with focused, idiomatic Go code and unit tests (`go test -race`).
3. Keep changes minimal and strictly scoped to the issue. Run `gofmt -l` and `go vet` on modified packages.
4. Create a **draft changeset** (`gs create --title "..." --description "Fixes #{{event.issue.number}}\n\n..."`) — do NOT submit directly; leave the draft changeset for CI and maintainer review.
5. If a product or architecture choice is ambiguous, escalate via `gs decision create` instead of guessing.
