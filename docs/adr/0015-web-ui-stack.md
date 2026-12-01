# ADR-0015: Build the web UI with React, TypeScript and Vite, embedded in the hub

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #27 (PR 3 of 4)

## In plain English

Blueprint has a web interface that shows the fleet live: a world map of sites, their health, and every cluster and machine down to individual packages and pods. It's built with the most common modern web tools (React), so it can grow into plan reviews, drift heatmaps and approvals.

It ships inside the hub program itself, so there's nothing extra to install. You sign in with an API token, and the hub then keeps you signed in with a secure browser cookie for 12 hours.

## Context

#27 asks for a fleet list and map, drill-down from site to cluster to node, per-layer state, connection status and staleness, all working at 2k sites. The product owner wants it slick and reactive from day 1, for demos. Later phases add much richer screens: plan review with diffs and the model's rationale, drift heatmaps, change requests and the audit log (PLAN §3.2).

CLAUDE.md allows build tooling beyond Go and Make only with an ADR. A JavaScript toolchain is such tooling.

## Decision

1. **Stack.** React 19 and TypeScript (strict), built with Vite.
   - Tailwind CSS for styling.
   - TanStack Query for data fetching and live refresh.
   - React Router for pages.
   - d3-geo, topojson-client and world-atlas for the map.
   - lucide-react for icons.

   All versions are exact in `web/package.json`, with a committed lockfile.
2. **Embedded in bp-hub.**
   - `make ui` builds `web/` into `internal/hub/webui/dist`, which `bp-hub` embeds with `go:embed` and serves at `/`. Any path that isn't a file gets the app (client-side routes).
   - A plain `go build` without Node still works: the hub then serves a page explaining how to build the UI, and the API and CLI are unaffected.
   - The container image always includes the UI, from a Node stage in the Dockerfile.
3. **Live, not hand-refreshed.** Views poll the read API: summary, sites and site detail every 5 seconds, resources every 15. A "Live · updated Ns ago" indicator shows freshness. Server-pushed events can replace polling later without changing the screens.
4. **Map without third parties.** The world outline is bundled; there are no map tiles or external hosts. That works offline and in air-gapped hubs, and site locations never leak to a tile provider. A site is placed from its `lat`/`lon` labels, set with `PATCH /api/v1/sites/{fleet}/{site}/labels`; `bp-sim` sets them for demos.
5. **Sign-in and security:**
   - The user pastes an API token (ADR-0014), and `POST /api/v1/session` returns a session cookie. The cookie is random, stored only as a hash, HttpOnly, `SameSite=Strict`, `Secure` over HTTPS, and lasts 12 hours.
   - A session dies with its token, whether revoked or expired. Expired sessions are swept hourly.
   - **CSRF:** cookie-authenticated requests must carry the `X-Blueprint-UI` header. Browsers won't send it cross-site without a CORS preflight, and the hub allows none.
   - **CSP:** `default-src 'self'`, no inline scripts, no third-party hosts, `frame-ancestors 'none'`. Inline style attributes are allowed, since React sets some, but they can't run code.
   - Observed state is rendered as text, never HTML (invariant 7); a test checks this.
6. **Supply chain.**
   - Node is pinned (`web/.nvmrc`, Dockerfile `NODE_VERSION`).
   - `npm ci --ignore-scripts`, so no package runs code at install.
   - Exact versions and the lockfile only.
   - `npm audit --omit=dev --audit-level=high` in CI.
   - Few runtime dependencies (9). Dev-only tools never reach the bundle.
7. **CI:** `make ui-check` (typecheck, Vitest, audit, build) runs as its own job and reports the bundle size. The dev-fleet job checks that the hub image serves the UI, that sign-in works, and that simulated sites are on the map.

## Alternatives considered

- **Server-rendered Go templates with no JavaScript build:** no new toolchain, but neither slick nor reactive, and plan review, diffs and heatmaps would be painful to build later.
- **htmx or Alpine, vendored:** livelier than templates, but it scales poorly to rich, stateful screens, and has no type checking.
- **Svelte or Vue:** both fine. React has the largest ecosystem (components, diff viewers, charts) and the most people who can work on it.
- **A separate UI service or container:** one more thing to deploy and secure. Embedding keeps the hub one binary.
- **Map tiles (OpenStreetMap, Mapbox):** they need internet access, leak site locations, and add a third party.

## Consequences

- Contributors to the UI need Node 22+. Go-only contributors don't: `make build` works without it, and CI builds the UI.
- The UI only uses the public read API, so everything it shows is also available to the CLI and to integrations.
- Each new screen picks a minimum role and lives with the same CSP. Anything that would need inline scripts or external hosts needs an ADR.
- npm dependencies need watching (audit in CI; Dependabot can be added).
