package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBundledSkillLifecycle(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("skill lifecycle is available on Unix")
	}
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-config"))
	t.Setenv("PATH", "")
	t.Chdir(project)

	type item struct {
		Agent  string `json:"agent"`
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	run := func(wantExit int, want []item, args ...string) {
		t.Helper()
		stdout, stderr, exit := runDocsCLI(nil, append(append([]string{"skill"}, args...), "--json")...)
		if exit != wantExit {
			t.Fatalf("%v: exit=%d want=%d, stdout=%s stderr=%s", args, exit, wantExit, stdout, stderr)
		}
		var envelope struct {
			OK     bool
			Result struct{ Agents []item }
		}
		if err := json.Unmarshal([]byte(stdout), &envelope); err != nil || envelope.OK != (wantExit == 0) || !slices.Equal(envelope.Result.Agents, want) {
			t.Fatalf("%v: stdout=%s stderr=%s, want %+v (decode: %v)", args, stdout, stderr, want, err)
		}
	}
	claude := filepath.Join(home, "claude-config", "skills", "acr")
	shared := filepath.Join(home, ".agents", "skills", "acr")
	run(0, []item{{"claude-code", claude, "installed"}}, "setup", "--agent", "claude-code", "--dry-run")
	if _, err := os.Lstat(filepath.Dir(filepath.Dir(claude))); !os.IsNotExist(err) {
		t.Fatalf("dry run created config: %v", err)
	}
	writeProjectText(t, home, "claude-config/skills/acr/SKILL.md", "---\nname: acr\ndescription: A personal skill\n---\n\n# Personal\n")
	run(4, []item{{"claude-code", claude, "foreign"}}, "setup", "--agent", "claude-code")
	run(0, []item{{"claude-code", claude, "foreign"}}, "remove", "--agent", "claude-code")
	if got := readProjectText(t, claude, "SKILL.md"); !strings.Contains(got, "# Personal") {
		t.Fatalf("foreign contents changed: %q", got)
	}
	run(0, []item{{"claude-code", claude, "updated"}}, "setup", "--agent", "claude-code", "--force")
	run(0, []item{{"claude-code", claude, "unchanged"}}, "setup", "--agent", "claude-code")
	run(0, []item{{"claude-code", claude, "removed"}}, "remove", "--agent", "claude-code", "--dry-run")
	run(0, []item{{"claude-code", claude, "current"}}, "status", "--agent", "claude-code")
	run(0, []item{{"claude-code", claude, "removed"}}, "remove", "--agent", "claude-code")

	for _, dir := range []string{".codex", ".copilot"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run(0, []item{{"codex", shared, "installed"}, {"copilot", shared, "installed"}}, "setup")
	show, _, exit := runDocsCLI(nil, "skill", "show")
	if got := readProjectText(t, shared, "SKILL.md"); exit != 0 || got != show {
		t.Fatalf("installed skill does not match show output, exit=%d", exit)
	}
	writeProjectText(t, shared, "references/cli.md", "changed")
	run(0, []item{{"codex", shared, "outdated"}, {"copilot", shared, "outdated"}}, "status")
	run(0, []item{{"codex", shared, "updated"}, {"copilot", shared, "updated"}}, "setup")
	writeProjectText(t, shared, "SKILL.md", strings.Replace(show, "acr-version:", "acr-version: old #", 1))
	run(0, []item{{"codex", shared, "outdated"}, {"copilot", shared, "outdated"}}, "status")
	run(0, []item{{"codex", shared, "removed"}, {"copilot", shared, "removed"}}, "remove")
	run(0, []item{{"codex", shared, "missing"}, {"copilot", shared, "missing"}}, "status")

	codexHome := filepath.Join(home, "codex-config")
	t.Setenv("CODEX_HOME", codexHome)
	run(0, []item{{"codex", filepath.Join(codexHome, "skills", "acr"), "installed"}}, "setup", "--agent", "codex")

	writeProjectText(t, project, "agents.yaml", "schemaVersion: 2\nagents: [cursor]\n")
	cursor := filepath.Join(project, ".cursor", "skills", "acr")
	run(0, []item{{"cursor", cursor, "installed"}}, "setup", "--project")
	if stdout, stderr, exit := runDocsCLI(nil, "lint", cursor); exit != 0 {
		t.Fatalf("lint failed: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	run(0, []item{{"cursor", cursor, "current"}}, "status", "--project")
	run(0, []item{{"cursor", cursor, "removed"}}, "remove", "--project")
	run(0, []item{{"codex", filepath.Join(project, ".codex", "skills", "acr"), "installed"}}, "setup", "--project", "--agent", "codex")
}

func skillJourneys() []journeyCase {
	var cases []journeyCase
	for _, test := range []struct {
		subcommand string
		refusal    string
	}{
		{"show", "--json"},
		{"setup", "--project=elsewhere"},
		{"status", "--dry-run"},
		{"remove", "--force"},
	} {
		leaf := "skill " + test.subcommand
		cases = append(cases, journeyCase{leaf: leaf, name: "bundled-skill", kind: journeySuccess, run: func(t *testing.T) int {
			binary := journeyBuiltBinary(t)
			project := newJourneyProject(t, nil)
			t.Setenv("CODEX_HOME", "")
			home := os.Getenv("HOME")
			path := filepath.Join(home, ".agents", "skills", "acr")
			run := func(subcommand string) string {
				return project.runBinaryBare(binary, 0, "skill", subcommand, "--agent", "codex").stdout
			}
			switch test.subcommand {
			case "show":
				before := snapshotProjectTree(t, home)
				shown := project.runBinaryBare(binary, 0, "skill", "show").stdout
				if !strings.Contains(shown, "acr-version: \""+fixtureBuildVersion+"\"") {
					t.Fatalf("show did not embed the build version: %s", shown)
				}
				assertTreeUnchanged(t, before, home, "acr skill show")
			case "setup":
				if output := run("setup"); !strings.Contains(output, "codex: installed") {
					t.Fatalf("setup did not report an install: %s", output)
				}
				if text := readProjectText(t, path, "references/cli.md"); !strings.Contains(text, "## acr skill setup") {
					t.Fatalf("setup did not write the bundled reference: %s", text)
				}
			case "status":
				run("setup")
				if output := run("status"); !strings.Contains(output, "codex: current") {
					t.Fatalf("status did not report the installed copy: %s", output)
				}
			case "remove":
				run("setup")
				if output := run("remove"); !strings.Contains(output, "codex: removed") {
					t.Fatalf("remove did not report a removal: %s", output)
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("remove left the skill: %v", err)
				}
			}
			return 1
		}}, journeyCase{leaf: leaf, name: "unsupported-option", kind: journeyRefusal, run: func(t *testing.T) int {
			binary := journeyBuiltBinary(t)
			project := newJourneyProject(t, nil)
			got := project.runBinaryBare(binary, 2, "skill", test.subcommand, test.refusal)
			if got.stdout != "" || !strings.Contains(got.stderr, "acr skill") {
				t.Fatalf("expected a skill usage diagnostic, got stdout=%q stderr=%q", got.stdout, got.stderr)
			}
			return 1
		}})
	}
	return cases
}
