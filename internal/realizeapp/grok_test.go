package realizeapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

// Grok runs the hooks in .claude/settings.json and .cursor/hooks.json beside
// its own binding, so a package guard realized for Claude Code or Cursor
// beside Grok stands down when Grok runs it. Only a selected Grok that writes
// its binding, in a POSIX Git checkout, stands the copies down. A subset that
// leaves Grok out writes no prefix, and once Grok keeps hook entries such a
// subset is refused, since the kept binding may not match what it rewrites.
func TestGrokCompanionHooksStandDown(t *testing.T) {
	for _, test := range []struct {
		name       string
		configured []string
		args       []string
		git, prior bool
		target     string
		standDown  bool
		refused    string
	}{
		{name: "claude-code", configured: []string{"claude-code", "grok"}, git: true, target: ".claude/settings.json", standDown: true},
		{name: "cursor", configured: []string{"cursor", "grok"}, git: true, target: ".cursor/hooks.json", standDown: true},
		{name: "claude-code outside Git", configured: []string{"claude-code", "grok"}, target: ".claude/settings.json"},
		{name: "fresh claude-code subset", configured: []string{"claude-code", "grok"}, args: []string{"--agent", "claude-code"}, git: true, target: ".claude/settings.json"},
		{name: "fresh cursor subset", configured: []string{"cursor", "grok"}, args: []string{"--agent", "cursor"}, git: true, target: ".cursor/hooks.json"},
		{name: "claude-code subset keeping Grok hooks", configured: []string{"claude-code", "grok"}, args: []string{"--agent", "claude-code"}, git: true, prior: true, target: ".claude/settings.json", refused: "--agent claude-code also needs grok"},
		{name: "cursor subset keeping Grok hooks", configured: []string{"cursor", "grok"}, args: []string{"--agent", "cursor"}, git: true, prior: true, target: ".cursor/hooks.json", refused: "--agent cursor also needs grok"},
		{name: "claude-code subset keeping Cursor hooks", configured: []string{"claude-code", "cursor"}, args: []string{"--agent", "claude-code"}, git: true, prior: true, target: ".claude/settings.json", refused: "--agent claude-code also needs cursor"},
		{name: "subset naming the kept host", configured: []string{"claude-code", "grok"}, args: []string{"--agent", "claude-code", "--agent", "grok"}, git: true, prior: true, target: ".claude/settings.json", standDown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.git && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
				t.Skip("Grok native hook projection is scoped to Linux and macOS")
			}
			projectRoot, packageRoot, state, value := realizationFixture(t)
			writeFixture(t, filepath.Join(packageRoot, "hooks", "deny.sh"), []byte("#!/bin/sh\nexit 2\n"), 0o755)
			value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "deny", Path: "hooks/deny.sh", Event: manifest.HookPreToolUse}}
			state.Project.Agents, state.Project.Freshness = test.configured, "none"
			if err := dependency.WriteState(projectRoot, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			if test.git {
				initRepository(t, projectRoot)
			}
			if test.prior {
				realizeProject(t, application, projectRoot)
				if err := os.Remove(filepath.Join(projectRoot, test.target)); err != nil {
					t.Fatal(err)
				}
			}
			if test.refused != "" {
				before := hashProjectTree(t, projectRoot)
				stdout, stderr, exitCode := runCLI(t, application, append([]string{"realize", "--project", projectRoot}, test.args...)...)
				if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, test.refused) {
					t.Fatalf("realize exit = %d, stdout = %q, stderr = %q, want %q", exitCode, stdout, stderr, test.refused)
				}
				if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
					t.Fatal("refused subset changed the project")
				}
				return
			}
			for _, command := range []string{"realize", "check"} {
				args := append([]string{command, "--project", projectRoot}, test.args...)
				if stdout, stderr, exitCode := runCLI(t, application, args...); exitCode != cli.ExitSuccess {
					t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", command, exitCode, stdout, stderr)
				}
			}
			if config := readProjectFile(t, projectRoot, test.target); bytes.Contains(config, []byte("GROK_HOOK_EVENT")) != test.standDown {
				t.Fatalf("%s stands down under Grok = %t, want %t: %s", test.target, !test.standDown, test.standDown, config)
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
		{name: "claude-code and cursor", agents: []string{"claude-code", "cursor", "grok"}, tree: ".claude/skills", host: "AGENTS.md", link: ".claude/skills"},
		{name: "cursor and shared", agents: []string{"cursor", "grok"}, shared: true, tree: ".agents/skills", host: "AGENTS.md", link: ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, application := grokSkillFixture(t, test.agents, test.shared)
			if test.name == "claude-code and cursor" {
				writeFixture(t, filepath.Join(projectRoot, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0644)
				writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Project notes.\n"), 0644)
			}
			if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess || strings.Contains(stderr, "loads each package skill from") {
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

// Grok reads its root instruction file and not the files that root imports,
// so the Grok block stays in the root and the user's import is left as written.
func TestGrokKeepsRulesInItsRootBesideAnImport(t *testing.T) {
	projectRoot, application := grokSkillFixture(t, []string{"grok"}, false)
	writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Project notes.\n\n@guide.md\n"), 0o644)
	writeFixture(t, filepath.Join(projectRoot, "guide.md"), []byte("Imported notes.\n"), 0o644)
	for run := 0; run < 2; run++ {
		stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
		if exitCode != cli.ExitSuccess {
			t.Fatalf("realize %d exit = %d, stdout = %q, stderr = %q", run, exitCode, stdout, stderr)
		}
		var reply struct{ Result Result }
		if err := json.Unmarshal([]byte(stdout), &reply); err != nil {
			t.Fatal(err)
		}
		if (run == 0) == (len(reply.Result.Plan.Operations) == 0) {
			t.Fatalf("realize %d planned %#v", run, reply.Result.Plan.Operations)
		}
		root, err := os.ReadFile(filepath.Join(projectRoot, "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(root), "Project notes.\n\n@guide.md\n") || strings.Count(string(root), "# Guidance") != 1 {
			t.Fatalf("AGENTS.md after run %d:\n%s", run, root)
		}
		if guide, err := os.ReadFile(filepath.Join(projectRoot, "guide.md")); err != nil || string(guide) != "Imported notes.\n" {
			t.Fatalf("imported guide.md = %q, %v", guide, err)
		}
	}
	if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

// Beside Claude Code or Codex, Grok sees package rules only through their
// host, so that host must be a file Grok loads, and only one copy may exist.
func TestGrokRulesInAHostGrokLoads(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		files  map[string]string
		host   string
		refuse string
	}{
		{name: "claude imports AGENTS.md", agents: []string{"claude-code", "grok"}, files: map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Shared notes.\n"}, host: "AGENTS.md"},
		{name: "claude imports a guide", agents: []string{"claude-code", "grok"}, files: map[string]string{"CLAUDE.md": "@guide.md\n", "guide.md": "Imported notes.\n"}, refuse: `Grok does not load "guide.md"`},
		{name: "codex override", agents: []string{"codex", "grok"}, files: map[string]string{"AGENTS.override.md": "Override notes.\n"}, refuse: `Grok does not load "AGENTS.override.md"`},
		{name: "fresh Claude and Codex hosts", agents: []string{"claude-code", "codex", "grok"}, host: "AGENTS.md"},
		{name: "two hosts", agents: []string{"claude-code", "codex", "grok"}, files: map[string]string{"CLAUDE.md": "Claude notes.\n", "AGENTS.md": "Codex notes.\n"}, refuse: "would show twice in Grok"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, application := grokSkillFixture(t, test.agents, false)
			for name, content := range test.files {
				writeFixture(t, filepath.Join(projectRoot, name), []byte(content), 0o644)
			}
			if test.refuse == "" {
				if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess {
					t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
				}
				assertGrokSeesOneCopy(t, projectRoot, ".claude/skills", test.host)
				for name, content := range test.files {
					got, err := os.ReadFile(filepath.Join(projectRoot, name))
					if err != nil {
						t.Fatal(err)
					}
					if blocks := strings.Count(string(got), "# Guidance"); !strings.HasPrefix(string(got), content) || (name == test.host) != (blocks == 1) || blocks > 1 {
						t.Fatalf("%s:\n%s", name, got)
					}
				}
				if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
					t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
				}
				return
			}
			before := hashProjectTree(t, projectRoot)
			for _, command := range []string{"realize", "check"} {
				stdout, stderr, exitCode := runCLI(t, application, command, "--project", projectRoot)
				if exitCode == cli.ExitSuccess || !strings.Contains(stderr, test.refuse) || !strings.Contains(stderr, "run acr realize --dry-run") {
					t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", command, exitCode, stdout, stderr)
				}
			}
			if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused realization changed the project:\nbefore %v\nafter %v", before, after)
			}
		})
	}
}

// An --agent subset keeps what the agents it omits realized. When those kept
// outputs and the subset's own would both be loaded by Grok, the subset is
// refused before any write; selecting both agents reconciles them.
func TestGrokSubsetTransitionsKeepOneCopy(t *testing.T) {
	t.Run("cursor with a changed retained Claude binding", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows realization supports only Codex")
		}
		root, packageRoot, state, value := realizationFixture(t)
		initRepository(t, root)
		value.Artifacts.Rules = nil
		state.Project.Agents = []string{"claude-code", "cursor", "grok"}
		if err := dependency.WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
		realizeGrokSubset(t, application, root)
		const settings = ".claude/settings.json"
		config := readProjectFile(t, root, settings)
		checkCursor := func(wantGuard bool) {
			t.Helper()
			realizeGrokSubset(t, application, root, "--agent", "cursor")
			const path = ".cursor/hooks.json"
			current := readProjectFile(t, root, path)
			if freshnessHookCount(t, path, current) != 1 || bytes.Contains(current, []byte("GROK_HOOK_EVENT")) != wantGuard {
				t.Fatalf("want one Cursor freshness binding with Grok guard %t, got %s", wantGuard, current)
			}
		}
		var reordered map[string]any
		if err := json.Unmarshal(config, &reordered); err != nil {
			t.Fatal(err)
		}
		reordered["env"] = map[string]any{}
		sorted, err := json.Marshal(reordered)
		if err != nil {
			t.Fatal(err)
		}
		edited := bytes.Replace(sorted, []byte(`"type":"command"`), []byte(`"type":"command","timeout":30`), 1)
		writeFixture(t, filepath.Join(root, settings), edited, 0o644)
		checkRefusal := func(path string) {
			t.Helper()
			before := hashProjectTree(t, root)
			_, stderr, code := runCLI(t, application, "realize", "--project", root, "--agent", "cursor")
			if code == cli.ExitSuccess || !strings.Contains(stderr, path) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
				t.Fatalf("changed retained input %s: exit %d, stderr %q", path, code, stderr)
			}
		}
		checkRefusal(settings)
		writeFixture(t, filepath.Join(root, settings), []byte(`{"hooks":{}}`), 0o644)
		checkCursor(false)
		writeFixture(t, filepath.Join(root, settings), sorted, 0o644)
		marshal := application.service.marshalState
		application.service.marshalState = func(state dependency.State) ([]byte, []byte, error) {
			writeFixture(t, filepath.Join(root, settings), []byte(`{"hooks":{}}`), 0o644)
			return marshal(state)
		}
		before := readProjectFile(t, root, ".cursor/hooks.json")
		_, stderr, code := runCLI(t, application, "realize", "--project", root, "--agent", "cursor")
		if code == cli.ExitSuccess || !strings.Contains(stderr, "retained claude-code freshness binding changed") {
			t.Fatalf("concurrent edit: exit %d, stderr %q", code, stderr)
		}
		if !bytes.Equal(before, readProjectFile(t, root, ".cursor/hooks.json")) {
			t.Fatal("concurrent edit installed a stale Cursor guard")
		}
		application.service.marshalState = marshal
		checkCursor(false)
		writeFixture(t, filepath.Join(root, settings), sorted, 0o644)
		checkCursor(true)
		const script = ".claude/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"
		if err := os.Rename(filepath.Join(root, script), filepath.Join(root, filepath.Dir(script), "moved.sh")); err != nil {
			t.Fatal(err)
		}
		moved := bytes.ReplaceAll(sorted, []byte(script), []byte(filepath.Dir(script)+"/moved.sh"))
		writeFixture(t, filepath.Join(root, settings), moved, 0o644)
		setFreshnessPolicy(t, root, "outdated")
		checkRefusal(settings)
		writeFixture(t, filepath.Join(root, settings), sorted, 0o644)
		checkCursor(false)

		writeFixture(t, filepath.Join(root, script), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		writeFixture(t, filepath.Join(root, settings), []byte(`{"hooks":{}}`), 0o644)
		checkRefusal(script)
	})
	t.Run("retained grok output beside claude-code", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"grok"}, false)
		realizeGrokSubset(t, application, projectRoot)
		before := hashProjectTree(t, projectRoot)
		for agent, detail := range map[string]string{
			"claude-code": "claude-code would add a second copy",
			"codex":       "codex would add a second copy",
			"cursor":      "keeps the grok skills already realized in .grok/skills and would add the .cursor/skills copy",
		} {
			stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", agent)
			if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, detail) || !strings.Contains(stderr, "add --agent grok") {
				t.Fatalf("--agent %s exit = %d, stdout = %q, stderr = %q", agent, exitCode, stdout, stderr)
			}
		}
		if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
			t.Fatalf("refused subset changed the project:\nbefore %v\nafter %v", before, after)
		}
		realizeGrokSubset(t, application, projectRoot, "--agent", "claude-code", "--agent", "grok")
		assertGrokSeesOneCopy(t, projectRoot, ".claude/skills", "CLAUDE.md")
	})
	t.Run("retained grok skills beside codex", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"codex", "grok"}, false)
		realizeGrokSubset(t, application, projectRoot)
		realizeGrokSubset(t, application, projectRoot, "--agent", "codex")
		assertGrokSeesOneCopy(t, projectRoot, ".grok/skills", "AGENTS.md")
	})
	t.Run("retained claude-code output beside grok", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"codex"}, false)
		realizeGrokSubset(t, application, projectRoot, "--agent", "claude-code")
		before := hashProjectTree(t, projectRoot)
		stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "codex", "--agent", "grok")
		if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent grok also needs claude-code") {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
		}
		if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
			t.Fatalf("refused subset changed the project:\nbefore %v\nafter %v", before, after)
		}
	})
	t.Run("retained grok skills beside the shared surface", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"codex"}, false)
		realizeGrokSubset(t, application, projectRoot, "--agent", "codex", "--agent", "grok")
		state, err := dependency.LoadState(projectRoot)
		if err != nil {
			t.Fatal(err)
		}
		state.Project.SharedSkills = true
		state.Project.SchemaVersion = dependency.SharedSkillsSchemaVersion
		if err := dependency.WriteState(projectRoot, state); err != nil {
			t.Fatal(err)
		}
		before := hashProjectTree(t, projectRoot)
		stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "codex")
		if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "keeps the grok skills already realized in .grok/skills and would add the .agents/skills copy") {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
		}
		if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
			t.Fatalf("refused subset changed the project:\nbefore %v\nafter %v", before, after)
		}
		realizeGrokSubset(t, application, projectRoot, "--agent", "codex", "--agent", "grok")
		assertGrokSeesOneCopy(t, projectRoot, ".agents/skills", "AGENTS.md")
	})
}

func setFreshnessPolicy(t *testing.T, root, policy string) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Freshness = policy
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}

func TestReorderedFreshnessPolicyRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows realization supports only Codex")
	}
	for _, tc := range []struct {
		retained, selected, path string
		original, reordered      string
	}{
		{"claude-code", "cursor", ".claude/settings.json", `"type":"command","command":%s`, `"command":%s,"type":"command"`},
		{"cursor", "claude-code", ".cursor/hooks.json", `"command":%s,"timeout":600`, `"timeout":600,"command":%s`},
	} {
		t.Run(tc.retained, func(t *testing.T) {
			root := t.TempDir()
			state := dependency.State{
				Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"claude-code", "cursor", "grok"}, Freshness: "install"},
				Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
			}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			app := &Application{service: NewService(noPackageLoader{}), fallback: cli.UnavailableApplication{}}
			realizeGrokSubset(t, app, root)
			setFreshnessPolicy(t, root, "outdated")
			config := readProjectFile(t, root, tc.path)
			writeFixture(t, filepath.Join(root, tc.path), []byte("{"), 0644)
			_, diag, exit := runCLI(t, app, "realize", "--project", root, "--agent", tc.selected)
			if exit != cli.ExitConflict || !strings.Contains(diag, tc.path) || !strings.Contains(diag, cli.ProjectCommand(root, "acr", "install")) {
				t.Fatalf("unreadable retained hook: exit %d, %s", exit, diag)
			}
			writeFixture(t, filepath.Join(root, tc.path), config, 0644)
			commands := freshnessCommands(t, tc.path, config)
			if len(commands) != 1 {
				t.Fatalf("expected one freshness handler in %s, got %d", tc.path, len(commands))
			}
			command, err := json.Marshal(commands[0])
			if err != nil {
				t.Fatal(err)
			}
			original := []byte(fmt.Sprintf(tc.original, command))
			reordered := []byte(fmt.Sprintf(tc.reordered, command))
			if !bytes.Contains(config, original) {
				t.Fatalf("missing original handler in %s", tc.path)
			}
			edited := bytes.Replace(config, original, reordered, 1)
			writeFixture(t, filepath.Join(root, tc.path), edited, 0o644)
			tree := hashProjectTree(t, root)
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", tc.selected)
			if code != cli.ExitUsage || !strings.Contains(stderr, "field order") || !strings.Contains(stderr, "delete") || !reflect.DeepEqual(tree, hashProjectTree(t, root)) {
				t.Fatalf("reordered %s policy change: exit %d, stderr %q", tc.path, code, stderr)
			}
			if tc.retained == "claude-code" {
				writeFixture(t, filepath.Join(root, tc.path), config, 0o644)
				realizeGrokSubset(t, app, root, "--agent", tc.selected, "--agent", tc.retained)
			} else {
				withoutHandler := bytes.Replace(edited, []byte("{"+string(reordered)+"}"), nil, 1)
				writeFixture(t, filepath.Join(root, tc.path), withoutHandler, 0o644)
				realizeGrokSubset(t, app, root, "--agent", tc.selected)
			}
		})
	}
}

// Grok loads the instruction files of every configured or retained agent, so
// an --agent subset that leaves grok out plans rule hosts across all of them:
// it refuses whatever the whole project refuses, before any write, and writes
// only the hosts its own agents own.
func TestGrokRuleHostsCoverAgentsOutsideTheSubset(t *testing.T) {
	scopedRefusal := func(t *testing.T, plain, root string, agents []string) string {
		t.Helper()
		const retry = "acr realize --dry-run "
		if !strings.Contains(plain, retry+"--project '"+root+"'") {
			t.Fatalf("missing project retry in %s", plain)
		}
		flags := "--agent " + strings.Join(agents, " --agent ") + " "
		return strings.Replace(plain, retry+"--project '"+root+"'", retry+flags+"--project '"+root+"'", 1)
	}
	refusals := []struct {
		name    string
		agents  []string
		files   map[string]string
		subsets [][]string
		refuse  string
	}{
		{name: "claude-code and codex subset beside configured grok", agents: []string{"claude-code", "codex", "grok"}, files: map[string]string{"CLAUDE.md": "Claude notes.\n", "AGENTS.md": "Codex notes.\n"}, subsets: [][]string{{"claude-code", "codex"}, {"claude-code"}, {"codex"}}, refuse: "would show twice in Grok"},
		{name: "claude-code subset importing a guide", agents: []string{"claude-code", "grok"}, files: map[string]string{"CLAUDE.md": "@guide.md\n", "guide.md": "Imported notes.\n"}, subsets: [][]string{{"claude-code"}}, refuse: `Grok does not load \"guide.md\"`},
	}
	for _, test := range refusals {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, application := grokSkillFixture(t, test.agents, false)
			for name, content := range test.files {
				writeFixture(t, filepath.Join(projectRoot, name), []byte(content), 0o644)
			}
			before := hashProjectTree(t, projectRoot)
			for _, command := range []string{"realize", "check"} {
				_, plainErr, plainExit := runCLI(t, application, command, "--project", projectRoot, "--json")
				if plainExit == cli.ExitSuccess || !strings.Contains(plainErr, test.refuse) {
					t.Fatalf("plain %s exit = %d, stderr = %q", command, plainExit, plainErr)
				}
				for _, subset := range test.subsets {
					args := []string{command, "--project", projectRoot, "--json"}
					for _, agent := range subset {
						args = append(args, "--agent", agent)
					}
					stdout, stderr, exitCode := runCLI(t, application, args...)
					if exitCode != plainExit || stderr != scopedRefusal(t, plainErr, projectRoot, subset) {
						t.Fatalf("%s %v exit = %d, stdout = %q, stderr = %q; plain exit = %d, stderr = %q", command, subset, exitCode, stdout, stderr, plainExit, plainErr)
					}
				}
			}
			if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused subset changed the project:\nbefore %v\nafter %v", before, after)
			}
			if guide, err := os.ReadFile(filepath.Join(projectRoot, "guide.md")); err == nil && string(guide) != test.files["guide.md"] {
				t.Fatalf("guide.md = %q", guide)
			}
		})
	}
	t.Run("Cursor subset beside configured Grok", func(t *testing.T) {
		projectRoot, packageRoot, state, value := realizationFixture(t)
		state.Project.Agents = []string{"claude-code", "codex", "grok"}
		state.Project.Freshness = "none"
		if err := dependency.WriteState(projectRoot, state); err != nil {
			t.Fatal(err)
		}
		application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
		writeFixture(t, filepath.Join(projectRoot, "CLAUDE.md"), []byte("Claude notes.\n"), 0o644)
		writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Codex notes.\n"), 0o644)
		before := hashProjectTree(t, projectRoot)
		for _, command := range []string{"realize", "check"} {
			_, plainErr, plainExit := runCLI(t, application, command, "--project", projectRoot, "--json")
			stdout, stderr, exitCode := runCLI(t, application, command, "--project", projectRoot, "--json", "--agent", "cursor")
			if plainExit == cli.ExitSuccess || !strings.Contains(plainErr, "would show twice in Grok") || exitCode != plainExit || stderr != scopedRefusal(t, plainErr, projectRoot, []string{"cursor"}) {
				t.Fatalf("%s --agent cursor exit = %d, stdout = %q, stderr = %q; plain exit = %d, stderr = %q", command, exitCode, stdout, stderr, plainExit, plainErr)
			}
		}
		if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
			t.Fatalf("refused subset changed the project:\nbefore %v\nafter %v", before, after)
		}
	})
	t.Run("sequential subsets never leave two blocks", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"claude-code", "codex", "grok"}, false)
		writeFixture(t, filepath.Join(projectRoot, "CLAUDE.md"), []byte("Claude notes.\n"), 0o644)
		writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Codex notes.\n"), 0o644)
		before := hashProjectTree(t, projectRoot)
		for _, agent := range []string{"claude-code", "codex"} {
			stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", agent)
			if exitCode == cli.ExitSuccess || !strings.Contains(stderr, "would show twice in Grok") {
				t.Fatalf("--agent %s exit = %d, stdout = %q, stderr = %q", agent, exitCode, stdout, stderr)
			}
		}
		if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(after, before) {
			t.Fatalf("refused subsets changed the project:\nbefore %v\nafter %v", before, after)
		}
	})
	t.Run("subsets share one host through an import", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"claude-code", "codex", "grok"}, false)
		writeFixture(t, filepath.Join(projectRoot, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644)
		writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Shared notes.\n"), 0o644)
		realizeGrokSubset(t, application, projectRoot, "--agent", "claude-code")
		if content, err := os.ReadFile(filepath.Join(projectRoot, "CLAUDE.md")); err != nil || string(content) != "@AGENTS.md\n" {
			t.Fatalf("claude-code subset wrote CLAUDE.md = %q, %v", content, err)
		}
		before := hashProjectTree(t, projectRoot)
		_, stderr, code := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "codex")
		if code != cli.ExitUsage || !strings.Contains(stderr, "add --agent claude-code") || !reflect.DeepEqual(before, hashProjectTree(t, projectRoot)) {
			t.Fatalf("Codex-only run with a retained Claude block: exit %d, %s", code, stderr)
		}
		assertGrokSeesOneCopy(t, projectRoot, ".claude/skills", "AGENTS.md")
		realizeGrokSubset(t, application, projectRoot, "--agent", "claude-code", "--agent", "codex")
		assertGrokSeesOneCopy(t, projectRoot, ".claude/skills", "AGENTS.md")
		realizeGrokSubset(t, application, projectRoot, "--agent", "codex")
		assertGrokSeesOneCopy(t, projectRoot, ".claude/skills", "AGENTS.md")
		if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
			t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
		}
	})
	t.Run("projects without grok write both hosts", func(t *testing.T) {
		projectRoot, application := grokSkillFixture(t, []string{"claude-code", "codex"}, false)
		writeFixture(t, filepath.Join(projectRoot, "CLAUDE.md"), []byte("Claude notes.\n"), 0o644)
		writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("Codex notes.\n"), 0o644)
		realizeGrokSubset(t, application, projectRoot, "--agent", "claude-code", "--agent", "codex")
		for _, name := range []string{"CLAUDE.md", "AGENTS.md"} {
			if content, err := os.ReadFile(filepath.Join(projectRoot, name)); err != nil || strings.Count(string(content), "# Guidance") != 1 {
				t.Fatalf("%s = %q, %v", name, content, err)
			}
		}
	})
}

func realizeGrokSubset(t *testing.T, application *Application, projectRoot string, agents ...string) {
	t.Helper()
	args := append([]string{"realize", "--project", projectRoot}, agents...)
	if stdout, stderr, exitCode := runCLI(t, application, args...); exitCode != cli.ExitSuccess {
		t.Fatalf("realize %v exit = %d, stdout = %q, stderr = %q", agents, exitCode, stdout, stderr)
	}
}

func assertGrokSeesOneCopy(t *testing.T, projectRoot, tree, host string) {
	t.Helper()
	var trees, hosts []string
	for _, candidate := range []string{".grok/skills", ".claude/skills", ".cursor/skills", ".agents/skills"} {
		if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(candidate), "acr__example__all-agents__guide", "SKILL.md")); err == nil {
			trees = append(trees, candidate)
		}
	}
	for _, candidate := range []string{"AGENTS.md", "CLAUDE.md", ".claude/CLAUDE.md"} {
		if content, err := os.ReadFile(filepath.Join(projectRoot, filepath.FromSlash(candidate))); err == nil {
			for range strings.Count(string(content), "# Guidance") {
				hosts = append(hosts, candidate)
			}
		}
	}
	if !reflect.DeepEqual(trees, []string{tree}) || !reflect.DeepEqual(hosts, []string{host}) {
		t.Fatalf("Grok loads skills from %v and rules from %v, want %s and %s", trees, hosts, tree, host)
	}
}
