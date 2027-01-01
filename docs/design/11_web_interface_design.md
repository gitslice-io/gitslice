# 11. Gitslice Web Interface Design

This document describes the production web application in `web/`. The CLI (`gs`)
remains the primary workspace and edit surface; the web UI provides source
browsing, rich file rendering, changeset review and diffing, slice and account
administration, agent claim/conversation flows, and documentation/blog hosting.

This document supersedes the abandoned `14_web_style_guide.md` by folding the
visual design system directly into Section 4.

Related documents:

- [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md): top-level architecture
- [03_core_api.md](03_core_api.md): Core gRPC / ConnectRPC API
- [12_account_auth.md](12_account_auth.md): Accounts, Clerk auth, CLI login, claims, and authorization
- [16_bring_your_own_agent.md](16_bring_your_own_agent.md): Agent daemon and conversations
- [18_analytics.md](18_analytics.md): PostHog analytics and `/ingest/*` proxy

## 1. Architecture & Technology Stack

| Layer | Choice | Notes |
|-------|--------|-------|
| SSR & Edge Runtime | TanStack Start + Nitro on Cloudflare Workers | Configured via `web/wrangler.jsonc` (`compatibility_flags: ["nodejs_compat"]`, static `ASSETS` binding, `RELEASES` R2 bucket binding) |
| Framework | React 18 + TypeScript | Strict TypeScript build (`tsc -b && vite build`) |
| Bundler | Vite 7 | Route-level code splitting via `lazyRouteComponent` |
| Routing | TanStack Router (`web/src/routes/router.tsx`) | Typed routes, validated search params, SSR loaders, intent preloading, scroll restoration |
| Server State & Real-Time | TanStack Query + `LiveEventsProvider` (`web/src/lib/liveEvents/`) | SSR dehydration/hydration, caching, infinite queries, and multiplexed `WatchEvents` live updates (degrading to 15s polling only when disconnected) |
| RPC Transport | ConnectRPC (`@connectrpc/connect-web`, `@bufbuild/protobuf`) | Generated TypeScript descriptors from `proto/core/v1/*.proto` isolated inside `web/src/api/` talking to the Go server's Connect HTTP API (`PUBLIC_API_BASE_URL`) |
| Authentication | Clerk (`@clerk/tanstack-react-start`, `@clerk/clerk-react`) or Self-Hosted OIDC | SSR session inspection + client auth provider; bearer token attached to ConnectRPC calls |
| Styling & UI Primitives | Tailwind CSS + `@tailwindcss/typography`, `@floating-ui/react`, `sonner`, `@tanstack/react-table` v9, `lucide-react` | Class-based dark mode (`darkMode: "class"`), Geist + Geist Mono typography (`text-2xs` scale), `<Icon>` (`24x24`, `strokeWidth=1.75`), `Card`/`Badge`/`IconButton`/`PageContainer`/`ModalDialog`, top-layer popovers (`PortalMenu`/`SelectMenu`/`InfoPopover`), `<Toaster />`, and `<DataGrid />` |
| Syntax & Rich Viewers | Shiki, `marked` + `dompurify`, `mermaid`, `@viz-js/viz`, `hyparquet`, `read-excel-file` | Plus server-rendered Markdown via `RepositoryService.RenderFile` |

### 1.1 Worker Entry & Edge Responsibilities (`web/src/server.ts`)

Before invoking the TanStack Start SSR handler, the Cloudflare Worker entry
handles edge routes directly:

1. **First-party analytics proxy (`/ingest/*`)** via `handleIngestProxy`
   (`web/src/analytics/ingestProxy.ts`) — forwards to PostHog without app
   cookies (see [18_analytics.md](18_analytics.md)).
2. **LLM docs aliases** (`llmsAliasResponse`).
3. **`go get` vanity import discovery** (`goImportResponse`,
   `sliceGoImportResponse`) backed by the API slice lookup.
4. **Release binaries** (`releaseResponse`) served from the `RELEASES` R2 bucket
   under the `releases/` prefix.
5. **Social link-preview images and account avatars** (`socialImageResponse`)
   proxied from the API and cached at the edge.
6. **Git Smart HTTP proxy** (`gitProxyTarget`) forwarding `/git/...` requests to
   the Go server.
7. **Edge page cache for anonymous visitors** (`servePage` in
   `web/src/lib/pageCache.ts`) — caches unauthenticated SSR HTML in the Workers
   edge cache keyed by build ID; authenticated requests always render fresh.

### 1.2 Data Flow

```text
Browser / Cloudflare Worker SSR
  -> ConnectRPC over HTTPS (with Clerk JWT or anonymous for public slices)
    -> Go Core API (server/ + service/)
      -> PostgreSQL metadata + Object store
```

Route loaders prefetch queries on the server during SSR via
`createServerApiClient()`, dehydrate TanStack Query state into the HTML payload,
and hydrate seamlessly on the client. All pages are lazy-loaded with
`lazyRouteComponent` so a visitor reading a slice does not download docs, blog,
diff viewer, or settings bundles.

## 2. Layout & Navigation Architecture

The app uses a **single-column top-bar shell** with **no persistent sidebar**:

```text
+----------------------------------------------------------------------+
| TopBar: BrandMark  Home | Doc | Blog   [AccountSwitcher] [Theme] [U] |
+----------------------------------------------------------------------+
| Optional Banner (e.g. VisitorBanner, ClaimsNotice)                   |
+----------------------------------------------------------------------+
| <main> (max-w-[100rem] centered content area)                        |
|   PageHeader (Breadcrumb + Title + Actions)                          |
|   Page Content                                                       |
+----------------------------------------------------------------------+
```

- **`AppShell.tsx`** (`web/src/components/AppShell.tsx`): Pure layout wrapper
  rendering `<TopBar />`, an optional banner slot, and `<main>` with responsive
  padding (`px-2 py-6 sm:px-4 md:px-8 md:py-8`) over `bg-slate-50` /
  `dark:bg-zinc-950`.
- **`TopBar.tsx`** (`web/src/components/TopBar.tsx`): Sticky/translucent header
  (`border-b border-slate-200 dark:border-zinc-800`) containing:
  - `BrandMark` + Gitslice home link (`useHomeTarget`).
  - Primary nav items: **Home**, **Changesets** (signed in), **Connect GitHub**
    (signed in), **Docs**, **Blog**, plus a global `Cmd+K` Command + SCIP Symbol
    Palette (`TopBarSearch` / `CommandPalette`, including bare `wrun_`/`run_`
    run jumps and account workflow search).
  - Right controls: `AccountSwitcher` (persisted via `localStorage` and URL
    context), `NotificationCenter` bell (persisted notifications + live pending
    claims/invitations), `ThemeToggle`, and Clerk's `<UserButton />` (or
    `OidcAccountMenu` / `AgentAccountMenu` / Sign In & Sign Up links for
    visitors). If a visitor page without Clerk UI later detects an active
    session from another tab, `reloadForClerkUi()` reloads cleanly.
- **Route layouts (`web/src/routes/layouts.tsx`)**:
  - `rootRoute` (`web/src/routes/root.tsx`): HTML shell, Clerk provider,
    `PostHogProvider`, QueryClient provider, and global error/not-found
    handling.
  - `appRoute`: Authenticated shell requiring sign-in (and username onboarding
    when needed).
  - `publicAppRoute`: Publicly accessible shell that renders for both signed-in
    users and anonymous visitors (showing `VisitorBanner` where appropriate).

## 3. Route Table (`web/src/routes/router.tsx`)

| Path | Parent Layout | Access | Page Component | Purpose |
|------|---------------|--------|----------------|---------|
| `/` | `rootRoute` | Public / Auth | `IndexPage` | Marketing landing page for visitors; signed-in live Work Inbox ("Needs your attention", `useWatchScope` + exit animations for landed/closed changesets) & slices dashboard for authenticated users (SSR prefetches `authStatusQuery`) |
| `/login`, `/login/$` | `rootRoute` | Public | `LoginPage` | Clerk sign-in flow (honors saved `returnTo`) |
| `/signup`, `/signup/$` | `rootRoute` | Public | `SignupPage` | Clerk sign-up flow (honors saved `returnTo`) |
| `/agent-login` | `rootRoute` | Public | `AgentLoginPage` | Exchanges `#key=...` fragment from `gs auth web-login` for an `HttpOnly` `gs_agent_session` cookie |
| `/cli-login` | `rootRoute` | Auth | `CliLoginPage` | Device-code CLI login approval (`CompleteCliLogin`, see [12_account_auth.md](12_account_auth.md)) |
| `/claims` | `publicAppRoute` | Public / Auth | `ClaimsPage` | Signed-out claim onboarding (saving `/claims` as `returnTo`) and signed-in pending/bulk agent ownership claiming (`ListPendingAgentClaims`, `AcceptClaim`) |
| `/invitations`, `/notifications` | `appRoute` | Auth | `InvitationsPage` / `NotificationsPage` | Pending org invitations and unified notification inbox |
| `/slices` | `appRoute` | Auth | `HomePage` | Work Inbox, account slices, shared slices, owned agents, and runner pools |
| `/slices/new` | `appRoute` | Auth | `SliceCreatePage` | Create a new slice with included paths and visibility |
| `/organizations/new` | `appRoute` | Auth | `NewOrganizationPage` | Create an organization account |
| `/connect/github` | `publicAppRoute` | Public / Auth | `ConnectGitHubPage` | Guided 3-mode GitHub setup (Explore read-only, Work alongside GitHub PRs, Native Gitslice) and personal GitHub PAT linking |
| `/accounts/$account/secrets` | `appRoute` | Auth | Redirect | Redirects to `/accounts/$account?tab=secrets` |
| `/accounts/$account` | `publicAppRoute` | Public | `AccountPage` | Public/authenticated account profile, slices, **Workflows Hub** (`?tab=workflows`: Scheduled, Manual runbooks, Triggered, Checks, paginated Recent Runs with live feed, projection problems), agents, runners, groups, people, and secrets tabs (SSR prefetches `accountProfileQuery` and `accountSlicesQuery`) |
| `/accounts/$account/workflows/$` | `publicAppRoute` | Public | `WorkflowDetailPage` | Dedicated workflow detail page (splat ID support) with capability badges, trigger/schedule/filter/runner metadata, `config_file@definition_commit` link, Run now modal, and paginated run history |
| `/slices/$account/$slice` | `publicAppRoute` | Public | `SliceDetailPage` | Unified `SliceTabHeader` browser (Code, Workflows, Access), README, rich viewers, SCIP symbol popover, blame, history, folder policy drawer, Checkout menu (SSR via `loadSliceDetail`, OpenGraph `sliceHead`) |
| `/slices/$account/$slice/issues`, `/slices/$account/$slice/issues/$number` | `publicAppRoute` | Public | `SliceIssuesPage` / `SliceIssueDetailPage` | Slice issue tracker; `<account>/home/issues` aggregates across all readable slices in `<account>` (`?exact=1` scopes to home only) |
| `/slices/$account/$slice/releases` | `publicAppRoute` | Public | `SliceReleasesPage` | Native slice tags, releases, and downloadable release assets |
| `/slices/$account/$slice/settings` | `appRoute` | Auth | `SliceSettingsPage` | Slice administration panels (SSR prefetches slice + `sliceGitMirrorQuery`) |
| `/changesets` | `publicAppRoute` | Public | `ChangesetsPage` | Cross-account personal inbox (`all_accessible`) when `?slice=` is omitted; account-aggregated across `<account>` on `<account>/home` (`?exact=1` for home only); single-slice view on child slices (SSR prefetches `changesetsListQuery`) |
| `/cs/$id` | `publicAppRoute` | Public | `ChangesetDetailPage` | Decision-first changeset review bar, compact semantic `ImpactCard` (changed symbols, signature diffs, downstream directories, peer open-changeset reference overlap alerts), linked issues strip, Files changed / Discussion & Reviews tabs, patchset versions, checks & explicit Allow secrets gate, attached agent transcripts (SSR via `loadChangesetDetail`, OpenGraph `changesetHead`) |
| `/runs/$runId` | `publicAppRoute` | Public | `RunDetailPage` (`run-detail/`) | Canonical detail view for v2 `WorkflowRun` executions (`wrun_...`) with per-source push streaming logs (8-log admission, `log_after_seq` + `run.log.gap`), declared `pipeline_steps` (including skipped steps), provenance (`config_file@definition_commit`, `runner_daemon_id`, `rerun_of`, `is_preview`, clickable `target_slice_handle`, `pinned_commit_id`), artifacts, inputs/outputs, and Cancel/Rerun controls |
| `/search` | `publicAppRoute` | Public | `SearchPage` | Full-text, frontmatter (`fm:`), and compiler-precise SCIP symbol (`sym:`, `kind:`) search |
| `/doc`, `/doc/$section` | `publicAppRoute` | Public | `DocPage` | Built-in product, Search & Code Intel, and CLI documentation |
| `/blogs`, `/blogs/$slug` | `publicAppRoute` | Public | `BlogListPage` / `BlogPostPage` | Product blog listing and articles |
| `/pricing`, `/security`, `/about`, `/changelog`, `/status`, `/privacy`, `/terms` | `publicAppRoute` | Public | Trust & marketing pages | Institutional pricing, security, changelog, system status, and legal pages |

Not-found boundaries are specialized per resource (`AccountNotFound`,
`SliceNotFound`, `ChangesetNotFound`, and fallback `PageNotFound`).

## 4. Visual Design System

The UI follows a crisp, high-density engineering aesthetic built with Tailwind
CSS:

- **Typography**:
  - Sans-serif: `Geist`, falling back to system UI fonts (`tailwind.config.*`).
  - Monospace: `Geist Mono`, falling back to `ui-monospace` / `SFMono-Regular` /
    `Menlo` — used for paths, commit/changeset handles, diffs, blame gutters,
    and code blocks.
  - Antialiased rendering (`-webkit-font-smoothing: antialiased`,
    `text-rendering: optimizeLegibility`) and `scrollbar-gutter: stable` to
    prevent horizontal layout shift across views of varying heights.
- **Color Palette (Light & Dark Mode)**:
  - **Light mode** (`:root`): slate/zinc neutral surfaces (`bg-slate-50` page
    canvas `#f8fafc`, `bg-white` cards/panels, `text-zinc-900` / `text-zinc-950`
    primary text, `text-slate-600` secondary text, `border-slate-200` borders).
  - **Dark mode** (`:root.dark`, toggled via `ThemeToggle.tsx` with `class`
    strategy): zinc neutral surfaces (`bg-zinc-950` page canvas `#09090b`,
    `bg-zinc-900` elevated cards, `text-zinc-100` / `text-zinc-50` primary text,
    `text-zinc-400` secondary text, `border-zinc-800` borders).
  - **Accent**: sky-blue (`sky-500` / `sky-600`, selection highlight
    `rgb(14 165 233 / 0.22)` in light mode and `rgb(56 189 248 / 0.28)` in dark
    mode) for interactive links, focus rings, active tabs, and primary actions.
  - **Borders & Elevation**: 1px crisp borders (`border-slate-200` /
    `dark:border-zinc-800`) define structure rather than heavy drop shadows.
- **Timestamps (`web/src/components/Timestamp.tsx`, `web/src/lib/time.ts`)**:
  - Rendered in the viewer's local time zone and locale after hydration (UTC
    date during SSR to avoid hydration mismatch), with full timestamp + zone on
    hover.

## 5. Key Page & Feature Designs

### 5.1 Slice Detail & Rich File Viewers (`/slices/$account/$slice`)

`SliceDetailPage` displays the slice's directory tree, inline README, file
viewers, commit history drawer, blame view, and folder policy drawer. Search params (`?path=...&at=...`) address any file, directory, or
commit inside the slice.

#### Rich File Viewers (`web/src/components/source/`)

| Viewer | File(s) | Capabilities |
|--------|---------|--------------|
| **Source Code** | `SourceCodeViewer.tsx`, `highlight.ts` | Shiki syntax highlighting with dual light/dark themes (`--shiki-dark` CSS vars), line numbers, line-range selection, copy/raw actions |
| **Markdown** | `MarkdownViewer.tsx`, `useRepoImageLoader.ts` | Server-rendered READMEs via `RepositoryService.RenderFile` (`server/internal/markdown`: goldmark GFM + bluemonday sanitization) for instant SSR without shipping DOMPurify to the Worker; client-side `marked` + `DOMPurify` for opened `.md` files; `<picture>` theme resolution and authenticated repo-relative image loading (`data-repo-image`, `data-repo-srcset`); Preview / Raw toggle |
| **Diagrams** | `DiagramViewer.tsx` | Mermaid (`mermaid`) and Graphviz DOT (`@viz-js/viz`) rendering with Preview / Raw toggle |
| **Parquet** | `ParquetViewer.tsx`, `DataTable.tsx` | Client-side Parquet inspection via `hyparquet` rendered in a sortable/filterable data table |
| **Excel / Spreadsheets** | `SheetViewer.tsx`, `TableViewer.tsx` | `.xlsx` via `read-excel-file` and CSV/TSV tabular views with header-row toggle and row/column counts |
| **Structured Data & Notebooks** | `JsonViewer.tsx`, `JsonTree.tsx`, `JsonLinesViewer.tsx`, `StructuredViewer.tsx`, `NotebookViewer.tsx` | Interactive JSON tree, JSONL, YAML/TOML structured inspection, and Jupyter `.ipynb` rendering |
| **Logs, Media & Binary** | `LogViewer.tsx`, `ImageViewer.tsx`, `MediaViewer.tsx`, `BinaryViewer.tsx` | Log formatting, images, audio/video media, and binary metadata fallback |
| **Blame** | `BlameView.tsx`, `BlameGutter.tsx` | Line-level commit and changeset attribution backed by `RepositoryService.BlameFile` |

#### Folder Policy Drawer & Manual Workflow Modal (`web/src/routes/slice-detail/` & `web/src/components/workflows/`)

- **`FolderPolicyDrawer.tsx`** displays a read-only summary of effective
  ancestor-inherited folder policies at the head of main: path owners,
  governing checks (linking to producer workflows), merge policy
  (`merge_on_submit` and path rules), file schemas, and effective secrets
  (with a link to the slice Workflows tab).
- **`RunWorkflowModal.tsx`** (used by **`WorkflowCard.tsx`**) opens when
  triggering manual workflows requiring typed `WorkflowInputSpec` inputs,
  secret visibility disclosure, and explicit confirmation.

#### History Drawer

- Uses slice-scoped `RepositoryService.ListCommits` and
  `ChangesetService.ListChangesets` (publicly readable on public slices).
- Commits linked to a changeset (`Commit.changeset_id`) open directly to
  `/cs/<id>?file=<path>`.

#### Mobile Folding (`web/src/components/MobileDetails.tsx`)

On phones (below the `lg` breakpoint), an open file or folder starts with its
chrome folded so the content appears first on screen:

- A sticky bar shows `← Files`, the file/folder name, and a **Details** toggle.
- Folded until toggled open: breadcrumb, slice links, full path, commit SHA,
  History and file action menus, viewer metadata (path/type/line count), and
  table row/column counts with header switch.
- View-switching controls (e.g. Preview / Raw) remain visible.
- Navigating to another path resets details to folded.

### 5.2 Slice Settings (`/slices/$account/$slice/settings`)

`SliceSettingsPage` enforces a clear permission split via
`useSlicePermissions`:

- **Account owners & admins** (`isAccountAdmin`) can edit:
  1. **Description** (`SliceDescriptionPanel.tsx` → `SetSliceDescription`)
  2. **Merge on Submit** (`SliceMergeOnSubmitPanel.tsx` → `SetSliceMergeOnSubmit`)
  3. **Slice Definition** (`SliceDefinitionSettingsPanel.tsx` → `UpdateSliceDefinition` with optimistic concurrency via `expected_definition_hash`, visibility, included paths, rename, archive/unarchive, delete/retire)
  4. **Runner Pool** (`SliceRunnerPanel.tsx` → assign/remove CI & workflow runners for the slice)
  5. **Folder Policy & Secrets** (link to `/accounts/$account?tab=secrets`)
  6. **Git Mirror** (`SliceGitMirrorPanel.tsx` → mirror URL, token secret selector, branch, username, sync status, "Push now", pause/resume, diverged comparison + matching-tree/overwrite reconciliation, alert dismissal, and "Stop mirroring")
- **Slice admins** (`canAdmin`, including external users or `@account/group`
  slice admins) can manage:
  - **Slice Members** (`SliceMembersPanel.tsx` → add/update/remove user, agent,
    and `@account/group` members with `reader`, `contributor`, `writer`, or
    `admin` roles).

### 5.3 Changeset Detail (`/cs/$id`)

`ChangesetDetailPage` is publicly readable when the authoring slice is public
and provides full review workflows for signed-in users:

- **URL resolution**: Accepts short 10-hex changeset handles, canonical IDs, or
  landed commit IDs (redirecting commit IDs to the canonical `/cs/<handle>`
  URL). Clear error states distinguish not-found, sign-in-required (private
  slice), and no-access (linking to `/claims` for unclaimed agents).
- **Patchset timeline & rebase checkpoints**: Horizontal timeline with explicit
  `From` / `To` selectors and click-target controls calling `DiffChangeset` in
  place (keeping the previous diff visible without route reloads or scroll
  resets) to compare any two patchsets or base checkpoints. When a rebase
  (`restack`, `sync`, `submit_merge`, or base-commit/base-tree change) moves
  the base, a distinct rebase base checkpoint (`base:<patchset_id>`) is
  inserted on the timeline so reviewers can diff between bases as well as
  between any base and any patchset.
- **Review, Comment Deep-Links & Checks**: Inline and general comments (with SSR and client loader prefetching of `reviewThreadsQuery` and `changesetReviewsQuery` for accurate initial Discussion counts, mobile-safe inline comment prose wrapping in `UnifiedDiff`, and notification deep-links via `?file=<path>&thread=<id>`, `?tab=discussion&thread=<id>`, and `?focus=comment` that uncollapse target files/resolved threads and scroll to/highlight `#review-thread-<id>`), approvals (controller-aware with human-approval requirements), check verdicts and workflow run logs, submit requirements, base-changeset links for stacked changesets, and submit / abandon / rerun actions.
- **Live updates**: Subscribes via `LiveEventsProvider` (`WatchEvents`) for real-time changeset, check verdict, workflow run, and review updates (degrading to 15s fallback polling only when disconnected).
- **Mobile folding**: Below `lg`, starts with only the one-line title, status,
  review actions, and a Details toggle above the diff; Details unfolds
  breadcrumb, handle/author, description/base, patchsets, checks, and
  submit-blocked notes. The changed-file tree acts as the primary diff
  navigator on mobile.

### 5.4 Accounts, Runners, Secrets, Claims & CLI Login

- **`/accounts/$account`** (`AccountPage`): Public/member profile with avatar
  (`AccountAvatar.tsx` backed by `GET /avatars/{account}.png`), bio/profile
  editing, account slices, members/invitations/groups (`AccountPeople.tsx`,
  `PendingInvitations.tsx`), account-level runner pool
  (`AccountRunnerPanel.tsx`), and registered runners (`RunnersList.tsx`).
- **`/runs/$runId`** (`RunDetailPage` + `web/src/routes/run-detail/`):
  Canonical lazy-loaded run detail page for unified v2 `WorkflowRun` executions
  (`wrun_...` via `WorkflowService.GetRun` + `WatchEvents`), supporting direct
  deep-linking, SSR-safe ticking elapsed duration (`LiveElapsedDuration`),
  sequenced live log streaming (stick-to-bottom scroll, copy/download,
  `RunArtifactsStrip`, pipeline child `/runs/<step_id>` links), Cancel, and
  Rerun (including single-step retries). Public SSR HTML responses use
  version-stamped `caches.default` keys via `CF_VERSION_METADATA.id`
  (`x-gitslice-page-cache-build`) to prevent post-deploy asset skew.
- **`/runners/$daemonId`** (`RunnerStatsPage`): Dedicated runner throughput,
  pass/error rate, queue and execution latency percentiles (p50/p95), time-series
  chart, and per-check breakdown backed by `RunnerService.GetRunnerStats`.
- **`/accounts/$account?tab=secrets`** (`/accounts/$account/secrets` redirects here): Account owners and
  admins create, rotate, and delete folder-scoped secrets
  (`AccountSecretsPanel.tsx`, `SecretForm.tsx`). Values are write-only and
  never returned to the browser.
- **`/claims`** (`ClaimsPage`): Displays pending agent ownership claims matched
  by the signed-in user's verified email (Clerk or self-hosted OIDC), supports
  opaque `?claim=<subject_id>` deep links (redacted in PostHog analytics URLs),
  shows wrong-account guidance when signed into a different email, and allows
  one-click or bulk claiming (`AcceptClaim`) alongside `OwnedAgents.tsx`.
- **`/cli-login`** (`CliLoginPage`): Device-code approval screen for `gs auth login`
  — validates the user code and calls `CompleteCliLogin` so the polling CLI
  receives a service JWT.
