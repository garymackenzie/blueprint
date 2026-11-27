# Blueprint

AI-assisted desired-state management for large fleets of edge infrastructure: firmware, OS, Kubernetes, CNI, operators and workloads.

Each edge site runs Blueprint agents (MCP servers reached over an agent-initiated tunnel).
The Blueprint Hub keeps a copy of every site's observed state, detects drift from a layered
desired-state baseline, and uses a model to plan remediation. Every plan is gated by policy, human approval
where needed, and staged rollouts. Operators can also change the desired state in natural language.

**Status:** phase 0 (foundations). Work is tracked in [GitHub issues](../../issues) as one epic per phase.

## Docs

- [Implementation plan](docs/PLAN.md)
- [Architecture diagrams](docs/architecture.html)
- [Architecture decision records](docs/adr/)
- [Contributing](CONTRIBUTING.md) · [Code standards and invariants](CLAUDE.md) · [Approved dependencies](docs/dependencies.md)

## Quick start

```bash
make help     # list targets
make check    # format check, lint, tests + coverage, vulnerability scan, build
make build    # static binaries in ./bin/<os>-<arch>
```

## Licence

Proprietary, all rights reserved. See [LICENSE](LICENSE).
