# Running the hub

The hub is one program, `bp-hub`. It serves the web UI, the API, machine registration and the agents' tunnels. It needs **Postgres 16+**, and **NATS** if you run more than one copy.

| Setup | Use | How |
|---|---|---|
| **Demo** | A look around with simulated sites | `make demo` ([demo tour](demo.md)) |
| **Lab** | Real machines on a network you trust | `make dev-up` ([lab quick start](../lab-quickstart.md)) |
| **Production** | Kubernetes, your own certificate authority, HTTPS | Helm chart ([chart README](../../deploy/helm/hub/README.md)) |

## Lab: Docker Compose

```bash
make dev-up        # hub, Postgres and NATS, on this computer only (127.0.0.1)
make dev-logs      # follow the logs
make dev-down      # stop and delete the data
```

The hub is at <http://localhost:8080>, with the web UI at the same address. The lab stack:
- makes its own certificate authority;
- approves every machine that registers;
- enables the development token `dev-token`.

All three are lab-only. Settings are in `deploy/compose/compose.yaml`.

## Production: Kubernetes

Follow the [hub chart README](../../deploy/helm/hub/README.md). In short:

1. A Postgres database, and a Secret with its URL.
2. An **agent CA**: an intermediate certificate authority that signs agents' certificates. Make one offline with `bp ca init --out ca/`, or use one from your enterprise CA (`ca.mode=managed` or `external`).
3. **HTTPS:** with your own certificate (`tls.mode=provided`, for example from cert-manager), with a certificate the hub makes itself (`tls.mode=blueprint`), or through TLS terminated in front of the hub.
4. **Agent tunnels** on port 8443, through a TCP pass-through load balancer (not an HTTP ingress), because agents prove who they are with certificates.
5. **NATS** (`nats.url`) when running more than one replica, with the hub signed in and limited to what it uses: see [Securing NATS](nats.md).
6. The **first admin token**: see [Access and tokens](access.md#get-the-first-admin-token).

The container image includes the web UI. No extra service is needed.

## Settings

Every setting is a flag (`bp-hub --flag`) or an environment variable. The ones you're most likely to need:

| Variable | Default | What |
|---|---|---|
| `BP_DATABASE_URL` | (required) | Postgres URL. The hub creates and upgrades its own tables |
| `BP_HTTP_ADDR` | `:8080` | Web UI, API, health and metrics |
| `BP_CA_MODE` | `off` | Agent CA: `off`, `lab` (makes its own; labs only), `managed`, `external` |
| `BP_CA_CERT` / `BP_CA_KEY` | | `managed`/`external`: the intermediate CA bundle and key |
| `BP_TLS_MODE` | `off` | Hub certificate: `off`, `blueprint`, `letsencrypt`, `provided` |
| `BP_TLS_HOSTNAMES` | | Names for the hub certificate |
| `BP_TUNNEL_ADDR` | `:8443` | Agent tunnel listener (needs a CA mode) |
| `BP_NATS_URL` | | NATS with JetStream; required for more than one replica |
| `BP_NATS_CREDS` / `BP_NATS_NKEY` | | How the hub signs in to NATS: a creds file or an nkey seed. See [Securing NATS](nats.md) |
| `BP_NATS_CA` | | CA that signed the NATS server's certificate |
| `BP_NATS_CERT` / `BP_NATS_KEY` | | The hub's client certificate, for mutual TLS with NATS |
| `BP_MAX_OFFLINE` | `2160h` (90 days) | How long an agent may be offline and still renew its certificate. Raise it for ships |
| `BP_HISTORY_MONTHS` | `3` | Months of change history to keep |
| `BP_DRIFT_WORKERS` | `4` | Drift checks run at once per replica. Each worker holds a target lock on a connection of its own, so a replica opens up to this many + 1 Postgres connections beyond its main pool |
| `BP_DRIFT_MIN_INTERVAL` | `10s` | Least time between two drift checks of one target. A change sooner is checked when it's up, never dropped |
| `BP_DRIFT_HISTORY_MONTHS` | `3` | Months of drift report history to keep (1 to 120). Helm: `drift.historyMonths` |
| `BP_AUTO_APPROVE` | `false` | Approve every machine automatically. **Labs only** |
| `BP_DEV_API_TOKEN` | | Fixed admin token. **Development only** |
| `BP_LOG_LEVEL` / `BP_LOG_FORMAT` | `info` / `json` | |

## Checking it's healthy

| Endpoint | Means |
|---|---|
| `GET /healthz` | The process is up |
| `GET /readyz` | Ready, with the database reachable: `{"postgres":"ok"}` |
| `GET /metrics` | Prometheus metrics: requests, tunnels open (`bp_hub_tunnels`), stale agents, ingest lag, drift detection latency (`bp_hub_drift_detection_seconds`) and pending drift checks (`bp_hub_drift_pending`) |

## Building it yourself

```bash
make ui      # build the web UI into the hub (needs Node 22+)
make build   # bp-hub, bp-agent, bp, bp-sim in ./bin/<os>-<arch>
```

Without `make ui`, the hub still runs, but its web page asks for the UI to be built. The API and the CLI work either way.
