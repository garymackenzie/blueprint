#!/usr/bin/env bash
# Runs `bp-agent inventory` and the privileged helper (`bp-agent priv`)
# inside real OS container images and checks the driver it picks, what it
# reads and that the helper redacts (#24, #73); then verifies the systemd
# units. Containers have real os-release,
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
  # The privileged helper (ADR-0013), as root: a k3s token must come back
  # only as a salted fingerprint.
  priv="$(docker run --rm --network none -v "${bin}:/bp-agent:ro" -e STATE_DIRECTORY=/tmp "${image}" sh -c \
    'mkdir -p /etc/rancher/k3s && printf "token: K10ci-secret\nnode-label: [ci]\n" > /etc/rancher/k3s/config.yaml &&
     chmod 600 /etc/rancher/k3s/config.yaml && BP_MANAGED_PATHS=/etc/rancher/k3s/config.yaml /bp-agent priv')"
  if grep -q K10ci-secret <<<"${priv}"; then echo "the helper leaked the k3s token" >&2; exit 1; fi
  jq -e '.version == 1 and (.configs.k3s.config.token | test("^\\[redacted hmac:[0-9a-f]{16}\\]$"))
    and .configs.k3s.config["node-label"] == ["ci"] and (.managedFiles[0].hmac | length == 32) and (.managedFiles[0].sha256 == null) and (.managedFiles[0].size == null)' <<<"${priv}" >/dev/null ||
    { echo "unexpected helper report: ${priv}" >&2; exit 1; }
  echo "helper: token $(jq -r .configs.k3s.config.token <<<"${priv}")"
  summary+="
| \`${image}\` | ${got_driver} | ${pretty} | ${pkgs} | ${rollback} |"
done

echo "--- systemd units"
units="$(mktemp -d)"
for f in deploy/systemd/*.service deploy/systemd/*.socket; do
  sed 's#/usr/local/bin/bp-agent#/bin/true#' "${f}" >"${units}/$(basename "${f}")"
done
(cd "${units}" && systemd-analyze verify --man=no ./*.service ./*.socket)
echo "${summary}"
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  printf '### OS inventory in real images\n\n%s\n' "${summary}" >>"${GITHUB_STEP_SUMMARY}"
fi
echo "--- inventory checks passed"
