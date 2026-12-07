# ADR-0028: Seed drift from a versioned scenario catalogue, check it in three tiers, and gate every PR on a clean fleet

- **Status:** accepted
- **Date:** 2026-12-07
- **Issue/PR:** #37 (stacked PRs: this ADR; simulator clean mode and realistic objects; journaled inject and revert; the scenario package; the catalogue and the offline tier; the hub harness move; the hub tier; the `bp-sim` control endpoint and CLI; scripts and the dev-fleet CI step)
- **Plan:** §6 (phase 2 exit), §7
- **Extends:** ADR-0024, ADR-0025, ADR-0026

## In plain English

We keep a catalogue of known faults, at least one per layer: a BIOS setting changed, a package missing, a Kubernetes node a version behind, a Cilium setting changed, a Helm chart CR changed, a Deployment on the wrong image digest, a privileged pod, and so on. Each fault can be switched on in a simulated or real dev site and switched off again. Tests then check three things:

1. On a fleet with no faults, Blueprint reports **nothing**. CI checks this on every pull request.
2. With a fault on, Blueprint reports **exactly that fault**, in the right layer and against the right desired-state line, on every site it was put on, and nothing anywhere else.
3. Once the fault is off, every report goes back to the clean report, byte for byte.

The same catalogue is the input of the P3 planner test suite.

## Context

PLAN §6 sets phase 2's exit as "all seeded drift found; no false positives; resources managed by Argo CD or Fleet correctly marked external". PLAN §7 lists the scenarios the planner suite needs, one or more per layer. The drift engine (ADR-0026) is deterministic and its reports hold no timestamps, so equal inputs give equal digests. Constraints:

- **Invariant 1:** scenarios, the matcher and the runners are plain code; no model is involved.
- **Invariant 7:** an injected value (for example a prompt-injection string in an annotation) is untrusted cluster data; the matcher compares it as bytes and never interprets it.
- **Invariant 8:** every expected entry names its agent (`node-N` or `cluster`), which the runner expands to `fleet/site/cluster[/node]`.
- The simulator seeds deliberate demo drift (an old BIOS, Secure Boot off, packages behind) so `make demo` has something to show; a clean run needs that off.
- Real k3d sites in `make dev-fleet` run only the cluster agent, with flannel and no Longhorn, so firmware, OS, Kubernetes-version, CNI and Longhorn faults can only be simulated.
- The cluster agent doesn't report Longhorn settings yet (#193): the wanted replica count can only be written as a `StorageClass` manifest, which takes the operators layer.

## Decision

1. **One catalogue, versioned.** Scenarios live in `internal/sim/scenario/catalog/*.yaml`, one per file, embedded in the binary, `apiVersion: scenarios.blueprint.dev/v1alpha1`, `kind: DriftScenario`. Each names its layer, the sites it needs (site labels, a minimum node count, and a count of two same-profile sites), how to inject it on a simulated agent (edit, add or remove one reported resource) and, where possible, on a real k3d site (kubectl argv lists with their inverse, never a shell string, only against `k3d-bp-dev-N` contexts), and the **exact** set of expected drifted, missing and unexpected entries (layer, state, agent, kind, name, path, expected, actual, `from`) and failing invariants. The loader is strict: an unknown key is an error, so a key a later issue adds (#34's `fingerprint`, #35's `ownership`/`fixable`) can't be written before the code checks it.
2. **A baseline desired state** for the dev fleet, `examples/desired/dev-fleet/`, matches the clean simulator and the real k3d sites exactly. Groups select on site labels the simulator and `dev-fleet.sh` set: `source=sim|real`, `k8s`, `nodes`.
3. **The simulator** gets a clean mode (`--clean`; the default keeps the demo drift), realistic objects (fleet-wide image digests, owned pods, namespaces, `cilium-config`, `longhorn-manager`, the `CSIDriver`, the `cert-manager` HelmChart), the labels above, and **journaled injection**: `Agent.Inject` edits, adds or removes resources (a remove tombstones the shared package base set and sends `OP_DELETE`), and `Agent.Revert` restores the exact prior bytes, so the agent's state hash returns to its old value.
4. **Three tiers share the catalogue and one matcher:**
   - **Offline** (`test/drift`, no build tag): baseline → `render.Render` → the simulator's resources → `drift.Compare`. Runs in `make test`, in seconds.
   - **Hub** (`integration` tag): a real in-process hub with Postgres and NATS, a clean simulated fleet over real tunnels, the baseline pushed through the API, every scenario injected in parallel on separate sites, each detected within 60 s, and reverted to the clean digests. Runs in the existing `test + coverage` CI job.
   - **Dev fleet:** `bp-sim scenario list|inject|revert|run|clean-check`, through a lab-only control endpoint on `bp-sim` (`--scenarios`, off by default, on the metrics listener) for simulated sites and through kubectl for real ones, checking reports through the hub API. The `dev-fleet` CI job runs the clean check, the three real-cluster scenarios and one simulated scenario per layer.
5. **Unknown is not drift, and not ignored.** The clean check also requires the report's unknown entries to equal a small golden list with the expected reasons (no firmware inventory on a Raspberry Pi, no node agent on a k3d site). A new unknown fails it. A scenario counts as detected only by its drifted, missing or unexpected entries; an unknown never counts.
6. **"Same drift on same-profile sites"** is checked now by comparing the two sites' entries with the agent and site stripped. #34 adds `expect.fingerprint` and its real check; #35 adds `ownership: external` and `fixable: false` to the Argo CD scenario. Their acceptance criteria carry "the #37 suite asserts it".
7. **Longhorn replica count** is expected in the **operators** layer for now (a `StorageClass` manifest). When the cluster agent reports Longhorn settings (#193), the scenario moves to the cni-csi layer.

## Alternatives considered

- **Scenarios as Go test tables:** quicker to start, but P3 and `bp-sim` need the same data outside tests, and a typed file format can be versioned.
- **Only a hub-level suite:** catches more wiring bugs, but a pure offline tier pins attribution failures to the engine in seconds and runs without Postgres.
- **A separate CI job for the hub tier:** cleaner isolation, but the `test + coverage` job already has Postgres and NATS and runs every integration test; the tier moves out if it exceeds its 2-minute budget.
- **Keep the simulator's demo drift and subtract it in tests:** fragile, and a clean fleet is what "no false positives" means.
- **Inject real-site faults with shell scripts:** a shell string is an injection surface; argv lists against a fixed set of contexts are not.

## Consequences

- Every PR proves a clean fleet reports no drift (offline and hub tiers); the dev-fleet job proves it on a real k3d site.
- A drift-engine change that moves an entry's layer, path or `from` breaks a scenario, which is the point; the scenario file is the spec.
- The scenario format becomes P3's input, so changes to it need a new `apiVersion`.
- The simulator has to keep matching what real agents report; it builds bodies with the agents' own code, and the Redfish scenario runs the real firmware collector against recorded BMC mockups.
- `bp-sim --scenarios` adds an unauthenticated control endpoint. It is off by default and lab-only; it refuses a non-loopback listen address unless `--scenarios-allow-remote` is given, and every request must carry `X-BP-Sim: 1` and a loopback (or configured) Host, so a browser page can't drive it. Compose publishes it on 127.0.0.1 only. The simulator is not a security boundary.
- Follow-ups: #34 (fingerprints), #35 (external ownership, real Argo CD in k3d), #193 (Longhorn settings, moving the replica scenario to cni-csi), #194 (a `longhorn-min-replicas` variant), and a nightly run of the whole catalogue at 200 sites.
