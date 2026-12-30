//go:build darwin || linux

package eval

import "testing"

const fakeCursor = `if [[ "$1" == --version ]]; then echo 2026.12.23-045d656; exit; fi
echo "$PWD" > "$HOME/launched"
[[ "$CURSOR_CONFIG_DIR" == "$HOME/cursor" && "$CURSOR_DATA_DIR" == "$HOME/cursor" ]]
[[ "$*" == *"--workspace $PWD"* && "$*" == *"--sandbox enabled"* ]]
prompt=$(/bin/cat)
if [[ -f "${0%/*}/block" ]]; then exec /bin/sleep 60; fi
if [[ -f "${0%/*}/unknown" ]]; then echo "unmapped native error Authorization: Bearer fake-credential" >&2; exit 1; fi
if [[ -f "${0%/*}/ordinary" ]]; then echo '{"type":"result","subtype":"error_max_turns","result":"turn limit"}'; exit 1; fi
if (echo unexpected > "${0%/*}/outside") 2>/dev/null; then exit 9; fi
echo '{"type":"system","subtype":"init","model":"gpt-5"}'
if [[ "$*" == *"--mode ask"* ]]; then
  [[ "$PWD" == "${HOME%/.tmp}/evidence" && "$(/bin/cat evidence.txt)" == "$prompt" && "$prompt" == *"station"* && "$prompt" != *"acr__example"* ]]
  [[ "$(/bin/ls -A)" == evidence.txt ]]
  echo '{"type":"result","subtype":"success","result":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}'
else
  [[ "$prompt" == "Find a route." && -d .git && ! -e evals ]]
  if [[ -d .cursor ]]; then
    [[ -s .cursor/hooks.json && -s .cursor/skills/acr__example__routes__search/SKILL.md ]]
    echo '{"type":"tool_call","subtype":"completed","tool_call":{"readToolCall":{"args":{"path":".cursor/skills/acr__example__routes__search/SKILL.md"},"result":{"success":{}}}}}'
  fi
  echo '{"type":"result","subtype":"success","result":"station"}'
fi
`

func TestCursorEval(t *testing.T) {
	testStreamRunner(t, "cursor", fakeCursor, "gpt-5")
}
