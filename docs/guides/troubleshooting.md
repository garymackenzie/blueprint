# Troubleshooting

## Web UI and sign-in

### The web UI says it isn't built

The hub binary was built without the UI. Either use the container image, which always includes it, or build both:

```bash
make ui && make build
```

The API and the `bp` CLI work either way.

### "That token isn't valid"

- Check you pasted the whole token. It starts with `bpt_` and has a `.` in the middle.
- It may have expired or been revoked. An admin can check with `bp api-token list` (the `STATE` column).
- `dev-token` only works on the demo and lab stacks, never on a real hub.

### I was signed out

Web UI sessions last 12 hours. You're also signed out at once if your token is revoked or expires. Sign in again.

### "Forbidden: needs the admin role" or "needs access to all fleets"

Your token's role or fleets don't allow that action. Registration, token management and site labels need an admin. Some registration actions need an admin for **all** fleets. Ask an admin for a suitable token: [Access and tokens](access.md).

### I can't see a site, or the numbers look low

Your token may be limited to some fleets. The top right of the web UI shows them, for example `VIEWER · LAB`; so does `bp whoami`. Other fleets aren't hidden from the list: to your token, they don't exist.

### A site isn't on the map

It needs `lat` and `lon` labels. An admin can add them: `bp site label FLEET/SITE lat=51.5 lon=-0.12`. Check the site's labels on its page, or with `bp site get FLEET/SITE`.

## Status

### What do online, stale and offline mean?

| Status | Meaning |
|---|---|
| Agent **online** | Heard from in the last 90 seconds; agents check in every 30 |
| Agent **stale** | Heard from in the last 15 minutes |
| Agent **offline** | Not heard from for 15 minutes, or never |
| Site **degraded** | Some of its agents are stale or offline |
| Site **never connected** | Known to the hub, but no agent has reported yet |

### A site says "never connected"

Its machines haven't registered yet:

1. `bp registrations list` shows any machine **waiting for approval**. Approve it with `bp registrations approve <id>`. Machines with the same hostname, or a cloned disk, are always held for a person to check.
2. On the machine, look at the agent's log:
   - node agent: `journalctl -u bp-agent-node`;
   - cluster agent: `kubectl -n blueprint-system logs deploy/bp-agent-blueprint-agent`.
3. Check the agent's settings:
   - `BP_HUB_URL` must be reachable from the machine;
   - the registration token must not be revoked or expired;
   - `BP_HUB_CA` is needed if the hub uses its own certificate;
   - `BP_ALLOW_INSECURE_HUB=true` only for a lab hub on plain `http://`.

### Agents are stale or offline

The hub isn't hearing from them. Usually it's the network:
- The tunnel uses **port 8443** to the hub. In Kubernetes, it must go through a **TCP pass-through** load balancer, not an HTTP ingress, because agents prove who they are with certificates.
- On the machine, the agent's log says `tunnel connected` when it's working, or why it isn't.
- On the hub, the `bp_hub_tunnels` metric (`/metrics`) counts open tunnels.

An agent that comes back sends a fresh copy of its state, and turns online within a minute.

### An agent shows "Resyncing"

The hub found that its copy didn't match the agent's, perhaps after a restart or a lost message, and asked for a fresh full copy. It clears by itself within a minute or two. If it stays, look in the hub's log for warnings about that agent.

## Agents

### Node agent: some sections are "unavailable"

The `OSRelease` details list them, with the reason:

| Reason mentions | Fix |
|---|---|
| `permission denied`, the snapshot list, the k3s config | Enable the privileged helper: `sudo systemctl enable --now bp-agent-priv.socket` ([why](node-agent.md#the-privileged-helper)) |
| `privileged helper` | The helper failed. Check `journalctl -u 'bp-agent-priv@*'` |
| `snapper not found`, `systemctl not found` | The machine doesn't have them (containers, for example). Nothing to fix |

### Node agent: "rollback possible: false"

Rollback needs a btrfs root filesystem: transactional on SL Micro, or with snapper's `root` config on SLES 16. The reason is shown alongside. Changes to machines without rollback will be treated as riskier.

### Cluster agent: "watch failed … forbidden"

The agent's permissions don't cover that kind. Reinstall the agent with the current chart, which grants read access to every kind it watches. Kinds whose software isn't installed don't cause this; they're skipped.

### See exactly what a node would report

```bash
bp-agent inventory | jq .        # runs locally; no hub needed
```

## CLI

### "contacting hub at …"

The hub address is wrong or unreachable. `bp whoami` shows which hub and account `bp` is using. Sign in again with `bp login --hub https://…`.

### "hub: unauthenticated (set --token or BP_API_TOKEN)"

You're not signed in to that hub. Run `bp login --hub …`. A saved token is only used for the hub it was saved for.

## Demo and lab

### "port is already allocated" on `make demo` or `make dev-up`

Something else uses port 8080 (or 8443, 5432, 4222). Stop it, or stop an earlier stack: `make demo-down` or `make dev-down`.

### Start again from scratch

`make demo-down` and `make dev-down` delete the stack's data, including the lab certificate authority. Machines registered with the old lab hub then need to register again.
