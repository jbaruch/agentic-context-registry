//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestGrokEval(t *testing.T) {
	source := checkout(t, "a")
	manifest, err := os.ReadFile(filepath.Join(source, "agent-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, "agent-plugin.yaml", strings.Replace(string(manifest), "  skills:\n", "  skills:\n    - id: helper\n      path: skills/helper\n", 1))
	write(t, source, "skills/helper/SKILL.md", "---\nname: helper\ndescription: Internal helper.\nuser-invocable: false\n---\n")
	commitFixture(t, source)
	bin := t.TempDir()
	name, prepare, _ := native("grok")
	write(t, bin, "sentinel", "original")
	write(t, bin, name, `#!/bin/bash
set -euo pipefail
echo "$*" >> "$HOME/launch"
if [[ "$1" == --version ]]; then echo 'grok 1.0.122 (6601fc1d2a9d) [stable]'; exit 0; fi
[[ "$HOME" == "$PWD/.tmp" && "$GROK_HOME" == "$HOME/.grok" && "$GROK_CLAUDE_SKILLS_ENABLED" == 0 ]]
expected=(--model grok-4.7 --output-format stream-json --permission-mode dontAsk --sandbox off --no-memory --no-subagents
          --disable-web-search --verbatim --deny Bash --deny Edit --deny Write --deny MCPTool)
if [[ -d .git ]]; then
  expected+=(--trust --tools read_file,grep,list_dir,skill --max-turns 10 -p)
else
  expected+=(--tools "" --deny Read --deny Grep --deny Skill --max-turns 1 -p)
fi
[[ "$#" -eq "${#expected[@]}" ]]
actual=("$@")
for i in "${!expected[@]}"; do
  if [[ "${actual[i]}" != "${expected[i]}" ]]; then echo "argument $i differs" >&2; exit 2; fi
done
if (echo leak > "${0%/*}/leak") 2>/dev/null; then exit 9; fi
if (echo overwrite > "${0%/*}/sentinel") 2>/dev/null; then exit 9; fi
prompt=$(/bin/cat)
skills='[]'
tools='[]'
if [[ "$*" == *'--max-turns 1 -p' ]]; then
  [[ "$*" != *'--trust'* && "$prompt" == *'station'* && ! -e .git && ! -e .grok && "$prompt" != *'acr__example'* ]]
  [[ "$prompt" != *'agents.yaml'* ]]
  met=false
  if [[ "$prompt" == *'"hook-answer.txt":"hook\n"'* ]]; then met=true; fi
  answer='{\"criteria\":[{\"id\":\"transfer\",\"met\":'"$met"'}]}'
else
  [[ "$prompt" == 'Find a route.' && -d .git && "$*" == *'--trust --tools read_file,grep,list_dir,skill --max-turns 10'* ]]
  tools='["Read","Skill"]'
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
printf '{"type":"system","subtype":"init","model":"grok-4.7","tools":%s,"skills":%s,"mcp_servers":[]}\n' "$tools" "$skills"
if [[ -d .grok ]]; then
  echo '{"type":"assistant","message":{"model":"grok-4.7","content":[{"type":"tool_use","name":"Skill","input":{"skill":"search"},"id":"1"}]}}'
  echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","is_error":false}]}}'
fi
echo '{"type":"assistant","message":{"model":"grok-4.7","content":[{"type":"text","text":"done"}]}}'
printf '{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","result":"%s"}\n' "$answer"
`)
	input := cli.Invocation{Command: cli.CommandEval, EvalRun: true, EvalRunner: "grok", EvalRepeats: 3}
	result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, name), prepare)
	if err != nil {
		t.Fatal(err, result.Message)
	}
	r := result.Value.(*runReport)
	if r.Invocations != 12 || r.Model == nil || *r.Model != grokModel || r.JudgeModel == nil || *r.JudgeModel != grokModel || r.AgentVersion != "1.0.122" {
		t.Fatalf("%+v", r)
	}
	for _, p := range r.Scenarios[0].Runs {
		if p.Error != nil || p.WithPackage.Cause != nil || p.Baseline.Score != 0 || p.WithPackage.Score != 1 {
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

func TestGrokFailures(t *testing.T) {
	const init = `{"type":"system","subtype":"init","tools":[],"skills":[],"mcp_servers":[]}` + "\n"
	for _, tc := range []struct {
		event string
		want  error
	}{
		{`{"type":"result","subtype":"error_during_execution","errors":["rate_limit"],"is_error":true}`, agentexec.ErrAccount},
		{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"a"}]}}`, errRunnerPolicy},
		{`{"type":"assistant","message":{"model":"other","content":[]}}
{"type":"result","subtype":"success","is_error":false,"result":"text"}`, errRunnerPolicy},
	} {
		_, err := readGrok(strings.NewReader(init+tc.event), nil, invocation{role: judge})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.event, err)
		}
	}
}

func TestGrokStopSpending(t *testing.T) {
	for _, tc := range []struct {
		subtype, message string
		want             int
	}{
		{"error_max_turns", "max turns reached", 3},
		{"error_during_execution", "authentication failed", 1},
		{"stderr", "429 Too Many Requests", 1},
	} {
		t.Run(tc.subtype, func(t *testing.T) {
			source := checkout(t, "a")
			commitFixture(t, source)
			dir := t.TempDir()
			name, prepare, _ := native("grok")
			write(t, dir, name, `#!/bin/bash
set -euo pipefail
echo "$*" >> "$HOME/launch"
if [[ "$1" == --version ]]; then echo 'grok 1.0.122'; exit 0; fi
/bin/cat >/dev/null
if [[ "`+tc.subtype+`" == stderr ]]; then echo "`+tc.message+`" >&2; exit 1; fi
echo '{"type":"result","subtype":"`+tc.subtype+`","errors":["`+tc.message+`"],"is_error":true}'
exit 1
`)
			var calls int
			count := func(ctx context.Context, exe, template string, rev revision, r *runReport) (runner, []cli.Notice, error) {
				run, notices, err := prepare(ctx, exe, template, rev, r)
				return func(ctx context.Context, in invocation) (invocationResult, error) { calls++; return run(ctx, in) }, notices, err
			}
			_, err := runInstalled(t.Context(), cli.Invocation{EvalRun: true, EvalRunner: name, EvalRepeats: 3}, source, "fixture", filepath.Join(dir, name), count)
			if err == nil || calls != tc.want {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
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
