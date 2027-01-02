//go:build !windows

package realizeapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestOpencodeRuleAndSkillReuse(t *testing.T) {
	const skill = "acr__example__all-agents__guide/SKILL.md"
	for _, test := range []struct {
		name     string
		agents   []string
		shared   bool
		existing string
		host     string
		tree     string
	}{
		{"native with CLAUDE.md", []string{"opencode"}, false, "CLAUDE.md", "CLAUDE.md", ".opencode/skills"},
		{"native with AGENTS.md", []string{"opencode"}, false, "AGENTS.md", "AGENTS.md", ".opencode/skills"},
		{"native without instructions", []string{"opencode"}, false, "", "AGENTS.md", ".opencode/skills"},
		{"Claude", []string{"claude-code", "opencode"}, false, "CLAUDE.md", "CLAUDE.md", ".claude/skills"},
		{"Codex", []string{"codex", "opencode"}, false, "CLAUDE.md", "AGENTS.md", ".opencode/skills"},
		{"shared", []string{"opencode"}, true, "CLAUDE.md", "CLAUDE.md", ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, test.shared)
			if test.existing != "" {
				writeFixture(t, filepath.Join(root, test.existing), []byte("Existing notes.\n"), 0o644)
			}
			_, stderr, code := runCLI(t, app, "realize", "--project", root)
			if code != cli.ExitSuccess {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
				content, err := os.ReadFile(filepath.Join(root, host))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if count := strings.Count(string(content), "# Guidance"); (host == test.host && count != 1) || (host != test.host && count != 0) {
					t.Fatalf("unexpected rule count in %s: %s", host, content)
				}
			}
			for _, tree := range []string{".opencode/skills", ".github/skills", ".claude/skills", ".agents/skills"} {
				_, err := os.Stat(filepath.Join(root, tree, skill))
				if (tree == test.tree && err != nil) || (tree != test.tree && !os.IsNotExist(err)) {
					t.Fatalf("unexpected skill visibility in %s: %v", tree, err)
				}
			}
		})
	}
}

func TestOpencodeLinksRulesToItsSkillTree(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"opencode"}, false)
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	content := string(readProjectFile(t, root, "AGENTS.md"))
	if !strings.Contains(content, ".opencode/skills/acr__example__all-agents__guide/SKILL.md") {
		t.Fatalf("rule link does not reach the realized skill: %s", content)
	}
}

func TestOpencodeRefusesRuleHostsItDoesNotLoad(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		file   string
		detail string
	}{
		{"hidden Claude file", []string{"claude-code", "opencode"}, ".claude/CLAUDE.md", "OpenCode loads"},
		{"Codex override", []string{"codex", "opencode"}, "AGENTS.override.md", "OpenCode loads"},
		{"AGENTS.md beside a CLAUDE.md host", []string{"claude-code", "opencode"}, "AGENTS.md", "OpenCode loads"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, false)
			writeFixture(t, filepath.Join(root, test.file), []byte("Existing notes.\n"), 0o644)
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
			if code != cli.ExitOperational || !strings.Contains(stderr, test.detail) {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			assertCopilotAbsent(t, root, ".opencode/skills")
		})
	}
}

func TestOpencodeAcceptsClaudeImportOfAgents(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "opencode"}, false)
	writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Existing notes.\n"), 0o644)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644)
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	if count := strings.Count(string(readProjectFile(t, root, "AGENTS.md")), "# Guidance"); count != 1 {
		t.Fatalf("AGENTS.md holds %d copies of the rule, want 1", count)
	}
	if count := strings.Count(string(readProjectFile(t, root, "CLAUDE.md")), "# Guidance"); count != 0 {
		t.Fatalf("CLAUDE.md holds %d copies of the rule, want 0", count)
	}
}

func TestOpencodeSubsetRequiresHostProducer(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"codex", "opencode"}, false)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "opencode")
	if code != cli.ExitUsage || !strings.Contains(stderr, "--agent opencode also needs codex") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", ".opencode/skills")
}

func TestSubsetRefusesCopyBesideRetainedOpencode(t *testing.T) {
	for _, test := range []struct {
		name          string
		rules, skills bool
		absent        string
	}{
		{"rules only", true, false, "CLAUDE.md"},
		{"skills only", false, true, ".claude/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := copilotRetainedFixture(t, test.rules, test.skills)
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			state.Project.Agents = []string{"opencode"}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
				t.Fatal(stderr)
			}
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code")
			if code != cli.ExitUsage || !strings.Contains(stderr, "claude-code would add a second copy") {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			assertCopilotAbsent(t, root, test.absent)
			if test.rules {
				// OpenCode keeps reading AGENTS.md, so Claude Code has to import it.
				writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644)
			}
			if _, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code", "--agent", "opencode"); code != cli.ExitSuccess {
				t.Fatal(stderr)
			}
		})
	}
}

func TestOpencodeRealizesHooksAsPlugins(t *testing.T) {
	root, pkg, state, value := realizationFixture(t)
	value.Artifacts.Rules = nil
	writeFixture(t, filepath.Join(pkg, "hooks", "start.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o755)
	writeFixture(t, filepath.Join(pkg, "hooks", "end.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{
		{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/start.sh", Args: []string{"--quiet", "a b"}},
		{ID: "end", Event: manifest.HookSessionEnd, Path: "hooks/end.sh"},
	}
	state.Project.Agents = []string{"opencode"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	stdout, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
	if code != cli.ExitSuccess {
		t.Fatalf("realize exit %d: %s %s", code, stdout, stderr)
	}
	// OpenCode never emits session-end, so only that hook is skipped.
	var skipped []string
	for _, notice := range grokNotices(t, stdout) {
		if notice.Code == adapter.CodeHookSkipped {
			skipped = append(skipped, notice.Message)
		}
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "OpenCode skipped") || !strings.Contains(skipped[0], `"end"`) {
		t.Fatalf("hook notices = %q, want one OpenCode notice for the session-end hook", skipped)
	}
	executable, err := os.Stat(filepath.Join(root, ".opencode", "hooks"))
	if err != nil || !executable.IsDir() {
		t.Fatalf(".opencode/hooks: %v", err)
	}
	var hookFiles, plugins []string
	err = filepath.WalkDir(filepath.Join(root, ".opencode"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		switch {
		case strings.HasPrefix(relative, filepath.Join(".opencode", "plugins")):
			plugins = append(plugins, path)
		case strings.HasPrefix(relative, filepath.Join(".opencode", "hooks")):
			hookFiles = append(hookFiles, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plugins) != 1 || len(hookFiles) != 2 {
		t.Fatalf("plugins = %v, hook files = %v; want one plugin, the hook and the runtime", plugins, hookFiles)
	}
	plugin := string(readProjectFile(t, root, mustRelative(t, root, plugins[0])))
	for _, want := range []string{
		`import { hook } from "../hooks/acr-hook.js"`,
		`"id":"start"`, `"event":"session-start"`, `"args":["--quiet","a b"]`, `"tool":""`, `"timeout":30`,
	} {
		if !strings.Contains(plugin, want) {
			t.Fatalf("plugin is missing %s:\n%s", want, plugin)
		}
	}
	if strings.Contains(plugin, "session-end") {
		t.Fatalf("plugin mentions the skipped session-end hook:\n%s", plugin)
	}
	for _, path := range hookFiles {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		wantMode := os.FileMode(0o644)
		if strings.HasSuffix(path, "start.sh") {
			wantMode = 0o755
		}
		if info.Mode().Perm() != wantMode {
			t.Fatalf("%s mode = %v, want %v", path, info.Mode().Perm(), wantMode)
		}
	}
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatalf("second realize: %s", stderr)
	}
	// Dropping the hooks removes every file ACR wrote for them.
	value.Artifacts.Hooks = nil
	app = &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatalf("realize without hooks: %s", stderr)
	}
	var left []string
	_ = filepath.WalkDir(filepath.Join(root, ".opencode"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !strings.HasPrefix(mustRelative(t, root, path), filepath.Join(".opencode", "skills")) {
			left = append(left, path)
		}
		return nil
	})
	if len(left) != 0 {
		t.Fatalf("hook files left behind: %v", left)
	}
}

func mustRelative(t *testing.T, root, path string) string {
	t.Helper()
	relative, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatal(err)
	}
	return relative
}
