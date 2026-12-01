#!/usr/bin/env bash
# Tunnel and state load test (#20, #26): starts a lab hub and bp-sim with about
# N agents, waits until every tunnel is open and every agent's state is stored,
# and reports the hub's memory per tunnel and how long state sync took.
#
#   BP_DATABASE_URL=postgres://... scripts/load-tunnels.sh [N]   (default 2000)
#   BP_NATS_URL=nats://...  also: ingest through NATS JetStream (several workers)
#
# Needs: a Postgres it may use (a fresh database is best), psql (for the state
# figures), and binaries from `make build`. Everything else (lab CA, tokens,
# ports, a NATS namespace) is temporary.
set -euo pipefail

want="${1:-2000}"
: "${BP_DATABASE_URL:?set BP_DATABASE_URL to a Postgres the test may use}"
bin="${BIN:-bin/$(go env GOOS)-$(go env GOARCH)}"
work="$(mktemp -d)"
api=127.0.0.1:18080 tunnel=127.0.0.1:18443 simhttp=127.0.0.1:19091
cleanup() {
  kill "${sim_pid:-}" "${hub_pid:-}" 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf -- "$work"
}
trap cleanup EXIT
ulimit -n 65536 2>/dev/null || true

metric() { curl -fsS "http://$1/metrics" | awk -v m="$2" '$1==m {print $2; exit}'; }

BP_HTTP_ADDR=$api BP_DEV_API_TOKEN=load BP_CA_MODE=lab BP_CA_DIR="$work/ca" BP_AUTO_APPROVE=true \
  BP_TUNNEL_ADDR=$tunnel BP_TUNNEL_HOSTNAMES=127.0.0.1 BP_LOG_LEVEL=warn \
  BP_NATS_URL="${BP_NATS_URL:-}" BP_NATS_NAMESPACE="load$(date +%s)" \
  "$bin/bp-hub" >"$work/hub.log" 2>&1 &
hub_pid=$!
for _ in $(seq 1 50); do curl -fsS "http://$api/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
sleep 2 # let the Go runtime settle before the baseline
base_rss="$(metric $api process_resident_memory_bytes)"
base_heap="$(metric $api go_memstats_heap_inuse_bytes)"
base_gr="$(metric $api go_goroutines)"

sites=$(( (want * 100 + 304) / 305 )) # the simulated fleet averages about 3.05 agents per site
fleet="load$(date +%s)"
BP_LOG_LEVEL=warn "$bin/bp-sim" --fleet "$fleet" --sites "$sites" --tick 30s --churn 0.01 \
  --hub-url "http://$api" --tunnel-url "wss://$tunnel/v1/tunnel" --dev-api-token load \
  --register-parallel 32 --http-addr $simhttp >"$work/sim.log" 2>&1 &
sim_pid=$!

began=$(date +%s)
agents=0 open=0
while :; do
  sleep 2
  agents="$(curl -fsS "http://$simhttp/metrics" 2>/dev/null | awk '/^bp_sim_agents/ {n+=$2} END {print n+0}' || echo 0)"
  open="$(metric $api bp_hub_tunnels 2>/dev/null || echo 0)"
  if [[ "$agents" -gt 0 && "$open" -ge "$agents" ]]; then break; fi
  if (( $(date +%s) - began > 600 )); then echo "timed out: $open of $agents tunnels" >&2; tail -20 "$work/sim.log" >&2; exit 1; fi
done
took=$(( $(date +%s) - began ))
# State: every agent's snapshot stored (generation known).
sql() { psql "$BP_DATABASE_URL" -Atqc "$1"; }
synced=0 state_took=-1
if command -v psql >/dev/null; then
  sbegan=$(date +%s)
  while :; do
    synced="$(sql "SELECT count(*) FROM agent_state WHERE generation IS NOT NULL AND agent_id LIKE '$fleet/%'")"
    if [[ "$synced" -ge "$open" ]]; then break; fi
    if (( $(date +%s) - sbegan > 600 )); then echo "state: only $synced of $open agents synced" >&2; break; fi
    sleep 2
  done
  state_took=$(( $(date +%s) - began ))
  how="in-process"
  [[ -n "${BP_NATS_URL:-}" ]] && how="through NATS"
  state_msg="$(printf "state synced:            %d agents within %ds of start (%s)" "$synced" "$state_took" "$how")"
fi
sleep 35 # one full heartbeat cycle at the default 30s interval: steady state
if command -v psql >/dev/null; then
  echo "$state_msg"
  rows="$(sql "SELECT count(*) FROM observed_resources WHERE agent_id LIKE '$fleet/%'")"
  dbsize="$(sql "SELECT pg_size_pretty(sum(pg_total_relation_size(c.oid))) FROM pg_class c JOIN pg_inherits i ON i.inhrelid = c.oid JOIN pg_class p ON p.oid = i.inhparent WHERE p.relname IN ('observed_resources', 'observed_history')")"
  resyncs="$(curl -fsS "http://$api/metrics" | awk '$1 ~ /^bp_hub_ingest_frames_total/ && $1 ~ /type="snapshot"/ {n+=$2} END {print n+0}')"
  lag="$(metric $api bp_hub_ingest_lag || echo 0)"
  printf "resources stored:        %s\n" "$rows"
  printf "observed-state tables:   %s (current + history)\n" "$dbsize"
  printf "snapshot chunks ingested: %s; ingest lag now: %s\n" "$resyncs" "$lag"
fi

open="$(metric $api bp_hub_tunnels)"
rss="$(metric $api process_resident_memory_bytes)"
heap="$(metric $api go_memstats_heap_inuse_bytes)"
gr="$(metric $api go_goroutines)"

awk -v n="$open" -v t="$took" -v br="$base_rss" -v r="$rss" -v bh="$base_heap" -v h="$heap" -v bg="$base_gr" -v g="$gr" 'BEGIN {
  printf "tunnels open:            %d (registered and connected in %ds)\n", n, t
  printf "hub RSS:                 %.1f MiB -> %.1f MiB\n", br/1048576, r/1048576
  printf "hub heap in use:         %.1f MiB -> %.1f MiB\n", bh/1048576, h/1048576
  printf "goroutines:              %d -> %d (%.1f per tunnel)\n", bg, g, (g-bg)/n
  printf "RSS per tunnel:          %.1f KiB\n", (r-br)/n/1024
  printf "heap per tunnel:         %.1f KiB\n", (h-bh)/n/1024
}'
