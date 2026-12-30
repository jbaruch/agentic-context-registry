#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/../../.." && pwd -P)"
acr="${ACR_BIN:-acr}"

emit_status() {
  local message="$1"
  local encoded="$message"
  encoded="${encoded//\\/\\\\}"
  encoded="${encoded//\"/\\\"}"
  encoded="${encoded//$'\b'/\\b}"
  encoded="${encoded//$'\f'/\\f}"
  encoded="${encoded//$'\n'/\\n}"
  encoded="${encoded//$'\r'/\\r}"
  encoded="${encoded//$'\t'/\\t}"

  printf '{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"%s"}}\n' "$encoded"
}

if ! command -v "$acr" >/dev/null 2>&1; then
  emit_status "Session-start status — freshness: ACR could not find $acr; install acr or set ACR_BIN to its executable path."
  exit 0
fi

if output=$("$acr" freshness run --project "$root" "$@" </dev/null 2>&1); then
  if [[ -n "$output" ]]; then
    emit_status "Session-start status — freshness:"$'\n'"$output"
  fi
else
  status=$?
  if [[ -z "$output" ]]; then
    printf -v retry '%q ' "$acr" freshness run --project "$root" "$@"
    output="The update check exited $status without details. Retry with \`${retry% }\`."
  fi
  emit_status "Session-start status — freshness:"$'\n'"$output"
fi

exit 0
