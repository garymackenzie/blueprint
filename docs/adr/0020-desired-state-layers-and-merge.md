# ADR-0020: Layer desired state as named entries merged by explicit overrides

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue/PR:** #29 (stacked PRs: these ADRs; types and parsing; validation and selectors; merge; schema, examples and CLI)
- **Plan:** §3.2, §3.3, §3.4
- **Extends:** ADR-0003, ADR-0010

## In plain English

The desired state is a handful of YAML files: one default for the whole fleet, any number of groups, and optional files for single sites and clusters. The more specific file wins.

- Groups pick their sites by the site labels that already exist (`region=asia`, `k8s=k3s`), so nobody lists sites by hand.
- Every list is a set of named entries: packages by name, sysctls by key, charts by release. Changing one entry, dropping an inherited one, or saying "this must NOT be installed" is one line each.
- A higher level can lock a value. A lower level that tries to change it gets a validation error naming both files and lines, never a silent override.
- Only what you write is checked. Everything else on the machine is left alone unless you say it must be absent, or you mark a namespace as exclusively Blueprint's.

## Context

#29 asks for the data model that the renderer (#31), the drift engine (#33), fingerprints (#34) and the heatmap (#36) build on, and for a spike on merge semantics: strategic merge, JSON patch or explicit overrides. Constraints:

- **Invariant 1 / ADR-0003:** merging and comparing are plain, deterministic code. Same input, byte-identical output (#31), so fingerprints and caches are stable.
- **Invariant 8:** every record carries `fleet/site/cluster[/node]`.
- Operators are not all Kubernetes experts. They must be able to predict the result of a change by reading the files, without knowing hidden schema metadata.
- Agents already report observed state as `{layer, apiVersion, kind, namespace, name}` resources (ADR-0010). Desired items must map onto those keys.

## Decision

1. **Scopes.** Four document kinds: `Global` (one per fleet), `Group`, `Site`, `Cluster`. The chain for a cluster is Global, then every matching Group in ascending `priority` (then by name), then its Site, then its Cluster. There is no node level: per-node differences are selected inside a scope, such as firmware baselines keyed by the node's reported `vendor/model`.
2. **Group membership** is a label selector on the site's inventory labels: `matchLabels` plus `matchExpressions` (`In`, `NotIn`, `Exists`, `DoesNotExist`). An empty selector is invalid (use Global for "everything"). Groups are one level deep; a site may be in several.
3. **Merge: explicit overrides over keyed collections.**
   - Every collection is a map keyed by a natural key (package name, sysctl key, unit name, file path, chart release, manifest ID, invariant name, `vendor/model`). Maps merge by key, recursively.
   - A scalar set at a more specific level replaces the inherited one.
   - A typed list (kernel args, `ignore`, `versions`) is replaced whole.
   - Free-form values (Helm values, embedded Kubernetes manifests, distribution and CNI config, BIOS attributes) deep-merge as maps. In them a list whose items all have a string `name` merges by `name` (containers, env, volumes); any other list is replaced.
4. **Two kinds of deletion.** `ensure: absent` means "must not exist", so its presence is drift. `remove: true` on an entry means "no longer managed from this level down": the inherited entry is dropped and nothing is checked.
5. **Locks.** A scope lists paths in `locks:`, for example `os.sysctls[net.ipv4.ip_forward]` or `labels[blueprint.io/approval]`. A lower scope that sets anything at, under or above a locked path, or removes it, fails with both positions. Only the scope that declared a lock (or a higher one, by editing that scope) lifts it.
6. **Conflicts are errors.** Two matching groups with the same `priority` that set the same path to different values make the render fail for that site, naming both sources. There is no alphabetical tie-break.
7. **Matching observed state.** A rendered item matches an observed resource on `{group, kind, namespace, name}`, not the API version or the agent's layer. The drift layer comes from the desired section (`firmware`, `os`, `kubernetes`, `cni`/`csi`, `operators`, `workloads`). The cluster agent reports the Cilium DaemonSet under `workloads`, yet its drift belongs to `cni`.
8. **Open world.** Only fields written in the desired state are compared; `ignore: [paths]` on a manifest skips fields that legitimately differ (an autoscaler's `spec.replicas`). An observed item with no desired entry is drift only when an entry says `ensure: absent`, or inside a namespace marked `exclusive: true`.
9. **Versions.** Packages take an exact version or `>= version` (RPM ordering); Kubernetes the same with its own ordering. Firmware takes an exact `version` or a `versions` one-of list. Vendor strings such as HPE's `U54 v2.42 (03/12/2026)` have no general ordering; "at least" comes with the P6 vendor drivers.
10. **Policy labels are data in the scope files**, versioned and audited with them: `blueprint.io/approval` (`always`, `usually`, `rarely`, `never`) and `blueprint.io/maintenance-window` (for example `sat,sun 01:00-05:00 Asia/Tokyo`, several separated by `;`). The most specific scope wins. Other `blueprint.io/*` keys are rejected, and the inventory site-label API refuses `blueprint.io/*` keys so there is one source. Enforcement is P4; that `never` needs an admin is checked when a revision is created (#30).
11. **Managed files** are compared by SHA-256 and only for world-readable files: a root-only file is reported as an HMAC under a per-host salt (ADR-0013), which the hub can't reproduce.

## Alternatives considered

- **Kubernetes strategic merge patch:** list behaviour depends on per-field `patchMergeKey` tags and `$patch` directives an operator can't see in the file. Silent last-write-wins on conflicts. We keep its one good idea, merging named lists by name, for free-form Kubernetes content only.
- **JSON Patch (RFC 6902):** paths use array indices, so when a higher level inserts an entry a lower patch silently hits the wrong item. Unreadable to write by hand. A tool (the P8 Change Assistant) can still produce our format.
- **JSON merge patch (RFC 7386) as the base:** lists are always replaced, so adding one package means restating them all, and `null` meaning "delete" is easy to write by accident.
- **Alphabetical tie-break between groups:** deterministic but surprising; an error that asks for a priority is clearer.
- **Closed world (everything not listed is drift):** a host has a thousand packages and a cluster hundreds of objects nobody wrote down; every report would be noise.

## Consequences

- Merging is a few hundred lines of pure Go in `pkg/desired`, and "explain which scope set this value" (#31, #36) falls out of it.
- Free-form maps can't delete an inherited key in v1; a lower scope can only change it. If that hurts, add an explicit directive, not `null`.
- Agents report a trimmed body (ADR-0011): a desired field the agent never reports (Helm `valuesContent`, env values) can't be checked. #33 must say so instead of reporting false drift.
- The simulator still reports some kinds and layers differently from the real agent; #114 must line them up before the seeded scenarios (#37).
