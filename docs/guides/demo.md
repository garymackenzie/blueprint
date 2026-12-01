# Demo tour

See Blueprint working in a few minutes, with no machines or Kubernetes: a hub, plus simulated sites spread over real cities. The simulated agents behave like real ones: they register, open encrypted tunnels and report their state.

You need Docker, and the repository.

## 1. Start it

```bash
make demo                 # 60 sites; DEMO_SITES=200 make demo for more
```

The first run builds the images and takes a few minutes. Then open <http://localhost:8080>.

## 2. Sign in

Paste `dev-token`, the demo's built-in admin token, and press **Sign in**.

![Sign-in page](../images/ui-sign-in.webp)

> `dev-token` exists only in the demo and the lab stack. A real hub uses personal API tokens: see [Access and tokens](access.md).

## 3. The fleet overview

![Fleet overview: counts, world map, site health](../images/ui-fleet-overview.webp)

- **The four cards** count sites and fleets, the share of agents online, clusters and nodes, and how many things Blueprint is watching ("observed resources").
- **The map** places each site from its location. Green is healthy; amber and red pulse so problems stand out. Hover over a dot for its name, and click to open the site.
- **Site health** shows how many sites are online, degraded, offline or have never connected.
- **"Live · updated 2s ago"** means the page refreshes by itself, every 5 seconds.

## 4. Find problem sites

Scroll down to the site list. Search by name, fleet or any label (try `Raspberry` or `europe`), or click a status:

![Site list filtered to offline sites](../images/ui-fleet-filter.webp)

In the demo every site is healthy. To see problems, stop the simulator. About 90 seconds later its agents count as stale and its sites turn red (no agent online), and the map pulses:

```bash
docker compose -f deploy/compose/compose.yaml --profile fleet stop sim
docker compose -f deploy/compose/compose.yaml --profile fleet start sim   # back to green
```

## 5. Open a site

Click a site. Each card is an agent:
- the **cluster agent** watches Kubernetes;
- each **node agent** watches its host.

![Site page with agent cards](../images/ui-site.webp)

## 6. Look inside an agent

Click an agent card. The tabs split what it reports by layer, and the chips filter by kind. This is a cluster agent's workloads:

![Cluster agent: workloads](../images/ui-agent-cluster.webp)

Click any row to see its details. Anything that looks like a password or key appears as `[redacted]` or a fingerprint: secrets never leave the site.

![A resource's details](../images/ui-resource.webp)

The simulated cluster agents also answer questions live, like real ones. A cluster agent's page starts with **Recent warnings**; at some sites `telemetry-1` is crash-looping. Click that pod to see its **Logs** (the app logs a database password, which the agent blanks out before it leaves the site) and its **Events**. Try **previous container** to see why it crashed. The **Tools** and **Policy** tabs show what the agent offers and let an admin switch tools off. Logs and events from simulated agents are made up but stay the same for each pod.

![A pod's logs and events](../images/ui-pod-logs.webp)

## 7. The same from a terminal

```bash
make build
alias bp="$PWD/bin/$(go env GOOS)-$(go env GOARCH)/bp"
echo dev-token | bp login
bp sites list
bp site get dev/site-0001
bp node inventory dev/site-0001/node-1 --layer os
bp agent call dev/site-0001/edge-1 get_events type=Warning
bp agent call dev/site-0001/edge-1 get_logs namespace=retail pod=pos-0 tailLines=20
bp audit tool-calls
```

More in the [CLI guide](cli.md).

## 8. Stop

```bash
make demo-down            # stops everything and deletes the demo's data
```

**Next:** connect real machines with the [lab quick start](../lab-quickstart.md), or go further with real k3d clusters with `make dev-fleet` (needs k3d, Helm and kubectl).
