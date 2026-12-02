# ADR-0019: Site relay: a blind forwarder by default, a trusted cluster-agent relay per fleet on request

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue:** #22 (several PRs: protocol, multiplexer, gateway, relay, path selection, assignment, election, mDNS, simulator and chaos test, UI; then trusted mode)
- **Plan:** §3.8, §3.1, §5

## In plain English

At a site with many machines, one agent, the **relay**, keeps the only connection to the hub, and the other agents at the site send their traffic through it. The hub then holds about one connection per site instead of one per machine, and only the relay needs a way out through the site's firewall.

There are two ways a relay can work, chosen per fleet by a hub admin:

- **Blind (the default).** Each agent keeps its own sealed, mutually authenticated connection with the hub, *inside* the relay's connection. The relay only passes sealed bytes along. It can't read them, change them or pretend to be another machine. If it's hacked, the worst it can do is drop traffic, and the agents then connect to the hub directly.
- **Trusted (opt in).** The relay checks each machine's ID card itself and then speaks for it ("vouches"). The hub saves the memory and CPU of one encrypted session per machine. The price: a hacked relay could pretend to be any machine at its own site. Only a cluster agent can be a trusted relay, the hub still refuses machines that were banned, and signed write instructions are still checked by the machine they're for, not the relay.

Normally the cluster agent is the relay. When Kubernetes is down, the hub picks a node agent to take over (always in blind mode). Agents find the relay from a configured address, from the hub, or by asking on the local network (mDNS). If the relay dies, they go straight to the hub within two minutes, and come back when it recovers.

## Context

PLAN §3.8 expects about 100k agents across 20k sites, with the hub holding about 20k connections. ADR-0009 gave every agent its own mutual-TLS WebSocket and checked that each frame's origin is the certificate's identity, anticipating that relays would "extend this with an explicit list of identities a relay may carry". Issue #22 asks for per-site election (cluster agent leader, or a node agent when Kubernetes is down), LAN discovery, multiplexing with per-stream flow control, direct fallback and return, and a chaos test.

The constraints that shape the design:
- The hub must know for certain which agent a frame is from (invariants 4 and 8). Revocation must work for agents behind a relay.
- Agents dial out; the hub never dials in (invariant 5).
- Footprint: ≤ 50 MiB RSS and ≤ 50 millicores on a Raspberry Pi (invariant 9), for the relay as well as the node agents.
- The project owner wants both an untrusted relay (the default) and, per fleet, a trusted relay that saves hub resources, because machines at one site often fail together anyway.

## Decision

### 1. Two connections at the site, one to the hub

- The relay opens one **relay tunnel**: a WebSocket over mutual TLS to `/v1/relay` on the gateway, subprotocol `blueprint.relay.v1alpha1`, authenticated with the relay's own agent certificate under the ADR-0008 gateway rule. Every message is one `RelayFrame` (`api/proto/blueprint/relay/v1alpha1`).
- **Streams.** The relay multiplexes streams over it: `Open`, `Data` (at most 32 KiB), `Window`, `Close`. The relay picks stream IDs. Each node agent connection at the site is one stream.
- **Per-stream flow control** is credit-based. Each side may send at most the window the other granted (default 64 KiB per stream per direction, from `RelayHelloAck`), and grants more as its reader consumes. Sending past the window is a protocol violation that closes the relay tunnel. One stalled stream never blocks the others, or the tunnel's read loop.
- The multiplexer is `internal/protocol/relaymux`: pure, no I/O, shared by agent and hub (like `mcptunnel`).
- **Compression is off** on the relay tunnel. Blind streams are already-encrypted bytes; trusted-mode frames are small.
- **The relay's own agent** (the cluster agent leader, or the elected node agent) also reaches the hub through its own relay, in process. A site then has exactly **one TCP connection** to the hub.
- **The LAN hop.** A node agent connects to the relay on TCP port **8444** and sends a short preamble: the magic `BPRL1\n` and a length-prefixed `LanOpen` with the identity it claims (used for logs and limits only). The relay answers with a `LanReply`: ready, busy or no-upstream, and the trust mode it will use (blind or trusted). What follows depends on the mode.

### 2. Blind mode (default)

- After the preamble the node agent runs its **ordinary tunnel** inside the stream: TLS to the hub's name, verifying the hub's certificate, presenting its own client certificate, then the WebSocket and frames exactly as for a direct connection. The relay copies bytes both ways.
- **On the hub**, each blind stream becomes a `net.Conn` on a virtual listener that the tunnel server serves with the **same** TLS configuration and HTTP handler as direct tunnels. Every ADR-0009 check applies unchanged:
  - the certificate chain, the current key and revocation;
  - re-validation every 5 minutes;
  - frame origin = certificate identity;
  - "newer connection wins";
  - the per-tunnel rate limits.
- **New rules for relayed tunnels:**
  - the tunnel's identity must have the relay's fleet and site;
  - `gateway.Conn.Via` records the relay's identity and session, for routing, the UI and the audit.
- **Back-pressure:** when a relayed tunnel is throttled, its stream stops granting credit, so the relay stops reading that node's LAN socket and TCP slows the node down.
- **Hub limits per relay tunnel:**
  - at most 256 streams (`--relay-max-streams`);
  - at most 32 still in their TLS handshake (`--relay-max-pending`);
  - the inner handshake must finish within 10 seconds;
  - at most two relay tunnels per site, so a handover can overlap.
- **Routing:** a relayed agent is routed exactly like a direct one: `agent-routes` maps its identity to the replica holding the relay tunnel. The route and connect events gain an optional `via`. MCP (ADR-0016) and, later, action envelopes reach it unchanged.

### 3. Trusted mode (opt in per fleet)

- **Setting.** A fleet-level setting, `relay_trust` = `blind` (default) or `trusted`. Only an `admin` on the fleet can change it, and every change is audited, like the tool policy (ADR-0016).
- **Who may be a trusted relay:** only a **cluster agent**. When a node agent is the elected relay (Kubernetes down), the site uses blind mode for that period. A node may also refuse to be vouched for with `BP_RELAY_TRUST=never`; it then always uses blind mode, or connects directly when the relay offers only trusted mode.
- **The LAN hop in trusted mode** is TLS between the node agent and the relay:
  - **The relay authenticates to the node.** Agent certificates are for client authentication only (ADR-0008), so the relay serves a short-lived self-signed **ephemeral certificate**. It carries an *endorsement*: the relay's agent certificate chain, plus a signature by the relay's agent key over the ephemeral public key and its expiry. The signature is domain-separated (`blueprint relay endorsement v1`), like `pki.SignRenewal`.
  - The node accepts the relay only if all of these hold:
    - the endorsement chain verifies to the node's pinned Blueprint root;
    - it is a **cluster-mode** agent of the node's own fleet and site;
    - the signature verifies;
    - the ephemeral certificate has not expired.
    So a rogue LAN host can't pose as a trusted relay.
  - **The node proves possession of its key to the relay** with ordinary TLS client authentication: the TLS 1.3 `CertificateVerify` signs the handshake transcript with the node's key. The relay checks that the node's chain verifies to the Blueprint intermediate it trusts, that the certificate is a node agent of the relay's fleet and site, and that it has not expired. A LAN host without a site agent's key can't join, whatever identity it claims.
  - The node then speaks its ordinary WebSocket tunnel (`/v1/tunnel`) to the relay. The relay checks every frame's origin against the node's certificate, as the gateway does.
- **Vouching.** For each node, the relay opens a stream with `Open.vouch`: the identity, mode and current-key fingerprint from the node's certificate. Frames then travel on the stream length-prefixed, in plain protobuf inside the relay's TLS.
- **The hub accepts a vouched stream only if all of these hold:**
  - the fleet's setting is `trusted`;
  - the relay tunnel is a cluster agent's;
  - the vouched identity has the relay's fleet and site;
  - the directory says the fingerprint is that identity's current key, and it isn't revoked (the ADR-0008 rule, applied to the fingerprint the relay reports).
  After that, the stream is served by the same gateway code as a tunnel, through a small transport interface: handshake, origin check, rate limits and queue. It has no TLS session or WebSocket of its own, and that saving is the point of trusted mode.
- **Revocation reaches a vouched node** through the hub:
  - Re-validation covers vouched sessions as it covers tunnels. A revoked agent, or a superseded key, is closed with a `Close` that tells the relay why, and the relay closes the node's LAN connection.
  - A reconnect is vouched again and refused again at `Open`. The relay remembers refusals for a minute, so it doesn't hammer the hub.
  - When a node renews its certificate, it reconnects with the new one, as on a direct tunnel, and the relay vouches for the new key.
  - If the fleet goes back to `blind`, the hub closes every vouched stream, and nodes reconnect in blind mode.
- **Writes stay end to end** (invariant 4). An `ActionEnvelope` (phase 4) is signed by the hub's envelope key. That key is certified under the Blueprint root that every agent pins, and the envelope names its target identity. The relay forwards envelope frames **unchanged**. The **target** node verifies the signature against its own pinned root, checks that it is the target and that the validity window holds, then applies its own local policy. A trusted relay can withhold an envelope, but it can't forge or alter one. Read-write tool policies gain the same hub signature (ADR-0016). MCP calls reach the vouched node by identity, as before.
- **What is visible:**
  - the API and UI show each site's mode (blind or trusted, and the effective mode while a node agent is the relay);
  - for each agent, whether it is direct, relayed end to end, or **vouched by** a named relay;
  - metrics separate relayed tunnels from vouched sessions.

### 4. Who is the relay: election and assignment

- **Among cluster agent replicas: a Kubernetes Lease.**
  - The Lease is `bp-agent-relay` in the agent's namespace. It lasts 15 s, is renewed every 10 s, and replicas retry every 2 s.
  - It is hand-written on the dynamic client. client-go's `leaderelection` would link `kubernetes/scheme`, and with it every typed API, which `docs/dependencies.md` forbids.
  - Only the leader runs the tunnel and the relay. All replicas share one identity, so two connected replicas would keep replacing each other ("newer connection wins") and would race each other's key renewals.
- **Per site: the hub picks.**
  - Agents that can relay say so in `Hello` (the capability `relay` and `relay_addresses`).
  - The hub chooses one: a cluster agent before a node agent, then the longest connected, then by name.
  - The choice is stored per site with an increasing **epoch**, by compare-and-set: a NATS KV bucket `site-relays`, or memory with one replica.
  - With NATS, every replica decides from the same `site-relays` bucket (in the hub's NATS permissions) and announces each change on `bp.relay.changed`, so the replicas holding the site's agents tell them; a replica that doesn't hold the relay checks the relay agent's route before starting a grace period. **Trusted mode needs this one consistent relay per site** (vouching, the fleet and site check and revocation all assume it): the hub refuses to enable it on a fleet while relays are decided in memory by more than one replica.
  - The hub tells every agent at the site in a `SiteRelay` frame: the epoch, the relay's identity, its addresses, its mode, `you_are_relay`, and the trust mode.
  - A node agent that is told `you_are_relay` opens its listener and relay tunnel. One that loses the role closes them after its streams have moved.
- **When Kubernetes is down,** the cluster agent's relay disappears. After 30 s (`--relay-grace`), the hub assigns an eligible node agent, which is by now connected directly. When the cluster agent comes back, it takes the role back after it has been connected for 2 minutes (`--relay-return-after`).
- **Why the hub decides and not the LAN:** a relay is only useful while the hub is reachable, multicast is often blocked, and LAN election protocols (bully, Raft) bring split-brain cases of their own.
- **Split brain** (two relays for a while, e.g. a lease handover, or a replica acting on a stale assignment) **is harmless in blind mode.** Every stream still authenticates end to end, and "newer connection wins" removes duplicates. In trusted mode, the hub accepts vouching only from the relay tunnel that holds the current epoch.
- **Opting out:** node agents may become relays by default (approved by the project owner), with a per-node opt-out, `BP_RELAY_ELIGIBLE=false`. The listener is open only while the node is the relay.

### 5. Finding the relay

In order:
1. **`BP_RELAY_ADDR`:** configured addresses.
2. **`SiteRelay` from the hub:** delivered over the agent's own authenticated tunnel, so an agent that started directly learns where to go.
3. **mDNS:** stdlib only. The relay answers a query for `_bp-relay._tcp.local` with an SRV and TXT record (fleet, site, epoch) on its LAN addresses. A node asks only when it has no address from 1 or 2, at most every 60 s. It is a small hand-written querier and responder over `net.ListenMulticastUDP`, with no resident cost when unused. `BP_RELAY_MDNS=false` turns it off.

**Every answer is only a hint.** In blind mode the end-to-end hub handshake decides; in trusted mode the relay's endorsement does (§3). A wrong or hostile address costs at most a failed attempt and a fallback.

### 6. Falling back and returning

- **A node agent leaves the relay when:**
  - it can't connect;
  - the relay answers busy or no-upstream;
  - the hub handshake through the relay doesn't finish within 15 s;
  - the LAN connection drops. TCP keepalive (10 s idle, 5 s × 3 probes) catches a relay host that vanished without a reset.
- It tries the relay once more after 0–5 s of jitter, then connects directly after **0–30 s of jitter**. That spreads a 50-node site over half a minute.
- **When the hub, not the relay, closed the session** (going away, hub restart), the agent stays with the relay and uses its normal backoff. A hub restart therefore doesn't send every node straight at the hub.
- **Returning.** A directly connected agent stays direct for at least 2 minutes. It then probes the relay every 60 s (± jitter), and needs two "ready" answers in a row before it switches. The switch is make-before-break: the agent opens the relayed session first, and the gateway's "newer connection wins" closes the direct one. A new `SiteRelay` epoch triggers the switch at once.
- **Chaos test target:** every node agent is back online within **2 minutes** of the relay being killed.

### 7. Footprint

- **Blind relay,** per stream: two goroutines and a 32 KiB read buffer, with at most one window in flight. That is about 100 KiB, so roughly 5 MiB at 50 nodes. It does no inner cryptography: TLS is only on the outer tunnel. At steady state the load is heartbeats and small deltas, well under the 50 millicore budget.
- **Trusted relay:** it terminates the node agents' TLS and WebSockets on the LAN, at about 60 KiB per node more, roughly 3 MiB at 50 nodes. It is only ever a cluster agent, never a Raspberry Pi node agent pressed into service.
- **Node agents:** the dialer and path logic are small. The relay listener and the mDNS responder run only while the node is the relay; the mDNS querier only while it is searching.
- **Hub:**
  - Blind mode keeps one TLS session per agent: about the ~100 KiB per tunnel measured in ADR-0009. It saves TCP connections, load-balancer and conntrack entries, and site firewall openings, not hub memory.
  - Trusted mode removes the TLS session, the WebSocket and the handshake CPU per vouched agent.

## Alternatives considered

- **Trusted relay as the only mode** (the "explicit identity list" ADR-0009 anticipated): cheapest for the hub, but one compromised pod could impersonate every node agent at its site, answer MCP for them and fake their firmware and OS state. Kept, but only as an opt-in per fleet, never the default.
- **Per-frame signatures by each node agent:** custom cryptography that needs its own replay protection and session binding. It hides nothing from the relay (MCP replies and logs stay readable), and it needs a second scheme for the hub-to-agent direction. Rejected: TLS end to end gives all of this with standard code.
- **yamux or smux as the multiplexer:** a new dependency with its own framing, not versioned with our protocol. The pure `relaymux` is small and follows the `mcptunnel` pattern.
- **Multiplexing inside the existing agent tunnel's frames:** relay data would share the cluster agent's frame queue, rate limits and NATS forwarding. A separate `/v1/relay` endpoint keeps the gateway's accounting per logical agent.
- **client-go `leaderelection`:** it links every typed API (+MBs on the agent).
- **Electing among node agents on the LAN:** split brain, and multicast is often blocked (above).
- **A hub-issued server certificate for relays** (a new EKU and SPIFFE form) instead of the endorsed ephemeral certificate: it would change the PKI and enrolment for every agent, for a check the endorsement already gives.
- **An mDNS library** (`hashicorp/mdns` with `miekg/dns`): about 1.5 MB on the agent for a query and an answer we can write with the standard library.

## Consequences

- **ADR-0009's "explicit list of identities a relay may carry" is replaced by this ADR.** In blind mode a relay carries nothing on its own authority. In trusted mode it vouches only within its own site, under the hub's checks above.
- **Two endpoints, two subprotocols.** The relay protocol is versioned like the agent protocol (`buf breaking` in CI).
- **Registration and renewal** (`/v1/register`, `/v1/renew`) are carried by the relay as well, blind, as registration streams (ADR-0022, #136).
- **The hub must keep the NATS permission list** (#62's `deploy/nats/hub-account.conf`) in step with the new `site-relays` bucket.
- **How we'd know this was wrong:**
  - hub memory per agent becomes the limit at the P9 scale tests (move more fleets to trusted mode, or revisit the default);
  - the relay misses its footprint budget on the Pi rig;
  - recovery after a relay kill misses 2 minutes in the chaos test.

## Update 2026-12-02: as built (#22)

- **Returning to the relay is a fast reconnect,** not make-before-break: every reconnect re-sends the snapshot and ends MCP sessions anyway, so overlapping two sessions would gain nothing (agreed with the project owner).
- **A fleet's trust mode** applies at once on the hub replica where it was changed and within 30 s on the others. Agents already relayed blind move to vouched at their next reconnect; leaving trusted mode closes every vouched stream at once, so those agents reconnect blind.
- **The relay pings vouched node agents** on the LAN at the hub's heartbeat interval, as the gateway pings direct tunnels (the hub doesn't ping a vouched stream; the relay tunnel's own pings cover the WAN).
- **Simulator and chaos test:** `bp-sim --relay` runs the real relay and path code; `TestRelayChaos` kills a relay carrying 20 node agents and sees them all back online in about 30 s (target 2 minutes). `TestTrustedRelayEndToEnd` checks that a trusted fleet's node agents end up vouched for.

## Update 2026-12-02: registration and renewal through the relay (#136)

- A relay tunnel also carries **registration streams** (`StreamPurpose = REGISTRATION`): a node agent's own HTTPS to the hub's registration API, always blind, even when the relay is trusted. A brand-new agent can therefore enrol, and any agent renew or recover, at a site where only the relay reaches the hub. The design, limits and security argument are in ADR-0022.
