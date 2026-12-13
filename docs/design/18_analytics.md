# 18. Product Analytics (PostHog)

## Goal

Add a **unified product-analytics event pipeline** across the web app and the
Go server so we can answer product questions (who signs up, which slices get
created, how far changesets get through submit/merge, where users drop off)
against **one identity per user**. This is product/behavioral analytics — it is
**not** engineering observability. The existing Prometheus layer
(`server/internal/metrics`, `server/observability.go`) stays as-is and owns
traces/latency/error metrics; analytics is a separate, additive concern.

Decisions locked for the MVP:

- **Vendor: PostHog Cloud.** Fully usage-based, 1M events/mo free, unlimited
  seats, first-class JS **and Go** SDKs, and a self-host exit kept open. No
  vendor lock beyond a thin interface (below).
- **Server is authoritative for domain events.** Submit/merge/create and auth
  are emitted from Go, where they are truthful and adblock-proof. The web emits
  UI intent + pageviews only. Nothing is counted on both surfaces.
- **Clerk user id is the join key.** The same `distinct_id` (Clerk subject id)
  is used by web and server so events land on one person.
- **Off by default.** When the API key env var is unset (local, tests, CI) the
  client is a no-op. Analytics is dark-launchable — no key, no calls.

## Design principles

1. **One event taxonomy, two SDKs.** Event names and property keys are defined
   once (a Go const block and a mirrored TS const map). Web and server must not
   drift, or the joins break.
2. **Authoritative events server-side, intent events client-side.** The server
   sees the truth for `changeset_submitted` / `changeset_merged` /
   `slice_created`; the browser sees UI intent the server can't (clicks, views,
   navigation). Never double-count the same action on both surfaces.
3. **Non-blocking.** Analytics must never block or fail an RPC or a render.
   Server capture is buffered and flushed asynchronously; web capture is
   client-only and best-effort.
4. **Swappable backend.** All server emission goes through an
   `analytics.Client` interface, mirroring how `server/internal/metrics` wraps its
   sinks. Replacing PostHog (or adding a warehouse fan-out) is a one-file change.
5. **Privacy first.** No PII (Clerk email/name) in event properties unless
   explicitly intended. Region and consent decided before launch, not after.

## Identity model

- **Anonymous → identified.** Before login the web SDK uses an anonymous
  `distinct_id`. On login (`web/src/auth/ClerkAuthProvider.tsx`) we call
  `posthog.identify(clerkUserId)` and `posthog.alias()` so pre-login activity
  merges into the user.
- **Server distinct id.** Server events use `authctx.SubjectID(ctx)` (the Clerk
  subject id) as `distinct_id` — identical to the web's identified id, so the
  two streams unify with no extra mapping table.
- **CLI.** `gs` actions that hit authenticated RPCs are attributed server-side
  by the same subject id automatically (no separate CLI SDK needed for v1).

## Server design (`server/internal/analytics`)

Package shaped like `server/internal/metrics`:

```go
package analytics

type Event struct {
    Name       string
    DistinctID string
    Props      map[string]any
}

type Client interface {
    Capture(ctx context.Context, e Event)
    Identify(ctx context.Context, distinctID string, props map[string]any)
    Close() error
}
```

- **`posthog` impl** wraps `github.com/posthog/posthog-go`, buffered with async
  flush; `Capture` never blocks the caller.
- **`noop` impl** returned when `GITSLICE_POSTHOG_API_KEY` is empty — used by tests,
  local dev, and CI. This is the default.
- **Construction lives in `server/`** (wiring-only per AGENTS.md); services
  receive the `analytics.Client` interface, never the concrete type.

### Emission points

- **Interceptor (coarse, opt-in).** In `server/observability.go`, alongside
  `grpcMetricsUnaryInterceptor`, an analytics interceptor emits an event only
  for an allowlisted set of domain-event methods (not every RPC — that is noise
  and cost). Pulls the actor from `authctx.SubjectID(ctx)`.
- **Service-layer (precise).** The authoritative domain events are emitted in
  `server/service/` at the point the write succeeds:
  `slice_created`, `changeset_submitted`, `patchset_pushed`,
  `cli_login_completed`, `agent_registered`, `agent_claimed` (with
  `changeset_merged` and `auth_login` defined in the taxonomy and deferred).

## Web design

- `posthog-js`, initialized **client-side only** (guard `typeof window` and
  `!import.meta.env.SSR`) — the app is TanStack Start with SSR, so init happens
  client-side after hydration, never during SSR.
- **Deferred loading (`web/src/analytics/idle.ts`).** `loadPostHog()` waits for
  `afterPageLoad()` (`window` `load` + `requestIdleCallback` with a 1500 ms
  timeout fallback) before dynamically importing `posthog-js`, so analytics
  never competes with initial page render or script loading.
- A `PostHogProvider` mounted in `web/src/routes/root.tsx`, keyed off
  `import.meta.env.VITE_POSTHOG_KEY` / `VITE_POSTHOG_HOST`.
- **Manual pageviews, automatic pageleave & exception capture:**
  `capture_pageview` is disabled because TanStack Router navigation fires
  `$pageview` explicitly, while `capture_pageleave: true` and
  `capture_exceptions: true` stay enabled so PostHog records `$pageleave` on
  unload/visibility change and uncaught client exceptions automatically.
- **UI-intent events only** via `posthog.capture(...)`. Domain events
  (submit/merge/create) are NOT captured here — the server owns them.

## Event taxonomy (v1)

| Event | Emitted by | Key props |
|---|---|---|
| `$pageview` | web | route path |
| `slice_viewed` | web | slice id |
| `install_cmd_copied` | web | `source` |
| `doc_cta_clicked` | web | `source`, `target` |
| `mobile_cta_clicked` | web | `source`, `target` |
| `slice_created` | **server** | slice id |
| `changeset_submitted` | **server** | changeset id |
| `patchset_pushed` | **server** | changeset id, patchset id |
| `cli_login_completed` | **server** | — |
| `agent_registered` | **server** | — |
| `agent_claimed` | **server** | — |
| `client_active` | **server** | `client_name`, `client_version`, `client_os`, `client_arch` |
| `deprecated_rpc_called` | **server** | `method`, `client_name`, `client_version`, `client_os`, `client_arch` |
| `changeset_merged` | **server** _(deferred)_ | changeset id |
| `auth_login` | **server** _(deferred)_ | method |

Names and prop keys are declared once in Go (`server/internal/analytics/events.go`)
and mirrored (plus web-only UI CTA events) in `web/src/analytics/events.ts`.

**CLI version telemetry & policy enforcement (`contracts/clientversion`):**

- Every `gs` CLI, runner, and `mountd` gRPC connection sends a structured
  `User-Agent` (`gitslice-{cli,runner,mountd}/<ver> (<os>/<arch>)`).
- Server interceptors record Prometheus counters
  (`gitslice_client_requests_total`, `gitslice_deprecated_rpc_requests_total`,
  `gitslice_client_version_policy_total`), emit debounced PostHog
  `client_active` + `Identify` and `deprecated_rpc_called` (`AgentService/*`)
  events, and enrich existing service events with client metadata.
- Operators can warn or enforce minimum CLI versions via
  `GITSLICE_WARN_CLI_VERSION`, `GITSLICE_MIN_CLI_VERSION`, and
  `GITSLICE_CLI_DEPRECATION_MESSAGE` (exempting dev builds, `Health`, and
  `ReleaseService`), surfacing deprecation warnings on CLI stderr.

**Implementation notes:**

- Domain event emission is **service-layer** — each domain write emits its event
  when the operation succeeds, guarded by a real `authctx.SubjectID`. Client
  version activity (`client_active`) and deprecated RPC usage
  (`deprecated_rpc_called`) are recorded by the gRPC/Connect client-version
  interceptor with debouncing.
- `changeset_merged` is **deferred**: merge completion happens in the
  publish/storage flow, not a clean service-layer method. `auth_login` is
  **deferred**: web login has no distinct server-side completion signal in the
  current auth methods (`ChooseUsername` is idempotent onboarding). Both remain
  in the taxonomy for when a correct home exists.

## Ingestion / anti-adblock

Ingestion is proxied first-party through the web Cloudflare Worker
(`web/src/analytics/ingestProxy.ts`, hooked in `web/src/server.ts`) so events
survive adblockers. Requests to `/ingest/static/*` are forwarded to the PostHog
assets host (with static asset caching) and `/ingest/*` to the ingestion host,
stripping the `/ingest` prefix and app cookies. `VITE_POSTHOG_HOST` points at
the first-party path (`https://<domain>/ingest`).

## Configuration

| Surface | Var | Kind | Where it is set |
|---|---|---|---|
| Web | `VITE_POSTHOG_KEY`, `VITE_POSTHOG_HOST` | **build-time** (embedded by Vite) | `../.env.staging` / `../.env.prod`, sourced by `web/scripts/deploy.sh` |
| Web | `VITE_POSTHOG_ENV` | build-time | auto-set by `deploy.sh` from the deploy target; rarely set by hand |
| Server | `GITSLICE_POSTHOG_API_KEY`, `GITSLICE_POSTHOG_HOST` | runtime | server runtime env |
| Server | `GITSLICE_POSTHOG_ENV` | runtime | server runtime env (`production` / `staging`) |

Unset key ⇒ no-op client on both surfaces.

**One project, tagged by environment.** We use a **single PostHog project** for
all environments and stamp every event with an `environment` property
(`production` / `staging` / `development`) so they can be split in analysis. The
web registers it as a super property (rides on every event, `$pageview`
included); the server injects it into every captured event's properties. The
env value is derived automatically — `deploy.sh` sets `VITE_POSTHOG_ENV` from the
deploy target, and the server reads `GITSLICE_POSTHOG_ENV` from its runtime
environment — so there is nothing per-event to remember. Filter or break down by
`environment` in PostHog to isolate `agenttools.dev` (staging) from
`gitslice.io` (production).

> **Important:** the web vars are `VITE_*` build-time values baked in during
> `vite build` — they do **not** go in `wrangler.jsonc` (whose `vars` are
> `PUBLIC_*` runtime Worker values). `deploy.sh` sources the per-env file with
> `set -a`, so any `VITE_POSTHOG_*` present there flows into the build
> automatically. They are optional, so — unlike the Clerk keys — `deploy.sh`
> does not require them.

### Deploy checklist (per environment)

1. Create the PostHog project (staging vs prod); note the **public project key**
   and pick the region (US/EU).
2. **Web:** add `VITE_POSTHOG_KEY` (and `VITE_POSTHOG_HOST` = the `/ingest`
   proxy URL) to `../.env.staging` / `../.env.prod`. Redeploy via
   `pnpm run deploy:staging` / `deploy:production`.
3. **Server:** set `GITSLICE_POSTHOG_API_KEY`, `GITSLICE_POSTHOG_ENV`
   (`production` / `staging`), and optional `GITSLICE_POSTHOG_HOST` on the
   server; redeploy.
4. **Reverse proxy (`/ingest/*`):** implemented in the web Worker
   (`web/src/analytics/ingestProxy.ts`, hooked in `web/src/server.ts`). It
   forwards `/ingest/static/*` → the PostHog assets host and `/ingest/*` → the
   ingestion host, strips the prefix and app cookies, and caches static assets.
   To enable it, set `VITE_POSTHOG_HOST=https://<domain>/ingest`. Defaults to the
   US region; for an EU project set `VITE_POSTHOG_UPSTREAM_HOST=eu.i.posthog.com`
   and `VITE_POSTHOG_UPSTREAM_ASSETS_HOST=eu-assets.i.posthog.com`.
5. **Verify** on staging, then set a per-product **billing limit** in
   PostHog as a backstop.

## Non-goals (v1)

- Engineering observability / tracing — stays on Prometheus + `server/internal/metrics`.
- Session replay, feature flags, experiments, surveys — available in PostHog but
  out of scope until the event pipeline is proven.
- A separate CLI analytics SDK — CLI actions are attributed server-side.
- Warehouse fan-out / CDP — the `analytics.Client` interface leaves room, but
  not built now.
