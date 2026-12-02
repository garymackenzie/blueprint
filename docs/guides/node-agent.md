# Node agent

The node agent runs on each machine, as a systemd service outside Kubernetes, so it keeps working when Kubernetes doesn't. It reports the machine's operating system, its Kubernetes install and its settings.

## What it reports

| Kind | What |
|---|---|
| `OSRelease` | The OS, version, which driver is used, **whether changes can be rolled back** and why, the current snapshot, and whether a reboot is pending |
| `Kernel` | Kernel version and boot command line (secrets blanked) |
| `Package` | Every installed package, with all installed versions |
| `Snapshot` | Snapper snapshots, including transactional-update ones on SL Micro |
| `Sysctl` | Kernel settings someone configured, with their live values |
| `SystemdUnit` | Services, timers and sockets: enabled or not, running or not |
| `ManagedFile` | Fingerprints of important config files, **never their contents** |
| `KubernetesDistribution` | k3s or RKE2: version and config, with secrets as fingerprints |
| `ContainerRuntime` | containerd version |

It reads at start-up and then every 5 minutes, and sends only what changed. It writes nothing to disk, which matters for SD cards on Raspberry Pis.

**Operating systems:**

| System | Driver | Rollback |
|---|---|---|
| SL Micro (and openSUSE Leap Micro) | `sle-micro` | Yes: transactional updates on a read-only btrfs root |
| SLES 16 (and openSUSE Leap, Tumbleweed) | `sles16` | Yes, when the root is btrfs with snapper; otherwise no, with the reason |
| Anything else (Ubuntu, Raspberry Pi OS, …) | `generic` | No; release, kernel, services and settings are still reported |

![A node agent's OS layer in the web UI](../images/ui-agent-node.webp)

## Install

You need the `bp-agent` binary (`make build`, or from a release) and a **registration token** from an admin (`bp token create --fleet retail --site store-0042`). These steps also work inside an OS image you build once and install on many machines.

```bash
# 1. The binary and the agent's system user
sudo install bp-agent /usr/local/bin/bp-agent
sudo install -m 0644 deploy/systemd/bp-agent.sysusers.conf /usr/lib/sysusers.d/bp-agent.conf
sudo systemd-sysusers

# 2. Settings
sudo mkdir -p /etc/blueprint
sudo tee /etc/blueprint/agent.env >/dev/null <<'ENV'
BP_HUB_URL=https://hub.example.com
BP_REGISTRATION_TOKEN=bpr_...
ENV
sudo chmod 0600 /etc/blueprint/agent.env

# 3. The agent, and its privileged helper (recommended: see below)
sudo install -m 0644 deploy/systemd/bp-agent-node.service deploy/systemd/bp-agent-priv.socket \
  'deploy/systemd/bp-agent-priv@.service' /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now bp-agent-priv.socket bp-agent-node.service
```

**Settings:**
- If the hub uses its own certificate, copy its `root.pem` to `/etc/blueprint/hub-ca.pem` and add `BP_HUB_CA=/etc/blueprint/hub-ca.pem`.
- For a lab hub on plain `http://`, add `BP_ALLOW_INSECURE_HUB=true` ([why it's lab-only](../lab-quickstart.md#3-machines-join)).

**Check it:**

```bash
journalctl -u bp-agent-node -f      # look for "agent identity ready", "OS inventory collected", "tunnel connected"
bp node inventory retail/store-0042/<hostname> --layer os
```

## The privileged helper

The agent runs as an ordinary user with no special rights, because it's the part that talks to the network. A few things need root to read:
- the k3s/RKE2 config file;
- the snapshot list, and with it "reboot pending";
- root-only config files;
- the containerd that k3s bundles.

A tiny helper reads those for it:
- **When it runs:** systemd starts it only when the agent asks, through a local socket only the agent's group can use. It runs for a moment and exits.
- **What it can't do:** it has no network access, and it can't take instructions; it only does its fixed list of reads.
- **Secrets stay on the machine:** it blanks out secrets before handing anything over, so the k3s token never reaches the networked agent. The design is in [ADR-0013](../adr/0013-node-agent-privilege-separation.md).

Without the helper, everything else still works, and those sections show as **unavailable**, with the reason, in the `OSRelease` details. To run without it: don't enable `bp-agent-priv.socket`, or set `BP_PRIV_SOCKET=` (empty).

## Firmware on HPE and Dell servers

On a server with a BMC (HPE iLO 5/6, Dell iDRAC 9/10), the agent also reports the **firmware layer**: every firmware version the BMC knows (BIOS, BMC, network cards, RAID, drives, power supplies, CPLD), and the BIOS settings that matter (Secure Boot, virtualisation, power profile, and whether a change is waiting for a reboot). It reads them every 6 hours through the server's private link to its BMC, the Redfish Host Interface, so no management network is needed. The design is in [ADR-0017](../adr/0017-firmware-inventory-via-redfish-host-interface.md).

Another tiny helper does it, the same way as the privileged helper:
- **It holds the BMC account, and only it.** The agent never sees the password, and the hub never gets it.
- **It can only reach the BMC's private link**, and it can't change anything on the machine.

To set it up on a server:

1. On the BMC, create a user with the **read-only** role (iLO: "Login" privilege only; iDRAC: "Read Only").
2. Give it to the helper as a systemd credential, either plain:

   ```bash
   sudo install -d -m 0700 /etc/credstore
   printf '%s:%s' blueprint-ro 'the-password' | sudo install -m 0600 /dev/stdin /etc/credstore/bp-agent.bmc
   ```

   or encrypted, sealed to the machine's TPM where it has one:

   ```bash
   sudo install -d -m 0700 /etc/credstore.encrypted
   printf '%s:%s' blueprint-ro 'the-password' | sudo systemd-creds encrypt --name=bp-agent.bmc - /etc/credstore.encrypted/bp-agent.bmc
   ```

3. Install and enable the helper, and the link helper that switches on the private link if nothing else does:

   ```bash
   sudo install -m 0644 deploy/systemd/bp-agent-bmc.socket 'deploy/systemd/bp-agent-bmc@.service' \
     deploy/systemd/bp-agent-bmc-link.socket 'deploy/systemd/bp-agent-bmc-link@.service' /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now bp-agent-bmc.socket bp-agent-bmc-link.socket
   ```

**The private link.** The BMC appears to the operating system as an extra network card (iDRAC's USB NIC, iLO's virtual NIC). If nothing has set it up, the link helper does, and touches nothing else:
- It works only on the card the server's SMBIOS table names, and only if that card has no address on the BMC's subnet yet.
- If NetworkManager, wicked or systemd-networkd looks after that card, it leaves it alone and says so (`host-interface-managed-elsewhere`). Give the card a connection there instead (on SL Micro, NetworkManager usually takes it and gets an address from the BMC by itself).
- It adds one address on the BMC's subnet (the one SMBIOS gives, a fixed link-local address, or one from the BMC's DHCP server), no other routes, and never changes the default route.
- `BP_BMC_CONFIGURE_LINK=off` turns it off.

**What the firmware layer shows** (`FirmwareStatus` in the agent's resources):

| State | Reason | Meaning |
|---|---|---|
| available | | Read; the components and BIOS settings are listed |
| not available | `no-bmc` | The machine has no BMC (a Raspberry Pi, a VM). Nothing to do |
| not available | `helper-not-installed` | Install the helper (step 3) |
| not available | `no-credentials` | Add the BMC account (step 2) |
| not available | `disabled` | `BP_BMC_ACCESS=off`, or `BP_BMC_SOCKET` is empty |
| degraded | `auth-failed` | The BMC refused the account; the last components are kept |
| degraded | `host-interface-managed-elsewhere` | Another network manager looks after the BMC's card and it has no address on the BMC's subnet: configure it there |
| degraded | `host-interface-config-failed` | The link helper couldn't set up the card; the `link` field says why |
| degraded | `host-interface-down` | The BMC's private link isn't reachable: turn on the Host Interface (iLO: "Virtual NIC"; iDRAC: "OS to iDRAC Pass-through", USB NIC) |
| degraded | `tls-verify-failed` | The certificate didn't match `BP_BMC_TLS_PIN` or `BP_BMC_CA_FILE` |
| degraded | `bmc-error` | The BMC answered with an error or was busy; tried again next time |

`sudo bp-agent inventory --firmware` asks the helper and prints the report.

## See what a machine would report

`bp-agent inventory` prints the inventory as JSON, with no hub needed. It's useful when setting up a new kind of machine:

```bash
bp-agent inventory | jq '{driver, release: .release.prettyName, rollback, unavailable, packages: (.packages | length)}'
```

```json
{
  "driver": "sles16",
  "release": "SUSE Linux Enterprise Server 16.0",
  "rollback": { "possible": false, "reason": "the root filesystem is overlay, not btrfs" },
  "unavailable": {
    "snapshots": "snapper: exec: \"snapper\": executable file not found in $PATH",
    "units": "systemctl: exec: \"systemctl\": executable file not found in $PATH"
  },
  "packages": 99
}
```

This one ran in a SLES 16 container, which has no snapper and no systemd. On a real host those sections are filled in.

## Tools the hub can call

The hub can ask the agent questions over the agent's own connection ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)). The hub never connects in. So far: `get_node_inventory`, the same redacted inventory the agent reports, filtered by kind or name and paged. The hub API and CLI to call it follow.

Which tools are on is set on the hub with `bp tool-policy` ([how](access.md#choose-which-tools-agents-offer)); only read-only tools are on by default. `BP_MCP_NEVER_ALLOW_WRITE=true` locks read-write tools off on this machine whatever the hub says.

## Settings

All go in `/etc/blueprint/agent.env`:

| Variable | Default | What |
|---|---|---|
| `BP_HUB_URL` | (required) | The hub's address |
| `BP_REGISTRATION_TOKEN` | | For the first start; it's never written to disk |
| `BP_HUB_CA` | | The hub's root certificate, if it uses its own |
| `BP_INVENTORY_INTERVAL` | `5m` | How often to read the OS (at least `1m`) |
| `BP_MANAGED_PATHS` | k3s/RKE2 config and registries, sysctl, modules-load, local units, chrony | Files reported by fingerprint, for example `/etc/chrony.conf,/etc/sysctl.d/*.conf` |
| `BP_PRIV_SOCKET` | `/run/bp-agent-priv.sock` | The helper's socket; empty turns the helper off |
| `BP_FIRMWARE_INTERVAL` | `6h` | How often to read the firmware (at least `10m`) |
| `BP_BMC_SOCKET` | `/run/bp-agent-bmc.sock` | The BMC helper's socket; empty turns firmware inventory off |
| `BP_BMC_LINK_SOCKET` | `/run/bp-agent-bmc-link.sock` | The link helper's socket; empty turns it off |
| `BP_BMC_CONFIGURE_LINK` | `auto` | `off` stops the link helper from configuring the BMC's private link |
| `BP_BMC_ACCESS` | `auto` | `auto` or `host-interface` (the Redfish Host Interface), `relay` (not yet: P6), `off` |
| `BP_BMC_ENDPOINT` | from SMBIOS | The BMC's Redfish address, if the server's SMBIOS table is wrong, e.g. `https://169.254.1.1` |
| `BP_BMC_CA_FILE`, `BP_BMC_TLS_PIN` | | Verify the BMC's certificate against a CA, or its public key's SHA-256; required for an endpoint outside the Host Interface |
| `BP_MCP_NEVER_ALLOW_WRITE` | `false` | Site lock: keep read-write tools off whatever the hub's tool policy says ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)) |
| `BP_RELAY_MODE` | `auto` | `auto`: reach the hub through the site relay when there is one; `direct`: always connect to the hub ([ADR-0019](../adr/0019-site-relay.md)) |
| `BP_RELAY_ADDR` | | Relay addresses (`host:port`, comma-separated), tried before the one the hub names |
| `BP_RELAY_ELIGIBLE` | `true` | This machine may become the site's relay (it listens only while the hub has made it the relay) |
| `BP_RELAY_LISTEN` | `:8444` | The relay's LAN port, while this machine is the relay |
| `BP_RELAY_ADVERTISE` | this host's addresses | What the hub tells other machines to dial for this relay |
| `BP_RELAY_MAX_STREAMS` | `64` | The most machines this relay carries |
| `BP_RELAY_PROBE_INTERVAL` | `1m` | How often a machine that fell back to the hub checks whether the relay is back |
| `BP_RELAY_MDNS` | `true` | Find the relay by mDNS (`_bp-relay._tcp.local`) when none is configured or named by the hub, and announce this machine's relay while it is one; answers are only hints |
| `BP_RELAY_TRUST` | `allow` | `never`: this machine is only ever carried end to end, never vouched for by a trusted relay (it then uses blind relays or connects directly) |

## Site relay

At a site with many machines, one agent (normally the cluster agent) relays the others' connections, so the hub holds about one connection per site ([ADR-0019](../adr/0019-site-relay.md)). Each machine's own encrypted connection runs end to end inside it: the relay can't read or change it. A machine uses the relay from `BP_RELAY_ADDR`, the one the hub names, or one it finds by mDNS; if the relay stops answering it connects to the hub directly within about a minute, and comes back once the relay has answered two checks in a row (after at least two minutes). Allow TCP 8444 between machines at a site.

Registration and certificate renewal go the same way ([ADR-0022](../adr/0022-registration-through-the-site-relay.md)), so a machine at a site where only the relay reaches the hub can still join and renew. They stay encrypted end to end, even through a trusted relay: the relay can't read the registration token. A new machine finds the relay from `BP_RELAY_ADDR` or by mDNS, even before it knows its fleet; if the relay can't carry the request it tries the hub directly. Registration never goes through a relay over plain http (`BP_ALLOW_INSECURE_HUB`) or when an HTTP proxy is configured.

## Footprint

The budget is 50 MiB of memory and 50 millicores of CPU. The unit file caps memory at 96 MiB and CPU at 50%. The agent runs `rpm` only when the package database has changed, so a quiet machine does very little.
