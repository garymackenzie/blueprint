# ADR-0016: Serve MCP tools over the tunnel, with a hub-owned tool policy

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue:** #21 (delivered in five PRs: transport and agent server; hub client and routing; cluster tools; hub API, policy and audit; web UI)
- **Plan:** §3.1, §3.7

## In plain English

The hub can ask any connected agent a question and get an answer: "show me this pod's last 200 log lines", "what's this node's inventory". The question travels over the connection the agent opened, so the hub still never connects in to a site. Questions use MCP, the standard way AI tools describe and call tools, so the AI planner can use the same tools later.

- **The hub decides which tools each agent offers.** By default only read-only tools are on. An admin can switch tools off, for a fleet, a site or one agent, and can allow read-write tools.
- **Allowing read-write tools isn't permission to write.** No read-write tools exist yet. When they arrive (phase 4), every single write still needs an approved, hub-signed action.
- **A site can lock read-write tools off locally**, whatever the hub says, with one setting on the agent. The hub shows which sites have the lock.
- **Secrets stay on the site**: tools answer from data that is already redacted, and logs are redacted on the agent before they leave.

## Context

ADR-0002 put MCP on the agent-initiated tunnel, with the hub as client. ADR-0007 reserved `McpMessage` frames for it. Issue #21 asks for the transport on both sides using the official MCP Go SDK, routing through NATS to whichever gateway replica holds an agent's tunnel, and the first read-only tools.

The project owner also decided that which tools are exposed must be controlled from the hub, by suitably privileged users, not by a setting on each agent that the hub can't change. Invariant 4 (the agent's local policy can still refuse a write) stays: a site may keep a local lock.

## Decision

### Transport: one MCP session per stream

- **Stream:** an MCP session is a stream of `McpMessage` frames with the same `stream_id`, which the hub chooses at random (128 bits, 32 lowercase hex). `end: true` closes a stream from either side.
- **Shared code:** `internal/protocol/mcptunnel` adapts a stream to the SDK's `Transport` and `Connection`, and is used by both agent and hub. It does no I/O: messages leave through a send function and arrive through `Deliver`, which never blocks the tunnel's read loop. A peer that floods a stream without reading answers gets the stream closed.
- **Size:** a JSON-RPC message is at most 768 KiB, inside the 1 MiB frame limit (ADR-0007). Tools keep structured results under 512 KiB and page anything larger with an opaque cursor. Their text content is a one-line summary, so the data isn't sent twice; the SDK would otherwise repeat the JSON as text.
- **Protocol versions:** the SDK negotiates the MCP version. A stream may open with any request (`initialize`, or `server/discover` and self-describing requests in the 2026-07-28 protocol). A response or notification for a stream the agent doesn't know is answered with `end`, so after an agent restart the hub learns at once and opens a new session.

### Agent: the MCP server (`internal/agent/tools`)

- **One SDK server per agent**, serving at most **8 sessions**. When a ninth opens, the least recently used session is closed. A session idle for **5 minutes** is closed. All sessions end when the tunnel drops; the hub opens new ones after the agent reconnects.
- **At most 4 tool calls run at once** across all sessions, to protect the footprint (invariant 9).
- **Hello** reports the capability `mcp`, plus `mcp.write-locked` when the site lock is set.
- **Replies** go out without waiting behind a large snapshot (`tunnel.Client.SendNow`); MCP has no ordering relation to state.
- **Tools answer from data the agent already holds or fetches read-only**, and never return Secrets:

  | Tool | Agent | Class | Source |
  |---|---|---|---|
  | `get_cluster_info` | cluster | read-only | the observed state's summaries and counts |
  | `get_node_inventory` | node | read-only | the observed OS inventory (redacted, fingerprints only), filtered and paged |
  | `get_resources` | cluster | read-only | the watch cache, filtered (#21 PR 3) |
  | `get_events` | cluster | read-only | a filtered live list of events (#21 PR 3) |
  | `get_logs` | cluster | read-only | pod logs, tail-limited and redacted on the agent; RBAC gains `get` on `pods/log` (#21 PR 3) |

### Tool policy: owned by the hub

- **Message:** a new `ToolPolicy` frame (hub → agent) carries a version, the names of disabled tools, and `allow_read_write`.
- **Default:** a tool not listed is exposed if its class is allowed, so read-only tools that a newer agent adds are on by default. An agent with no policy yet exposes its read-only tools.
- **Ordering:** an agent ignores a policy older than the one it holds, because policies can arrive late through another replica. The version is therefore a **hub-wide change counter**, increased by every change at any level, deletes included. Per-level versions would break this: removing an agent override (say version 10) would bring back a site policy with a lower version (say 3), which agents would ignore.
- **Changes apply live:** the agent adds or removes tools and the SDK tells open sessions (`tools/list_changed`). The policy is held in memory only; the hub resends it on every connect, so there are no disk writes (SD-card wear).
- **Storage (#21 PR 4):** the hub stores policies at fleet, site and agent level; the most specific wins.
  - Anyone with `viewer` on the fleet can read them.
  - Changing them needs `admin` on the fleet.
  - Allowing read-write is a separate, audited change.
- **Site lock (option A):** `BP_MCP_NEVER_ALLOW_WRITE=true` (chart `mcp.neverAllowWrite`) keeps read-write tools off whatever the policy says. It is off unless a site sets it. The agent logs when the hub's policy is overridden, and reports the lock in Hello so the hub can show it.
- **Signing:** policy frames travel over the mutually authenticated tunnel. When read-write tools arrive (phase 4), the policy gains the same hub signature as action envelopes, and each write additionally needs its own signed envelope (invariant 4).

### Hub: client and routing (#21 PR 2)

- **No repeated calls:** if a session closes while a call is in flight, the hub opens a new session and tries again only when the call never left this replica; a call the agent may have received is reported as failed, never sent twice (ADR-0018).
- **Opening a session:** a call can start on any replica. That replica opens a stream and publishes its frames to `bp.agent.to.<identity>`, which already reaches the replica holding the tunnel (ADR-0009).
- **Replies:** the holding replica publishes the agent's MCP frames on `bp.mcp.reply.<stream_id>`, with the agent's **verified identity in a header**. The caller listens on that subject and drops any reply whose identity isn't the agent it called, so an agent can't answer in another agent's stream.
- **Session reuse:** the hub keeps an open session per agent while it is in use, and opens a new one after the agent reconnects or ends the stream.
- **Timeouts:** every call has a timeout (default 30 s, at most 2 minutes). When it expires, the SDK sends MCP's cancellation so the agent stops working.
- **Without NATS** (a single-replica lab), the hub calls through the local gateway directly.

### Access and audit (#21 PR 4)

- **Who can do what:**
  - Listing an agent's tools needs `viewer`.
  - Calling one needs `operator`, because logs can contain business data.
  - Both are scoped to the caller's fleets (ADR-0014).
- **Audit:** each call is recorded with who called which tool on which agent, a summary of the arguments, duration, outcome and result size. Results themselves are not stored.
- **Untrusted output:** tool output is cluster data, so it is untrusted (invariant 7). It is labelled as such and only ever goes into a prompt inside a labelled data block.

## Alternatives considered

- **An agent-side tool list as the control:** simple, but the hub couldn't change it, which the project owner rejected. It survives only as the optional site lock.
- **Hub has full control with no site lock (option B):** simpler. But a compromised hub could then enable writes everywhere, and invariant 4 would have to change. Rejected by the project owner.
- **A new MCP session for every call:** stateless and simple, but costs an extra round trip per call over slow links, and the planner makes many calls. Sessions are reused instead, with small limits on the agent.
- **gRPC or bespoke request/response frames instead of MCP:** smaller, but the planner would lose tool discovery and schemas (ADR-0002).
- **NATS request/reply with the inbox chosen by NATS:** it fits one request and one reply, but MCP sessions carry many messages both ways, notifications included. A subject per stream is simpler.

## Consequences

- **Size:** the MCP SDK adds about **1.8 MB** to `bp-agent` (14.4 → 16.3 MB stripped, measured 2026-12-01). Idle sessions cost a few goroutines each, at most 8 sessions. The footprint CI job keeps checking the 50 MiB budget.
- **New tools need care:**
  - each new tool needs a class;
  - a read-write tool needs the phase 4 envelope check before it can be added;
  - output must stay within the budget, paged where it can grow.
- **Footprint:** tool calls share the tunnel's per-tunnel rate limits (ADR-0009). A huge log tail is paged, not sent at once.
- **SDK churn:** the SDK is young and MCP versions move. The SDK is pinned in `go.mod`, and the transport is kept small so an upgrade touches little.
