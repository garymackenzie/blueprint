# ADR-0026: Compute drift per target on a JetStream work queue, store each report with its change history, and never count missing data as drift or in sync

- **Status:** accepted
- **Date:** 2026-12-03
- **Issue/PR:** #33 (stacked PRs: this ADR; version orderings, invariant severity and `EvaluateConfig`; the cluster agent's watch coverage; operators and normalisation; `Compare`; invariants in the report; storage; the service; NATS, sweeper and wiring; API and CLI)
- **Plan:** §3.2
- **Extends:** ADR-0003, ADR-0010, ADR-0020, ADR-0023, ADR-0024, ADR-0025

## In plain English

The renderer (ADR-0024) gives every cluster, and every site's nodes outside a cluster, a checklist. The drift engine checks each line of it against the latest thing each agent at that site reported, and writes a **drift report**.

- Every line gets one of five answers: **in sync**, **drifted** (it's there but a value is wrong), **missing**, **unexpected** (it's there but shouldn't be), or **unknown** (Blueprint can't see it, so it doesn't guess). Missing data is never drift and never in sync.
- Each problem says what was wanted, what was found, and which desired-state file set the wanted value. Invariant results (ADR-0025) sit beside the entries.
- A check runs whenever something that could change the answer changes: an agent reports a change, or the checklist changes. A sweep every 10 minutes catches anything missed. A busy cluster is checked at most once every 10 seconds; the goal is drift in a report within 60 seconds.
- Each target keeps its current report and a history entry whenever the report changes, kept 3 months by default.
- No model is involved. The same inputs give the same report, byte for byte.

## Context

PLAN §3.2 asks the drift engine for a `DriftReport` of `{layer, resource, path, expected, actual}` entries plus failed invariants, per layer, for 20k targets and about 100k node agents, with drift visible within 60 s at p99 and a full re-check after a global desired-state change within 5 minutes. Constraints:

- **Invariant 1 / ADR-0003:** comparison is deterministic code; `internal/hub/drift` is under depguard's `deterministic-core` rule.
- **Invariant 7:** observed bodies are untrusted; actual values are copied out capped and never interpreted.
- **Invariant 8:** reports, history rows and queue subjects carry `fleet/site/cluster` keys; entries carry the agent's `fleet/site/cluster/node`.
- **ADR-0020 §8:** the world is open: only fields desired state writes are compared.
- **ADR-0025 §10:** invariant results go beside the entries, not flattened into them.
- Several hub replicas, each rendering every fleet; agents' state reaches Postgres through the shared `AGENT_STATE` stream (ADR-0010).

## Decision

### Verdicts

1. **States.** Every item (per agent, for node items) is `in-sync`, `drifted`, `missing`, `unexpected` or `unknown`:
   - `drifted`: the object is there and at least one expected field differs; one entry per field. A reportable field that is absent is drifted with `actual: null`. A value of the wrong type is drifted, with the actual value shown.
   - `missing`: `ensure: present`, the object isn't reported, and the agent would report it if it existed.
   - `unexpected`: reported but `ensure: absent`, or an object in an `exclusive: true` namespace that no item describes. Objects with owner references and a short built-in list of objects that are always there (`ConfigMap kube-root-ca.crt`) are never unexpected.
   - `unknown`: can't be decided: the kind isn't watched (`Item.NotReported` or the agent's watch coverage), the agent has no complete snapshot, the target has no agent of the right mode, the agent says the section couldn't be read (`OSRelease.unavailable`, `FirmwareStatus.unavailable`), the node reports no firmware inventory, the value isn't reported in a checkable form (a root-only file's HMAC), or the body is malformed.
   - Not applicable is not a state: a baseline for HPE DL360 nodes isn't counted on a Dell node.
2. **Unknown is collapsed per agent.** An agent that can't be read at all (never synced, no cluster agent, no firmware inventory) gives one `unknown` entry per layer and reason, not one per item; every item is still counted.
3. **Entries** are sorted by layer (bottom-up), state (drifted, missing, unexpected, unknown), resource and path, and capped at 1,000 per report (the rest counted). Real drift sorts before unknowns, so the cap never hides it. `actual` and `expected` are cut to 1 KiB.
4. **Fields the renderer marked not checked** (Helm values, Longhorn settings) are counted per layer, not copied into the report.
5. **Plain drift carries no severity** in #33 (Q7). Layer summaries carry counts, and the worst severity of the layer's failed invariants.

### Comparison

6. **Operators** are those `render.Op` documents: `equal`, `version` (RPM, Kubernetes or semver order, through a new pure `internal/hub/vercmp` package shared with the invariants; for a list of versions one entry must match), `oneOf`, `containsAll` (a list, or a string split on whitespace) and `imageTag` (the tag before any `@digest`, a leading `v` before a digit ignored: projects tag `v1.18.2`, desired state says `1.18.2`). An unknown operator is a malformed checklist entry, `unknown`, never drift.
7. **Built-in normalisation**, one code-owned table in `internal/hub/drift`, each entry tested:
   - lists without names (ports, tolerations, taints) compare item by item, the wanted map a subset of the found one, so a server default such as `protocol: TCP` is not drift; length and order still count;
   - Kubernetes quantities under `resources` (and Longhorn `spec.size`) compare as parsed values: `0.5` equals `500m`, `1Gi` equals `1073741824`;
   - a field a node agent leaves out because it couldn't read it (a BIOS setting the BMC doesn't expose, a firmware or Kubernetes version) is `unknown`, as is a root-only file it reports by keyed hash only (ADR-0013) or couldn't hash; a field missing from a Kubernetes object is drift;
   - controller-written annotations are ignored: `deployment.kubernetes.io/revision`, `kubectl.kubernetes.io/last-applied-configuration`, `kubectl.kubernetes.io/restartedAt`.

   Adding to the table needs a code review, like adding an invariant rule. Per-manifest `ignore:` paths, already dropped at render time, are applied again as a safety net.
8. **Watch coverage (Q1 = A).** The cluster agent reports a `ClusterAgentStatus` summary (`observe.blueprint.dev/v1alpha1`, name `cluster`) listing every kind it knows with its state: `watched`, `excluded` (the site's `WatchExclude`), `absent` (the API isn't served: a CRD not installed) or `unavailable` (discovery failed). For a cluster item that isn't reported: a watched kind is `missing`, an absent kind is `missing` (the thing really isn't there), anything else, or an agent that sends no coverage, is `unknown`.
9. **Firmware (Q5 = A).** A baseline component that matches no component on a node of that model is `missing` when the node's firmware inventory is complete (`FirmwareStatus` reports the inventory section read), otherwise `unknown`.

### Running it

10. **Pure core.** `drift.Compare(ctx, Input) (*Report, error)` takes the rendered checklist, the target's `invariants.View`, and the invariant library. It never reads the clock, does no I/O, and uses `ctx` only to stop between items. Targets with the same documents share a render (ADR-0024), so the service prepares each render digest once (`drift.Prepare`, a `Checklist`: the body decoded, its fields parsed) and passes it in. Reported bodies are never decoded whole: fields are found by scanning the raw JSON, held by a fuzz test to what decoding finds. Invariants run through `invariants.EvaluateConfig`, which takes the rendered invariants (now with their severity override) instead of a `desired.Effective`.
11. **Reports hold no timestamps.** `Report` = target, engine version, desired revision, render digest, agents (synced, stale), layer summaries, entries, invariant results. Its digest is the SHA-256 of its canonical JSON. `Engine` is bumped whenever a verdict for the same input can change (#34 and #35 will bump it), which makes the sweep recompute every report.
12. **Work queue.** Checks are jobs on the JetStream stream `DRIFT_WORK`, subjects `bp.drift.work.<fleet>.<site>.<cluster|_>`, work-queue retention, **at most one message per subject, discarding the old one**, and one durable pull consumer `drift` shared by every replica. Any number of triggers for a target collapse into one pending job across all replicas: that is the debounce. Each replica runs `BP_DRIFT_WORKERS` workers (default 4). Without NATS, an in-process queue (a set of pending targets) feeds the same service.
13. **Triggers.** (a) Ingest applied a delta or snapshot that changed an agent's state: each replica coalesces these for 1 s, then enqueues the agent's target. (b) A render changed: the hub subscribes to `bp.render.>` with the queue group `drift-render`, so one replica relays each event. (c) A sweep every 10 minutes, and once at start, on the one replica holding a Postgres advisory lock, enqueues targets with no report, an older engine, a different render digest, or no check within the last sweep period. It also deletes reports of targets no longer rendered. The age condition catches lost events and agents going stale, which no event announces.
14. **A job** takes a per-target advisory lock (busy: retry in 2 s), then applies the **cooldown** (Q6 = B): if the target was checked less than `BP_DRIFT_MIN_INTERVAL` ago (default 10 s), the job is retried when the interval is up, never dropped; new triggers replace it in the meantime. It then computes the **input digest**, a SHA-256 over the engine versions, the render digest and each agent's `(id, generation, state hash, synced, stale)`; unchanged means only `computed_at` is refreshed. Otherwise it loads the view in one repeatable-read snapshot, compares, stores, and announces the report on core NATS `bp.drift.changed.<fleet>.<site>.<cluster|_>` (`{id, digest, layers}`) if its digest changed.
15. **Invalid desired state.** No new report is computed; the last one is kept and marked `desired-invalid` (ADR-0024 §6). A target never rendered has no report.
16. **Offline agents (Q2 = A).** A stale agent's last report is still compared; the agent and the report are marked `stale`. Staleness (3× the heartbeat) is decided by the store adapter, which owns the clock.

### Storage

17. **Tables** (migration 0015): `drift_reports`, one row per target with the canonical body, its digest, the input digest, the layer summaries as `jsonb`, sort counts, `computed_at` and `changed_at`; and `drift_history`, a row **whenever the digest changes** (Q4 = A), range-partitioned by month like `observed_history`. No foreign keys to the inventory, as in 0004 and 0014.
18. **Retention (Q3 = A):** history partitions older than `BP_DRIFT_HISTORY_MONTHS` (default 3, configurable separately from observed history, Helm value `drift.historyMonths`) are dropped daily.

### Subjects and permissions

19. The hub may publish `bp.drift.work.>` and `bp.drift.changed.>`, use the `DRIFT_WORK` stream and its `drift` consumer, and subscribe to `bp.render.>` and `bp.drift.changed.>`. `deploy/nats/hub-permissions.conf` and `docs/guides/nats.md` list them; under a namespace the stream is `DRIFT_WORK-<ns>`.

### Metrics

20. `bp_hub_drift_detection_seconds{cause="observed|render"}`: `computed_at` minus the oldest change the run reflects (the earliest `observed_history.recorded_at` of the target's agents, or the render's `changed_at`, after the previous run). It measures from the hub receiving a change; the agent-to-hub leg is measured end to end with the simulator (P9). Also `bp_hub_drift_compute_seconds`, `bp_hub_drift_runs_total{result}` and the queue's pending count.

### Boundaries

21. **#34 fingerprints** normalise and hash the report; the report digest is not a fingerprint (it names sites). **#35 ownership** (`external`/`adopted`, not fixable) adds a field to entries and bumps `Engine`; in #33 all drift is plain drift.

## Answers to the design questions

| | Question | Answer |
|---|---|---|
| Q1 | An expected cluster object isn't reported; is the kind watched? | A: the cluster agent reports its watch coverage; excluded kinds are unknown, uninstalled CRDs missing |
| Q2 | An agent is offline | A: its last report is kept, marked stale |
| Q3 | History retention | A: 3 months by default, configurable (`BP_DRIFT_HISTORY_MONTHS`, `--drift-history-months`, Helm `drift.historyMonths`) |
| Q4 | When is history written | A: on any change of the report's digest |
| Q5 | A firmware baseline matches no component | A: missing when the node's firmware inventory is complete, otherwise unknown |
| Q6 | Minimum gap between checks of one target | B: 10 s (`BP_DRIFT_MIN_INTERVAL`); the cooldown delays, never drops |
| Q7 | Severity on plain drift | A: none in #33; invariants keep theirs |

## Alternatives considered

- **Every replica computes every target:** the work is duplicated by the replica count, and two replicas race to write the same report.
- **Compute on read:** no history, no change notifications, and the API's latency depends on the size of the target.
- **A closed world (anything not in desired state is drift):** ruled out by ADR-0020; every server default would be drift.
- **Flatten invariant failures into entries:** ruled out by ADR-0025 §10.
- **Guess watch coverage from what is reported** ("missing only if the agent reported one of that kind"): a site that excludes a kind shows false drift, and real drift on a rarely used kind shows as unknown. Rejected with Q1.
- **A plain work queue with an "already queued" flag in Postgres:** an extra write per trigger. One message per subject in JetStream gives the same collapse without it.

## Consequences

- Drift appears within seconds of a change, a chatty cluster costs at most one check per 10 s, and heartbeats cost nothing (they don't trigger; the sweep's probe is one small query).
- The report is canonical, so #34 can fingerprint it and #36 can read per-layer counts without decoding entries.
- Agents older than the watch-coverage change report no coverage: their unreported cluster objects stay unknown until they upgrade.
- `render.Invariant` gains `Severity` and the OS release item's paths are corrected to match what node agents report, so every rendered digest changes once and every target is re-checked once after the upgrade.
- If the pending count of the `drift` consumer grows, workers are short; if loading views dominates, the next step is loading only the kinds the checklist and enabled invariants read, a filter on `TargetView` with no design change.
