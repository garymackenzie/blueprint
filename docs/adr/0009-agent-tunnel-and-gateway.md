# ADR-0009: Agent tunnel and gateway

- **Status:** accepted
- **Date:** 2026-11-29
- **Issue:** #20
- **Plan:** §3.1, §3.8

## In plain English

Every agent opens one long-lived, encrypted connection to the hub and keeps it open, reconnecting by itself when the link drops. Everything the hub and agent say to each other later travels over it: state, MCP tool calls and signed actions. The hub never connects to a site.

Both sides prove who they are on that connection. The agent uses the certificate it got when it registered (ADR-0008). A machine that was revoked, or that is still using an old key after renewing, is refused, and an already-open connection is closed.

## Decision

### Transport

- WebSocket over TLS 1.2+ with **mutual TLS**: the agent presents its Blueprint client certificate.
- The path is `/v1/tunnel` and the WebSocket subprotocol is `blueprint.agent.v1alpha1`. A connection that doesn't negotiate it is closed.
- Each binary message carries one `Frame` (ADR-0007).
- `permessage-deflate` **without context takeover** on both sides (ADR-0007). Library: `github.com/coder/websocket`, which is small and context-aware.
- Agents dial out and honour `HTTPS_PROXY`. The hub never dials in (CLAUDE.md invariant 5).

### Gateway placement

- The gateway is its own package (`internal/hub/gateway`). For now it is served by `bp-hub` on its own port (`--tunnel-addr`, default `:8443`), and can become a separate binary without changing agents.
- It **terminates TLS itself**, because it needs the client certificate. In front of it goes an **L4 (TCP pass-through) load balancer**, not an HTTP ingress.
- The server certificate comes from the hub's TLS mode (`--tls-mode`, ADR-0008). If that is `off`, the gateway issues itself one from the agent CA for `--tunnel-hostnames`, so agents trust it through the Blueprint root.

### Who may connect

A connection is accepted only if all of these hold. This is the gateway rule from ADR-0008:
1. The client certificate chain verifies, **anchored at the Blueprint intermediate** in every CA mode (including `external`), and the certificate is a Blueprint agent certificate with exactly one SPIFFE identity.
2. Its public key is the identity's **current** key in `agents`.
3. That agent is not revoked.

Then:
- **Every frame's `origin` must equal the certificate's identity**: one agent can't speak for another. Site relays keep this rule: a blind relay carries each agent's own tunnel end to end, and a trusted relay vouches only for agents of its own site under the hub's checks (ADR-0019).
- Open tunnels are **re-validated** on an interval (default 5 minutes). A tunnel whose agent was revoked, or whose key was superseded by a renewal, is closed. A renewing agent reconnects with its new certificate.
- If the same identity connects twice, the **newer connection wins** and the older is closed.
- **If the agent directory (Postgres) can't be reached:** new tunnels are refused (fail closed), but open tunnels are kept, because a database outage shouldn't disconnect the whole fleet. A revoked agent can therefore keep an open tunnel until the database is back and the next re-validation runs.
- **On shutdown:** the gateway refuses new tunnels, closes open ones with "going away" so agents reconnect to another replica, and waits briefly for them to finish closing.

### Handshake and liveness

- The agent's first frame must be `Hello` within 10 seconds. The gateway negotiates the protocol and replies `HelloAck` with a session ID and the heartbeat interval: configurable, default 30 seconds. Agents add jitter.
- WebSocket ping/pong runs every heartbeat interval. **Three missed pongs** close the connection (dead-connection detection), and messages are limited to 4 MiB.

### Routing and events

- Each gateway replica holds only its own tunnels. Other hub components reach an agent through NATS (ADR-0004): the replica holding the tunnel records `identity → replica` in a NATS key-value bucket and subscribes to that agent's subject. Route entries expire unless the holding replica refreshes them, so a crashed replica leaves none behind for long (ADR-0018).
- Connect and disconnect events are published.
- Without NATS (a simple lab), the gateway runs as a single replica and logs events instead. This arrives in a follow-up PR.

### Agent reconnects

- Exponential backoff with **full jitter**, from 1 second up to 5 minutes, so 20k sites don't reconnect in lockstep after a hub restart.
- The agent reconnects with its new certificate after each renewal.

## Alternatives considered

- **HTTP ingress terminating TLS, forwarding the client certificate in a header:** it works with ordinary ingresses, but the hub would have to trust a header, and ingress-specific configuration would become a security boundary. Rejected; a TCP pass-through load balancer is standard and simpler to reason about.
- **gRPC bidirectional streams:** a good fit inside a datacentre, but less friendly to HTTP proxies and corporate middleboxes at edge sites, and heavier on the agent. ADR-0002 already chose WebSocket.
- **Re-checking revocation on every frame:** too costly at 20k tunnels. Re-checking on connect plus a periodic re-check bounds exposure to the interval. NATS revocation events can make it immediate later.

## Consequences

- Load balancer configuration matters: TCP pass-through on the tunnel port. The Helm chart exposes it as its own Service.
- Rotating the Blueprint intermediate needs care: agents' certificates must be reissued (renewal at half-life does this) before the old intermediate is retired. Anchoring at the intermediate is the price of supporting enterprise roots without trusting everything the enterprise root signs.
- **Memory per tunnel, measured (#20):** about **100 KiB of hub memory and 3 goroutines per open tunnel**. One replica needs about 200 MiB for 2,000 agents, so 20,000 agents is roughly 2 GiB, spread across replicas.
  - Reproduce it with `BP_DATABASE_URL=… scripts/load-tunnels.sh 2000`. The script starts a lab hub and `bp-sim`, opens every tunnel and waits one heartbeat cycle. It then reads the hub's own `/metrics`.
  - 2026-11-29, 4 vCPU Xeon @ 2.3 GHz, one replica, no NATS:

    | Tunnels | Registered and connected in | Hub RSS | Heap in use | Goroutines | Per tunnel |
    |---|---|---|---|---|---|
    | 2,025 | 6 s | 15 → 209 MiB | 3 → 134 MiB | 14 → 6,090 | 98 KiB RSS, 66 KiB heap |
    | 2,025 (re-run) | 6 s | 16 → 211 MiB | 3 → 113 MiB | 14 → 6,090 | 99 KiB RSS, 55 KiB heap |
  - The figure includes TLS and permessage-deflate state (compression without context takeover still keeps a flate writer per connection while it writes).
  - It is an upper bound for idle agents, because it also counts memory left from issuing 2,000 certificates in a few seconds.

## Update 2026-12-01: per-tunnel limits (#26)

- **Frame handling never blocks the read loop for long.** Frames go to a bounded per-tunnel queue (64 by default) with its own goroutine, so a slow store or NATS can't get a healthy tunnel killed as dead.
  - When the queue is full, a snapshot chunk waits for room. That is back-pressure: TCP slows the agent rather than the hub wasting the snapshot.
  - Other frames are dropped at once and counted in `bp_hub_dropped_frames_total`. The next heartbeat's hash check recovers the state.
- **Per-tunnel rate limits.** Above either limit the gateway pauses reading that tunnel, so the agent is slowed down rather than disconnected, and a large snapshot just takes longer:
  - 100 frames/s, burst 1,000;
  - 4 MiB/s, burst 64 MiB.

  A frame whose cost would need a pause longer than half a heartbeat closes the tunnel with a policy violation. That only happens with limits set far below the agent's frame sizes. Future MCP traffic shares the same per-tunnel budget.
- **The largest frame is capped by NATS.** It is 4 MiB by default, but with NATS it is NATS's `max_payload` (1 MB by default) minus headroom, because frames are forwarded there.
- **Liveness counts data, not only pongs.** A pong travels behind whatever the agent already sent, so a busy tunnel's pongs can be late. A missed pong doesn't count as long as a frame arrived within the last heartbeat interval, or reading is paused by the hub's own back-pressure. A tunnel is dead only when it is silent and also isn't answering pings.

