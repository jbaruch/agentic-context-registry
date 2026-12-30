//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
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
if [[ "$1" == --version ]]; then [[ -z "${ANTHROPIC_API_KEY:-}" ]] || exit 9; echo '2.1.314 (Claude Code)'; exit 0; fi
bin="${0%/*}"
args=" $* "
if [[ "$*" == *"--restricted"* ]]; then
  [[ " $* " == *" --model solver "* ]] || exit 8
else
  [[ "$*" != *--model* ]]
fi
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
  echo '{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning"}}'
  echo '{"type":"system","subtype":"init","model":"judge","tools":[],"mcp_servers":[]}'
echo '{"type":"assistant","error":"rate_limit"}'
echo '{"type":"system","subtype":"api_retry"}'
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
  echo '{"type":"system","subtype":"session_state_changed","state":"idle"}'
else
  [[ "$args" == *' --max-turns 10 '* && "$args" == *'Edit(/.claude/**)'* ]]
  [[ -d .git && ! -e evals && ! -e answer.txt && "$input" == 'Find a route.' ]]
  if (echo unexpected > "$bin/outside") 2>/dev/null; then exit 9; fi
  printf '%s' "$PWD" > fixture-dir
  echo 'secret-setup' > .secret
  if [[ -d .claude ]]; then
    [[ -f ".claude/skills/$skill/SKILL.md" && -s .claude/settings.json ]]
    /usr/bin/grep -q 'check.sh' .claude/settings.json
    hook=$(python3 -c 'import json; print(json.load(open(".claude/settings.json"))["hooks"]["Stop"][0]["hooks"][0]["command"])')
    CLAUDE_PROJECT_DIR="$PWD" STARTED="$PWD/hook-answer.txt" /bin/sh -c "$hook"
    [[ -s agents.yaml && "$(<hook-answer.txt)" == hook ]]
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
	input := cli.Invocation{Command: cli.CommandEval, ValidationPath: source, ProjectDirectory: ".", EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	var progress []string
	input.Progress = func(line string) error {
		progress = append(progress, line)
		return nil
	}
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
	if slices.ContainsFunc(result.Notices, func(n cli.Notice) bool { return n.Code == "eval_activation_unverified" }) {
		t.Fatalf("confirmed activation flagged as unverified: %+v", result.Notices)
	}
	if !slices.ContainsFunc(result.Notices, func(n cli.Notice) bool { return n.Code == "eval_model_mismatch" }) {
		t.Fatalf("missing model mismatch in JSON notices: %+v", result.Notices)
	}
	if !strings.Contains(result.Message, "Solver model: solver") || !strings.Contains(result.Message, "judge model: judge") || !strings.Contains(result.Message, "differ") {
		t.Fatalf("missing model mismatch: %s", result.Message)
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
	if len(progress) != 13 || !strings.Contains(progress[0], "12 calls") || !strings.Contains(progress[0], "90 minutes") || !strings.Contains(progress[0], "Write results") ||
		!strings.Contains(progress[6], "Call 6/12") || !strings.Contains(progress[6], "repeat 2/3 · baseline judge") ||
		report.Results.Path != path || report.Results.Status != "written" || !strings.Contains(result.Message, path) || !strings.Contains(result.Message, "3 of 3 complete pairs") {
		t.Fatalf("progress %q, report %s", progress, result.Message)
	}
	var file resultsFile
	if err = json.Unmarshal([]byte(data), &file); err != nil || file.ContentHash == "" || file.SchemaVersion != 1 || len(file.Agents) != 1 || len(file.Agents[0].Scenarios) != 1 || file.Agents[0].ACRVersion != "acr-fixture" || strings.Contains(data, source) {
		t.Fatalf("results %s (%v)", data, err)
	}
	for _, p := range []points{file.Agents[0].Scenarios[0].points, file.Agents[0].Total} {
		if *p.Score != 0 || p.BaselineScore == nil || *p.BaselineScore != 2 || p.MaxScore != 2 {
			t.Fatalf("expected 0 with package and 2 without out of 2: %s", data)
		}
	}
	if code, _, diag := invoke(t, source, "--json"); code != 0 {
		t.Fatalf("preview after writing results: %s", diag)
	}
	progress = nil
	input.EvalSkill = "search"
	filtered, err := run()
	if err != nil || len(progress) == 0 || filtered.Value.(*runReport).Skill == nil || read(path) != data || !strings.Contains(filtered.Message, "Results unchanged") || !strings.Contains(progress[0], "Skill only") || filtered.Value.(*runReport).Results.Status != "unchanged" {
		t.Fatalf("filtered run: %v %s", err, filtered.Message)
	}
	input.EvalSkill = ""
	write(t, bin, "bad", "")
	result, err = run()
	var failure *cli.Error
	if !errors.As(err, &failure) || failure.Code != "eval_response_invalid" || result.Value.(*runReport).Invocations != 2 || result.Value.(*runReport).Results.Status != "unchanged" || len(result.Value.(*runReport).Scenarios[0].Runs) != 1 || read(path) != data {
		t.Fatalf("invalid judge: %+v %v", result, err)
	}
	write(t, bin, "claude", "#!/bin/sh\necho '2.1.313 (Claude Code)'\n")
	_, err = run()
	if !errors.As(err, &failure) || failure.Code != "eval_runner_unavailable" || read(path) != data {
		t.Fatalf("unsupported native policy: %v", err)
	}

}

func TestInterruptedEvalFromParent(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "routes")
	if err := os.Rename(checkout(t, "skills/search/b"), source); err != nil {
		t.Fatal(err)
	}
	commitFixture(t, parent)
	t.Chdir(parent)
	bin := t.TempDir()
	write(t, bin, "claude", fakeCLI)
	input := cli.Invocation{Command: cli.CommandEval, ValidationPath: "routes", ProjectDirectory: ".", EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	path := filepath.Join(source, "evals", "results.json")
	if result, err := runInstalled(t.Context(), input, "routes", "fixture", filepath.Join(bin, "claude"), prepareClaude); err != nil || !strings.Contains(result.Message, path) {
		t.Fatalf("parent run: %v %s", err, result.Message)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupt := func(ctx context.Context, exe, template string, rev revision, report *runReport) (runner, []cli.Notice, error) {
		run, notices, err := prepareClaude(ctx, exe, template, rev, report)
		calls := 0
		return func(ctx context.Context, in invocation) (invocationResult, error) {
			calls++
			out, err := run(ctx, in)
			if calls == 6 && err == nil {
				cancel()
				return invocationResult{}, ctx.Err()
			}
			return out, err
		}, notices, err
	}
	var stdout, stderr bytes.Buffer
	app := cli.ApplicationFunc(func(ctx context.Context, in cli.Invocation) (cli.Result, error) {
		result, err := runInstalled(runCtx, in, in.ValidationPath, "fixture", filepath.Join(bin, "claude"), interrupt)
		return runOutcome(in, result, err)
	})
	code := cli.New(&stdout, &stderr, app, cli.Build{Version: "fixture"}).Run(t.Context(), []string{"eval", "routes", "--run", "--runner", "claude-code", "--json"})
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if code != 1 || stdout.Len() != 0 || len(lines) != 8 || !strings.Contains(lines[6], "Call 6/12") ||
		strings.Count(lines[7], "context canceled") != 1 || !strings.Contains(lines[7], "acr eval routes --runner claude-code") || strings.Contains(lines[7], "--run ") {
		t.Fatalf("exit %d stdout %s stderr %s", code, stdout.String(), stderr.String())
	}
	var body struct {
		Result struct {
			Invocations, PlannedInvocations int
			Scenarios                       []struct{ CompletePairs, PlannedPairs int }
			Results                         struct{ Status, Reason, Path string }
		}
	}
	if err := json.Unmarshal([]byte(lines[7]), &body); err != nil {
		t.Fatal(err)
	}
	r := body.Result
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) ||
		r.Invocations != 6 || r.PlannedInvocations != 12 || len(r.Scenarios) != 1 ||
		r.Scenarios[0].CompletePairs != 1 || r.Scenarios[0].PlannedPairs != 3 ||
		r.Results.Status != "unchanged" || r.Results.Path != path || r.Results.Reason == "" {
		t.Fatalf("%v %s", err, stderr.String())
	}
}

func TestScenarioJudgeModel(t *testing.T) {
	source := checkout(t, "skills/search/b")
	commitFixture(t, source)
	bin := t.TempDir()
	input := cli.Invocation{EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	for _, tc := range []struct{ name, script, solver, judge string }{
		{"mixed solvers", strings.Replace(fakeCLI, `"model":"solver"`, `"model":"other"`, 1), "other, solver", "judge"},
		{"missing judge", strings.Replace(fakeCLI, `"model":"judge",`, "", 1), "solver", "unreported"},
		{"mixed judges", strings.Replace(fakeCLI, `  if [[ -f "$bin/bad" ]]; then`, `  if [[ "$input" == *"hook-answer.txt"* ]]; then
    echo '{"type":"assistant","message":{"model":"other","content":[]}}'
  fi
  if [[ -f "$bin/bad" ]]; then`, 1), "solver", "judge, other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, bin, "claude", tc.script)
			result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, "claude"), prepareClaude)
			if err != nil {
				t.Fatal(err)
			}
			var warnings []string
			for _, n := range result.Notices {
				if strings.HasPrefix(n.Code, "eval_model_") {
					warnings = append(warnings, n.Message)
				}
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], tc.solver) || !strings.Contains(warnings[0], tc.judge) ||
				!strings.Contains(result.Message, warnings[0]) || *result.Value.(*runReport).Scenarios[0].Score.Lift != -1 {
				t.Fatalf("model notices %v, report %s", warnings, result.Message)
			}
		})
	}
}

func TestRubricChangeDropsOtherAgents(t *testing.T) {
	source := checkout(t, "skills/search/b")
	bin := t.TempDir()
	write(t, bin, "claude", fakeCLI)
	input := cli.Invocation{EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	run := func() (resultsFile, string) {
		t.Helper()
		commitFixture(t, source)
		result, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, "claude"), prepareClaude)
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(source, "evals/results.json"))
		if err != nil {
			t.Fatal(err)
		}
		var file resultsFile
		if err := json.Unmarshal(body, &file); err != nil {
			t.Fatal(err)
		}
		return file, result.Message
	}
	before, _ := run()
	before.Agents = append(before.Agents, publishedAgent{ID: "cursor", Total: before.Agents[0].Total}, publishedAgent{ID: "codex", Total: before.Agents[0].Total})
	data, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, "evals/results.json", string(data))
	write(t, source, "evals/skills/search/b/criteria.json", strings.Replace(rubric, `"max_score":2`, `"max_score":3`, 1))
	after, message := run()
	if after.ContentHash != before.ContentHash || after.ScenarioHash == before.ScenarioHash || len(after.Agents) != 1 || after.Agents[0].Total.MaxScore != 3 {
		t.Fatalf("rubric-only change: %+v", after)
	}
	if !strings.Contains(message, "cursor, codex") || !strings.Contains(message, "scenario definitions changed") {
		t.Fatal(message)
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
			if in.model != "baseline-model" {
				t.Fatalf("expected baseline-model for every judge, got %q", in.model)
			}
			return invocationResult{answer: `{"criteria":[{"id":"format","met":false},{"id":"transfer","met":true}]}`}, nil
		default:
			reported := "baseline-model"
			if in.treatment {
				reported = "package-model"
			}
			out := invocationResult{answer: "answer", model: reported, activated: []string{}}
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
	if report.Model != nil {
		t.Fatalf("published a single solver for mixed solves: %+v", report)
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

func TestIncompleteScenarioStopsSpending(t *testing.T) {
	r := runReport{Repeats: 3}
	criteria := []criterion{{"a", 1}}
	err := r.evaluate(t.Context(), t.TempDir(), t.TempDir(), []scenario{{ID: "first", Criteria: criteria}, {ID: "second", Criteria: criteria}},
		func(context.Context, invocation) (invocationResult, error) {
			return invocationResult{}, agentexec.ErrPromptLimit
		})
	if err == nil || !strings.Contains(err.Error(), `"first"`) || r.Invocations != 3 || len(r.Scenarios) != 1 {
		t.Fatalf("%d calls, %d scenarios, %v", r.Invocations, len(r.Scenarios), err)
	}
}

func TestUnstartedCallIsNotCounted(t *testing.T) {
	r := runReport{Repeats: 3}
	err := r.evaluate(t.Context(), t.TempDir(), t.TempDir(), []scenario{{ID: "a", Criteria: []criterion{{"a", 1}}}},
		func(context.Context, invocation) (invocationResult, error) { return invocationResult{}, errWorkspace })
	if err == nil || r.Invocations != 0 {
		t.Errorf("%d calls started, %v", r.Invocations, err)
	}
}

func TestVerdictReadsIntroducedObject(t *testing.T) {
	const object = `{"criteria":[{"id":"a","met":true}]}`
	for _, text := range []string{object, "I'll grade the answer." + object, "```json\n" + object + "\n```"} {
		if g, err := verdict(text, []criterion{{"a", 1}}); err != nil || g.Score != 1 {
			t.Errorf("%q: %+v, %v", text, g, err)
		}
	}
	for _, text := range []string{object + " or " + object, "[" + object + "]", object + "\nCorrection: a is not met.", object + "`", "```json\n" + object + "\n```\n```"} {
		if _, err := verdict(text, []criterion{{"a", 1}}); !errors.Is(err, errVerdict) {
			t.Errorf("accepted %s: %v", text, err)
		}
	}
}

func TestStreamEvalPreflightBeforeLaunch(t *testing.T) {
	for _, id := range []string{"cursor", "antigravity"} {
		bin := t.TempDir()
		command, _, _ := native(id)
		write(t, bin, command, "#!/bin/sh\necho start >> \"$0.log\"\n")
		env := []string{"PATH=" + bin}
		source := checkout(t, "a")
		code, out, diag := invokeWithEnv(t, env, source, "--runner", id, "--json")
		if code != 0 || !strings.Contains(out, `"invocations":12`) {
			t.Fatalf("preview %d %s %s", code, out, diag)
		}
		code, _, diag = invokeWithEnv(t, env, source, "--run", "--runner", id, "--json")
		if code != 1 || !strings.Contains(diag, "install acr outside temporary directories") {
			t.Fatalf("run %d %s", code, diag)
		}
		if _, err := os.Stat(filepath.Join(bin, command+".log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected launch for %s: %v", id, err)
		}
	}
}

func TestRunRefusals(t *testing.T) {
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

func TestResultsRequireBaseline(t *testing.T) {
	dir := checkout(t, "a")
	commitFixture(t, dir)
	id, err := head(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, row string
		scenarios []scenarioReport
	}{
		{"missing total baseline", `{"total":{"score":1,"max_score":1}}`, nil},
		{"missing scenario baseline", `{"total":{"score":1,"baseline_score":0},"scenarios":[{"score":1,"max_score":1}]}`, nil},
		{"null baseline", `{"total":{"score":1,"baseline_score":null}}`, nil},
		{"missing total score", `{"total":{"baseline_score":0,"max_score":1}}`, nil},
		{"null scenario score", `{"total":{"score":0,"baseline_score":0},"scenarios":[{"score":null,"baseline_score":0,"max_score":1}]}`, nil},
		{"missing rate", `{"total":{"score":0,"baseline_score":0}}`, []scenarioReport{{Criteria: []criterionReport{{WithPackageRate: new(1.0)}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := &runReport{Agent: "codex", Scenarios: tc.scenarios}
			body := `{"schema_version":1,"agents":[` + tc.row + `]}`
			write(t, dir, "evals/results.json", body)
			err := saveResults(t.Context(), dir, revision{suite: "evals", commit: id}, "hash", "fixture", time.Unix(0, 0), report)
			if err == nil || !strings.Contains(err.Error(), "baseline") {
				t.Fatalf("expected baseline error, got %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "evals/results.json")); err != nil || string(data) != body {
				t.Fatalf("previous results changed: %s (%v)", data, err)
			}
		})
	}
}

func TestResultsRetainOtherAgents(t *testing.T) {
	dir := checkout(t, "a")
	commitFixture(t, dir)
	id, _ := head(t.Context(), dir)
	hash := "first hash"
	r := &runReport{Agent: "one"}
	now := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	save := func() {
		t.Helper()
		if err := saveResults(t.Context(), dir, revision{suite: "evals", commit: id}, hash, "version", now, r); err != nil {
			t.Fatal(err)
		}
	}
	save()
	commitFixture(t, dir)
	id, _ = head(t.Context(), dir)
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
	hash = "new hash"
	save()
	body, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &got); err != nil || got.ContentHash != hash || len(got.Agents) != 1 || got.Agents[0].ID != "two" {
		t.Fatal(string(body), err)
	}
	write(t, dir, "evals/results.json", `{"schema_version":2}`)
	if err := saveResults(t.Context(), dir, revision{suite: "evals", commit: id}, hash, "version", now, r); err == nil {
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
			if _, readErr := os.Stat(filepath.Join(in.dir, ".git/HEAD")); readErr != nil {
				t.Fatal(readErr)
			}
			if _, readErr := os.Stat(filepath.Join(in.dir, ".git/seed")); !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("shared solve Git root: %v", readErr)
			}
			write(t, in.dir, ".git/seed", "changed")
		}
		return got, err
	})
	runs := report.Scenarios[0].Runs
	if report.Invocations != 9 || !strings.Contains(report.text(""), "2 of 3 complete pairs") {
		t.Fatalf("%s", report.text(""))
	}
	if err != nil || calls != 9 || len(runs) != 3 || runs[0].Error == nil || !strings.Contains(runs[0].Error.Message, "turn cap") || runs[1].Error != nil || runs[2].Error != nil {
		t.Fatalf("calls=%d runs=%+v err=%v", calls, runs, err)
	}
}
