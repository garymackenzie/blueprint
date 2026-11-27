#!/usr/bin/env bash
# End-to-end test of the hub image + Helm chart in an existing kind cluster:
# build the image, load it into kind, deploy a throwaway Postgres and the chart,
# wait for the rollout, then check /readyz through a port-forward.
#
# Usage: scripts/e2e-hub.sh [kind-cluster-name]   (default: blueprint-ci)
set -euo pipefail

cluster="${1:-blueprint-ci}"
ns="bp-e2e"
image="bp-hub:e2e"
kind="${KIND:-kind}"

echo "--- building ${image}"
docker build --build-arg BINARY=bp-hub -t "${image}" .
"${kind}" load docker-image "${image}" --name "${cluster}"

echo "--- deploying Postgres and the hub chart into namespace ${ns}"
kubectl create namespace "${ns}" --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "${ns}" apply -f test/e2e/postgres.yaml
kubectl -n "${ns}" rollout status deploy/postgres --timeout=180s

helm upgrade --install hub deploy/helm/hub --namespace "${ns}" \
  --set image.repository=bp-hub --set image.tag=e2e --set image.pullPolicy=Never \
  --set database.url="postgres://blueprint:e2e@postgres:5432/blueprint?sslmode=disable" \
  --wait --timeout 180s

kubectl -n "${ns}" rollout status deploy/hub-blueprint-hub --timeout=120s

echo "--- checking /readyz"
kubectl -n "${ns}" port-forward svc/hub-blueprint-hub 18080:8080 >/dev/null 2>&1 &
pf=$!
trap 'kill "${pf}" 2>/dev/null || true' EXIT
for _ in $(seq 1 30); do
  if body="$(curl -fsS localhost:18080/readyz 2>/dev/null)"; then
    echo "readyz: ${body}"
    grep -q '"postgres":"ok"' <<<"${body}"
    echo "--- hub e2e passed"
    exit 0
  fi
  sleep 1
done
echo "hub never became ready" >&2
kubectl -n "${ns}" logs deploy/hub-blueprint-hub --tail=50 >&2 || true
exit 1
