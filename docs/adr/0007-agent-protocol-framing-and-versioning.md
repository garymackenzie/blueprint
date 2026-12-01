# ADR-0007: Agent protocol framing, payload encoding, compression and versioning

- **Status:** accepted
- **Date:** 2026-11-27
- **Issue:** #14
- **Plan:** §3.1, §3.8

## Context

ADR-0002 put MCP and Blueprint control traffic on one agent-initiated WebSocket. We need a concrete wire format that:
- works through site relays, which multiplex many agents onto one tunnel;
- carries state for every layer, whose schemas change often;
- is cheap for the hub at 20k tunnels and for agents on Raspberry Pi-class hardware;
- can evolve without breaking deployed agents.

## Decision

1. **Framing.** Each WebSocket binary message carries one protobuf `Frame` (package `blueprint.agent.v1alpha1`) holding a per-connection `seq`, an `origin` identity (fleet/site/cluster/node) and a `oneof` body:
   - Hello / HelloAck, Heartbeat;
   - StateSnapshot (chunked) / StateDelta (numbered generations);
   - ResyncRequest, Ack, Error;
   - McpMessage, which carries opaque MCP JSON-RPC bytes;
   - ActionEnvelope, with its field numbers reserved for phase 4.
2. **Payload encoding.** Resource bodies are JSON bytes inside `Resource.json`, keyed by `ResourceKey` (layer, kind, apiVersion, namespace, name). The protocol doesn't type each resource.
3. **Compression.** WebSocket `permessage-deflate` (RFC 7692) with **no context takeover** on both sides, configured in the tunnel (#20). Messages carry no compression fields.
4. **Versioning.**
   - The package name is the major version and doubles as the negotiated protocol ID and the WebSocket subprotocol.
   - `v1alpha1` signals pre-stable: deliberate breaking changes are allowed until `v1`.
   - `buf lint` (STANDARD) and `buf breaking` (FILE) run in CI. Rules are in `api/proto/README.md`.
5. **Generated code is committed** (`api/gen/go`). CI regenerates it and fails on any difference. `buf` and `protoc-gen-go` run as local, pinned plugins, so generation works offline.

## Alternatives considered

- **Typed protobuf messages per resource kind:** schema enforced on the wire, but every new firmware, OS or CRD field would need a protocol change. Rejected for v1alpha1; hot types can gain typed messages later without breaking anything.
- **zstd compression inside messages above a size threshold:**
  - *For:* better ratio than deflate, compressed once on the agent and forwarded unchanged through relay, NATS and storage.
  - *Against:* non-standard and more code.
  - Rejected in favour of the standard WebSocket mechanism (decided by the project owner).
- **WebSocket compression *with* context takeover:** best ratio for small repetitive frames, but it keeps a deflate writer and reader per connection. Measured with Go's `compress/flate` that's ~0.8–1.2 MiB per connection, so **~16–23 GiB across 20k tunnels**. Rejected.
- **`v0` package suffix:** not accepted by `buf lint`'s version-suffix rule; `v1alpha1` expresses the same thing.

## Consequences

- Idle tunnels cost no compression memory. Each message is compressed on its own, so large snapshots and deltas compress well but tiny frames (heartbeats, acks) barely do. That's acceptable at their size.
- Each hop compresses again: the relay, and the gateway-to-NATS path, which isn't compressed by this mechanism. If NATS bandwidth or storage becomes a concern at the P9 scale tests, we can compress large payloads before publishing to NATS without changing the agent protocol.
- Validation of resource bodies happens in the drift engine and per-layer code, not in the protocol.
- Contributors must run `make proto` and commit generated code; CI enforces it.

## Update 2026-11-30: the state hash (#26)

`Heartbeat.state_hash` and the last `StateSnapshot.state_hash` carry `protocol.StateHash`: the XOR of `SHA-256("<key>\x00<resourceVersion>")` over every resource, where `<key>` is `protocol.ResourceKeyString`: the layer number, apiVersion, kind, namespace and name, joined with NUL. Two rules for resource keys:
- NUL and invalid UTF-8 are not allowed in key fields or resource versions.
- Layers must be in 1..32767; unknown values in that range are accepted, for newer agents.

Two further rules:
- `StateSnapshot.snapshot_id` is required and unique per snapshot attempt. It is never reused, including across agent restarts, because the hub ignores an ID it applied recently as a redelivery.
- A delete carries the full key. It is 32 bytes, all zeros for an empty state. It is order-independent and updates one resource at a time (ADR-0010). Changing its inputs needs a new protocol version.

## Update 2026-12-01: frame size

Agents keep frames under 1 MiB, the default NATS `max_payload` that the hub forwards through: snapshot chunks of about 512 KiB or less. The gateway refuses larger frames (ADR-0009). Agents need no pacing logic of their own: they send at the pace TCP allows, and the gateway slows a busy tunnel by pausing its reads.

