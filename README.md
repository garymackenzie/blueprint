# Blueprint

AI-assisted desired-state management for large fleets of edge infrastructure: firmware, OS, Kubernetes, CNI/CSI, operators and workloads.

Every edge site runs small Blueprint agents. They report what's really there to the **Blueprint hub**, which keeps a live copy of every site. Later phases compare that against the desired state, detect drift, and use a model to plan fixes. Every plan is gated by policy, human approval where needed, and staged rollouts.

![The Blueprint web UI: fleet overview with a world map of sites, health and live counts](docs/images/ui-fleet-overview.webp)

## What works today

Phase 1 (connect and observe) is well under way. You can already:

| | |
|---|---|
| **Register machines** with one-time tokens; each gets its own certificate | [Lab quick start](docs/lab-quickstart.md) |
| **Watch Kubernetes clusters**: nodes, CNI, storage (Longhorn), Helm charts, operators and workloads, read-only | [Cluster agent](docs/guides/cluster-agent.md) |
| **Inventory hosts**: OS release, kernel, packages, snapshots, services, k3s/RKE2 config, with secrets kept on the machine | [Node agent](docs/guides/node-agent.md) |
| **See the fleet live** in the web UI: map, health, drill-down to every package and pod | [Web UI](docs/guides/web-ui.md) |
| **Use the `bp` CLI** for the same views, scripting and admin | [CLI](docs/guides/cli.md) |
| **Control access** with API tokens and four roles, optionally limited to some fleets | [Access](docs/guides/access.md) |

Not yet: drift detection, AI planning and changes to machines. Those are later phases ([plan](docs/PLAN.md)).

## Try it in two minutes

You need Docker.

```bash
make demo        # a hub plus 60 simulated sites in cities around the world
```

Open <http://localhost:8080> and sign in with `dev-token`. Then see the [demo tour](docs/guides/demo.md). `make demo-down` stops it.

## Documentation

- **Guides:** [all guides](docs/guides/README.md):
  - [demo tour](docs/guides/demo.md)
  - [web UI](docs/guides/web-ui.md)
  - [CLI](docs/guides/cli.md)
  - [access and tokens](docs/guides/access.md)
  - [running the hub](docs/guides/hub.md)
  - [cluster agent](docs/guides/cluster-agent.md)
  - [node agent](docs/guides/node-agent.md)
  - [troubleshooting](docs/guides/troubleshooting.md)
- **Design:** [implementation plan](docs/PLAN.md), [architecture diagrams](docs/architecture.html), [decision records (ADRs)](docs/adr/)
- **Contributing:** [how to contribute](CONTRIBUTING.md), [code standards and invariants](CLAUDE.md), [approved dependencies](docs/dependencies.md)

## For developers

```bash
make help     # every target
make check    # format, lint, tests + coverage, vulnerability scan, build (what CI runs)
make build    # static binaries in ./bin/<os>-<arch>
make ui       # build the web UI into the hub (needs Node 22+)
make ui-dev   # the web UI with hot reload against a local hub (make dev-up)
```

## Licence

Proprietary, all rights reserved. See [LICENSE](LICENSE).
