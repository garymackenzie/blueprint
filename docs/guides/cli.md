# The `bp` CLI

`bp` shows the fleet from a terminal, handles admin jobs (tokens, registrations) and is easy to script, since every list can be JSON.

## Install

From the repository:

```bash
make build
sudo install bin/$(go env GOOS)-$(go env GOARCH)/bp /usr/local/bin/bp
```

`bp help` lists every command.

## Sign in once

```console
$ bp login --hub https://hub.example.com
API token for https://hub.example.com: ********
Signed in to https://hub.example.com as gary (admin, fleets: all). Saved to ~/.config/blueprint/credentials.json
```

- The token isn't shown as you type. You can also pipe it in, for example from a password manager: `pass blueprint | bp login --hub …`.
- The hub and token are saved in a file only you can read. Later commands use them, and the token is only ever sent to the hub it was saved for.
- `bp whoami` shows who you're signed in as; `bp logout` forgets the saved details.
- `--hub` and `--token`, or `BP_HUB_API_URL` and `BP_API_TOKEN`, override what's saved. That's handy in scripts and CI.

## See the fleet

### Sites

```console
$ bp sites list --limit 5
FLEET  SITE       STATUS  AGENTS ONLINE  CLUSTERS  NODES  LAST HEARD
lab    site-0001  online  4/4            1         3      20s ago
lab    site-0002  online  3/3            1         2      20s ago
lab    site-0003  online  3/3            1         2      20s ago
lab    site-0004  online  3/3            1         2      20s ago
lab    site-0005  online  4/4            1         3      20s ago
```

| Option | Effect |
|---|---|
| `--fleet retail` | One fleet only |
| `--search Raspberry` | Matches site and fleet names and label text |
| `--status offline` | `online`, `degraded`, `offline` or `unknown` (never connected) |
| `--limit 200` | How many to show (default 50); pages are followed for you |
| `-o json` | JSON instead of a table |

What the statuses mean: [web UI guide](web-ui.md#what-the-colours-mean).

### One site

```console
$ bp site get retail/site-0004
Site retail/site-0004: online, 4/4 agents online, 1 cluster(s), 3 node(s), last heard 1s ago
Labels: city=Bangalore hardware=Raspberry Pi k8s=k3s lat=13.273 lon=77.227 region=asia

AGENT   MODE     CLUSTER  STATUS  LAST HEARD  RESOURCES  SYNC
edge-1  cluster  edge-1   online  1s ago      15         ok
node-1  node              online  11s ago     7          ok
node-2  node              online  14s ago     7          ok
node-3  node              online  15s ago     7          ok
```

`SYNC` says `syncing` while an agent sends the hub a fresh full copy of its state.

### What a node reports

```console
$ bp node inventory retail/site-0004/node-1 --layer os
LAYER  KIND         NAME               NAMESPACE  CHANGED
os     OSRelease    os                            1m ago
os     PackageSet   installed                     1m ago
os     Sysctl       kernel                        1m ago
os     SystemdUnit  chronyd.service               1m ago
os     SystemdUnit  k3s-agent.service             1m ago
os     SystemdUnit  sshd.service                  1m ago
```

| Option | Effect |
|---|---|
| `--layer os` | `firmware`, `os`, `kubernetes`, `cni-csi`, `operators`, `workloads`, or a number |
| `--kind Package` | One kind, for example `Package`, `SystemdUnit`, `ManagedFile` |
| `--search ssh` | Matches names |
| `--limit 2000` | Default 500 |
| `-o json` | JSON |

You give the node by fleet, site and node name. `bp` finds its cluster from the site. To see a resource's full details, use the [web UI](web-ui.md#details-and-secrets).

## Script it

Every list takes `-o json`, so it works with `jq`:

```bash
# Every offline site, one per line
bp sites list --status offline --limit 5000 -o json | jq -r '.[] | "\(.fleet)/\(.site)"'

# Sites where fewer than all agents are online
bp sites list --limit 5000 -o json | jq -r '.[] | select(.agents.online < .agents.total) | .site'

# Which nodes at a site run the k3s agent service
for n in node-1 node-2 node-3; do
  bp node inventory retail/site-0004/$n --kind SystemdUnit --search k3s -o json | jq -r --arg n $n '.[] | "\($n) \(.name)"'
done
```

In CI, set `BP_HUB_API_URL` and `BP_API_TOKEN`, using a **viewer** token limited to the fleets the job needs.

## Admin commands

| Command | Does |
|---|---|
| `bp site label FLEET/SITE k=v [k2=]` | Sets labels; `k2=` removes one. `lat=` and `lon=` place the site on the map |
| `bp api-token create / list / revoke` | People's and tools' access: [Access and tokens](access.md) |
| `bp token create / revoke` | Registration tokens for machines to join: [Lab quick start](../lab-quickstart.md) |
| `bp registrations list / approve / reject` | Machines waiting to join |
| `bp inventory import FILE.csv` | Pre-name machines by serial number or MAC address |
| `bp agents revoke --fleet F --site S [--node N]` | Retire a machine, or free its name for a replacement |
| `bp ca init --out DIR` | Make your own certificate authority, offline |

Error messages come from the hub. For example, `hub: forbidden: needs the admin role` means your token is a viewer's.
