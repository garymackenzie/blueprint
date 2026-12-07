# Architecture Decision Records

| # | Decision | Status |
|---|---|---|
| [0001](0001-record-architecture-decisions.md) | Record architecture decisions as ADRs | accepted |
| [0002](0002-mcp-over-agent-initiated-tunnel.md) | Run MCP over an agent-initiated mTLS WebSocket tunnel | accepted |
| [0003](0003-deterministic-drift-model-proposes-only.md) | Detect drift deterministically; the model only proposes | accepted |
| [0004](0004-nats-jetstream-for-hub-messaging.md) | Use NATS JetStream for hub-internal messaging from phase 1 | accepted |
| [0005](0005-single-agent-binary-two-modes.md) | Ship one static agent binary with `node` and `cluster` modes | accepted |
| [0006](0006-pluggable-model-providers.md) | Pluggable model providers, Anthropic by default | accepted |
| [0007](0007-agent-protocol-framing-and-versioning.md) | Agent protocol framing, payload encoding, compression and versioning | accepted |
| [0008](0008-agent-identity-and-pki.md) | Agent identity, PKI and enrolment | accepted |
| [0009](0009-agent-tunnel-and-gateway.md) | Agent tunnel and gateway | accepted |
| [0010](0010-observed-state-store.md) | Store observed state in Postgres, fed through JetStream, kept honest by a set hash | accepted |
| [0011](0011-cluster-agent-kubernetes-watch.md) | Watch the cluster with client-go informers that cache only what is reported | accepted |
| [0012](0012-node-agent-os-inventory.md) | Inventory the host OS by polling read-only sources, unprivileged | accepted |
| [0013](0013-node-agent-privilege-separation.md) | Separate the node agent's privileges into a socket-activated helper | accepted |
| [0014](0014-hub-rbac-and-api-tokens.md) | Hub access: four roles, fleet scopes and operator API tokens | accepted |
| [0015](0015-web-ui-stack.md) | Build the web UI with React, TypeScript and Vite, embedded in the hub | accepted |
| [0016](0016-mcp-tools-over-the-tunnel.md) | Serve MCP tools over the tunnel, with a hub-owned tool policy | accepted |
| [0017](0017-firmware-inventory-via-redfish-host-interface.md) | Read firmware inventory through the Redfish Host Interface, from two socket-activated helpers | accepted |
| [0018](0018-nats-security-and-route-expiry.md) | Secure the hub's NATS connection and expire agent routes | accepted |
| [0019](0019-site-relay.md) | Site relay: a blind forwarder by default, a trusted cluster-agent relay per fleet on request | accepted |
| [0020](0020-desired-state-layers-and-merge.md) | Layer desired state as named entries merged by explicit overrides | accepted |
| [0021](0021-desired-state-authoring-format-and-schema.md) | Author desired state in YAML, with Go types as the source of the JSON Schema | accepted |
| [0022](0022-registration-through-the-site-relay.md) | Carry registration and renewal through the site relay, blind | accepted |
| [0023](0023-desired-state-revisions-and-git-sync.md) | Keep desired state as immutable revisions, with opt-in two-way Git sync | accepted |
| [0024](0024-render-desired-state-into-comparable-items.md) | Render each target's desired state into checkable items, on the hub, with Helm compared at release level | accepted |
| [0025](0025-invariants-as-built-in-go-rules.md) | Write invariants as built-in Go rules with typed params, and never let missing data pass | accepted |
| [0026](0026-drift-reports-on-a-work-queue.md) | Compute drift per target on a JetStream work queue, store each report with its change history, and never count missing data as drift or in sync | accepted |
| [0027](0027-fleet-drift-aggregation-and-filters.md) | Aggregate a fleet's drift on the hub, filter it by desired-state group and site label, and leave fingerprints and ownership to #34 and #35 | accepted |
| [0028](0028-seeded-drift-scenarios.md) | Seed drift from a versioned scenario catalogue, check it in three tiers, and gate every PR on a clean fleet | accepted |

New ADR: copy [`0000-template.md`](0000-template.md), take the next number, add a row here.
