# Cluster agent

The cluster agent runs inside a Kubernetes cluster (k3s, RKE2 or any other) and reports what's there to the hub. It only reads: its permissions allow get, list and watch, never changes, and **never reading Secrets**.

## What it reports

| Layer | What |
|---|---|
| Kubernetes | Nodes (versions, readiness, capacity), namespaces; a summary of the distribution (k3s, RKE2, upstream) and versions |
| CNI / CSI | The CNI and its version and health (Cilium, Calico, Canal, Flannel, including k3s's built-in Flannel, and others); CNI config maps; storage classes; CSI drivers; Longhorn volumes and replicas |
| Operators | CRDs; k3s/RKE2 `HelmChart` resources (chart values are left out, since they often hold passwords); OLM subscriptions |
| Workloads | Deployments, StatefulSets, DaemonSets and pods, down to each container: image digest, resources, restarts, readiness, security settings |

Passwords, tokens and keys are blanked out on the agent before anything is sent. It sends a full copy when it connects, then only changes, about once a second.

## Install with Helm

You need the hub's address and a **registration token** for the site, from an admin: `bp token create --fleet retail --site store-0042`.

```bash
kubectl create namespace blueprint-system
kubectl -n blueprint-system create secret generic bp-registration --from-literal=token=bpr_...

helm upgrade --install bp-agent deploy/helm/agent -n blueprint-system \
  --set hubURL=https://hub.example.com \
  --set identity.fleet=retail --set identity.site=store-0042 --set identity.cluster=edge-1 \
  --set registration.tokenSecret=bp-registration
```

- If the hub uses its own certificate (`tls.mode=blueprint`), add `--set-file registration.hubCA=root.pem`.
- For a lab hub on plain `http://`, add `--set registration.allowInsecureHub=true`. Labs only.

The agent registers, gets its own certificate (kept in the Secret `bp-agent-identity`, which only it can read), opens its tunnel and starts reporting. Within a minute the cluster appears on the site's page in the web UI:

![The cluster agent's workloads in the web UI](../images/ui-agent-cluster.webp)

Check it from a terminal:

```bash
kubectl -n blueprint-system logs deploy/bp-agent-blueprint-agent | grep -E "watching kind|cluster listed|tunnel connected"
bp site get retail/store-0042
```

All chart values are in the [chart README](../../deploy/helm/agent/README.md).

## Choosing what it watches

Every kind is watched by default. To leave some out, for example pods on a very busy cluster:

```bash
helm upgrade bp-agent deploy/helm/agent -n blueprint-system --reuse-values --set 'watch.exclude={Pod,ConfigMap}'
```

The kind names are:
- **Kubernetes:** `Node`, `Namespace`, `ConfigMap`;
- **storage:** `StorageClass`, `CSIDriver`, `Volume`, `Replica`;
- **operators:** `CustomResourceDefinition`, `HelmChart`, `Subscription`;
- **workloads:** `Deployment`, `StatefulSet`, `DaemonSet`, `Pod`.

A misspelt name stops the agent at start-up with an error, rather than being silently ignored. Kinds whose software isn't installed, such as Longhorn or OLM, are skipped automatically, and picked up within 5 minutes if installed later.

## Tools the hub can call

Besides reporting, the agent answers questions from the hub over its own connection ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)). The hub never connects in. So far:

| Tool | What it answers |
|---|---|
| `get_cluster_info` | Versions, distribution, node readiness, CNI health, resource counts |
| `get_resources` | Objects of one kind, filtered by namespace, name and labels (`app=web,tier=front`), paged; from what the agent already watches |
| `get_events` | Recent events, most recent first, filtered by namespace, object and Warning/Normal; messages redacted on the agent |
| `get_logs` | A container's last lines (default 200, at most 2,000), or the previous container's after a crash; redacted on the agent |

Redaction is by pattern: passwords, tokens, API keys, private keys and credentials in URLs are replaced with `[redacted]` before anything leaves the cluster. A secret in an unusual format can slip through; if that matters on a cluster, switch `get_logs` off in the hub's tool policy. For `get_logs` the agent's role can read pod logs (`get` on `pods/log`), but never exec into, attach to or port-forward pods.

The hub API and CLI to call these follow.

Which tools are on is set on the hub with `bp tool-policy` ([how](access.md#choose-which-tools-agents-offer)); only read-only tools are on by default. To lock read-write tools off on this cluster whatever the hub says: `--set mcp.neverAllowWrite=true`.

## Footprint

The agent is built for small edge clusters.

**The budget:** 50 MiB of memory and 50 millicores of CPU at steady state.

**Measured in CI** on a 3-node k3s cluster with about 200 pods:
- about **21 MiB** of memory;
- under 1 millicore when steady;
- **9 millicores** while all 200 pods restart.

It keeps only a small, cleaned-up summary of each object, not the whole object.

## Good to know

- **No Secrets:** the chart's permissions can't read Secrets apart from the agent's own identity Secret, and an automated test checks this on every change.
- **Reinstalling keeps the identity:** the identity Secret survives `helm uninstall`. Delete it to make the agent register again.
- **One replica:** high availability comes with the site relay.
- **Removing software:** if Longhorn, say, is uninstalled, its volumes disappear from the hub within 5 minutes.
