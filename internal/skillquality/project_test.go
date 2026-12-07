package skillquality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const lintableSkill = "---\nname: %s\ndescription: Demo.\n---\n"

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
	if stdout != "" || !strings.Contains(stderr, "SKILL") || !strings.Contains(stderr, "STATUS") ||
		!strings.Contains(stderr, "skill_read_failed") || !strings.Contains(stderr, "missing_reference") {
		t.Fatalf("missing lint table or findings: %q / %q", stdout, stderr)
	}
}

func TestProjectLintFallbackAndInvalidManifest(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "nested/skills/beta/SKILL.md"), fmt.Sprintf(lintableSkill, "beta"))
	for _, dir := range []string{".agents/skills", ".codex/skills", ".claude/skills", ".cursor/skills", ".tessl/plugins", "app/vendor", "app/node_modules", "app/build", "dist"} {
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
	for _, manifest := range []string{
		"malformed: [",
		"schemaVersion: 1\n",
		"schemaVersion: 1\nname: Invalid\nversion: 1.0.0\nsource: {repository: https://github.com/example/quality}\n",
		"schemaVersion: 1\nname: example/quality\nversion: invalid\nsource: {repository: https://github.com/example/quality}\n",
		"schemaVersion: 1\nname: example/quality\nversion: 1.0.0\n",
		"schemaVersion: 1\nname: example/quality\nversion: 1.0.0\nsource: {repository: https://github.com/example/quality}\nartifacts: {}\n",
		"schemaVersion: 1\nname: example/quality\nversion: 1.0.0\nsource: {repository: https://github.com/example/other}\n",
		"schemaVersion: 1\nname: example/quality\nversion: 1.0.0\nsource: {repository: https://github.com/example/quality}\nartifacts:\n  skills:\n    - {id: escape, path: ../escape}\n",
	} {
		writeFile(t, filepath.Join(project, "agent-plugin.yaml"), manifest)
		stdout, stderr = runQuality(t, application{}, project, 1, "lint", "--json")
		if out := decodeQuality(t, stderr); stdout != "" || out.Error == nil || out.Error.Code != "skill_discovery_failed" || len(out.Result.Skills) != 0 {
			t.Fatalf("invalid manifest fell back to discovery: %q / %q", stdout, stderr)
		}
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
	for _, args := range [][]string{{"lint", "--json"}, {"review", "--runner", "claude", "--json"}} {
		stdout, stderr := runQuality(t, application{}, project, 0, args...)
		out := decodeQuality(t, stdout)
		if !out.OK || out.Result.Skills == nil || len(out.Result.Skills) != 0 || stderr != "" {
			t.Fatalf("expected an empty result: %q / %q", stdout, stderr)
		}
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
			return nil, "", errors.New("runner failure")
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
	t.Setenv("PATH", bin)
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		t.Fatal("review runner was called without explicit selection")
		return nil, "", nil
	})}
	stdout, stderr := runQuality(t, app, project, 0, "review", "--json")
	out := decodeQuality(t, stdout)
	if !out.OK || stderr != "" || !reflect.DeepEqual(out.Result.Runners, []string{}) ||
		!strings.Contains(out.Result.Instructions, "--runner claude") {
		t.Fatalf("unexpected empty runner list: %q / %q", stdout, stderr)
	}
	if runtime.GOOS == "windows" {
		t.Setenv("PATHEXT", ".EXE")
	}
	executable := filepath.Join(bin, "claude")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	t.Setenv("ACR_REVIEW_TEST_PROBE", filepath.Join(bin, "invocation"))
	content := "not a program"
	if runtime.GOOS != "windows" {
		content = "#!/bin/bash\nset -euo pipefail\nprintf '%s\\n' \"$*\" > \"$ACR_REVIEW_TEST_PROBE\"\n"
	}
	if err := os.WriteFile(executable, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr = runQuality(t, app, project, 0, "review", "nonexistent", "--json")
	out = decodeQuality(t, stdout)
	if !out.OK || stderr != "" || !reflect.DeepEqual(out.Result.Runners, []string{"claude"}) ||
		!strings.Contains(out.Result.Instructions, "--runner claude") {
		t.Fatalf("unexpected runner list: %q / %q", stdout, stderr)
	}
	stdout, stderr = runQuality(t, app, project, 0, "review")
	if stderr != "" || !strings.Contains(stdout, "Detected review runners: claude") || !strings.Contains(stdout, "--runner claude") {
		t.Fatalf("missing runner selection text: %q / %q", stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(bin, "invocation")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Claude Code was invoked or the invocation marker could not be checked: %v", err)
	}
}

func TestReviewDoesNotSelectOrFallBackToCodex(t *testing.T) {
	project, bin := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	t.Setenv("PATH", bin)
	name := "codex"
	content := "not a program"
	if runtime.GOOS == "windows" {
		name += ".exe"
		t.Setenv("PATHEXT", ".EXE")
	} else {
		content = "#!/bin/bash\nset -euo pipefail\nprintf 'invoked\\n' > \"$0.invoked\"\n"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(nil)
	stdout, stderr := runQuality(t, app, project, 0, "review", "--json")
	if out := decodeQuality(t, stdout); !out.OK || len(out.Result.Runners) != 0 || stderr != "" {
		t.Fatalf("unsupported executable was listed: %q / %q", stdout, stderr)
	}
	stdout, stderr = runQuality(t, app, project, 2, "review", "demo", "--runner", "codex", "--json")
	if stdout != "" || !strings.Contains(stderr, `"code":"usage"`) {
		t.Fatalf("unsupported explicit runner: %q / %q", stdout, stderr)
	}
	stdout, stderr = runQuality(t, app, project, 1, "review", "demo", "--runner", "claude", "--json")
	if stdout != "" || !strings.Contains(stderr, `"code":"review_runner_unavailable"`) {
		t.Fatalf("missing Claude executable: %q / %q", stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(bin, name+".invoked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsupported executable was invoked or its marker could not be checked: %v", err)
	}
}
