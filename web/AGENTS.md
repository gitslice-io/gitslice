# Web App Agent Guide (`web/`)

Scoped rules and commands for the Gitslice TanStack Start / Vite / Nitro SSR web frontend.

## Package Manager & Layout

- **Always use `pnpm`** (pinned `pnpm@11.5.0`, `pnpm-lock.yaml`). Never run `npm` or commit `package-lock.json`.
- `src/routes/` — routed pages; `src/routes/doc/` holds docs pages + `docData.ts` + `cliReferenceData.ts`; `src/routes/changeset-detail/` holds changeset detail panels; `src/routes/blog/content/` holds blog markdown posts.
- `src/components/` — shared UI components.
- `src/api/types.ts` — re-exports domain API types from `src/api/types/*.ts`.
- `src/gen/` — generated Connect/Protobuf-ES v2 stubs from `proto/core/v1/*.proto` (never edit by hand; regenerate via `make proto` from repo root — see `.agents/skills/proto-change/SKILL.md`).
- `public/vendor/` & `.output/` — copied vendor assets (`scripts/copy-vendor.mjs` via `predev`/`prebuild`) and Nitro build output; do not hand-edit or search inside them.

## Scoped Build & Test Commands

Run from `gitslice/web/`:

```bash
# Type-check, copy vendor assets, and build SSR + client bundles
pnpm run build

# Full Vitest unit suite (always set TZ=UTC to avoid local-timezone flakiness)
TZ=UTC pnpm test

# Scoped single-file Vitest run
TZ=UTC pnpm exec vitest run src/routes/routerChunks.test.ts
TZ=UTC pnpm exec vitest run src/routes/DocPage.test.tsx
TZ=UTC pnpm exec vitest run src/routes/blog/renderPost.test.ts
```

## Key Invariants & Local Gotchas

- **Main-chunk bundle budget (`src/routes/routerChunks.test.ts`):**
  - Never statically import routed pages at the top of `src/routes/router.tsx`; load them through `lazyRouteComponent(() => import("./FooPage"), "FooPage")`.
  - Only `ChooseUsernamePage`, `NotFoundPage`, and `RouteErrorPage` belong in `stayInMainChunk`.
  - Never import helper functions from a `*Page.tsx` file into `router.tsx` (e.g. `sortedPatchsets` from `ChangesetDetailPage`) — extract shared helpers into their own module so they don't drag the page into the main chunk.
- **SSR hydration (`React #418` / `#422`):**
  - Do not render time-dependent strings (`Date.now()`, `"3h ago"`) on initial SSR if client hydration can compute a different value.
  - Keep SSR and client auth initialization aligned: in `src/auth/AppAuthProvider.tsx`, `initialOidcSession !== undefined` (including explicit `null` from `rootData?.oidcSession`) counts as loaded so signed-out SSR does not mismatch or fire a redundant `401` probe to `/auth/oidc/token`.
  - Guard `window`, `document`, and `localStorage` access inside effects or client-only branches.
- **Docs & blog parity:**
  - Any new doc page or heading under `src/routes/doc/` must match `docData.ts` (`DocPage.test.tsx`).
  - Public blog posts (`src/routes/blog/content/`) must use user-facing language — `renderPost.test.ts` rejects internal infra terms (`Cloud Run`, `Cloudflare Workers`, `Cloud Build`, `scale to zero`) and broken doc links.

## Playwright E2E Scripts

```bash
# Public SSR/navigation/stale-chunk smoke (desktop + mobile)
E2E_BASE_URL=http://localhost:8080 E2E_TARGET=selfhost pnpm run test:e2e:public

# Full self-hosted browser E2E (OIDC SSO, gs auth login approval, slice/diff, logout)
E2E_BASE_URL=http://localhost:8080 E2E_SERVER_ADDR=localhost:8080 E2E_TARGET=selfhost pnpm run test:e2e:selfhost

# Production read-only smoke
pnpm run test:smoke:prod
```

For full Docker Compose + browser E2E setup, load `.agents/skills/selfhost-e2e/SKILL.md`.
