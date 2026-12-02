#!/usr/bin/env bash
# End-to-end test of the agent image + Helm chart in an existing kind cluster:
# build, load, install with an identity, wait for Ready, then check RBAC,
# /metrics (identity, resident memory under budget), the identity Secret store
# and, with a hub configured, the cluster watch (memory still under budget).
#
# Usage: scripts/e2e-agent.sh [kind-cluster-name]   (default: blueprint-ci)
set -euo pipefail

cluster="${1:-blueprint-ci}"
ns="blueprint-system"
image="bp-agent:e2e"
kind="${KIND:-kind}"
budget_bytes=$((50 * 1024 * 1024))

echo "--- building ${image}"
docker build --build-arg BINARY=bp-agent -t "${image}" .
"${kind}" load docker-image "${image}" --name "${cluster}"

echo "--- installing the agent chart into ${ns}"
helm upgrade --install bp-agent deploy/helm/agent --namespace "${ns}" --create-namespace \
  --set image.repository=bp-agent --set image.tag=e2e --set image.pullPolicy=Never \
  --set identity.fleet=ci --set identity.site=kind --set identity.cluster="${cluster}" \
  --wait --timeout 180s
kubectl -n "${ns}" rollout status deploy/bp-agent-blueprint-agent --timeout=120s

echo "--- checking RBAC: the agent must NOT be able to read Secrets"
sa="system:serviceaccount:${ns}:bp-agent-blueprint-agent"
if [[ "$(kubectl auth can-i get secrets --all-namespaces --as "${sa}")" != "no" ]]; then
  echo "agent service account can read Secrets" >&2
  exit 1
fi
[[ "$(kubectl auth can-i list pods --all-namespaces --as "${sa}")" == "yes" ]]
# Its own identity Secret only (ADR-0008): get/patch by name, nothing else.
[[ "$(kubectl auth can-i get secret/bp-agent-identity -n "${ns}" --as "${sa}")" == "yes" ]]
[[ "$(kubectl auth can-i patch secret/bp-agent-identity -n "${ns}" --as "${sa}")" == "yes" ]]
[[ "$(kubectl auth can-i get secret/some-other-secret -n "${ns}" --as "${sa}")" == "no" ]]
[[ "$(kubectl auth can-i list secrets -n "${ns}" --as "${sa}")" == "no" ]]
[[ "$(kubectl auth can-i delete secret/bp-agent-identity -n "${ns}" --as "${sa}")" == "no" ]]
[[ "$(kubectl auth can-i delete pods --all-namespaces --as "${sa}")" == "no" ]]
# Pod logs for get_logs (ADR-0016), but never exec, attach or port-forward.
[[ "$(kubectl auth can-i get pods --subresource=log --all-namespaces --as "${sa}")" == "yes" ]]
# Leader election (ADR-0019): update its own Lease only, nothing elsewhere.
[[ "$(kubectl auth can-i update lease/bp-agent-relay -n "${ns}" --as "${sa}")" == "yes" ]]
[[ "$(kubectl auth can-i update lease/kube-scheduler -n kube-system --as "${sa}")" == "no" ]]
[[ "$(kubectl auth can-i update lease/some-other-lease -n "${ns}" --as "${sa}")" == "no" ]]
for sub in exec attach portforward; do
  [[ "$(kubectl auth can-i create pods --subresource=${sub} --all-namespaces --as "${sa}")" == "no" ]]
done
# Every kind the cluster agent watches (#23), read-only. A SubjectAccessReview
# names the API group explicitly, so it works for APIs kind doesn't have
# installed (Longhorn, helm-controller, OLM), unlike kubectl auth can-i.
allowed() { # group resource verb
  kubectl create -o jsonpath='{.status.allowed}' -f - <<EOF
apiVersion: authorization.k8s.io/v1
kind: SubjectAccessReview
spec:
  user: ${sa}
  resourceAttributes: {group: "$1", resource: "$2", verb: "$3"}
EOF
}
for gr in /nodes /namespaces /configmaps /pods storage.k8s.io/storageclasses storage.k8s.io/csidrivers \
  apiextensions.k8s.io/customresourcedefinitions apps/deployments apps/statefulsets apps/daemonsets \
  longhorn.io/volumes longhorn.io/replicas helm.cattle.io/helmcharts operators.coreos.com/subscriptions; do
  for verb in list watch; do
    [[ "$(allowed "${gr%%/*}" "${gr#*/}" "${verb}")" == "true" ]] || { echo "agent cannot ${verb} ${gr}" >&2; exit 1; }
  done
done
[[ "$(allowed helm.cattle.io helmcharts update)" != "true" ]] || { echo "agent can update helmcharts" >&2; exit 1; }
[[ "$(allowed longhorn.io volumes delete)" != "true" ]] || { echo "agent can delete Longhorn volumes" >&2; exit 1; }

# check_metrics port-forwards to the agent, checks its identity in /metrics
# and that resident memory is within budget.
check_metrics() {
  local pf metrics rss
  kubectl -n "${ns}" port-forward deploy/bp-agent-blueprint-agent 19090:9090 >/dev/null 2>&1 &
  pf=$!
  for _ in $(seq 1 30); do
    if metrics="$(curl -fsS localhost:19090/metrics 2>/dev/null)"; then
      kill "${pf}" 2>/dev/null || true
      grep -q "bp_agent_info{mode=\"cluster\".*fleet=\"ci\",site=\"kind\",cluster=\"${cluster}\"" <<<"${metrics}"
      rss="$(awk '/^process_resident_memory_bytes /{printf "%d", $2}' <<<"${metrics}")"
      echo "agent RSS: $((rss / 1024 / 1024)) MiB (budget 50 MiB)"
      if (( rss <= 0 || rss > budget_bytes )); then
        echo "agent RSS ${rss} outside budget" >&2
        exit 1
      fi
      return 0
    fi
    sleep 1
  done
  kill "${pf}" 2>/dev/null || true
  echo "agent metrics never became reachable" >&2
  kubectl -n "${ns}" logs deploy/bp-agent-blueprint-agent --tail=50 >&2 || true
  exit 1
}

echo "--- checking /metrics"
check_metrics

echo "--- checking the identity Secret store against the real API server"
# With a token, the agent saves its new key in bp-agent-identity before it
# contacts the hub (the hub here doesn't exist): proves get + merge-patch work
# under the chart's one-Secret RBAC.
helm upgrade bp-agent deploy/helm/agent --namespace "${ns}" --reuse-values \
  --set hubURL=https://hub.invalid.example --set registration.token=bpr_e2e_dummy \
  --wait --timeout 180s
kubectl -n "${ns}" rollout status deploy/bp-agent-blueprint-agent --timeout=120s
for _ in $(seq 1 60); do
  if [[ -n "$(kubectl -n "${ns}" get secret bp-agent-identity -o jsonpath='{.data.key\.pem}')" ]]; then
    echo "agent stored its key in bp-agent-identity"
    stored=1
    break
  fi
  sleep 1
done
if [[ -z "${stored:-}" ]]; then
  echo "agent never stored its key in bp-agent-identity" >&2
  kubectl -n "${ns}" logs deploy/bp-agent-blueprint-agent --tail=50 >&2 || true
  exit 1
fi

echo "--- checking the cluster watch (#23): kinds watched, no RBAC errors, RSS in budget"
# With a hub configured the agent watches the cluster even before the hub
# answers, so the informers' memory counts against the budget here. The chart
# logs JSON by default; text is matched too.
watching_pods='"msg":"watching kind".*"kind":"Pod"|msg="?watching kind"? .*kind=Pod'
for _ in $(seq 1 60); do
  logs="$(kubectl -n "${ns}" logs deploy/bp-agent-blueprint-agent 2>/dev/null || true)"
  grep -qE "${watching_pods}" <<<"${logs}" && break
  sleep 1
done
grep -qE "${watching_pods}" <<<"${logs}" || { echo "agent never started watching pods" >&2; tail -50 <<<"${logs}" >&2; exit 1; }
sleep 10 # let the initial lists finish
logs="$(kubectl -n "${ns}" logs deploy/bp-agent-blueprint-agent)"
if grep -E 'watch failed|forbidden' <<<"${logs}"; then
  echo "the agent's watches failed (RBAC?)" >&2
  exit 1
fi
check_metrics
echo "--- agent e2e passed"
