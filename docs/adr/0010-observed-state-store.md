# ADR-0010: Store observed state in Postgres, fed through JetStream, kept honest by a set hash

- **Status:** accepted
- **Date:** 2026-11-30
- **Issue/PR:** #26 (three PRs: storage, ingest, agent/simulator side and scale test)

## In plain English

Agents report what they observe. The hub keeps two things in Postgres:

- the **current state** of every resource on every agent;
- an **append-only history** of every change, which later answers "what changed, and when".

Reports may arrive twice or out of order, so every update carries a generation number. The hub applies updates in order and ignores repeats. If one is missing, it waits briefly and then asks the agent for a full refresh.

Each heartbeat also carries a fingerprint of the agent's whole state. If the hub's stored copy has a different fingerprint, the hub asks for a full refresh, so its picture fixes itself.

## Context

PLAN §3.2 and #26 call for:

- persisting observed state at fleet scale (20k agents, thousands of resources each);
- current state plus append-only history, split by cluster;
- idempotent, order-safe delta application;
- a resync when hashes disagree;
- staleness per site.

The protocol (ADR-0007) already carries generations, a state hash and `ResyncRequest`. ADR-0004 puts state deltas on NATS JetStream.

## Decision

### Flow

Gateway → JetStream stream `AGENT_STATE`, on subjects `bp.state.<fleet>.<site>.<cluster|_>.<node|_>` (identity keys, invariant 8) → a shared durable pull consumer with ingest workers on every hub replica → Postgres. Without NATS (one replica in development) the same ingest code runs in-process. The gateway and worker side ship in the second PR of #26.

### Tables

Migration 0004 adds four tables:

| Table | Holds | Split |
|---|---|---|
| `agent_state` | One row per agent: generation, state hash, last snapshot ID, last seen, last full sync, behind-since, pending resync request | — |
| `observed_resources` | Current state, one row per resource; JSON body in `jsonb` | `PARTITION BY HASH (agent_id)`, 16 partitions |
| `observed_history` | Every change: upsert or delete, generation, body (NULL for a delete) | `PARTITION BY RANGE (recorded_at)`, monthly. The hub creates partitions ahead of time, retention drops whole months, and a default partition catches stragglers |
| `snapshot_chunks` | Chunks of an incomplete snapshot | Applied together in one transaction, then deleted. Abandoned chunks are swept |

`agent_id` is the canonical `fleet/site/cluster/node` key. The tables have no foreign keys to the inventory tables: identities come from verified certificates, and ingest must not fail because an inventory row is missing.

### Applying updates

Every change for an agent first locks its `agent_state` row, so updates for one agent are serialised across workers and replicas. The pure rules live in `internal/hub/state`:

- **Delta.** `generation <= stored` is a duplicate and is skipped. `base == stored` is applied. Anything else is a gap: it is retried with backoff in case the missing delta is in flight, and if the gap persists the hub sends a resync with `GENERATION_GAP`.
- **Snapshot.** Once all chunks are present and the resources match the hash on the last chunk, the snapshot replaces the state whatever its generation (agents may restart from generation 1). History records only what actually changed. A snapshot that doesn't match its hash is discarded, and the hub asks again.
- **Heartbeat.** It updates last-seen, then checks the agent against the stored state:
  - Same generation but a different hash: resync with `HASH_MISMATCH`.
  - Agent ahead of, or behind, the stored generation for longer than a grace period (90 s by default): resync with `GENERATION_GAP`. Ahead means deltas are still in flight. Behind is usually a heartbeat that a later delta overtook, because ingest workers handle an agent's frames out of order. An agent that really went back (it restarted) sends a snapshot on its new session anyway. (Amended in #149: a heartbeat behind the stored generation used to resync at once, so a reordered heartbeat cost a needless full resync.)
  - No stored state: resync with `HUB_RESTART`.

  Resyncs are rate-limited to one per agent every 5 minutes. The limit is recorded in the same transaction.
- **Unstorable data** refuses the whole delta, or marks the snapshot corrupt. Nothing is partly applied. Unstorable means:
  - a body that isn't valid UTF-8 JSON, or that Postgres refuses (e.g. `"\u0000"`);
  - a key with NUL or invalid UTF-8 in it;
  - for a snapshot, a key that appears twice.
- **Limits.** One agent can't exhaust the hub:
  - at most 4,096 chunks per snapshot;
  - at most 256 MiB staged per agent;
  - one snapshot staged per agent at a time (a newer one replaces it);
  - a chunk count that changes within a snapshot marks it corrupt;
  - nothing is decoded until every chunk is there.
- **Redeliveries.** The last 8 applied snapshot IDs are remembered, so an older snapshot that is redelivered doesn't roll the state back. This relies on agents never reusing a snapshot ID (ADR-0007), so a genuine re-send after a resync always applies.
- **History partitions.** If history rows ever land in the default partition, creating that month's partition moves them out.

### The state hash (update to ADR-0007)

`protocol.StateHash` is the XOR of `SHA-256("<key>\x00<resourceVersion>")` over every resource. `<key>` is `protocol.ResourceKeyString`: `layer`, `apiVersion`, `kind`, `namespace` and `name`, joined with NUL.

- NUL is refused in every key field and in the resource version (`protocol.ValidResourceKey`). So two keys can never encode alike, even with `/` in names (Redfish paths, files).

- It doesn't depend on order, so agents can compute it without sorting.
- It updates in O(1) per change, so the hub never re-reads an agent's resources to keep it current.
- Keys are unique within an agent's state, so no entry cancels another.
- It detects divergence. It is not a security mechanism: integrity comes from mutual TLS and signed envelopes.

## Alternatives considered

- **A sorted, sequential SHA-256 over all resources:** this was the simulator's original hash. The hub would have to re-read and sort every resource of an agent after each delta, or on each heartbeat, which is too costly at 20k agents.
- **A Merkle tree:** it can locate *which* resources differ. That isn't needed yet, because a resync sends everything. We can revisit it if resync volume becomes a problem.
- **List partitions per cluster:** 20k partitions is too many for Postgres to plan over. Hash partitions keep one agent's rows together and spread agents evenly.
- **Hash partitions for history, deleting old rows:** deletes at this volume bloat the table. Dropping monthly partitions is cheap.
- **Ordering per agent through JetStream (one consumer per subject partition):** more moving parts. The row lock plus generation checks make ordering a correctness non-issue, and the gap retry covers in-flight reordering.

## Consequences

- Each ingest replica serialises work per agent through Postgres row locks. Throughput scales with agents, not with the rate from any single agent, which matches the workload.
- History retention is a setting (months kept). Partitions must be created ahead of time. The hub does this at start-up and daily. If that ever lapses, rows land in the default partition rather than failing.
- A changed resource-key format, or changed hash inputs, is a protocol change and needs a new protocol version.
- **Scale test (#26), measured.** `scripts/load-tunnels.sh 2000` starts a lab hub and 2,025 simulated agents (about 11 resources each) and waits for every agent's snapshot to be stored. Set `BP_NATS_URL` to ingest through JetStream. Results on 2026-12-01 (4 vCPU, one replica, local Postgres):

  | Ingest | All 2,025 agents synced | Resources | Current + history tables | Snapshots ingested | Lag after | Hub RSS per tunnel |
  |---|---|---|---|---|---|---|
  | in-process | within 10 s of start | 23,004 | 15 MB | 2,025 (no repeats) | 0 | 103 KiB |
  | through NATS | within 10 s of start | 23,004 | 15 MB | 2,025 (no repeats) | 0 | 120 KiB |

  - Sync keeps pace with tunnels opening: each agent's state is stored as soon as it connects.
  - Real agents report far more resources than the simulator (#23, #24). Re-run with them, and revisit batching or the per-resource history granularity if sync time or table size grows out of budget.

## Update 2026-12-01: ingest limits (#66 review)

- **Per-agent limit on the stream.** At most 512 messages per agent subject (`DiscardNewPerSubject`), so a full subject refuses only that agent's frames. While an agent's subject is full, publishing waits and retries for up to 10 s. Back-pressure then flows from the tunnel queue to the agent, instead of frames being lost.
- **Prefetch of one.** Each worker holds one message at a time, so AckWait measures handling time (not time spent in a client buffer) and replicas share the load. `InProgress` restarts AckWait when handling starts.
- **Store errors are retried at most 20 times**, then the frame is dropped; a resync recovers the state. Postgres data errors anywhere count as unstorable data and are dropped at once.
- **No second resync request while a snapshot is staged.** While a snapshot has been staged in the last 2 minutes, heartbeats and gaps don't request another. It is probably the answer to the last request. Deltas that gap meanwhile are kept and retried rather than acknowledged, because they probably follow on from that snapshot.
- **`ResyncRequest.hub_generation`** carries the generation the hub holds.
- **Snapshot IDs** are at most 128 bytes, valid UTF-8, and without NUL.
- **Hubs sharing a NATS server** set `BP_NATS_NAMESPACE`. Every name then moves under `bp.ns.<ns>`:
  - the routing bucket becomes `agent-routes-<ns>`;
  - the subjects become `bp.ns.<ns>.agent.events.…`, `bp.ns.<ns>.agent.to.…` and `bp.ns.<ns>.state.…`;
  - the stream becomes `AGENT_STATE-<ns>`.

  So hubs can't evict each other's tunnels, deliver frames to each other's agents, or take each other's state frames. For a strong boundary between organisations, also use separate NATS accounts.

