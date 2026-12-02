#!/usr/bin/env bash
# Agent footprint soak (#28, CLAUDE.md invariant 9, docs/footprint.md): runs
# one agent mode connected to a hub, samples it every SAMPLE for WARMUP +
# DURATION, then checks the samples with test/soak/soakreport:
#   - RSS ≤ 50 MiB and CPU ≤ 50 millicores over any 5-minute window, after the
#     warm-up; no leak, no restart, no cgroup limit hit (throttling, memory.high)
#   - disk writes plus log bytes ≤ 10 MiB/hour (the SD-card budget)
# and that the agent is still connected and in sync with the hub at the end.
#
# Usage: scripts/soak-agent.sh node|cluster
#
# Settings (environment):
#   DURATION=1h WARMUP=10m SAMPLE=30s   steady-state length, warm-up, sample interval
#   REPORT_DIR=soak-report              samples CSV, JSON and Markdown report, logs
#   ARCH=$(uname -m) PI_FACTOR=3        report label; Pi CPU estimate (0 on a Pi, #107)
#   HUB_URL, TUNNEL_URL, HUB_TOKEN      an existing hub; HUB_TOKEN is an API token that may
#                                       create registration tokens. Empty HUB_URL: a lab hub
#                                       runs here (bin/ from `make build`, needs BP_DATABASE_URL)
#   node:    installs bin/<os>-<arch>/bp-agent and deploy/systemd/ units as root
#            (sudo, systemd, cgroup v2) and stops and removes them afterwards
#   cluster: empty KUBE_CONTEXT: a k3d cluster bp-soak (docker, k3d, helm, kubectl) with
#            PODS=100 pause pods, a tenth of them restarted every CHURN_EVERY=5m;
#            KUBE_CONTEXT set (K3s on the Pi, #107): that cluster, with IMAGE
#            (repository:tag) pullable there
set -euo pipefail

mode="${1:-}"
[[ "${mode}" == node || "${mode}" == cluster ]] || { echo "usage: $0 node|cluster" >&2; exit 2; }

secs() { # 90s, 10m, 1h → seconds
  local v="$1"
  case "${v}" in
    *h) echo $(( ${v%h} * 3600 )) ;; *m) echo $(( ${v%m} * 60 )) ;; *s) echo "${v%s}" ;; *) echo "${v}" ;;
  esac
}
duration="$(secs "${DURATION:-1h}")" warmup="$(secs "${WARMUP:-10m}")" sample="$(secs "${SAMPLE:-30s}")"
churn_every="$(secs "${CHURN_EVERY:-5m}")" pods="${PODS:-100}"
arch="${ARCH:-$(uname -m)}" pi_factor="${PI_FACTOR:-3}"
report="$(mkdir -p "${REPORT_DIR:-soak-report}" && cd "${REPORT_DIR:-soak-report}" && pwd)"
bin="${BIN:-bin/$(go env GOOS 2>/dev/null || echo linux)-$(go env GOARCH 2>/dev/null || echo amd64)}"
site="soak-${mode}-$(date +%s)"
fleet="soak"
csv="${report}/samples-${mode}.csv"
k3d_cluster="bp-soak"
ns="blueprint-system"
pids=()

cleanup() {
  set +e
  for p in "${pids[@]}"; do kill "${p}" 2>/dev/null; done
  if [[ "${mode}" == node && -n "${installed:-}" ]]; then
    sudo journalctl -u bp-agent-node -u 'bp-agent-priv@*' --since "@${began}" -o short-iso >"${report}/agent-${mode}.log" 2>/dev/null
    sudo systemctl disable --now bp-agent-node.service bp-agent-priv.socket >/dev/null 2>&1
    sudo rm -f /etc/systemd/system/bp-agent-node.service /etc/systemd/system/bp-agent-priv.socket \
      /etc/systemd/system/bp-agent-priv@.service /etc/blueprint/agent.env /usr/local/bin/bp-agent
    sudo systemctl daemon-reload
  fi
  if [[ "${mode}" == cluster && -n "${installed:-}" ]]; then
    kc -n "${ns}" logs deploy/bp-agent-blueprint-agent --since-time="${began_rfc}" >"${report}/agent-${mode}.log" 2>/dev/null
    if [[ -n "${KUBE_CONTEXT:-}" ]]; then
      helm uninstall bp-agent --kube-context "${ctx}" --namespace "${ns}" >/dev/null 2>&1
      kc delete namespace soak-load --wait=false >/dev/null 2>&1
    else
      k3d cluster delete "${k3d_cluster}" >/dev/null 2>&1
    fi
  fi
  wait 2>/dev/null
}
trap cleanup EXIT

# --- the hub -------------------------------------------------------------
hub_url="${HUB_URL:-}" tunnel_url="${TUNNEL_URL:-}" token="${HUB_TOKEN:-}"
api_url="${hub_url}" # how this host reaches the hub (the agent may use another name)
if [[ -z "${hub_url}" ]]; then
  : "${BP_DATABASE_URL:?set BP_DATABASE_URL (a Postgres the lab hub may use), or HUB_URL for an existing hub}"
  token="soak-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  BP_HTTP_ADDR=0.0.0.0:28080 BP_DEV_API_TOKEN="${token}" BP_CA_MODE=lab BP_CA_DIR="${report}/hub-ca" BP_AUTO_APPROVE=true \
    BP_TUNNEL_ADDR=0.0.0.0:28443 BP_TUNNEL_HOSTNAMES=hub,127.0.0.1 BP_LOG_LEVEL=warn \
    "${bin}/bp-hub" >"${report}/hub-${mode}.log" 2>&1 &
  pids+=($!)
  hub_url="http://127.0.0.1:28080" tunnel_url="wss://127.0.0.1:28443/v1/tunnel"
  api_url="${hub_url}"
  for _ in $(seq 1 100); do curl -fsS "${hub_url}/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
  curl -fsS "${hub_url}/readyz" >/dev/null || { echo "lab hub did not start" >&2; cat "${report}/hub-${mode}.log" >&2; exit 1; }
fi
: "${token:?set HUB_TOKEN for an existing hub}"
api() { curl -fsS -H "Authorization: Bearer ${token}" "$@"; }
reg_token="$(api -H 'Content-Type: application/json' -d "{\"fleet\":\"${fleet}\",\"site\":\"${site}\",\"description\":\"soak\",\"expires_in\":\"1h\"}" \
  "${api_url}/api/v1/registration-tokens" | sed -nE 's/.*"token":"(bpr_[^"]+)".*/\1/p')"
[[ -n "${reg_token}" ]] || { echo "could not create a registration token" >&2; exit 1; }

# --- the agent -----------------------------------------------------------
kc() { kubectl --context "${ctx}" "$@"; }

setup_node() {
  echo "--- installing the node agent (systemd units from deploy/systemd)"
  sudo install -m 0755 "${bin}/bp-agent" /usr/local/bin/bp-agent
  sudo systemd-sysusers "${PWD}/deploy/systemd/bp-agent.sysusers.conf" # older systemd wants an absolute path
  sudo install -m 0644 deploy/systemd/bp-agent-node.service deploy/systemd/bp-agent-priv.socket \
    deploy/systemd/bp-agent-priv@.service /etc/systemd/system/
  sudo install -d -m 0755 /etc/blueprint
  printf 'BP_HUB_URL=%s\nBP_TUNNEL_URL=%s\nBP_REGISTRATION_TOKEN=%s\nBP_ALLOW_INSECURE_HUB=true\n' \
    "${hub_url}" "${tunnel_url}" "${reg_token}" | sudo install -m 0600 /dev/stdin /etc/blueprint/agent.env
  installed=1
  sudo systemctl daemon-reload
  sudo systemctl enable --now bp-agent-priv.socket bp-agent-node.service >/dev/null
  for _ in $(seq 1 120); do
    sudo journalctl -u bp-agent-node --since "@${began}" -o cat | grep -q '"msg":"tunnel connected"' && return 0
    sleep 1
  done
  echo "node agent never connected" >&2; sudo journalctl -u bp-agent-node --since "@${began}" -o cat | tail -30 >&2; exit 1
}

setup_cluster() {
  local image="${IMAGE:-}" alias_args=() cluster_name
  if [[ -z "${KUBE_CONTEXT:-}" ]]; then
    ctx="k3d-${k3d_cluster}" cluster_name="${k3d_cluster}"
    echo "--- creating a 3-node K3s cluster (k3d)"
    k3d cluster create "${k3d_cluster}" --agents 2 --no-lb --wait --timeout 300s --k3s-arg "--disable=traefik@server:0" >/dev/null
    installed=1
    docker build -q --build-arg BINARY=bp-agent -t bp-agent:soak . >/dev/null
    k3d image import bp-agent:soak --cluster "${k3d_cluster}" >/dev/null
    image="bp-agent:soak"
    if [[ -z "${HUB_URL:-}" ]]; then # the lab hub runs on this host: reach it through the k3d network's gateway
      local gw
      gw="$(docker network inspect "k3d-${k3d_cluster}" -f '{{(index .IPAM.Config 0).Gateway}}')"
      hub_url="http://hub:28080" tunnel_url="wss://hub:28443/v1/tunnel"
      alias_args=(--set "hostAliases[0].ip=${gw}" --set "hostAliases[0].hostnames[0]=hub")
    fi
  else
    ctx="${KUBE_CONTEXT}" cluster_name="${KUBE_CONTEXT}"
    : "${image:?set IMAGE (repository:tag) for an existing cluster}"
    installed=1
  fi
  echo "--- ${pods} pods, a tenth restarted every ${churn_every}s"
  kc create namespace soak-load --dry-run=client -o yaml | kc apply -f - >/dev/null
  kc -n soak-load create deployment steady --image=registry.k8s.io/pause:3.10 --replicas=$(( pods - pods / 10 )) \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
  kc -n soak-load create deployment churn --image=registry.k8s.io/pause:3.10 --replicas=$(( pods / 10 )) \
    --dry-run=client -o yaml | kc apply -f - >/dev/null
  kc -n soak-load rollout status deploy/steady --timeout=600s >/dev/null
  echo "--- installing the cluster agent"
  helm upgrade --install bp-agent deploy/helm/agent --kube-context "${ctx}" --namespace "${ns}" --create-namespace \
    --set image.repository="${image%:*}" --set image.tag="${image##*:}" --set image.pullPolicy=IfNotPresent \
    --set identity.fleet="${fleet}" --set identity.site="${site}" --set identity.cluster="${cluster_name}" \
    --set hubURL="${hub_url}" --set tunnelURL="${tunnel_url}" --set registration.token="${reg_token}" \
    --set registration.allowInsecureHub=true "${alias_args[@]}" --wait --timeout 300s >/dev/null
  for _ in $(seq 1 180); do
    kc -n "${ns}" logs deploy/bp-agent-blueprint-agent 2>/dev/null | grep -q '"msg":"tunnel connected"' && break
    sleep 1
  done
  kc -n "${ns}" logs deploy/bp-agent-blueprint-agent | grep -q '"msg":"tunnel connected"' || {
    echo "cluster agent never connected" >&2; kc -n "${ns}" logs deploy/bp-agent-blueprint-agent --tail=30 >&2; exit 1
  }
  ( # churn: what a live cluster does
    i=0
    while sleep "${churn_every}"; do
      i=$((i + 1))
      kc -n soak-load rollout restart deploy/churn >/dev/null 2>&1
      kc -n soak-load create configmap soak --from-literal=round="${i}" --dry-run=client -o yaml | kc apply -f - >/dev/null 2>&1
    done
  ) &
  pids+=($!)
}

# agent_pid prints the agent's PID (empty while it is restarting).
agent_pid() {
  if [[ "${mode}" == node ]]; then
    local p
    p="$(systemctl show -p MainPID --value bp-agent-node.service || true)"
    if [[ -n "${p}" && "${p}" != 0 ]]; then echo "${p}"; fi
  else
    pgrep -f '^/usr/local/bin/app cluster' | head -1 || true
  fi
}

# cg prints the agent's cgroup directory.
cg() { echo "/sys/fs/cgroup$(sudo cat "/proc/$1/cgroup" | sed -n 's/^0:://p')"; }
# stat_field prints the value of key $2 in the "key value" file $1, 0 if absent.
stat_field() {
  if sudo test -r "$1"; then sudo awk -v k="$2" '$1==k {print $2; f=1} END {if (!f) print 0}' "$1"; else echo 0; fi
}
# io_wbytes prints the bytes the cgroup $1 wrote to every device.
io_wbytes() {
  if sudo test -r "$1/io.stat"; then
    sudo awk '{for (i = 2; i <= NF; i++) if ($i ~ /^wbytes=/) {sub(/wbytes=/, "", $i); n += $i}} END {print n + 0}' "$1/io.stat"
  else echo 0; fi
}

log_bytes() {
  if [[ "${mode}" == node ]]; then
    sudo journalctl -u bp-agent-node -u 'bp-agent-priv@*' --since "@${began}" -o cat | wc -c
  else
    kc -n "${ns}" logs deploy/bp-agent-blueprint-agent --since-time="${began_rfc}" 2>/dev/null | wc -c
  fi
}

# sample prints one CSV row: the agent's RSS, CPU (node: plus its privileged
# helper's), disk writes, log bytes and cgroup limit counters.
sample() {
  local pid dir cpu helper
  pid="$(agent_pid)"
  [[ -n "${pid}" ]] || return 0
  dir="$(cg "${pid}")" || return 0
  cpu="$(stat_field "${dir}/cpu.stat" usage_usec)"
  if [[ "${mode}" == node ]]; then
    helper='/sys/fs/cgroup/system.slice/system-bp\x2dagent\x2dpriv.slice'
    [[ -d "${helper}" ]] && cpu=$(( cpu + $(stat_field "${helper}/cpu.stat" usage_usec) ))
  fi
  printf '%d,%d,%d,%d,%d,%d,%d,%d,%d,%d\n' "$(( $(date +%s) - began ))" "${pid}" \
    "$(sudo awk '/^VmRSS:/ {print $2}' "/proc/${pid}/status")" "${cpu}" \
    "$(stat_field "/proc/${pid}/io" write_bytes:)" "$(io_wbytes "${dir}")" "$(log_bytes)" \
    "$(stat_field "${dir}/cpu.stat" throttled_usec)" "$(stat_field "${dir}/memory.events" high)" \
    "$(( $(stat_field "${dir}/memory.events" max) + $(stat_field "${dir}/memory.events" oom_kill) ))"
}

began="$(date +%s)" began_rfc="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
"setup_${mode}"
began="$(date +%s)" began_rfc="$(date -u +%Y-%m-%dT%H:%M:%SZ)" # the soak starts once connected
echo "--- soaking the ${mode} agent: ${warmup}s warm-up + ${duration}s, a sample every ${sample}s"
echo "t_s,pid,rss_kib,cpu_usec,write_bytes_proc,write_bytes_cgroup,log_bytes,throttled_usec,mem_high,mem_max" >"${csv}"
end=$(( began + warmup + duration ))
while (( $(date +%s) < end )); do
  sample >>"${csv}" || true # the agent may be between processes
  sleep "${sample}"
done
sample >>"${csv}" || true

echo "--- is the agent still connected and in sync?"
synced=0
site_json="$(api "${api_url%/}/api/v1/sites/${fleet}/${site}" || true)"
if command -v jq >/dev/null && [[ -n "${site_json}" ]]; then
  jq -e '.agent_list | length > 0 and all(.status == "online" and (.syncing | not))' <<<"${site_json}" >/dev/null && synced=1
else
  grep -q '"status":"online"' <<<"${site_json}" && ! grep -q '"syncing":true' <<<"${site_json}" && synced=1
fi
printf '%s\n' "${site_json}" >"${report}/site-${mode}.json"

rc=0
host="$(uname -sr), $(nproc) CPUs"
soakreport=(go run ./test/soak/soakreport)
[[ -n "${SOAKREPORT:-}" ]] && soakreport=("${SOAKREPORT}")
"${soakreport[@]}" -samples "${csv}" -mode "${mode}" -arch "${arch}" -host "${host}" \
  -out "${report}" -warmup "${warmup}s" -pi-factor "${pi_factor}" || rc=$?
if (( synced == 0 )); then
  echo "the agent is not online and in sync with the hub at the end (see ${report}/site-${mode}.json)" >&2
  echo -e "\n**Failure:** the agent was not online and in sync with the hub at the end." >>"${report}/soak-${mode}-${arch}.md"
  rc=1
fi
if [[ -n "${GITHUB_STEP_SUMMARY:-}" && -f "${report}/soak-${mode}-${arch}.md" ]]; then
  cat "${report}/soak-${mode}-${arch}.md" >>"${GITHUB_STEP_SUMMARY}"
fi
exit "${rc}"
