package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Skill project scope uses the caller's working directory.
func runSkillIn(t *testing.T, project string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), journeyBuiltBinary(t), args...)
	cmd.Dir = project
	// A shell sets PWD, which keeps the path as typed; macOS has TMPDIR behind a symlink.
	cmd.Env = append(environmentWith("PATH", ""), "PWD="+project)
	var out, diagnostics strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return out.String(), diagnostics.String(), cmd.ProcessState.ExitCode()
}

func TestSkillProjectSwitchAdvice(t *testing.T) {
	if os.PathSeparator == '\\' {
		_, diag, exit := runSkillIn(t, t.TempDir(), "skill", "setup", "--project", `C:\work`)
		if exit != 2 || !strings.Contains(diag, "acr skill show") || strings.Contains(diag, "cd ") {
			t.Fatalf("exit %d: %s", exit, diag)
		}
		return
	}
	root := t.TempDir()
	dir := "owner's project"
	child := filepath.Join(root, dir, "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(root, "owner's link")); err != nil {
		t.Fatal(err)
	}
	_, diag, exit := runSkillIn(t, root, "skill", "setup", "--project", "owner's link/..", "--agent", "cursor")
	_, command, found := strings.Cut(diag, "Run ")
	if exit != 2 || !found || !strings.Contains(diag, "switch") {
		t.Fatalf("exit %d: %s", exit, diag)
	}
	_, missing, exit := runSkillIn(t, root, "skill", "setup", "--project", "owner's link/../missing")
	if exit != 2 || !strings.Contains(missing, "usage: acr skill") || strings.Contains(missing, "cd ") {
		t.Fatalf("missing directory: exit %d: %s", exit, missing)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "acr() { \"$binary\" \"$@\"; }\n"+command)
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), "binary="+journeyBuiltBinary(t))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v %s", command, err, out)
	}
	if _, err := os.Stat(filepath.Join(root, dir, ".cursor/skills/acr/SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

func TestBundledSkillLifecycle(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("skill lifecycle is available on Unix")
	}
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-config"))

	type item struct {
		Agent  string `json:"agent"`
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	run := func(wantExit int, want []item, args ...string) {
		t.Helper()
		stdout, stderr, exit := runSkillIn(t, project, append(append([]string{"skill"}, args...), "--json")...)
		if exit != wantExit {
			t.Fatalf("%v: exit=%d want=%d, stdout=%s stderr=%s", args, exit, wantExit, stdout, stderr)
		}
		var envelope struct {
			OK     bool
			Result struct{ Agents []item }
		}
		payload := stdout
		if wantExit == 4 {
			if stdout != "" || !strings.Contains(stderr, `"code":"skill_conflict"`) {
				t.Fatalf("invalid conflict envelope: stdout=%s stderr=%s", stdout, stderr)
			}
			payload = stderr
		}
		if err := json.Unmarshal([]byte(payload), &envelope); err != nil || envelope.OK != (wantExit == 0) || !slices.Equal(envelope.Result.Agents, want) {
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
	run(4, []item{{"claude-code", claude, "foreign"}}, "setup", "--agent", "claude-code", "--force")
	if err := os.Rename(filepath.Join(claude, "SKILL.md"), filepath.Join(claude, "notes.md")); err != nil {
		t.Fatal(err)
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
	show, _, exit := runSkillIn(t, project, "skill", "show")
	if got := readProjectText(t, shared, "SKILL.md"); exit != 0 || got != show {
		t.Fatalf("installed skill does not match show output, exit=%d", exit)
	}
	writeProjectText(t, shared, "references/cli.md", "changed")
	run(0, []item{{"codex", shared, "outdated"}, {"copilot", shared, "outdated"}}, "status")
	run(0, []item{{"codex", shared, "unchanged"}, {"copilot", shared, "unchanged"}}, "setup")
	writeProjectText(t, shared, "SKILL.md", strings.Replace(show, "acr-version:", "acr-version: old #", 1))
	run(0, []item{{"codex", shared, "outdated"}, {"copilot", shared, "outdated"}}, "status")
	receipt := readProjectText(t, shared, ".acr-skill-hashes")
	run(0, []item{{"codex", shared, "foreign"}, {"copilot", shared, "foreign"}}, "remove")
	if got := readProjectText(t, shared, ".acr-skill-hashes"); got != receipt {
		t.Fatal("removal changed the receipt for the edited files")
	}
	run(0, []item{{"codex", shared, "outdated"}, {"copilot", shared, "outdated"}}, "status")

	codexHome := filepath.Join(home, "codex-config")
	t.Setenv("CODEX_HOME", codexHome)
	run(0, []item{{"codex", filepath.Join(codexHome, "skills", "acr"), "installed"}}, "setup", "--agent", "codex")

	writeProjectText(t, project, "agents.yaml", "schemaVersion: 2\nagents: [cursor]\n")
	cursor := filepath.Join(project, ".cursor", "skills", "acr")
	run(0, []item{{"cursor", cursor, "installed"}}, "setup", "--project")
	if stdout, stderr, exit := runSkillIn(t, project, "lint", cursor); exit != 0 {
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

func TestSkillKeepsPersonalFiles(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("Unix skill lifecycle")
	}
	project := t.TempDir()
	path := filepath.Join(project, ".codex", "skills", "acr")
	run := func(exit int, cmd string, flags ...string) string {
		t.Helper()
		out, errout, got := runSkillIn(t, project, append([]string{"skill", cmd, "--project", "--agent", "codex"}, flags...)...)
		if exit == 4 && out == "" {
			out, errout = errout, ""
		}
		if got != exit || errout != "" {
			t.Fatalf("%s %v: exit %d, stdout %s, stderr %s", cmd, flags, got, out, errout)
		}
		return out
	}
	run(0, "setup")
	body := readProjectText(t, path, "SKILL.md") + "\nMy edits\n"
	writeProjectText(t, path, "SKILL.md", body)
	writeProjectText(t, path, "notes.md", "personal")
	for _, args := range [][]string{{"setup", "--force"}, {"remove", "--dry-run"}, {"remove"}} {
		out := run(0, args[0], args[1:]...)
		for _, name := range []string{"notes.md", "SKILL.md"} {
			if strings.Count(out, name) != 1 || !strings.Contains(out, "kept") {
				t.Fatalf("missing kept file %s: %s", name, out)
			}
		}
		if len(args) == 2 && args[1] == "--dry-run" {
			if !strings.Contains(out, "Would remove") || !strings.Contains(out, "references/cli.md") {
				t.Fatalf("missing removal preview: %s", out)
			}
			if _, err := os.Stat(filepath.Join(path, "references", "cli.md")); err != nil {
				t.Fatal(err)
			}
		}
		if readProjectText(t, path, "SKILL.md") != body || readProjectText(t, path, "notes.md") != "personal" {
			t.Fatal("user files changed")
		}
	}
	if _, err := os.Stat(filepath.Join(path, "references", "cli.md")); !os.IsNotExist(err) {
		t.Fatalf("owned reference remains: %v", err)
	}
	writeProjectText(t, path, "SKILL.md", "# My skill")
	for _, flags := range [][]string{{"--force", "--dry-run"}, {"--force"}} {
		out := run(4, "setup", flags...)
		if !strings.Contains(out, "Nothing was written") || !strings.Contains(out, "notes.md") || strings.Contains(out, "[y/N]") {
			t.Fatalf("unexpected refusal: %s", out)
		}
		if _, err := os.Stat(filepath.Join(path, "references", "cli.md")); !os.IsNotExist(err) {
			t.Fatalf("partial install: %v", err)
		}
	}
}

func TestSkillRemovalWithoutHashRecord(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("Unix skill lifecycle")
	}
	project := t.TempDir()
	path := filepath.Join(project, ".codex", "skills", "acr")
	body, _, exit := runSkillIn(t, project, "skill", "show")
	if exit != 0 {
		t.Fatalf("show exit %d", exit)
	}
	writeProjectText(t, path, "SKILL.md", body)
	writeProjectText(t, path, "notes.md", "personal")
	out, errout, exit := runSkillIn(t, project, "skill", "remove", "--project", "--agent", "codex", "--json")
	var result struct {
		Result struct {
			Agents []struct {
				Files []struct {
					Action, Path string
					Owned        bool
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || exit != 0 || len(result.Result.Agents) != 1 {
		t.Fatalf("remove: %s %s, %v", out, errout, err)
	}
	var kept []string
	for _, file := range result.Result.Agents[0].Files {
		if file.Action == "keep" && !file.Owned {
			kept = append(kept, file.Path)
		}
	}
	if !slices.Equal(kept, []string{"./", "notes.md"}) || readProjectText(t, path, "notes.md") != "personal" {
		t.Fatalf("legacy remove: %s", out)
	}
	if _, err := os.Stat(filepath.Join(path, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("release file after removal: %v", err)
	}
}
