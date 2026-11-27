# ADR-0002: Run MCP over an agent-initiated mTLS WebSocket tunnel

- **Status:** accepted
- **Date:** 2026-11-27
- **Plan:** §3.1, §3.7

## Context

Edge sites sit behind NAT, may have no inbound reachability or internet access, and connect only intermittently. We still want each agent to expose its capabilities as MCP tools so the hub (and the model, through the hub) can discover and call them in a standard way.

## Decision

Each agent opens a long-lived WebSocket over mTLS to the hub. MCP JSON-RPC messages travel over that socket with the **hub as MCP client and the agent as MCP server**, multiplexed alongside Blueprint control messages (state snapshots and deltas, heartbeats). Node agents normally reach the hub through an elected site relay that multiplexes their streams; they fall back to connecting directly.

## Alternatives considered

- **Hub dials agents (standard MCP over HTTP):** impossible behind NAT; needs inbound firewall rules at every site.
- **Anthropic API MCP connector straight to agents:** needs a publicly reachable URL per agent, and bypasses hub policy, audit and redaction.
- **Plain gRPC without MCP:** workable, but loses tool discovery and schemas the planner can consume directly.

## Consequences

We need a custom MCP transport (small). Connection state is held by the gateway; routing calls to the right gateway replica goes via NATS. The hub stays in the path of every call, which is where policy, signing and audit must live anyway.
