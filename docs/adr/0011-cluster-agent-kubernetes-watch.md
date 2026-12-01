# ADR-0011: Watch the cluster with client-go informers that cache only what is reported

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #23 (three PRs: reporting and redaction, the watch, CNI/CSI/operator detection and footprint test)

## In plain English

The cluster agent keeps an eye on its Kubernetes cluster and tells the hub what is there: nodes, storage, operators, Helm charts and workloads. It only ever reads; it can't change anything, and it is never allowed to read Secrets.

To stay small enough for a Raspberry Pi, it remembers a short, cleaned-up summary of each object (with passwords and tokens blanked out), not the whole object. It sends changes to the hub about once a second.

## Context

PLAN §3.1 and #23 need the cluster agent to report every layer it can see, read-only, at ≤ 50 MiB RSS and ≤ 50 millicores (CLAUDE.md invariant 9). #68 defined what is reported for each kind (`observe.Kind`) and the outgoing state (`observe.State`). This ADR covers how the agent watches the cluster.

Constraints:

- the agent's RBAC excludes Secrets (invariant 7), so Helm's release Secrets can't be read;
- many kinds are optional (Longhorn, OLM, k3s's helm-controller) and may be installed after the agent starts;
- the binary must stay static (no CGO) and small.

## Decision

1. **client-go informers** (pre-approved in `docs/dependencies.md`), one per watched kind, list-then-watch with client-go's reconnect and relist handling.
2. **Each informer caches the reported form, not the object.** A transform turns every listed or watched object into its redacted `agentv1.Resource` (a few hundred bytes) as it arrives. `observe.State` holds the same value, so each object is held once. Kinds that need only metadata (namespaces) use metadata-only watches, so their full objects never cross the wire.
3. **Build informers from `tools/cache` and the dynamic and metadata clients directly.** client-go's `dynamicinformer`, `metadatainformer` and discovery client link every typed Kubernetes API into the binary (+18 MB stripped). Without them, `bp-agent` grows from 9.9 MB to 14.3 MB. Discovery is one `GET /apis/<group>/<version>` per group with client-go's authenticated HTTP client.
4. **Discovery decides what to watch.** Discovery runs again every 5 minutes, or after 10 seconds if it failed (an API server restart, say).
   - A kind whose API isn't served is skipped, so installing Longhorn later starts its watch without an agent restart.
   - A kind whose API disappears (Longhorn uninstalled) has its watch stopped and its objects withdrawn from the state.
5. **Helm releases come from k3s/RKE2 `HelmChart` resources** (helm.cattle.io), not Helm's release Secrets. `valuesContent` isn't reported, because chart values often carry credentials. Reading Helm release Secrets would need an opt-in RBAC profile; that gets its own ADR if it's ever wanted.
6. **The first snapshot waits for the initial lists.** The hub replaces its copy with each snapshot, so the tunnel connects only once discovery has succeeded and every informer has listed its kind, or after 2 minutes. This avoids a near-empty snapshot that would briefly drop the cluster's workloads at the hub and write spurious history.
7. **Deltas are sent every second while the tunnel is up.**
   - Changes to one object within that window coalesce into one.
   - While the tunnel is down nothing is sent: the snapshot on reconnect carries everything.
   - The tunnel holds frames back while a snapshot is being sent, so a delta taken after the snapshot can't overtake it. The hub would otherwise drop that delta as already covered.
   - A delta lost to a failed send leaves a generation gap, which the hub repairs with a resync (ADR-0010).
8. **The watch list is configurable, and the agent adds summaries.**
   - `watch.exclude` (chart) or `--watch-exclude`/`BP_WATCH_EXCLUDE` leaves kinds out, for example `Pod` on a cluster with a great many pods. An unknown kind name is a startup error, not a silent no-op.
   - The agent derives two summaries from what it already reports, with no extra API calls:
     - `CNI/<type>`: type, version from the image tag, image and health, from the CNI's DaemonSet; on k3s, flannel embedded in k3s from node annotations;
     - `Cluster/cluster`: kubelet versions, distribution (k3s, rke2 or upstream) and node readiness.
   - Summaries use the apiVersion `observe.blueprint.dev/v1alpha1`, so they never collide with Kubernetes objects.
9. **No zstd.** ADR-0007's per-message `permessage-deflate` already compresses snapshots and deltas. `klauspost/compress` stays pre-approved for later, if hub-side NATS bandwidth calls for it.
10. **RBAC grows by read-only rules** for `longhorn.io` volumes and replicas, `helm.cattle.io` helmcharts and `operators.coreos.com` subscriptions. The e2e test checks that every watched kind is watchable and that the agent can't update or delete anything.

## Alternatives considered

- **Hand-rolled list/watch over REST** (as the identity Secret store does): smallest binary, but it would mean reimplementing relists, watch bookmarks, "resource version too old" handling and backoff, which is easy to get subtly wrong. The watcher sits behind the `observe/k8s` package, so we can still swap it if client-go turns out to be too heavy on Pi-class nodes.
- **client-go's informer factories and typed clientsets:** convenient, but +18 MB of binary and full typed objects in every cache.
- **Helm release Secrets via the Helm SDK:** needs Secret read access cluster-wide, which breaks invariant 7, and adds the Helm library to the agent.
- **zstd inside messages:** a better ratio, but another dependency and a protocol change for a gain the tunnel's compression mostly delivers already.

## Consequences

- Adding a reported attribute means editing a kind's `Normalize`. The content-hash version changes, so the hub resyncs automatically after the upgrade.
- Informer memory is now one small value per object plus client-go's overhead. `make e2e-agent` checks RSS against the 50 MiB budget with the watch running. `make footprint-agent` (a CI job) measures RSS and CPU on a 3-node K3s cluster with 200 pods, at steady state and during a rolling restart, and fails over budget.
- client-go logs through the agent's rate-limited `slog` logger (`component=client-go`), set once in `cmd/bp-agent`.
- If the binary or RSS budget is threatened, the first levers are fewer default kinds, and a hand-rolled watcher behind the same `Sink` interface.
