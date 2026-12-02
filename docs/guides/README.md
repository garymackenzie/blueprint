# Blueprint guides

How-tos for what Blueprint can do today. Each guide is short and has commands you can copy.

| Guide | For | What you'll do |
|---|---|---|
| [Demo tour](demo.md) | Everyone | Run a hub with 60 simulated sites and look around (Docker only) |
| [Web UI](web-ui.md) | Everyone | Sign in, read the fleet overview, drill into sites and machines |
| [CLI](cli.md) | Operators | Use `bp` from a terminal: sign in, list sites, inspect a node, script with JSON |
| [Desired state](desired-state.md) | Operators, admins | Push, review and revert the fleet's desired state; sync it with Git |
| [Access and tokens](access.md) | Admins | Create the first admin, give colleagues access, limit them to fleets, revoke |
| [Running the hub](hub.md) | Admins | Run the hub for a lab (Docker Compose) or production (Kubernetes) |
| [Securing NATS](nats.md) | Admins | Sign the hub in to NATS, encrypt the connection and limit what it may do |
| [Lab quick start](../lab-quickstart.md) | Admins | Register real machines with one image and a token |
| [Cluster agent](cluster-agent.md) | Admins | Install the agent in a Kubernetes cluster with Helm |
| [Node agent](node-agent.md) | Admins | Install the agent on a host (SL Micro, SLES 16, others), with its privileged helper |
| [Troubleshooting](troubleshooting.md) | Everyone | What a status means, and fixes for common problems |

**Background:** [how Blueprint is designed](../PLAN.md) · [architecture diagrams](../architecture.html) · [why it's built this way (ADRs)](../adr/)
