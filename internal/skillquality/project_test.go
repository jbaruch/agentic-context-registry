package skillquality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const lintableSkill = "---\nname: %s\ndescription: Demo.\n---\n"

// Run discovery and native fixtures with a private environment per invocation.
func TestMain(m *testing.M) {
	if len(os.Args) < 3 || os.Args[1] != "review-fixture" {
		os.Exit(m.Run())
	}
	ctx := context.Background()
	if os.Args[2] == "interrupt" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		go func() {
			<-ctx.Done()
			// A stuck native runner must fail the fixture instead of waiting forever.
			<-time.After(10 * time.Second)
			fmt.Fprintln(os.Stderr, "reviewer failed to exit after interruption")
			os.Exit(2)
		}()
	}
	os.Exit(cli.New(os.Stdout, os.Stderr, NewApplication(nil), cli.Build{}).WithTerminalProgress(os.Args[2] == "interactive").Run(ctx, os.Args[3:]))
}

func runReviewFixture(t *testing.T, bin, project, mode string, args ...string) (int, string, string) {
	t.Helper()
	return runFixtureCLI(t, bin, mode, nil, append([]string{"review", "--project", project, "--json"}, args...)...)
}

func runFixtureCLI(t *testing.T, bin, mode string, env []string, args ...string) (int, string, string) {
	t.Helper()
	argv := append([]string{"review-fixture", mode}, args...)
	cmd := exec.CommandContext(t.Context(), os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "PATH="+bin, "CURSOR_CONFIG_DIR="+filepath.Join(bin, "cursor-config"))
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func runQuality(t *testing.T, app cli.Application, project string, exit int, args ...string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	runner := cli.New(&stdout, &stderr, app, cli.Build{})
	if got := runner.Run(context.Background(), append(args, "--project", project)); got != exit {
		t.Fatalf("%v exited %d, want %d\nstdout: %s\nstderr: %s", args, got, exit, &stdout, &stderr)
	}
	return stdout.String(), stderr.String()
}

type qualityEnvelope struct {
	OK     bool `json:"ok"`
	Result struct {
		Skills []struct {
			Path   string          `json:"path"`
			Result json.RawMessage `json:"result"`
			Error  *skillError     `json:"error"`
		} `json:"skills"`
		Runners      []string `json:"runners"`
		Instructions string   `json:"instructions"`
	} `json:"result"`
	Error *skillError `json:"error"`
}

func decodeQuality(t *testing.T, stream string) qualityEnvelope {
	t.Helper()
	var out qualityEnvelope
	if err := json.Unmarshal([]byte(stream), &out); err != nil {
		t.Fatalf("invalid envelope: %v\n%s", err, stream)
	}
	return out
}

func TestProjectLintManifestInventory(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "agent-plugin.yaml"), `schemaVersion: 1
name: example/quality
version: 1.0.0
description: Skill fixtures
source: {repository: https://github.com/example/quality}
artifacts:
  rules:
    - {id: irrelevant, path: absent-rule.md}
  skills:
    - {id: zeta, path: custom/zeta}
    - {id: absent, path: custom/absent}
    - {id: alpha, path: custom/alpha}
    - {id: alpha-alias, path: custom/alpha}
`)
	writeFile(t, filepath.Join(project, "custom/zeta/SKILL.md"), fmt.Sprintf(lintableSkill, "zeta")+"[missing](missing.md)\n")
	writeFile(t, filepath.Join(project, "custom/alpha/SKILL.md"), fmt.Sprintf(lintableSkill, "alpha")+"[shared](../../shared.md)\n")
	writeFile(t, filepath.Join(project, "shared.md"), "shared")
	writeFile(t, filepath.Join(project, "skills/undeclared/SKILL.md"), "must not be linted")

	stdout, stderr := runQuality(t, application{}, project, 1, "lint", "--root", ".", "--json")
	out := decodeQuality(t, stderr)
	rows := out.Result.Skills
	if stdout != "" || out.OK || out.Error == nil || out.Error.Code != "skill_lint_failed" || len(rows) != 3 ||
		rows[0].Path != "custom/absent/SKILL.md" || rows[0].Error == nil || rows[0].Error.Code != "skill_read_failed" ||
		rows[1].Path != "custom/alpha/SKILL.md" || rows[1].Error != nil || !bytes.Contains(rows[1].Result, []byte(`"findings":[]`)) ||
		rows[2].Path != "custom/zeta/SKILL.md" || rows[2].Error == nil || rows[2].Error.Code != "skill_lint_failed" ||
		!bytes.Contains(rows[2].Result, []byte(`"missing_reference"`)) {
		t.Fatalf("unexpected lint result: %s", stderr)
	}
	stdout, stderr = runQuality(t, application{}, project, 1, "lint")
	if stdout != "" || strings.Count(stderr, "custom/zeta/SKILL.md") != 1 || !strings.Contains(stderr, "findings") ||
		!strings.Contains(stderr, "skill_read_failed") || !strings.Contains(stderr, "missing_reference") {
		t.Fatalf("missing lint summary or findings: %q / %q", stdout, stderr)
	}
	_, stderr = runQuality(t, application{}, project, 1, "lint", "--root", "custom/zeta")
	if !strings.Contains(stderr, "Skills checked: 1.") {
		t.Errorf("counted unread skills: %s", stderr)
	}
	for _, path := range []string{"custom/alpha/SKILL.md", "custom/absent/SKILL.md", "custom/zeta/SKILL.md"} {
		if strings.Count(stderr, path) != 1 {
			t.Errorf("expected one %s in mixed lint results: %s", path, stderr)
		}
	}
}

func TestProjectLintFallbackAndInvalidManifest(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "nested/skills/beta/SKILL.md"), fmt.Sprintf(lintableSkill, "beta"))
	for _, dir := range []string{".agents/skills", "app/vendor"} {
		writeFile(t, filepath.Join(project, dir, "excluded", "SKILL.md"), "must not be linted")
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "SKILL.md"), "must not be linted")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(project, "external")); err != nil {
			t.Fatal(err)
		}
	}
	stdout, stderr := runQuality(t, application{}, project, 0, "lint", "--json")
	out := decodeQuality(t, stdout)
	if rows := out.Result.Skills; !out.OK || stderr != "" || len(rows) != 1 || rows[0].Path != "nested/skills/beta/SKILL.md" {
		t.Fatalf("unexpected fallback result: %q / %q", stdout, stderr)
	}
	writeFile(t, filepath.Join(project, "agent-plugin.yaml"), "malformed: [")
	stdout, stderr = runQuality(t, application{}, project, 1, "lint", "--json")
	if out := decodeQuality(t, stderr); stdout != "" || out.Error == nil || out.Error.Code != "skill_discovery_failed" || len(out.Result.Skills) != 0 {
		t.Fatalf("invalid manifest fell back to discovery: %q / %q", stdout, stderr)
	}
}

func TestProjectReviewDoesNotFollowDeclaredDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require additional privileges")
	}
	project, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "demo/SKILL.md"), reviewSkill)
	if err := os.Symlink(outside, filepath.Join(project, "skills")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(project, "agent-plugin.yaml"), `schemaVersion: 1
name: example/quality
version: 1.0.0
source: {repository: https://github.com/example/quality}
artifacts:
  skills:
    - {id: demo, path: skills/demo}
`)
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		t.Fatal("sent text from a symlinked skill directory to the runner")
		return nil, "", nil
	})}
	_, stderr := runQuality(t, app, project, 1, "review", "--runner", "claude", "--json")
	if rows := decodeQuality(t, stderr).Result.Skills; len(rows) != 1 ||
		rows[0].Path != "skills/demo/SKILL.md" || rows[0].Error == nil || rows[0].Error.Code != "skill_read_failed" {
		t.Fatalf("symlink refusal missing: %s", stderr)
	}
}

func TestEmptyProjectInventory(t *testing.T) {
	project := t.TempDir()
	stdout, stderr := runQuality(t, application{}, project, 0, "lint", "--json")
	out := decodeQuality(t, stdout)
	if !out.OK || out.Result.Skills == nil || len(out.Result.Skills) != 0 || stderr != "" {
		t.Fatalf("expected an empty result: %q / %q", stdout, stderr)
	}
}

func TestCancelledProjectReviewDoesNotStartAnotherSkill(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "alpha/SKILL.md"), reviewSkill)
	writeFile(t, filepath.Join(project, "beta/SKILL.md"), reviewSkill)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		calls++
		cancel()
		return nil, "", context.Canceled
	})}
	var stdout, stderr bytes.Buffer
	runner := cli.New(&stdout, &stderr, app, cli.Build{})
	exit := runner.Run(ctx, []string{"review", "--project", project, "--runner", "claude", "--json"})
	rows := decodeQuality(t, stderr.String()).Result.Skills
	if exit != 1 || stdout.Len() != 0 || calls != 1 || len(rows) != 2 ||
		rows[1].Path != "beta/SKILL.md" || rows[1].Error == nil || rows[1].Error.Code != "skill_operation_cancelled" {
		t.Fatalf("cancelled review, exit %d and %d runner calls: %s", exit, calls, &stderr)
	}
}

func TestProjectReviewContinuesAfterSkillFailures(t *testing.T) {
	project := t.TempDir()
	for _, name := range []string{"unreadable", "alpha", "beta", "zeta"} {
		skill := reviewSkill + name
		if name == "unreadable" {
			skill = "\xff"
		}
		writeFile(t, filepath.Join(project, name, "SKILL.md"), skill)
	}
	var prompts []string
	app := application{runner: fakeReview(func(_ context.Context, prompt []byte) ([]byte, string, error) {
		_, evidence, _ := bytes.Cut(prompt, []byte("\n"))
		var input struct {
			Skill []sourceLine `json:"skill_lines"`
		}
		if err := json.Unmarshal(evidence, &input); err != nil || len(input.Skill) == 0 {
			t.Fatalf("expected numbered skill lines: %v", err)
		}
		name := input.Skill[len(input.Skill)-1].Text
		prompts = append(prompts, name)
		switch name {
		case "alpha":
			return nil, "", context.DeadlineExceeded
		case "beta":
			return []byte("not a review"), "fake-model", nil
		default:
			return []byte(goodAnswer), "fake-model", nil
		}
	})}
	stdout, stderr := runQuality(t, app, project, 1, "review", "--runner", "claude", "--json")
	out := decodeQuality(t, stderr)
	rows := out.Result.Skills
	if stdout != "" || out.OK || out.Error == nil || out.Error.Code != "skill_review_failed" || len(rows) != 4 ||
		!reflect.DeepEqual(prompts, []string{"alpha", "beta", "zeta"}) {
		t.Fatalf("unexpected review: %q / %q, runner calls: %v", stdout, stderr, prompts)
	}
	expected := []struct{ path, code string }{
		{"alpha/SKILL.md", "review_runner_unavailable"},
		{"beta/SKILL.md", "review_response_invalid"},
		{"unreadable/SKILL.md", "skill_read_failed"},
	}
	for i, want := range expected {
		if rows[i].Path != want.path || rows[i].Error == nil || rows[i].Error.Code != want.code || rows[i].Result != nil {
			t.Fatalf("wrong error row: %s", stderr)
		}
	}
	if rows[3].Path != "zeta/SKILL.md" || rows[3].Error != nil || !bytes.Contains(rows[3].Result, []byte(`"total":9`)) {
		t.Fatalf("missing completed review: %s", stderr)
	}
	stdout, stderr = runQuality(t, app, project, 0, "review", "zeta", "--runner", "claude")
	if stderr != "" || !strings.Contains(stdout, "STATUS") || !strings.Contains(stdout, "9/16") || !strings.Contains(stdout, "Highest-value change") {
		t.Fatalf("missing human table or review details: %q / %q", stdout, stderr)
	}
}

func TestReviewWithoutRunnerOnlyDetectsExecutables(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "agent-plugin.yaml"), "invalid: [")
	bin := t.TempDir()
	env := []string{"PATHEXT=.EXE"}
	codex := filepath.Join(bin, "codex")
	codexContent := "#!/bin/bash\nset -euo pipefail\nprintf 'invoked\\n' > \"$0.invoked\"\n"
	if runtime.GOOS == "windows" {
		codex += ".exe"
		codexContent = "not a program"
	}
	if err := os.WriteFile(codex, []byte(codexContent), 0o700); err != nil {
		t.Fatal(err)
	}
	exit, stdout, stderr := runFixtureCLI(t, bin, "", env, "review", "--project", project, "--json")
	out := decodeQuality(t, stdout)
	if exit != 0 || !out.OK || stderr != "" || !reflect.DeepEqual(out.Result.Runners, []string{"codex"}) ||
		!strings.Contains(out.Result.Instructions, "--runner codex") {
		t.Fatalf("unexpected empty runner list: %q / %q", stdout, stderr)
	}
	demo := t.TempDir()
	writeFile(t, filepath.Join(demo, "demo", "SKILL.md"), reviewSkill)
	exit, stdout, stderr = runFixtureCLI(t, bin, "", env, "review", "--project", demo, "demo", "--runner", "claude", "--json")
	if exit != 1 || stdout != "" || !strings.Contains(stderr, `"code":"review_runner_unavailable"`) {
		t.Fatalf("missing Claude executable: %q / %q", stdout, stderr)
	}
	executable := filepath.Join(bin, "claude")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}

	content := "not a program"
	if runtime.GOOS != "windows" {
		content = "#!/bin/bash\nset -euo pipefail\nprintf '%s\\n' \"$*\" > \"$0.invoked\"\n"
	}
	if err := os.WriteFile(executable, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	exit, stdout, stderr = runFixtureCLI(t, bin, "", env, "review", "--project", project, "nonexistent", "--json")
	out = decodeQuality(t, stdout)
	if exit != 0 || !out.OK || stderr != "" || !reflect.DeepEqual(out.Result.Runners, []string{"claude-code", "codex"}) ||
		!strings.Contains(out.Result.Instructions, "--runner claude") {
		t.Fatalf("unexpected runner list: %q / %q", stdout, stderr)
	}
	exit, stdout, stderr = runFixtureCLI(t, bin, "", env, "review", "--project", project)
	if exit != 0 || stderr != "" || !strings.Contains(stdout, "Detected review runners: claude") || !strings.Contains(stdout, "--runner claude") {
		t.Fatalf("missing runner selection text: %q / %q", stdout, stderr)
	}
	if _, err := os.Stat(executable + ".invoked"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Claude Code was invoked or the invocation marker could not be checked: %v", err)
	}
	if _, err := os.Stat(codex + ".invoked"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Codex was invoked or its marker could not be checked: %v", err)
	}
}

func TestProjectReviewLimitBeforeLaunch(t *testing.T) {
	project := t.TempDir()
	for i := range 100 {
		writeFile(t, filepath.Join(project, fmt.Sprint(i), "SKILL.md"), reviewSkill)
	}
	calls := 0
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		calls++
		return []byte(goodAnswer), "fixture", nil
	})}
	runQuality(t, app, project, 0, "review", "--runner", "claude")
	if calls != 100 {
		t.Fatalf("expected 100 reviews, got %d", calls)
	}
	writeFile(t, filepath.Join(project, "100", "SKILL.md"), reviewSkill)
	calls = 0
	for _, runner := range []string{"claude", "claude-code", "codex", "cursor", "grok", "antigravity", "copilot"} {
		_, stderr := runQuality(t, app, project, 1, "review", "--runner", runner, "--json")
		if calls != 0 || !strings.Contains(stderr, "pass a skill path") || !strings.Contains(stderr, "100") {
			t.Fatalf("%s launched %d reviews: %s", runner, calls, stderr)
		}
	}
	runQuality(t, app, project, 0, "review", "100", "--runner", "claude")
	if calls != 1 {
		t.Fatalf("explicit skill: got %d reviews", calls)
	}
}

func TestAuthorDiagnostics(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "demo", "SKILL.md"), "---\nname: demo\n# a\n# b\n# c\ndescription: ''\n---\n")
	_, errout := runQuality(t, application{}, dir, 1, "lint", "--root", ".", "--max-lines", "5")
	if !strings.Contains(errout, string(diagnostic.ShellCommand("acr", "lint", "--project", dir, "--root", ".", "--max-lines", "5"))) {
		t.Errorf("lint retry: %s", errout)
	}
	if !strings.Contains(errout, "line 6") || strings.Count(errout, "demo/SKILL.md") != 1 || !strings.Contains(errout, "when to use") {
		t.Errorf("lint: %s", errout)
	}
	exit, out, diag := runFixtureCLI(t, bin, "", nil, "review", "demo", "--project", dir)
	want := "To review only \"demo\", run acr review --runner claude-code --project " + diagnostic.SingleQuote(dir) + " -- demo"
	if exit != 0 || !strings.Contains(out, "Install claude") || !strings.Contains(out, "PATH") || !strings.Contains(out, "No review ran") || !strings.Contains(out, want) {
		t.Errorf("discovery: %d %s %s", exit, out, diag)
	}
	writeFile(t, filepath.Join(dir, "other", "SKILL.md"), reviewSkill)
	exit, _, diag = runFixtureCLI(t, bin, "interactive", nil, "review", "--runner", "codex", "--project", dir)
	if exit != 1 || strings.Contains(diag, "Reviewing") || strings.Count(diag, "to PATH using an absolute path") != 1 || !strings.Contains(diag, "0 of 2") || !strings.Contains(diag, "acr review --runner codex --project "+diagnostic.SingleQuote(dir)) {
		t.Errorf("missing runner: %d %s", exit, diag)
	}
	exit, _, diag = runReviewFixture(t, bin, dir, "", "--runner", "codex")
	if exit != 1 || strings.Count(diag, "review_runner_unavailable") != 2 {
		t.Errorf("lost rows: %d %s", exit, diag)
	}
	writeFile(t, filepath.Join(dir, "other", "SKILL.md"), " \n")
	exit, _, diag = runFixtureCLI(t, bin, "", nil, "review", "--runner", "codex", "--project", dir)
	if exit != 1 || !strings.Contains(diag, "other/SKILL.md") || !strings.Contains(diag, "provide nonempty skill text") || strings.Count(diag, "to PATH") != 1 {
		t.Errorf("missing file repair: %d %s", exit, diag)
	}
	exit, _, diag = runReviewFixture(t, bin, dir, "", "--runner", "codex")
	rows := decodeQuality(t, diag).Result.Skills
	if exit != 1 || len(rows) != 2 || rows[1].Path != "other/SKILL.md" || rows[1].Error == nil || rows[1].Error.Code != "skill_read_failed" || !strings.Contains(rows[1].Error.Message, "provide nonempty skill text") {
		t.Errorf("missing file error row: %d %s", exit, diag)
	}
	writeFile(t, filepath.Join(dir, "alpha", "SKILL.md"), " ")
	writeFile(t, filepath.Join(dir, "other", "SKILL.md"), reviewSkill)
	exit, _, diag = runFixtureCLI(t, bin, "", nil, "review", "--runner", "claude", "--project", dir)
	if exit != 1 || !strings.Contains(diag, "alpha/SKILL.md") || !strings.Contains(diag, "provide nonempty skill text") ||
		strings.Count(diag, "demo/SKILL.md: not reviewed") != 1 || strings.Count(diag, "other/SKILL.md: not reviewed") != 1 ||
		strings.Count(diag, "0 of 3 skills reviewed") != 1 || strings.Count(diag, "claude unavailable") != 1 || strings.Contains(diag, "review_runner_unavailable") {
		t.Errorf("missing runner after empty skill: %d %s", exit, diag)
	}
	writeFile(t, filepath.Join(dir, "agent-plugin.yaml"), "name: [\nfoo: [\n")
	for _, args := range [][]string{{"lint"}, {"lint", "--json"}} {
		_, errout = runQuality(t, application{}, dir, 1, args...)
		if !strings.Contains(errout, "line") || !strings.Contains(errout, "expected") || strings.Contains(errout, "truncated") || !strings.Contains(errout, "acr lint --project") {
			t.Errorf("manifest: %s", errout)
		}
	}
}

func TestReviewStartsBeforeRunnerReturns(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "demo", "SKILL.md"), reviewSkill)
	var out, progress bytes.Buffer
	called := false
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		called = true
		for _, want := range []string{"Reviewing 1 of 1", "demo/SKILL.md", "with codex"} {
			if !strings.Contains(progress.String(), want) {
				t.Errorf("missing %q before review: %s", want, &progress)
			}
		}
		return []byte(goodAnswer), "fixture-model", nil
	})}
	runner := cli.New(&out, &progress, app, cli.Build{Version: "test"})
	if code := runner.WithTerminalProgress(true).Run(t.Context(), []string{"review", "--project", dir, "--runner", "codex"}); code != 0 || !called {
		t.Fatalf("review exit %d: %s", code, &progress)
	}
}

func TestReviewProgressWriteFailurePreventsLaunch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "SKILL.md"), reviewSkill)
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		t.Fatal("review started after progress output failed")
		return nil, "", nil
	})}
	_, err := app.Execute(t.Context(), cli.Invocation{
		Command: cli.CommandReview, ProjectDirectory: dir, SkillPath: ".", SkillReviewRunner: "codex",
		Progress: func(string) error { return os.ErrClosed },
	})
	failure, ok := errors.AsType[*cli.Error](err)
	if !ok || failure.Code != "output_failed" || !errors.Is(err, os.ErrClosed) || !strings.Contains(failure.Message, "stderr") {
		t.Fatalf("progress write failure: %v", err)
	}
}
