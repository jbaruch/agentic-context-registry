//go:build darwin || linux

package eval

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestCodexEval(t *testing.T) {
	source := checkout(t, "a")
	addHiddenHelper(t, source)
	commitFixture(t, source)
	bin := t.TempDir()
	exe, prepare, _ := native("codex")
	write(t, bin, exe, `#!/bin/bash
set -euo pipefail
echo "$*" >> "$HOME/launch"
if [[ "$1" == --version ]]; then echo 'codex-cli 0.180.0'; exit 0; fi
reads='permissions.eval.filesystem={":workspace_roots"="read",":minimal"="read"}'
if [[ "$1" == sandbox ]]; then
  [[ "$*" == "sandbox -P eval -c permissions.eval.network.enabled=false -c $reads -- /bin/cat SKILL.md" && -z "${CODEX_API_KEY:-}" ]]
  exec /bin/cat SKILL.md
fi
[[ "$CODEX_HOME" == "$PWD/.tmp/.codex" && "$HOME" == "$TMPDIR" && -z "${GIT_DIR:-}" ]]
if [[ -d .git ]]; then
  prefix=(--dangerously-bypass-hook-trust --ask-for-approval never exec)
else
  reads='permissions.eval.filesystem={":workspace_roots"="read"}'
  prefix=(--ask-for-approval never exec --ignore-user-config --disable goals --disable remote_plugin --disable memories
          --disable tool_suggest --disable hooks --disable shell_tool --disable unified_exec --disable multi_agent_v2
          --disable browser_use --disable computer_use --disable code_mode -c project_doc_max_bytes=0 -c skills.include_instructions=false)
fi
expected=("${prefix[@]}" --ephemeral --ignore-rules --skip-git-repo-check --web-search disabled --no-read-memories --no-subagents
          --disable apps --disable plugins --disable image_generation -c 'mcp_servers={}' -c "shell_environment_policy.inherit='none'"
          -c "default_permissions='eval'" -c permissions.eval.network.enabled=false -c "$reads"
          --model gpt-6.2-sol --json -)
[[ "$#" -eq "${#expected[@]}" ]]
actual=("$@")
for i in "${!expected[@]}"; do
  if [[ "${actual[i]}" != "${expected[i]}" ]]; then echo "argument $i differs" >&2; exit 2; fi
done
if (echo leak > "${0%/*}/leak") 2>/dev/null; then exit 9; fi
input=$(/bin/cat)
echo '{"type":"thread.started","thread_id":"one"}'
echo '{"type":"turn.started"}'
if [[ "$*" == *"shell_tool"* ]]; then
  [[ "$input" == *'station'* && "$input" != *'acr__example'* && ! -e .codex && ! -e .git ]]
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}}'
else
  [[ "$input" == 'Find a route.' && -d .git ]]
  for lifecycle in started updated completed; do
    printf '{"type":"item.%s","item":{"type":"todo_list","items":[{"text":"find routes","completed":true}]}}\n' "$lifecycle"
  done
  if [[ -d .codex ]]; then
    [[ -s agents.yaml && -f .codex/skills/acr__example__routes__helper/SKILL.md && -f .codex/skills/acr__example__routes__search/SKILL.md && -s .codex/config.toml ]]
    echo '{"type":"item.completed","item":{"type":"command_execution","command":"cat .codex/skills/acr__example__routes__search/SKILL.md","status":"completed","exit_code":0}}'
  fi
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"station"}}'
fi
echo '{"type":"turn.completed","usage":{}}'
`)
	input := cli.Invocation{Command: cli.CommandEval, EvalRun: true, EvalRunner: "codex", EvalRepeats: 3}
	result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, exe), prepare)
	if err != nil {
		t.Fatal(err, result.Message)
	}
	r := result.Value.(*runReport)
	if r.Invocations != 12 || r.Model == nil || *r.Model != codexModel || r.JudgeModel == nil || *r.JudgeModel != codexModel || r.AgentVersion != "0.180.0" {
		t.Fatalf("%+v", r)
	}
	for _, p := range r.Scenarios[0].Runs {
		if p.Error != nil || p.WithPackage.Cause != nil || p.WithPackage.Score != 1 {
			t.Fatalf("%+v", p)
		}
	}
	if _, err := os.Stat(filepath.Join(bin, "leak")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("escaped sandbox: %v", err)
	}
}

func TestCodexSandboxUnavailable(t *testing.T) {
	source := checkout(t, "a")
	commitFixture(t, source)
	bin := t.TempDir()
	exe, prepare, _ := native("codex")
	write(t, bin, exe, `#!/bin/bash
set -euo pipefail
case "$1" in
  --version) echo 'codex-cli 0.180.0' ;;
  sandbox) exit 71 ;;
  *) echo 'unexpected paid launch' >&2; exit 1 ;;
esac
`)
	input := cli.Invocation{EvalRun: true, EvalRunner: "codex", EvalRepeats: 3}
	result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, exe), prepare)
	if err == nil || !strings.Contains(err.Error(), "Codex sandbox") || result.Value != nil {
		t.Fatalf("expected sandbox refusal before evaluation, got %+v, %v", result, err)
	}
}

func TestCodexFailures(t *testing.T) {
	const start = "{\"type\":\"thread.started\"}\n{\"type\":\"turn.started\"}\n"
	for _, tc := range []struct {
		event string
		want  error
	}{
		{`{"type":"turn.failed","error":{"message":"usage limit reached"}}`, agentexec.ErrAccount},
		{`{"type":"item.started","item":{"type":"command_execution"}}`, errRunnerPolicy},
		{`{"type":"item.started","item":{"type":"todo_list"}}`, errRunnerPolicy},
		{`{"type":"item.completed","item":{"type":"error","message":"model rerouted: a -> b"}}`, errRunnerPolicy},
	} {
		_, err := readCodex(strings.NewReader(start+tc.event), revision{}, invocation{role: judge})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.event, err)
		}
	}
}
