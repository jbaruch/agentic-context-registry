//go:build darwin || linux

package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// Replay the CLI's public event format through the complete run and results writer.
func reviewFixture(t *testing.T, source, version, inventory, activity, mode string, skill ...string) (cli.Result, error) {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then
%s
exit 0
fi
cat >/dev/null
if [ -n "${EVAL_FIXTURE_SENTINEL:-}" ]; then
  if (echo changed > "$EVAL_FIXTURE_SENTINEL") 2>/dev/null; then exit 4; fi
  [ "$TMPDIR" = "$PWD/.tmp" ] && [ "$CLAUDE_CODE_TMPDIR" = "$TMPDIR" ] && touch "$TMPDIR/private" || exit 5
fi
case " $* " in
*" --restricted "*)
printf '%%s\n' '{"type":"system","subtype":"init","model":"judge","tools":[],"mcp_servers":[]}' %s '{"type":"result","subtype":"success","is_error":false,"result":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}'
;;
*)
skills='[]'
if [ -d .claude ] || [ '%s' = control ]; then skills='%s'; fi
printf '{"type":"system","subtype":"init","model":"claude-sonnet-4-6","tools":["Skill"],"skills":%%s,"mcp_servers":[]}\n' "$skills"
printf '%%s\n' %s
if [ -d .claude ] || [ '%s' = control ]; then
%s
fi
printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"answer"}'
;;
esac
`, version, mixedMessages, mode, inventory, mixedMessages, mode, activity)
	write(t, dir, "claude", body)
	in := cli.Invocation{Command: cli.CommandEval, EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	if len(skill) > 0 {
		in.EvalSkill = skill[0]
	}
	return runInstalled(t.Context(), in, source, "fixture", filepath.Join(dir, "claude"))
}

const mixedMessages = `'{"type":"assistant","message":{"model":"claude-sonnet-4-6","content":[]}}' '{"type":"assistant","message":{"model":"claude-opus-4-6","content":[]}}'`
const versionOK = "echo 2.1.314"
const nativeSearch = "acr__example__routes__search"

func TestReviewActivationAndModelEvidence(t *testing.T) {
	source := checkout(t, "skills/search/a")
	commitFixture(t, source)
	var account *cli.Error
	for _, inventory := range []string{nativeSearch, "search"} {
		t.Run(inventory, func(t *testing.T) {
			activity := `printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","id":"used","input":{"skill":"search"}}]}}' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"used"}]}}'`
			result, err := reviewFixture(t, source, versionOK, `["`+inventory+`"]`, activity, "treatment")
			if err != nil {
				t.Fatal(err)
			}
			r := result.Value.(*runReport)
			if got := r.Scenarios[0].Runs[0].WithPackage; got.Cause != nil || strings.Join(got.Activated, ",") != "search" {
				t.Errorf("short Skill call: %+v", got)
			}
			if r.Model != nil || r.JudgeModel != nil {
				t.Errorf("published mixed model: %+v", r)
			}
		})
	}
	for _, tc := range []struct{ name, inventory, activity, mode string }{
		{"personal control", `["acr__example__routes__search"]`, ":", "control"},
		{"ambiguous inventory", `["acr__example__routes__search","acr__example__routes__search"]`, ":", "treatment"},
		{"quota", "[]", `printf '%s\n' '{"type":"assistant","error":"rate_limit","message":{"content":[]}}' '{"type":"result","subtype":"error","is_error":true,"result":"private"}'; exit 1`, "control"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := reviewFixture(t, source, versionOK, tc.inventory, tc.activity, tc.mode)
			if !errors.As(err, &account) || account.Code != "eval_runner_unavailable" || len(result.Value.(*runReport).Scenarios[0].Runs) != 1 {
				t.Fatalf("runner-wide refusal: %v %+v", err, result)
			}
		})
	}
}

func TestGitRedirectPreservesExclude(t *testing.T) {
	source := checkout(t, "a")
	commitFixture(t, source)
	foreign := checkout(t, "b")
	commitFixture(t, foreign)
	exclude := filepath.Join(foreign, ".git/info/exclude")
	for _, dir := range []string{source, foreign} {
		write(t, dir, ".git/info/exclude", "sentinel\n")
	}
	if _, err := reviewFixture(t, source, versionOK, `["acr__example__routes__search"]`, ":", "treatment"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(source, ".git/info/exclude")); err != nil || string(data) != "sentinel\n" {
		t.Fatal("successful run changed the source exclude")
	}
	t.Setenv("GIT_DIR", filepath.Join(foreign, ".git"))
	pkg, _, err := loadSuite(cli.Invocation{}, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := install(t.Context(), filepath.Join(t.TempDir(), "template"), source, pkg, ""); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(exclude); err != nil || string(data) != "sentinel\n" {
		t.Error("template realization wrote foreign Git metadata")
	}
	for _, version := range []string{versionOK, "echo 2.1.313"} {
		_, err := reviewFixture(t, source, version, `["search"]`, ":", "treatment")
		if err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("redirect accepted or late refusal: %v", err)
		}
		data, err := os.ReadFile(exclude)
		if err != nil || string(data) != "sentinel\n" {
			t.Fatalf("foreign exclude changed: %v", err)
		}
	}
}

func TestNestedSnapshot(t *testing.T) {
	repo := t.TempDir()
	src := filepath.Join(repo, "package")
	if err := os.Rename(checkout(t, "a"), src); err != nil {
		t.Fatal(err)
	}
	write(t, src, ".gitattributes", "skills/** export-ignore\nevals/** export-ignore\n")
	commitFixture(t, repo)
	result, err := reviewFixture(t, src, versionOK, `["search"]`, ":", "treatment")
	if err != nil || result.Value.(*runReport).Invocations != 12 {
		t.Fatalf("nested package: %v", err)
	}
}

func TestSetupHelperStoppedOnRefusal(t *testing.T) {
	if os.Getenv("ACR_FIXTURE_HOLD_LOCK") == "1" {
		f, err := os.Open(os.Getenv("EVAL_HELPER_LOCK"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("ready", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(6 * time.Second)
		return
	}
	source := checkout(t, "a")
	commitFixture(t, source)
	lock := filepath.Join(t.TempDir(), "lifetime")
	write(t, filepath.Dir(lock), "lifetime", "")
	t.Setenv("EVAL_HELPER_LOCK", lock)
	t.Setenv("ACR_FIXTURE_EXE", os.Args[0])
	_, err := reviewFixture(t, source, `ACR_FIXTURE_HOLD_LOCK=1 "$ACR_FIXTURE_EXE" -test.run=^TestSetupHelperStoppedOnRefusal$ </dev/null >/dev/null 2>&1 &
until [ -f ready ]; do sleep 0.01; done
echo 2.1.313`, "[]", ":", "control")
	if err == nil || !strings.Contains(err.Error(), "2.1.314") {
		t.Fatalf("expected version refusal: %v", err)
	}
	f, err := os.Open(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	deadline := time.Now().Add(time.Second)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			t.Fatalf("version helper still holds its lifetime lock: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPublishOnlyPublicModels(t *testing.T) {
	dir := checkout(t, "a")
	commitFixture(t, dir)
	commit, err := head(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "evals", "results.json")
	private := "arn:aws:bedrock:us-west-2:123456789012:inference-profile/private"
	file := resultsFile{SchemaVersion: 1, Commit: commit, Agents: []publishedAgent{{ID: "one", Model: &private}, {ID: "two", Skill: new("search")}}}
	body, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "evals/results.json", string(body))
	for _, model := range []string{private, "claude-sonnet-4-6"} {
		if err := saveResults(t.Context(), dir, "evals", commit, "fixture", time.Unix(0, 0), &runReport{Agent: "three", Model: &model}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &file); err != nil {
			t.Fatal(err)
		}
		if len(file.Agents) != 2 || file.Agents[0].Model != nil || strings.Contains(string(data), private) {
			t.Fatalf("private or scoped result retained: %s", data)
		}
		got := file.Agents[1].Model
		if model == private && got != nil || model != private && (got == nil || *got != model) {
			t.Fatal("unexpected published model", got)
		}
	}
}

func TestCaseAliasedExecutable(t *testing.T) {
	if binary := os.Getenv("ACR_TEST_EVAL_BINARY"); binary != "" {
		if checkBinary(binary) == nil {
			t.Fatal("accepted binary under case alias of temp root")
		}
		return
	}
	parent := t.TempDir()
	write(t, parent, "temp/acr", "fixture")
	alias := filepath.Join(parent, "TEMP", "acr")
	if _, err := os.Stat(alias); errors.Is(err, os.ErrNotExist) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCaseAliasedExecutable$")
	cmd.Env = append(os.Environ(), "ACR_TEST_EVAL_BINARY="+alias, "TMPDIR="+filepath.Join(parent, "temp"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
}

func TestScratchOnlySolveAndJudge(t *testing.T) {
	src := checkout(t, "skills/search/a")
	commitFixture(t, src)
	outside := filepath.Join(t.TempDir(), "sentinel")
	t.Setenv("EVAL_FIXTURE_SENTINEL", outside)
	_, err := reviewFixture(t, src, versionOK, `["acr__example__routes__search"]`, ":", "treatment")
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("agent wrote outside scratch")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestFilteredRunPreservesAuthorFile(t *testing.T) {
	src := checkout(t, "skills/search/a")
	commitFixture(t, src)
	write(t, src, "evals/results.json", "existing author results")
	result, err := reviewFixture(t, src, versionOK, `["acr__example__routes__search"]`, ":", "treatment", "search")
	if err != nil || result.Value.(*runReport).Scenarios[0].Score.Lift == nil {
		t.Fatalf("filtered report: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(src, "evals/results.json"))
	if err != nil || string(data) != "existing author results" {
		t.Fatal("filtered run changed published results")
	}
}

func TestJudgeBoundsEnumerationBeforeReadingAnswers(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "000-answer", strings.Repeat("x", maxFileBytes+1))
	for i := range 1024 {
		write(t, dir, fmt.Sprintf("file-%04d", i), "")
	}
	_, err := judgePrompt(dir, "", scenario{}, "answer")
	if err == nil || !strings.Contains(err.Error(), "filesystem entries") {
		t.Fatalf("expected directory budget to stop enumeration before opening an answer: %v", err)
	}
}

func TestFilteredRunRejectsOmittedSibling(t *testing.T) {
	src := checkout(t, "skills/search/a")
	name := filepath.Join(src, "agent-plugin.yaml")
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	write(t, src, "agent-plugin.yaml", strings.Replace(string(data), "  hooks:", "    - id: sibling\n      path: skills/sibling\n  hooks:", 1))
	write(t, src, "skills/sibling/SKILL.md", "---\nname: other-command\ndescription: Other task.\n---\n")
	commitFixture(t, src)
	for _, name := range []string{"acr__example__routes__sibling", "other-command"} {
		result, err := reviewFixture(t, src, versionOK, `["acr__example__routes__search","`+name+`"]`, ":", "treatment", "search")
		var fail *cli.Error
		if !errors.As(err, &fail) || fail.Code != "eval_runner_unavailable" || len(result.Value.(*runReport).Scenarios[0].Runs) != 1 {
			t.Fatalf("accepted omitted sibling %q: %v", name, err)
		}
	}
}
