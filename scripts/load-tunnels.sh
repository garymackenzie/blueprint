#!/usr/bin/env bash
# Tunnel load test (#20): starts a lab hub and bp-sim with about N agents, waits
# until every tunnel is open, and reports the hub's memory per tunnel.
#
#   BP_DATABASE_URL=postgres://... scripts/load-tunnels.sh [N]   (default 2000)
#
# Needs: a Postgres it may use (a fresh database is best), and binaries from
# `make build`. Everything else (lab CA, tokens, ports) is temporary.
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
sleep 35 # one full heartbeat cycle at the default 30s interval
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
