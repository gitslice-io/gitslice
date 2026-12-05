---
name: doc-and-skill-sync
description: Synchronize CLI reference, web docs, TOC, design docs, public SKILL.md, and blog posts when user-facing CLI, config, or workflow surfaces change.
---

# Documentation & Skill Sync Checklist

Use this skill whenever a change adds or alters user-facing CLI commands/flags, `.gitslice/*.yaml` configs, or major workflows. Update every affected surface in the **same changeset**.

## 1. CLI Command or Flag (`internal/cli/`)

- Update `web/src/routes/doc/cliReferenceData.ts` so every public command and alias is documented (checked by `internal/cli/doc_parity_test.go`).
- Update the matching doc page under `web/src/routes/doc/` and its sidebar/TOC entry in `web/src/routes/doc/docData.ts` (checked by `web/src/routes/DocPage.test.tsx`).
- Update `docs/design/04_cli_design.md` (and any feature-specific `docs/design/*.md`, following `docs/design/AGENTS.md`).
- Update `web/public/SKILL.md` if the command or flag changes how agents operate Gitslice.

## 2. `.gitslice/*.yaml` Config Schema

- Update `proto/config/v1/` (with `//` doc comments and `(file_doc)`/`(field_doc)` YAML options) and `internal/configvalidate/` (`validate.go`, `convert.go`, `validate_test.go`).
- Run `make proto` (or `go generate ./internal/configvalidate`) to regenerate `web/src/routes/doc/configReferenceData.generated.ts`, and update `web/src/routes/doc/configExamples.ts` / `docData.ts` if adding a new config file (checked by `internal/configvalidate/doc_parity_test.go`).
- Update `web/public/SKILL.md` (when agent-relevant) and the matching `docs/design/*.md` (in place, per `docs/design/AGENTS.md`).

## 3. Major Workflow or Feature Launch (Blog)

- Update or add relevant posts under `web/src/routes/blog/content/`.
- Use user-facing product language only — `web/src/routes/blog/renderPost.test.ts` fails if posts mention internal infra (`Cloud Run`, `Cloudflare Workers`, `Cloud Build`, `scale to zero`) or link to invalid doc section IDs.

## 4. Changeset Description & Design Docs

- For meaningful architecture, data model, validation, concurrency, API, or test changes, capture the goal, key decisions/tradeoffs, verification findings, and exact verification commands in the changeset description (`gs create --description ...`), and update the relevant `docs/design/*.md` in place per `docs/design/AGENTS.md` (never append dated rollout/phase logs).

## 5. Verify All Parity Tests

```bash
go test -count=1 ./internal/cli -run "TestPublicCommandsAreDocumentedInCLIReference|TestSchema"
go test -count=1 ./internal/configvalidate -run TestSupportedConfigsAreDocumentedInWebDocs
(cd web && TZ=UTC pnpm exec vitest run src/routes/DocPage.test.tsx src/routes/blog/renderPost.test.ts)
(cd web && pnpm run build)
```
