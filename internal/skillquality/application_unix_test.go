//go:build !windows

package skillquality

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

func TestExplicitClaudeReviewUsesNativeRunner(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	result, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "result": withSections(`[{"start":1,"needed":"yes","end":5}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	initEvent := strings.Replace(claudeInit, "fixture-model", "claude-sonnet-4-6[1m]", 1)
	path := claudeScript(t, "printf '%s\\n' \"$@\" > \"$0.args\"\n/bin/cat > /dev/null\nprintf '%s\\n' '"+initEvent+"'\n/bin/cat \"$0.result\"\nexit 17\n")
	writeFile(t, path+".result", string(result))
	exit, stdout, stderr := runReviewFixture(t, filepath.Dir(path), project, "", "--model", "sonnet[1m]", "--runner", "claude")
	args, err := os.ReadFile(path + ".args")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "\n--model\nsonnet[1m]\n") {
		t.Fatalf("missing model arguments: %q", args)
	}
	out := decodeQuality(t, stdout)
	if exit != 0 || stderr != "" || !out.OK || len(out.Result.Skills) != 1 || out.Result.Skills[0].Path != "demo/SKILL.md" ||
		!strings.Contains(stdout, `"runner":"claude"`) || !strings.Contains(stdout, `"model":"claude-sonnet-4-6[1m]"`) {
		t.Fatalf("explicit native review: %q / %q", stdout, stderr)
	}
	var resultRow reviewResult
	if err := json.Unmarshal(out.Result.Skills[0].Result, &resultRow); err != nil {
		t.Fatal(err)
	}
	assertFixtureScores(t, resultRow)
	if resultRow.ExitWarning != "The CLI then exited with an error." || !strings.Contains(stdout, `"ignored_extra_properties":["end"]`) {
		t.Fatal(stdout)
	}
}

func symlinkProject(t *testing.T) (string, string) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "owner's work")
	writeFile(t, filepath.Join(work, "store/team/second/SKILL.md"), reviewSkill)
	if err := os.Mkdir(filepath.Join(work, "store/branch"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("store/branch", filepath.Join(work, "linked")); err != nil {
		t.Fatal(err)
	}
	return work + "/linked/../team", filepath.Join(work, "team")
}

func TestReviewRetryKeepsProjectAcrossSymlink(t *testing.T) {
	project, team := symlinkProject(t)
	writeFile(t, filepath.Join(team, "first/SKILL.md"), reviewSkill)
	app := application{runner: fakeReview(func(context.Context, []byte) ([]byte, string, error) {
		return nil, "", errors.New("runner not installed")
	})}
	for _, path := range [][]string{nil, {"first"}} {
		args := append([]string{"review", "--runner", "claude", "--json"}, path...)
		_, stderr := runQuality(t, app, project, 1, args...)
		message := decodeQuality(t, stderr).Error.Message
		if !strings.Contains(message, "--project "+diagnostic.SingleQuote(team)) || !strings.Contains(stderr, "runner not installed") {
			t.Errorf("retry for %v changed the project: %s", path, stderr)
		}
	}
}

func TestLintUsesSkillProjectAcrossSymlink(t *testing.T) {
	project, team := symlinkProject(t)
	writeFile(t, filepath.Join(team, "demo/SKILL.md"), "---\nname: demo\ndescription: Demo.\n---\n`scripts/check.sh`\n")
	writeFile(t, filepath.Join(team, "scripts/check.sh"), "")
	exit, out, stderr := runFixtureCLI(t, t.TempDir(), "", nil, "lint", "--project", project, "demo")
	if exit != 0 || !strings.Contains(out, "demo") || !strings.Contains(out, "ok") {
		t.Fatalf("clean lint: %d %q %s", exit, out, stderr)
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

func TestClaudeReviewWithInheritedStderr(t *testing.T) {
	path := claudeScript(t, `
/bin/cat >/dev/null
printf '%s\n' '`+claudeInit+`' '{"type":"result","subtype":"success","is_error":false,"result":"{}"}'
/bin/cat "$0.fifo" >/dev/null &
`)
	fifo := path + ".fifo"
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// The child holds stderr until a writer opens and closes the FIFO.
	t.Cleanup(func() {
		for range 1000 {
			writer, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				_ = writer.Close()
				return
			}
			if !errors.Is(err, syscall.ENXIO) {
				t.Errorf("release child: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("child never opened the FIFO")
	})
	var stream agentReview
	err := runNativeReview(t.Context(), nil, "claude", path, nil, nil, &stream)
	if err != nil || stream.exit != nil || stream.streamErr != nil || !stream.done || stream.text != "{}" || stream.model != "fixture-model" {
		t.Fatalf("completed review lost: response=%q model=%q err=%v", stream.text, stream.model, err)
	}
}
