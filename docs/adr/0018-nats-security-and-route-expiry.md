# ADR-0018: Secure the hub's NATS connection and expire agent routes

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #62 (follow-up to the security review of #61)

## Context

With more than one hub replica, the replicas talk over NATS (ADR-0004, ADR-0009, ADR-0016): connect and disconnect events, the `agent-routes` key-value bucket, frames to agents (`bp.agent.to.>`), agents' MCP replies (`bp.mcp.reply.<stream>`), tool-policy changes and the agent state stream. Two gaps were left before running several replicas in production:

1. **Stale routes.** A replica that is killed without shutting down cleanly leaves its entries in `agent-routes`. Agents whose tunnel dropped with it reconnect elsewhere and get a new route, but an agent that stays away looks reachable for ever: calls to it wait for a timeout instead of failing at once.
2. **An open bus.** `nats.url` had no credentials or TLS. Anyone who could publish on the bus could fake connected events (forcing evictions), corrupt routes, forge the verified-identity header on MCP replies, or send frames to agents. Writes still need hub-signed envelopes (invariant 4), but read-only tools and evictions don't.

A third question came with MCP: while an agent moves between replicas, both can be subscribed to its subject for a moment, so a frame can go to the stale tunnel as well.

## Decision

**Routes expire unless refreshed.** The `agent-routes` bucket has a TTL of three tunnel re-validation intervals (15 minutes by default; no new setting). The replica holding a tunnel rewrites its route every third of the TTL, spreading the writes over half that interval. A refresh is a compare-and-set on the revision it wrote: if another replica or a newer session now holds the key, the replica stops refreshing it; if the entry expired while the tunnel stayed up (for example during a NATS outage), it is created again. Connect, refresh and disconnect of a replica's routes are serialised, so a refresh never brings back a route that was just removed.

**The hub authenticates to NATS and is limited to what it uses.** The hub accepts a JWT creds file or an nkey seed (`BP_NATS_CREDS`, `BP_NATS_NKEY`, mutually exclusive), a custom CA (`BP_NATS_CA`) and a client certificate for mutual TLS (`BP_NATS_CERT`, `BP_NATS_KEY`). Files are re-read on every reconnect, so rotated certificates are picked up. The hub uses its own reply-inbox prefix (`_INBOX_bphub`), and keeps reconnecting after authentication errors, which can happen briefly during a credential rotation. `docs/guides/nats.md` documents the least-privilege permissions for the hub user, covering every subject and JetStream API the hub uses; they are tested against a real NATS server in CI, and the dev stack runs with exactly those permissions. The Helm chart takes credentials and certificates from existing Secrets and warns, without refusing, when several replicas run without NATS authentication.

**Handover cannot duplicate a frame; the hub never retries a tool call the agent may have received.** An agent holds one tunnel at a time and closes it before dialling again, and the new replica subscribes to the agent's subject only once that tunnel is up, so a frame delivered to both replicas reaches the agent once. Replies can't cross sessions: stream IDs are random 128-bit values chosen by the hub, the holding replica stamps the verified identity, and only the hub may publish on `bp.mcp.reply.*`. The one duplicate path found was the hub's MCP client retrying a call after its stream closed, even when the agent had already received the call; it now retries only when nothing was sent on that session since the call began.

## Alternatives considered

- **Removing a replica's routes at start-up, by replica ID:** in Kubernetes the replica ID is the pod name, which changes when a pod is replaced, so the cleanup would never run for the replica that crashed. It also needs a scan of every key, and cleans nothing while the replica stays down.
- **A per-replica lease (routes stay; lookups check that the holder is alive):** far fewer writes (one per replica rather than one per agent), but a second bucket, a check on every lookup and lazy clean-up. About 330 writes a second at 100,000 agents is well within JetStream's reach, so the simpler mechanism wins.
- **Usernames and passwords in `nats.url`:** puts a secret in the URL and in Helm values; creds, nkeys and client certificates are files from Secrets. (A password in the URL is still accepted, and the dev stack uses one.)
- **Permissions limited to `bp.agent.>` and `$KV.agent-routes.>`** (as first suggested in #62): not enough. The hub also uses MCP replies, policy changes, the state stream and several JetStream APIs.
- **Deduplicating MCP frames on the agent:** not needed for handover (see above), and more state on a constrained agent. Single-use action envelopes (phase 4) remain the guard for writes.

## Consequences

- An agent that goes away together with a crashed replica looks reachable for up to 15 minutes (three re-validation intervals). A shorter `BP_TUNNEL_REVALIDATE` shortens it, at the cost of more writes.
- Upgrading: the first replica with this change sets the bucket TTL, so routes held by older replicas expire until those replicas are replaced by the rolling update.
- Every new NATS subject or JetStream API the hub uses must be added to the documented permissions; the dev stack and the CI test fail otherwise.
- NATS is still run and secured by the operator; the hub doesn't manage NATS accounts.
