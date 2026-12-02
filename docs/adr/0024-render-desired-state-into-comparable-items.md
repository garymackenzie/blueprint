# ADR-0024: Render each target's desired state into checkable items, on the hub, with Helm compared at release level

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue/PR:** #31 (stacked PRs: this ADR; set index and explain trace; node items; cluster items; render; storage; service, API and CLI)
- **Plan:** §3.2, §3.5, §3.7
- **Extends:** ADR-0003, ADR-0010, ADR-0020

## In plain English

For every cluster, and for every site's nodes that haven't joined a cluster, the hub merges the desired-state files that apply into one checklist. Each line of the checklist names an object the agents report (a package, a sysctl, a Deployment, a HelmChart), the fields to check, how to compare them ("at least version 9.6", "this image tag"), and which file set the value.

- Each checklist has a fingerprint (a SHA-256 of its bytes). The drift engine skips a cluster whose fingerprint and observed state haven't changed.
- Sites that share the same files share the same checklist, so 20k clusters come down to far fewer distinct checklists, stored once each.
- Firmware and OS lines are worked out once per cluster and checked on every node in it.
- A broken checklist (two groups that disagree, a missing field) marks only that site as "desired state invalid", with the file and line. It is never drift.
- Helm charts are checked at the release level in v1: which chart, which version, from which repository, into which namespace. Rendering chart templates into objects waits for the artifact cache (P5).
- A value the agents can't see (Helm values, environment values, Longhorn settings, root-only files) is listed as "not checked", never as drift.

## Context

#31 merges the layers of ADR-0020 into a concrete desired state per target, deterministically, with an explanation of which file set each value, for 20k clusters. #33 compares the result with observed state (ADR-0010). Constraints:

- **Invariant 1 / ADR-0003:** rendering is plain code and never calls a model; same input, same bytes.
- **What agents report is not what operators write.** A sysctl is written `{value: "1"}` and reported `{configured, live}`; a unit's `enabled: true` is reported `state: enabled`; a package's `version: ">= 9.6p1"` is compared with a reported `versions` list; a firmware baseline applies to every component of a class whose name matches a glob, on nodes of one vendor and model. The cluster agent reports a fixed list of kinds, trimmed (ADR-0011): no Services, no Secrets, no Helm values.
- The only allowed distributions are k3s and rke2 (ADR-0021 schema), and both run helm-controller: a `helm.cattle.io/HelmChart` object per release, whose `chart`, `version`, `repo` and `targetNamespace` the cluster agent already reports.
- The artifact cache (P5) doesn't exist yet. Rendering chart templates needs the chart files, and many charts generate random certificates and passwords, which would break determinism.
- Scale: about 20k clusters and 100k+ nodes. Measured: resolving one target from the retail examples takes about 0.45 ms, and `Set.Chain` scans every document for every target.

## Decision

1. **Targets.** A target is `fleet/site/cluster`, or `fleet/site` for a site's nodes with no cluster (the existing `desired.Target`). There is no per-node render: node-level items (firmware, OS, the Kubernetes distribution) carry `nodes: each` and, for firmware, the vendor and model they apply to; #33 checks them against every node agent of the target.
2. **Items.** `internal/hub/render` turns `desired.Effective` into a sorted list of `Item`s:
   - `key {group, kind, namespace, name}` as agents report it (ADR-0020 §7), or a `match` (kind, class, name glob) for firmware components;
   - `layer` from the desired section, so the Cilium DaemonSet that the agent reports under `workloads` is `cni`/`csi` drift;
   - `ensure` (present or absent);
   - `expect`: the fields to compare, each with a path in the observed body, an operator (`equal`, `atLeast` with RPM or Kubernetes ordering, `oneOf`, `containsAll`, `imageTag`) and the scope, file and line that set it;
   - `ignore`: observed paths not compared;
   - `unchecked`: desired paths no agent reports, with the reason.
   The mapping from desired sections to observed kinds lives in `internal/hub/render`, not `pkg/desired`, because it depends on what the agents report. A test runs the cluster agent's own report functions over rendered objects so the two can't drift apart.
3. **CNI and CSI** map to well-known objects through a table (for example cilium: `DaemonSet kube-system/cilium` image tag and `ConfigMap kube-system/cilium-config`).
4. **Helm at release level.** A chart entry becomes an expected `helm.cattle.io/HelmChart` named after the release in `kube-system`, with `spec.chart`, `spec.version`, `spec.repo` and `spec.targetNamespace` (an `oci://` repository goes into `spec.chart`). Values are listed as unchecked. Blueprint installs charts through helm-controller (P4), so what it installs is what it can see. Chart digests are optional now and become required when templating arrives.
5. **Rendered body and digest.** A target's rendered body leaves out its site and cluster names, so targets with the same chain of documents have byte-identical bodies. It holds the items, the policy labels, the effective invariant configuration (#32), the exclusive namespaces and the chain of scopes. Its digest is the SHA-256 of its canonical JSON (sorted keys, items sorted by key). Bodies are stored once per digest; each target row points at a digest.
6. **Errors.** A target whose documents don't merge cleanly gets status `invalid` with the located problems and no body. #33 reports no drift for it, and the UI keeps the last report greyed out, labelled "desired state invalid since …".
7. **When.** The render service renders a fleet's targets when its head revision changes (#30's `bp.desired.head.<fleet>`), when a site's labels change or a cluster or node appears (debounced about 5 s), and on demand. Within one revision it memoizes by chain signature. It publishes `bp.render.<fleet>.<site>.<cluster|_>` only when a target's digest or status changes.
8. **Explain.** Each expected field carries the scope that won. The full chain (which scopes set, overrode, removed or locked a value) is computed on demand by `desired.Set.Trace`, for the CLI (`bp desired explain`) and the drift detail view; the heatmap tooltip shows the winner only.
9. **Determinism.** `internal/hub/render` joins `pkg/desired` and `internal/hub/drift` under depguard's `deterministic-core` rule. Its core is pure; the revision store, inventory, Postgres and NATS sit behind interfaces it defines.

## Alternatives considered

- **Render Helm templates on the hub with the Helm SDK now:** the chart files would come from a cache that doesn't exist yet. Random certificates and secrets make output differ between renders. The agent doesn't report values or most of the kinds a chart creates, so the extra objects would mostly be "not checked". It also roughly doubles the hub binary (a program with only Helm's template engine is 52 MB, against a 27 MB hub). Kept for P5 behind a `ChartRenderer` interface.
- **Shell out to the `helm` binary:** the hub image is distroless, and the hub would depend on the version of a separate binary. Same determinism problems.
- **Render on the agent:** breaks the agent's 50 MiB budget, and the agent would decide part of its own desired state.
- **Render per node:** 100k+ renders, and the result would depend on observed facts (vendor and model) instead of only the revision and labels.
- **Store a full body per target:** 20k copies of mostly identical bodies per revision. Storing by digest keeps one copy per distinct checklist, and gives #34 matching inputs.
- **Compute on the fly only, store nothing:** drift reports could not point at the exact desired state they were computed against, and every hub replica would render separately.
- **Put the item mapping in `pkg/desired`:** that package is the public desired-state model; the observed shapes belong to the agents.

## Consequences

- No new dependency. `helm.sh/helm/v4` (pre-approved) waits for templating in P5 (follow-up issue).
- P4 must install charts through helm-controller HelmChart objects.
- Longhorn settings (`csi.longhorn.settings`) are "not checked" until the cluster agent reports `settings.longhorn.io` (follow-up issue).
- Adding a kind to the cluster agent's watch list, or a field to what it reports, needs the matching change in the render tables; the cross-check test fails otherwise.
- A desired-state document change, a label change and an inventory change each cause at most one render pass per fleet; the cost is measured by a benchmark at 20k targets.
