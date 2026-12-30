//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const fakeCopilot = `#!/bin/bash
set -euo pipefail
echo "$*" >> .launches
if [[ "$1" == --version ]]; then [[ -z "${COPILOT_GITHUB_TOKEN:-}" ]] || exit 9; printf '%s\n' 'GitHub Copilot CLI 1.0.129.' "Run 'copilot update' to check for updates."; exit 0; fi
if (echo leak > "${0%/*}/outside") 2>/dev/null; then exit 9; fi
input=$(/bin/cat)
[[ "$HOME" == "$PWD/.tmp" && "$COPILOT_HOME" == "$HOME/.copilot" && "$TMPDIR" == "$HOME" ]]
[[ "$*" == *--output-format=json* ]]
case "$input" in
  *quota*) echo '{"type":"session.error","data":{"errorType":"quota"}}'; exit 1 ;;
  *broken*) exit 1 ;;
  *foreign*) echo '{"type":"session.skills_loaded","data":{"skills":[{"enabled":true,"path":"/personal/SKILL.md"}]}}'; exit 0 ;;
  *leak*) echo '{"type":"tool.execution_start","data":{"toolName":"view"}}'; exit 0 ;;
  *external*) printf '%s\n' '{"type":"external_tool.requested"}' '{"type":"assistant.message","data":{"content":"station"}}' '{"type":"result","exitCode":0}'; exit 0 ;;
  *truncated*) echo '{"type":"assistant.message","data":{"content":"partial"}}'; exit 0 ;;
esac
echo '{"type":"session.error","data":{"statusCode":429}}'
echo '{"type":"assistant.turn_retry"}'
if [[ "$*" != *'--no-custom-instructions'* ]]; then
  echo '{"type":"session.skills_loaded","data":{"skills":[{"source":"builtin","enabled":true,"path":"/builtin/helper"}]}}'
  echo '{"type":"skill.invoked","data":{"path":"/builtin/helper/SKILL.md"}}'
fi
if [[ "$*" == *'--available-tools= '* ]]; then
  [[ " $* " == *" --model actual "* ]] || exit 8
  [[ -d .git && ! -e agents.yaml && ! -e .github && "$input" == *'names a station'* && "$input" != *'acr__example'* ]]
  echo '{"type":"assistant.message","data":{"content":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}}'
else
  [[ "$*" != *--model* ]]
  echo '{"type":"assistant.usage","data":{"model":"actual"}}'
  [[ -d .git && "$input" == *'Find a route.'* && "$*" == *--trust-folder* ]]
  if [[ -d .github ]]; then
    path="$PWD/.github/skills/acr__example__routes__search/SKILL.md"
    [[ -s "$path" && -s .github/hooks/acr.json ]]
    hook=$(python3 -c 'import json; print(json.load(open(".github/hooks/acr.json"))["hooks"]["agentStop"][0]["bash"])')
    printf '{"sessionId":"fixture","cwd":"%s"}' "$PWD" | STARTED="$PWD/hook-answer.txt" /bin/bash -c "$hook" >/dev/null
    [[ -s agents.yaml && "$(<hook-answer.txt)" == hook ]]
    helper="$PWD/.github/skills/acr__example__routes__helper"
    [[ -s "$helper/SKILL.md" ]]
    printf '{"type":"session.skills_loaded","data":{"skills":[{"enabled":true,"path":"%s"},{"enabled":true,"path":"%s"}]}}\n' "${path%/SKILL.md}" "$helper"
    printf '{"type":"skill.invoked","data":{"path":"%s"}}\n' "$path"
  fi
  echo '{"type":"assistant.message","data":{"content":"station"}}'
fi
echo '{"type":"result","exitCode":0}'
`

func TestCopilotPackage(t *testing.T) {
	src := checkout(t, "skills/search/a")
	addHiddenHelper(t, src)
	commitFixture(t, src)
	bin := t.TempDir()
	// Model an npm launcher with its interpreter installed outside the system PATH.
	write(t, bin, "copilot", "#!/usr/bin/env node\n"+strings.TrimPrefix(fakeCopilot, "#!/bin/bash\n"))
	write(t, bin, "node", "#!/bin/bash\nset -euo pipefail\n[[ \"$COPILOT_HOME\" == \"$HOME/.copilot\" ]]\nexec /bin/bash \"$@\"\n")
	t.Setenv("GH_TOKEN", "fixture-token")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cmd, prepare, _ := native("copilot")
	args := cli.Invocation{EvalRunner: "copilot", EvalRun: true, EvalRepeats: 3}
	result, err := runInstalled(t.Context(), args, src, "fixture", filepath.Join(bin, cmd), prepare)
	if err != nil {
		t.Fatalf("%v %s", err, result.Message)
	}
	report := result.Value.(*runReport)
	if report.Invocations != 12 || report.Model == nil || *report.Model != "actual" || report.JudgeModel != nil {
		t.Fatalf("%+v", report)
	}
	for _, row := range report.Scenarios[0].Runs {
		if row.Error != nil || row.WithPackage == nil || !slices.Equal(row.WithPackage.Activated, []string{"search"}) {
			t.Fatalf("%+v", row)
		}
	}
}

func TestCopilotFailures(t *testing.T) {
	bin := t.TempDir()
	write(t, bin, "copilot", fakeCopilot)
	for _, tc := range []struct {
		prompt string
		role   invocationRole
		want   error
	}{
		{"quota", solve, agentexec.ErrAccount},
		{"broken", solve, agentexec.ErrExit},
		{"foreign", solve, errRunnerPolicy},
		{"leak", judge, errRunnerPolicy},
		{"external", judge, errRunnerPolicy},
		{"external", solve, nil},
		{"truncated", judge, errVerdict},
	} {
		in := invocation{dir: t.TempDir(), role: tc.role, prompt: []byte(tc.prompt)}
		_, err := runCopilot(t.Context(), filepath.Join(bin, "copilot"), nil, in)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.prompt, err)
		}
		data, err := os.ReadFile(filepath.Join(in.dir, ".launches"))
		if err != nil || strings.Count(string(data), "\n") != 1 {
			t.Errorf("launches: %q %v", data, err)
		}
	}
}

func TestCopilotRepeatBudget(t *testing.T) {
	bin := t.TempDir()
	write(t, bin, "copilot", fakeCopilot)
	for _, tc := range []struct {
		first string
		want  int
	}{
		{"quota", 1},
		{"broken", 1},
		{"Find a route.", 12},
	} {
		report := runReport{Repeats: 3}
		s := scenario{ID: "route", task: []byte("Find a route."), rubric: []byte(rubric), Criteria: []criterion{{"transfer", 2}}}
		calls := 0
		err := report.evaluate(t.Context(), t.TempDir(), t.TempDir(), []scenario{s}, func(ctx context.Context, in invocation) (invocationResult, error) {
			if calls == 0 {
				in.prompt = []byte(tc.first)
			}
			got, err := runCopilot(ctx, filepath.Join(bin, "copilot"), nil, in)
			log, readErr := os.ReadFile(filepath.Join(in.dir, ".launches"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			calls += strings.Count(string(log), "\n")
			return got, err
		})
		if calls != tc.want || (err != nil) != (tc.want == 1) {
			t.Errorf("%s: %d launches, %v", tc.first, calls, err)
		}
	}
}
