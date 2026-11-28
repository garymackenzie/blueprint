# Lab quick start: register machines with one image

This guide gets a Blueprint hub running on your laptop and shows how machines join it. No Kubernetes or certificates are needed: the lab hub makes its own certificate authority and approves machines automatically.

> Lab only. For production, see [deploy/helm/hub/README.md](../deploy/helm/hub/README.md) (your own CA, approvals by a person or an inventory list).

## 1. Start the hub

You need Docker. From the repository:

```bash
make dev-up
make build          # builds ./bin/bp (the CLI) and the other binaries
export BP_API_TOKEN=dev-token
```

The hub is now at <http://localhost:8080>. Its lab CA is kept in a Docker volume, so it survives restarts.

## 2. Create a registration token

One token can go into an OS image that you install on many machines:

```bash
./bin/bp token create --fleet lab --site bench --description "lab image"
```

It prints two settings, `BP_HUB_URL` and `BP_REGISTRATION_TOKEN`. Put them in the image (for example in `/etc/blueprint/agent.env`). The token is shown once; treat it like a password.

## 3. Machines join

When a machine built from the image boots, its agent:

1. makes its own secret key, which never leaves the machine;
2. registers with the hub, sending the token and facts about its hardware (serial number, MAC addresses, hostname);
3. gets its own identity, for example `lab/bench/pi-01`, and a certificate that renews itself.

In the lab, step 3 is automatic. Two machines with the same hostname, or a cloned disk, are held for you to check rather than approved.

> The agent side of registration is being built (#19). Until it lands, steps 3 and 4 show what the hub does.

## 4. See and approve machines

```bash
./bin/bp registrations list                     # machines waiting for you
./bin/bp registrations list --status issued     # machines that have joined
./bin/bp registrations approve <id>             # accept the suggested name
./bin/bp registrations approve <id> --node till-1 --site store-7
./bin/bp registrations reject <id>
```

To have machines named and approved automatically outside a lab, upload an inventory list:

```bash
./bin/bp inventory import machines.csv
```

```csv
serial,mac,fleet,site,cluster,node,site_group
CZJ1234ABC,,retail,store-0042,,till-1,
,dc:a6:32:01:02:03,retail,store-0042,edge-1,node-a,
```

## 5. Stop

```bash
./bin/bp token revoke <token-id>   # stop new machines joining with that token
make dev-down                      # stop the hub and delete its data, including the lab CA
```
