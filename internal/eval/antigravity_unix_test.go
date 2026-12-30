//go:build darwin || linux

package eval

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityEval(t *testing.T) {
	testStreamRunner(t, "antigravity", `if [[ "$1" == --version ]]; then echo 1.6.6; exit; fi
if [[ "$*" == *"--print-timeout 5m"* ]]; then
  [[ " $* " == *" --model gemini-3.8-flash "* ]] || exit 8
else
  [[ "$*" != *--model* ]]
fi
echo "$PWD" > "$HOME/launched"
[[ "$HOME" == "$PWD/.tmp" && "$(<"$HOME/.gemini/antigravity-cli/settings.json")" == '{"modelProvider":"gemini"}' ]]
[[ "$*" == *"--input-format stream-json --output-format stream-json --no-server --mode plan"* && "$*" == *"--effort low"* ]]
IFS= read -r prompt
if IFS= read -r extra; then exit 8; fi
if [[ -f "${0%/*}/block" ]]; then exec /bin/sleep 60; fi
if [[ -f "${0%/*}/unknown" ]]; then echo '{"event":"result","result":{"status":"ERROR","error":"unmapped native error token=fake-credential"}}'; exit 1; fi
if [[ -f "${0%/*}/ordinary" ]]; then echo '{"event":"result","result":{"status":"WAITING","error":"waiting for input"}}'; exit 1; fi
if (echo unexpected > "${0%/*}/outside") 2>/dev/null; then exit 9; fi
echo '{"event":"init","init":{"model":"gemini-3.8-flash"}}'
echo '{"event":"retry"}'
if [[ "$*" == *"--print-timeout 5m"* ]]; then
  [[ ! -e .git && ! -e .agent && ! -e .agents && "$prompt" == *"station"* && "$prompt" != *"acr__example"* && "$*" == *"read_file(*)"* ]]
  echo '{"event":"result","result":{"status":"SUCCESS","response":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}}'
else
  [[ -d .git && "$*" == *"--print-timeout 10m"* && "$prompt" == '{"event":"user","message":{"content":"Find a route."}}' ]]
  if [[ -d .agents ]]; then
    [[ -s .agent/hooks.json && -s AGENTS.md && -x .codex/scripts/acr__example__routes__route/route.sh && -s .codex/skills/acr__example__routes__search/SKILL.md && -s .agents/skills/acr__example__routes__search/SKILL.md ]]
    /usr/bin/grep -Fq '.codex/skills/acr__example__routes__search/SKILL.md' AGENTS.md
    hook=$(python3 -c 'import json; print(json.load(open(".agent/hooks.json"))["acr__example__routes__check"]["Stop"][0]["command"])')
    (cd .agent && echo '{}' | STARTED="$PWD/../hook-answer.txt" /bin/sh -c "$hook" >/dev/null)
    [[ -s agents.yaml && "$(<hook-answer.txt)" == hook ]]
    skill=.agents/skills/acr__example__routes__search/SKILL.md
    if [[ -f "${0%/*}/success" ]]; then skill=.codex/skills/acr__example__routes__search/SKILL.md; fi
    printf '{"event":"step_update","step_update":{"state":"DONE","step_type":"tool","tool_name":"view_file","tool_info":{"parameters":{"AbsolutePath":"%s/%s"},"output":"descriptor"}}}\n' "$PWD" "$skill"
  fi
  echo '{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"agent_response"}}'
  echo '{"event":"result","result":{"status":"SUCCESS","response":"station"}}'
fi
`, "gemini-3.8-flash")
}

func TestAntigravityDefaultModel(t *testing.T) {
	stream := `{"event":"init","init":{}}
{"event":"result","result":{"status":"SUCCESS","response":"station"}}`
	out, err := readAntigravity(strings.NewReader(stream), invocation{role: solve}, nil)
	if err != nil || out.model != "" || out.answer != "station" {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestAntigravityEditorIsNotAnEvalCLI(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "antigravity", "#!/bin/bash\nset -euo pipefail\nif [[ $1 == --help ]]; then echo 'Open the editor'; else echo 1.6.6; fi\n")
	_, err := evalVersion(t.Context(), filepath.Join(dir, "antigravity"), filepath.Join(dir, "template"), "")
	if err == nil || !strings.Contains(err.Error(), "Install agy") {
		t.Fatalf("CLI identity: %v", err)
	}
}
