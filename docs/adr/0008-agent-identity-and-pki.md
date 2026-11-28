# ADR-0008: Agent identity, PKI and enrolment

- **Status:** accepted
- **Date:** 2026-11-28
- **Issue:** #19 (delivered in three PRs: PKI core, hub enrolment, agent identity)
- **Plan:** §5

## In plain English

Every agent gets a digital ID card (a certificate) that the hub can check, and the hub has its own ID card that agents check. Both sides prove who they are before anything else is said ("mutual TLS").

- A site joins with a **one-time enrolment code**. The agent makes its own secret key, which never leaves it, and the hub signs its ID card.
- ID cards last **7 days** and renew themselves automatically. A stolen card is only useful briefly.
- A site that has been **offline for weeks** (a ship, say) can still get a new card when it returns, as long as it proves it holds the same secret key and hasn't been banned. How long a site may be offline is a setting, default 90 days.
- For a **quick lab**, the hub can make its own certificate authority automatically, and can get its public certificate from **Let's Encrypt**, so joining a site needs only the hub's address and the one-time code.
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

### Blueprint CA

- **Two tiers:** a root (10 years), kept **offline**, signs an intermediate (1 year) held by the hub. The intermediate signs agent certificates. It's constrained with path length 0.
- **Root modes:**
  - `lab`: the hub generates root and intermediate on first start. Convenient, not for production.
  - `managed`: `bp ca init` generates both on an admin machine, and only the intermediate goes to the hub.
  - `external`: an intermediate signed by **your enterprise CA** is loaded instead.
- **Algorithms:** ECDSA P-256 with SHA-256 throughout. It's fast on a Raspberry Pi and accepted by every TLS stack and load balancer.
- The hub accesses CA keys only through Go's `crypto.Signer` interface, so moving to a KMS, HSM or TPM later changes only the loader.
- Serial numbers are 128-bit random. `NotBefore` is backdated 5 minutes to tolerate clock skew. An issued certificate never outlives its issuer.

### Enrolment

- An admin runs `bp enrol create --fleet F --site S [--cluster C] [--ttl 24h]` and gets a token `bpe_<id>.<secret>`, plus a ready-to-paste agent command.
- The hub stores **only a SHA-256 hash** of the secret, with its scope and expiry. Tokens are **single-use**, consumed atomically.
- The agent generates its key locally, then sends `POST /v1/enrol {token, CSR}`:
  - The hub checks that the CSR's identity lies within the token's scope and obeys the mode rules (`internal/protocol.ValidateIdentity`).
  - It also checks that the CSR asks for nothing else: exactly one URI SAN, and no DNS, IP or email SANs.
  - It then consumes the token, records the agent and its public-key fingerprint, and returns the certificate chain.

### Renewal and offline recovery

- **Leaf validity is 7 days**, renewed after 50% via `POST /v1/renew` over mTLS, with a **new key every time**.
- **Recovery by key:** an *expired* certificate is accepted for renewal only if all of these hold:
  - its chain verifies;
  - its public key matches the fingerprint the hub recorded;
  - the agent isn't revoked;
  - it expired less than `maxOffline` ago. Default 90 days, configurable per fleet group, e.g. 365 days for ships.
- Beyond `maxOffline`, the site re-enrols with a new token.

### Revocation

- Revocation is an agent record flag (`revoked_at`).
- The gateway (#20) checks it during each handshake against an in-memory set kept fresh over NATS.
- There's no CRL or OCSP: short leaf lifetimes keep the revoked set small, and agents never need to reach a revocation endpoint.

### Storage on the agent

- **Node agent:** `/var/lib/blueprint/identity/` (systemd `StateDirectory`), with the key at mode 0600.
- **Cluster agent:** one Secret, `bp-agent-identity`, in its own namespace. A namespaced Role grants access to that Secret by name only. The agent still can't read any other Secret, and the e2e test proves it.
- Both are behind a `KeyStore` interface; a TPM implementation can be added later (P9).

## Alternatives considered

- **Strict 24-hour certificates, re-enrol after any longer outage:** unworkable for ships and remote sites.
- **Long-lived (e.g. 1-year) agent certificates:** simpler, but a stolen certificate stays useful for a long time and revocation becomes critical. Rejected in favour of short certificates plus recovery by key.
- **Let's Encrypt for agent certificates:** not possible. Public CAs don't issue client certificates with SPIFFE URI SANs, and Blueprint must own agent identity anyway.
- **CRL/OCSP:** extra infrastructure agents might not reach; unnecessary with short lifetimes and gateway-side checks.
- **Ed25519:** smaller and fast, but not accepted by some load balancers and enterprise PKIs.
- **Trust on first use for the hub's certificate:** convenient but open to man-in-the-middle at enrolment. Rejected; the `letsencrypt` mode gives the same convenience safely.

## Consequences

- `internal/pki` holds the certificate logic shared by hub and agent: SPIFFE IDs, CSRs, issuing, verifying and PEM handling. It has no I/O.
- The hub needs Postgres tables for tokens and agent records (PR 2). The agent needs a key store and renewal loop (PR 3). The gateway (#20) enforces mTLS and revocation.
- Lab mode is deliberately easy, and the hub logs a loud warning when it's used. Production refuses to start without explicitly configured CA material.
- Changing algorithms, moving keys into an HSM or TPM, or switching the root's owner are all localized changes behind `crypto.Signer` and `KeyStore`.
