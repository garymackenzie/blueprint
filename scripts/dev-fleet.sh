#!/usr/bin/env bash
# Local dev fleet (#17): the Compose stack (hub + Postgres + NATS), REAL k3d
# clusters running the real cluster agent, and bp-sim simulating SITES more.
# The fleet starts clean, ready for the seeded drift scenarios (#37):
# `make drift-clean-check`, `make drift-scenarios`. (`make demo` keeps the
# simulator's demo drift.)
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
network="blueprint-dev_default"     # the compose project's network
hub_container="blueprint-dev-hub-1"

# site_token creates a registration token for a dev site through the dev API
# (the lab hub auto-approves, so the real agent gets its identity at once).
site_token() {
  local out
  for _ in $(seq 1 30); do
    if out="$(curl -fsS -X POST -H 'Authorization: Bearer dev-token' -H 'Content-Type: application/json' \
      -d "{\"fleet\":\"dev\",\"site\":\"$1\",\"description\":\"dev fleet\",\"expires_in\":\"1h\"}" localhost:8080/api/v1/registration-tokens 2>/dev/null)"; then
      out="$(sed -nE 's/.*"token":"(bpr_[^"]+)".*/\1/p' <<<"${out}")"
      if [[ -n "${out}" ]]; then
        echo "${out}"
        return
      fi
    fi
    sleep 2
  done
  echo "dev-fleet: could not create a registration token (is the hub up?)" >&2
  exit 1
}

# label_real_site marks a real site source=real, which the dev fleet's
# baseline (examples/desired/dev-fleet) and the drift scenarios select on.
label_real_site() {
  for _ in $(seq 1 30); do
    if curl -fsS -X PATCH -H 'Authorization: Bearer dev-token' -H 'Content-Type: application/json' \
      -d '{"labels":{"source":"real"}}' "localhost:8080/api/v1/sites/dev/$1/labels" >/dev/null 2>&1; then
      return
    fi
    sleep 2
  done
  echo "dev-fleet: could not label site $1" >&2
  exit 1
}

need() { command -v "$1" >/dev/null 2>&1 || { echo "dev-fleet: '$1' not found${2:+ ($2)}" >&2; exit 1; }; }

up() {
  need docker; need helm; need kubectl; need "${K3D}" "run make tools-k3d"
  echo "--- compose stack (hub, postgres, nats) + bp-sim with ${SITES} sites"
  SIM_SITES="${SITES}" SIM_CLEAN=true SIM_SCENARIOS=true "${compose[@]}" up -d --build

  echo "--- building agent image"
  docker build --build-arg BINARY=bp-agent -t bp-agent:dev .

  # Real agents reach the hub over the compose network (the hub's ports are
  # published on 127.0.0.1 only): each k3d node joins it, and the agent pod
  # resolves "hub" (a name in the hub's tunnel certificate) to its address.
  hub_ip="$(docker inspect -f "{{(index .NetworkSettings.Networks \"${network}\").IPAddress}}" "${hub_container}")"

  for i in $(seq 1 "${REAL}"); do
    name="${prefix}-${i}"
    if ! "${K3D}" cluster list -o json | grep -q "\"name\":\"${name}\""; then
      echo "--- creating k3d cluster ${name}"
      "${K3D}" cluster create "${name}" --no-lb --wait --timeout 180s \
        --k3s-arg "--disable=traefik@server:0" >/dev/null
    fi
    docker network connect "${network}" "k3d-${name}-server-0" 2>/dev/null || true # already connected
    "${K3D}" image import bp-agent:dev --cluster "${name}" >/dev/null
    token="$(site_token "real-$(printf '%04d' "${i}")")" || exit 1
    helm upgrade --install bp-agent deploy/helm/agent \
      --kube-context "k3d-${name}" --namespace blueprint-system --create-namespace \
      --set image.repository=bp-agent --set image.tag=dev --set image.pullPolicy=Never \
      --set identity.fleet=dev --set identity.site="real-$(printf '%04d' "${i}")" --set identity.cluster="${name}" \
      --set hubURL=http://hub:8080 --set tunnelURL=wss://hub:8443/v1/tunnel \
      --set "hostAliases[0].ip=${hub_ip}" --set "hostAliases[0].hostnames[0]=hub" \
      --set registration.token="${token}" \
      --set registration.allowInsecureHub=true \
      --wait --timeout 180s >/dev/null
    label_real_site "real-$(printf '%04d' "${i}")"
    # What the baseline's source=real group describes (the drift scenarios).
    kubectl --context "k3d-${name}" apply -f deploy/dev-fleet/scenario-baseline.yaml >/dev/null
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
  echo "simulator: http://localhost:9091/metrics  (drift scenarios: /scenarios)"
  curl -fsS localhost:8080/readyz 2>/dev/null && echo || echo "hub not ready yet"
  curl -fsS localhost:9091/metrics 2>/dev/null | grep -E '^bp_sim_(sites|agents|tunnels_connected|tunnels_relayed)' || echo "simulator not ready yet"
  curl -fsS localhost:8080/metrics 2>/dev/null | grep -E '^bp_hub_(tunnels|relay_tunnels|relayed_tunnels) ' || true
  "${K3D}" cluster list 2>/dev/null | grep -E "NAME|${prefix}" || true
}

case "${1:-}" in
  up) up ;;
  down) down ;;
  status) status ;;
  *) echo "usage: $0 up|down|status" >&2; exit 2 ;;
esac
