#!/usr/bin/env bash
# Runs the firmware collector against DMTF's Redfish Mockup Server (#25,
# ADR-0017): clones the server at a pinned tag, serves its bundled
# public-rackmount1 mockup over TLS on 127.0.0.1 and runs the
# integration-tagged test in internal/agent/fwinv against it.
#
# Usage: scripts/redfish-mockup.sh     Needs: git, python3 (venv), openssl, go.
set -euo pipefail

version="${REDFISH_MOCKUP_VERSION:-1.3.0}"
port="${REDFISH_MOCKUP_PORT:-18443}"
work="$(mktemp -d)"
cleanup() {
  if [[ -n "${server_pid:-}" ]]; then kill "${server_pid}" 2>/dev/null || true; fi
  rm -rf "${work}"
}
trap cleanup EXIT

git -c advice.detachedHead=false clone --quiet --depth 1 --branch "${version}" https://github.com/DMTF/Redfish-Mockup-Server "${work}/server"
python3 -m venv "${work}/venv"
"${work}/venv/bin/pip" install --quiet --disable-pip-version-check requests==2.34.2 grequests==0.7.0 multipart==2.0.2
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=bmc \
  -keyout "${work}/key.pem" -out "${work}/cert.pem" 2>/dev/null

(cd "${work}/server" && exec "${work}/venv/bin/python" redfishMockupServer.py -H 127.0.0.1 -p "${port}" \
  -S -s --cert "${work}/cert.pem" --key "${work}/key.pem" -D public-rackmount1) >"${work}/server.log" 2>&1 &
server_pid=$!

for _ in $(seq 1 30); do
  if curl -fsk "https://127.0.0.1:${port}/redfish/v1" >/dev/null; then break; fi
  sleep 1
done
curl -fsk "https://127.0.0.1:${port}/redfish/v1" >/dev/null || { cat "${work}/server.log"; exit 1; }

BP_REDFISH_MOCKUP_URL="https://127.0.0.1:${port}" go test -race -tags integration -count=1 \
  -run 'TestDMTFMockupServer' -v ./internal/agent/fwinv/
