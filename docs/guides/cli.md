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
edge-1  cluster  edge-1   online  1s ago      17         ok
node-1  node              online  11s ago     413        ok
node-2  node              online  14s ago     413        ok
node-3  node              online  15s ago     413        ok
```

`SYNC` says `syncing` while an agent sends the hub a fresh full copy of its state.

### What a node reports

```console
$ bp node inventory retail/site-0004/node-1 --layer os --limit 8
LAYER  KIND         NAME                              NAMESPACE  CHANGED
os     Kernel       kernel                                       1m ago
os     ManagedFile  /etc/chrony.conf                             1m ago
os     ManagedFile  /etc/rancher/k3s/config.yaml                 1m ago
os     ManagedFile  /etc/sysctl.d/90-kubernetes.conf             1m ago
os     OSRelease    os                                           1m ago
os     Package      NetworkManager                               1m ago
os     Package      NetworkManager-tui                           1m ago
os     Package      SLES-release                                 1m ago
```

| Option | Effect |
|---|---|
| `--layer os` | `firmware`, `os`, `kubernetes`, `cni-csi`, `operators`, `workloads`, or a number |
| `--kind Package` | One kind, for example `Package`, `SystemdUnit`, `ManagedFile` |
| `--search ssh` | Matches names |
| `--limit 2000` | Default 500 |
| `-o json` | JSON |

You give the node by fleet, site and node name. `bp` finds its cluster from the site. To see a resource's full details, use the [web UI](web-ui.md#details-and-secrets).

## Ask an agent

Agents answer questions over their own connection to the hub ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)). Name the agent as `FLEET/SITE/CLUSTER` for a cluster agent, or `FLEET/SITE/CLUSTER/NODE` for a node agent (`-` when it isn't in a cluster).

```bash
bp agent tools retail/lyon/edge            # what this cluster agent can answer
bp agent call retail/lyon/edge get_logs namespace=shop pod=web-1 tailLines=50
bp agent call retail/lyon/edge get_logs namespace=shop pod=web-1 previous=true   # after a crash
bp agent call retail/lyon/edge get_events namespace=shop type=Warning
bp agent call retail/lyon/edge get_resources kind=Pod namespace=shop labels=app=web
bp agent call retail/lyon/-/pi-1 get_node_inventory kind=Package name=openssh
```

- Arguments are `key=value`; numbers, `true`/`false` and JSON lists are sent as such. Quote a value to send it as text: `name="123"`.
- Log lines print as plain text; other answers print as JSON. Add `-o json` for the full reply.
- Calling a tool needs the **operator** role; listing tools needs viewer. Secrets are blanked out on the site before anything is sent.
- `--timeout` (default `30s`, at most `2m`) bounds the wait. An agent that isn't connected fails at once.

Every call is recorded. Admins can see who asked what:

```bash
bp audit tool-calls --fleet retail --limit 20
```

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
