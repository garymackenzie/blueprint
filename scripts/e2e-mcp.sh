#!/usr/bin/env bash
# End-to-end check of agent tools (#21, ADR-0016) against a running dev fleet
# (make dev-fleet): the hub calls MCP tools on the REAL cluster agent in k3d
# over its tunnel (routed through NATS), logs come back redacted, the tool
# policy switches a tool off and on again, and every call is audited.
#
# Usage: scripts/e2e-mcp.sh   (HUB, TOKEN, KCTX and AGENT can be overridden)
set -euo pipefail

hub="${HUB:-http://localhost:8080}"
token="${TOKEN:-dev-token}"
kctx="${KCTX:-k3d-bp-dev-1}"
agent="${AGENT:-dev/real-0001/bp-dev-1/-}" # fleet/site/cluster/node
site_policy="${hub}/api/v1/tool-policies/$(cut -d/ -f1-2 <<<"${agent}")/-/-"
pod=bp-e2e-logger

api() { curl -fsS -H "Authorization: Bearer ${token}" -H 'Content-Type: application/json' "$@"; }
call() { # tool, arguments JSON
  api -X POST -d "{\"arguments\": $2, \"timeout_seconds\": 30}" "${hub}/api/v1/agents/${agent}/tools/$1/call"
}
fail() {
  echo "e2e-mcp: $*" >&2
  docker compose -f deploy/compose/compose.yaml --profile fleet logs --tail 40 hub >&2 || true
  kubectl --context "${kctx}" -n blueprint-system logs deploy/bp-agent-blueprint-agent --tail 40 >&2 || true
  exit 1
}
cleanup() {
  kubectl --context "${kctx}" -n default delete pod "${pod}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  api -X DELETE "${site_policy}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# A pod that logs credentials: they must not leave the cluster.
kubectl --context "${kctx}" -n default delete pod "${pod}" --ignore-not-found >/dev/null
kubectl --context "${kctx}" -n default run "${pod}" --image=busybox:1.36 --restart=Never -- \
  sh -c 'echo starting; echo "db password=hunter2 token: s3cr3t-value"; echo "dial postgres://app:pa55w0rd@db:5432/x"; echo ready; sleep 3600' >/dev/null
kubectl --context "${kctx}" -n default wait --for=condition=Ready "pod/${pod}" --timeout=120s >/dev/null

echo "--- tools the real cluster agent offers"
tools=""
for _ in $(seq 1 30); do
  tools="$(api "${hub}/api/v1/agents/${agent}/tools" 2>/dev/null || true)"
  jq -e '.tools | map(.name) | index("get_logs")' <<<"${tools}" >/dev/null 2>&1 && break
  sleep 2
done
jq -r '.tools[] | "\(.name) read_only=\(.read_only)"' <<<"${tools}" || fail "no tools listed: ${tools}"
for t in get_cluster_info get_resources get_events get_logs; do
  jq -e --arg t "$t" '.tools | map(.name) | index($t)' <<<"${tools}" >/dev/null || fail "tool ${t} missing"
done

echo "--- get_cluster_info"
info="$(call get_cluster_info '{}')"
jq -e '.untrusted == true and .is_error == false and .result.kubernetes.nodes >= 1' <<<"${info}" >/dev/null || fail "cluster info: ${info}"
jq -c '.result.kubernetes' <<<"${info}"

echo "--- get_resources (the logger pod, from the watch cache)"
res=""
for _ in $(seq 1 15); do
  res="$(call get_resources '{"kind": "Pod", "namespace": "default", "name": "bp-e2e"}')"
  jq -e '.result.items | map(.name) | index("bp-e2e-logger")' <<<"${res}" >/dev/null && break
  sleep 2
done
jq -e '.result.items | map(.name) | index("bp-e2e-logger")' <<<"${res}" >/dev/null || fail "pod not found: ${res}"

echo "--- get_events"
ev="$(call get_events '{"namespace": "default", "name": "bp-e2e-logger"}')"
jq -e '.is_error == false and (.result.events | length) >= 1' <<<"${ev}" >/dev/null || fail "events: ${ev}"
jq -r '.result.events[] | "\(.type) \(.reason): \(.message)"' <<<"${ev}" | head -3

echo "--- get_logs (redacted on the agent)"
logs="$(call get_logs '{"namespace": "default", "pod": "bp-e2e-logger"}')"
jq -r '.result.lines[]' <<<"${logs}"
jq -e '.result.lines | index("ready")' <<<"${logs}" >/dev/null || fail "log lines missing: ${logs}"
for secret in hunter2 s3cr3t-value pa55w0rd; do
  grep -q "${secret}" <<<"${logs}" && fail "secret ${secret} left the cluster"
done
jq -e '.result.redacted >= 2' <<<"${logs}" >/dev/null || fail "redaction not reported: ${logs}"

echo "--- tool policy: switch get_logs off for the site, then back on"
api -X PUT -d '{"disabled_tools": ["get_logs"]}' "${site_policy}" | jq -c '{policy: .policy.scope, version}'
gone=""
for _ in $(seq 1 30); do
  if ! api "${hub}/api/v1/agents/${agent}/tools" | jq -e '.tools | map(.name) | index("get_logs")' >/dev/null; then gone=1; break; fi
  sleep 1
done
[ -n "${gone}" ] || fail "get_logs still offered after the policy disabled it"
off="$(call get_logs '{"namespace": "default", "pod": "bp-e2e-logger"}')"
jq -e '.is_error == true' <<<"${off}" >/dev/null || fail "a disabled tool answered: ${off}"
api "${hub}/api/v1/agents/${agent}/tool-policy" | jq -c '{source, version, write_locked}'
api -X DELETE "${site_policy}" >/dev/null
back=""
for _ in $(seq 1 30); do
  if api "${hub}/api/v1/agents/${agent}/tools" | jq -e '.tools | map(.name) | index("get_logs")' >/dev/null; then back=1; break; fi
  sleep 1
done
[ -n "${back}" ] || fail "get_logs not offered again after the policy was cleared"

echo "--- audit"
site="$(cut -d/ -f2 <<<"${agent}")"
audit="$(api "${hub}/api/v1/audit/tool-calls?site=${site}&limit=50")"
jq -r '.calls[] | "\(.caller) \(.tool) \(.outcome) \(.duration_ms)ms"' <<<"${audit}" | head -8
jq -e '[.calls[] | select(.tool == "get_logs" and .outcome == "ok")] | length >= 1' <<<"${audit}" >/dev/null || fail "get_logs call not audited"
jq -e '[.calls[] | select(.tool == "get_logs" and .outcome == "tool_error")] | length >= 1' <<<"${audit}" >/dev/null || fail "refused call not audited"

echo "e2e-mcp: ok"
