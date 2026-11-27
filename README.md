# Blueprint

AI-assisted desired-state management for large fleets of edge infrastructure — firmware, OS, Kubernetes, CNI, operators and workloads.

Each edge cluster runs a Blueprint Agent (an MCP server reached over an agent-initiated tunnel).
The Blueprint Hub keeps a copy of every cluster's observed state, detects drift from a layered
desired-state baseline, and uses a model to plan remediation — gated by policy, human approval,
and staged rollouts. Operators can also change the desired state in natural language.

Status: planning. See [docs/PLAN.md](docs/PLAN.md) and the diagrams in [docs/architecture.html](docs/architecture.html).
