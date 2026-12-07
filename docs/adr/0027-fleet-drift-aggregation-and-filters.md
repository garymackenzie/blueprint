# ADR-0027: Aggregate a fleet's drift on the hub, filter it by desired-state group and site label, and leave fingerprints and ownership to #34 and #35

- **Status:** accepted
- **Date:** 2026-12-07
- **Issue/PR:** #36 (stacked PRs: this ADR, migration 0016 and the render store; store filters and aggregates; API; `bp drift list`; web heatmap; web site rows; web detail page)
- **Plan:** §3.2 (UI and CLI: drift heatmap by layer)
- **Extends:** ADR-0015, ADR-0024, ADR-0026

## In plain English

The drift engine (ADR-0026) keeps one report per cluster, and one per site's machines outside a cluster. #36 shows them as a heatmap: rows are groups of sites, columns are the six layers (firmware, OS, Kubernetes, CNI/CSI, operators, workloads), and each cell says how many targets have drift there.

- The hub adds the numbers up and the browser only draws them, so a fleet of 20,000 sites costs one query, not 20,000 downloads.
- Rows are desired-state groups ("asia", "k3s-small") by default, because that is where the file that probably needs changing lives. Any site label (region, store type) works too.
- Lists and the heatmap can be narrowed by group, by site label, by layer and state, and to stale or invalid targets.
- Answers are cached for 10 seconds on each hub replica, well inside the engine's 60-second goal.
- Shared drift ("these 300 sites have the same problem", #34) and drift on resources another tool manages (#35) are not part of this; the API and the screens have a reserved place for them.

## Context

ADR-0026 stores `drift_reports` with the layer summaries as `jsonb` and a few sort columns, and #33 serves one target's report or a page of summaries. #36 asks for a heatmap of sites by layers, filterable by group, label and fingerprint, a detail view with expected against actual and where the expected value was set, and `bp drift list`.

- A group is a label selector resolved at render time (ADR-0021). Which groups a target is in is recorded only inside its rendered body (`scopes`, e.g. `"Group asia"`), stored as bytes.
- Site labels live in `sites.labels` (`jsonb`).
- Scale: 20k targets per fleet, several people with the page open, several hub replicas.
- Invariant 7: report values are cluster data. The UI renders them as text only.
- Fingerprints (#34) and ownership (#35) don't exist yet.

## Decision

1. **Scopes beside the body** (migration 0016). `rendered_bodies` gains `scopes text[]`, written by the render store from the body's `scopes` and backfilled from existing bodies. Bodies are immutable per digest and there is one per distinct chain (hundreds, not 20k), so the column never goes stale and needs no GIN index.
2. **Group membership comes from the current render.** A group filter joins `drift_reports` to `rendered_targets` and `rendered_bodies` on the target, not on `drift_reports.render_digest`: a desired-invalid report's render digest is the digest of its problems, and old bodies are pruned. Desired-invalid targets have no body, so they match no group; aggregates count them separately as `invalid`.
3. **One shared filter** for every list-like call (the list, the heatmap, the facets, the CLI): `layer`, `state`, `group` (repeatable, any of), `label=KEY=VALUE` (repeatable, all of; the rule of `PATCH .../labels`), `status`, `stale`, at most 8 groups and 8 labels. `fingerprint` is reserved and refused with 400 until #34.
4. **The hub aggregates.** `GET /api/v1/drift/{fleet}/heatmap?by=group|label:KEY|none` returns rows of six cells counting targets (drifted, unknown only, clean), drift items and failed invariants with the worst severity, in one SQL statement over the fleet's reports. A target in two groups counts in both rows; targets in none form `(no group)` (or `(no label)`). At most 200 rows; the rest are summed into `(other)`. `GET .../facets` gives the filter bar's groups and label values with counts, and `GET /api/v1/drift` the totals of each fleet the caller sees. All are viewer-only and fleet-scoped like #33's routes.
5. **A per-replica cache.** The heatmap and facets are cached for 10 s per (fleet, normalised query), at most 128 entries, owned by the handlers (no package globals, clock injected). Each request first probes the fleet's report count and newest `changed_at` (one index read on the new `drift_reports (fleet_id, changed_at)` index); an entry computed at another probe is recomputed at once, so the 10 s only applies while nothing changes. Responses carry an `ETag` that hashes the content (not the probe: a site label change moves no report but can move rows), and honour `If-None-Match`.
6. **Rows are targets** (Q2 = A): one row per cluster and one per site's loose machines, site name first, as `bp drift show` addresses them. The default heatmap grouping is the desired-state group, with any site label as a switch (Q3 = A).
7. **The UI** (ADR-0015) draws the heatmap as a CSS grid, loads target rows 200 at a time (at most 5,000 in the page), diffs expected against actual with a small line LCS, and renders every report value as React text. No new dependency.
8. **Hooks for #34 and #35** (Q1 = A). #34 adds `drift_reports.fingerprints`, implements `Filter.Fingerprint` and the `fingerprints` routes, and makes `/facets` return `fingerprints`, which is how the UI knows to show the fingerprint filter. #35 adds `Entry.Ownership` and `LayerSummary.External`; the detail page shows an ownership column only when an entry carries the field, and #35 decides whether the heatmap colours fixable drift only.

## Alternatives considered

- **Aggregate in the browser:** 20k summaries per poll per viewer, and the page gets slower as the fleet grows.
- **Store each target's groups in `drift_reports`:** a write to every report when a group's selector changes, and a second copy of what the render already knows.
- **Read group membership out of the body bytes at query time:** decoding up to a megabyte per distinct body on every heatmap request.
- **A materialised per-fleet rollup refreshed on `bp.drift.changed`:** more moving parts than one cached query needs at 20k targets. It is the next step if the 20k test or production timing says so, with no API change.
- **One row per site, merging its clusters:** hides which cluster drifted and doesn't match the reports (Q2).

## Consequences

- The heatmap costs one aggregate per fleet and filter per 10 s per replica, however many people watch it; polls in between are answered with 304.
- A target in several groups counts in each of their rows, which the UI says.
- Targets with invalid desired state can't be grouped until fixed; they are counted and shown separately.
- Rows of a live list can move between pages while drift changes, as on the sites list.
- If group fan-out makes the aggregate slow, the rollup above replaces the query behind the same endpoint.
