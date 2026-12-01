# Lab quick start: register machines with one image

This guide gets a Blueprint hub running on your laptop and shows how machines join it. No Kubernetes or certificates are needed: the lab hub makes its own certificate authority and approves machines automatically.

> Lab only. For production, see [Running the hub](guides/hub.md) and [deploy/helm/hub/README.md](../deploy/helm/hub/README.md) (your own CA, approvals by a person or an inventory list). Installing agents in detail: [cluster agent](guides/cluster-agent.md), [node agent](guides/node-agent.md).

## 1. Start the hub

You need Docker. From the repository:

```bash
make dev-up
make build                                        # builds the CLI and the other binaries
alias bp="$PWD/bin/$(go env GOOS)-$(go env GOARCH)/bp"
export BP_API_TOKEN=dev-token
```

The hub is now at <http://localhost:8080> on this computer only. Open it in a browser and sign in with `dev-token` to see the [web UI](guides/web-ui.md). Its lab CA is kept in a Docker volume, so it survives restarts.

## 2. Create a registration token

One token can go into an OS image that you install on many machines:

```bash
bp token create --fleet lab --site bench --description "lab image" \
  --agent-hub-url http://192.168.1.10:8080   # this computer's address on your network
```

It prints the settings to give machines: `BP_HUB_URL`, `BP_REGISTRATION_TOKEN` and, because this lab hub uses plain `http://`, `BP_ALLOW_INSECURE_HUB=true`. Put them in the image (for example in `/etc/blueprint/agent.env`). The token is shown once; treat it like a password.

`--agent-hub-url` is the address the machines use to reach the hub. The dev stack only listens on this computer (`127.0.0.1`), so for real machines on your network, change the hub's `ports` line in `deploy/compose/compose.yaml` to `"8080:8080"` and restart with `make dev-up`.

## 3. Machines join

Install `bp-agent` and its systemd unit (`deploy/systemd/bp-agent-node.service`) in the image, and put the settings in `/etc/blueprint/agent.env`:

```bash
BP_HUB_URL=http://192.168.1.10:8080
BP_REGISTRATION_TOKEN=bpr_...
BP_ALLOW_INSECURE_HUB=true
```

`BP_ALLOW_INSECURE_HUB=true` is for labs only. Without it the agent refuses a plain `http://` hub on another machine, for two reasons. The registration token would cross your network unencrypted. And the machine can't be sure that whoever answers its first registration is really your hub, so it trusts the first answer it gets. After that its tunnel is encrypted, both sides check certificates, and later certificates must come from that same hub. For anything beyond a lab on a network you trust, use HTTPS instead (see the end of this section) and leave this setting out.

When a machine built from the image boots, its agent:

1. makes its own secret key, which never leaves the machine (`/var/lib/blueprint/identity`, readable only by the agent);
2. registers with the hub, sending the token and facts about its hardware (serial number, MAC addresses, hostname);
3. waits for approval, checking in at most about once a minute;
4. gets its own identity, for example `lab/bench/pi-01`, and a certificate that it renews itself, with a new key each time.

In the lab, step 3 is immediate. Two machines with the same hostname, or a cloned disk, are held for you to check rather than approved. The token is never written to disk on the machine.

If the hub serves HTTPS with its own certificate (`--tls-mode blueprint`), use an `https://` hub URL, drop `BP_ALLOW_INSECURE_HUB`, copy the hub's `root.pem` into the image as `/etc/blueprint/hub-ca.pem`, and add `BP_HUB_CA=/etc/blueprint/hub-ca.pem`. That way machines know they are talking to the real hub.

## 4. See and approve machines

```bash
bp registrations list                     # machines waiting for you
bp registrations list --status issued     # machines that have joined
bp registrations approve <id>             # accept the suggested name
bp registrations approve <id> --node till-1 --site store-7
bp registrations reject <id>
```

To have machines named and approved automatically outside a lab, upload an inventory list:

```bash
bp inventory import machines.csv
```

```csv
serial,mac,fleet,site,cluster,node,site_group
CZJ1234ABC,,retail,store-0042,,till-1,
,dc:a6:32:01:02:03,retail,store-0042,edge-1,node-a,
```

Machines that have joined appear in the web UI within a minute, with their status and everything their agents report. To place a site on the map, give it a location:

```bash
bp site label lab/bench lat=51.507 lon=-0.128 city=London
```

## 5. Replace or retire a machine

Certificates renew themselves. A machine that was switched off for a while (a ship at sea, say) still renews when it comes back, as long as it was away less than 90 days (`--max-offline` on the hub).

To retire a machine, or to replace a broken one with a new machine of the same name:

```bash
bp agents revoke --fleet lab --site bench --node pi-01
```

The old machine can no longer renew. A replacement built from the same image then registers and can be approved into the same name.

## 6. Stop

```bash
bp token revoke <token-id>   # stop new machines joining with that token
make dev-down                      # stop the hub and delete its data, including the lab CA
```
