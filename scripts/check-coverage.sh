#!/usr/bin/env bash
# Runs the test suite with coverage and enforces scripts/coverage-thresholds.txt.
#
# Packages marked "db" in the thresholds file are only covered properly by their
# Postgres integration tests. When BP_TEST_DATABASE_URL is set (CI always sets it)
# the suite runs with -tags integration and every threshold is enforced; without
# it, "db" packages are reported but not enforced. Packages marked "nats" also
# need BP_TEST_NATS_URL (a NATS server with JetStream; CI always sets it).
set -euo pipefail

module="$(go list -m)"
thresholds="$(dirname "$0")/coverage-thresholds.txt"
out="$(mktemp)"
trap 'rm -f -- "$out"' EXIT

tags=()
with_db=0
if [[ -n "${BP_TEST_DATABASE_URL:-}" ]]; then
  tags=(-tags integration)
  with_db=1
else
  echo "note: BP_TEST_DATABASE_URL not set; Postgres-backed packages (marked db) are not enforced"
fi

# ${tags[@]+...} keeps bash < 4.4 (macOS) happy with an empty array under set -u.
go test -race -covermode=atomic -cover ${tags[@]+"${tags[@]}"} ./... | tee "$out"

default_min="$(awk '$1=="*"{print $2}' "$thresholds")"
fail=0

# Packages with tests: compare coverage with their threshold (or the default).
while read -r status pkg rest; do
  [[ "$status" == "ok" ]] || continue
  pct="$(grep -oE 'coverage: [0-9.]+%' <<<"$rest" | grep -oE '[0-9.]+' || true)"
  [[ -n "$pct" ]] || continue
  rel="${pkg#"$module"/}"
  case "$rel" in cmd/* | test/*) continue ;; esac
  min="$(awk -v p="$rel" '$1==p{print $2}' "$thresholds")"
  min="${min:-$default_min}"
  marker="$(awk -v p="$rel" '$1==p{print $3}' "$thresholds")"
  if [[ "$marker" == "db" && "$with_db" == 0 ]]; then
    echo "skip coverage: $rel ${pct}% (needs Postgres; min ${min}% enforced in CI)"
    continue
  fi
  if [[ "$marker" == "nats" && ( "$with_db" == 0 || -z "${BP_TEST_NATS_URL:-}" ) ]]; then
    echo "skip coverage: $rel ${pct}% (needs NATS and the integration tag; min ${min}% enforced in CI)"
    continue
  fi
  if awk -v a="$pct" -v b="$min" 'BEGIN{exit !(a+0 < b+0)}'; then
    echo "FAIL coverage: $rel ${pct}% < ${min}%"
    fail=1
  fi
done < <(grep -E '^ok ' "$out")

# Enforced packages that exist and contain code but have no tests at all.
while read -r rel min _; do
  [[ -z "${rel:-}" || "$rel" == \#* || "$rel" == "*" ]] && continue
  compgen -G "$rel/*.go" >/dev/null || continue
  compgen -G "$rel/*_test.go" >/dev/null && continue
  if cat "$rel"/*.go | grep -qvE '^\s*(//.*)?$|^package '; then
    echo "FAIL coverage: $rel has code but no tests (min ${min}%)"
    fail=1
  fi
done < "$thresholds"

exit "$fail"
