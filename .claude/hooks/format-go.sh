#!/usr/bin/env bash
# PostToolUse (Edit|Write): format the Go file Claude just changed, using the repo's
# formatter config (gofumpt + goimports via golangci-lint). Never blocks.
set -uo pipefail

file="$(jq -r '.tool_response.filePath // .tool_input.file_path // empty' 2>/dev/null)"
[[ -n "$file" && "$file" == *.go && -f "$file" ]] || exit 0

cd "${CLAUDE_PROJECT_DIR:-$(dirname "$0")/../..}" || exit 0
if command -v golangci-lint >/dev/null 2>&1; then
  golangci-lint fmt "$file" >/dev/null 2>&1 || gofmt -w "$file" >/dev/null 2>&1
else
  gofmt -w "$file" >/dev/null 2>&1
fi
exit 0
