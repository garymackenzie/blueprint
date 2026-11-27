# ADR-0004: Use NATS JetStream for hub-internal messaging from phase 1

- **Status:** accepted
- **Date:** 2026-11-27
- **Plan:** §3.8

## Context

At 20k sites and 100k+ agents, the hub needs stateless gateway replicas, fan-out of state deltas to ingest and drift workers, and routing of MCP calls to whichever gateway holds a given agent's tunnel. Retrofitting a message bus later would mean rewriting those paths.

## Decision

Use NATS JetStream from P1 for state-delta streams, work queues (drift, rollout) and agent-call routing. Subjects and streams are keyed by `fleet.site.cluster`.

## Alternatives considered

- **Postgres LISTEN/NOTIFY + polling:** simple, but doesn't scale to the delta volume or give durable work queues.
- **Kafka:** heavier to operate; more than we need at this scale.
- **In-process channels only:** blocks horizontal scaling of gateways.

## Consequences

One more component to run (a small NATS cluster). Local dev uses a single NATS container. Message schemas are protobuf and versioned with the agent protocol.
