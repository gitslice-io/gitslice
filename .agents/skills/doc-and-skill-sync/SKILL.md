---
name: doc-and-skill-sync
description: Synchronize CLI reference, web docs, TOC, design docs, public SKILL.md, and blog posts when user-facing CLI, config, or workflow surfaces change.
---

# Documentation & Skill Sync Checklist

Use this skill whenever a change adds or alters user-facing CLI commands/flags, `.gitslice/*.yaml` configs, or major workflows. Update every affected surface in the **same changeset**.

## 1. CLI Command or Flag (`cli/`, `cli/internal/cmd/`)

- Update `web/src/routes/doc/cliReferenceData.ts` in the sibling `gitslice/web` slice (`//gitslice/web`) so every public command and alias is documented (checked by `cli/doc_parity_test.go`).
- Update the matching doc page under `web/src/routes/doc/` and its sidebar/TOC entry in `web/src/routes/doc/docData.ts` (checked by `web/src/routes/DocPage.test.tsx`).
- Update `docs/design/04_cli_design.md` (and any feature-specific `docs/design/*.md`, following `docs/design/AGENTS.md`).
- Update `web/public/SKILL.md`, `//gitslice/plugins/gitslice/skills/gitslice/SKILL.md` (must remain byte-identical, verified by `TestDistributableGitslicePluginBundleValidAndSynced`), and `web/public/llms.txt` if the command or flag changes how agents operate Gitslice.

## 2. `.gitslice/*.yaml` Config Schema

- Update `proto/config/v1/` (with `//` doc comments and `(file_doc)`/`(field_doc)` YAML options) and `contracts/configvalidate/` (`validate.go`, `convert.go`, `validate_test.go`).
- Run `make proto` (or `(cd contracts && GOWORK=off go generate ./configvalidate)`) to regenerate `web/src/routes/doc/configReferenceData.generated.ts`, and update `web/src/routes/doc/configExamples.ts` / `docData.ts` if adding a new config file (checked by `contracts/configvalidate/doc_parity_test.go`).
- Update `web/public/SKILL.md`, `//gitslice/plugins/gitslice/skills/gitslice/SKILL.md`, `web/public/llms.txt`, `//gitslice/plugins/gitslice/hooks/hooks.json`, and the matching `docs/design/*.md` and `AGENTS.md` files (in place, per `docs/design/AGENTS.md`).

## 3. Major Workflow or Feature Launch (Blog & Landing Pages)

- Update or add relevant posts under `web/src/routes/blog/content/` (`gitslice/web`).
- Use user-facing product language only — `web/src/routes/blog/renderPost.test.ts` fails if posts mention internal infra (`Cloud Run`, `Cloudflare Workers`, `Cloud Build`, `scale to zero`) or link to invalid doc section IDs.
- Update public landing/trust pages (`web/src/routes/LandingPage.tsx`, `LandingHeroTerminal.tsx`, `landing/**`, `PricingPage.tsx`, `SecurityPage.tsx`, `ChangelogPage.tsx`, `web/src/lib/socialMeta/shared.ts`) when headline capabilities, CLI verbs, or benchmarks change.

## 4. Changeset Description & Design Docs

- For meaningful architecture, data model, validation, concurrency, API, or test changes, capture the goal, key decisions/tradeoffs, verification findings, and exact verification commands in the changeset description (`gs create --description ...`), and update the relevant `docs/design/*.md` in place per `docs/design/AGENTS.md` (never append dated rollout/phase logs).

## 5. Verify All Parity Tests

```bash
(cd cli && GOWORK=off go test -count=1 . -run "TestPublicCommandsAreDocumentedInCLIReference|TestSchema|TestDistributableGitslicePluginBundleValidAndSynced")
(cd contracts && GOWORK=off go test -count=1 ./configvalidate -run TestSupportedConfigsAreDocumentedInWebDocs)
(cd ../web && TZ=UTC pnpm exec vitest run src/routes/DocPage.test.tsx src/routes/blog/renderPost.test.ts src/routes/LandingPage.test.tsx src/routes/SiteTrustPages.test.tsx src/lib/socialMeta.test.ts)
(cd ../web && pnpm run build)
```
