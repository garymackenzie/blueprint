#!/usr/bin/env bash
# Stop hook: if Go code or module files changed (uncommitted, or committed on this branch
# but not on origin/main), run `make check-fast`. On failure, block Claude from finishing
# (exit 2) and hand back the failing output so it fixes the problem first.
set -uo pipefail

input="$(cat)"
# Don't loop forever: if we've already blocked once this stop cycle, let it go.
if [[ "$(jq -r '.stop_hook_active // false' <<<"$input" 2>/dev/null)" == "true" ]]; then
  exit 0
fi

cd "${CLAUDE_PROJECT_DIR:-$(dirname "$0")/../..}" || exit 0

changed="$( { git status --porcelain 2>/dev/null | awk '{print $NF}'; \
              git diff --name-only origin/main...HEAD 2>/dev/null; } \
            | grep -E '(\.go|go\.mod|go\.sum|\.golangci\.yml|Makefile)$' || true)"
[[ -n "$changed" ]] || exit 0

if ! out="$(make check-fast 2>&1)"; then
  {
    echo "make check-fast failed. Fix these before finishing (don't disable linters or skip tests):"
    echo
    tail -n 60 <<<"$out"
  } >&2
  exit 2
fi
exit 0
