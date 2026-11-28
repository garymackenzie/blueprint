# Blueprint: instructions for Claude (and humans)

AI-assisted desired-state management for edge fleets: firmware, OS, Kubernetes, CNI/CSI, operators and workloads.
Design: `docs/PLAN.md` · Diagrams: `docs/architecture.html` · Decisions: `docs/adr/` · Work items: GitHub issues (epics #1–#11).

## Architectural invariants (hard rules: never break them; propose an ADR if you think one is wrong)

1. **Drift detection is deterministic.** Nothing under `internal/hub/drift`, `pkg/desired` or the renderer calls a model.
2. **The model proposes, it never executes.** Planner and Change Assistant tools are read-only plus `propose_*`. Writes happen only from an approved, signed plan.
3. **Risk is scored by code.** The model's own risk label is shown for context only and never changes a policy decision.
4. **Every agent write needs a valid hub-signed action envelope** (plan ID, action hash, validity window, target), and the agent's local policy can still refuse it.
5. **Agents dial out; the hub never dials in.** MCP runs over the agent-initiated tunnel. The hub never connects directly to a BMC.
6. **Agent code never imports hub code**, and agents never import model SDKs. (Enforced by depguard.)
7. **Cluster data is untrusted input.** Redact secrets on the agent; never put raw cluster data into a prompt outside a labelled data block.
8. **Every record and message carries `fleet/site/cluster[/node]` identity keys** (needed for sharding and federation later).
9. **Agent footprint ≤ 50 MiB RSS and ≤ 50 millicores** at steady state on Raspberry Pi-class arm64. Avoid unnecessary disk writes (SD-card wear).
10. **Safety never depends on model-provider-specific features.** Validation, policy and envelopes are plain code.

## Commands

```bash
make help          # list targets
make build         # static binaries into ./bin (CGO_ENABLED=0)
make test          # go test -race ./...
make test-integration  # tests tagged `integration` against the current kubeconfig (kind in CI)
make cover         # tests + per-package coverage thresholds (scripts/coverage-thresholds.txt)
make lint          # golangci-lint (config: .golangci.yml)
make vuln          # govulncheck
make proto         # buf lint + regenerate api/gen (commit the result)
make tools         # install pinned govulncheck, buf, protoc-gen-go into ./bin/tools
make dev-up        # local hub + Postgres + NATS via Docker Compose (dev); prod is deploy/helm/hub
make dev-fleet     # dev-up + REAL=2 k3d clusters with the real agent + bp-sim SITES=18 (make dev-fleet-down)
make helm-lint     # lint and render Helm charts
make e2e-hub       # hub image + chart in kind (CI runs this)
make e2e-agent     # agent image + chart in kind: RBAC (no Secrets), identity, RSS budget
make fmt           # gofumpt + goimports via golangci-lint fmt
make check         # everything CI runs: fmt-check, lint, cover, vuln, build
make check-fast    # what the Stop hook runs: fmt-check, lint, test
```

## How to work an issue

1. Read the issue, its parent epic, the referenced `docs/PLAN.md` section and any relevant ADRs.
2. Non-trivial change? **Propose the plan and the interfaces first** and get approval before writing the implementation.
3. Branch `<type>/<issue#>-<short-slug>`, e.g. `feat/19-enrolment-mtls`.
4. Turn the acceptance criteria into tests first; then implement.
5. Keep PRs small (aim for < 400 changed lines excluding generated code). Split if bigger.
6. Before opening a PR: `make check` passes, run `/code-review`, and run `/security-review` for anything touching the tunnel, certificates, envelopes, the BMC/Redfish, the model or policy.
7. PR description follows `.github/pull_request_template.md` and says `Closes #N`.
8. A decision that's hard to reverse (new dependency, protocol change, data model choice) → add an ADR in `docs/adr/`.

## Go conventions

- **Layout:** `cmd/` holds thin mains only. Logic lives in `internal/...`; `pkg/` only for code meant to be imported externally (`pkg/desired`).
- **Pure core, adapters at the edge:** domain packages (drift, fingerprint, risk, policy, render) do no I/O. External systems (Kubernetes, Redfish, zypper, NATS, Postgres, model providers) sit behind small interfaces defined **by the consumer**.
- **Errors:** wrap with `fmt.Errorf("doing x: %w", err)`; sentinel errors via `errors.New` at package level; check with `errors.Is/As`. No `panic` outside `main`/init-time programmer errors. Never ignore errors silently.
- **Context:** `ctx context.Context` is the first parameter of anything that does I/O or may block; respect cancellation; no `context.Background()` below `main`/tests.
- **Logging:** `log/slog`, structured key/values, no `fmt.Print*` outside `cmd/`. Never log secrets, tokens, certificates or raw manifests containing Secrets.
- **Concurrency:** every goroutine has an owner and a way to stop (`errgroup`, ctx). No naked `go func()` in library code.
- **Config:** explicit structs passed in; no package-level mutable globals; no `init()` side effects.
- **Postgres tests** use the `integration` build tag and `BP_TEST_DATABASE_URL` (each test gets its own schema); packages marked `db` in `scripts/coverage-thresholds.txt` are only enforced when that's set (always in CI).
- **Tests:** table-driven, `t.Parallel()` where safe, the stdlib `testing` package plus `github.com/google/go-cmp` for diffs. Prefer hand-written fakes over mocking frameworks. Integration tests behind the build tag `integration`.
- **Naming:** short package names, no `util`/`common`/`helpers` packages; exported identifiers get doc comments.
- **Dependencies:** only those listed in `docs/dependencies.md`. Adding one requires a line in that file and a justification in the PR.

## Definition of done

- [ ] Acceptance criteria in the issue all met and ticked
- [ ] Tests cover the new behaviour (including failure paths); coverage thresholds hold
- [ ] `make check` green locally and in CI
- [ ] Docs updated: package doc comments, `docs/PLAN.md` if the design changed, ADR if a decision was made
- [ ] No TODOs without a linked issue (`// TODO(#123): ...`)

## Don't

- Don't commit to `main`; don't merge PRs (a human approves and merges).
- Don't disable a linter, skip a test or lower a coverage threshold to get green. Fix the cause, or raise it with the user.
- Don't add build tooling beyond Go, Make and the tools listed in `docs/dependencies.md` without an ADR.
