# ADR-0025: Write invariants as built-in Go rules with typed params, and never let missing data pass

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue/PR:** #32 (stacked PRs: this ADR; severity and the param check in `pkg/desired`; the engine; the rules; the store adapter)
- **Plan:** §3.2, §3.4
- **Extends:** ADR-0003, ADR-0020, ADR-0021

## In plain English

An invariant is a rule that must always hold on a site, such as "Secure Boot is on" or "no privileged pods outside kube-system". Desired state says what a value should be; an invariant says what must never be true, whatever else changes.

- Operators switch rules on by name in the desired-state files and give them settings: `no-privileged-pods: {params: {exceptNamespaces: [kube-system]}}`. Rules come with Blueprint; nobody writes code or a policy language to use them.
- Each rule gives each cluster one answer: **pass**, **fail** or **unknown**. A failure lists the objects and fields that broke the rule. If Blueprint can't see the data a rule needs (an agent hasn't reported, a machine has no BMC), the answer is **unknown**, never pass.
- Every rule has a default severity (critical, high, medium, low). An operator can change it per rule.
- Results are worked out by plain code on the hub, the same way every time. No model is involved.

## Context

PLAN §3.2 puts invariants in the desired-state model, and #29 gave them a place: `invariants:` maps a rule name to `{params}`, merged and locked like any other collection (ADR-0020). #32 asked for the rules to be written in Rego, sharing the OPA runtime with the P3 policy engine. Constraints:

- **Invariant 1 / ADR-0003:** evaluation is deterministic code. Same desired state and observed state, same report, byte for byte (fingerprints, #34).
- **Invariant 3:** severity comes from code and operator settings, never from a model.
- **Invariant 7:** observed bodies are untrusted. A rule must not panic, loop or allocate without bound on hostile input.
- **Scale:** 20k targets, re-evaluated whenever their observed state changes, on the hub.
- **Who writes rules:** the first rules are ours; operators only enable and configure them. No operator has asked to write a rule yet.

We measured the two candidate languages in a static binary (Go 1.27.4, `-ldflags=-s -w`, against a 1.5 MB baseline):

| Library | Added size | Modules | Cost limit | Non-deterministic builtins |
|---|---|---|---|---|
| OPA/Rego `github.com/open-policy-agent/opa` v1.23.0 | ~22 MB | 113 | none (context timeout only) | `time.now_ns`, `rand.intn`, `http.send`, `net.lookup_ip_addr`, `uuid.rfc4122`, `opa.runtime` (must be removed through capabilities) |
| CEL `cel.dev/cel-go` v0.33.4 | ~10 MB | 18 | static estimate and runtime limit | none by default |

## Decision

1. **Rules are built-in Go code** in `internal/hub/invariants`, one type per rule, each with a typed params struct decoded strictly (an unknown key is an error). The package is pure: no I/O, no clock, no model; depguard's `deterministic-core` rule covers it.
2. **A user-defined rule language is deferred** to the P3 policy engine ADR, which picks Rego or CEL for policy. The `Rule` interface is what a language-backed rule would implement, so adding one later changes no caller.
3. **Results.** Each enabled rule gives a `Result`: rule, layer, severity, status, a reason, how many subjects were checked and excepted, and evidence (agent, kind, namespace, name, field path, actual and expected value). Statuses:
   - `fail`: at least one subject breaks the rule. Evidence lists the failures.
   - `unknown`: no failure, but some subject couldn't be checked (agent never synced, section unavailable, no BMC, a field missing or of the wrong type), or there was nothing at all to check. Evidence lists what couldn't be checked.
   - `pass`: every subject was checked and none failed.

   A missing report is never a pass. A `n/a` status ("there is provably nothing to check", such as Longhorn rules on a cluster without Longhorn) is added with the first rule that needs it.
4. **Severity.** Every rule has a default. `invariants.<name>.severity` in the desired state overrides it (`critical`, `high`, `medium`, `low`); it merges and locks like any scalar.
5. **Exceptions** are rule params, simple lists such as `exceptNamespaces`. Like every typed list, a lower scope replaces the list whole (ADR-0020), so it must restate it. Excepted subjects are counted in the result, not hidden.
6. **Validation.** `bp desired validate` and the hub check every document's `invariants:` against the rule catalogue: unknown rule names and malformed params are errors with file and line. Params that only make sense once merged (a required list) are checked again at evaluation; a rule whose merged params are invalid reports `unknown`, with the reason.
7. **Inputs.** The engine takes the target's effective desired state (`desired.Effective`, #31) and a `View`: the target's agents (identity, mode, whether they have a complete snapshot, whether their data is stale) and their observed objects, sorted. The store adapter that builds a `View` from Postgres lives beside the store; the drift worker (#33) calls both.
8. **Stale data** is evaluated, and the result is marked `stale` when an agent it read from is stale. Staleness is decided by the adapter (it owns the clock), not the engine.
9. **Bounds.** Each rule is linear in the objects it reads. Evidence is sorted, then capped at 20 items per result (the rest counted), and each actual value is cut to 256 bytes. The engine checks its context between rules; a cancelled evaluation returns an error and no partial report.
10. **Reporting.** The drift report (#33) carries the invariant results beside its `{layer, resource, path, expected, actual}` entries rather than flattening them into entries: one failure can span many objects, and `unknown` has no expected value. The heatmap (#36) colours a site's layer by the worst severity among its drift and failed invariants, and shows `unknown` in its own grey.

### First rules

| Rule | Layer | Holds when | Params | Default severity |
|---|---|---|---|---|
| `secure-boot-enabled` | firmware | BIOS Secure Boot is enabled on every node with a BMC report | – | critical |
| `firmware-components-healthy` | firmware | every reported firmware component's health is OK | `exceptClasses` | medium |
| `kernel-min-version` | os | every node's kernel is at least the minimum for its OS | `minVersion`, `byOS` | high |
| `os-release-allowed` | os | every node runs an allowed OS release | `allowed` (`id` or `id version`) | high |
| `os-rollback-available` | os | every node can roll back an OS change | – | medium |
| `kubernetes-version-skew` | kubernetes | kubelet minor versions differ by at most N; optionally at least a minimum | `maxMinorSkew` (1), `minVersion` | high |
| `namespaces-pod-security` | kubernetes | every namespace enforces a Pod Security level at least as strict as asked | `level` (`baseline`), `exceptNamespaces` | medium |
| `no-privileged-pods` | workloads | no container or init container is privileged | `exceptNamespaces` | critical |
| `no-host-namespaces` | workloads | no pod uses the host's network, PID or IPC namespace | `exceptNamespaces` | high |
| `images-from-allowed-registries` | workloads | every container image comes from an allowed registry | `registries`, `exceptNamespaces` | high |
| `containers-have-limits` | workloads | every container sets CPU and memory limits | `exceptNamespaces` | low |

Later rules wait on agent changes: `no-hostpath-volumes` (the cluster agent trims pod volumes), `packages-trusted-vendor` (the node agent doesn't report the RPM vendor), `selinux-enforcing` (enforce mode isn't read), and `longhorn-min-replicas`.

## Alternatives considered

- **Rego now, as #32 first asked:** the largest dependency by far, no cost bound for hostile input, and builtins that must be switched off to stay deterministic. Evidence needs a convention every policy has to follow. Its benefit, rules written without a Go release, has no user yet. Revisit with the P3 policy engine.
- **CEL now:** smaller, bounded cost and deterministic, but still a new dependency and a second way to write rules before anyone needs one.
- **Flatten failures into drift entries:** loses `unknown`, and one rule failing on 300 pods would become 300 entries that look like 300 independent problems.
- **Treat a missing report as a pass ("no privileged pods were reported"):** silently green on a site whose agent is down or excludes Pods. Rejected; this is the most important rule in this ADR.
- **Severity from a model or from the risk scorer:** breaks invariant 3; risk classes describe remediation steps (§3.4), not how bad a broken rule is.

## Consequences

- Adding a rule needs a hub release, a review and table tests; that is the point while the rule set is small.
- A pod rule can't yet tell "no Pods" from "the agent excludes Pods": until the cluster agent reports which kinds it watches, zero Pods is `unknown`. Reporting watch coverage is the next agent change.
- Machines without a BMC (Raspberry Pis) are `unknown` for `secure-boot-enabled`. Reading Secure Boot from the OS (EFI variables) would cover them later.
- `kernel-min-version` reads node agents only; a cluster without node agents is `unknown` for it.
- #32's acceptance criteria change from "written in Rego" to built-in rules; the OPA row in `docs/dependencies.md` moves to P3 (policy engine) only.
- If operators ask for their own rules, the P3 policy engine ADR decides the language and adds a `Rule` implementation backed by it.
