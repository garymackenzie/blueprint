#!/usr/bin/env bash
# Footprint test of the cluster agent (#23, CLAUDE.md invariant 9): a 3-node
# K3s cluster (k3d) running about 200 pods, the agent watching it, then
# resident memory and CPU measured at steady state and while pods churn.
#
# Fails if steady-state RSS exceeds 50 MiB or CPU exceeds 50 millicores.
# Writes a Markdown table to $GITHUB_STEP_SUMMARY when set.
#
# Usage: scripts/footprint-agent.sh up|down        (PODS=200 by default)
# Needs: docker, k3d (make tools-k3d), helm, kubectl.
set -euo pipefail

K3D="${K3D:-k3d}"
cluster="bp-footprint"
ctx="k3d-${cluster}"
ns="blueprint-system"
pods="${PODS:-200}"
rss_budget=$((50 * 1024 * 1024))
cpu_budget_m=50
window=60 # seconds per CPU measurement

k() { kubectl --context "${ctx}" "$@"; }

# sample prints "<rss bytes> <cpu seconds>" from the agent's /metrics.
sample() {
  local m
  m="$(curl -fsS localhost:19191/metrics)"
  awk '/^process_resident_memory_bytes /{r=$2} /^process_cpu_seconds_total /{c=$2} END {printf "%d %s\n", r, c}' <<<"${m}"
}

# measure watches for $window seconds; prints "<max rss bytes> <millicores>".
measure() {
  local r0 c0 r c max
  read -r r0 c0 < <(sample)
  max="${r0}"
  for _ in $(seq 1 $((window / 5))); do
    sleep 5
    read -r r c < <(sample)
    (( r > max )) && max="${r}"
  done
  awk -v m="${max}" -v a="${c0}" -v b="${c}" -v w="${window}" 'BEGIN {printf "%d %d\n", m, (b - a) * 1000 / w}'
}

up() {
  if ! "${K3D}" cluster list -o json | grep -q "\"name\":\"${cluster}\""; then
    echo "--- creating 3-node K3s cluster ${cluster}"
    "${K3D}" cluster create "${cluster}" --agents 2 --no-lb --wait --timeout 300s \
      --k3s-arg "--disable=traefik@server:0" >/dev/null
  fi
  echo "--- building and importing the agent image"
  docker build -q --build-arg BINARY=bp-agent -t bp-agent:footprint . >/dev/null
  "${K3D}" image import bp-agent:footprint --cluster "${cluster}" >/dev/null

  echo "--- starting ${pods} pods"
  k create namespace load --dry-run=client -o yaml | k apply -f - >/dev/null
  k -n load create deployment load --image=registry.k8s.io/pause:3.10 --replicas="${pods}" \
    --dry-run=client -o yaml | k apply -f - >/dev/null
  k -n load rollout status deploy/load --timeout=600s >/dev/null

  echo "--- installing the agent (a hub is configured, so it watches; the hub itself isn't needed)"
  helm upgrade --install bp-agent deploy/helm/agent --kube-context "${ctx}" --namespace "${ns}" --create-namespace \
    --set image.repository=bp-agent --set image.tag=footprint --set image.pullPolicy=Never \
    --set identity.fleet=ci --set identity.site=footprint --set identity.cluster="${cluster}" \
    --set hubURL=https://hub.invalid.example --set registration.token=bpr_footprint_dummy \
    --wait --timeout 180s >/dev/null
  k -n "${ns}" port-forward deploy/bp-agent-blueprint-agent 19191:9090 >/dev/null 2>&1 &
  pf=$!
  trap 'kill "${pf}" 2>/dev/null || true' EXIT
  for _ in $(seq 1 120); do
    k -n "${ns}" logs deploy/bp-agent-blueprint-agent 2>/dev/null | grep -q '"msg":"cluster listed"' && break
    sleep 1
  done
  k -n "${ns}" logs deploy/bp-agent-blueprint-agent | grep -q '"msg":"cluster listed"' || {
    echo "agent never finished listing the cluster" >&2
    k -n "${ns}" logs deploy/bp-agent-blueprint-agent --tail=50 >&2
    exit 1
  }
  total="$(k get pods -A --no-headers | wc -l)"
  nodes="$(k get nodes --no-headers | wc -l)"

  echo "--- steady state (${window}s)"
  sleep 30 # let the initial lists' garbage be collected
  read -r steady_rss steady_cpu < <(measure)

  echo "--- churn: rolling restart of ${pods} pods (${window}s)"
  k -n load rollout restart deploy/load >/dev/null
  read -r churn_rss churn_cpu < <(measure)
  k -n load rollout status deploy/load --timeout=600s >/dev/null

  mib() { awk -v b="$1" 'BEGIN {printf "%.1f", b / 1048576}'; }
  table="| Cluster | Phase | Max RSS | CPU |
|---|---|---|---|
| ${nodes} nodes, ${total} pods | steady state | $(mib "${steady_rss}") MiB (budget 50) | ${steady_cpu}m (budget ${cpu_budget_m}m) |
| ${nodes} nodes, ${total} pods | rolling restart of ${pods} pods | $(mib "${churn_rss}") MiB | ${churn_cpu}m |"
  echo "${table}"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    printf '### Cluster agent footprint\n\n%s\n' "${table}" >>"${GITHUB_STEP_SUMMARY}"
  fi
  (( steady_rss <= rss_budget )) || { echo "steady-state RSS over budget" >&2; exit 1; }
  (( steady_cpu <= cpu_budget_m )) || { echo "steady-state CPU over budget" >&2; exit 1; }
  echo "--- footprint within budget"
}

down() {
  "${K3D}" cluster delete "${cluster}" >/dev/null 2>&1 || true
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  *) echo "usage: $0 up|down" >&2; exit 2 ;;
esac
