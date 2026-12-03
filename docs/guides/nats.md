# Securing NATS

With more than one hub replica, the replicas talk to each other through NATS: which replica holds each agent's tunnel, messages to agents, agents' answers to tool calls, tool-policy changes and the agents' reported state. Anyone who can publish there could pretend an agent connected somewhere else, or send messages towards agents. So in production:

1. the hub **signs in** to NATS (a creds file, an nkey, or a client certificate);
2. the connection is **encrypted**, with your own CA if you like;
3. the hub's NATS user may use **only what the hub needs**, and nothing else is given those rights.

The reasons are in [ADR-0018](../adr/0018-nats-security-and-route-expiry.md).

## Helm

Put the hub's credentials and certificates in Secrets, and name them:

```yaml
nats:
  url: tls://nats.nats.svc:4222
  auth:                      # skip with a client certificate and verify_and_map
    existingSecret: bp-hub-nats
    credsKey: hub.creds      # or nkeyKey: hub.nk
  tls:
    existingSecret: bp-hub-nats-tls   # e.g. from a cert-manager Certificate
    caKey: ca.crt
    clientCert: true                  # also present tls.crt / tls.key
```

The chart warns (it doesn't refuse) when several replicas use NATS without signing in.

## Hub settings

| Variable | Flag | What |
|---|---|---|
| `BP_NATS_URL` | `--nats-url` | The NATS server, e.g. `tls://nats.nats.svc:4222` |
| `BP_NATS_CREDS` | `--nats-creds` | A JWT creds file (NATS accounts managed with `nsc`) |
| `BP_NATS_NKEY` | `--nats-nkey` | An nkey seed file, instead of a creds file |
| `BP_NATS_CA` | `--nats-ca` | The CA that signed the NATS server's certificate |
| `BP_NATS_CERT` / `BP_NATS_KEY` | `--nats-cert` / `--nats-key` | The hub's client certificate and key, for mutual TLS. With `verify_and_map` on the server, the certificate alone signs the hub in |

All of them are file paths. The CA and the client certificate are read again each time the hub reconnects, so a renewed certificate (for example from cert-manager) is picked up without a restart. If NATS refuses the hub's credentials for a moment while they're being rotated, the hub keeps trying.

## The hub's permissions

[`deploy/nats/hub-permissions.conf`](../../deploy/nats/hub-permissions.conf) lists every subject and JetStream API the hub uses, and nothing more. CI runs the hub's NATS tests against exactly that file, so it stays complete. Include it in your server configuration:

```
include hub-permissions.conf

tls {
  cert_file: "/etc/nats/tls/tls.crt"
  key_file:  "/etc/nats/tls/tls.key"
  ca_file:   "/etc/nats/tls/ca.crt"
  verify_and_map: true          # the client certificate's subject is the user
}

accounts {
  BLUEPRINT {
    jetstream: enabled
    users = [
      { user: "CN=bp-hub", permissions: $BP_HUB_PERMISSIONS }
      # or with an nkey instead of a client certificate:
      # { nkey: "UA...", permissions: $BP_HUB_PERMISSIONS }
    ]
  }
}
```

In short, the hub may publish and subscribe on `bp.agent.events.>`, `bp.agent.to.>`, `bp.mcp.reply.*`, `bp.policy.changed`, `bp.relay.changed`, `bp.desired.head.*` and `bp.inventory.changed.*`, publish agent state on `bp.state.>`, publish and subscribe to changed renders on `bp.render.>`, publish drift checks on `bp.drift.work.>` and changed drift reports on `bp.drift.changed.>` (ADR-0026), use the `agent-routes` and `site-relays` (ADR-0019) key-value buckets, the `AGENT_STATE` stream with its `ingest` consumer and the `DRIFT_WORK` stream with its `drift` consumer, and receive replies on `_INBOX_bphub.>`.

**With `BP_NATS_NAMESPACE`** (several hubs on one NATS server), the names change: `bp.` becomes `bp.ns.<namespace>.`, and `KV_agent-routes`, `$KV.agent-routes`, `KV_site-relays`, `$KV.site-relays`, `AGENT_STATE` and `DRIFT_WORK` get `-<namespace>` on the end. Copy the file and adjust it, or give each hub its own NATS account, which keeps them apart without namespaces.

**With NATS accounts managed by `nsc`** (JWT mode), give the hub's user the same lists:

```bash
nsc add user bp-hub \
  --allow-pub 'bp.agent.events.>,bp.agent.to.>,bp.mcp.reply.*,bp.policy.changed,bp.relay.changed,bp.desired.head.*,bp.inventory.changed.*,bp.state.>,bp.render.>,bp.drift.work.>,bp.drift.changed.>' \
  --allow-pub '$KV.agent-routes.>,$JS.API.INFO,$JS.API.DIRECT.GET.KV_agent-routes.>' \
  --allow-pub '$JS.API.STREAM.INFO.KV_agent-routes,$JS.API.STREAM.CREATE.KV_agent-routes,$JS.API.STREAM.UPDATE.KV_agent-routes' \
  --allow-pub '$KV.site-relays.>,$JS.API.DIRECT.GET.KV_site-relays.>' \
  --allow-pub '$JS.API.STREAM.INFO.KV_site-relays,$JS.API.STREAM.CREATE.KV_site-relays,$JS.API.STREAM.UPDATE.KV_site-relays' \
  --allow-pub '$JS.API.STREAM.INFO.AGENT_STATE,$JS.API.STREAM.CREATE.AGENT_STATE,$JS.API.STREAM.UPDATE.AGENT_STATE' \
  --allow-pub '$JS.API.CONSUMER.CREATE.AGENT_STATE.ingest,$JS.API.CONSUMER.INFO.AGENT_STATE.ingest' \
  --allow-pub '$JS.API.CONSUMER.MSG.NEXT.AGENT_STATE.ingest,$JS.ACK.AGENT_STATE.ingest.>' \
  --allow-pub '$JS.API.STREAM.INFO.DRIFT_WORK,$JS.API.STREAM.CREATE.DRIFT_WORK,$JS.API.STREAM.UPDATE.DRIFT_WORK' \
  --allow-pub '$JS.API.CONSUMER.CREATE.DRIFT_WORK.drift,$JS.API.CONSUMER.INFO.DRIFT_WORK.drift' \
  --allow-pub '$JS.API.CONSUMER.MSG.NEXT.DRIFT_WORK.drift,$JS.ACK.DRIFT_WORK.drift.>' \
  --allow-sub 'bp.agent.events.>,bp.agent.to.>,bp.mcp.reply.*,bp.policy.changed,bp.relay.changed,bp.desired.head.*,bp.inventory.changed.*,bp.render.>,_INBOX_bphub.>'
nsc generate creds -n bp-hub > bp-hub.creds      # then BP_NATS_CREDS=bp-hub.creds
```

Nothing else needs these rights: agents never connect to NATS.

## Checking it

- The hub logs `agent events and routing via NATS` at start-up. If NATS refuses it, it says why and doesn't start.
- The development stack (`make dev-up`) runs NATS with [`deploy/nats/dev.conf`](../../deploy/nats/dev.conf): the hub signs in with a public dev password and gets exactly the permissions above. A `dev`/`dev` user with no limits is there for you (`nats://dev:dev@127.0.0.1:4222`).
- To test the permissions yourself, `scripts/nats-secure-test.sh DIR` writes a throwaway CA, certificates and a server configuration using the file above, and prints the variables for the hub's integration test (`TestHubPermissions`).
- On the NATS server, a `Permissions Violation` in the log means the hub tried something outside its list. Please report it: the list should be complete.
- To test the permissions yourself, `scripts/nats-secure-test.sh DIR` writes a throwaway CA, certificates and a server configuration using the file above, and prints the variables for the hub's integration test (`TestHubPermissions`).
