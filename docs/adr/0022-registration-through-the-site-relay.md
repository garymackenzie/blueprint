# ADR-0022: Carry registration and renewal through the site relay, blind

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue:** #136 (several PRs: this ADR and the protocol, the gateway, the hub's two backends, the relay, the agent's route choice, the simulator test)
- **Plan:** §3.8, §5

## In plain English

At some sites only the relay can reach the hub. Until now a machine there could connect through the relay, but it couldn't **get** its ID card (register) or **renew** it every few days, because those requests went straight to the hub.

- Now they can go through the relay too, **sealed the same way as blind mode**: the machine's encrypted HTTPS session ends at the hub's own certificate, so the relay only passes scrambled bytes. It can't read the registration token, change the request, see the machine's new secret key (that never leaves the machine anyway), or get an ID card for itself in the machine's name.
- The machine checks it is talking to the real hub exactly as it does without a relay.
- This is always sealed, even for a fleet whose relay is "trusted" (ADR-0019): a new machine has no ID card to show the relay, and a renewal already carries its own proof.
- Where TLS for the hub is handled by an ingress in front of it (the Helm chart's default), the hub passes the sealed bytes on to that ingress. The chart fills that address in from its ingress host.
- A machine uses the same way to the hub for registration as for its connection, and tries the other way if that fails. A brand-new machine that doesn't know its fleet yet can find the relay on the local network (mDNS): that answer is only a hint, and the hub checks the fleet.
- The approval queue shows which relay a registration arrived through.

## Context

ADR-0019 left registration (`/v1/register`, `/v1/register/status`, `/v1/register/certificate`) and renewal (`/v1/renew`, ADR-0008) going directly from each agent to the hub's API, and named carrying them as a follow-up. At a site whose firewall lets only the relay out, a node agent can then never enrol, and loses its identity seven days after its last renewal.

Constraints:
- The relay must not be able to read or alter the exchange (issue #136), as in blind mode: the token, the CSR and the returned chain stay between the agent and the hub.
- A brand-new agent has no client certificate, so it can't use the mutual-TLS gateway (port 8443) or a trusted relay's LAN TLS.
- The registration API is served by the hub's API server, not the gateway. Its certificate is the hub certificate (ADR-0008 `--tls-mode`), or, with `--tls-mode off` (the chart's default), an ingress's certificate the hub never holds.
- Agents dial out; the hub never dials in (invariant 5). Agent code never imports hub code (invariant 6).

## Decision

### 1. A registration stream on the relay tunnel

- `StreamPurpose` (`relay.proto`) says what a stream carries: `TUNNEL` (the default, 0) or `REGISTRATION`. It is set on the LAN preamble (`LanOpen.purpose`) and on the relay tunnel (`Open.purpose`).
- A registration stream carries the agent's **own HTTPS** to the hub's registration hostname, byte for byte, as a blind tunnel stream carries its TLS. The agent's HTTP client is unchanged except for how it dials: TLS, the server name and the certificate check are the ones a direct request uses.
- Registration streams are **always blind**: the relay answers `LanReply.trust = BLIND` even when the hub trusts it, and an `Open` with both `purpose = REGISTRATION` and a `vouch` is a protocol violation that closes the relay tunnel.
- The hub says whether it accepts them in `RelayHelloAck.registration`. When it doesn't, the relay answers `STATUS_REFUSED` at once and the agent goes direct.
- **Never over plain http:** an agent whose hub URL is `http://` (lab `BP_ALLOW_INSECURE_HUB`) never registers through a relay, since the relay could read the token.

### 2. On the hub: serve or forward

The gateway hands each registration stream to a `RegistrationBackend`, with the relay tunnel's authenticated identity. There are two:
- **Serve** (the hub holds its certificate: `--tls-mode` `blueprint`, `letsencrypt` or `provided`). The stream goes to an in-process HTTP server with the hub's own TLS configuration (no client certificate) and a handler that serves **only** the four machine routes; everything else is 404. The request knows which relay carried it.
- **Forward** (`--relay-registration-upstream host:port`, for TLS terminated in front of the hub). The hub opens a TCP connection to that address (the ingress) and copies bytes both ways; TLS ends at the ingress exactly as for a direct registration. The hub chooses the address, never the relay or the agent, so this is not an open proxy. It takes precedence over serve mode when set. The chart sets it to `<ingress.host>:443` when its ingress is enabled and `tls.mode` is `off`; an admin can override it.
- With neither, the hub offers no relayed registration and logs why at start.

### 3. Rules for relayed requests (serve mode)

- **Registration:** the token's fleet must be the relay's fleet, and the token's site, if it has one, the relay's site. This is checked only after the token's secret has verified, so it reveals nothing to a caller without the token.
- **Renewal:** the identity in the CSR must have the relay's fleet and site, the rule relayed tunnels follow (ADR-0019 §2). This is checked before the agent is looked up, so it can't reveal which identities exist.
- A mismatch is answered **421 Misdirected Request**, never 403: a 403 on renewal tells an agent to discard its identity and register again (ADR-0008). The agent treats 421 as "try another way".
- The registration records the relay it arrived through (`via_relay`, an identity key), shown in the admin API and the approval queue. It is a hint for the admin, not proof: the decision (inventory, approval, lab) is unchanged, and the route grants nothing.
- In forward mode the hub can't see inside the stream, so these checks don't apply; the properties in §5 don't depend on them.

### 4. Limits

- **Relay (LAN side):** at most 4 registration streams at once, and per LAN source address at most 3 in a burst and 6 a minute; over either, `STATUS_BUSY`. A stream lives at most 2 minutes.
- **Hub, per relay tunnel:** at most 8 registration streams at once (`--relay-max-registration`), **separate** from the 32 tunnel handshakes, so a registration flood can't stop node agents reconnecting. A stream lives at most 2 minutes. Serve mode's HTTP server uses short header, read and idle timeouts, and the existing 64 KiB body limit.
- A hub-wide registration rate limit (direct requests too) is a separate issue.

### 5. The agent: which way

- `relay.Path.DialRegistration` dials for the registration client:
  - Routes, in order: this agent's own relay in process (a relay's own renewal then uses its existing tunnel, keeping one connection per site), the site relay (configured, named by the hub's `SiteRelay`, or found by mDNS), and direct.
  - It follows the tunnel: when the tunnel is direct, direct comes first.
  - A route that fails to connect, or answers anything but ready and blind, is skipped for the next one in the same dial. When a request fails below HTTP (say, the TLS handshake through the relay), or with 421, the next dial starts with the other kind of route.
  - Its state is separate from the tunnel's: a relay that can't carry registration doesn't send the tunnel direct.
- **Offline recovery** (ADR-0008 key-pinned renewal after a long outage) works through the relay unchanged: the renewal's proof is a signature by the current key, which needs no valid certificate. If the relay itself was offline too long, it renews directly first (its tunnel needs a valid certificate), as it can reach the hub.
- **Finding the relay before registering:** `BP_RELAY_ADDR`, or mDNS. An agent that doesn't know its fleet accepts any relay's mDNS answer, and one that knows its fleet but not its site accepts any relay of its fleet. These are hints: the hub's certificate check and the fleet rule in §3 decide.

### 6. Why the relay can't attack the exchange

- **Steal or replay the token:** it travels inside TLS to the hub's registration name, checked against `BP_HUB_CA` or the system roots, as a direct request is. The relay sees ciphertext; TLS rejects replayed records; there is no relayed plain http.
- **Swap the CSR:** the CSR is inside TLS and signed by the agent's new key. The agent accepts only a chain for its own key and identity that contains its pinned root (ADR-0008).
- **Get a certificate as another identity:** a renewal must be signed by that identity's current key. Registering its own key with an image token it happens to hold goes through the normal approval or inventory and duplicate detection, as from any machine.
- **Learn the private key:** it never leaves the agent.
- **Make an agent discard its identity:** the hub's answers are inside TLS; the relay can only drop the stream, and the agent then tries direct.
- **Use the hub as a proxy:** in serve mode a stream reaches only the four machine routes; in forward mode only the configured upstream.

## Alternatives considered

- **The relay re-sends the requests over its own tunnel:** it would read the token and could withhold or reorder steps at will. Rejected: it breaks the blind model.
- **The relay opens its own TCP connection to the hub's API:** works with any TLS setup, but needs a second firewall opening per site, gives up one connection per site, and makes every relay a TCP forwarder. Rejected.
- **Serve registration on the gateway port (8443):** the gateway requires client certificates, and its certificate in the chart's default setup is issued by the Blueprint CA, which a new agent doesn't trust yet. Rejected.
- **Let a trusted relay vouch for registrations:** a new agent has nothing to vouch with, and renewal proves itself. Rejected: registration is always blind.
- **Answer a site or fleet mismatch with 403:** would make a renewing agent wipe its identity. 421 instead.

## Consequences

- ADR-0019's follow-up on registration is done; its consequences now point here.
- The relay protocol gains `StreamPurpose`, `Open.purpose`, `LanOpen.purpose` and `RelayHelloAck.registration` (additive).
- The hub gains `--relay-registration-upstream` and `--relay-max-registration`; the chart gains an optional ingress and `relay.registrationUpstream`.
- `registrations.via_relay` is a new nullable column.
- How we'd know this was wrong: relayed registrations fail where direct ones work (e.g. hairpin to the ingress), or registration floods through a relay show up in hub CPU before the separate rate-limit issue lands.
