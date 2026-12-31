//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// skillSettingsProfile gives this process one machine's Cursor and Grok skill
// settings: "default" has none, "off" turns their imports off, and
// "unreadable" has a Cursor database but no sqlite3 to read it.
// tools are the absolute git and sqlite3 paths.
func skillSettingsProfile(t *testing.T, profile string, tools map[string]string) {
	t.Helper()
	bin, cursor, grok := t.TempDir(), t.TempDir(), t.TempDir()
	for tool, path := range tools {
		if tool == "sqlite3" && profile == "unreadable" {
			continue
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	if profile != "default" {
		db := filepath.Join(cursor, "User", "globalStorage", "state.vscdb")
		if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
			t.Fatal(err)
		}
		statement := "PRAGMA user_version = 1; CREATE TABLE ItemTable(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB); INSERT INTO ItemTable VALUES ('cursor/thirdPartyExtensibilityEnabled','false')"
		if out, err := exec.Command(tools["sqlite3"], "-batch", "-init", os.DevNull, db, statement).CombinedOutput(); err != nil {
			t.Fatalf("Cursor settings fixture: %v: %s", err, out)
		}
		writeProjectText(t, grok, "config.toml", "[compat.claude]\nskills = false\n")
	}
	t.Setenv("PATH", bin)
	t.Setenv("CURSOR_USER_DATA_DIR", cursor)
	t.Setenv("GROK_HOME", grok)
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "")
	os.Unsetenv("GROK_CLAUDE_SKILLS_ENABLED")
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "")
	os.Unsetenv("GROK_CURSOR_SKILLS_ENABLED")
}

// A colleague with other skill settings can clone, check, realize and
// install what one machine committed without a refusal or a change. A
// tracked project commits one layout for everyone; an untracked one commits
// only agents.yaml and the lock, whose ownership ledger is per checkout.
func TestCommittedSkillLayoutIgnoresMachineSettings(t *testing.T) {
	selections := [][]string{
		{"claude-code", "cursor"},
		{"claude-code", "cursor", "grok"},
		{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"},
	}
	profiles := []string{"off", "unreadable", "default"}
	tools := map[string]string{}
	for _, tool := range []string{"git", "sqlite3"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		tools[tool] = path
	}
	for _, agents := range selections {
		for _, tracked := range []bool{false, true} {
			for _, first := range profiles {
				for _, second := range profiles {
					if first == second {
						continue
					}
					name := strings.Join(agents, "+") + "/" + first + "-then-" + second
					if tracked {
						name += "/tracked"
					}
					t.Run(name, func(t *testing.T) {
						committedLayoutFromAnotherMachine(t, agents, tracked, first, second, tools)
					})
				}
			}
		}
	}
}

func committedLayoutFromAnotherMachine(t *testing.T, agents []string, tracked bool, first, second string, tools map[string]string) {
	project := newGitJourneyProject(t)
	project.github = newJourneyGitHub(t)
	pkg := newJourneyPackageFrom(t, "example/skills", "1.0.0", []journeyFile{
		{path: "agent-plugin.yaml", body: "schemaVersion: 1\nname: example/skills\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/skills\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n"},
		{path: "skills/review/SKILL.md", body: "---\nname: review\ndescription: Review a change.\n---\nReview.\n"},
	})
	project.github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)

	skillSettingsProfile(t, first, tools)
	initArgs := []string{"init", "--freshness", "none", "--non-interactive"}
	for _, agent := range agents {
		initArgs = append(initArgs, "--agent", agent)
	}
	if tracked {
		initArgs = append(initArgs, "--track")
	}
	project.run(0, initArgs...)
	project.run(0, "install", pkg.source, "--non-interactive")
	if tracked {
		project.run(0, "realize")
		runDocsGit(t, project.root, "add", "-f", ".")
	}
	runDocsGit(t, project.root, "add", "-A")
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Realize")

	clone := t.TempDir()
	runDocsGit(t, project.root, "clone", "-q", ".", clone)
	project.root = clone
	skillSettingsProfile(t, second, tools)
	var notices string
	if tracked {
		notices = project.run(0, "check").stderr
	}
	notices += project.run(0, "realize").stderr
	project.run(0, "check")
	project.run(0, "install", "--non-interactive")
	status := runDocsGit(t, clone, "status", "--porcelain")
	if !tracked {
		// The untracked ownership ledger describes this checkout's files.
		status = strings.Replace(status, " M .agents/registry.lock\n", "", 1)
	}
	if status != "" {
		t.Fatalf("the second machine changed the committed tree:\n%s", status)
	}
	if want := tracked && second != "default"; want != (strings.Contains(notices, "Cursor will not load this project's skills from .claude/skills") || strings.Contains(notices, "Cursor may not load this project's skills from .claude/skills")) {
		t.Fatalf("Cursor settings notice = %v, want %v:\n%s", !want, want, notices)
	}
}
