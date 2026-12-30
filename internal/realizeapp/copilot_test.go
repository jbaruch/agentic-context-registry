//go:build !windows

package realizeapp

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestCopilotRuleAndSkillReuse(t *testing.T) {
	const skill = "acr__example__all-agents__guide/SKILL.md"
	for _, test := range []struct {
		name   string
		agents []string
		shared bool
		host   string
		tree   string
	}{
		{"native", []string{"copilot"}, false, "AGENTS.md", ".github/skills"},
		{"Claude", []string{"claude-code", "copilot"}, false, "CLAUDE.md", ".claude/skills"},
		{"Codex", []string{"codex", "copilot"}, false, "AGENTS.md", ".github/skills"},
		{"Grok", []string{"grok", "copilot"}, false, "CLAUDE.md", ".github/skills"},
		{"shared", []string{"copilot"}, true, "AGENTS.md", ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, test.shared)
			writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Existing notes.\n"), 0o644)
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
				if host == test.host && (test.name == "native" || test.name == "shared") && !strings.Contains(string(content), test.tree+"/"+skill) {
					t.Fatalf("rule link does not reach the realized skill: %s", content)
				}
			}
			for _, tree := range []string{".github/skills", ".claude/skills", ".agents/skills"} {
				_, err := os.Stat(filepath.Join(root, tree, skill))
				if (tree == test.tree && err != nil) || (tree != test.tree && !os.IsNotExist(err)) {
					t.Fatalf("unexpected skill visibility in %s: %v", tree, err)
				}
			}
		})
	}
}

func TestCopilotRefusesRuleHosts(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		file   string
		detail string
	}{
		{"two hosts", []string{"claude-code", "codex", "copilot"}, "CLAUDE.md", "would show twice in Copilot"},
		{"invisible host", []string{"codex", "copilot"}, "AGENTS.override.md", "Copilot does not load"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, false)
			writeFixture(t, filepath.Join(root, test.file), []byte("Existing notes.\n"), 0o644)
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
			if code != cli.ExitOperational || !strings.Contains(stderr, test.detail) {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			assertCopilotAbsent(t, root, ".github/skills")
		})
	}
}

func TestCopilotReportsRequiredSharedAndClaudeTrees(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "copilot"}, true)
	stdout, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
	if code != cli.ExitSuccess || !strings.Contains(stdout, "Copilot lists one entry per skill name across .agents/skills and .claude/skills.") {
		t.Fatalf("realize exit %d: %s %s", code, stdout, stderr)
	}
	assertCopilotAbsent(t, root, ".github/skills")
	for _, tree := range []string{".agents/skills", ".claude/skills"} {
		if _, err := os.Stat(filepath.Join(root, tree)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCopilotReusesClaudePackageHooks(t *testing.T) {
	for _, args := range [][]string{nil, {"--agent", "claude-code"}} {
		root, app := copilotHookFixture(t, []string{"claude-code", "copilot"})
		initRepository(t, root)
		stdout, stderr, code := runCLI(t, app, append([]string{"realize", "--project", root, "--json"}, args...)...)
		if code != cli.ExitSuccess || strings.Contains(stdout+stderr, adapter.CodeHookSkipped) {
			t.Fatalf("realize %v exit %d: %s %s", args, code, stdout, stderr)
		}
		settings := readProjectFile(t, root, ".claude/settings.json")
		if !strings.Contains(string(settings), "'literal $arg'") {
			t.Fatalf("Claude hook is missing its literal argument: %s", settings)
		}
		assertCopilotAbsent(t, root, ".github/hooks")
	}
}

func TestClaudeSubsetRefusesRetainedCopilotHooks(t *testing.T) {
	root, app := copilotHookFixture(t, []string{"copilot"})
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	realizeGrokSubset(t, app, root)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code", "--json")
	if code != cli.ExitUsage || !strings.Contains(stderr, "keeps Copilot package hooks") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, ".claude/settings.json")
	realizeGrokSubset(t, app, root, "--agent", "claude-code", "--agent", "copilot")
	assertCopilotAbsent(t, root, copilot.HooksConfig)
}

func TestCopilotSubsetRequiresHostProducer(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"codex", "copilot"}, false)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "copilot")
	if code != cli.ExitUsage || !strings.Contains(stderr, "--agent copilot also needs codex") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", ".github/skills")
}

func TestSubsetRefusesCopyBesideRetainedCopilot(t *testing.T) {
	for _, test := range []struct {
		name          string
		rules, skills bool
		absent        string
		detail        string
	}{
		{"rules only", true, false, "CLAUDE.md", "claude-code would add a second copy"},
		{"skills only", false, true, ".claude/skills", "keeps the copilot skills already realized in .github/skills and would add the .claude/skills copy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := copilotRetainedFixture(t, test.rules, test.skills)
			if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
				t.Fatal(stderr)
			}
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code")
			if code != cli.ExitUsage || !strings.Contains(stderr, test.detail) {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			assertCopilotAbsent(t, root, test.absent)
			if _, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code", "--agent", "copilot"); code != cli.ExitSuccess {
				t.Fatal(stderr)
			}
		})
	}
}

func copilotRetainedFixture(t *testing.T, rules, skills bool) (string, *Application) {
	t.Helper()
	root, pkg, state, value := realizationFixture(t)
	if !rules {
		value.Artifacts.Rules = nil
	}
	if skills {
		writeFixture(t, filepath.Join(pkg, "skills", "guide", "SKILL.md"), []byte("---\nname: guide\ndescription: Guide\n---\n"), 0o644)
		value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
	}
	state.Project.Agents = []string{"copilot"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	return root, &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
}

func TestCopilotRefusesRelocatedRetainedRule(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "copilot"}, false)
	realizeGrokSubset(t, app, root)
	claude := readProjectFile(t, root, "CLAUDE.md")
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), append([]byte("@AGENTS.md\n"), claude...), 0o644)
	writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes.\n"), 0o644)

	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "codex")
	if code != cli.ExitUsage || !strings.Contains(stderr, "keeps package rules in CLAUDE.md") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	if got := string(readProjectFile(t, root, "AGENTS.md")); got != "Project notes.\n" {
		t.Fatalf("refused realization changed AGENTS.md: %q", got)
	}
}

func TestCopilotRetiresHooksAndKeepsUserVersion(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Copilot native hooks require Linux or macOS")
	}
	root, app := copilotHookFixture(t, []string{"copilot"})
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	const userConfig = `{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"echo hello"}]}}`
	writeFixture(t, filepath.Join(root, copilot.HooksConfig), []byte(userConfig), 0o644)
	realizeGrokSubset(t, app, root)
	var installed struct{ Hooks map[string][]json.RawMessage }
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &installed); err != nil {
		t.Fatal(err)
	}
	if len(installed.Hooks["preToolUse"]) != 1 || len(installed.Hooks["sessionStart"]) != 2 {
		t.Fatalf("Copilot did not install its managed handlers beside the user's: %+v", installed)
	}
	readProjectFile(t, root, ".github/hooks/acr-hook.py")
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	realizeGrokSubset(t, app, root)
	var retired struct {
		Version int
		Hooks   map[string][]json.RawMessage
	}
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &retired); err != nil {
		t.Fatal(err)
	}
	if start := retired.Hooks["sessionStart"]; retired.Version != 1 || len(start) != 1 || string(start[0]) != `{"type":"command","bash":"echo hello"}` {
		t.Fatalf("user version or handler changed after retiring Copilot hooks: %+v", retired)
	}
	delete(retired.Hooks, "sessionStart")
	for event, commands := range retired.Hooks {
		if len(commands) != 0 {
			t.Fatalf("retired Copilot handler is still registered for %s", event)
		}
	}
	assertCopilotAbsent(t, root, ".github/hooks/acr-hook.py")
}

func TestCopilotNativeHooks(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Copilot native hooks require Linux or macOS")
	}
	root, app := copilotHookFixture(t, []string{"copilot"})
	cmd := exec.Command("git", "init", "-q", root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	var config struct {
		Version int
		Hooks   map[string][]struct {
			Type       string
			Bash       string
			Cwd        string
			TimeoutSec int
		}
	}
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &config); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"sessionStart", "sessionEnd", "userPromptSubmitted", "preToolUse", "postToolUse", "agentStop"} {
		if commands := config.Hooks[event]; config.Version != 1 || len(commands) != 1 || commands[0].Type != "command" || commands[0].Cwd != "." || commands[0].TimeoutSec != 30 {
			t.Fatalf("unexpected config for %s: %+v", event, config)
		}
	}
	for _, test := range []struct{ name, input, reason string }{
		{"translated payload and argv", `{"sessionId":"session","cwd":"/workspace","toolName":"bash","toolUseId":"call","toolArgs":"{\"command\":\"echo ok\"}"}`, "policy denied"},
		{"malformed payload", `{}`, "invalid native stdin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-c", config.Hooks["preToolUse"][0].Bash)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(test.input)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run Copilot handler: %v: %s", err, stderr.String())
			}
			var reply struct{ PermissionDecision, PermissionDecisionReason string }
			if err := json.Unmarshal(out, &reply); err != nil || reply.PermissionDecision != "deny" || !strings.Contains(reply.PermissionDecisionReason, test.reason) {
				t.Fatalf("hook output = %s, error = %v, stderr = %s", out, err, stderr.String())
			}
		})
	}
	for _, test := range []struct{ name, active, decision string }{
		{"first Stop continues", "false", "block"},
		{"continued Stop terminates", "true", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-c", config.Hooks["agentStop"][0].Bash)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(`{"sessionId":"session","cwd":"/workspace","stopReason":"end_turn","stop_hook_active":` + test.active + `}`)
			out, err := cmd.Output()
			var reply struct{ Decision, Reason string }
			if err != nil {
				t.Fatalf("agentStop handler failed: %v", err)
			}
			if err := json.Unmarshal(out, &reply); err != nil || reply.Decision != test.decision ||
				(test.decision == "block" && !strings.Contains(reply.Reason, "run a follow-up check")) {
				t.Fatalf("agentStop output = %s, error = %v", out, err)
			}
		})
	}

	if _, stderr, code := runCLI(t, app, "check", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
}

func TestCopilotReportsSkippedHooksInJSON(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	source, err := filepath.Abs("../preserve/testdata/json-existing/package")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"copilot"}, Freshness: "none"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(noRemote{})
	for _, args := range [][]string{{"install", source}, {"update"}} {
		stdout, stderr, code := runCLI(t, app, append(args, "--project", root, "--json")...)
		if code != cli.ExitSuccess {
			t.Fatalf("%s exit %d: %s", args[0], code, stderr)
		}
		skipped := 0
		for _, notice := range grokNotices(t, stdout) {
			if notice.Code == adapter.CodeHookSkipped {
				skipped++
			}
		}
		if skipped != 1 || strings.Count(stderr, adapter.CodeHookSkipped+":") != 1 {
			t.Errorf("%s: want one skipped hook in stderr and JSON: %s %s", args[0], stderr, stdout)
		}
		assertCopilotAbsent(t, root, copilot.HooksConfig)
	}
}

func TestCopilotSkipsHooksOutsideGitRoot(t *testing.T) {
	for _, test := range []struct {
		name   string
		layout func(t *testing.T, root string)
	}{
		{"no Git repository", func(*testing.T, string) {}},
		{"nested in a repository", func(t *testing.T, root string) { initRepository(t, filepath.Dir(root)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := copilotHookFixture(t, []string{"copilot"})
			test.layout(t, root)
			stdout, stderr, code := runCLI(t, app, "realize", "--project", root)
			if code != cli.ExitSuccess || strings.Contains(stderr, adapter.CodeHookSkipped) {
				t.Fatalf("current realize exit %d: %s %s", code, stdout, stderr)
			}
			assertCopilotAbsent(t, root, copilot.HooksConfig)
			for _, command := range []string{"realize", "check"} {
				stdout, stderr, code = runCLI(t, app, command, "--project", root, "--json")
				if code != cli.ExitSuccess || !strings.Contains(stderr, "ACR writes no Copilot hook") {
					t.Fatalf("%s exit %d: %s", command, code, stderr)
				}
				notices := grokNotices(t, stdout)
				if len(notices) != 6 || notices[0].Code != adapter.CodeHookSkipped {
					t.Fatalf("%s hook notices = %+v", command, notices)
				}
			}
		})
	}
}

func copilotHookFixture(t *testing.T, agents []string) (string, *Application) {
	t.Helper()
	root, pkg, state, value := realizationFixture(t)
	value.Artifacts.Rules = nil
	script := "#!/bin/bash\nset -euo pipefail\n" +
		"if [ \"$#\" -ne 1 ] || [ \"$1\" != 'literal $arg' ]; then exit 1; fi\n" +
		"python3 -c 'import json, sys; data = json.load(sys.stdin); assert data[\"session_id\"] == \"session\" and data[\"hook_event_name\"] == \"PreToolUse\" and data[\"tool_use_id\"] == \"call\" and data[\"transcript_path\"] is None and data[\"tool_input\"] == {\"command\": \"echo ok\"}'\n" +
		"printf 'policy denied\\n' >&2\nexit 2\n"
	for _, event := range adapter.SortedEvents() {
		leaf := "hooks/" + string(event) + ".sh"
		content := script
		if event == manifest.HookStop {
			content = "#!/bin/bash\nset -euo pipefail\ncat >/dev/null\nprintf 'run a follow-up check\\n' >&2\nexit 2\n"
		}
		writeFixture(t, filepath.Join(pkg, leaf), []byte(content), 0o755)
		value.Artifacts.Hooks = append(value.Artifacts.Hooks, manifest.HookArtifact{ID: string(event), Event: event, Path: leaf, Args: []string{"literal $arg"}})
	}
	state.Project.Agents = agents
	state.Project.Freshness = "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	return root, &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
}

func assertCopilotAbsent(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent, stat error = %v", path, err)
		}
	}
}

func TestCopilotRefusesRelocatedRuleBesideAliasedHost(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "copilot"}, false)
	writeFixture(t, filepath.Join(root, "guide.md"), []byte("Existing notes.\n"), 0o644)
	if err := os.Symlink("guide.md", filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	realizeGrokSubset(t, app, root)
	guide := readProjectFile(t, root, "guide.md")
	if strings.Count(string(guide), "# Guidance") != 1 {
		t.Fatalf("package rules did not reach the aliased host: %s", guide)
	}
	writeFixture(t, filepath.Join(root, "guide.md"), append([]byte("@AGENTS.md\n"), guide...), 0o644)

	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "codex")
	if code != cli.ExitUsage || !strings.Contains(stderr, "keeps package rules in guide.md") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md")
}

func TestCopilotSubsetRefusesMissingSharedSkillTree(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"copilot", "cursor"}, true)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "copilot")
	if code != cli.ExitUsage || !strings.Contains(stderr, "--agent copilot also needs cursor") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", ".agents/skills", ".github/skills")
}

func TestCopilotKeepsSingleClaudeHookBindingAcrossCodexSubset(t *testing.T) {
	root, app := copilotHookFixture(t, []string{"claude-code", "codex", "copilot"})
	initRepository(t, root)
	realizeGrokSubset(t, app, root)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "codex", "--json")
	if code != cli.ExitSuccess {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, copilot.HooksConfig)
	if !strings.Contains(string(readProjectFile(t, root, ".claude/settings.json")), "literal $arg") {
		t.Fatal("the retained Claude hook binding was lost")
	}
}

func TestCopilotSubsetRequiresSharedSkillRefresh(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"copilot", "cursor"}, true)
	loader := app.service.loader.(fixtureLoader)
	const nativeSkill = ".agents/skills/acr__example__all-agents__guide/"
	const oldSupport = "original guidance\n"
	const newSupport = "updated guidance\n"
	support := filepath.Join(loader.root, "skills", "guide", "support.md")
	writeFixture(t, support, []byte(oldSupport), 0o644)
	realizeGrokSubset(t, app, root)
	if got := string(readProjectFile(t, root, nativeSkill+"support.md")); got != oldSupport {
		t.Fatalf("initial support file = %q, want %q", got, oldSupport)
	}

	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	upgraded := &state.Lock.Dependencies[0]
	upgraded.ReleaseID++
	upgraded.Tag, upgraded.PackageVersion = "v1.1.0", "1.1.0"
	upgraded.Commit = strings.Repeat("b", 40)
	upgraded.ContentHash = "sha256:" + strings.Repeat("1", 64)
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, support, []byte(newSupport), 0o644)

	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "copilot")
	if code != cli.ExitUsage || !strings.Contains(stderr, "--agent copilot also needs cursor") {
		t.Fatalf("Copilot-only realization exit %d, want usage naming cursor: %s", code, stderr)
	}
	if got := string(readProjectFile(t, root, nativeSkill+"support.md")); got != oldSupport {
		t.Fatalf("refused realization changed support file to %q", got)
	}

	realizeGrokSubset(t, app, root, "--agent", "copilot", "--agent", "cursor")
	if got := string(readProjectFile(t, root, nativeSkill+"support.md")); got != newSupport {
		t.Fatalf("refreshed support file = %q, want %q", got, newSupport)
	}
}

func TestCopilotSubsetRequiresProducerAfterFinalSkillRemoval(t *testing.T) {
	for _, test := range []struct {
		producer string
		shared   bool
		tree     string
	}{
		{"cursor", true, ".agents/skills"},
		{"claude-code", false, ".claude/skills"},
	} {
		t.Run(test.producer, func(t *testing.T) {
			root, app := grokSkillFixture(t, []string{"copilot", test.producer}, test.shared)
			skill := test.tree + "/acr__example__all-agents__guide/SKILL.md"
			realizeGrokSubset(t, app, root)
			before := string(readProjectFile(t, root, skill))

			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			upgraded := &state.Lock.Dependencies[0]
			upgraded.ReleaseID++
			upgraded.Tag, upgraded.PackageVersion = "v1.1.0", "1.1.0"
			upgraded.Commit = strings.Repeat("b", 40)
			upgraded.ContentHash = "sha256:" + strings.Repeat("1", 64)
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			loader := app.service.loader.(fixtureLoader)
			loader.manifest.Artifacts.Skills = nil
			writeFixture(t, filepath.Join(loader.root, "rules", "guidance.md"), []byte("# Guidance\n"), 0o644)
			app.service.loader = loader

			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "copilot")
			if code != cli.ExitUsage || !strings.Contains(stderr, "--agent copilot also needs "+test.producer) {
				t.Fatalf("Copilot-only realization exit %d, want usage naming %s: %s", code, test.producer, stderr)
			}
			if got := string(readProjectFile(t, root, skill)); got != before {
				t.Fatalf("refused realization changed the retained skill to %q", got)
			}

			realizeGrokSubset(t, app, root, "--agent", "copilot", "--agent", test.producer)
			assertCopilotAbsent(t, root, skill)
		})
	}
}

func TestCopilotSkillOnlyIgnoresInstructionSymlink(t *testing.T) {
	root, app := copilotRetainedFixture(t, false, true)
	writeFixture(t, filepath.Join(root, ".github", "notes.md"), []byte("Existing notes.\n"), 0o644)
	if err := os.Symlink("notes.md", filepath.Join(root, ".github", "copilot-instructions.md")); err != nil {
		t.Fatal(err)
	}
	realizeGrokSubset(t, app, root)
	readProjectFile(t, root, ".github/skills/acr__example__all-agents__guide/SKILL.md")
}

func TestFreshnessJSONNamesSkippedHooks(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 13\nagents: [grok, copilot]\nfreshness: outdated\n"), 0600)
	writeFixture(t, filepath.Join(root, dependency.LockFilename), []byte("schemaVersion: 2\n"), 0644)
	app := NewApplication(noRemote{})
	if _, diag, code := runCLI(t, app, "realize", "--project", root); code != 0 {
		t.Fatal(diag)
	}
	out, diag, code := runCLI(t, app, "check", "--project", root, "--json")
	if code != 0 {
		t.Fatal(diag)
	}
	var agents []string
	for _, n := range grokNotices(t, out) {
		if n.Code == adapter.CodeHookSkipped {
			if !strings.Contains(n.Message, `github:jbaruch/agentic-context-registry hook "freshness-session-start"`) {
				t.Fatal(n)
			}
			agents = append(agents, strings.Fields(n.Message)[0])
		}
	}
	if strings.Join(agents, ",") != "Copilot,Grok" {
		t.Fatal(agents)
	}
}

func TestCopilotRetiresGeneratedHooksWithPersonalHandler(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Copilot native hooks require Linux or macOS")
	}
	const personal = `{"type": "command", "bash":"echo personal"}`
	for _, action := range []string{"none", "deselect", "uninstall", "edited"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			app := NewApplication(noRemote{})
			if action == "uninstall" {
				root, app = copilotHookFixture(t, []string{"copilot"})
			} else {
				writeFixture(t, filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 13\nagents: [copilot]\nfreshness: outdated\n"), 0600)
				writeFixture(t, filepath.Join(root, dependency.LockFilename), []byte("schemaVersion: 2\n"), 0644)
			}
			initRepository(t, root)
			realizeGrokSubset(t, app, root)
			path := filepath.Join(root, copilot.HooksConfig)
			var installed struct{ Hooks map[string][]json.RawMessage }
			data := readProjectFile(t, root, copilot.HooksConfig)
			if err := json.Unmarshal(data, &installed); err != nil {
				t.Fatal(err)
			}
			start := installed.Hooks["sessionStart"]
			if len(start) != 1 {
				t.Fatalf("want one managed handler, got %s", data)
			}
			data = bytes.Replace(data, start[0], []byte(string(start[0])+","+personal), 1)
			if action == "edited" {
				data = bytes.Replace(data, start[0], []byte(`{"type":"command","bash":"echo edited"}`), 1)
			}
			writeFixture(t, path, data, 0644)
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"realize", "--project", root}
			switch action {
			case "deselect":
				state.Project.Agents = []string{"codex"}
			case "uninstall":
				args = []string{"uninstall", state.Project.Dependencies[0].Source, "--project", root}
			default:
				state.Project.Freshness = "none"
			}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			_, diag, code := runCLI(t, app, args...)
			got := readProjectFile(t, root, copilot.HooksConfig)
			if action == "edited" {
				if code != cli.ExitConflict || !bytes.Equal(got, data) {
					t.Fatalf("edited hook: exit %d %s, file %s", code, diag, got)
				}
				return
			}
			if code != cli.ExitSuccess {
				t.Fatalf("exit %d: %s", code, diag)
			}
			var config struct {
				Version int
				Hooks   map[string][]json.RawMessage
			}
			if err := json.Unmarshal(got, &config); err != nil {
				t.Fatal(err)
			}
			if hooks := config.Hooks["sessionStart"]; config.Version != 1 || len(hooks) != 1 || string(hooks[0]) != personal {
				t.Fatalf("want only personal handler with version 1, got %s", got)
			}
		})
	}
}

func TestCopilotFreshnessSessions(t *testing.T) {
	root := t.TempDir()
	initRepository(t, root)
	state := t.TempDir()
	t.Setenv("ACR_STATE_HOME", state)
	app := NewApplication(noRemote{})
	configure := func(agents string) {
		writeFixture(t, filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 13\nagents: ["+agents+"]\nfreshness: outdated\n"), 0600)
		if _, diag, code := runCLI(t, app, "realize", "--project", root); code != 0 {
			t.Fatal(diag)
		}
	}
	writeFixture(t, filepath.Join(root, dependency.LockFilename), []byte("schemaVersion: 2\n"), 0644)
	configure("copilot")
	var config struct {
		Hooks struct{ SessionStart []struct{ Bash string } }
	}
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Hooks.SessionStart) != 1 {
		t.Fatal(config)
	}
	bin := filepath.Join(t.TempDir(), "acr")
	writeFixture(t, bin, []byte(`#!/bin/bash
set -euo pipefail
[[ $# == 6 && $1 == freshness && $2 == run && $3 == --project && $4 -ef "$PWD" && $5 == --policy && $6 == outdated ]]
if [[ "$RESULT" == late ]]; then
  while [[ ! -f "$ACR_STATE_HOME/release" ]]; do sleep 0.05; done
fi
echo "$RESULT"
`), 0755)
	session := func(result string) string {
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", config.Hooks.SessionStart[0].Bash)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "ACR_BIN="+bin, "RESULT="+result, "GROK_HOOK_EVENT=session_start")
		payload, err := json.Marshal(map[string]any{"sessionId": "session", "cwd": root, "source": "startup", "timestamp": 1})
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = bytes.NewReader(payload)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var reply struct{ AdditionalContext string }
		if err := json.Unmarshal(out, &reply); err != nil {
			t.Fatalf("%v %q", err, out)
		}
		return reply.AdditionalContext
	}
	if got := session("first"); !strings.HasSuffix(got, "\nfirst") {
		t.Fatal(got)
	}
	if got := session("late"); got != "" {
		t.Fatal(got)
	}
	writeFixture(t, filepath.Join(state, "release"), nil, 0600)
	for deadline := time.Now().Add(10 * time.Second); ; {
		matches, err := filepath.Glob(filepath.Join(state, "freshness", "delivery-v4", "*", "notice"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("late check never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := session(""); !strings.Contains(got, "earlier session") || !strings.HasSuffix(got, "\nlate") {
		t.Fatal(got)
	}
	if _, diag, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code"); code != cli.ExitUsage || !strings.Contains(diag, "--agent copilot") {
		t.Fatalf("retained native binding: %d %s", code, diag)
	}
	configure("claude-code, copilot")
	assertCopilotAbsent(t, root, copilot.HooksConfig)
	hooks := ownedClaudeHooks(t, readProjectFile(t, root, ".claude/settings.json"))
	if len(hooks) != 1 || !strings.Contains(hooks[0].Command, "freshness-session-start") {
		t.Fatal(hooks)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", hooks[0].Command)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CLAUDE_PROJECT_DIR="+root, "COPILOT_PROJECT_DIR="+root, "ACR_BIN="+bin, "RESULT=imported", "GROK_HOOK_EVENT=session_start", "GROK_SESSION_ID=outer")
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"import","source":"startup"}`)
	out, err := cmd.Output()
	var reply struct {
		HookSpecificOutput struct{ AdditionalContext string }
	}
	if err != nil || json.Unmarshal(out, &reply) != nil || !strings.HasSuffix(reply.HookSpecificOutput.AdditionalContext, "\nimported") {
		t.Fatalf("imported binding: %v %s", err, out)
	}
}

func TestCopilotFreshnessMissingLockPreservesHookFile(t *testing.T) {
	root := t.TempDir()
	initRepository(t, root)
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	app := NewApplication(noRemote{})
	writeFixture(t, filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 13\nagents: [copilot]\nfreshness: outdated\n"), 0600)
	writeFixture(t, filepath.Join(root, dependency.LockFilename), []byte("schemaVersion: 2\n"), 0644)
	realizeProject(t, app, root)
	if err := os.Remove(filepath.Join(root, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	original := readProjectFile(t, root, copilot.HooksConfig)
	edited := bytes.Replace(original, []byte("set -euo pipefail"), []byte("echo local edit"), 1)
	path := filepath.Join(root, copilot.HooksConfig)
	writeFixture(t, path, edited, 0644)
	if _, diag, code := runCLI(t, app, "install", "--project", root); code != cli.ExitConflict || !strings.Contains(diag, copilot.HooksConfig) {
		t.Fatalf("managed command edit: exit %d: %s", code, diag)
	}
	requireExists(t, root, false, dependency.LockFilename)
	if !bytes.Equal(edited, readFile(t, path)) {
		t.Fatal("refusal rewrote the edited hook")
	}

	// A JSON editor can also reindent the managed command and spell & literally
	// while registering a personal handler.
	personal := bytes.Replace(original, []byte(`"sessionStart":[`), []byte(`"sessionStart":[{"type":"command","bash":"echo personal"},`), 1)
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, bytes.ReplaceAll(personal, []byte(`\u0026`), []byte("&")), "", "  "); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, formatted.Bytes(), 0644)
	if _, diag, code := runCLI(t, app, "install", "--project", root); code != 0 {
		t.Fatal(diag)
	}
	requireExists(t, root, true, dependency.LockFilename)
	if !bytes.Equal(formatted.Bytes(), readFile(t, path)) {
		t.Fatal("lock recovery rewrote the shared hook file")
	}
}
