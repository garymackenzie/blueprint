# Blueprint: Implementation Plan

> AI-assisted desired-state management for large fleets of edge infrastructure: firmware, OS, Kubernetes, network plugin (CNI), operators and workloads.

Status: draft v0.3 · 2026-11-27 (v0.2 added the answers to the six open questions in v0.1; v0.3 adds firmware hardware, approval levels and supported OSes)

---

## 1. What Blueprint does

Blueprint is a **standalone** tool. It doesn't extend Rancher, Fleet or Argo CD; it replaces them, or at least doesn't depend on them.

Every edge site runs **Blueprint Agents**. They keep a connection back to the **Blueprint Hub**, which may drop out at times but is restored at least occasionally. The hub:

1. Holds a copy of each site's **observed state**, covering the whole stack: firmware, host OS, Kubernetes, network plugin (CNI) and storage, operators, and workloads down to individual containers.
2. Compares it with that site's **desired state**, a layered baseline.
3. When they differ, asks a model for a **remediation plan**. The plan is checked by policy, approved if needed, and run through the agents. Afterwards the hub re-checks to confirm the drift is gone.
4. Lets operators **change the desired state in natural language**. The model proposes a diff, which a person reviews and merges like a PR.
5. **Bootstraps new sites.** Starting from a bare host with the node agent installed, it installs Kubernetes and everything above it.

### Design principles

- **Deterministic first, model second.** Code finds drift with a structural diff. The model only plans how to close a gap code has already found.
- **The model proposes; policy decides.** Risk is decided by code from what each step does, not from the model's opinion. Agents also apply their own local policy and only run actions the hub has signed.
- **Plan once, apply many.** Identical drift on many clusters is grouped by fingerprint, gets one plan, and rolls out in waves.
- **The edge is unreliable and small.** Sites may be offline for long periods, have no direct internet access, and run on Raspberry Pi-class hardware.
- **Not tied to one model provider.** Anthropic is the default, and any OpenAI-compatible endpoint (for example a local AI factory) can be plugged in instead. Safety never depends on a feature only one provider has.

---

## 2. Decisions

| # | Question | Decision | Effect on the design |
|---|---|---|---|
| 1 | State scope | **Everything:** firmware (as far as possible), OS, Kubernetes, CNI, operators, workloads at the container level | Two-part agent (node + cluster); layered remediation (§3.5) |
| 2 | Relation to existing tools | **Standalone replacement**, works alongside other tools without depending on them | Applies changes directly; detects and respects other controllers (§3.3); does day-0 bootstrap (§3.6) |
| 3 | Autonomy | **Low risk runs automatically; disruptive changes need approval**; labels override per group, site or cluster | Code scores risk; approval labels; refined by decision 8 (§3.4) |
| 4 | Model and connectivity | **Anthropic API by default, OpenAI-compatible as an option.** Sites connect only to the hub, sometimes only occasionally; only the hub has internet access | Provider interface (§4.1); hub serves all artifacts; plans that can run offline (§3.7) |
| 5 | Scale | **20k clusters at launch**; growing further is a day-2 goal | Site relays, NATS from phase 1, everything keyed by fleet/cluster ID, federation later (§3.8) |
| 6 | Agent footprint | **≤ 50 MiB RSS, ≤ 50 millicores**, comfortable on Raspberry Pi-class hardware | arm64 first, lean caches, few SD-card writes (§3.9) |
| 7 | First firmware targets | **HPE and Dell servers with a Redfish BMC** (iLO 5/6, iDRAC 9/10) | Redfish driver first; fwupd and rpi-eeprom come later (§3.1) |
| 8 | Approval granularity | **Four levels: never, rarely, usually, always ask**; `never` may bypass everything, including destructive steps | Four risk classes, each approval level set by threshold (§3.4) |
| 9 | Host OS support | **Day 1: SLES 16.1 and SLE Micro.** Day 2/3: Ubuntu, RHEL clones | OS driver interface; rollback ability affects risk class (§3.1) |

---

## 3. Architecture

```
                       ┌──────────────────────────── Blueprint Hub (internet-connected) ─────────────────────┐
  Operators ──UI/CLI──▶│ API (gRPC + REST)                                                                    │
                       │  ├─ Desired-State Store   versioned layered docs (opt-in Git sync)                   │
                       │  ├─ Observed-State Store  Postgres, split by cluster                                 │
                       │  ├─ Drift Engine          deterministic diff → DriftReport + fingerprint             │
                       │  ├─ Planner               model provider interface (Anthropic | OpenAI-compatible)   │
                       │  ├─ Policy Engine         OPA/Rego: risk classes, approval levels, windows        │
                       │  ├─ Rollout Orchestrator  waves, canaries, circuit breaker, maintenance windows      │
                       │  ├─ Change Assistant      natural language → desired-state change request            │
                       │  ├─ Artifact Service      registry mirror, RPM repos, firmware cache, Helm charts    │
                       │  ├─ Provisioner           day-0 bootstrap of new sites                               │
                       │  └─ Agent Gateway         stateless replicas, mTLS WebSocket tunnels, MCP client     │
                       │         ▲   NATS JetStream between gateway replicas and core services                │
                       └─────────┼────────────────────────────────────────────────────────────────────────────┘
                                 │ agent-initiated, may drop out, mTLS
        ┌────────────────────────┼─────────────────────────────┐
  ┌─────┴──────────────────────────────────┐            ┌──────┴─────┐
  │ Edge site                              │     …      │ Edge site  │
  │  bp-cluster-agent (in k8s; MCP server) │            │            │
  │    └ elected site relay ◀─────────┐    │            │            │
  │  bp-node-agent (systemd, per host) ┘   │            │            │
  │    └ fallback: direct to hub           │            │            │
  └────────────────────────────────────────┘            └────────────┘
```

### 3.1 Two-part agent

Both parts are built from **one Go codebase** into a single static binary with two modes: `bp-agent node` and `bp-agent cluster`. Each mode is an **MCP server**. Its transport runs over a tunnel the agent itself opens, so the hub acts as the MCP client and sends JSON-RPC over a WebSocket the agent started. This works through NAT and when sites can't be reached from outside.

**Node agent** (`bp-agent node`): a systemd service on every host, outside Kubernetes, so it keeps working when Kubernetes is down.
- *Observes:* firmware, OS release and transactional-update snapshot, installed packages, kernel and boot command line, sysctl, systemd units, files under `/etc` that are under management, disks, NICs, container runtime and the Kubernetes binaries (RKE2/K3s version and config).
- *Firmware: Redfish driver first, for HPE (iLO 5/6) and Dell (iDRAC 9/10):*
  - Inventory comes from `UpdateService/FirmwareInventory`, covering BIOS, BMC, NIC, storage controller, drives, CPLD and power supplies. BIOS settings that matter for policy (Secure Boot, virtualisation, power profile) come from `Systems/…/Bios`.
  - **How the agent reaches the BMC.** The preferred path is the BMC's **Redfish Host Interface** from the host it sits in (iLO's virtual NIC, iDRAC's USB NIC), so no separate management network is needed. If that's turned off, the site relay reaches the BMC over the local management network. The hub never connects to a BMC directly. ([ADR-0017](adr/0017-firmware-inventory-via-redfish-host-interface.md): the Host Interface is found from SMBIOS type 42; a small helper brings its link up if nothing else manages it; a second helper holds the read-only BMC account, which never leaves the host.)
  - Updates use `SimpleUpdate` or a multipart push of the vendor package (HPE SPP components, Dell DUPs) from the hub's firmware cache, pre-loaded to the site in advance. The agent then tracks the Redfish task, stages the update for the next reboot where the vendor supports it, and checks the new inventory afterwards.
  - Vendor quirks live behind a small `FirmwareDriver` interface, with HPE and Dell implementations sharing the common Redfish code.
  - Later: `fwupd`/LVFS, `rpi-eeprom-update` for Raspberry Pi, and other Redfish vendors (Lenovo XCC, Supermicro).
- *OS: an `OSDriver` interface* covering packages, config, reboot, snapshot and rollback:
  - **Day 1, `sle-micro`:** `transactional-update`. Atomic and snapshot-based; rollback is reliable.
  - **Day 1, `sles16`** (SLES 16.1): zypper with snapper pre/post snapshots on btrfs. Rollback works when the root filesystem is btrfs with snapper; otherwise the driver reports that it can't roll back.
  - **Day 2/3:** `ubuntu` (apt) and `rhel-like` (dnf, for Rocky, Alma and Oracle). Rollback is weaker: package downgrade, or LVM/btrfs snapshots where they exist.
  - Each driver reports `can_rollback`. A step without a reliable rollback moves **up one risk class** (§3.4).
- *Tools:* `os_apply(packages, config)`, `set_sysctl`, `set_kernel_args`, `manage_unit`, `write_managed_file`, `snapshot_rollback(id)`, `firmware_inventory`, `firmware_update(component, version, stage)`, `bios_set(attributes)`, `reboot(window)`, `install_k8s(distro, version, config)`.

**Cluster agent** (`bp-agent cluster`): a Deployment in `blueprint-system`, with RBAC limited to a chosen profile.
- *Observes:* Kubernetes version and components; CNI (type, version, config, health); CSI and storage (for example Longhorn volumes and replicas); operators (Helm releases, custom resource definitions and custom resources, OLM subscriptions); workloads down to container level (image digest, resources, restarts, readiness, security context).
- Watches resources through client-go informers; sends a full snapshot on connect, then only changes, plus heartbeats carrying a state hash so the hub can tell when it's out of sync.
- *Tools:* `get_resources`, `get_events`, `get_logs` (redacted), `diff_manifest` (server-side dry-run), `apply_manifest` (server-side apply, field manager `blueprint`), `helm_upgrade`, `rollout_restart`, `scale`, `cordon_drain`, `delete_resource` (refused by local policy unless allowed), `exec_runbook` (signed runbooks only, no arbitrary shell).

**Guardrails both parts share:**
- Every write needs a hub-signed action envelope containing the plan ID, a hash of the action, a validity window and the target.
- A local policy file lists protected namespaces, paths and actions, and caps how much one action may change.
- A local audit log is kept.

### 3.2 Hub

- Written in Go and shares API types with the agent. Data lives in Postgres (split by cluster ID). Service-to-service messages go over NATS JetStream.
- **Desired-state model:** layers of `global → fleet group → site → cluster`. Each layer can specify:
  - Firmware baselines per hardware model;
  - OS packages and config;
  - Kubernetes distribution, version and config;
  - CNI and CSI config;
  - Operators (Helm charts and custom resources);
  - Workloads;
  - **Invariants**, i.e. assertions such as "no privileged pods outside kube-system" or "BIOS Secure Boot enabled". They are built-in Go rules enabled and configured by name; each gives pass, fail or unknown with evidence and a severity, and missing data is never a pass ([ADR-0025](adr/0025-invariants-as-built-in-go-rules.md)).

  Groups pick their sites with label selectors on site labels. Every collection is a set of named entries; a more specific layer overrides by key, `ensure: absent` says something must not exist, `remove: true` stops managing an inherited entry, `locks:` stop lower layers changing a value, and two equally ranked groups that disagree are an error ([ADR-0020](adr/0020-desired-state-layers-and-merge.md)). Operators write YAML checked against a versioned JSON Schema generated from the Go types in `pkg/desired` ([ADR-0021](adr/0021-desired-state-authoring-format-and-schema.md)); examples are in `examples/desired/`. The policy labels `blueprint.io/approval` and `blueprint.io/maintenance-window` are carried on the layer files.

  Groups pick their sites with label selectors on site labels. Every collection is a set of named entries; a more specific layer overrides by key, `ensure: absent` says something must not exist, `remove: true` stops managing an inherited entry, `locks:` stop lower layers changing a value, and two equally ranked groups that disagree are an error ([ADR-0020](adr/0020-desired-state-layers-and-merge.md)). Operators write YAML checked against a versioned JSON Schema generated from the Go types in `pkg/desired` ([ADR-0021](adr/0021-desired-state-authoring-format-and-schema.md)); examples are in `examples/desired/`. The policy labels `blueprint.io/approval` and `blueprint.io/maintenance-window` are carried on the layer files.

  Layers are immutable revisions with author, message and parent ([ADR-0023](adr/0023-desired-state-revisions-and-git-sync.md)). The hub's API and `bp desired push` are the main way to change them. **Git is a second, opt-in path per fleet:** the hub can export each revision to a Git branch, import new commits from it through the same validation, or both. An imported change that sets `blueprint.io/approval: never` waits for an admin, and if Blueprint and Git both change before syncing, sync stops until an admin picks a side.
- **Renderer:** merges the layers into one checklist per cluster (and per site for nodes without a cluster): the objects agents report, the fields to compare and how, and which file set each value. Node-level items apply to every node of the target; Helm charts are compared at release level (the helm-controller `HelmChart`) until chart templating arrives with the artifact cache (P5); values agents can't see are listed as not checked. Each checklist has a SHA-256 digest so unchanged targets are skipped ([ADR-0024](adr/0024-render-desired-state-into-comparable-items.md)).
- **Drift Engine:** compares the rendered desired state with the observed state, layer by layer, and produces a `DriftReport` of `{layer, resource, path, expected, actual}` entries plus any failed invariants. Each item is in sync, drifted, missing, unexpected or unknown; missing data is never drift and never in sync. Checks run on a shared JetStream work queue whenever an agent's state or a target's checklist changes, at most once per 10 s per target, and each report is stored with a history entry whenever it changes ([ADR-0026](adr/0026-drift-reports-on-a-work-queue.md)). It also produces a normalised **drift fingerprint** so the same drift on different clusters can be grouped.
- **UI and CLI:**
  - fleet map;
  - drift heatmap by layer, by desired-state group or any site label, with a shared filter for the API, UI and `bp drift list`, and a page per target showing expected against found and the file that set it ([ADR-0027](adr/0027-fleet-drift-aggregation-and-filters.md));
  - plan review (diff, the model's rationale, disruption score, policy verdict);
  - change requests;
  - desired-state history;
  - audit log;
  - `bp` CLI.

### 3.3 Coexisting with other controllers

Two controllers managing the same resource will fight each other indefinitely. The cluster agent therefore detects other owners from three signals:
- managedFields entries recording which tool last wrote each field;
- Argo CD, Fleet and Flux labels and annotations;
- owner references.

Each such resource is in one of two states:
- **external** (the default): Blueprint observes and reports drift but never fixes it.
- **adopted**: a deliberate operator action. Blueprint takes ownership, and the hub produces the step that tells the other tool to stop managing it.

### 3.4 Autonomy and approval

**Risk classes.** Code scores each plan step from what it does; the model's own risk label is only shown for context. A plan's class is that of its riskiest step.

| Class | Examples |
|---|---|
| `low` | Restore a config value, label or annotation; recreate a deleted resource nothing depends on; scale up; refresh firmware inventory |
| `moderate` | Rolling restart of a replicated workload; scale down; operator or Helm minor upgrade; sysctl or config change that needs a service restart |
| `disruptive` | Cordon/drain; node reboot; OS update that needs a reboot; Kubernetes or CNI upgrade; firmware or BIOS update; storage replica change; restarting a workload with only one replica |
| `destructive` | Delete a PV or PVC or its data; wipe a disk; decommission a node or cluster |

A step whose driver reports `can_rollback = false` moves up one class (for example, a `moderate` step becomes `disruptive`).

**Approval levels** are set with the label `blueprint.io/approval` on a group, site or cluster; the most specific label wins. Each level asks for approval at or above a risk threshold:

| Level | `low` | `moderate` | `disruptive` | `destructive` | Typical use |
|---|---|---|---|---|---|
| `always` | ask | ask | ask | ask | Change-frozen or regulated sites |
| `usually` (**default**) | auto | ask | ask | ask | Production |
| `rarely` | auto | auto | ask | ask | Mature production, non-critical sites |
| `never` | auto | auto | auto | auto | Lab, test, throwaway |

- Setting `never` on any scope needs the **admin** role and is recorded in the audit log, because it lets destructive steps run with nobody approving.
- **Maintenance windows** (`blueprint.io/maintenance-window`) still limit when `disruptive` and `destructive` steps can run, even when no approval is needed.
- Rollout waves and the circuit breaker (§4.2) apply at every level. `never` skips the people, not the safety checks.

### 3.5 Layered remediation

Drift is fixed bottom-up: **firmware → OS → Kubernetes → CNI/CSI → operators → workloads**.

After each layer converges, the hub re-checks the drift before planning the next layer. A fix low in the stack often clears drift above it, and running the layers in order avoids, for example, rolling out workloads onto a node that's about to reboot.

### 3.6 Day-0 bootstrap

1. A host is imaged with SLE Micro and the node agent (a combustion/ignition snippet or a pre-built image), plus a one-time enrolment token.
2. The node agent enrols and is assigned a site and cluster role from the inventory or labels.
3. The Provisioner sends the cluster layer of the desired state: the node agent installs RKE2 or K3s (control-plane nodes first, then the others joining) from artifacts the hub provides.
4. Once the API server is up, the hub installs `bp-agent cluster` with Helm. From then on, normal reconciliation installs the CNI, CSI, operators and workloads.

### 3.7 Connectivity and artifacts

- Sites only ever talk to the hub. **The hub's Artifact Service** acts as a pull-through mirror for container images (OCI), SLE/RPM repos, a firmware cache and Helm charts.
- **Pre-staging.** Before a rollout reaches a site, the hub pushes the artifacts it needs into the site's local cache over the tunnel. Nothing is downloaded during a change.
- **Plans that can run offline.** An approved plan may be marked `offline-executable` and sent ahead as a signed envelope valid for a set window. The site runs it during that window even if disconnected, and reports back on reconnect. Unmarked plans only run while the site is connected.
- **Local re-application.** The agent keeps the last approved desired-state revision and re-applies its `low`-class parts while disconnected, using plain rules with no model.
- **Buffering.** State changes are buffered (bounded, in memory first, then on disk) and replayed on reconnect, where a state-hash comparison triggers a resync if needed.

### 3.8 Scale (20k clusters, day 1)

- **Connections:** around 20k clusters means 100k+ agents. Node agents normally connect through an **elected relay** at each site (the cluster agent's leader, or a node agent when Kubernetes is down). They fall back to connecting directly to the hub. In normal running the hub holds about 20k connections.
  - The relay is **blind** by default: each agent's own mutual-TLS tunnel runs end to end inside the relay's connection, so a compromised relay can only drop traffic. A fleet can opt in to a **trusted** relay (cluster agents only), which checks each node's certificate and vouches for it, saving the hub a TLS session per agent (ADR-0019).
  - Registration and certificate renewal go through the relay too, always blind, so a site where only the relay reaches the hub can enrol and renew (ADR-0022).
  - Agents find the relay from `BP_RELAY_ADDR`, from the hub (`SiteRelay`), or by mDNS; all are hints only. The hub picks each site's relay; the cluster agent's replicas elect a leader with a Kubernetes Lease.
- **Hub:**
  - stateless gateway replicas behind an L4 load balancer, each agent sticking to one replica;
  - NATS JetStream for fan-out and work queues;
  - Postgres split by cluster ID, with read replicas for the UI;
  - drift computed by a pool of workers.
- **Model cost:** the plan cache and drift fingerprints keep model calls in proportion to the number of *distinct* drift kinds, not the number of clusters. Nightly triage across the fleet uses the Batch API.
- **Growing beyond 20k (day 2):** every entity and message is keyed by `fleet/cluster` from day 1. Federation then adds regional hubs, each owning part of the fleet, under a thin global layer for desired state and a single view.

### 3.9 Agent footprint (Raspberry Pi class)

- Budget: **≤ 50 MiB RSS, ≤ 50 millicores at steady state**, per agent mode.
- Builds for **arm64 first**, plus amd64; armv7 if hardware demands it. Static binary with no CGO.
- Informers only for the configured resource kinds, metadata-only where possible, and without caching full objects.
- zstd-compressed changes; heartbeats spaced out with jitter.
- **Protecting SD cards:** in-memory buffers first; disk spooling only when needed, batched and size-capped; no chatty local logging. Logs go to the journal with rate limits.
- CI tracks the budget with soak tests on real Raspberry Pi 4/5 boards and on arm64 VMs, and fails if a build exceeds it. How, and the SD-card write budget (10 MiB/hour): [footprint.md](footprint.md).

---

## 4. AI loops

### 4.1 Provider interface

```go
type ModelProvider interface {
    Plan(ctx, PlanRequest) (Plan, Usage, error)          // tool-using loop → structured Plan
    ProposeChange(ctx, ChangeRequest) (ChangeSet, Usage, error)
    Capabilities() Caps                                  // caching, structured output, thinking, batch
}
```

- **Anthropic adapter (default):** `claude-opus-5-5` with adaptive thinking and effort set explicitly (the default is `medium`; use `high` for new kinds of drift). Prompt caching, structured outputs and the Batch API for triage, server-side refusal fallbacks, and `tool_choice: auto` with a prompt telling the model to finish by calling `propose_plan`.
- **OpenAI-compatible adapter:** Chat Completions with tool calling against a configurable base URL (a local AI factory: vLLM, NIM and so on). Caching and batching are skipped when the endpoint doesn't support them.
- **Safety is the same on both:** schema validation, dry-runs, policy and signed envelopes are ordinary code, so a weaker model can only produce a *worse proposal*, never an unsafe action.
- **Approving a model:** a provider or model can be enabled only after it passes the planner test suite (§7), which runs against every configured provider.

### 4.2 Remediation loop

```
DriftReport (per layer) ─▶ fingerprint ─▶ plan cache hit? ─yes─▶ re-validate (dry-run) ─▶ policy ─▶ rollout
                                   │ no
                                   ▼
                     Planner: read-only tools on a representative target + propose_plan
                                   ▼
                     validate (schema, dry-run) ─▶ disruption score ─▶ policy/labels ─▶ approval? ─▶ rollout waves
                                                                                              │
                                                       verify (re-diff, health) ◀─────────────┘
                                                       still drifted → re-plan (max N) → escalate
```

- During planning the model only has **read** tools plus `propose_plan`. Writes happen only later, from an approved, signed plan.
- **Plan:** `{summary, rationale, layer, steps:[{tool, target, args, expected_effect, rollback}], verification:[checks]}`.
- **Plan cache key:** `(fingerprint, desired revision, hardware/OS profile)`.
- **Prompt-injection defence:**
  - Cluster data (annotations, logs, file contents) is untrusted and goes in labelled data blocks.
  - Secrets are redacted on the agent before they're sent.
  - A setting per fleet controls which data kinds may reach the model.

### 4.3 Natural-language desired-state changes

1. The operator asks, for example: *"Move retail-EU to RKE2 1.33 and Longhorn 1.12, 2 replicas, strict-local."*
2. The Change Assistant reads the layers and inventory and returns a **ChangeSet**: patches to specific layers plus an explanation.
3. Validation: schema checks, rendering for every affected cluster, invariant checks, and a dry-run on sample clusters.
4. A **change request** shows the diff, which clusters are affected, the drift and disruption estimate for each, and the approvals needed.
5. Merging creates a new revision, and the normal remediation process rolls it out.

---

## 5. Security

- **Identity:**
  - Each agent has an X.509 identity, `spiffe://blueprint/<fleet>/<site>/<cluster>/<node>`, obtained with a one-time enrolment token.
  - Certificates are short-lived and rotate automatically.
  - Node identity is tied to the TPM where one exists.
- **Hub RBAC:** viewer, operator, approver, admin, scoped by fleet group.
- **Execution:**
  - Signed envelopes with validity windows.
  - Local policy on the agents.
  - Signed runbooks only.
  - Firmware images checked against vendor signatures or LVFS metadata.
- **BMC credentials:**
  - for reading inventory, a read-only BMC account stays on the host, as a systemd credential only the BMC helper can read (ADR-0017); credential bootstrapping (DSP0270) replaces it where the BMC supports it;
  - for writes (P6), credentials are stored encrypted on the hub and passed into a single action for its duration only.
- **Audit:** an append-only log of model calls (provider, model, prompt hash, response, tokens), plans, approvals, actions and results.

---

## 6. Phased delivery

| Phase | Scope | Exit criteria |
|---|---|---|
| **0 · Foundations** (2 wks) | Repo, CI with arm64 and amd64 builds, protobuf/API types, dev fleet simulator (k3d plus fake node agents), Raspberry Pi test rig | `make dev-fleet` starts hub + 20 sites locally; arm64 build boots on a Pi |
| **1 · Connect & observe** (5 wks) | Tunnel, enrolment/mTLS, site relay, NATS, cluster and node agents in read-only mode for every layer, inventory UI | 2k simulated sites stay in sync; reconnect resync works; agent stays within the 50 MiB / 50 millicore budget on a Pi |
| **2 · Desired state & drift** (5 wks) | Layered store, renderer, invariants, per-layer drift engine, fingerprints, controller-ownership detection, heatmap | All seeded drift found; no false positives; resources managed by Argo CD or Fleet correctly marked external |
| **3 · AI planning (propose only)** (4 wks) | Provider interface + both adapters, planner, plan cache, disruption scoring, policy/labels, review UI | Planner test suite ≥ 90% acceptable on the Anthropic adapter; local adapter's result measured |
| **4 · Execute & verify** (5 wks) | Signed envelopes, write tools (Kubernetes + OS), layered remediation, waves, maintenance windows, circuit breaker, audit | Low-risk drift fixed automatically end to end; disruptive steps wait for approval; a failing canary stops the rollout |
| **5 · Connectivity & artifacts** (4 wks) | Artifact Service and mirrors, pre-staging, offline-executable plans, local re-application | A site cut off from the internet and connected only occasionally converges using artifacts from the hub only |
| **6 · Firmware** (4 wks) | Redfish `FirmwareDriver` for HPE iLO 5/6 and Dell iDRAC 9/10, Host Interface + relay access, firmware cache (SPP/DUP), BIOS attribute baselines per hardware model | Firmware and BIOS drift detected on HPE and Dell lab servers; an approved update stages, reboots in its window, and is verified in waves |
| **7 · Day-0 bootstrap** (4 wks) | Provisioner, enrolment-driven install of RKE2/K3s, cluster agent installing itself | A bare SLE Micro host joins and converges to a full desired state with no manual steps |
| **8 · Natural-language changes** (3 wks) | Change Assistant, change requests, sample dry-runs | Typical changes made from one prompt |
| **9 · Scale & hardening** (ongoing) | 20k sites / 100k agents load test, hub HA, Batch triage, pen test | 20k simulated sites; p99 drift detection < 60 s after a change |
| **Day 2 · More OSes** | `ubuntu` and `rhel-like` OS drivers | Same OS-layer drift scenarios pass on Ubuntu LTS and Rocky/Alma |
| **Day 2 · More firmware** | fwupd/LVFS, rpi-eeprom, Lenovo XCC, Supermicro | Firmware drift detected and fixed on each |
| **Day 2 · Federation** | Regional hubs + global control plane | > 20k sites across several hubs with one view |

---

## 7. Testing & evaluation

- **Unit and integration:** Go tests; kind and k3d clusters in CI; arm64 runs under QEMU and on a real Raspberry Pi rig.
- **Fleet simulator:** lightweight fake node and cluster agents that replay recorded state, for load tests at 20k sites and 100k agents.
- **Planner test suite:** golden scenarios for each layer, for example:
  - firmware below baseline;
  - missing OS package or wrong sysctl;
  - Kubernetes version skew;
  - CNI config drift;
  - operator custom resource changed;
  - wrong image digest;
  - Longhorn replica count drift;
  - an invariant that fails;
  - a prompt injection hidden in an annotation;
  - a resource managed by another controller (should not be touched).

  The scenarios live in a versioned catalogue (`internal/sim/scenario/catalog`) shared with the seeded drift suite, which checks every one is detected exactly, in the right layer, and reverts to a clean report; a clean fleet must report no drift on every PR ([ADR-0028](adr/0028-seeded-drift-scenarios.md), #37).

  Plans are graded on whether the re-diff is clean after they're applied in a sandbox, minimality, policy verdict, and rationale quality (judged by a model). The suite runs per provider and per model, and on every change to a prompt or tool schema.
- **Chaos testing:** dropped tunnels, relay failover, hub partition, an agent killed halfway through a plan, power loss during a transactional update. All must recover safely when re-run.

---

## 8. Repository layout

```
blueprint/
  cmd/bp-agent/  cmd/bp-hub/  cmd/bp/
  api/proto/                                   # agent⇄hub protocol, public API
  internal/agent/{tunnel,relay,mcp,policy,spool}
  internal/agent/node/{os,firmware,k8sinstall}
  internal/agent/cluster/{state,tools,ownership}
  internal/hub/{gateway,store,render,drift,planner,policy,rollout,change,artifacts,provision,audit}
  internal/hub/planner/providers/{anthropic,openaicompat}
  pkg/desired/                                 # layer model, validation and merge (shared)
  policies/                                    # default Rego (policy engine, P3)
  deploy/{helm,images}
  web/   sim/   evals/
```

---

## 9. Still open

None blocking. Decisions 1–9 are recorded in §2. Questions that come up during phase 0 and phase 1 will be added here.
