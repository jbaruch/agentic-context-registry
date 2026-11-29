package realizeapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestGrokRealizeWritesRulesAndSkipsHooks(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "hooks", "session.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{{
		ID: "session", Path: "hooks/session.sh", Event: manifest.HookSessionStart,
	}}
	state.Project.Agents = []string{"grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
	if exitCode != cli.ExitSuccess || !strings.Contains(stderr, "ACR writes no Grok hook") {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	notices := grokNotices(t, stdout)
	if len(notices) != 1 || notices[0].Code != "adapter_hook_skipped" || !strings.Contains(notices[0].Message, "ACR writes no Grok hook") {
		t.Fatalf("notices = %#v", notices)
	}
	content, err := os.ReadFile(filepath.Join(projectRoot, "AGENTS.md"))
	if err != nil || !strings.Contains(string(content), "# Guidance") {
		t.Fatalf("AGENTS.md = %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".grok", "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hook directory exists: %v", err)
	}

	stdout, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot, "--agent", "grok", "--json")
	if exitCode != cli.ExitSuccess || !strings.Contains(stderr, "adapter_hook_skipped") {
		t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if notices = grokNotices(t, stdout); len(notices) != 1 || !strings.Contains(notices[0].Message, "ACR writes no Grok hook") {
		t.Fatalf("check notices = %#v", notices)
	}
}

// Grok runs the hooks in .claude/settings.json and .cursor/hooks.json from the
// git root and lets the call proceed when one cannot start, so a package guard
// realized for Claude Code or Cursor beside Grok is refused before any write.
func TestGrokRefusesPackageHooksClaudeOrCursorWouldLoad(t *testing.T) {
	for _, test := range []struct {
		name       string
		configured []string
		args       []string
	}{
		{name: "claude-code", configured: []string{"claude-code", "grok"}},
		{name: "cursor", configured: []string{"cursor", "grok"}},
		{name: "claude-code subset", configured: []string{"claude-code", "grok"}, args: []string{"--agent", "claude-code"}},
		{name: "cursor subset", configured: []string{"cursor", "grok"}, args: []string{"--agent", "cursor"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, packageRoot, state, value := realizationFixture(t)
			writeFixture(t, filepath.Join(packageRoot, "hooks", "deny.sh"), []byte("#!/bin/sh\nexit 2\n"), 0o755)
			value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "deny", Path: "hooks/deny.sh", Event: manifest.HookPreToolUse}}
			state.Project.Agents = test.configured
			if err := dependency.WriteState(projectRoot, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			before := hashProjectTree(t, projectRoot)
			for _, command := range []string{"realize", "check"} {
				args := append([]string{command, "--project", projectRoot, "--json"}, test.args...)
				stdout, stderr, exitCode := runCLI(t, application, args...)
				var reply struct {
					Error struct{ Code, Message string }
				}
				if err := json.Unmarshal([]byte(stderr), &reply); err != nil || stdout != "" {
					t.Fatalf("%s stdout = %q, stderr = %q (%v)", command, stdout, stderr, err)
				}
				if exitCode != cli.ExitConflict || reply.Error.Code != "unsupported_adapter_capability" ||
					!strings.Contains(reply.Error.Message, `cannot realize hook "deny" event "pre-tool-use"`) ||
					!strings.Contains(reply.Error.Message, "Remove grok from agents.yaml") {
					t.Fatalf("%s exit = %d, error = %#v", command, exitCode, reply.Error)
				}
			}
			if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused realization changed the project:\nbefore %v\nafter %v", before, after)
			}
		})
	}
}

// Codex hooks live in .codex/config.toml, which Grok does not load, so a
// package guard still realizes for Codex beside Grok. The generated freshness
// hook beside Claude Code only reports stale packages, so it still realizes.
func TestGrokKeepsHooksGrokDoesNotLoad(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		hook   bool
		target string
	}{
		{name: "codex guard", agents: []string{"codex", "grok"}, hook: true, target: ".codex/config.toml"},
		{name: "claude-code freshness", agents: []string{"claude-code", "grok"}, target: ".claude/settings.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, packageRoot, state, value := realizationFixture(t)
			if test.hook {
				writeFixture(t, filepath.Join(packageRoot, "hooks", "deny.sh"), []byte("#!/bin/sh\nexit 2\n"), 0o755)
				value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "deny", Path: "hooks/deny.sh", Event: manifest.HookPreToolUse}}
				state.Project.Freshness = "none"
			}
			state.Project.Agents = test.agents
			if err := dependency.WriteState(projectRoot, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
			if exitCode != cli.ExitSuccess {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			if notices := grokNotices(t, stdout); len(notices) != 1 || notices[0].Code != "adapter_hook_skipped" || !strings.Contains(notices[0].Message, "ACR writes no Grok hook") {
				t.Fatalf("notices = %#v", notices)
			}
			if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(test.target))); err != nil {
				t.Fatal(err)
			}
			if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
				t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
		})
	}
}

// Grok loads .grok/skills, .claude/skills, .cursor/skills and .agents/skills.
// Each supported combination leaves exactly one of those trees holding the
// skill, and the instruction host links to the tree that is kept.
func TestGrokShowsOneSkillCopyPerCombination(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		shared bool
		tree   string
		host   string
		link   string
	}{
		{name: "grok", agents: []string{"grok"}, tree: ".grok/skills", host: "AGENTS.md", link: ".grok/skills"},
		{name: "claude-code", agents: []string{"claude-code", "grok"}, tree: ".claude/skills", host: "CLAUDE.md", link: ".claude/skills"},
		{name: "cursor", agents: []string{"cursor", "grok"}, tree: ".cursor/skills", host: "AGENTS.md", link: ".cursor/skills"},
		{name: "shared", agents: []string{"grok"}, shared: true, tree: ".agents/skills", host: "AGENTS.md", link: ".agents/skills"},
		{name: "codex", agents: []string{"codex", "grok"}, tree: ".grok/skills", host: "AGENTS.md", link: ".codex/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, application := grokSkillFixture(t, test.agents, test.shared)
			if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			var visible []string
			for _, tree := range []string{".grok/skills", ".claude/skills", ".cursor/skills", ".agents/skills"} {
				if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(tree), "acr__example__all-agents__guide", "SKILL.md")); err == nil {
					visible = append(visible, tree)
				}
			}
			if len(visible) != 1 || visible[0] != test.tree {
				t.Fatalf("skill trees Grok loads = %v, want only %s", visible, test.tree)
			}
			host, err := os.ReadFile(filepath.Join(projectRoot, test.host))
			if err != nil {
				t.Fatal(err)
			}
			link := test.link + "/acr__example__all-agents__guide/SKILL.md"
			if !strings.Contains(string(host), "See "+link) {
				t.Fatalf("%s does not link %s:\n%s", test.host, link, host)
			}
			if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(link))); err != nil {
				t.Fatalf("instruction link does not resolve: %v", err)
			}
			if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
				t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
		})
	}
}

func TestGrokRefusesTwoSkillTreesItLoads(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		shared bool
		trees  string
	}{
		{name: "claude-code and cursor", agents: []string{"claude-code", "cursor", "grok"}, trees: ".claude/skills and .cursor/skills"},
		{name: "cursor and shared", agents: []string{"cursor", "grok"}, shared: true, trees: ".cursor/skills and .agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, application := grokSkillFixture(t, test.agents, test.shared)
			before := hashProjectTree(t, projectRoot)
			stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
			var reply struct {
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal([]byte(stderr), &reply); err != nil || stdout != "" {
				t.Fatalf("stdout = %q, stderr = %q (%v)", stdout, stderr, err)
			}
			if exitCode != cli.ExitConflict || reply.Error.Code != "unsupported_adapter_capability" ||
				!strings.Contains(reply.Error.Message, "Grok loads "+test.trees) ||
				!strings.Contains(reply.Error.Message, "Keep only one of claude-code, cursor and sharedSkills beside grok") {
				t.Fatalf("realize exit = %d, error = %#v", exitCode, reply.Error)
			}
			if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused realization changed the project:\nbefore %v\nafter %v", before, after)
			}
		})
	}
}

func TestGrokOnlySubsetNeedsConfiguredCursor(t *testing.T) {
	projectRoot, application := grokSkillFixture(t, []string{"cursor", "grok"}, false)
	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "grok")
	if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent grok also needs cursor") {
		t.Fatalf("realize --agent grok exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("refused subset wrote AGENTS.md: %v", err)
	}
}

func grokSkillFixture(t *testing.T, agents []string, shared bool) (string, *Application) {
	t.Helper()
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "rules", "guidance.md"), []byte("# Guidance\n\nSee skills/guide/SKILL.md\n"), 0o644)
	writeFixture(t, filepath.Join(packageRoot, "skills", "guide", "SKILL.md"), []byte("---\nname: guide\ndescription: Guide\n---\n"), 0o644)
	value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
	state.Project.Agents = agents
	state.Project.SharedSkills = shared
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	return projectRoot, &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
}

func TestGrokRealizeRefusesScriptsBeforeWriting(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "scripts", "run.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Scripts = []manifest.ScriptArtifact{{ID: "run", Path: "scripts/run.sh"}}
	state.Project.Agents = []string{"grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "grok", "--json")
	if exitCode == cli.ExitSuccess || !strings.Contains(stderr, "unsupported_adapter_capability") || !strings.Contains(stderr, "script") {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("refused realize wrote AGENTS.md: %v", err)
	}
}

func TestGrokBesideClaudeWritesOneSkillTreeAndRefusesGrokOnlySubset(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "skills", "guide", "SKILL.md"), []byte("---\nname: guide\ndescription: Guide\n---\n"), 0o644)
	value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
	state.Project.Agents = []string{"claude-code", "grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".claude", "skills", "acr__example__all-agents__guide", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".grok")); !os.IsNotExist(err) {
		t.Fatalf(".grok exists beside claude-code: %v", err)
	}
	for _, command := range []string{"realize", "check"} {
		stdout, stderr, exitCode := runCLI(t, application, command, "--project", projectRoot, "--agent", "grok")
		if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent grok also needs claude-code") || !strings.Contains(stderr, "add --agent claude-code") {
			t.Fatalf("%s --agent grok exit = %d, stdout = %q, stderr = %q", command, exitCode, stdout, stderr)
		}
	}
	if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot, "--agent", "grok", "--agent", "claude-code"); exitCode != cli.ExitSuccess {
		t.Fatalf("check with both agents exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

func grokNotices(t *testing.T, stdout string) []adapterNotice {
	t.Helper()
	var reply struct {
		OK     bool
		Result Result
	}
	if err := json.Unmarshal([]byte(stdout), &reply); err != nil || !reply.OK {
		t.Fatalf("stdout = %s (%v)", stdout, err)
	}
	notices := make([]adapterNotice, len(reply.Result.Notices))
	for i, notice := range reply.Result.Notices {
		notices[i] = adapterNotice{Code: notice.Code, Message: notice.Message}
	}
	return notices
}

type adapterNotice struct {
	Code    string
	Message string
}
