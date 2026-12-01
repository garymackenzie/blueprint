# Contributing to Blueprint

Blueprint is proprietary (see [LICENSE](LICENSE)). Contributions are by invitation only, and the copyright holder owns everything contributed.

## Workflow

1. Pick an issue (start with the current phase epic's sub-issues). Comment to claim it.
2. Branch from `main`: `<type>/<issue#>-<slug>` (types: `feat`, `fix`, `chore`, `docs`, `test`, `refactor`).
3. Commit using [Conventional Commits](https://www.conventionalcommits.org/): `feat(drift): fingerprint normalisation (#34)`.
4. Run `make check` before pushing.
5. Open a PR against `main` using the template. One issue per PR; keep it small.
6. CI must pass and a maintainer must approve. Maintainers squash-merge.

## Local setup

Required: Go (version in `go.mod`), `make`, `golangci-lint` v2, `govulncheck`, Docker.
For the web UI (`web/`): Node 22+ (`make ui`, `make ui-dev`, `make ui-check`). For integration tests and the dev fleet: `kind` and `k3d`. Protocol work: `buf` (`make tools`).

End-to-end checks that need Docker run in CI and can be run locally: `make dev-fleet REAL=1` then `scripts/e2e-mcp.sh` (the hub calls MCP tools on the real k3d agent: logs redacted, tool policy switched off and on, calls audited); `make e2e-agent` (the agent chart in kind: RBAC, identity, memory).

```bash
make tools   # installs govulncheck and other Go-installable tools into ./bin/tools
make check
```

## Code standards

Code standards, architectural rules and the definition of done are in [`CLAUDE.md`](CLAUDE.md). They apply to human and AI contributors alike.

## Architecture decisions

Significant decisions are recorded as ADRs in [`docs/adr/`](docs/adr/). Copy `0000-template.md`, take the next number, and open it in the same PR as the change it justifies.

## Dependencies

Approved dependencies are listed in [`docs/dependencies.md`](docs/dependencies.md). Adding one means updating that file with a justification. Reviewers will push back on anything heavy, unmaintained, CGO-requiring, or that bloats the agent binary.

## Security

Don't open public issues for vulnerabilities; contact the maintainer directly. Changes touching the tunnel, enrolment, certificates, action envelopes, Redfish/BMC credentials, model input or policy need a security-focused review.
