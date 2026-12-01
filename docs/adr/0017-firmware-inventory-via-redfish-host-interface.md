# ADR-0017: Read firmware inventory through the Redfish Host Interface, from two socket-activated helpers

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #25 (several stacked PRs: this ADR; SMBIOS type 42; Redfish client; firmware drivers; BMC helper; node-agent wiring; link helper; simulator and UI)
- **Plan:** §3.1, §3.4, §3.9, §5
- **Extends:** ADR-0012, ADR-0013

## In plain English

Servers from HPE and Dell have a small management computer built in, the BMC (HPE calls it iLO, Dell calls it iDRAC). It knows every firmware version in the machine and the BIOS settings. Blueprint now asks it, read-only, through a private link inside the server called the Redfish Host Interface. No management network is needed.

- The BMC wants a username and password. They stay on the server, in a file that only a tiny helper can read. The helper uses them, hands the agent the firmware list, and exits. The password never reaches the agent process that talks to the hub, and never reaches the hub.
- If the private link isn't switched on in the operating system, a second tiny helper switches it on, touching only that one link. If NetworkManager or wicked already looks after it, Blueprint leaves it alone.
- Firmware changes rarely, so Blueprint looks every 6 hours.
- A Raspberry Pi has no BMC. Its firmware layer says "not available", in grey, not an error.

## Context

PLAN §3.1 makes firmware the bottom layer and picks Redfish on HPE iLO 5/6 and Dell iDRAC 9/10 first. #25 is its read side, in P1, so that firmware drift can be seen long before P6 fixes it. The constraints:

- **Invariant 5:** the hub never connects to a BMC. PLAN prefers the BMC's **Redfish Host Interface** (DSP0270): a USB or virtual NIC between host and BMC (iDRAC's USB NIC, iLO's virtual NIC). The site relay over the management network is the fallback; it is stubbed here and arrives in P6.
- **Invariant 7, ADR-0013:** the network-facing agent never sees a secret. A BMC password is one.
- **Invariant 9:** the agent stays within 50 MiB and 50 millicores, with no needless disk writes. BMCs are slow (seconds per request) and firmware rarely changes.
- The host-side NIC of the Host Interface often has no address: the BMC exposes it, but nothing in the OS configures it unless NetworkManager or wicked happens to.
- The agent's sandbox (ADR-0013) and the existing privileged helper (`bp-agent priv`, no network) must not get wider.

## Decision

1. **Discovery from SMBIOS type 42.** The *Management Controller Host Interface* record (type 42, interface type 0x40, protocol 0x04 *Redfish over IP*) gives the BMC's address, port and VLAN, how the host side gets its address (static, DHCP, auto-configure), and which NIC carries it (USB vendor/product IDs, PCI IDs or, in v2 descriptors, a MAC address). It is parsed in pure Go from `/sys/firmware/dmi/tables/DMI`, which only root can read. `BP_BMC_ENDPOINT` overrides it, for hosts with a broken table.
   - The node agent checks first, without starting anything: no `/sys/class/dmi/id` (a Raspberry Pi, device-tree machines) means **not available, `no-bmc`**.
2. **Two input-free, socket-activated helpers**, next to ADR-0013's `bp-agent priv` and built the same way (one process per connection, a fixed job, one versioned JSON report, exit). Each collection, the node agent connects to the link helper first, then the BMC helper.

   | | `bp-agent bmc-link` | `bp-agent bmc` |
   |---|---|---|
   | Job | bring up the Host Interface link if needed | read the BMC over Redfish |
   | Socket | `/run/bp-agent-bmc-link.sock` | `/run/bp-agent-bmc.sock` |
   | User, capabilities | root; `CAP_NET_ADMIN`, `CAP_NET_RAW`, `CAP_NET_BIND_SERVICE` | root; **none** |
   | Credentials | none | the BMC account, through `ImportCredential=` |
   | Network | netlink; DHCP on the Host Interface only | HTTPS to the Host Interface subnets only |

   **Why two helpers, not one:** the process that holds the BMC password never has `CAP_NET_ADMIN`, and the process that can change the host's network never holds a password or talks HTTP. Either one compromised gets half of what an attacker wants. Systemd can't give one command of a unit different capabilities from another (only `+` runs a command entirely unsandboxed), so a second unit is the only clean way. It costs two more unit files and one more short process per collection.
   - Both units: `IPAddressDeny=any`, with `IPAddressAllow=` the link-local ranges (`169.254.0.0/16`, `fe80::/10`) and iLO's default virtual-NIC subnet (`16.1.15.0/30`). A site whose SMBIOS record names another subnet adds a drop-in. Both have `ProtectSystem=strict`, `NoNewPrivileges`, the agent's syscall filter, `MemoryMax=64M` and a run-time limit.
   - Root without capabilities can still read files root owns: the DMI table, `/sys/class/dmi/id/product_uuid`.
   - Each helper reads its settings from the agent's `EnvironmentFile` (`/etc/blueprint/agent.env`), not from the agent: the network-facing process can't steer them.
3. **Bringing up the link (`bmc-link`), only what is needed, and only on the SMBIOS-identified NIC.** It finds the NIC in `/sys/class/net` by the MAC (v2 descriptors) or else the USB or PCI IDs from the record, then:
   - if the NIC is up with an address in the BMC's subnet (whoever put it there): **`already-configured`**, nothing done;
   - else if NetworkManager (`/run/NetworkManager/devices/<ifindex>` says `managed=true`), wicked (`/etc/sysconfig/network/ifcfg-<name>`) or systemd-networkd (`/run/systemd/netif/links/<ifindex>`, not `unmanaged`) manages it: **`managed-elsewhere`**, nothing done. Blueprint never fights another network manager;
   - else it sets the link up and adds one address, by the record's *host IP assignment type*: **static** uses the host address and mask from the record; **auto-configure** (and *host-selected* or *unknown* when the BMC is link-local) uses a stable IPv4 link-local address derived from the NIC's MAC; **DHCP** runs a minimal DHCP exchange (DISCOVER, OFFER, REQUEST, ACK) on that NIC only and adds the address with the lease's lifetime. An IPv6 BMC address needs only the link up (the kernel adds the IPv6 link-local address). Result: **`configured`**;
   - it never touches another interface, never adds a route (the kernel's prefix route for the one subnet aside) and never touches the default route. A VLAN-tagged Host Interface is reported as not supported, for now;
   - it runs on every collection and does nothing when the link is already fine, so a BMC reset that re-creates the USB NIC (iDRAC firmware updates do) heals itself, and an expired DHCP lease is renewed;
   - `BP_BMC_CONFIGURE_LINK=off` (default `auto`) turns it off: the helper reports `disabled` and changes nothing.
   - Netlink is spoken with the standard library's `syscall` package (`NETLINK_ROUTE`, `RTM_NEWLINK`, `RTM_NEWADDR`): **no new dependency**.
4. **BMC credentials (file first).** A local BMC account with the read-only role, provisioned by the operator. The `bmc` unit imports it with `ImportCredential=bp-agent.bmc`, so systemd hands it to the helper from either `/etc/credstore/bp-agent.bmc` (plain, root 0600) or `/etc/credstore.encrypted/bp-agent.bmc` (`systemd-creds encrypt`, sealed to the TPM where there is one). The format is one line, `username:password`.
   - `ImportCredential=` is the soft form of `LoadCredential=`/`LoadCredentialEncrypted=`: one line covers both files, and a missing credential doesn't fail the unit, so the report can say `no-credentials`.
   - The helper never writes the credential anywhere, never logs it, and reports only `auth: configured` or `none`. It sends it only to the BMC endpoint it located, over HTTPS (HTTP Basic, so a crashed helper leaves no session open on the BMC), and refuses redirects to any other host.
   - **Planned next step: DSP0270 credential bootstrapping.** Recent BMC firmware (DSP0270 1.3 and later; iDRAC 9 and iLO 6 at versions to be confirmed on lab hardware) can issue a temporary account to the host through the IPMI KCS interface when the type-42 record advertises it. The `bmc` helper would ask for one when no file is present, use it for one collection and drop it, so no password is stored on the host at all. It needs `/dev/ipmi0` (a `DeviceAllow=` and the IPMI driver) and its own security review, so it is a follow-up issue, not part of #25.
   - The hub never stores or sends read credentials. PLAN §5's hub-held BMC credentials, passed to one action at a time, remain the design for **writes** in P6.
5. **TLS.** BMCs ship self-signed certificates.
   - If `BP_BMC_CA_FILE` (a CA bundle) or `BP_BMC_TLS_PIN` (the SHA-256 of the certificate's public key, SPKI) is set, it is required.
   - Otherwise, **on the Host Interface only** (an endpoint from the SMBIOS record, or an override inside the link-local ranges), the BMC's certificate is accepted and its SPKI SHA-256 is **reported**, so a changed certificate shows at the hub as a changed field. The link is inside the chassis; whoever can intercept it is already root on the host, and could read the credential file anyway. Pinning on first use was rejected: it needs a disk write, and BMCs regenerate their certificate on some firmware updates, which would break collection exactly when it matters.
   - An override endpoint outside the link-local ranges needs a CA or a pin. The **relay path** (P6, over a routed management network) **must** pin or verify a CA; this ADR makes that a requirement.
6. **Relay path stubbed.** `BP_BMC_ACCESS=auto|host-interface|relay|off` (default `auto`, which means the Host Interface for now). The BMC helper locates the BMC behind a `Locator` interface; the relay implementation reports `relay-not-implemented` until P6.
7. **A hand-written, minimal Redfish client.** It does GETs with `$expand` when the service supports it (one member at a time otherwise), caps each response at 4 MiB and the member count at 256, has a 20 s per-request timeout, and decodes into small structs. BIOS attributes are filtered against a per-vendor allowlist **while decoding**, so values such as an iSCSI CHAP secret, which Dell exposes as a BIOS attribute, are dropped immediately.
   - `github.com/stmcginnis/gofish` (pre-approved in `docs/dependencies.md`) was measured: BSD-3, no dependencies of its own, about +340 KB on a stripped amd64 binary. Size isn't the problem. We need about six GETs and full control of body limits, redirects and decoding inside a process that holds a password, and reviewing 73k lines for that is not worth it. It stays pre-approved, to be looked at again for P6 updates.
8. **What is collected.** `ServiceRoot` (vendor, Redfish version), the `ComputerSystem` matching the host's SMBIOS UUID (model, serial, BIOS version), its `Bios` (allowlisted attributes, and whether `Bios/Settings` holds pending changes) and `SecureBoot`, the first `Manager` (BMC model and firmware), and `UpdateService/FirmwareInventory`. Vendor differences live behind `FirmwareDriver` (`hpe`, `dell`, `generic`), chosen from the service root's `Vendor`:

   | Setting | HPE (iLO 5/6) | Dell (iDRAC 9/10) |
   |---|---|---|
   | Secure Boot | `SecureBoot` resource; `SecureBootStatus` | `SecureBoot` resource; `SecureBoot`, `SecureBootMode` |
   | Virtualisation | `ProcVirtualization`, `IntelProcVtd`, `ProcAmdIoVt`, `Sriov` | `ProcVirtualization`, `SriovGlobalEnable` |
   | Power profile | `WorkloadProfile`, `PowerRegulator` | `SysProfile` |
   | Boot mode | `BootMode` | `BootMode` |
   | Stable component name | `Name` + `Oem.Hpe.DeviceContext` (member IDs are indexes that can reorder) | `Installed-<id>-<version>[__<FQDD>]` without the version; `Previous-*` becomes `previousVersion` |

9. **What is reported**, in `LAYER_FIRMWARE` under `node.blueprint.dev/v1alpha1`, like the OS layer:
   - **`FirmwareStatus`** `firmware`, always present on a node agent:
     - `state`: `available`, `not-available` or `degraded`;
     - `reason`, one of `no-bmc`, `helper-not-installed`, `disabled`, `relay-not-implemented`, `host-interface-down`, `host-interface-managed-elsewhere`, `host-interface-config-failed`, `no-credentials`, `auth-failed`, `tls-verify-failed`, `bmc-error`;
     - also `message`, `access`, `vendor`, `model`, `driver`, `bmc` (model, firmware, Redfish version, address, `tlsSPKISHA256`), `link` (the link helper's result), `auth`, `componentCount` and `unavailable`.
   - **`FirmwareComponent`**, one per installed component, by stable name: `class` (`bios`, `bmc`, `nic`, `storage-controller`, `drive`, `cpld`, `psu` or `other`), `name`, `version`, `previousVersion`, `manufacturer`, `softwareId`, `releaseDate`, `updateable`, `status` and `relatedItems`.
   - **`BIOSSettings`** `bios`: `biosVersion`, `secureBoot` (`enabled`, `currentBoot`, `mode`), `bootMode`, `virtualization` (`cpu`, `iommu`, `sriov`), `powerProfile` (`normalized`: `performance`, `balanced`, `power-saving` or `custom`; `raw`), `pendingChanges`, and `attributes` (the allowlisted raw values).
   - `not-available` is a fact about the machine: the components and BIOS settings are removed. `degraded` (BMC busy, timeout, 5xx, auth failure) keeps the last-reported components and settings, as ADR-0012 does for an unreadable OS section, and says why.
10. **Polling:** at start-up, then every `--firmware-interval` / `BP_FIRMWARE_INTERVAL` (default **6h**, at least 10m). Firmware doesn't hold up the tunnel the way the first OS collection does; it arrives as a later delta. Resource versions are content hashes, so an unchanged firmware list sends nothing. Nothing is written to disk. `observe.State` gets a scoped sync so the OS and firmware loops don't delete each other's resources.
11. **Hub, UI and tools.** The hub stores the new kinds like any other. The web UI's agent page always shows a Firmware tab on node agents, with a status line from `FirmwareStatus`: grey for not available, amber for degraded, a one-line summary otherwise. The `get_node_inventory` MCP tool (ADR-0016) already returns every resource the agent holds; its description lists the firmware kinds. `bp-agent inventory --firmware` prints the report locally.

## Alternatives considered

- **Widen `bp-agent priv`:** it reads k3s tokens with no network at all. Giving it network access or `CAP_NET_ADMIN` would join exactly the powers that ADR-0013 separates.
- **One BMC helper with `CAP_NET_ADMIN`:** simpler to install, but the password and the power to reconfigure host networking would live in the same process.
- **Run Redfish in the agent:** the network-facing process would hold the BMC password.
- **iLO's credential-less in-band access (CHIF):** a vendor library over a kernel driver, not Redfish over HTTP; it needs CGO and HPE-only code.
- **Credentials from the hub:** a read-only inventory doesn't need them centrally, and an agent that receives BMC passwords is a bigger target. Writes in P6 will take that path, scoped to one action.
- **Leave the Host Interface NIC to the operator:** most hosts would report `host-interface-down` out of the box.
- **`github.com/vishvananda/netlink` or `golang.org/x/sys/unix` netlink:** the three messages needed are short with the standard library, so no dependency is added.
- **A full DHCP client (dhclient, or a library):** we need one exchange on one point-to-point link, renewed by the next collection.
- **Pin on first use:** see Decision 5.

## Consequences

- HPE and Dell hosts with the helpers installed and a BMC account provisioned report their firmware and key BIOS settings from P1 onward. That is the base for P6's baselines and updates.
- Installs gain four unit files (`bp-agent-bmc{,-link}.socket` and `bp-agent-bmc{,-link}@.service`) and, on servers, a credential file. Raspberry Pi images can leave them out.
- Each collection starts two short processes on servers, every 6 hours by default. The agent decodes one report of under about 1 MiB.
- The fixtures are DMTF's `public-rackmount1` mockup (BSD-3-Clause, vendored in part with its licence) plus hand-written HPE and Dell payloads modelled on the published schemas. CI also runs DMTF's mockup server, pinned by commit. Real iLO and iDRAC hardware, the DHCP exchange with a real BMC, and NetworkManager coexistence on SL Micro are checked by hand.
- **Follow-ups:**
  - DSP0270 credential bootstrapping (Decision 4);
  - VLAN-tagged Host Interfaces;
  - the relay path in P6, with mandatory pinning.
