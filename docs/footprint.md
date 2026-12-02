# Footprint and scale checks

How Blueprint proves the phase 1 exit criteria ([PLAN §6](PLAN.md#6-phased-delivery), #28):
2,000 simulated sites stay in sync with the hub, the sites resync after a forced disconnect,
and the agent stays within its footprint budget ([PLAN §3.9](PLAN.md#39-agent-footprint-raspberry-pi-class),
CLAUDE.md invariant 9).

| Check | Where it runs | How often |
|---|---|---|
| Scale and resync, 30 sites | `make cover` (CI job "test + coverage") | every PR |
| Scale and resync, 500 sites | workflow `nightly`, job "scale" | PRs that change `test/scale`, `internal/sim` or the workflow |
| Scale and resync, 2,000 sites | workflow `nightly`, job "scale" | daily, and on demand |
| Cluster agent footprint, 60 s on 3-node K3s | CI job "agent footprint" (`make footprint-agent`) | every PR |
| Agent footprint soak, both modes, 10 minutes | workflow `soak` | PRs that change the soak, `test/soak` or `deploy/systemd` |
| Agent footprint soak, both modes, 1 hour, arm64 and amd64 | workflow `soak` | nightly |
| Agent footprint soak, both modes, 5 hours, arm64 | workflow `soak` | weekly |
| Agent footprint soak, 24 hours, Raspberry Pi | workflow `soak`, runner `pi` | on demand, once the Pi rig exists (#107) |
| Desired-state render, 20k clusters | `go test ./internal/hub/render -bench RenderFleet` | by hand, when the renderer changes |

A scheduled `nightly` or `soak` run that fails opens an issue labelled `type/test` called "Nightly checks
failing", or comments on it if it is already open, with the report and a link to the run.

## Scale and resync

`test/scale` runs a real hub (in-process, with Postgres and NATS JetStream) and simulated sites
from `internal/sim`, each agent on its own mutual-TLS tunnel. The cut-off sites (10%, chosen by
the seed) tunnel through a fault proxy; everyone else goes direct.

**In sync** means the hub holds the agent's current generation *and* state hash, with no resync
pending. The hub computes the hash from what it stored, so equal hashes mean equal content.

**Lag** is the time from the simulator sending a delta to the hub storing that generation, taken
from the append-only `observed_history`. Only deltas that really went out count. The report gives
p50/p95/p99/max overall and the worst sites.

The run, in order:

1. **Connect:** every tunnel up and every agent in sync.
2. **Steady lag:** churn for the lag window; lag measured; no agent may need a resync.
3. **Cut, twice:** `blackhole` (connections stay open but carry nothing, so the agent and the hub
   must notice the dead link themselves, as on a WAN outage), then `reset` (every connection reset
   and new ones refused). During each cut, every cut-off agent changes at least once and churn
   goes on everywhere. After the heal, each cut-off agent must be back in sync from a snapshot
   taken after the heal, and no other agent may have been resynced.
4. **Settle:** churn stops and the whole fleet is in sync.

| Threshold | Value |
|---|---|
| Every agent connected and in sync | within 5 minutes |
| Delta lag | p95 ≤ 2 s, max ≤ 10 s, overall and for every site (at least 100 deltas) |
| Deltas never stored as such, resyncs in steady state | 0 |
| Cut-off agents back in sync after the heal | all, within 8 minutes (the agent waits up to 5 minutes between reconnects) |
| Agents that were not cut off but resynced | 0 |
| Whole fleet in sync after churn stops | within 1 minute |

Run it locally (Postgres, optionally NATS):

```bash
BP_TEST_DATABASE_URL=postgres://... BP_TEST_NATS_URL=nats://... make scale-test   # 2,000 sites, about 25 minutes
BP_SCALE_REPORT_DIR=out make scale-test SCALE_SITES=200                              # smaller, report in out/
```

`make scale-test` uses production timings: 10 s ticks with 5% of agents changing per tick, a 30 s
heartbeat, a 10-minute lag window and 3-minute cuts. Each can be changed with `BP_SCALE_TICK`,
`BP_SCALE_CHURN`, `BP_SCALE_HEARTBEAT`, `BP_SCALE_LAG_WINDOW`, `BP_SCALE_OUTAGE`, `BP_SCALE_MODES`
(`blackhole,reset`), `BP_SCALE_CUT` (0.1) and `BP_SCALE_SEED`.

### Results

On a 4-CPU / 16 GB machine, the size of a GitHub-hosted runner, with NATS JetStream (December 2026):

| | Result |
|---|---|
| 2,000 sites, 6,106 agents | connected in 27 s, all in sync after 30 s |
| Delta lag (1,793 deltas, 1,185 sites) | p50 24 ms, p95 45 ms, max 55 ms |
| Blackhole cut, 3 minutes, 612 agents | back in sync p50 4 s, p95 11 s, max 16 s; no other agent resynced |
| Reset cut, 3 minutes, 612 agents | back in sync p50 1 min 26 s, p95 3 min 28 s, max 4 min 43 s (the reconnect backoff); no other agent resynced |
| Hub and simulator memory | about 0.75 GiB and 0.6 GiB |

After a reset, recovery time is set by the agent's reconnect backoff. The agent waits a random time,
up to 5 minutes, between attempts, so a whole site does not reconnect at once.

## Desired-state render at 20k clusters

The hub renders every target of a fleet when its desired-state head moves, and again (debounced) when
site labels or the inventory change (#31, [ADR-0024](adr/0024-render-desired-state-into-comparable-items.md)).
`BenchmarkRenderFleet` renders 20,000 clusters (10,000 sites, two clusters each) from the retail examples
plus 20 country groups and 500 site documents, into an in-memory store. Targets that share a chain of
documents share one render, so the cost follows the number of distinct chains, not of clusters.
`BenchmarkRenderTarget` is the cost of one chain no other target shares.

| Benchmark (one core of a 4-vCPU Xeon @ 2.3 GHz, Go 1.27) | Result |
|---|---|
| `BenchmarkRenderFleet`: 20,000 clusters, 528 distinct chains | 0.36 s, 169 MB allocated |
| `BenchmarkRenderTarget`: one uncached chain | 0.62 ms |
| Worst case: every cluster with a document of its own (20,000 chains) | about 12 s (from the line above) |

Recorded 2026-12-02. The render is serial per fleet; storing the results is one batched statement
(`store.Rendered.Put`).

## Agent footprint soak

`scripts/soak-agent.sh` (`make soak-agent MODE=node|cluster`) runs one agent mode connected to a
hub. It samples the agent every 30 s through a 10-minute warm-up and the soak, then checks the
samples with `test/soak/soakreport`.

- **Node mode** installs the binary and the real `deploy/systemd` units: the sandbox,
  `MemoryMax`/`CPUQuota` and the privileged helper's socket. The helper's CPU counts towards the
  agent's.
- **Cluster mode** creates a 3-node K3s cluster (k3d) with 100 pause pods and installs the agent
  from the Helm chart. A tenth of the pods are restarted, and a ConfigMap changed, every 5
  minutes. With `KUBE_CONTEXT` and `IMAGE` it uses an existing cluster instead, such as K3s on
  the Pi.
- The hub is a lab hub on the same host, or an existing one (`HUB_URL`, `HUB_TOKEN`). At the end
  the agent must still be online and in sync with it.

| Measure | Source | Budget |
|---|---|---|
| Resident memory | `VmRSS` in `/proc/<pid>/status` | ≤ 50 MiB at every sample after the warm-up |
| CPU | cgroup `cpu.stat` `usage_usec` (node: agent + helper units) | ≤ 50 millicores averaged over any 5 minutes |
| Leak | peak RSS, last quarter vs first quarter of the soak | at most 10% (and 1 MiB) higher |
| Limits | cgroup `cpu.stat` `throttled_usec`, `memory.events` `high`/`max`/`oom_kill` | none: a limit would hide a breach |
| Restarts | the agent's PID | none |
| Disk writes | the larger of `/proc/<pid>/io` `write_bytes` and cgroup `io.stat` `wbytes`, plus the bytes the agent logged (journal or pod log) | ≤ 10 MiB/hour |

The report (`soak-<mode>-<arch>.md` and `.json`, with the samples as CSV) goes into the job's step
summary and its artifacts.

### Where it runs

| Run | Runner | Duration |
|---|---|---|
| PRs that change the soak | GitHub arm64 and amd64 | 10 minutes after a 5-minute warm-up |
| Nightly | GitHub arm64 (`ubuntu-24.04-arm`) and amd64 | 1 hour |
| Weekly (Sunday) | GitHub arm64 | 5 hours (GitHub-hosted jobs stop at 6 hours) |
| On demand, runner `pi` | the Raspberry Pi rig's self-hosted runner (labels `self-hosted, linux, arm64, pi`) | 24 hours (#107) |

GitHub's arm64 runners are much faster per core than a Raspberry Pi 4, so a pass there does not
prove the Pi's CPU figure. Each report also shows a **Pi-equivalent** estimate, measured × 3. This
factor is provisional and only gives a warning until #107 measures the real one by running the
same soak on both.

**Deferred to #107** (a sub-issue of the Pi rig, #18):

- the 24-hour soak on the Pi, in both modes
- measuring real SD-card writes on SL Micro: journald settings, btrfs and transactional-update write amplification
- the Pi CPU factor

The workflow input is ready for it. #107 has to add the runner and set the repository variables
`SOAK_PI_HUB_URL`, `SOAK_PI_TUNNEL_URL`, `SOAK_PI_KUBE_CONTEXT` and `SOAK_PI_IMAGE`, plus the secret
`SOAK_PI_HUB_TOKEN`.

## SD-card wear budget

The agent may write at most **10 MiB per hour** to disk, counting its own writes and what it logs.
The journal or the container runtime writes the logs, so they count too.

An SD card can absorb about *capacity × rated program/erase cycles ÷ write amplification* of writes
in its lifetime. Our reference card is a 32 GB consumer card. With 500 cycles and a write
amplification of 4 (small writes on flash):

| | |
|---|---|
| Card endurance | 32 GB × 500 ÷ 4 ≈ 4 TB |
| Agent at the full budget | 10 MiB/h × 8,760 h ≈ 86 GiB a year |
| Share of the card's life | about 2% a year, so over 40 years for the agent alone |

The rest of the machine (the OS, K3s and its datastore, journald) writes far more than the agent.
The budget keeps the agent a small part of that total. To check another card, put its numbers into
the same formula. Today the agent writes almost nothing at steady state: its identity when it
registers, then only when a certificate renews.
