//go:build !windows

package skillquality

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestExplicitClaudeReviewUsesNativeRunner(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	result, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "result": goodAnswer,
	})
	if err != nil {
		t.Fatal(err)
	}
	initEvent := strings.Replace(claudeInit, "fixture-model", "claude-sonnet-4-6[1m]", 1)
	_, path := fakeClaude(t, "printf '%s\\n' \"$@\" > \"$0.args\"\n/bin/cat > /dev/null\nprintf '%s\\n' '"+initEvent+"'\n/bin/cat \"$0.result\"\n")
	t.Setenv("PATH", filepath.Dir(path))
	writeFile(t, path+".result", string(result))
	app := NewApplication(nil)
	stdout, stderr := runQuality(t, app, project, 0, "review", "--model", "sonnet[1m]", "--runner", "claude", "--json")
	args, err := os.ReadFile(path + ".args")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "\n--model\nsonnet[1m]\n") {
		t.Fatalf("missing model arguments: %q", args)
	}
	out := decodeQuality(t, stdout)
	if stderr != "" || !out.OK || len(out.Result.Skills) != 1 || out.Result.Skills[0].Path != "demo/SKILL.md" ||
		!strings.Contains(stdout, `"runner":"claude"`) || !strings.Contains(stdout, `"model":"claude-sonnet-4-6[1m]"`) {
		t.Fatalf("explicit native review: %q / %q", stdout, stderr)
	}
}

func TestReviewRetryKeepsProjectAcrossSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	work, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, "team/first/SKILL.md", reviewSkill)
	writeFile(t, "store/team/second/SKILL.md", reviewSkill)
	if err := os.Mkdir("store/branch", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("store/branch", "linked"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	for _, path := range [][]string{nil, {"first"}} {
		args := append([]string{"review", "--runner", "grok", "--json"}, path...)
		_, stderr := runQuality(t, NewApplication(nil), "linked/../team", 1, args...)
		message := decodeQuality(t, stderr).Error.Message
		if !strings.Contains(message, "--project '"+work+"/team'") || !strings.Contains(stderr, "grok unavailable") {
			t.Errorf("retry for %v changed the project: %s", path, stderr)
		}
	}
}

func TestLintDoesNotFollowExternalSymlinks(t *testing.T) {
	project := t.TempDir()
	external := filepath.Join(t.TempDir(), "external.md")
	writeFile(t, external, "not inspected")
	skill := filepath.Join(project, "demo", "SKILL.md")
	writeFile(t, skill, "---\nname: demo\ndescription: Demo\nscript: link.md\n---\n[link](link.md)\n")
	if err := os.Symlink(external, filepath.Join(project, "demo", "link.md")); err != nil {
		t.Fatal(err)
	}
	got, err := lintSkill(cli.Invocation{ProjectDirectory: project, SkillPath: "demo"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	findings := got.Value.(lintResult).Findings
	if len(findings) != 3 || findings[1].Level != "not_checked" || findings[2].Level != "not_checked" {
		t.Fatalf("outside symlinks were inspected: %+v", findings)
	}
	alias := filepath.Join(project, "alias")
	if err := os.Mkdir(alias, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(skill, filepath.Join(alias, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := lintSkill(cli.Invocation{ProjectDirectory: project, SkillPath: alias}, nil, nil); err == nil {
		t.Fatal("accepted symlinked SKILL.md")
	}
}
