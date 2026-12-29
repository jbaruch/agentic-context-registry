//go:build !windows

package skillquality

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

func TestUnavailableReviewModel(t *testing.T) {
	project := filepath.Join(t.TempDir(), "owner's project")
	writeFile(t, filepath.Join(project, "my skill", "SKILL.md"), reviewSkill)
	fakeClaude(t, "/bin/cat >/dev/null\nexit 1\n")
	quotedProject := strings.ReplaceAll(project, "'", "'\"'\"'")
	for _, tc := range []struct {
		name string
		args []string
		exit int
		want string
	}{
		{"missing runner", []string{"my skill", "--model", "sonnet[1m]", "--json"}, 2,
			"acr review --runner claude --model 'sonnet[1m]' --json --project '" + quotedProject + "' -- 'my skill'"},
		{"single refusal", []string{"my skill", "--runner", "claude", "--model", "a;$b"}, 1,
			"acr review --runner claude --model 'a;$b' --project '" + quotedProject + "' -- 'my skill'"},
		{"project refusal", []string{"--runner", "claude", "--model", "unavailable", "--json"}, 1,
			"acr review --runner claude --model unavailable --json --project '" + quotedProject + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr := runQuality(t, NewApplication(nil), project, tc.exit, append([]string{"review"}, tc.args...)...)
			if slices.Contains(tc.args, "--json") {
				stderr = decodeQuality(t, stderr).Error.Message
			}
			if !strings.HasSuffix(strings.TrimSpace(stderr), tc.want) {
				t.Fatalf("want retry %q in %s", tc.want, stderr)
			}
		})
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
