# ADR-0008: Agent identity, PKI and enrolment

- **Status:** accepted
- **Date:** 2026-11-28
- **Issue:** #19 (delivered in three PRs: PKI core, hub enrolment, agent identity)
- **Plan:** §5

## In plain English

Every agent gets a digital ID card (a certificate) that the hub can check, and the hub has its own ID card that agents check. Both sides prove who they are before anything else is said ("mutual TLS").

- **One installation image can provision hundreds of machines.** The image carries a fleet **registration token** that lets a machine *ask to join*, not join by itself. On first boot each machine makes its own secret key, which never leaves it, and phones home with its hardware details (serial number, MAC addresses).
- The hub then gives each machine its **own identity** (site, cluster, node name), either automatically from an **inventory list** you upload (serial → site), or once you **approve** it in a queue. In a quick lab it can approve everything automatically.
- ID cards last **7 days** and renew themselves automatically. A stolen card is only useful briefly.
- A site that has been **offline for weeks** (a ship, say) can still get a new card when it returns, as long as it proves it holds the same secret key and hasn't been banned. How long a site may be offline is a setting, default 90 days.
- For a **quick lab**, the hub can make its own certificate authority automatically, and can get its public certificate from **Let's Encrypt**, so a machine needs only the hub's address and the registration token.
- In **production**, you can plug in your **company's own certificate authority**.

## Context

Agents run at remote sites with patchy, sometimes weeks-long connectivity, on hardware ranging from servers to Raspberry Pis. The hub must know exactly which fleet, site, cluster and node it's talking to (CLAUDE.md invariant 8). Agents must know they're talking to the real hub. Non-developers must be able to stand up a working lab quickly, and production must meet enterprise PKI expectations.

## Decision

### Two separate trust chains

1. **Agent identity (client certificates):** always issued by the **Blueprint CA**.
   - Agents prove identity with an X.509 certificate whose only subject alternative name is a SPIFFE ID, `spiffe://blueprint/<fleet>/<site>/<cluster>/<node>`. A missing cluster or node is written `_`, which is never a valid DNS-1123 label, so it's unambiguous.
   - Extended key usage is client authentication only.
2. **Hub identity (server certificate)** has three modes:
   - `blueprint` (default): issued by the Blueprint CA; agents get the CA bundle at enrolment.
   - `letsencrypt`: ACME. Agents trust the system roots, so enrolment needs only a URL and a token. Intended for labs with a public DNS name.
   - `provided`: any certificate you supply, e.g. from cert-manager or an enterprise CA.
   - Implementation note (`--tls-mode`, default `off` for TLS terminated in front of the hub):
     - `blueprint` certificates last 30 days and are reissued after two thirds of that; IP addresses go in the IP SAN.
     - `letsencrypt` uses TLS-ALPN-01, so the hub must be reachable on 443 at its names; ACME is only ever asked for the configured names.
     - `provided` files are re-read when they change, and a bad update keeps the previous pair.
     - The Helm chart offers `off`, `blueprint` and `provided`; in Kubernetes, cert-manager plus `provided` replaces `letsencrypt`.

### Blueprint CA

- **Two tiers:** a root (10 years), kept **offline**, signs an intermediate (1 year) held by the hub. The intermediate signs agent certificates. It's constrained with path length 0.
- **Root modes:**
  - `lab`: the hub generates root and intermediate on first start. Convenient, not for production.
  - `managed`: `bp ca init` generates both on an admin machine, and only the intermediate goes to the hub.
  - `external`: an intermediate signed by **your enterprise CA** is loaded instead.
- **Algorithms:** ECDSA P-256 with SHA-256 throughout. It's fast on a Raspberry Pi and accepted by every TLS stack and load balancer.
- The hub accesses CA keys only through Go's `crypto.Signer` interface, so moving to a KMS, HSM or TPM later changes only the loader.
- Serial numbers are 128-bit random. `NotBefore` is backdated 5 minutes to tolerate clock skew. An issued certificate never outlives its issuer.

### Registration (one image, many machines)

The hub never creates keys or certificates in advance per site or node. A single image carries one token, and machines get individual identities when they phone home. This is the golden-image pattern used by Rancher Elemental, Talos and SPIRE node attestation.

1. **Registration tokens.** `bp token create --fleet F [--site-group G] [--site S] [--max-uses N] [--ttl D]` creates `bpr_<id>.<secret>` and prints a ready-to-paste image or agent snippet.
   - The hub stores **only a SHA-256 hash** of the secret, with its scope, use count, expiry and revocation state.
   - A token is **multi-use by default**, so it can be baked into an image. With `--max-uses 1` and `--site` it acts as a classic one-time enrolment code.
   - Tokens can be **revoked or rotated** at any time. Machines already approved are unaffected.
2. **First boot.** The agent generates its key locally and sends `POST /v1/register {token, public key, hardware facts}`, outbound only.
   - The facts are: system serial, manufacturer, model, MAC addresses, hostname, and the TPM endorsement key if present.
   - The hub records a **pending registration**, keyed by the key fingerprint.
3. **Identity assignment.** The hub assigns fleet, site, optional cluster and node name using the first route that applies:
   - **Inventory match:** an admin-uploaded manifest (`bp inventory import machines.csv`: serial or MAC → site, cluster, node name) matches the facts. The registration is approved automatically with those names.
   - **Approval queue:** otherwise it waits in `bp registrations list`. An admin approves it and assigns its site (UI later).
   - **Lab mode:** approves everything automatically. The site comes from the token's scope, or a generated name; the node name comes from the hostname, or else the serial.
   - **Duplicate detection:** a serial or MAC already bound to a different key is never auto-approved. It's flagged for a human.
   - Default policy: **production requires an inventory match or manual approval. A token alone never yields an identity.**
4. **Issuing.** The agent polls `POST /v1/register/status` (outbound, with backoff).
   - Once approved, it sends a CSR for the **assigned** identity. The hub checks the CSR exactly matches the assignment, using strict parsing (exactly one URI SAN, nothing else) and `internal/protocol.ValidateIdentity`.
   - The CSR's key must be the registered key.
   - The hub returns the certificate chain. From then on, renewal and recovery work as below.

**Threat note.** An image can be copied, so the token inside it is **not a secret against image theft**. It only lets a machine *queue* for approval. Serial numbers can be spoofed, so inventory matching is a convenience control backed by duplicate detection and token scoping, not strong proof.

**Strong hardware attestation** is a planned hardening step (P9): proving with a TPM that a machine holds the endorsement key listed in the manifest. The registration request already carries the endorsement key so it can be added without a protocol change.

### Renewal and offline recovery

- **Leaf validity is 7 days**, renewed after 50% via `POST /v1/renew`, with a **new key every time**.
- **How a renewal proves who it is:** the agent sends an identity CSR for a *new* key, plus a signature over that CSR made with its *current* key (`pki.SignRenewal`, domain-separated). The hub verifies the signature against the current public key it recorded. This is the same proof of possession mTLS would give, but it works whether the current certificate is valid or long expired, and before the hub's TLS is in place.
- On success the hub records the **new** key as current, as a compare-and-set on the old key. Of two racing renewals, say the real agent and a copy of its key, exactly one wins. A copied key therefore works only until the real agent next renews; a refused stale-key renewal is logged as a warning.
- **Recovery by key:** the same request is accepted after the certificate has expired, only if all of these hold:
  - the signature verifies against the recorded current key;
  - the agent isn't revoked;
  - it expired less than `maxOffline` ago. Default 90 days, configurable per fleet group, e.g. 365 days for ships.
- Implementation note: `maxOffline` is a hub-wide setting today (`--max-offline`); per-fleet-group values come with fleet groups.
- **Beyond `maxOffline`**, the renewal is refused and the hub **retires** the agent: its identity and hardware are freed. The machine registers again with a new key, for example with the image's registration token, and goes through normal approval. A matching inventory entry, or lab mode, approves it automatically into the same identity.
- An unknown identity gets the same answer as a bad signature, so unauthenticated callers can't probe which identities exist.

### Revocation

- **Admin revocation** (`bp agents revoke`, `POST /api/v1/agents/revoke`) sets the agent's `revoked_at` and marks its registration `revoked`.
  - The identity becomes free for a replacement machine.
  - The old hardware stays flagged, so if the same serial or MAC registers again, a human must approve it.
  - **Retirement** (beyond `maxOffline`) is the same, except that it frees the hardware too.
- Every revocation and retirement is kept in `agent_revocations` (identity, key, certificate serial, reason, time), even after the identity is reused.
- **Gateway rule (#20):** a client certificate is accepted only if:
  - its chain verifies to the Blueprint CA and it hasn't expired;
  - its public key is the identity's **current** key in `agents`;
  - that row isn't revoked.
- Superseded keys (rotated by renewal) and revoked agents' certificates both fail this rule, even while they are still within their 7 days. The gateway keeps the current keys in memory, kept fresh over NATS.
- There's no CRL or OCSP: short leaf lifetimes keep the revoked set small, and agents never need to reach a revocation endpoint.

### Storage on the agent

- **Node agent:** `/var/lib/blueprint/identity/` (systemd `StateDirectory`), with the key at mode 0600.
- **Cluster agent:** one Secret, `bp-agent-identity`, in its own namespace. A namespaced Role grants access to that Secret by name only. The agent still can't read any other Secret, and the e2e test proves it.
- Both are behind a `KeyStore` interface; a TPM implementation can be added later (P9).

## Alternatives considered

- **Pre-generating a key, certificate or one-time token per site or node:** rejected. One image must provision hundreds of machines, and keys must be generated on the machine and never leave it.
- **Accepting the image token alone as proof of identity:** rejected. Anyone holding a copy of the image could join as any machine.
- **Strict 24-hour certificates, re-register after any longer outage:** unworkable for ships and remote sites.
- **Long-lived (e.g. 1-year) agent certificates:** simpler, but a stolen certificate stays useful for a long time and revocation becomes critical. Rejected in favour of short certificates plus recovery by key.
- **Let's Encrypt for agent certificates:** not possible. Public CAs don't issue client certificates with SPIFFE URI SANs, and Blueprint must own agent identity anyway.
- **CRL/OCSP:** extra infrastructure agents might not reach; unnecessary with short lifetimes and gateway-side checks.
- **Ed25519:** smaller and fast, but not accepted by some load balancers and enterprise PKIs.
- **Trust on first use for the hub's certificate:** convenient but open to man-in-the-middle at enrolment. Rejected; the `letsencrypt` mode gives the same convenience safely.

## Consequences

- `internal/pki` holds the certificate logic shared by hub and agent: SPIFFE IDs, CSRs, issuing, verifying and PEM handling. It has no I/O.
- The hub needs Postgres tables for registration tokens, pending registrations, the inventory manifest and agent records (PR 2). The agent needs a key store and renewal loop (PR 3). The gateway (#20) enforces mTLS and revocation.
- Lab mode is deliberately easy, and the hub logs a loud warning when it's used. Production refuses to start without explicitly configured CA material.
- Changing algorithms, moving keys into an HSM or TPM, or switching the root's owner are all localized changes behind `crypto.Signer` and `KeyStore`.

## Update 2026-11-29: chain verification and root pinning (#63)

- At registration and renewal the hub returns the agent's certificate, its CA certificate(s) and, when it knows it, the root (`pki.CA.ChainWithRoot`). TLS chains still stop below the root.
- The agent accepts a chain only if it is a single path: each certificate is signed by the next, and the leaf verifies to the last one for client auth, with the agent's key and the requested identity.
- The last certificate (the root) is pinned. Every later chain must still contain the pinned certificate. A rotated intermediate under the same root is therefore fine, and an agent saved with an older, intermediate-only chain moves its pin up to the root on its next renewal.
- A chain that doesn't contain the pin fails with `ErrRootChanged`, and the agent doesn't retry. A new root means the agent must re-register.
- Without `BP_HUB_CA`, the tunnel trusts the system roots plus the pinned root. That is what lets a lab gateway certificate verify without copying `root.pem`.
- With the lab switch `BP_ALLOW_INSECURE_HUB` (plain http), the first registration is trust-on-first-use. After that, the pin protects later renewals and the tunnel.
