#!/usr/bin/env bash
# Local dev fleet (#17): the Compose stack (hub + Postgres + NATS), REAL k3d
# clusters running the real cluster agent, and bp-sim simulating SITES more.
#
#   scripts/dev-fleet.sh up     # REAL=2 SITES=18 by default (20 sites total)
#   scripts/dev-fleet.sh down
#   scripts/dev-fleet.sh status
#
# Needs: docker (with compose), k3d, helm, kubectl. `make tools-k3d` installs k3d into ./bin/tools (on PATH for make targets).
set -euo pipefail

REAL="${REAL:-2}"
SITES="${SITES:-18}"
K3D="${K3D:-k3d}"
compose=(docker compose -f deploy/compose/compose.yaml --profile fleet)
prefix="bp-dev"

need() { command -v "$1" >/dev/null 2>&1 || { echo "dev-fleet: '$1' not found${2:+ ($2)}" >&2; exit 1; }; }

up() {
  need docker; need helm; need kubectl; need "${K3D}" "run make tools-k3d"
  echo "--- compose stack (hub, postgres, nats) + bp-sim with ${SITES} sites"
  SIM_SITES="${SITES}" "${compose[@]}" up -d --build

  echo "--- building agent image"
  docker build --build-arg BINARY=bp-agent -t bp-agent:dev .

  for i in $(seq 1 "${REAL}"); do
    name="${prefix}-${i}"
    if ! "${K3D}" cluster list -o json | grep -q "\"name\":\"${name}\""; then
      echo "--- creating k3d cluster ${name}"
      "${K3D}" cluster create "${name}" --no-lb --wait --timeout 180s \
        --k3s-arg "--disable=traefik@server:0" >/dev/null
    fi
    "${K3D}" image import bp-agent:dev --cluster "${name}" >/dev/null
    helm upgrade --install bp-agent deploy/helm/agent \
      --kube-context "k3d-${name}" --namespace blueprint-system --create-namespace \
      --set image.repository=bp-agent --set image.tag=dev --set image.pullPolicy=Never \
      --set identity.fleet=dev --set identity.site="real-$(printf '%04d' "${i}")" --set identity.cluster="${name}" \
      --set hubURL=ws://host.k3d.internal:8080/tunnel \
      --wait --timeout 180s >/dev/null
    echo "    ${name}: agent ready"
  done
  status
}

down() {
  need docker
  for c in $("${K3D}" cluster list -o json 2>/dev/null | grep -o "\"name\":\"${prefix}-[0-9]*\"" | cut -d'"' -f4); do
    echo "--- deleting k3d cluster ${c}"
    "${K3D}" cluster delete "${c}" >/dev/null
  done
  "${compose[@]}" down -v
}

status() {
  echo "--- dev fleet"
  echo "hub:       http://localhost:8080  (/readyz, /metrics; API token: dev-token)"
  echo "simulator: http://localhost:9091/metrics"
  curl -fsS localhost:8080/readyz 2>/dev/null && echo || echo "hub not ready yet"
  curl -fsS localhost:9091/metrics 2>/dev/null | grep -E '^bp_sim_(sites|agents)' || echo "simulator not ready yet"
  "${K3D}" cluster list 2>/dev/null | grep -E "NAME|${prefix}" || true
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  status) status ;;
  *) echo "usage: $0 up|down|status" >&2; exit 2 ;;
esac
