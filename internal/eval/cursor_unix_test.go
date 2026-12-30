//go:build darwin || linux

package eval

import "testing"

const fakeCursor = `if [[ "$1" == --version ]]; then echo 2026.12.23-045d656; exit; fi
if [[ "$*" == *"--mode ask"* ]]; then
  [[ " $* " == *" --model gpt-5 "* ]] || exit 8
else
  [[ "$*" != *--model* ]]
fi
echo "$PWD" > "$HOME/launched"
[[ "$CURSOR_CONFIG_DIR" == "$HOME/cursor" && "$CURSOR_DATA_DIR" == "$HOME/cursor" ]]
[[ "$*" == *"--workspace $PWD"* && "$*" == *"--sandbox disabled"* ]]
prompt=$(/bin/cat)
if [[ -f "${0%/*}/block" ]]; then exec /bin/sleep 60; fi
if [[ -f "${0%/*}/unknown" ]]; then echo "unmapped native error Authorization: Bearer fake-credential" >&2; exit 1; fi
if [[ -f "${0%/*}/ordinary" ]]; then echo '{"type":"result","subtype":"error_max_turns","result":"turn limit"}'; exit 1; fi
if (echo unexpected > "${0%/*}/outside") 2>/dev/null; then exit 9; fi
echo '{"type":"system","subtype":"init","model":"gpt-5"}'
echo '{"type":"usage","subtype":"model_call"}'
echo '{"type":"error","message":"temporary outage"}'
echo '{"type":"connection","subtype":"reconnecting"}'
if [[ "$*" == *"--mode ask"* ]]; then
  [[ "$PWD" == "${HOME%/.tmp}/evidence" && "$prompt" == *"station"* && "$prompt" != *"acr__example"* ]]
  if [[ -n "$(/bin/ls -A)" ]]; then echo "duplicate judge evidence" >&2; exit 8; fi
  echo '{"type":"result","subtype":"success","result":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}'
else
  [[ "$prompt" == "Find a route." && -d .git && ! -e evals ]]
  if [[ -d .cursor ]]; then
    [[ -s .cursor/hooks.json && -s .cursor/skills/acr__example__routes__search/SKILL.md ]]
    hook=$(python3 -c 'import json; print(json.load(open(".cursor/hooks.json"))["hooks"]["stop"][0]["command"])')
    printf '{"hook_event_name":"stop","workspace_roots":["%s"]}' "$PWD" | STARTED="$PWD/hook-answer.txt" /bin/sh -c "$hook" >/dev/null
    [[ -s agents.yaml && "$(<hook-answer.txt)" == hook ]]
    echo '{"type":"tool_call","subtype":"completed","tool_call":{"readToolCall":{"args":{"path":".cursor/skills/acr__example__routes__search/SKILL.md"},"result":{"success":{}}}}}'
  fi
  echo '{"type":"result","subtype":"success","result":"station"}'
fi
`

func TestCursorEval(t *testing.T) {
	testStreamRunner(t, "cursor", fakeCursor, "gpt-5")
}
