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
	_, path := fakeClaude(t, "printf '%s\\n' \"$@\" > \"$0.args\"\n/bin/cat > /dev/null\nprintf '%s\\n' '"+claudeInit+"'\n/bin/cat \"$0.result\"\n")
	writeFile(t, path+".result", string(result))
	app := NewApplication(nil)
	stdout, stderr := runQuality(t, app, project, 0, "review", "--model", "sonnet", "--runner", "claude", "--json")
	args, err := os.ReadFile(path + ".args")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "\n--model\nsonnet\n") {
		t.Fatalf("missing model arguments: %q", args)
	}
	out := decodeQuality(t, stdout)
	if stderr != "" || !out.OK || len(out.Result.Skills) != 1 || out.Result.Skills[0].Path != "demo/SKILL.md" ||
		!strings.Contains(stdout, `"runner":"claude"`) || !strings.Contains(stdout, `"model":"fixture-model"`) {
		t.Fatalf("explicit native review: %q / %q", stdout, stderr)
	}
}

func TestUnavailableReviewModel(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	fakeClaude(t, "/bin/cat >/dev/null\nexit 1\n")
	_, stderr := runQuality(t, NewApplication(nil), project, 1, "review", "demo", "--runner", "claude", "--model=unavailable", "--json")
	if !strings.Contains(stderr, `"code":"review_runner_unavailable"`) || !strings.Contains(stderr, "--model unavailable") {
		t.Fatalf("missing model advice: %s", stderr)
	}
	_, stderr = runQuality(t, NewApplication(nil), project, 1, "review", "--runner", "claude", "--model=unavailable", "--json")
	if !strings.Contains(stderr, "same project") || !strings.Contains(stderr, "--runner claude and --model unavailable") {
		t.Fatalf("missing project retry advice: %s", stderr)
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
