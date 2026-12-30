//go:build darwin || linux

package eval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func commitFixture(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "--quiet", "--template="}, {"add", "."}, {"-c", "user.name=fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "package"}} {
		if out, err := gitOutput(t.Context(), dir, args...); err != nil {
			t.Fatalf("git fixture: %s %v", out, err)
		}
	}
}

const fakeCLI = `#!/bin/bash
set -euo pipefail
if [[ "$1" == --version ]]; then echo '2.1.314 (Claude Code)'; exit 0; fi
bin="${0%/*}"
args=" $* "
[[ "$args" == *' --effort low '* && "$CLAUDE_CODE_EFFORT_LEVEL" == low ]]
[[ "$args" == *' --strict-mcp-config '* ]]
[[ "$args" != *'acceptEdits'* && "$args" != *'bypassPermissions'* ]]

input=$(/bin/cat)
skill=acr__example__routes__search
if [[ "$args" == *' --restricted '* ]]; then
  [[ "$TMPDIR" == "$PWD/.tmp" && "$CLAUDE_CODE_TMPDIR" == "$TMPDIR" ]]
  solveDir=$(printf '%s' "$input" | /usr/bin/sed -n 's/.*"fixture-dir":"\([^"]*\)".*/\1/p')
  [[ -d "$solveDir/.git" ]]
  [[ "$solveDir" != "$PWD" ]]
  [[ "$args" == *' --max-turns 1 '* && ! -e .claude && ! -e .git ]]
  [[ "$input" == *'names a station'* && "$input" == *'Find a route.'* ]]
  [[ "$input" != *"$skill"* && "$input" != *'skills/search/b'* && "$input" != *'withPackage'* && "$input" != *'secret-setup'* ]]
  echo '{"type":"system","subtype":"init","model":"judge","tools":[],"mcp_servers":[]}'
  if [[ -f "$bin/bad" ]]; then
    echo '{"type":"result","subtype":"success","is_error":false,"result":"invalid verdict"}'
    exit 0
  fi
  if [[ "$input" == *'"answer.txt":"station"'* ]]; then
    met=true
  else
    [[ "$input" == *'"hook-answer.txt":"hook\n"'* ]]
    met=false
  fi
  printf '{"type":"result","subtype":"success","is_error":false,"result":"{\\"criteria\\":[{\\"id\\":\\"transfer\\",\\"met\\":%s}]}"}\n' "$met"
else
  [[ "$args" == *' --max-turns 10 '* && "$args" == *'Edit(/.claude/**)'* ]]
  [[ -d .git && ! -e evals && ! -e answer.txt && "$input" == 'Find a route.' ]]
  if (echo unexpected > "$bin/outside") 2>/dev/null; then exit 9; fi
  printf '%s' "$PWD" > fixture-dir
  echo 'secret-setup' > .secret
  if [[ -d .claude ]]; then
    [[ -f ".claude/skills/$skill/SKILL.md" && -s .claude/settings.json ]]
    /usr/bin/grep -q 'check.sh' .claude/settings.json
    STARTED="$PWD/hook-answer.txt" .claude/hooks/acr__example__routes__check/check.sh
    printf '{"type":"system","subtype":"init","model":"solver","tools":["Skill"],"skills":["%s"],"mcp_servers":[]}\n' "$skill"
    printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"1","name":"Skill","input":{"skill":"%s"}}]}}\n' "$skill"
    echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1"}]}}'
    echo -n county > answer.txt
  else
    echo '{"type":"system","subtype":"init","model":"solver","tools":[],"skills":[],"mcp_servers":[]}'
    echo -n station > answer.txt
  fi
  echo '{"type":"result","subtype":"success","is_error":false,"result":""}'
fi
`

func TestRunCommittedPackage(t *testing.T) {
	source := checkout(t, "skills/search/b")
	commitFixture(t, source)
	// A local replacement and a dirty worktree must not change what the
	// recorded release commit means to a consumer.
	release, err := head(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, "evals/skills/search/b/task.md", "local replacement")
	commitFixture(t, source)
	replacement, err := head(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range [][]string{{"refs/replace/" + release, replacement}, {"HEAD", release}} {
		if out, err := gitOutput(t.Context(), source, "update-ref", ref[0], ref[1]); err != nil {
			t.Fatalf("set fixture ref: %s %v", out, err)
		}
	}
	write(t, source, "evals/skills/search/b/task.md", "dirty working tree")
	bin := t.TempDir()
	input := cli.Invocation{Command: cli.CommandEval, EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	run := func() (cli.Result, error) {
		return runInstalled(t.Context(), input, source, "acr-fixture", filepath.Join(bin, "claude"), prepareClaude)
	}
	if _, err := run(); !errors.Is(err, errDirty) {
		t.Fatalf("dirty worktree: %v", err)
	}
	if _, err := gitOutput(t.Context(), source, "reset", "--hard", release); err != nil {
		t.Fatal(err)
	}
	write(t, bin, "claude", fakeCLI)
	result, err := run()
	if err != nil {
		t.Fatalf("%s: %v", result.Message, err)
	}
	report := result.Value.(*runReport)
	if report.Invocations != 12 || *report.Model != "solver" || *report.JudgeModel != "judge" || report.AgentVersion != "2.1.314" {
		t.Fatalf("%+v", report)
	}
	s := report.Scenarios[0]
	if len(s.Runs) != 3 || *s.Score.Lift != -1 || *s.Criteria[0].BaselineRate != 1 || *s.Criteria[0].WithPackageRate != 0 || *s.Criteria[0].Lift != -1 {
		t.Fatalf("%+v", s)
	}
	for i, p := range s.Runs {
		if p.Repeat != i+1 || p.Error != nil || p.WithPackage.Cause != nil || !slices.Equal(p.WithPackage.Activated, []string{"search"}) || len(p.WithPackage.Met) != 0 {
			t.Fatalf("%+v", p)
		}
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	path := filepath.Join(source, "evals", "results.json")
	data := read(path)
	var file resultsFile
	id, _ := head(t.Context(), source)
	if err = json.Unmarshal([]byte(data), &file); err != nil || file.Commit != id || file.SchemaVersion != 1 || len(file.Agents) != 1 || file.Agents[0].Total != (points{0, 2}) || file.Agents[0].ACRVersion != "acr-fixture" || strings.Contains(data, source) {
		t.Fatalf("results %s (%v)", data, err)
	}
	if code, _, diag := invoke(t, source, "--json"); code != 0 {
		t.Fatalf("preview after writing results: %s", diag)
	}
	input.EvalSkill = "search"
	filtered, err := run()
	if err != nil || filtered.Value.(*runReport).Skill == nil || read(path) != data || strings.Contains(filtered.Message, "Results written") {
		t.Fatalf("filtered run: %v %s", err, filtered.Message)
	}
	input.EvalSkill = ""
	write(t, bin, "bad", "")
	result, err = run()
	var failure *cli.Error
	if !errors.As(err, &failure) || failure.Code != "eval_response_invalid" || len(result.Value.(*runReport).Scenarios[0].Runs) != 1 || read(path) != data {
		t.Fatalf("invalid judge: %+v %v", result, err)
	}
	write(t, bin, "claude", "#!/bin/sh\necho '2.1.313 (Claude Code)'\n")
	_, err = run()
	if !errors.As(err, &failure) || failure.Code != "eval_runner_unavailable" || read(path) != data {
		t.Fatalf("unsupported native policy: %v", err)
	}

}

func TestRoutingAndFailedPair(t *testing.T) {
	dir := t.TempDir()
	template := t.TempDir()
	target := "search"
	s := scenario{ID: "route", Skill: &target, task: []byte("task"), rubric: []byte(rubric), Criteria: []criterion{{"transfer", 2}, {"format", 1}}}
	report := &runReport{Repeats: 5}
	n := 0
	var dirs []string
	native := func(_ context.Context, in invocation) (invocationResult, error) {
		if _, err := os.Stat(filepath.Join(in.dir, ".git")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("scheduler imposed Git root on fake runner")
		}
		dirs = append(dirs, in.dir)
		switch in.role {
		case judge:
			return invocationResult{answer: `{"criteria":[{"id":"format","met":false},{"id":"transfer","met":true}]}`}, nil
		default:
			out := invocationResult{answer: "answer", activated: []string{}}
			if in.treatment {
				n++
				switch n {
				case 2:
					return invocationResult{}, context.DeadlineExceeded
				case 3:
					out.activated = []string{"sibling"}
				case 4:
					out.activated = []string{"sibling", target}
				case 5:
					out.activated = []string{target, "sibling"}
				}
			}
			return out, nil
		}
	}
	if err := report.evaluate(t.Context(), dir, template, []scenario{s}, native); err != nil {
		t.Fatal(err)
	}
	slices.Sort(dirs)
	if len(slices.Compact(dirs)) != 19 {
		t.Fatalf("reused scratch directory %v", dirs)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch survives %s: %v", dir, err)
		}
	}
	row := report.Scenarios[0]
	if *row.Score.WithPackage != 2.0/3 || *row.Criteria[0].WithPackageRate != 1 || *row.Score.Lift != 0 || len(row.Runs) != 5 {
		t.Fatalf("%+v", row)
	}
	p := row.Runs
	if *p[0].WithPackage.Cause != "not_activated" || p[1].Baseline == nil || p[1].Error == nil || p[1].WithPackage != nil || *p[2].WithPackage.Cause != "wrong_skill" || p[3].WithPackage.Cause != nil || p[4].WithPackage.Cause != nil {
		t.Fatal(p)
	}
}

func TestVerdictRejectsInvalidSets(t *testing.T) {
	for _, text := range []string{`{"criteria":[]}`, `{"criteria":[{"id":"x","met":false}]}`, `{"criteria":[{"id":"a","met":null}]}`, `{"criteria":[{"id":"a","met":"true"}]}`, `{"criteria":[{"id":"a","met":true,"x":0}]}`, `{"criteria":[{"id":"a","met":true,"met":false}]}`, `{"criteria":[{"id":"a","met":true}]} {}`} {
		if _, err := verdict(text, []criterion{{"a", 1}}); !errors.Is(err, errVerdict) {
			t.Errorf("accepted %s", text)
		}
	}
	if _, err := verdict(`{"criteria":[{"id":"a","met":true},{"id":"a","met":false}]}`, []criterion{{"a", 1}, {"b", 1}}); !errors.Is(err, errVerdict) {
		t.Fatal("accepted duplicate ids")
	}
}

func TestUnsupportedEvalBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		agent, command, reason string
	}{
		{"cursor", "cursor-agent", "tool-free judge"},
		{"antigravity", "agy", "account or quota"},
	} {
		bin := t.TempDir()
		write(t, bin, tc.command, "#!/bin/bash\nset -euo pipefail\necho start >> \"$0.log\"\n")
		env := []string{"PATH=" + bin}
		src := checkout(t, "a")
		code, out, diag := invokeWithEnv(t, env, src, "--runner", tc.agent, "--json")
		if code != 0 || !strings.Contains(out, tc.reason) || !strings.Contains(out, `"invocations":0`) {
			t.Errorf("preview: %d %s %s", code, out, diag)
		}
		code, _, diag = invokeWithEnv(t, env, src, "--run", "--runner", tc.agent, "--json")
		if code != 1 || !strings.Contains(diag, "eval_runner_unavailable") || !strings.Contains(diag, tc.reason) {
			t.Errorf("run: %d %s", code, diag)
		}
		if _, err := os.Stat(filepath.Join(bin, tc.command+".log")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected %s launch: %v", tc.agent, err)
		}
	}
}

func TestRunRefusals(t *testing.T) {
	for _, other := range []string{"codex", "grok"} {
		code, _, diag := invoke(t, "--run", "--runner", other, "--json")
		if code != 1 || !strings.Contains(diag, "eval_runner_unavailable") || !strings.Contains(diag, other) {
			t.Errorf("%s %d %s", other, code, diag)
		}
	}
	code, _, _ := invoke(t, "--run")
	if code != cli.ExitUsage {
		t.Fatal(code)
	}
	code, _, diag := invokeWithEnv(t, []string{"PATH=" + t.TempDir()}, "--run", "--runner", "claude-code", "--json")
	if code != 1 || !strings.Contains(diag, "eval_runner_unavailable") {
		t.Fatal(code, diag)
	}
	p := filepath.Join(t.TempDir(), "acr")
	write(t, filepath.Dir(p), "acr", "")
	if err := checkBinary(p); err == nil {
		t.Fatal("accepted temporary executable")
	}
}

func TestResultsRetainOtherAgents(t *testing.T) {
	dir := checkout(t, "a")
	commitFixture(t, dir)
	id, _ := head(t.Context(), dir)
	r := &runReport{Agent: "one"}
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	save := func() {
		t.Helper()
		if err := saveResults(t.Context(), dir, "evals", id, "version", now, r); err != nil {
			t.Fatal(err)
		}
	}
	save()
	r.Agent = "two"
	save()
	save()
	path := filepath.Join(dir, "evals/results.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got resultsFile
	if err = json.Unmarshal(body, &got); err != nil || len(got.Agents) != 2 || got.Agents[0].ID != "one" || got.Agents[1].ID != "two" {
		t.Fatal(string(body), err)
	}
	write(t, dir, "evals/results.json", `{"schema_version":2}`)
	if err := saveResults(t.Context(), dir, "evals", id, "version", now, r); err == nil {
		t.Fatal("overwrote future schema")
	}
}

func TestTurnLimitPreservesLaterPairs(t *testing.T) {
	src := checkout(t, "skills/search/a")
	pkg, rows, err := loadSuite(cli.Invocation{}, src, manifest.Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	template := filepath.Join(dir, "installed")
	bin := filepath.Join(dir, "claude")
	write(t, dir, "claude", fakeCLI)
	report := &runReport{Repeats: 3}
	invoke, _, err := prepareClaude(t.Context(), bin, template, revision{source: src, pkg: pkg}, report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(template, ".git", "HEAD")); err != nil {
		t.Fatalf("missing reusable discovery root: %v", err)
	}
	write(t, template, ".git/seed", "fresh")
	write(t, dir, "claude", `#!/bin/sh
set -eu
cat >/dev/null
echo '{"type":"system","subtype":"init","tools":[],"skills":[],"mcp_servers":[]}'
echo '{"type":"result","subtype":"error_max_turns","is_error":true}'
exec sleep 2
`)
	calls := 0
	err = report.evaluate(t.Context(), dir, template, rows, func(ctx context.Context, in invocation) (invocationResult, error) {
		calls++
		if calls == 2 {
			write(t, dir, "claude", fakeCLI)
		}
		got, err := invoke(ctx, in)
		if in.role == solve {
			if data, readErr := os.ReadFile(filepath.Join(in.dir, ".git/seed")); readErr != nil || string(data) != "fresh" {
				t.Fatalf("shared or missing solve Git root: %q %v", data, readErr)
			}
			write(t, in.dir, ".git/seed", "changed")
		}
		return got, err
	})
	runs := report.Scenarios[0].Runs
	if err != nil || calls != 9 || len(runs) != 3 || runs[0].Error == nil || !strings.Contains(runs[0].Error.Message, "turn cap") || runs[1].Error != nil || runs[2].Error != nil {
		t.Fatalf("calls=%d runs=%+v err=%v", calls, runs, err)
	}
}
