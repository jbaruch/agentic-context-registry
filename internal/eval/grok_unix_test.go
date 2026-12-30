//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestGrokEval(t *testing.T) {
	source := checkout(t, "a")
	addHiddenHelper(t, source)
	commitFixture(t, source)
	bin := t.TempDir()
	name, prepare, _ := native("grok")
	write(t, bin, "sentinel", "original")
	write(t, bin, name, `#!/bin/bash
set -euo pipefail
echo "$*" >> "$HOME/launch"
if [[ "$1" == --version ]]; then echo 'grok 1.0.122 (6601fc1d2a9d) [stable]'; exit 0; fi
[[ "$HOME" == "$PWD/.tmp" && "$GROK_HOME" == "$HOME/.grok" && "$GROK_CLAUDE_SKILLS_ENABLED" == 0 ]]
expected=(--output-format streaming-messages-json --permission-mode dontAsk --sandbox off --no-memory --no-subagents
          --disable-web-search --verbatim --deny Bash --deny Edit --deny Write --deny MCPTool)
if [[ -d .git ]]; then
  expected+=(--disallowed-tools search_tool,use_tool --trust --tools read_file,grep,list_dir,skill --max-turns 10 -p)
else
  # Inventory captured from Grok 1.0.122 with web, memory and subagents disabled.
  expected+=(--disallowed-tools run_terminal_command,read_file,search_replace,list_dir,grep,kill_command_or_subagent,todo_write,get_command_or_subagent_output,scheduler_create,scheduler_delete,scheduler_list,monitor,search_tool,use_tool,workflow,enter_plan_mode,exit_plan_mode,ask_user_question,send_feedback,image_gen,image_edit,image_to_video,reference_to_video,write --max-turns 1 --model native-grok -p)
fi
[[ "$#" -eq "${#expected[@]}" ]]
actual=("$@")
for i in "${!expected[@]}"; do
  if [[ "${actual[i]}" != "${expected[i]}" ]]; then echo "argument $i differs" >&2; exit 2; fi
done
if (echo leak > "${0%/*}/leak") 2>/dev/null; then exit 9; fi
if (echo overwrite > "${0%/*}/sentinel") 2>/dev/null; then exit 9; fi
prompt=$(/bin/cat)
echo '{"type":"retry","subtype":"starting"}'
skills='[]'
tools='[]'
if [[ ! -d .git ]]; then
  [[ "$*" != *'--trust'* && "$prompt" == *'station'* && ! -e .git && ! -e .grok && "$prompt" != *'acr__example'* ]]
  [[ "$prompt" != *'agents.yaml'* ]]
  met=false
  if [[ "$prompt" == *'"hook-answer.txt":"hook\n"'* ]]; then met=true; fi
  answer='{\"criteria\":[{\"id\":\"transfer\",\"met\":'"$met"'}]}'
else
  [[ "$prompt" == 'Find a route.' && -d .git && "$*" == *'--trust --tools read_file,grep,list_dir,skill --max-turns 10'* ]]
  tools='["read_file","list_dir","grep"]'
  if [[ -d .grok ]]; then
    [[ -f .grok/skills/acr__example__routes__helper/SKILL.md ]]
    [[ -f .grok/skills/acr__example__routes__search/SKILL.md && -s .grok/hooks/acr.json ]]
    command=$(python3 -c 'import json; print(json.load(open(".grok/hooks/acr.json"))["hooks"]["Stop"][0]["hooks"][0]["command"])')
    printf '{"hookEventName":"stop","cwd":"%s","workspaceRoot":"%s","sessionId":"fixture"}' "$PWD" "$PWD" |
      GROK_WORKSPACE_ROOT="$PWD" STARTED="$PWD/hook-answer.txt" /bin/sh -c "$command" >/dev/null
    skills='["search"]'
  fi
  answer=station
fi
printf '{"type":"system","subtype":"init","model":"native-grok","tools":%s,"skills":%s,"mcp_servers":[]}\n' "$tools" "$skills"
if [[ -d .grok ]]; then
  echo '{"type":"assistant","message":{"model":"native-grok","content":[{"type":"tool_use","name":"read_file","input":{"path":".grok/skills/acr__example__routes__search/SKILL.md"},"id":"1"}]}}'
  echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","is_error":false}]}}'
fi
echo '{"type":"assistant","message":{"model":"native-grok","content":[{"type":"text","text":"done"}]}}'
printf '{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","result":"%s"}\n' "$answer"
`)
	input := cli.Invocation{Command: cli.CommandEval, EvalRun: true, EvalRunner: "grok", EvalRepeats: 3}
	result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, name), prepare)
	if err != nil {
		t.Fatal(err, result.Message)
	}
	r := result.Value.(*runReport)
	if r.Invocations != 12 || r.Model == nil || *r.Model != "native-grok" || r.JudgeModel == nil || *r.JudgeModel != "native-grok" || r.AgentVersion != "1.0.122" {
		t.Fatalf("%+v", r)
	}
	for _, p := range r.Scenarios[0].Runs {
		if p.Error != nil || !slices.Equal(p.WithPackage.Activated, []string{"search"}) || p.Baseline.Score != 0 || p.WithPackage.Score != 1 {
			t.Fatalf("%+v", p)
		}
	}
	if data, err := os.ReadFile(filepath.Join(bin, "sentinel")); err != nil || string(data) != "original" {
		t.Fatalf("outside overwrite: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(bin, "leak")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("escaped sandbox: %v", err)
	}
}

func TestGrokModelEvidence(t *testing.T) {
	const start = `{"type":"system","subtype":"init","model":"session","tools":[],"skills":[],"mcp_servers":[]}` + "\n"
	const end = `{"type":"result","subtype":"success","is_error":false,"result":"text"}`
	for _, tc := range []struct{ events, want string }{
		{start, "session"},
		{start + `{"type":"assistant","message":{"model":"a","content":[]}}` + "\n" +
			`{"type":"assistant","message":{"model":"b","content":[]}}` + "\n", ""},
		{strings.Replace(start, "session", "unknown", 1), ""},
		{start + `{"type":"assistant","message":{"model":"other","content":[]}}` + "\n", "other"},
	} {
		out, err := readGrok(strings.NewReader(tc.events+end), nil, invocation{role: judge})
		if err != nil || out.model != tc.want {
			t.Errorf("%s: %+v %v", tc.events, out, err)
		}
	}
}

func TestGrokFailures(t *testing.T) {
	const init = `{"type":"system","subtype":"init","tools":[],"skills":[],"mcp_servers":[]}` + "\n"
	for _, tc := range []struct {
		event string
		want  error
	}{
		{`{"type":"result","subtype":"error_during_execution","errors":["rate_limit"],"is_error":true}`, agentexec.ErrAccount},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"a"}]}}`, errRunnerPolicy},
	} {
		_, err := readGrok(strings.NewReader(init+tc.event), nil, invocation{role: judge})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.event, err)
		}
	}
}

func TestGrokCancelRunningCLI(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	write(t, bin, "grok", `#!/bin/bash
set -euo pipefail
echo "$*" >> "$HOME/launch"
/bin/cat >/dev/null
echo ready
exec /bin/sleep 30
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	in := invocation{dir: dir, role: judge, prompt: []byte("grade")}
	_, err := runIsolated(ctx, filepath.Join(bin, "grok"), in, []string{"-p"}, nil, func(r io.Reader) (invocationResult, error) {
		var ready [6]byte
		if _, err := io.ReadFull(r, ready[:]); err != nil {
			return invocationResult{}, err
		}
		cancel()
		return readGrok(r, nil, in)
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, agentexec.ErrCleanup) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestGrokHiddenScenarioBeforeSpend(t *testing.T) {
	source := checkout(t, "a", "skills/search/b")
	write(t, source, "skills/search/SKILL.md", "---\nname: search\ndescription: Internal helper.\nuser-invocable: false\n---\n")
	commitFixture(t, source)
	for _, skill := range []string{"", "search"} {
		input := cli.Invocation{EvalRun: true, EvalRunner: "grok", EvalSkill: skill, EvalRepeats: 3}
		_, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(t.TempDir(), "missing-grok"), prepareGrok)
		if err == nil || !strings.Contains(err.Error(), "search") || !strings.Contains(err.Error(), "user-invocable") {
			t.Errorf("skill %q: expected hidden target diagnosis before CLI probe, got %v", skill, err)
		}
	}
}
