# ADR-0013: Separate the node agent's privileges into a socket-activated helper

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #73
- **Extends:** ADR-0012

## In plain English

The node agent talks to the hub over the network, so it runs with no special rights: if it were ever broken into, the intruder would get very little. But some things Blueprint must see, and later change, need administrator rights. The k3s configuration file is one; the list of OS snapshots is another.

So those jobs go to a second, tiny helper:

- It has **no network at all**, and it runs only for the moment it's asked.
- It does a fixed list of reads and **blanks out secrets before handing anything over**. A password or token is replaced by a fingerprint, which changes when the secret changes but can't be turned back into the secret.

The network-facing agent never sees a secret. When Blueprint starts making changes (P4), the changes go through this helper too, and it will check the hub's signature itself.

## Context

ADR-0012 kept the node agent unprivileged, so it reports some sections as unavailable:

- the k3s/RKE2 `config.yaml` (root-only);
- the snapper snapshot list, and with it whether a reboot is pending;
- root-only managed files;
- the containerd that k3s bundles.

Blueprint must manage the k3s config, and P4 will write to the host: config, packages, sysctls, units and snapshots. The agent's systemd unit promised to add privilege "deliberately, one capability at a time, with a security review".

## Decision

1. **Two processes from one binary:**
   - **`bp-agent node`** stays unprivileged, now as the fixed system user `bp-agent` (sysusers.d) instead of `DynamicUser`. It is the only process with network access.
   - **`bp-agent priv`** is the helper.
2. **Socket activation.** `bp-agent-priv.socket` listens on `/run/bp-agent-priv.sock`, mode 0660, group `bp-agent`, so only the agent may connect. Each connection starts one `bp-agent-priv@.service` with the connection as stdin and stdout (`Accept=yes`, at most 4 at once). Nothing privileged stays running, and no extra dependency is needed.
3. **The helper takes no input.** It ignores whatever the agent sends, runs a fixed set of reads, writes one JSON report (`osinv.Privileged`, versioned) and exits. The reads are:
   - `snapper --jsonout list`;
   - the k3s/RKE2 config, merged and redacted;
   - hashes of the managed files (the same `BP_MANAGED_PATHS`);
   - the version of the bundled containerd.

   With no requests to parse, there's nothing for a compromised agent to inject.
4. **Redaction happens in the helper.** Secret config values become `[redacted hmac:<16 hex>]`: an HMAC-SHA256 under a per-host salt, generated once into the helper's 0700 state directory. A rotated token shows as a changed value, so it can drift. Without the salt, neither the agent nor the hub can test guesses against a fingerprint. URL credentials (e.g. in `datastore-endpoint`) are still removed outright.
   - For the same reason, a managed file that isn't world-readable gets a salted HMAC digest and no size, not a plain SHA-256. Otherwise anyone who sees the report could rebuild a file such as the k3s `config.yaml` from its redacted contents around a guessed token and check each guess against the plain hash. World-readable files keep their plain hash.
5. **The helper's sandbox:**
   - root, with the capability bounding set limited to `CAP_DAC_READ_SEARCH`;
   - `NoNewPrivileges`, `ProtectSystem=strict`, `PrivateNetwork=yes`, `IPAddressDeny=any`, `RestrictAddressFamilies=AF_UNIX` (the connection, and D-Bus for snapper);
   - the agent's syscall filter;
   - `RuntimeMaxSec=90` and `MemoryMax=64M`.
6. **The agent uses the helper when its socket exists** (`--priv-socket`, `BP_PRIV_SOCKET`; empty turns it off).
   - Its report replaces the agent's own snapshot, config, managed-file and bundled-runtime sections.
   - With no socket, the agent behaves as in ADR-0012.
   - A failing helper is reported as `unavailable: privileged helper` and doesn't stop the inventory.
7. **P4 (writes) extends the helper, not the agent.**
   - Write operations will be requests to the helper carrying a hub-signed action envelope.
   - The helper verifies the envelope (invariant 4) and the local policy itself before acting.
   - Those requests come with their own ADR and security review. The read side stays input-free.

## Alternatives considered

- **`CAP_DAC_READ_SEARCH` on the agent:** one line of config, but the network-facing process could read every secret on the host (`/etc/shadow`, k3s tokens, private keys).
- **ACLs on specific files for the agent's user:** fragile (k3s and package updates can reset them), and they don't cover `snapper list`, which needs root or snapper's own ACLs. Those also grant snapshot create, delete and rollback.
- **A long-running privileged daemon:** more resident memory on Pi-class hosts, and a standing privileged process. Socket activation runs the helper only when asked.
- **Plain `[redacted]` for secrets:** safe, but a rotated or wrong token would be invisible to drift detection.

## Consequences

- With the helper installed (`bp-agent-priv.socket` enabled, the `bp-agent` user created), the inventory is complete: snapshots, pending reboot, k3s/RKE2 config with fingerprinted secrets, every managed file's hash, and bundled containerd.
- Installs need three more files: the sysusers.d entry, the socket and the service template. Moving from `DynamicUser` to `User=bp-agent` keeps the agent's state directory, because systemd moves `/var/lib/private/blueprint` back.
- Each collection (every 5 minutes) starts one short helper process: one fork, one snapper call, a few file reads.
- `make inventory-images` (CI) runs the helper as root in the SLE BCI 16, Tumbleweed and Ubuntu images, checks that a k3s token comes back only as a fingerprint, and verifies the unit files with `systemd-analyze verify`.
