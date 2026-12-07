#!/usr/bin/env bash
# Seeded drift scenarios (#37, ADR-0028) on a running dev fleet (make dev-fleet):
#
#   scripts/drift-scenarios.sh clean-check          push the baseline; every site reports
#                                                   only the expected unknowns
#   scripts/drift-scenarios.sh run [ID...] [--all]  inject, detect, revert, clean again
#   scripts/drift-scenarios.sh inject ID [--site S]
#   scripts/drift-scenarios.sh revert ID --site S
#   scripts/drift-scenarios.sh list
#   scripts/drift-scenarios.sh baseline             push examples/desired/dev-fleet
#
# Wraps `bp desired push` and `bp-sim scenario` (built into ./bin). The real
# sites are the k3d clusters bp-dev-N (REAL overrides the count).
set -euo pipefail

HUB="${HUB:-http://localhost:8080}"
TOKEN="${TOKEN:-dev-token}"
SIM="${SIM:-http://localhost:9091}"
K3D="${K3D:-k3d}"
TIMEOUT="${TIMEOUT:-3m}"
baseline_dir="examples/desired/dev-fleet"

if [[ -z "${REAL:-}" ]]; then
  REAL=0
  if command -v "${K3D}" >/dev/null 2>&1; then
    REAL="$("${K3D}" cluster list -o json 2>/dev/null | grep -o '"name":"bp-dev-[0-9]*"' | wc -l | tr -d ' ')"
  fi
fi

go build -o bin/ ./cmd/bp ./cmd/bp-sim

# baseline pushes the dev fleet's baseline as a new revision, from a copy
# (bp writes a revision marker next to the files it pushed).
baseline() {
  local tmp out
  tmp="$(mktemp -d)"
  trap 'rm -rf -- "${tmp}"' RETURN
  cp -R "${baseline_dir}/." "${tmp}"
  if out="$(bin/bp --hub "${HUB}" --token "${TOKEN}" desired push "${tmp}" -m "dev fleet baseline (drift scenarios, #37)" 2>&1)"; then
    echo "${out}" | tail -1
  elif grep -q "nothing to push" <<<"${out}"; then
    echo "baseline already the head revision"
  else
    echo "${out}" >&2
    return 1
  fi
}

scenario() {
  bin/bp-sim scenario "$@" --hub-url "${HUB}" --token "${TOKEN}" --sim-url "${SIM}" --real "${REAL}" --timeout "${TIMEOUT}"
}

cmd="${1:-}"
shift || true
case "${cmd}" in
  baseline) baseline ;;
  clean-check) baseline && scenario clean-check ;;
  run | inject | revert | list) scenario "${cmd}" "$@" ;;
  *) echo "usage: $0 clean-check|run|inject|revert|list|baseline [ID...] [--site S] [--all]" >&2; exit 2 ;;
esac
