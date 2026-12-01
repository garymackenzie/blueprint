#!/usr/bin/env bash
# Runs `bp-agent inventory` inside real OS container images and checks the
# driver it picks and what it reads (#24). Containers have real os-release,
# rpm and package databases, but no systemd, snapper or btrfs root, so
# rollback is "not possible" here; transactional-update and snapper are
# covered by unit-test fixtures and a manual check on SL Micro.
#
# Usage: scripts/inventory-images.sh     Needs: docker, jq, go.
set -euo pipefail

bin="$(mktemp -d)/bp-agent"
CGO_ENABLED=0 go build -trimpath -o "${bin}" ./cmd/bp-agent

# image | expected driver | expected os-release ID | minimum packages
cases=(
  "registry.suse.com/bci/bci-base:16.0|sles16|sles|50"
  "registry.opensuse.org/opensuse/tumbleweed:latest|sles16|opensuse-tumbleweed|50"
  "docker.io/library/ubuntu:24.04|generic|ubuntu|0"
)

summary="| Image | Driver | Release | Packages | Rollback |
|---|---|---|---|---|"
for c in "${cases[@]}"; do
  IFS='|' read -r image driver id minpkgs <<<"${c}"
  echo "--- ${image}"
  out="$(docker run --rm --network none -v "${bin}:/bp-agent:ro" "${image}" /bp-agent inventory)"
  got_driver="$(jq -r .driver <<<"${out}")"
  got_id="$(jq -r .release.id <<<"${out}")"
  pkgs="$(jq '.packages // [] | length' <<<"${out}")"
  rollback="$(jq -r '.rollback.possible' <<<"${out}")"
  pretty="$(jq -r .release.prettyName <<<"${out}")"
  echo "driver=${got_driver} id=${got_id} packages=${pkgs} rollback=${rollback} (${pretty})"
  jq -c '{kernel: .kernel.release, unavailable}' <<<"${out}"
  [[ "${got_driver}" == "${driver}" ]] || { echo "want driver ${driver}" >&2; exit 1; }
  [[ "${got_id}" == "${id}" ]] || { echo "want release ${id}" >&2; exit 1; }
  (( pkgs >= minpkgs )) || { echo "want at least ${minpkgs} packages" >&2; exit 1; }
  [[ "${rollback}" == "false" ]] || { echo "a container root can't roll back" >&2; exit 1; }
  if (( minpkgs > 0 )); then
    jq -e '.packages[] | select(.name == "rpm") | .versions | length > 0' <<<"${out}" >/dev/null ||
      { echo "rpm itself not among the packages" >&2; exit 1; }
  fi
  summary+="
| \`${image}\` | ${got_driver} | ${pretty} | ${pkgs} | ${rollback} |"
done
echo "${summary}"
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  printf '### OS inventory in real images\n\n%s\n' "${summary}" >>"${GITHUB_STEP_SUMMARY}"
fi
echo "--- inventory checks passed"
