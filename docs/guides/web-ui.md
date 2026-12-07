# Web UI

The hub has a built-in web interface showing the whole fleet, live. It's read-only for now: you can look at everything you have access to, but nothing in it changes a machine.

Open the hub's address in a browser, for example <https://hub.example.com> or, for a lab, <http://localhost:8080>.

## Signing in

![Sign-in page](../images/ui-sign-in.webp)

1. Get an **API token** from your admin. It starts with `bpt_`. Admins can create one with `bp api-token create`; see [Access and tokens](access.md).
2. Paste it and press **Sign in**.

You stay signed in for 12 hours, in that browser only. The sign-out button is the arrow at the top right. If your admin revokes your token, you're signed out at once.

The top right shows who you are, your role and your fleets, for example `VIEWER · LAB`. You only ever see the fleets your token allows:

![A viewer limited to the lab fleet sees only its 12 sites](../images/ui-scoped-viewer.webp)

## The fleet overview

![Fleet overview](../images/ui-fleet-overview.webp)

| Part | What it tells you |
|---|---|
| **Sites** | How many sites, and in how many fleets |
| **Agents online** | The share of agents the hub has heard from recently, with how many are stale or offline |
| **Clusters / nodes** | How many Kubernetes clusters and machines have registered |
| **Observed resources** | Everything the agents report: packages, services, pods, storage volumes and more |
| **Sites by location** | Each site with a location, coloured by health. Problem sites pulse. Click one to open it |
| **Site health** | Sites by status, as a bar and counts |
| **Live · updated Ns ago** | The page refreshes itself every 5 seconds; there's no need to reload |

### What the colours mean

An **agent** is:
- **online** if the hub heard from it in the last 90 seconds (agents check in every 30);
- **stale** if it was heard from in the last 15 minutes;
- **offline** after that, or if it never connected.

A **site** is:
- **online** when all its agents are;
- **degraded** when some are stale or offline;
- **offline** when none is online;
- **never connected** when no agent has reported yet.

### Finding sites

![Site list with the Offline filter](../images/ui-fleet-filter.webp)

- **Search** matches site and fleet names and label text. Labels are key=value tags such as `city=Lagos` or `hardware=HPE`.
- **Status chips** show only sites with that status.
- **Load more** fetches the next page, so lists of thousands of sites stay fast.
- The **agents** column shows how many are online out of the total, with a bar that is green, amber and red for online, stale and offline.

### Putting a site on the map

A site appears on the map when it has `lat` and `lon` labels: latitude and longitude in decimal degrees. An admin can set them:

```bash
bp site label retail/store-0042 lat=51.507 lon=-0.128 city=London
```

The map is built into the hub: no map service is contacted, so it works offline and never shares your site locations.

## A site

![Site page](../images/ui-site.webp)

Each card is one agent:
- the **cluster agent** (network icon) watches the Kubernetes cluster;
- each **node agent** (chip icon) watches one machine.

Each card shows:
- **Resources:** how many things the agent reports.
- **Last heard:** when the agent last checked in.
- **Full sync:** when the agent last sent a complete copy of its state. Between full syncs it only sends changes.
- **A "Resyncing" badge** if the hub has asked the agent for a fresh copy because something didn't match. It clears by itself.

The panel on the right shows the site on the map, with its clusters, nodes and agents online.

Under the labels, **Drift** links to the site's drift reports: one per cluster, and one for the machines outside any cluster.

## Drift

**Drift** in the top bar shows how far a fleet is from its desired state. With access to one fleet it opens that fleet; otherwise pick one.

- **The cards** count targets: drifted, with only drift Blueprint can't see ("unknown only"), failing an invariant, and stale. A target is a cluster, or a site's machines outside any cluster.
- **The heatmap** has a row per desired-state group and a column per layer, firmware to workloads. Each cell is the number of targets in that row with drift in that layer; the colour is their share of the row, from green (none) through amber to red. A hatched `?` cell has no drift, only items Blueprint couldn't see. A dot in the corner means an invariant failed there, coloured by the worst severity. Hover a cell for the same in words.
- **Rows** switches the heatmap to any site label (for example `region`), or one row for the whole fleet. A target in several groups is counted in each group's row. Rows past the 200 biggest are folded into "(other)".
- **Click a cell** to filter to its group or label value and its layer. The filters (groups, labels, layer, state, stale, invalid) are in the page's address, so you can share a filtered view as a link.
- **The list** under the heatmap shows the matching targets, most drift first, 200 at a time, up to 5,000. For more, narrow the filter or use [`bp drift list --all`](cli.md#drift).

### One target

Click a target to see its report:
- banners say when an agent is stale (its part is from its last data), when the desired state doesn't render, or when the report lists only its first items;
- the strip shows each layer's drift, and any failed invariants are listed;
- each item shows what was expected against what was found, and the file and scope that set the value. **Why?** shows every file in the chain that set, overrode or removed it. If the desired state changed after the report, the page says so;
- **History** lists earlier reports.

Values found on the cluster are shown as plain text: Blueprint never runs or renders them as a web page.

## An agent

Click an agent card to see everything it reports.

![Cluster agent: workloads](../images/ui-agent-cluster.webp)

- **The layer tabs** follow how Blueprint thinks about a site, bottom to top:
  - **Firmware** (on HPE and Dell servers: every firmware version the BMC knows, and the BIOS settings that matter);
  - **OS** (release, kernel, packages, services, settings);
  - **Kubernetes** (nodes, the k3s or RKE2 install);
  - **CNI / CSI** (networking, storage classes, Longhorn volumes);
  - **Operators** (Helm charts, CRDs, OLM subscriptions);
  - **Workloads** (deployments, pods).
- **Kind chips** narrow to one kind, for example `Pod` or `SystemdUnit`.
- **Search** matches names and namespaces.
- **Click a row** to open its details.
- **The firmware line**, on a node agent, says whether the firmware could be read: a summary (vendor, model, BMC firmware, how many components) when it could; a grey "not available" with the reason when there's nothing to read (a Raspberry Pi has no BMC); amber, with the reason and detail, when the BMC was there but couldn't be read. What each reason means and what to do: [node agent guide](node-agent.md#firmware-on-hpe-and-dell-servers).

A node agent's **OS** tab:

![Node agent: OS layer](../images/ui-agent-node.webp)

### Details and secrets

![Resource details](../images/ui-resource.webp)

The detail panel shows exactly what the agent reported. **Secrets never leave the site.** Before anything is sent, the agent replaces passwords, tokens and keys with `[redacted]`, or with a fingerprint (`[redacted hmac:…]`). The fingerprint changes when the secret changes, so a rotated secret is visible, but the secret can't be recovered from it.

### Logs and events, live

For a cluster agent, the hub can ask the agent questions over its own connection ([ADR-0016](../adr/0016-mcp-tools-over-the-tunnel.md)):

- **Recent warnings** at the top of a cluster agent's page: the cluster's latest Warning events.
- **Logs** in a pod's details: the container's last lines (pick the container and how many), or the **previous container** after a crash. **Follow** refreshes every few seconds. Lines with credentials are blanked out on the site, and the panel says how many.
- **Events** in any Kubernetes object's details: what Kubernetes said about it recently (pulls, restarts, scheduling, probes).

![Recent warnings on a cluster agent's page](../images/ui-agent-warnings.webp)

A crash-looping pod's details: its logs (the database password on the third line was blanked out on the site) and its events.

![A pod's logs and events](../images/ui-pod-logs.webp)

These need the **operator** role, because logs can hold business data; viewers see a note instead. Every request is recorded in the audit trail (`bp audit tool-calls`).

### Tools

The **Tools** tab lists what the agent can answer, each read-only or read-write. Open one to run it with a form built from its parameters: log lines show as text, other answers as JSON. Running a tool needs the operator role.

![The Tools tab](../images/ui-agent-tools.webp)

### Policy

The **Policy** tab shows which tools this agent offers and why: the agent's own policy, its site's, its fleet's, or the default (read-only tools on, read-write off). A lock badge shows when the site keeps read-write tools off locally, whatever the hub says.

![The Policy tab](../images/ui-agent-policy.webp)

Admins can change it here for this agent, this site or the whole fleet: tick the tools to offer, optionally allow read-write tools, and save. **Remove** a level's policy to fall back to the one above it. Connected agents get the change within seconds. The same is available with `bp tool-policy` ([access guide](access.md#choose-which-tools-agents-offer)).

## Good to know

- **Who can see what:** everyone signed in can look at inventory and policies. Asking agents (logs, events, tools) needs operator; changing tool policies needs admin. Fleet limits always apply.
- **Old or missing data:** if an agent is offline, its last report stays visible, with how long ago it was heard from.
- **Several tabs:** each tab refreshes on its own. Open as many as you like.
- **"The web UI isn't built into this hub binary":** see [Troubleshooting](troubleshooting.md#the-web-ui-says-it-isnt-built).
