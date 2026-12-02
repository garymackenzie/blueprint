# blueprint-agent Helm chart

Runs `bp-agent cluster` in an edge cluster. The node agent is a systemd service instead; see `deploy/systemd/bp-agent-node.service`.

```bash
helm install bp-agent deploy/helm/agent --namespace blueprint-system --create-namespace \
  --set identity.fleet=retail --set identity.site=store-0042 --set identity.cluster=edge-1 \
  --set image.tag=sha-<commit>
```

| Value | Default | Notes |
|---|---|---|
| `identity.fleet` / `site` / `cluster` | required | DNS-1123 labels |
| `hubURL` | `""` | Hub address for registration, e.g. `https://hub.example.com` |
| `tunnelURL` | `""` | Tunnel address; empty: `wss://<hubURL host>:8443/v1/tunnel` |
| `registration.allowInsecureHub` | `false` | Lab only: allow an `http://` `hubURL` (the token travels unencrypted) |
| `rbac.profile` | `read-only` | Get/list/watch on observed resources and get on pod logs (`get_logs`, redacted on the agent); **never Secrets**, exec, attach or port-forward |
| `mcp.neverAllowWrite` | `false` | Site lock: keep read-write MCP tools off whatever the hub's tool policy says ([ADR-0016](../../../docs/adr/0016-mcp-tools-over-the-tunnel.md)) |
| `watch.exclude` | `[]` | Kinds not to watch, e.g. `{Pod,ConfigMap}` ([cluster agent guide](../../../docs/guides/cluster-agent.md#choosing-what-it-watches)) |
| `relay.enabled` / `relay.port` | `true` / `8444` | Carry the site's node agents to the hub ([ADR-0019](../../../docs/adr/0019-site-relay.md)); node agents must reach the pod IP on this port |
| `relay.advertise` | `[]` | Addresses node agents should dial (`host:port`); empty: the pod IP |
| `relay.maxStreams` | `64` | The most node agents the relay carries |
| `replicaCount` | `1` | Extra replicas are warm standbys |
| `leaderElection.enabled` / `leaseName` | `true` / `bp-agent-relay` | Replicas elect one leader with a Lease; only it connects to the hub |
| `resources` | 10m / 32Mi request, 96Mi limit | Budget is 50 MiB / 50m at steady state |

The hardened defaults are: non-root user 65532, read-only root filesystem, all capabilities dropped and `RuntimeDefault` seccomp. With `replicaCount` above 1, the replicas elect a leader with a Lease (get and update on that one Lease, and create); only the leader connects to the hub and runs the relay.

## Registration (ADR-0008)

With a registration token, the cluster agent registers with the hub and gets its own identity; `identity.cluster` is the cluster name it asks for.

```bash
kubectl -n blueprint-system create secret generic bp-registration --from-literal=token=bpr_...
helm upgrade --install bp-agent deploy/helm/agent -n blueprint-system \
  --set hubURL=https://hub.example.com \
  --set identity.fleet=retail --set identity.site=store-0042 --set identity.cluster=edge-1 \
  --set registration.tokenSecret=bp-registration
# hub using its own (blueprint) certificate: also --set-file registration.hubCA=root.pem
# lab hub on plain http: also --set registration.allowInsecureHub=true
```

- The agent keeps its key and certificate in the Secret `bp-agent-identity` (created empty by the chart). A namespaced Role lets it get and patch that one Secret by name; it still can't list Secrets or read any other (`scripts/e2e-agent.sh` checks this).
- The hub URL must be `https://` (plain `http://` only to localhost): the agent never sends its token in clear text, and with an insecure URL it logs a warning and runs without registering.
- The identity Secret is kept on `helm uninstall` (`helm.sh/resource-policy: keep`), so reinstalling the agent keeps its identity. Delete it by hand to make the agent register again.
